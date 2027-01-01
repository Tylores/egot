#!/usr/bin/env python3
"""House-level ``dhw-event-gen`` schedule caching, DER physics coupling, and Option B disaggregation.

Couples ``Tylores/dhw-event-gen`` (stochastic NREL/Building America residential
hot-water draw & wet/dry appliance event generator) to ``scripts/der_models.py``
and ``scripts/egot_sim.py`` while preserving zero mutation of source OpenDSS /
SMART-DS ``.csv`` load-shape files.
"""

from __future__ import annotations

from bisect import bisect_right
from collections import OrderedDict, deque
from dataclasses import dataclass, field, replace
from datetime import datetime, timedelta
from functools import lru_cache
from zoneinfo import ZoneInfo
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
_SCHEDULE_LIMIT = 32
_SCHEDULE_CACHE = OrderedDict()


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
    timestamps: Tuple[str, ...]
    hot_volume_gal: List[float]
    mains_temp_f: List[float]
    start_steps_by_device: Dict[str, List[int]]
    appliance_events: List[Dict[str, Any]]
    shadow_hot: List[float] = field(default_factory=list)
    shadow_kw: Dict[str, List[float]] = field(default_factory=dict)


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
    _calendar.cache_clear()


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
        if len(_SCHEDULE_CACHE) > _SCHEDULE_LIMIT:
            _SCHEDULE_CACHE.popitem(last=False)
    _SCHEDULE_CACHE.move_to_end(cache_key)
    return _SCHEDULE_CACHE[cache_key]


@lru_cache(maxsize=4)
def _calendar(start_epoch, steps, dt, zone):
    """Share immutable calendar coordinates across homes on the same feeder."""
    times = tuple(datetime.fromtimestamp(start_epoch + i * dt, zone) for i in range(steps))
    return times, tuple(t.isoformat() for t in times)


def build_house_dhw_bundle(
    house_id: str,
    dhw_cfg: DHWProfileConfig,
    step_seconds: int,
    steps: int,
    start_epoch: Optional[int] = None,
    timezone: str = "UTC",
) -> HouseDHWBundle:
    """Place generator wall-time events on the same absolute intervals as the feeder."""
    from dhw_event_gen import extract_appliance_start_times, resample_schedule_to_timeseries

    zone = ZoneInfo(timezone)
    dt = int(step_seconds)
    if dt <= 0 or steps <= 0:
        raise ValueError("Expected positive DHW timestep and horizon")
    if start_epoch is None:
        start_epoch = int(
            (datetime(2007, 1, 1, tzinfo=zone) + timedelta(days=dhw_cfg.start_day - 1)).timestamp()
        )
    times, timestamps = _calendar(start_epoch, steps, dt, zone)
    last = datetime.fromtimestamp(start_epoch + steps * dt - 1, zone).date()
    hot = [0.0] * steps
    mains = [58.0] * steps
    starts = {"cw": [], "dw": [], "dryer": []}
    events = []
    day = times[0].date()
    while day <= last:
        # The reference calendar is non-leap. Repeat Feb 28 on leap day.
        ref = day.replace(year=2007, day=28 if (day.month, day.day) == (2, 29) else day.day)
        cfg = replace(dhw_cfg, start_day=ref.timetuple().tm_yday, num_days=1)
        result = get_or_generate_house_schedule(house_id, cfg, 86400)
        ts = resample_schedule_to_timeseries(result, timestep_sec=3600)
        if not ts.empty:
            for i, instant in enumerate(times):
                if instant.date() == day:
                    mains[i] = float(ts["mains_temp_f"].iloc[instant.hour % len(ts)])

        def offset(stamp):
            local = datetime.combine(day, stamp.time(), zone)
            return local.timestamp() - start_epoch

        fills = {}
        for row in result.events_df.itertuples():
            if row.start_time.date() != ref:
                continue
            begin = offset(row.start_time)
            end = begin + row.duration_sec
            for i in range(max(0, math.floor(begin / dt)), min(steps, math.ceil(end / dt))):
                seconds = min(end, (i + 1) * dt) - max(begin, i * dt)
                volume = seconds * row.flow_rate_hot_gpm / 60
                hot[i] += volume
                fills.setdefault(row.load_id, []).append((i, volume))

        for row in extract_appliance_start_times(result).itertuples():
            role = row.device.lower()
            if role not in starts or row.start_time.date() != ref:
                continue
            begin = offset(row.start_time)
            idx = math.floor(begin / dt)
            if not 0 <= idx < steps:
                continue
            stages = len(
                default_appliance_cycle_kw(role, step_seconds=dt, dryer_duration_min=cfg.dryer_duration_min)
            )
            starts[role].append(idx)
            events.append(
                {
                    "load_id": row.load_id,
                    "device": role,
                    "start_step": idx,
                    "end_step": min(steps, idx + stages),
                    "start_time": datetime.fromtimestamp(start_epoch + begin, zone).isoformat(),
                    "end_time": datetime.fromtimestamp(
                        start_epoch + begin + row.duration_sec, zone
                    ).isoformat(),
                    "duration_min": stages * dt / 60,
                    "hot_volume_gal": float(row.hot_volume_gal),
                    "fills": fills.get(row.load_id, []),
                }
            )
        day += timedelta(days=1)

    for indices in starts.values():
        indices.sort()
    events.sort(key=lambda e: e["start_step"])
    return HouseDHWBundle(
        house_id, dhw_cfg, dt, steps, timestamps, hot, mains, starts, events
    )


class HouseEvents:
    """Mutable execution state, shared only within one house and one trajectory."""

    def __init__(self, bundle):
        self.bundle = bundle
        self.hot = bundle.hot_volume_gal.copy()
        self.cycles = {}
        self.dryer = None
        self.delay = math.ceil(bundle.dhw_profile.dryer_delay_min * 60 / bundle.step_seconds)

    def attach(self, model):
        model.events = self
        if not isinstance(model, CycleApplianceModel):
            return
        role = model.appliance_role
        if role == "dryer":
            self.dryer = model
        else:
            if role in self.cycles:
                raise ValueError(f"Ambiguous {role} event ownership in house {self.bundle.house_id}")
            queue = self.cycles[role] = deque()
            for event in self.bundle.appliance_events:
                if event["device"] != role:
                    continue
                stages = [0.0] * len(model.cycle_kw)
                for idx, gallons in event["fills"]:
                    self.hot[idx] -= gallons
                    stages[min(len(stages) - 1, idx - event["start_step"])] += gallons
                queue.append(stages)
        if self.dryer is not None and "cw" in self.cycles:
            self.dryer.set_scheduled_starts([])

    def run_stage(self, role, idx, stage, count):
        queue = self.cycles.get(role)
        if not queue:
            return
        self.hot[idx] += queue[0][stage]
        if stage == count - 1:
            queue.popleft()
            if role == "cw" and self.dryer and self.bundle.dhw_profile.include_dryer:
                release = idx + 1 + self.delay
                self.dryer.queue_start(release)

    def hot_gallons(self, idx):
        return max(0, self.hot[idx])


def reconcile_loads(houses, shadow, step, seconds, original):
    """Subtract the sum for each physical load once and report unreconciled energy."""
    groups = {}
    for house in houses:
        groups.setdefault(house.load_name.lower(), []).append(house)
    updates, warnings = {}, []
    for name, group in groups.items():
        demand = sum(shadow[h.house_id][step] for h in group)
        source = original(name, step, start_day=group[0].dhw_profile.start_day)
        updates[name] = max(0, source - demand)
        if demand > source:
            warnings.append(
                dict(
                    step=step,
                    load_name=name,
                    orig_kw=source,
                    der_uncoord_kw=demand,
                    house_ids=[h.house_id for h in group],
                    clamped_kw=0,
                    mismatch_kwh=(demand - source) * seconds / 3600,
                )
            )
    return updates, warnings


def attach_house_dhw_to_model(
    model: Optional[DERPhysicalModel],
    der_type: str,
    appliance_role: str,
    model_params: Dict[str, Any],
    bundle: HouseDHWBundle,
    step_seconds: int,
    disaggregated: bool = True,
    events: Optional[HouseEvents] = None,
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
        model.delivery_c = fahrenheit_to_celsius(bundle.dhw_profile.tank_temp_f)
        model.disaggregated = bool(disaggregated)
        model.set_dhw_timeseries(
            bundle.hot_volume_gal,
            bundle.mains_temp_f,
            reset_standby="thermostat_on" not in model_params,
        )
        if events is not None:
            events.attach(model)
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
        if events is not None:
            events.attach(model)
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

    events = HouseEvents(bundle)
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
            disaggregated=True, events=events,
        ):
            shadow_models.append((role, model))

    shadow_models.sort(key=lambda item: item[0] == "water_heater")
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
            total_kw[step_idx] += consumed_kw
            device_kw[role][step_idx] += consumed_kw
            if role == "water_heater" and "t_in_c" in out.internal_state:
                wh_temps.append(float(out.internal_state["t_in_c"]))
        if wh_temps:
            tank_temp_c.append(round(sum(wh_temps) / len(wh_temps), 3))

    # Freeze the reference before any controlled run. Deferred loads and fills
    # can then diverge without changing the reference clock.
    bundle.shadow_hot = events.hot.copy()
    bundle.shadow_kw = device_kw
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
