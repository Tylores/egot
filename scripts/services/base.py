"""Base interface, schema definitions, and headless FeederContext for Grid Service Explorer."""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime
from zoneinfo import ZoneInfo
import math
import json
import tempfile
import os
import statistics
import sys
from typing import Any, Dict, List, Optional, Tuple

_SERVICES_DIR = os.path.dirname(os.path.abspath(__file__))
_SCRIPTS_DIR = os.path.dirname(_SERVICES_DIR)
if _SCRIPTS_DIR not in sys.path:
    sys.path.insert(0, _SCRIPTS_DIR)

from egot_sim import (  # noqa: E402
    DERConfig,
    OpenDSSBackend,
    TopologyConfig,
    _compile_circuit,
    _load_services,
    load_topology,
    house_seed,
)
from der_models import (  # noqa: E402
    BatteryStorageModel,
    CycleApplianceModel,
    DERPhysicalModel,
    ETPThermalModel,
    EVModel,
    SolarPVModel,
    create_der_model,
)
from dhw_coupling import (  # noqa: E402
    DHWProfileConfig,
    HouseConfig,
    HouseDHWBundle,
    HouseEvents,
    reconcile_loads,
    attach_house_dhw_to_model,
    build_house_dhw_bundle,
    compute_house_uncoordinated_kw,

)


@dataclass(frozen=True)
class ParamSpec:
    """Declarative parameter metadata auto-rendered by /ui/explorer."""

    key: str
    label: str
    group: str
    type: str  # "float" | "int"
    min: float
    max: float
    step: float
    default: float
    unit: str = ""
    description: str = ""

    def to_dict(self) -> Dict[str, Any]:
        d: Dict[str, Any] = {
            "key": self.key,
            "label": self.label,
            "group": self.group,
            "type": self.type,
            "min": self.min,
            "max": self.max,
            "step": self.step,
            "default": self.default,
            "unit": self.unit,
        }
        if self.description:
            d["description"] = self.description
        return d


@dataclass
class DERAsset:
    """One controllable DER asset attached to a feeder bus and house."""

    der_id: str
    bus: str
    house_id: str
    der_type: str
    appliance_role: str
    kv: float
    phases: int
    rated_kw: float
    rated_kvar: float
    model_params: Dict[str, Any]
    model: Optional[DERPhysicalModel] = None
    flex_min_kw: float = 0.0
    flex_max_kw: float = 0.0
    last_q_kvar: float = 0.0
    conn: str = ""


@dataclass
class StepSnapshot:
    """Solved power-flow and constraint state for one simulation step."""

    substation_kw: float
    bus_pu: Dict[str, float]
    v_min_pu: float
    v_med_pu: float
    v_max_pu: float
    measured: Dict[str, Tuple[float, float]] = field(default_factory=dict)


class _HeadlessDSSBackend:
    """Fast headless OpenDSS wrapper using cached integer Load/Generator indices."""

    def __init__(
        self,
        dss_path: Optional[str],
        assets: List[DERAsset],
        houses: Dict[str, HouseConfig],
        step_seconds: int,
        steps: int,
        start_epoch: int = 0,
        compiled: Any = None,
        timezone: str = "UTC",
    ) -> None:
        self.step_seconds = int(step_seconds)
        self.steps = int(steps)
        self.is_opendss = False
        self.feeder_name = "Synthetic-Residential-Feeder"
        self._path = os.path.abspath(dss_path) if dss_path else None
        self._epoch = start_epoch
        self.zone = ZoneInfo(timezone)
        self._prepared: set[str] = set()
        self._started = False
        self._buses: List[str] = []
        self._synthetic_base_kw: List[float] = []
        self._bus_impedances: Dict[str, float] = {}

        if self._path:
            self._topology = TopologyConfig(
                feeder=self._path, timezone=timezone, default_kv=0, node_capacities={}, houses=houses,
                ders={
                    a.der_id: DERConfig(
                        a.der_id, a.bus, a.kv, a.phases, "", "", "", "",
                        house_id=a.house_id, conn=a.conn,
                    )
                    for a in assets
                },
            )
            self._init_circuit(compiled)
            self.is_opendss = True
            self.feeder_name = self._dss.Circuit.Name()
            for a in assets:
                service = self._electrical.services[a.der_id]
                a.bus = service.terminal
                a.kv = service.kv

        if not self.is_opendss:
            all_buses = sorted({a.bus.lower() for a in assets} | {h.bus.lower() for h in houses.values() if h.bus})
            if not all_buses:
                all_buses = [f"sec_bus_{i+1:02d}" for i in range(6)]
            self._buses = all_buses
            for idx, b in enumerate(self._buses):
                # Radial impedance depth factor along feeder (0.0005 .. 0.0028 pu/kW)
                frac = (idx + 1) / max(1, len(self._buses))
                self._bus_impedances[b] = 0.00045 + 0.0018 * frac
            # Smooth residential feeder diurnal load curve (kW) scaled by home count
            n_homes = max(4, len(houses))
            for t in range(self.steps):
                hour = self.local_hour(t)
                # Morning bump (~8h) + evening peak (~18.5h)
                morning = 0.45 * math.exp(-((hour - 8.0) ** 2) / 5.0)
                evening = 1.15 * math.exp(-((hour - 18.5) ** 2) / 7.5)
                base_per_home = 1.15 + morning + evening
                self._synthetic_base_kw.append(round(n_homes * base_per_home, 4))

    def local_hour(self, step_idx):
        now = datetime.fromtimestamp(self._epoch + step_idx * self.step_seconds, self.zone)
        return now.hour + now.minute / 60 + now.second / 3600

    def _init_circuit(self, compiled: Any = None) -> None:
        self._electrical = OpenDSSBackend(
            self._path, self._topology, self.step_seconds, self._epoch, compiled=compiled,
        )
        self._dss = self._electrical._dss
        self._pickup_active = False
        for name in self._prepared:
            self._electrical.prepare_disaggregated_load(name)

    def start_evaluation(self) -> None:
        """Each counterfactual gets the same initial clock, taps and capacitor states."""
        if self.is_opendss and self._started:
            self._init_circuit()
        self._started = True

    def has_load(self, load_name: str) -> bool:
        return self.is_opendss and self._electrical.has_load(load_name)

    def prepare_disaggregated_load(self, load_name: str) -> bool:
        if load_name in self._prepared:
            return True
        if self.is_opendss and self._electrical.prepare_disaggregated_load(load_name):
            self._prepared.add(load_name)
            return True
        return False

    def get_original_load_kw(self, load_name: str, step_idx: int, start_day: int = 180) -> float:
        if not self.is_opendss:
            return 0.0
        return self._electrical.get_original_load_kw(load_name, step_idx, self.step_seconds, start_day)

    def solve(
        self,
        step_idx: int,
        der_p_kw: Dict[str, float],
        der_q_kvar: Dict[str, float],
        assets_by_id: Dict[str, DERAsset],
        load_kw_updates: Optional[Dict[str, float]] = None,
        *,
        pickup_multiplier: float = 1.0,
    ) -> StepSnapshot:
        if not all(math.isfinite(v) for v in (*der_p_kw.values(), *der_q_kvar.values(), pickup_multiplier)):
            raise ValueError("Non-finite feeder input")
        if self.is_opendss:
            if pickup_multiplier != 1 or self._pickup_active:
                # Explicit replay also covers fixed and UseActual loads, which can ignore LoadMult.
                for name, profile in self._electrical._load_profiles.items():
                    if not self._pickup_active and name not in self._prepared:
                        self._electrical.prepare_disaggregated_load(name)
                    p, q = profile.power_at(step_idx, self.step_seconds,
                                            offset_s=self._electrical._profile_offset(step_idx))
                    residual = (load_kw_updates or {}).get(name, p)
                    self._electrical.set_load_kw(name, residual * pickup_multiplier,
                                                 q * pickup_multiplier, step_idx=step_idx)
                self._pickup_active = True
                load_kw_updates = {}
            for name, kw in (load_kw_updates or {}).items():
                self._electrical.set_load_kw(name, kw, step_idx=step_idx)
            for der_id, p_kw in der_p_kw.items():
                self._electrical.set_der_power(der_id, p_kw, der_q_kvar.get(der_id, 0.0))
            snap = self._electrical.solve(step_idx)
            return StepSnapshot(
                substation_kw=-self._dss.Circuit.TotalPower()[0],
                bus_pu=snap.bus_pu,
                v_min_pu=snap.min_pu,
                v_med_pu=statistics.median(v for v in self._dss.Circuit.AllBusMagPu() if v > 0),
                v_max_pu=snap.max_pu,
                measured=snap.measured,
            )

        # Synthetic LinDistFlow feeder with a fixed background-demand profile.
        base_kw = self._synthetic_base_kw[step_idx % len(self._synthetic_base_kw)]
        net_der_inject_kw = sum(der_p_kw.values())
        substation_kw = base_kw * pickup_multiplier - net_der_inject_kw

        bus_p: Dict[str, float] = {b: 0.0 for b in self._buses}
        bus_q: Dict[str, float] = {b: 0.0 for b in self._buses}
        for der_id, p_kw in der_p_kw.items():
            a = assets_by_id.get(der_id)
            if a is not None:
                b = a.bus.lower()
                bus_p[b] = bus_p.get(b, 0.0) + p_kw
                bus_q[b] = bus_q.get(b, 0.0) + der_q_kvar.get(der_id, 0.0)

        hour = self.local_hour(step_idx)
        # Midday solar voltage rise + evening peak voltage sag
        solar_rise = 0.042 * math.exp(-((hour - 13.0) ** 2) / 5.5)
        peak_sag = -0.058 * math.exp(-((hour - 18.5) ** 2) / 6.5)

        bus_pu: Dict[str, float] = {}
        n_b = max(1, len(self._buses))
        for idx, b in enumerate(self._buses):
            depth = (idx + 1) / n_b
            r_eff = self._bus_impedances.get(b, 0.0012)
            x_eff = r_eff * 2.1
            v = 1.005 + depth * (solar_rise + peak_sag) + r_eff * bus_p.get(b, 0.0) + x_eff * bus_q.get(b, 0.0)
            v -= r_eff * base_kw * (pickup_multiplier - 1) / n_b
            bus_pu[b] = round(max(0.86, min(1.12, v)), 5)

        vals = list(bus_pu.values()) or [1.0]
        return StepSnapshot(
            substation_kw=round(substation_kw, 4),
            bus_pu=bus_pu,
            v_min_pu=round(min(vals), 5),
            v_med_pu=round(float(statistics.median(vals)), 5),
            v_max_pu=round(max(vals), 5),
        )


def eval_volt_var_curve_pu(
    v_pu: float,
    v1_pu: float,
    v2_pu: float,
    v3_pu: float,
    v4_pu: float,
    q_max_pu: float,
) -> float:
    """Evaluate IEEE 1547 CurveType=11 piecewise-linear Volt-Var curve in pu of S_rated."""
    qmax = max(0.0, float(q_max_pu))
    if v_pu <= v1_pu:
        return qmax
    if v_pu < v2_pu:
        span = max(1e-6, v2_pu - v1_pu)
        return qmax * (v2_pu - v_pu) / span
    if v_pu <= v3_pu:
        return 0.0
    if v_pu < v4_pu:
        span = max(1e-6, v4_pu - v3_pu)
        return -qmax * (v_pu - v3_pu) / span
    return -qmax


@dataclass
class FeederContext:
    """Shared headless OpenDSS + DHW feeder environment passed into GridServiceAlgorithm.run()."""

    feeder_path: Optional[str]
    feeder_name: str
    step_seconds: int
    steps: int
    start_epoch: int
    timestamps: List[str]
    houses: Dict[str, HouseConfig]
    house_bundles: Dict[str, HouseDHWBundle]
    house_uncoord_kw: Dict[str, List[float]]
    disaggregated_houses: List[HouseConfig]
    asset_specs: List[Dict[str, Any]]
    backend: _HeadlessDSSBackend

    # Precomputed 24h uncoordinated baseline trace for apples-to-apples comparisons
    mismatch_kwh: Dict[int, float] = field(default_factory=dict)
    base_kw: List[float] = field(default_factory=list)
    base_v_min_pu: List[float] = field(default_factory=list)
    base_v_med_pu: List[float] = field(default_factory=list)
    base_v_max_pu: List[float] = field(default_factory=list)
    base_bus_pu: List[Dict[str, float]] = field(default_factory=list)

    # Cache for standalone service ideals during deconfliction
    _ideal_cache: Dict[str, Dict[str, Any]] = field(default_factory=dict)

    @property
    def home_count(self) -> int:
        return len(self.houses)

    @property
    def der_count(self) -> int:
        return len(self.asset_specs)

    def spawn_assets(self) -> List[DERAsset]:
        """Instantiate fresh deterministic DERPhysicalModel objects attached to cached house DHW bundles."""
        self.backend.start_evaluation()
        assets: List[DERAsset] = []
        events = {hid: HouseEvents(b) for hid, b in self.house_bundles.items()}
        confirmed = {h.house_id for h in self.disaggregated_houses}
        for spec in self.asset_specs:
            der_type = str(spec["der_type"])
            app_role = str(spec["appliance_role"])
            params = dict(spec["model_params"])
            params["step_seconds"] = self.step_seconds
            params["timezone"] = self.backend.zone.key
            eff_type = "appliance" if app_role in ("cw", "dw", "dryer") else der_type
            params.setdefault("rated_kvar", spec["rated_kvar"])
            model = create_der_model(eff_type, params) if spec["rated_kw"] > 0 else None
            house_id = str(spec["house_id"])
            bundle = self.house_bundles.get(house_id)
            if bundle is not None and model is not None:
                attach_house_dhw_to_model(
                    model=model,
                    der_type=eff_type,
                    appliance_role=app_role,
                    model_params=params,
                    bundle=bundle,
                    step_seconds=self.step_seconds,
                    disaggregated=house_id in confirmed, events=events[house_id],
                )
            if not self.backend.is_opendss and isinstance(model, (ETPThermalModel, CycleApplianceModel)):
                # The synthetic base profile contains only background demand.
                model.disaggregated = True
            assets.append(
                DERAsset(
                    der_id=str(spec["der_id"]),
                    bus=str(spec["bus"]),
                    house_id=house_id,
                    der_type=der_type,
                    appliance_role=app_role,
                    kv=float(spec["kv"]),
                    phases=int(spec["phases"]),
                    rated_kw=float(spec["rated_kw"]),
                    rated_kvar=float(spec["rated_kvar"]),
                    model_params=params,
                    model=model,
                )
            )
        return sorted(assets, key=lambda a: a.der_type == "water_heater")

    def load_updates_for_step(self, step_idx: int) -> Dict[str, float]:
        """Compute Option B disaggregated Load.<name>.kW = max(0, P_orig - P_der_uncoord)."""
        updates, warnings = reconcile_loads(
            self.disaggregated_houses, self.house_uncoord_kw, step_idx, self.step_seconds,
            self.backend.get_original_load_kw,
        )
        self.mismatch_kwh[step_idx] = sum(w["mismatch_kwh"] for w in warnings)
        return updates

    def compute_flex_bounds(self, asset: DERAsset, step_idx: int, epoch_s: int) -> Tuple[float, float]:
        """Return feasible (flex_min_kw, flex_max_kw) in OpenDSS sign (+inject, -load)."""
        m = asset.model
        if m is None:
            return 0.0, 0.0
        if isinstance(m, EVModel):
            return m.bounds(epoch_s, self.step_seconds)
        if isinstance(m, BatteryStorageModel):
            return (-min(m.s_rated_kva, m.max_charge_kw(self.step_seconds)), min(m.s_rated_kva, m.max_discharge_kw(self.step_seconds)))
        if isinstance(m, SolarPVModel):
            p_avail, _ = m.available_power_kw(epoch_s)
            return (0.0, round(p_avail, 3))
        if isinstance(m, ETPThermalModel):
            # Heating/cooling load is in [-rated_kw, 0] when disaggregated
            return (-round(m.rated_kw, 3), 0.0)
        if isinstance(m, CycleApplianceModel):
            return (-round(m.rated_kw, 3), 0.0)
        # Generic EV / flexible load
        return (-round(asset.rated_kw, 3), 0.0)

    def evaluate_step_constraints(
        self,
        snap: StepSnapshot,
        assets: List[DERAsset],
        der_p_kw: Dict[str, float],
        der_q_kvar: Dict[str, float],
        top_n: int = 12,
    ) -> Tuple[int, int, int, List[Dict[str, Any]]]:
        """Evaluate voltage (ANSI ±5%), thermal (ETP comfort), and clamp (BESS/inverter) severities."""
        # 1. Voltage severity across all feeder buses
        if snap.v_min_pu < 0.95 or snap.v_max_pu > 1.05:
            v_sev = 2
        elif snap.v_min_pu < 0.955 or snap.v_max_pu > 1.045:
            v_sev = 1
        else:
            v_sev = 0

        t_sev = 0
        c_sev = 0
        scored_rows: List[Tuple[float, Dict[str, Any]]] = []

        for a in assets:
            predicted_p = der_p_kw.get(a.der_id, 0.0)
            predicted_q = der_q_kvar.get(a.der_id, 0.0)
            measured = snap.measured.get(a.der_id)
            p_kw, q_kvar = measured if measured is not None else (predicted_p, predicted_q)
            v_pu = snap.bus_pu[a.bus.lower()]

            row_status = "ok"
            priority = abs(p_kw) + abs(q_kvar) + abs(v_pu - 1.0) * 100.0

            if v_pu < 0.95 or v_pu > 1.05:
                row_status = "violation"
                priority += 500.0
            elif v_pu < 0.955 or v_pu > 1.045:
                if row_status == "ok":
                    row_status = "warn"
                priority += 150.0

            m = a.model
            if isinstance(m, ETPThermalModel):
                if m.t_in_c < m.t_min_c - 0.05 or m.t_in_c > m.t_max_c + 0.05:
                    t_sev = max(t_sev, 2)
                    row_status = "violation"
                    priority += 450.0
                elif (
                    m.t_in_c < m.t_min_c + 0.35
                    or m.t_in_c > m.t_max_c - 0.35
                    or m.rebound_active
                ):
                    t_sev = max(t_sev, 1)
                    if row_status == "ok":
                        row_status = "warn"
                    priority += 120.0
            elif isinstance(m, BatteryStorageModel):
                if m.soc <= m.soc_min + 0.005 or m.soc >= m.soc_max - 0.005:
                    c_sev = max(c_sev, 2)
                    if row_status != "violation":
                        row_status = "clamped"
                    priority += 300.0
                elif m.soc <= m.soc_min + 0.03 or m.soc >= m.soc_max - 0.03:
                    c_sev = max(c_sev, 1)
                    if row_status == "ok":
                        row_status = "warn"
                    priority += 100.0
                s_lim = m.s_rated_kva
                if s_lim > 0 and math.hypot(p_kw, q_kvar) >= 0.98 * s_lim and abs(q_kvar) > 0.05:
                    c_sev = max(c_sev, 2)
                    if row_status != "violation":
                        row_status = "clamped"
                    priority += 260.0
            elif isinstance(m, SolarPVModel):
                s_rated = m.s_rated_kva
                q_headroom = math.sqrt(max(0.0, s_rated * s_rated - p_kw * p_kw))
                if abs(q_kvar) > 0.05 and abs(q_kvar) >= 0.97 * max(0.05, q_headroom):
                    c_sev = max(c_sev, 2)
                    if row_status != "violation":
                        row_status = "clamped"
                    priority += 250.0
                elif abs(q_kvar) > 0.05 and abs(q_kvar) >= 0.85 * max(0.05, q_headroom):
                    c_sev = max(c_sev, 1)
                    if row_status == "ok":
                        row_status = "warn"
                    priority += 90.0

            scored_rows.append(
                (
                    priority,
                    {
                        "bus": a.bus,
                        "der": a.der_id,
                        "der_type": a.der_type,
                        "flex_min_kw": round(a.flex_min_kw, 3),
                        "flex_max_kw": round(a.flex_max_kw, 3),
                        "model_predicted_kw": predicted_p,
                        "model_predicted_kvar": predicted_q,
                        "measured_kw": p_kw if measured is not None else None,
                        "measured_kvar": q_kvar if measured is not None else None,
                        "p_kw": p_kw,
                        "q_kvar": q_kvar,
                        "v_pu": v_pu,
                        "status": row_status,
                    },
                )
            )

        scored_rows.sort(key=lambda pair: (-pair[0], pair[1]["der"]))
        top_rows = [row for _, row in scored_rows[:top_n]]
        return v_sev, t_sev, c_sev, top_rows

    def build_result(
        self,
        algorithm: "GridServiceAlgorithm",
        params: Dict[str, Any],
        algo_kw: List[float],
        target_kw: List[float],
        v_min_pu: List[float],
        v_med_pu: List[float],
        v_max_pu: List[float],
        obj_pct: List[float],
        v_sev: List[int],
        t_sev: List[int],
        c_sev: List[int],
        der_snapshots: List[List[Dict[str, Any]]],
        solve_sec: float,
        deconfliction_breakdown: Optional[Dict[str, Any]] = None,
    ) -> Dict[str, Any]:
        def clean(values, digits=3):
            return [round(x, digits) if math.isfinite(x) else None for x in values]

        valid = [all(map(math.isfinite, row)) for row in
                 zip(self.base_kw, algo_kw, target_kw, v_min_pu, v_med_pu, v_max_pu)]
        scored = {i: clip_score(score) for i, score in enumerate(obj_pct)
                  if valid[i] and score is not None and math.isfinite(score)}
        clamped_obj = [round(scored[i], 2) if i in scored else None for i in range(self.steps)]
        mean_obj = round(statistics.fmean(scored.values()), 2) if scored else None
        worst_step = min(scored, key=scored.get) if scored else None
        worst_obj = clamped_obj[worst_step] if scored else None

        res: Dict[str, Any] = {
            "algorithm": {
                "id": algorithm.id,
                "name": algorithm.name,
                "subtitle": algorithm.subtitle,
                "objective_label": algorithm.objective_label,
                "params": params,
            },
            "meta": {
                "feeder": self.feeder_name,
                "timezone": self.backend.zone.key,
                "clamped_energy_kwh": sum(self.mismatch_kwh.values()),
                "unmatched_houses": sorted(set(self.houses) - {h.house_id for h in self.disaggregated_houses}),
                "feeder_path": self.feeder_path or "",
                "backend": "opendss" if self.backend.is_opendss else "synthetic_lindistflow",
                "homes": self.home_count,
                "ders": self.der_count,
                "steps": self.steps,
                "step_seconds": self.step_seconds,
                "solve_sec": round(solve_sec, 4),
                "mean_attainment_pct": mean_obj,
                "scored_intervals": len(scored),
                "invalid_intervals": [i for i, ok in enumerate(valid) if not ok],
                "counterfactual": "no_service",
                "synthetic_feeder": not self.backend.is_opendss,
                "worst_attainment_pct": worst_obj,
                "worst_step": worst_step,
                "voltage_violation_steps": sum(1 for s in v_sev if s == 2),
                "voltage_warn_steps": sum(1 for s in v_sev if s == 1),
                "thermal_violation_steps": sum(1 for s in t_sev if s == 2),
                "clamp_steps": sum(1 for s in c_sev if s == 2),
            },
            "series": {
                "timestamps": list(self.timestamps),
                "base_kw": clean(self.base_kw),
                "algo_kw": clean(algo_kw),
                "target_kw": clean(target_kw),
                "v_min_pu": clean(v_min_pu, 5),
                "v_med_pu": clean(v_med_pu, 5),
                "v_max_pu": clean(v_max_pu, 5),
                "obj_pct": clamped_obj,
            },
            "violations": {
                "voltage": v_sev,
                "thermal": t_sev,
                "clamp": c_sev,
            },
            "der_snapshots": der_snapshots,
        }
        if deconfliction_breakdown is not None:
            res["deconfliction_breakdown"] = deconfliction_breakdown
        return res


class GridServiceAlgorithm:
    """Abstract base class for schema-driven grid service exploration algorithms."""

    id: str = ""
    name: str = ""
    subtitle: str = ""
    objective_label: str = ""
    PARAM_SCHEMA: List[ParamSpec] = []

    def default_params(self) -> Dict[str, Any]:
        out: Dict[str, Any] = {}
        for p in self.PARAM_SCHEMA:
            out[p.key] = int(p.default) if p.type == "int" else float(p.default)
        return out

    def resolve_params(self, raw: Optional[Dict[str, Any]]) -> Dict[str, Any]:
        resolved = self.default_params()
        if raw is None:
            return resolved
        if not isinstance(raw, dict):
            raise ValueError("Expected a service parameter object")
        unknown = set(raw) - resolved.keys()
        if unknown:
            raise ValueError(f"Unknown service parameters: {sorted(unknown)}")
        for p in self.PARAM_SCHEMA:
            if p.key not in raw or raw[p.key] is None:
                continue
            val = float(raw[p.key])
            if isinstance(raw[p.key], bool) or not math.isfinite(val):
                raise ValueError(f"Invalid {p.key}")
            val = max(float(p.min), min(float(p.max), val))
            resolved[p.key] = int(round(val)) if p.type == "int" else round(val, 6)
        return resolved

    def schema_dict(self) -> Dict[str, Any]:
        return {
            "id": self.id,
            "name": self.name,
            "subtitle": self.subtitle,
            "objective_label": self.objective_label,
            "params": [p.to_dict() for p in self.PARAM_SCHEMA],
        }

    def run(self, feeder_ctx: FeederContext, params: Dict[str, Any]) -> Dict[str, Any]:
        raise NotImplementedError


def clip_score(value):
    if not math.isfinite(value):
        raise ValueError("Non-finite attainment")
    return max(0.0, min(100.0, value))


def natural_step(model, seconds, epoch):
    """The live model's zero-command PV mode suppresses available sunlight."""
    if isinstance(model, SolarPVModel):
        available, _ = model.available_power_kw(epoch)
        return model.step(seconds, epoch, "volt-var", min(available, model.s_rated_kva), False)
    return model.step(seconds, epoch, "baseline", 0.0, False)


def explorer_topology(raw):
    """Use the live simulator's topology reader without requiring client certificates."""
    if not isinstance(raw, dict) or not isinstance(raw.get("ders", {}), dict):
        raise ValueError("Expected a topology object with a DER mapping")
    if "ders" not in raw and raw and "houses" not in raw:
        raise ValueError("Supply a generated topology with a ders mapping")
    aliases = {"wh": "water_heater", "bess": "battery", "appliances": "appliance"}
    devices = {}
    if not isinstance(raw.get("houses", {}), dict):
        raise ValueError("Expected a houses mapping")
    houses = {}
    for key, house in raw.get("houses", {}).items():
        if not isinstance(house, dict):
            raise ValueError(f"Invalid house {key}")
        houses[key] = dict(house)
    for key, device in raw.get("ders", {}).items():
        if not isinstance(device, dict) or not isinstance(device.get("model_params", {}), dict):
            raise ValueError(f"Invalid DER configuration for {key}")
        dtype = str(device.get("der_type") or device.get("appliance_role") or "battery").lower()
        params = device.get("model_params", {})
        entry = dict(device, der_type=aliases.get(dtype, dtype))
        if "rated_kvar" in params:
            entry.setdefault("rated_kvar", params["rated_kvar"])
        devices[key] = entry
        hid = device.get("house_id") or device.get("bus")
        if hid:
            house = houses.setdefault(hid, {"bus": device["bus"]})
            house.setdefault("dhw_profile", {"enabled": True})
    # load_topology is path-based. Store just the input document in a private,
    # short-lived file, including for programmatically constructed test fleets.
    with tempfile.NamedTemporaryFile(mode="w", suffix=".json") as file:
        json.dump(dict(raw, houses=houses, ders=devices), file, allow_nan=False)
        file.flush()
        return load_topology(file.name, require_certs=False)


def build_feeder_context(
    feeder_path: Optional[str] = None,
    fleet_config: Optional[Dict[str, Any]] = None,
    steps: int = 288,
    step_seconds: int = 300,
    start_epoch: int = 1750032000,  # 2025-06-16T00:00:00Z
) -> FeederContext:
    """Build a common physical baseline. None selects the in-process synthetic feeder."""
    if feeder_path is not None:
        feeder_path = os.fspath(feeder_path)
    if feeder_path is not None and not os.path.isfile(feeder_path):
        raise FileNotFoundError(f"Invalid feeder path: {feeder_path}")
    if fleet_config is not None and not isinstance(fleet_config, dict):
        raise ValueError("Expected a fleet configuration object")
    n_steps, dt_s = int(steps), int(step_seconds)
    if n_steps <= 0 or dt_s <= 0:
        raise ValueError("Steps and step duration must be positive")

    zone = ZoneInfo((fleet_config or {}).get("timezone", "UTC"))
    timestamps = [datetime.fromtimestamp(start_epoch + i * dt_s, zone).strftime("%H:%M") for i in range(n_steps)]

    houses: Dict[str, HouseConfig] = {}
    asset_specs: List[Dict[str, Any]] = []

    compiled = None
    default_kv = 0.0 if feeder_path else 0.24
    if fleet_config is not None:
        topology = explorer_topology(fleet_config)
        houses = topology.houses
        for key, device in sorted(topology.ders.items()):
            params = device.model_params
            if device.volt_var_curve:
                params["volt_var_curve"] = device.volt_var_curve
            for rating in ("rated_kw", "rated_kvar", "s_rated_kva", "capacity_kwh"):
                if rating in params and (not math.isfinite(float(params[rating])) or float(params[rating]) < 0):
                    raise ValueError(f"Invalid {rating} for {key}")
            asset_specs.append(dict(
                der_id=key, bus=device.bus, house_id=device.effective_house_id,
                der_type=device.der_type, appliance_role=device.appliance_role,
                kv=device.kv, conn=device.conn, phases=device.phases,
                rated_kw=device.rated_kw, rated_kvar=device.rated_kvar, model_params=params,
            ))
    else:
        # Synthesize a balanced multi-home residential fleet when no fleet config is passed
        synth_kv = 0.0 if feeder_path else default_kv
        default_buses = ["671", "634", "645", "675", "652", "611"]
        if feeder_path:
            compiled = _compile_circuit(feeder_path)
            # Use actual service terminals. Spread synthesized homes over the
            # distinct phase conductors of multiphase loads.
            default_buses = []
            for terminal, conn, phases in _load_services(compiled).values():
                bus, *nodes = terminal.split(".")
                if phases == 1:
                    default_buses.append(terminal)
                else:
                    for i in range(phases):
                        other = nodes[(i + 1) % len(nodes)] if conn == "delta" else nodes[-1]
                        default_buses.append(f"{bus}.{nodes[i]}.{other}")
                if len(default_buses) >= 6:
                    break
            default_buses = list(dict.fromkeys(default_buses))[:6]
            if not default_buses:
                raise ValueError("No load terminals for the synthesized fleet. Supply a fleet config.")
        for i, bus in enumerate(default_buses):
            hid = f"house_{bus}"
            houses[hid] = HouseConfig(
                house_id=hid,
                bus=bus,
                load_name=bus,
                dhw_profile=DHWProfileConfig(enabled=True, bedrooms=2 + (i % 3), seed=house_seed(hid)),
            )
            # Every home has a DHW-coupled water heater + HVAC; alternate PV, BESS, EV, appliance
            asset_specs.append(
                {
                    "der_id": f"wh_{i+1:02d}",
                    "bus": bus,
                    "house_id": hid,
                    "der_type": "water_heater",
                    "appliance_role": "water_heater",
                    "kv": synth_kv,
                    "phases": 1,
                    "rated_kw": 4.5,
                    "rated_kvar": 0.0,
                    "model_params": {"rated_kw": 4.5},
                }
            )
            asset_specs.append(
                {
                    "der_id": f"hvac_{i+1:02d}",
                    "bus": bus,
                    "house_id": hid,
                    "der_type": "hvac",
                    "appliance_role": "hvac",
                    "kv": synth_kv,
                    "phases": 1,
                    "rated_kw": 3.5,
                    "rated_kvar": 0.0,
                    "model_params": {"rated_kw": 3.5},
                }
            )
            if i % 2 == 0:
                asset_specs.append(
                    {
                        "der_id": f"pv_{i+1:02d}",
                        "bus": bus,
                        "house_id": hid,
                        "der_type": "pv",
                        "appliance_role": "pv",
                        "kv": synth_kv,
                        "phases": 1,
                        "rated_kw": 7.2,
                        "rated_kvar": 3.2,
                        "model_params": {"rated_kw": 7.2, "s_rated_kva": 8.0},
                    }
                )
            if i % 2 == 0 or i == 1:
                asset_specs.append(
                    {
                        "der_id": f"bess_{i+1:02d}",
                        "bus": bus,
                        "house_id": hid,
                        "der_type": "battery",
                        "appliance_role": "battery",
                        "kv": synth_kv,
                        "phases": 1,
                        "rated_kw": 5.0,
                        "rated_kvar": 2.2,
                        "model_params": {"rated_kw": 5.0, "capacity_kwh": 13.5, "soc_init": 0.55},
                    }
                )
            if i % 3 == 0:
                asset_specs.append(
                    {
                        "der_id": f"cw_{i+1:02d}",
                        "bus": bus,
                        "house_id": hid,
                        "der_type": "appliance",
                        "appliance_role": "cw",
                        "kv": synth_kv,
                        "phases": 1,
                        "rated_kw": 1.2,
                        "rated_kvar": 0.0,
                        "model_params": {"rated_kw": 1.2},
                    }
                )

    # Resolve electrical terminals before constructing the baseline.
    dummy_assets = [
        DERAsset(
            der_id=s["der_id"],
            bus=s["bus"],
            house_id=s["house_id"],
            der_type=s["der_type"],
            appliance_role=s["appliance_role"],
            kv=s["kv"],
            phases=s["phases"],
            rated_kw=s["rated_kw"],
            rated_kvar=s["rated_kvar"],
            model_params=s["model_params"],
            conn=s.get("conn", ""),
        )
        for s in asset_specs
    ]
    backend = _HeadlessDSSBackend(feeder_path, dummy_assets, houses, dt_s, n_steps, start_epoch, compiled, zone.key)
    # Controllers use the same terminal voltage keys as the electrical solver.
    for spec, da in zip(asset_specs, dummy_assets):
        spec["bus"] = da.bus
        spec["kv"] = da.kv

    # Generate Option B shadow trajectories for houses that enable DHW.
    house_bundles: Dict[str, HouseDHWBundle] = {}
    house_uncoord_kw: Dict[str, List[float]] = {}
    disaggregated_houses: List[HouseConfig] = []

    specs_by_house = {}
    for spec in asset_specs:
        if not spec["rated_kw"]:
            continue
        specs_by_house.setdefault(spec["house_id"], []).append(
            (spec["der_type"], spec["appliance_role"], spec["model_params"]))
    for hid, hcfg in sorted(houses.items()):
        if not hcfg.dhw_profile.enabled:
            continue
        bundle = build_house_dhw_bundle(
            house_id=hid,
            dhw_cfg=hcfg.dhw_profile,
            step_seconds=dt_s,
            steps=n_steps, start_epoch=start_epoch, timezone=zone.key,
        )
        house_bundles[hid] = bundle
        member_specs = specs_by_house.get(hid, [])
        uncoord, _, _ = compute_house_uncoordinated_kw(
            der_specs=member_specs,
            bundle=bundle,
            step_seconds=dt_s,
            steps=n_steps,
            start_epoch=start_epoch,
        )
        house_uncoord_kw[hid] = uncoord
        if (backend.is_opendss and hid in backend._electrical.matched_houses
                and backend.prepare_disaggregated_load(hcfg.load_name)):
            disaggregated_houses.append(hcfg)

    ctx = FeederContext(
        feeder_path=feeder_path,
        feeder_name=backend.feeder_name,
        step_seconds=dt_s,
        steps=n_steps,
        start_epoch=start_epoch,
        timestamps=timestamps,
        houses=houses,
        house_bundles=house_bundles,
        house_uncoord_kw=house_uncoord_kw,
        disaggregated_houses=disaggregated_houses,
        asset_specs=asset_specs,
        backend=backend,
    )

    # Pre-solve 24h uncoordinated baseline once so all services share an identical baseline reference.
    base_assets = ctx.spawn_assets()
    base_by_id = {a.der_id: a for a in base_assets}
    for step_idx in range(n_steps):
        epoch_s = start_epoch + step_idx * dt_s
        der_p: Dict[str, float] = {}
        der_q: Dict[str, float] = {}
        for a in base_assets:
            if a.model is not None:
                a.model.compute_flexibility(step_idx, epoch_s, dt_s, "baseline")
                out = natural_step(a.model, dt_s, epoch_s)
                der_p[a.der_id] = float(out.actual_kw)
                der_q[a.der_id] = float(out.actual_kvar)
            else:
                der_p[a.der_id] = 0.0
                der_q[a.der_id] = 0.0
        snap = backend.solve(step_idx, der_p, der_q, base_by_id, ctx.load_updates_for_step(step_idx))
        ctx.base_kw.append(snap.substation_kw)
        ctx.base_v_min_pu.append(snap.v_min_pu)
        ctx.base_v_med_pu.append(snap.v_med_pu)
        ctx.base_v_max_pu.append(snap.v_max_pu)
        ctx.base_bus_pu.append(snap.bus_pu)

    return ctx
