"""Base interface, schema definitions, and headless FeederContext for Grid Service Explorer."""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime
from zoneinfo import ZoneInfo
import math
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
    _PHYSICS_PARAM_KEYS,
    _DEFAULT_RATED_KW_BY_TYPE,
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
    effective_appliance_role,
    effective_house_id_for_der,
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
            n_homes = max(4, len(houses) or len(all_buses))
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
    ) -> StepSnapshot:
        if self.is_opendss:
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

        # Graceful LinDistFlow synthetic feeder fallback when no OpenDSS DSS is available
        base_kw = self._synthetic_base_kw[step_idx % len(self._synthetic_base_kw)]
        net_der_inject_kw = sum(der_p_kw.values())
        substation_kw = max(0.0, base_kw - net_der_inject_kw)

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
            model = create_der_model(eff_type, params)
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
        if isinstance(m, EVModel):
            return m.bounds(epoch_s, self.step_seconds)
        if isinstance(m, BatteryStorageModel):
            return (-round(m.max_charge_kw(self.step_seconds), 3), round(m.max_discharge_kw(self.step_seconds), 3))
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
                s_lim = max(a.rated_kw, math.hypot(a.rated_kw, a.rated_kvar))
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
        clamped_obj = [round(max(0.0, min(100.0, float(x))), 2) for x in obj_pct]
        mean_obj = round(sum(clamped_obj) / max(1, len(clamped_obj)), 2)
        worst_obj = round(min(clamped_obj) if clamped_obj else 0.0, 2)
        worst_step = clamped_obj.index(min(clamped_obj)) if clamped_obj else 0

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
                "worst_attainment_pct": worst_obj,
                "worst_step": worst_step,
                "voltage_violation_steps": sum(1 for s in v_sev if s == 2),
                "voltage_warn_steps": sum(1 for s in v_sev if s == 1),
                "thermal_violation_steps": sum(1 for s in t_sev if s == 2),
                "clamp_steps": sum(1 for s in c_sev if s == 2),
            },
            "series": {
                "timestamps": list(self.timestamps),
                "base_kw": [round(float(x), 3) for x in self.base_kw],
                "algo_kw": [round(float(x), 3) for x in algo_kw],
                "target_kw": [round(float(x), 3) for x in target_kw],
                "v_min_pu": [round(float(x), 5) for x in v_min_pu],
                "v_med_pu": [round(float(x), 5) for x in v_med_pu],
                "v_max_pu": [round(float(x), 5) for x in v_max_pu],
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
        if not isinstance(raw, dict):
            return resolved
        for p in self.PARAM_SCHEMA:
            if p.key not in raw or raw[p.key] is None:
                continue
            try:
                val = float(raw[p.key])
            except (TypeError, ValueError):
                continue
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


def build_feeder_context(
    feeder_path: Optional[str] = None,
    fleet_config: Optional[Dict[str, Any]] = None,
    steps: int = 288,
    step_seconds: int = 300,
    start_epoch: int = 1750032000,  # 2025-06-16T00:00:00Z
) -> FeederContext:
    """Construct a headless OpenDSS + 100% dhw-event-gen FeederContext with baseline pre-solve."""
    n_steps = max(4, int(steps))
    dt_s = max(60, int(step_seconds))

    zone = ZoneInfo((fleet_config or {}).get("timezone", "UTC"))
    timestamps = [datetime.fromtimestamp(start_epoch + i * dt_s, zone).strftime("%H:%M") for i in range(n_steps)]

    houses: Dict[str, HouseConfig] = {}
    asset_specs: List[Dict[str, Any]] = []

    raw_houses = (fleet_config or {}).get("houses") if isinstance(fleet_config, dict) else None
    raw_ders = (fleet_config or {}).get("ders") if isinstance(fleet_config, dict) else None
    default_kv = float((fleet_config or {}).get("default_kv", 0.0 if feeder_path else 0.24))
    compiled = None

    if isinstance(raw_houses, dict):
        for hid, hdata in sorted(raw_houses.items()):
            if not isinstance(hdata, dict):
                continue
            bus = str(hdata.get("bus") or hid).strip()
            load_name = str(hdata.get("load_name") or bus).strip()
            dhw_cfg = DHWProfileConfig.from_dict(hdata.get("dhw_profile"), enabled_default=True)
            dhw_cfg.enabled = True  # Enforce 100% dhw-event-gen across all residential homes
            houses[hid] = HouseConfig(house_id=hid, bus=bus, load_name=load_name, dhw_profile=dhw_cfg)

    if isinstance(raw_ders, dict) and raw_ders:
        for der_id, ddata in sorted(raw_ders.items()):
            if not isinstance(ddata, dict):
                continue
            bus = str(ddata.get("bus") or "").strip()
            if not bus:
                raise ValueError(f"Missing bus for DER {der_id}")
            hid = effective_house_id_for_der(bus, str(ddata.get("house_id") or ""))
            dtype = str(ddata.get("der_type") or "battery").strip().lower()
            original_type = dtype
            if dtype == "bess":
                dtype = "battery"
            elif dtype == "wh":
                dtype = "water_heater"
            elif dtype in ("appliances", "cw", "dw", "dryer"):
                dtype = "appliance"
            role = effective_appliance_role(original_type if original_type in ("cw", "dw", "dryer") else dtype, str(ddata.get("appliance_role") or ""))
            default_kw = _DEFAULT_RATED_KW_BY_TYPE.get(role or dtype, 5.0)
            rated_kw = float(ddata.get("rated_kw", (ddata.get("model_params") or {}).get("rated_kw", default_kw)))
            rated_kvar = float(ddata.get("rated_kvar") or round(rated_kw * 0.44, 3))
            mparams = dict(ddata.get("model_params") or {})
            mparams.update({k: ddata[k] for k in _PHYSICS_PARAM_KEYS if ddata.get(k) is not None})
            mparams.setdefault("rated_kw", rated_kw)
            if dtype == "pv":
                mparams.setdefault("s_rated_kva", max(rated_kw * 1.1, math.hypot(rated_kw, rated_kvar)))
            asset_specs.append(
                {
                    "der_id": str(der_id),
                    "bus": bus,
                    "house_id": hid,
                    "der_type": dtype,
                    "appliance_role": role,
                    "kv": float(ddata.get("kv", default_kv)),
                    "conn": str(ddata.get("conn") or ddata.get("connection") or ""),
                    "phases": int(ddata.get("phases") or 1),
                    "rated_kw": rated_kw,
                    "rated_kvar": rated_kvar,
                    "model_params": mparams,
                }
            )
            if hid not in houses:
                seed_val = 42 + (abs(hash(hid)) % 10000)
                houses[hid] = HouseConfig(
                    house_id=hid,
                    bus=bus,
                    load_name=bus,
                    dhw_profile=DHWProfileConfig(enabled=True, seed=seed_val),
                )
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
                dhw_profile=DHWProfileConfig(enabled=True, bedrooms=2 + (i % 3), seed=42 + i),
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

    # Instantiate headless OpenDSS backend (or synthetic fallback if no DSS file)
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

    # Generate 100% dhw-event-gen bundles & Option B uncoordinated load per house
    house_bundles: Dict[str, HouseDHWBundle] = {}
    house_uncoord_kw: Dict[str, List[float]] = {}
    disaggregated_houses: List[HouseConfig] = []

    specs_by_house = {}
    for spec in asset_specs:
        specs_by_house.setdefault(spec["house_id"], []).append(
            (spec["der_type"], spec["appliance_role"], spec["model_params"]))
    for hid, hcfg in sorted(houses.items()):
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
                out = a.model.step(dt_s, epoch_s, "baseline", scheduled_kw=0.0, dr_shed_active=False)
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
