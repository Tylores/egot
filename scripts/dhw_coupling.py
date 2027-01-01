#!/usr/bin/env python3
"""House-level ``dhw-event-gen`` schedule caching, DER physics coupling, and Option B disaggregation.

Couples ``Tylores/dhw-event-gen`` (stochastic NREL/Building America residential
hot-water draw & wet/dry appliance event generator) to ``scripts/der_models.py``
and ``scripts/egot_sim.py`` while preserving zero mutation of source OpenDSS /
SMART-DS ``.csv`` load-shape files.
"""

from __future__ import annotations

from bisect import bisect_right
from dataclasses import dataclass, field
import math
from typing import Any, Dict, List, Optional, Tuple

from der_models import (
    CycleApplianceModel,
    DERPhysicalModel,
    ETPThermalModel,
    create_der_model,
    default_appliance_cycle_kw,
    fahrenheit_to_celsius,
)

DHW_CONTROLLABLE_ROLES: Tuple[str, ...] = ("water_heater", "cw", "dw", "dryer")

_REF_DATA_CACHE: Any = None
_SCHEDULE_CACHE: Dict[Tuple[Any, ...], Any] = {}


@dataclass
class DHWProfileConfig:
    """House-level configuration for ``dhw_event_gen.GeneratorConfig``."""

    enabled: bool = True
    bedrooms: int = 3
    climate_location: str = "Denver Intl AP, CO"
    tank_temp_f: float = 130.0
    mixed_temp_f: float = 110.0
    start_day: int = 180
    num_days: int = 1
    seed: int = 42
    include_dryer: bool = True
    dryer_delay_min: float = 10.0
    dryer_duration_min: float = 45.0

    @classmethod
    def from_dict(cls, raw: Optional[Dict[str, Any]], enabled_default: bool = False) -> "DHWProfileConfig":
        if not isinstance(raw, dict):
            return cls(enabled=enabled_default)
        bedrooms = int(raw.get("bedrooms") or 3)
        bedrooms = max(1, min(6, bedrooms))
        climate = str(raw.get("climate_location") or "Denver Intl AP, CO").strip() or "Denver Intl AP, CO"
        tank_f = float(raw.get("tank_temp_f") or 130.0)
        mixed_f = float(raw.get("mixed_temp_f") or 110.0)
        if tank_f <= mixed_f:
            tank_f = mixed_f + 15.0
        start_day = max(1, min(365, int(raw.get("start_day") or 180)))
        num_days = max(1, int(raw.get("num_days") or 1))
        if start_day + num_days - 1 > 365:
            num_days = max(1, 366 - start_day)
        seed = int(raw.get("seed", 42) if raw.get("seed") is not None else 42)
        include_dryer = bool(raw.get("include_dryer", True))
        dryer_delay = max(0.0, float(raw.get("dryer_delay_min", 10.0) if raw.get("dryer_delay_min") is not None else 10.0))
        dryer_dur = max(5.0, float(raw.get("dryer_duration_min") or 45.0))
        enabled = bool(raw.get("enabled", True))
        return cls(
            enabled=enabled,
            bedrooms=bedrooms,
            climate_location=climate,
            tank_temp_f=tank_f,
            mixed_temp_f=mixed_f,
            start_day=start_day,
            num_days=num_days,
            seed=seed,
            include_dryer=include_dryer,
            dryer_delay_min=dryer_delay,
            dryer_duration_min=dryer_dur,
        )

    def to_dict(self) -> Dict[str, Any]:
        return {
            "enabled": self.enabled,
            "bedrooms": self.bedrooms,
            "climate_location": self.climate_location,
            "tank_temp_f": self.tank_temp_f,
            "mixed_temp_f": self.mixed_temp_f,
            "start_day": self.start_day,
            "num_days": self.num_days,
            "seed": self.seed,
            "include_dryer": self.include_dryer,
            "dryer_delay_min": self.dryer_delay_min,
            "dryer_duration_min": self.dryer_duration_min,
        }


@dataclass
class HouseConfig:
    """Topology house grouping DERs under a shared bus, OpenDSS Load, and DHW schedule."""

    house_id: str
    bus: str
    load_name: str
    dhw_profile: DHWProfileConfig = field(default_factory=lambda: DHWProfileConfig(enabled=False))


@dataclass
class HouseDHWBundle:
    """Resampled per-step hot-water draw series and appliance start-step triggers for one house."""

    house_id: str
    dhw_profile: DHWProfileConfig
    step_seconds: int
    steps: int
    timestamps: List[str]
    hot_volume_gal: List[float]
    mains_temp_f: List[float]
    start_steps_by_device: Dict[str, List[int]]
    appliance_events: List[Dict[str, Any]]


@dataclass
class OpenDSSLoadProfile:
    """Captured original OpenDSS Load rating and LoadShape multipliers prior to Option B disaggregation."""

    dss_name: str
    base_kw: float
    base_kvar: float
    shape_name: str
    pmult: List[float]
    interval_s: float
    use_actual: bool = False
    qmult: List[float] = field(default_factory=list)
    hours: List[float] = field(default_factory=list)

    def power_at(
        self, step_idx: int, step_seconds: int, start_day: int = 1, *, offset_s: int | None = None
    ) -> Tuple[float, float]:
        """Original kW and kvar. Fixed samples cover intervals, irregular points interpolate."""
        if not self.pmult:
            return self.base_kw, self.base_kvar
        n = len(self.pmult)
        period = self.hours[-1] * 3600 if self.hours else n * self.interval_s
        if offset_s is None:
            offset_s = (start_day - 1) * 86400 if period >= 7 * 86400 else 0
        elapsed = offset_s + step_idx * step_seconds
        if self.hours:
            hour = elapsed / 3600
            if hour > self.hours[-1] and period > 0:
                hour %= self.hours[-1]
            i = max(0, bisect_right(self.hours, hour) - 1)
            j = min(n - 1, i + 1)
            frac = max(0, hour - self.hours[i]) / (self.hours[j] - self.hours[i]) if i != j else 0
        else:
            i = j = int(elapsed // self.interval_s) % n
            frac = 0
        p = self.pmult[i] + frac * (self.pmult[j] - self.pmult[i])
        if self.qmult:
            q = self.qmult[i] + frac * (self.qmult[j] - self.qmult[i])
        else:
            q = 0.0 if self.use_actual else p
        return (p, q) if self.use_actual else (self.base_kw * p, self.base_kvar * q)

    def kw_at(self, step_idx: int, step_seconds: int, start_day: int = 1) -> float:
        return max(0.0, self.power_at(step_idx, step_seconds, start_day)[0])


def effective_house_id_for_der(bus: str, explicit_house_id: str = "") -> str:
    """Return a DER's explicit ``house_id``, falling back to ``bus`` when omitted."""
    hid = (explicit_house_id or "").strip()
    return hid if hid else (bus or "").strip()


def effective_appliance_role(der_type: str, appliance_role: str = "") -> str:
    """Resolve the canonical appliance/device role for a DER."""
    role = (appliance_role or "").strip().lower()
    if role:
        return role
    dtype = (der_type or "").strip().lower()
    if dtype in ("water_heater", "cw", "dw", "dryer", "pv", "battery", "hvac"):
        return dtype
    return ""


def is_dhw_controllable_role(role: str) -> bool:
    return (role or "").strip().lower() in DHW_CONTROLLABLE_ROLES


def clear_dhw_schedule_cache() -> None:
    """Clear the process-local ``(house_id, seed, ...)`` schedule cache (used in tests)."""
    _SCHEDULE_CACHE.clear()


def _get_reference_data() -> Any:
    global _REF_DATA_CACHE
    if _REF_DATA_CACHE is None:
        from dhw_event_gen import load_reference_data

        _REF_DATA_CACHE = load_reference_data()
    return _REF_DATA_CACHE


def get_or_generate_house_schedule(
    house_id: str,
    dhw_cfg: DHWProfileConfig,
    total_horizon_s: int,
) -> Any:
    """Return one coherent ``dhw_event_gen`` ``EventScheduleResult`` cached per ``(house_id, seed, ...)``."""
    from dhw_event_gen import GeneratorConfig, generate_event_schedule

    horizon_days = max(1, int(math.ceil(max(1, int(total_horizon_s)) / 86400.0)))
    eff_days = max(int(dhw_cfg.num_days), horizon_days)
    eff_days = min(eff_days, max(1, 366 - int(dhw_cfg.start_day)))

    cache_key = (
        str(house_id),
        int(dhw_cfg.seed),
        int(dhw_cfg.bedrooms),
        str(dhw_cfg.climate_location),
        round(float(dhw_cfg.tank_temp_f), 3),
        round(float(dhw_cfg.mixed_temp_f), 3),
        int(dhw_cfg.start_day),
        int(eff_days),
        bool(dhw_cfg.include_dryer),
        round(float(dhw_cfg.dryer_delay_min), 3),
        round(float(dhw_cfg.dryer_duration_min), 3),
    )
    if cache_key not in _SCHEDULE_CACHE:
        gen_cfg = GeneratorConfig(
            bedrooms=int(dhw_cfg.bedrooms),
            tank_temp_f=float(dhw_cfg.tank_temp_f),
            mixed_temp_f=float(dhw_cfg.mixed_temp_f),
            climate_location=str(dhw_cfg.climate_location),
            start_day=int(dhw_cfg.start_day),
            num_days=int(eff_days),
            seed=int(dhw_cfg.seed),
            include_dryer=bool(dhw_cfg.include_dryer),
            dryer_delay_min=float(dhw_cfg.dryer_delay_min),
            dryer_duration_min=float(dhw_cfg.dryer_duration_min),
        )
        _SCHEDULE_CACHE[cache_key] = generate_event_schedule(
            gen_cfg, ref_data=_get_reference_data()
        )
    return _SCHEDULE_CACHE[cache_key]


def build_house_dhw_bundle(
    house_id: str,
    dhw_cfg: DHWProfileConfig,
    step_seconds: int,
    steps: int,
) -> HouseDHWBundle:
    """Resample ``dhw-event-gen`` hot-water draws and extract ``cw``/``dw``/``dryer`` start steps."""
    from dhw_event_gen import extract_appliance_start_times, resample_schedule_to_timeseries

    dt_s = max(1, int(step_seconds))
    n_steps = max(1, int(steps))
    result = get_or_generate_house_schedule(house_id, dhw_cfg, dt_s * n_steps)

    ts_df = resample_schedule_to_timeseries(result, timestep_sec=dt_s)
    if ts_df.empty:
        return HouseDHWBundle(
            house_id=house_id,
            dhw_profile=dhw_cfg,
            step_seconds=dt_s,
            steps=n_steps,
            timestamps=["" for _ in range(n_steps)],
            hot_volume_gal=[0.0 for _ in range(n_steps)],
            mains_temp_f=[58.0 for _ in range(n_steps)],
            start_steps_by_device={"cw": [], "dw": [], "dryer": []},
            appliance_events=[],
        )

    t0 = ts_df["timestamp"].iloc[0]
    raw_ts = [ts.isoformat() for ts in ts_df["timestamp"]]
    raw_hot = [round(max(0.0, float(v)), 5) for v in ts_df["hot_volume_gal"]]
    raw_mains = [round(float(v), 3) for v in ts_df["mains_temp_f"]]

    # Tile cleanly if steps exceed the generated day count (e.g. near day 365).
    timestamps = [raw_ts[i % len(raw_ts)] for i in range(n_steps)]
    hot_vol = [raw_hot[i % len(raw_hot)] for i in range(n_steps)]
    mains_f = [raw_mains[i % len(raw_mains)] for i in range(n_steps)]

    app_df = extract_appliance_start_times(result)
    starts_by_dev: Dict[str, List[int]] = {"cw": [], "dw": [], "dryer": []}
    events: List[Dict[str, Any]] = []

    if not app_df.empty:
        for _, row in app_df.iterrows():
            dev = str(row["device"]).strip().lower()
            if dev not in starts_by_dev:
                continue
            start_dt = row["start_time"]
            end_dt = row["end_time"]
            dur_s = max(float(dt_s), float(row["duration_sec"]))
            st_step = int(max(0.0, (start_dt - t0).total_seconds()) // dt_s)
            if st_step >= n_steps:
                continue
            # Ensure visual timeline span reflects actual cycle duration in steps.
            default_stages = len(
                default_appliance_cycle_kw(
                    dev,
                    step_seconds=dt_s,
                    dryer_duration_min=dhw_cfg.dryer_duration_min,
                )
            )
            dur_steps = max(default_stages, int(math.ceil(dur_s / float(dt_s))))
            en_step = min(n_steps, st_step + max(1, dur_steps))
            starts_by_dev[dev].append(st_step)
            events.append(
                {
                    "load_id": str(row["load_id"]),
                    "device": dev,
                    "start_step": st_step,
                    "end_step": en_step,
                    "start_time": start_dt.isoformat(),
                    "end_time": end_dt.isoformat() if end_dt is not None else "",
                    "duration_min": round(max(dur_s, dur_steps * dt_s) / 60.0, 2),
                    "hot_volume_gal": round(float(row["hot_volume_gal"]), 3),
                }
            )

    for dev in starts_by_dev:
        starts_by_dev[dev].sort()
    events.sort(key=lambda e: (int(e["start_step"]), str(e["device"])))

    return HouseDHWBundle(
        house_id=house_id,
        dhw_profile=dhw_cfg,
        step_seconds=dt_s,
        steps=n_steps,
        timestamps=timestamps,
        hot_volume_gal=hot_vol,
        mains_temp_f=mains_f,
        start_steps_by_device=starts_by_dev,
        appliance_events=events,
    )


def attach_house_dhw_to_model(
    model: Optional[DERPhysicalModel],
    der_type: str,
    appliance_role: str,
    model_params: Dict[str, Any],
    bundle: HouseDHWBundle,
    step_seconds: int,
    disaggregated: bool = True,
) -> bool:
    """Wire a house's shared ``HouseDHWBundle`` into a DER's physical model.

    Returns ``True`` if the DER is a DHW-coupled controllable load
    (``water_heater``, ``cw``, ``dw``, ``dryer``) participating in Option B
    base-load disaggregation.
    """
    if model is None:
        return False
    role = effective_appliance_role(der_type, appliance_role)

    if isinstance(model, ETPThermalModel) and role == "water_heater":
        if "t_min_c" not in model_params and "t_max_c" not in model_params:
            setpoint_c = fahrenheit_to_celsius(bundle.dhw_profile.tank_temp_f)
            model.t_max_c = round(setpoint_c + 0.8, 3)
            model.t_min_c = round(setpoint_c - 3.2, 3)
            if "t_init_c" not in model_params:
                model.t_in_c = round(setpoint_c - 0.4, 3)
        model.disaggregated = bool(disaggregated)
        model.set_dhw_timeseries(
            bundle.hot_volume_gal,
            bundle.mains_temp_f,
            reset_standby="thermostat_on" not in model_params,
        )
        return True

    if isinstance(model, CycleApplianceModel) and role in ("cw", "dw", "dryer"):
        model.appliance_role = role
        model.disaggregated = bool(disaggregated)
        if "cycle_kw" not in model_params or not model_params.get("cycle_kw"):
            rated_ovr = (
                float(model_params["rated_kw"])
                if "rated_kw" in model_params and model_params["rated_kw"] is not None
                else None
            )
            model.cycle_kw = default_appliance_cycle_kw(
                role,
                rated_kw=rated_ovr,
                step_seconds=step_seconds,
                dryer_duration_min=bundle.dhw_profile.dryer_duration_min,
            )
            model.rated_kw = max(model.cycle_kw) if model.cycle_kw else model.rated_kw
        model.set_scheduled_starts(bundle.start_steps_by_device.get(role, []))
        return True

    return False


def compute_house_uncoordinated_kw(
    der_specs: List[Tuple[str, str, Dict[str, Any]]],
    bundle: HouseDHWBundle,
    step_seconds: int,
    steps: int,
    start_epoch: int = 1750000000,
) -> Tuple[List[float], Dict[str, List[float]], List[float]]:
    """Run an uncoordinated shadow pass of a house's DHW/appliance DERs to compute ``P_der_uncoord(t)``.

    ``der_specs`` is a list of ``(der_type, appliance_role, model_params)`` tuples.
    Returns ``(total_uncoord_kw, device_kw_by_role, tank_temp_c)``, where all power
    arrays are non-negative consumption magnitudes (``kW >= 0``).
    """
    n_steps = max(1, int(steps))
    dt_s = max(1, int(step_seconds))
    total_kw = [0.0 for _ in range(n_steps)]
    device_kw: Dict[str, List[float]] = {
        role: [0.0 for _ in range(n_steps)] for role in DHW_CONTROLLABLE_ROLES
    }
    tank_temp_c: List[float] = []

    shadow_models: List[Tuple[str, DERPhysicalModel]] = []
    for der_type, app_role, raw_params in der_specs:
        role = effective_appliance_role(der_type, app_role)
        if not is_dhw_controllable_role(role):
            continue
        params = dict(raw_params)
        params["step_seconds"] = dt_s
        params["dryer_duration_min"] = bundle.dhw_profile.dryer_duration_min
        eff_type = "appliance" if role in ("cw", "dw", "dryer") else "water_heater"
        model = create_der_model(eff_type, params)
        if model is None:
            continue
        if attach_house_dhw_to_model(
            model=model,
            der_type=eff_type,
            appliance_role=role,
            model_params=params,
            bundle=bundle,
            step_seconds=dt_s,
            disaggregated=True,
        ):
            shadow_models.append((role, model))

    for step_idx in range(n_steps):
        epoch_s = int(start_epoch) + step_idx * dt_s
        wh_temps: List[float] = []
        for role, model in shadow_models:
            model.compute_flexibility(
                step_idx=step_idx,
                epoch_s=epoch_s,
                dt_s=dt_s,
                scenario="baseline",
            )
            out = model.step(
                dt_s=dt_s,
                epoch_s=epoch_s,
                scenario="baseline",
                scheduled_kw=0.0,
                dr_shed_active=False,
            )
            # out.actual_kw <= 0 for disaggregated loads consuming from the grid.
            consumed_kw = max(0.0, -float(out.actual_kw))
            total_kw[step_idx] = round(total_kw[step_idx] + consumed_kw, 4)
            device_kw[role][step_idx] = round(device_kw[role][step_idx] + consumed_kw, 4)
            if role == "water_heater" and "t_in_c" in out.internal_state:
                wh_temps.append(float(out.internal_state["t_in_c"]))
        if wh_temps:
            tank_temp_c.append(round(sum(wh_temps) / len(wh_temps), 3))

    return total_kw, device_kw, tank_temp_c


def capture_opendss_loads(dss: Any, default_step_s: int = 300) -> Dict[str, OpenDSSLoadProfile]:
    """Snapshot all active-circuit OpenDSS Loads and their LoadShape multipliers (read-only on CSVs)."""
    shapes = {}
    for sname in dss.LoadShape.AllNames() or []:
        if not sname or sname.lower() == "none":
            continue
        shape = dss.LoadShape
        shape.Name(sname)
        n = shape.Npts()
        if not n:
            continue
        p = list(shape.PMult())
        q = list(shape.QMult())
        # DSS C-API returns a single zero for an absent array.
        if q == [0.0] and (n > 1 or not dss.Properties.Value("QMult").strip()):
            q = []
        interval = float(shape.SInterval())
        hours = list(shape.TimeArray()) if interval == 0 else []
        if len(p) != n or (q and len(q) != n) or (interval == 0 and len(hours) != n):
            raise ValueError(f"Malformed loadshape {sname}")
        if not all(math.isfinite(v) for seq in (p, q, hours, [interval]) for v in seq):
            raise ValueError(f"Non-finite loadshape {sname}")
        if interval < 0 or (hours and hours[0] < 0) or any(a >= b for a, b in zip(hours, hours[1:])):
            raise ValueError(f"Invalid time coordinates in loadshape {sname}")
        shapes[sname.lower()] = (p, q, interval, hours, shape.UseActual())

    profiles: Dict[str, OpenDSSLoadProfile] = {}
    for lname in dss.Loads.AllNames() or []:
        if not lname or lname.lower() == "none":
            continue
        dss.Loads.Name(lname)
        base_kw = float(dss.Loads.kW())
        base_kvar = float(dss.Loads.kvar())
        shape_ref = str(dss.Loads.Yearly() or dss.Loads.Daily() or "").strip()
        pmult_vals, qmult, int_s, hours, use_actual = shapes.get(
            shape_ref.lower(), ([], [], default_step_s, [], False)
        )
        profiles[lname.lower()] = OpenDSSLoadProfile(
            dss_name=lname,
            base_kw=base_kw,
            base_kvar=base_kvar,
            shape_name=shape_ref,
            pmult=pmult_vals,
            interval_s=int_s,
            hours=hours,
            use_actual=use_actual,
            qmult=qmult,
        )
    return profiles
