#!/usr/bin/env python3
"""Physics-based residential DER state models for IEEE 2030.5 ESI co-simulation.

Provides discrete-time physical state models for five residential DER classes:
  1. Thermostatically Controlled Loads (``water_heater``, ``hvac``) — 1st-order
     Equivalent Thermal Parameter (ETP) model with hysteresis deadband, dynamic
     thermal-headroom sheddable duration, and emergent post-DR thermal rebound.
  2. Battery Energy Storage (``battery``) — state-of-charge (SoC) integrator
     with asymmetric charge/discharge efficiencies and dynamic power/energy
     clamping within ``[soc_min, soc_max]``.
  3. Solar PV Inverter (``pv``) — simulated-clock solar irradiance profile
     ``P_avail(t)`` with IEEE 1547-2018 apparent-power circle constraint
     ``|Q| <= sqrt(S_rated^2 - P^2)`` during Volt-Var ``CurveType=11`` operation.
  4. Cycle-Based Deferrable Appliances (``appliance``) — discrete multi-step
     load cycle profile (e.g., washer/dryer/dishwasher stages) tracking active
     cycle stage and its one-interval energy requirement.

  5. Plug-in EV with departure constraints and optional V2G.

Sign Convention (consistent with scripts/egot_sim.py & internal/operator)
=========================================================================
  - Active power ``kW`` > 0 : net generation / injection (or positive DR load relief)
  - Active power ``kW`` < 0 : net load consumption / charging from grid
  - Reactive power ``kvar`` > 0 : capacitive injection (boosts bus voltage)
  - Reactive power ``kvar`` < 0 : inductive absorption (reduces bus voltage)
"""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime, timedelta
from zoneinfo import ZoneInfo
import math
from typing import Any, Callable, Dict, List, Optional, Tuple


def reservation_wh(kw: float, seconds: int) -> int:
    """Signed, whole Wh for the constant power of this reservation only."""
    if type(seconds) is not int or not 0 < seconds <= 0xFFFFFFFF or not math.isfinite(kw):
        raise ValueError("Invalid reservation power or duration")
    return round(kw * 1000 * seconds / 3600)


@dataclass
class DERFlexibility:
    """ESI-facing capability envelope computed from internal physical state."""

    bid_kw: float               # Signed kW for FlowReservationRequest (+ inject, - load)
    energy_wh: int              # Signed Wh for FlowReservationRequest.energyRequested
    duration_s: int             # Duration (s) of this reservation
    sheddable_kw: float         # Non-negative sheddable kW for /edev/{id}/lsl
    availability_duration_s: int
    baseline_kw: float          # Uncoordinated physical power (+ inject, - load)


@dataclass
class DERStepOutcome:
    """Physical execution outcome and withheld behind-the-meter state for one step."""

    actual_kw: float            # Signed kW applied to OpenDSS Generator (+ inject, - load)
    actual_kvar: float          # Signed kvar applied to OpenDSS Generator
    baseline_kw: float          # Uncoordinated physical kW without ESI control
    esi_bid_kw: float           # Signed kW bid exposed over IEEE 2030.5 FRQ (0 in baseline)
    internal_state: Dict[str, Any] = field(default_factory=dict)


    physical_kw: Optional[float] = None
    relief_kw: Optional[float] = None

    def __post_init__(self):
        if self.physical_kw is None:
            self.physical_kw = self.actual_kw
        if self.relief_kw is None:
            self.relief_kw = self.physical_kw - self.baseline_kw


class DERPhysicalModel:
    """Abstract base class for behind-the-meter DER physical state models."""

    der_type: str = "generic"

    def compute_flexibility(
        self,
        step_idx: int,
        epoch_s: int,
        dt_s: int,
        scenario: str,
    ) -> DERFlexibility:
        raise NotImplementedError

    def compute_reactive_kvar(
        self,
        p_kw: float,
        v_pu: float,
        curve_eval_fn: Callable[[float], float],
    ) -> float:
        del p_kw, v_pu
        return float(curve_eval_fn(1.0)) * 0.0

    def step(
        self,
        dt_s: int,
        epoch_s: int,
        scenario: str,
        scheduled_kw: Optional[float],
        dr_shed_active: bool,
        q_kvar: float = 0.0,
        esi_bid_kw: float = 0.0,
    ) -> DERStepOutcome:
        raise NotImplementedError


# ---------------------------------------------------------------------------
# 1. Thermostatically Controlled Loads (ETP: water_heater & hvac)
# ---------------------------------------------------------------------------


def fahrenheit_to_celsius(temp_f: float) -> float:
    """Convert temperature in degrees Fahrenheit to degrees Celsius."""
    return (float(temp_f) - 32.0) * (5.0 / 9.0)


class ETPThermalModel(DERPhysicalModel):
    """Exact first-order thermal model with an independent uncontrolled thermostat."""

    def __init__(self, der_type: str, params: Dict[str, Any]) -> None:
        self.der_type = der_type
        self.zone = ZoneInfo(params.get("timezone", "UTC"))
        self.tank_volume_gal = float(params.get("tank_volume_gal", 50))
        self.min_on_s = 60 * float(params.get("min_on_minutes", 0))
        self.min_off_s = 60 * float(params.get("min_off_minutes", 0))
        self._age = math.inf
        self.events = None
        is_wh = der_type == "water_heater"
        default_mode = "heating" if is_wh else "cooling"
        self.mode = str(params.get("thermal_mode", default_mode)).lower()
        self.is_heating = self.mode != "cooling"
        self.disaggregated = bool(params.get("disaggregated", False))

        if is_wh:
            self.rated_kw = float(params.get("rated_kw", 4.5))
            self.cop = float(params.get("cop", 0.98))
            self.r_degc_per_kw = float(params.get("r_degc_per_kw", 380.0))
            self.c_kwh_per_degc = float(params.get("c_kwh_per_degc", 0.22 * self.tank_volume_gal / 50))
            if (
                "tank_temp_f" in params
                and params["tank_temp_f"] is not None
                and "t_min_c" not in params
                and "t_max_c" not in params
            ):
                setpoint_c = fahrenheit_to_celsius(float(params["tank_temp_f"]))
                self.t_max_c = round(setpoint_c + 0.8, 3)
                self.t_min_c = round(setpoint_c - 3.2, 3)
                default_t_init = round(setpoint_c - 0.4, 3)
            else:
                self.t_min_c = float(params.get("t_min_c", 49.0))
                self.t_max_c = float(params.get("t_max_c", 54.0))
                default_t_init = 51.0
            self.t_amb_base_c = float(params.get("t_amb_c", 20.0))
            # Fallback continuous equivalent draw thermal loss (kW_th) when no explicit
            # dhw-event-gen time series is attached.
            self.water_draw_kw_th = float(params.get("water_draw_kw_th", 0.65))
        else:
            self.rated_kw = float(params.get("rated_kw", 3.5))
            self.cop = float(params.get("cop", 3.2))
            self.r_degc_per_kw = float(params.get("r_degc_per_kw", 2.2))
            self.c_kwh_per_degc = float(params.get("c_kwh_per_degc", 1.8))
            self.t_min_c = float(params.get("t_min_c", 21.5))
            self.t_max_c = float(params.get("t_max_c", 23.5))
            self.t_amb_base_c = float(params.get("t_amb_c", 32.0))
            self.water_draw_kw_th = 0.0
            default_t_init = 22.8

        self.t_in_c = float(params.get("t_init_c", default_t_init))
        self._explicit_thermostat_on = "thermostat_on" in params
        self.delivery_c = fahrenheit_to_celsius(params.get("tank_temp_f", 125.6))
        if (
            not all(
                math.isfinite(v) and v > 0
                for v in (
                    self.r_degc_per_kw,
                    self.c_kwh_per_degc,
                    self.tank_volume_gal,
                    self.rated_kw,
                    self.cop,
                )
            )
            or not self.t_min_c < self.t_max_c
            or not all(math.isfinite(v) and v >= 0 for v in (self.min_on_s, self.min_off_s))
        ):
            raise ValueError("Invalid thermal parameters")
        self.thermostat_on = bool(params.get("thermostat_on", self._natural_on_state(self.t_in_c, False)))
        self._shadow = (self.t_in_c, self.thermostat_on, self._age)
        self.was_shed = False
        self.rebound_active = False

        self._dhw_hot_gal: List[float] = []
        self._dhw_mains_f: List[float] = []
        self.has_dhw_schedule = False
        self._pending_step_idx: Optional[int] = None
        self._step_cursor: int = 0

        raw_draws = params.get("dhw_draws")
        if isinstance(raw_draws, list) and raw_draws:
            vols = [float(item[0]) for item in raw_draws]
            mains = [float(item[1]) for item in raw_draws]
            self.set_dhw_timeseries(vols, mains, reset_standby=not self._explicit_thermostat_on)

    def set_dhw_timeseries(
        self,
        hot_volume_gal: List[float],
        mains_temp_f: List[float],
        reset_standby: bool = True,
    ) -> None:
        """Attach a resampled ``dhw-event-gen`` ``(hot_volume_gal, mains_temp_f)`` series."""
        n = min(len(hot_volume_gal), len(mains_temp_f))
        self._dhw_hot_gal = [max(0.0, float(hot_volume_gal[i])) for i in range(n)]
        self._dhw_mains_f = [float(mains_temp_f[i]) for i in range(n)]
        self.has_dhw_schedule = n > 0
        self._pending_step_idx = None
        self._step_cursor = 0
        if self.has_dhw_schedule and reset_standby and not self._explicit_thermostat_on:
            # Start in physical thermostat standby unless already at/below T_min.
            self.thermostat_on = self.t_in_c <= self.t_min_c

        self._shadow = (self.t_in_c, self.thermostat_on, self._age)

    def _draw_sample_at(self, step_idx: int) -> Tuple[float, float]:
        if not self.has_dhw_schedule or not self._dhw_hot_gal:
            return 0.0, 58.0
        idx = max(0, min(int(step_idx), len(self._dhw_hot_gal) - 1))
        if self.events is not None and self.events.bundle.shadow_hot:
            return self.events.bundle.shadow_hot[idx], self._dhw_mains_f[idx]
        return self._dhw_hot_gal[idx], self._dhw_mains_f[idx]

    def compute_draw_kw_th(
        self,
        hot_volume_gal: float,
        mains_temp_f: float,
        dt_s: int,
    ) -> float:
        """Mean draw-only thermal power for a continuously mixed tank."""
        if dt_s <= 0:
            raise ValueError("Expected a positive timestep")
        fraction = -math.expm1(-max(0, hot_volume_gal) / self.tank_volume_gal)
        delta = max(0, self.t_in_c - fahrenheit_to_celsius(mains_temp_f))
        return self.c_kwh_per_degc * delta * fraction * 3600 / dt_s

    def ambient_temp_c(self, epoch_s: int) -> float:
        if self.der_type == "water_heater":
            return self.t_amb_base_c
        # Diurnal outdoor temperature wave peaking at ~15:00 feeder time
        local = datetime.fromtimestamp(epoch_s, tz=self.zone)
        hour = local.hour + local.minute / 60.0 + local.second / 3600
        return round(self.t_amb_base_c + 2.5 * math.sin(math.pi * (hour - 9.0) / 12.0), 3)

    def _natural_on_state(self, t_c: float, current_on: bool) -> bool:
        if self.is_heating:
            if t_c <= self.t_min_c:
                return True
            if t_c >= self.t_max_c:
                return False
            return current_on
        # Cooling mode
        if t_c >= self.t_max_c:
            return True
        if t_c <= self.t_min_c:
            return False
        return current_on

    def _headroom(self, epoch_s, on, fixed_draw):
        """Time to the deadband edge at constant ambient and equivalent draw."""
        target = self.t_max_c if on == self.is_heating else self.t_min_c
        if self._natural_on_state(self.t_in_c, on) != on:
            return 0
        heat = self.rated_kw * self.cop * (1 if self.is_heating else -1) if on else 0
        if fixed_draw is None:
            fixed_draw = 0 if self.has_dhw_schedule else self.water_draw_kw_th
        eq = self.ambient_temp_c(epoch_s) + self.r_degc_per_kw * (heat - fixed_draw)
        if not min(self.t_in_c, eq) < target < max(self.t_in_c, eq):
            return 0xFFFFFFFF
        h = self.r_degc_per_kw * self.c_kwh_per_degc * math.log((self.t_in_c - eq) / (target - eq))
        return int(h * 3600)

    def remaining_shed_headroom_s(self, epoch_s, q_draw_override_kw_th=None):
        return self._headroom(epoch_s, False, q_draw_override_kw_th)

    def remaining_on_headroom_s(self, epoch_s, q_draw_override_kw_th=None):
        return self._headroom(epoch_s, True, q_draw_override_kw_th)

    def _advance(self, state, epoch_s, seconds, volume, mains_f, force=None):
        """Integrate constant inputs, splitting at switches and lockout expiries."""
        if seconds <= 0:
            raise ValueError("Expected a positive timestep")
        temp, on, age = state
        c = self.c_kwh_per_degc
        ambient = self.ambient_temp_c(epoch_s)
        mains = fahrenheit_to_celsius(mains_f)
        draw_g = c * volume / self.tank_volume_gal * 3600 / seconds
        g = 1 / self.r_degc_per_kw + draw_g
        fixed = 0 if self.has_dhw_schedule else self.water_draw_kw_th
        source = ambient / self.r_degc_per_kw + draw_g * mains - fixed
        remaining = seconds
        runtime = delivered = unmet = 0.0
        # A command may end early at the comfort boundary. Thereafter the
        # thermostat runs normally, including any remaining compressor lockout.
        while remaining > 1e-8:
            natural = self._natural_on_state(temp, on)
            if force is not None and self._natural_on_state(temp, force) != force:
                force = None
            wanted = natural if force is None else force
            lock = self.min_on_s if on else self.min_off_s
            if age >= lock - 1e-8 and on != wanted:
                on = wanted
                age = 0.0
                lock = self.min_on_s if on else self.min_off_s
            heat = self.cop * self.rated_kw * (1 if self.is_heating else -1) if on else 0
            eq = (source + heat) / g
            threshold = self.t_max_c if on == self.is_heating else self.t_min_c
            span = remaining
            if age < lock - 1e-8:
                span = min(span, lock - age)
            crossing = math.inf
            if (temp < threshold < eq) or (eq < threshold < temp):
                crossing = 3600 * c / g * math.log((temp - eq) / (threshold - eq))
                if crossing > 0:
                    span = min(span, crossing)
            h = span / 3600
            factor = -math.expm1(-g * h / c)
            integral = (eq - mains) * h + (temp - eq) * c / g * factor
            energy = max(0.0, draw_g * integral)
            delivered += energy
            unmet += max(0.0, draw_g * h * (self.delivery_c - mains) - energy)
            temp = threshold if span == crossing else temp + (eq - temp) * factor
            if self.der_type == "water_heater":
                temp = max(mains, temp)
            runtime += span if on else 0
            age += span
            remaining -= span
        return (temp, on, age), self.rated_kw * (runtime / seconds), delivered, unmet

    def _inputs(self, idx):
        gallons, mains = self._draw_sample_at(idx)
        if self.events is not None:
            gallons = self.events.hot_gallons(idx)
        return gallons, mains

    def compute_flexibility(self, step_idx, epoch_s, dt_s, scenario):
        self._pending_step_idx = step_idx
        args = (epoch_s, dt_s, *self._inputs(step_idx))
        _, baseline, _, _ = self._advance(self._shadow, epoch_s, dt_s, *self._draw_sample_at(step_idx))
        state = self.t_in_c, self.thermostat_on, self._age
        _, off, _, _ = self._advance(state, *args, force=False)
        _, full, _, _ = self._advance(state, *args, force=True)
        # A reservation is a constant, immediately available block.
        shed = self.rated_kw if baseline >= self.rated_kw - 1e-8 and off < 1e-8 else 0.0
        if scenario == "baseline":
            shed = bid = 0.0
        elif scenario in ("blackstart", "reserve"):
            bid = shed
        else:
            bid = -self.rated_kw if full >= self.rated_kw - 1e-8 else 0.0
        return DERFlexibility(bid, reservation_wh(bid, dt_s), dt_s, shed, dt_s if shed else 0, -baseline)

    def step(self, dt_s, epoch_s, scenario, scheduled_kw, dr_shed_active, q_kvar=0.0, esi_bid_kw=0.0):
        idx = self._pending_step_idx if self._pending_step_idx is not None else self._step_cursor
        self._pending_step_idx = None
        self._step_cursor = idx + 1
        gallons, mains = self._inputs(idx)
        prev = self.t_in_c
        state = prev, self.thermostat_on, self._age
        shed = dr_shed_active or (scheduled_kw or 0) > 0
        force = False if shed else True if (scheduled_kw or 0) < 0 else None
        if self.was_shed and not shed:
            force = True  # Resume interrupted call, subject to the upper limit and lockout.
        self._shadow, baseline, _, _ = self._advance(self._shadow, epoch_s, dt_s, *self._draw_sample_at(idx))
        result, load, delivered, unmet = self._advance(state, epoch_s, dt_s, gallons, mains, force)
        self.t_in_c, self.thermostat_on, self._age = result
        self.rebound_active = self.was_shed and not shed and load > 0
        self.was_shed = shed and load < baseline and not self.thermostat_on
        relief = baseline - load
        info = {
            "t_in_prev_c": prev,
            "t_in_c": self.t_in_c,
            "t_amb_c": self.ambient_temp_c(epoch_s),
            "t_min_c": self.t_min_c,
            "t_max_c": self.t_max_c,
            "thermostat_on": self.thermostat_on,
            "duty_cycle": load / self.rated_kw,
            "elec_load_kw": load,
            "q_draw_kw_th": delivered * 3600 / dt_s if self.has_dhw_schedule else self.water_draw_kw_th,
            "hot_volume_gal": gallons,
            "mains_temp_f": mains,
            "rebound_active": self.rebound_active,
            "delivered_thermal_kwh": delivered,
            "unmet_thermal_kwh": unmet,
            "shed_headroom_s": self.remaining_shed_headroom_s(
                epoch_s, delivered * 3600 / dt_s if self.has_dhw_schedule else None
            ),
        }
        return DERStepOutcome(
            -load if self.disaggregated else relief,
            q_kvar,
            -baseline,
            esi_bid_kw,
            info,
            physical_kw=-load,
            relief_kw=relief,
        )


class WaterHeaterModel(ETPThermalModel):
    """Electric tank water heater ETP model with ``dhw-event-gen`` hot-water draw coupling."""

    def __init__(self, params: Dict[str, Any]) -> None:
        super().__init__("water_heater", params)



# ---------------------------------------------------------------------------
# 2. Battery Energy Storage (SoC Dynamics & Power/Energy Clamping)
# ---------------------------------------------------------------------------


class BatteryStorageModel(DERPhysicalModel):
    """Residential Battery Energy Storage System (BESS) state-of-charge model."""

    der_type = "battery"

    def __init__(self, params: Dict[str, Any]) -> None:
        self.rated_kw = float(params.get("rated_kw", 5.0))
        self.rated_kvar = float(params.get("rated_kvar", 2.5))
        self.s_rated_kva = float(
            params.get(
                "s_rated_kva",
                max(math.hypot(self.rated_kw, self.rated_kvar), 1.1 * self.rated_kw),
            )
        )
        self.capacity_kwh = max(0.5, float(params.get("capacity_kwh", 13.5)))
        self.soc_min = float(params.get("soc_min", 0.15))
        self.soc_max = float(params.get("soc_max", 0.90))
        self.soc = min(self.soc_max, max(self.soc_min, float(params.get("soc_init", 0.55))))
        self.eta_c = float(params.get("eta_c", 0.95))
        self.eta_d = float(params.get("eta_d", 0.95))

    def max_discharge_kw(self, dt_s: int) -> float:
        """Maximum sustainable grid injection (+kW) over dt_s without dropping below soc_min."""
        dt_h = max(1e-6, dt_s / 3600.0)
        usable_kwh = max(0.0, (self.soc - self.soc_min) * self.capacity_kwh * self.eta_d)
        return round(min(self.rated_kw, usable_kwh / dt_h), 4)

    def max_charge_kw(self, dt_s: int) -> float:
        """Maximum sustainable grid absorption magnitude (kW >= 0) without exceeding soc_max."""
        dt_h = max(1e-6, dt_s / 3600.0)
        headroom_kwh = max(0.0, (self.soc_max - self.soc) * self.capacity_kwh / max(1e-6, self.eta_c))
        return round(min(self.rated_kw, headroom_kwh / dt_h), 4)

    def clamp_power_kw(self, target_kw: float, dt_s: int) -> float:
        if target_kw >= 0.0:
            return min(target_kw, self.max_discharge_kw(dt_s))
        return -min(abs(target_kw), self.max_charge_kw(dt_s))

    def compute_flexibility(
        self,
        step_idx: int,
        epoch_s: int,
        dt_s: int,
        scenario: str,
    ) -> DERFlexibility:
        del epoch_s
        if scenario == "baseline":
            return DERFlexibility(
                bid_kw=0.0,
                energy_wh=0,
                duration_s=dt_s,
                sheddable_kw=0.0,
                availability_duration_s=0,
                baseline_kw=0.0,
            )

        max_dis = self.max_discharge_kw(dt_s)

        if scenario == "eim":
            desired = 0.8 * self.rated_kw if (step_idx % 2 == 0) else -0.6 * self.rated_kw
        elif scenario == "day-ahead":
            # Charge when SoC < 0.35, discharge otherwise
            desired = -0.5 * self.rated_kw if self.soc < 0.30 else 0.7 * self.rated_kw
        elif scenario == "volt-var":
            desired = 0.4 * self.rated_kw
        else:
            desired = 0.75 * self.rated_kw

        bid_kw = round(self.clamp_power_kw(desired, dt_s), 3)
        energy_wh = reservation_wh(bid_kw, dt_s)
        return DERFlexibility(
            bid_kw=bid_kw,
            energy_wh=energy_wh,
            duration_s=dt_s,
            sheddable_kw=round(max_dis, 3),
            availability_duration_s=dt_s if max_dis > 0 else 0,
            baseline_kw=0.0,
        )

    def compute_reactive_kvar(
        self,
        p_kw: float,
        v_pu: float,
        curve_eval_fn: Callable[[float], float],
    ) -> float:
        q_req = float(curve_eval_fn(v_pu))
        q_max = math.sqrt(max(0.0, self.s_rated_kva ** 2 - p_kw ** 2))
        return round(max(-q_max, min(q_max, q_req)), 4)

    def step(
        self,
        dt_s: int,
        epoch_s: int,
        scenario: str,
        scheduled_kw: Optional[float],
        dr_shed_active: bool,
        q_kvar: float = 0.0,
        esi_bid_kw: float = 0.0,
    ) -> DERStepOutcome:
        del epoch_s
        dt_h = dt_s / 3600.0
        if scenario == "baseline":
            target_kw = 0.0
        elif scheduled_kw is not None and abs(scheduled_kw) > 1e-9:
            target_kw = scheduled_kw
        elif dr_shed_active:
            target_kw = self.rated_kw * 0.75
        else:
            target_kw = 0.0

        actual_kw = round(self.clamp_power_kw(target_kw, dt_s), 4)
        soc_prev = self.soc
        if actual_kw >= 0.0:
            delta_soc = -(actual_kw * dt_h) / (self.eta_d * self.capacity_kwh)
        else:
            delta_soc = (self.eta_c * abs(actual_kw) * dt_h) / self.capacity_kwh

        self.soc = round(min(self.soc_max, max(self.soc_min, self.soc + delta_soc)), 5)

        return DERStepOutcome(
            actual_kw=actual_kw,
            actual_kvar=round(q_kvar, 4),
            baseline_kw=0.0,
            esi_bid_kw=round(esi_bid_kw, 4),
            internal_state={
                "soc_prev": round(soc_prev, 4),
                "soc": self.soc,
                "soc_min": self.soc_min,
                "soc_max": self.soc_max,
                "stored_kwh": round(self.soc * self.capacity_kwh, 3),
                "max_discharge_kw": self.max_discharge_kw(dt_s),
                "max_charge_kw": self.max_charge_kw(dt_s),
            },
        )


# ---------------------------------------------------------------------------
# Plug-in electric vehicles
# ---------------------------------------------------------------------------


class EVModel(DERPhysicalModel):
    """L2 charger. Bounds are grid-side interval averages including unplugged time."""

    der_type = "ev"

    def __init__(self, params):
        self.zone = ZoneInfo(params.get("timezone", "UTC"))
        self.rated_kw = float(params.get("rated_kw", 7.2))
        self.capacity_kwh = float(params.get("capacity_kwh", 60))
        self.soc_min = float(params.get("soc_min", 0.1))
        self.soc_max = float(params.get("soc_max", 0.95))
        self.soc = self._shadow_soc = float(params.get("soc_init", 0.4))
        self.eta_c = float(params.get("eta_c", 0.92))
        self.eta_d = float(params.get("eta_d", 0.92))
        self.v2g_enabled = params.get("v2g_enabled", False) is True
        self.plugin = float(params.get("plug_in_hour", params.get("plugin_hour", 18)))
        self.departure = float(params.get("departure_hour", 7))
        self.target = float(
            params.get(
                "departure_energy_kwh",
                float(params.get("departure_soc", min(0.8, self.soc_max))) * self.capacity_kwh,
            )
        )
        self.intervals = params.get("connection_intervals")
        if self.intervals is not None:
            self.intervals = sorted((int(a), int(b)) for a, b in self.intervals)
            if any(a >= b or (i and self.intervals[i - 1][1] > a) for i, (a, b) in enumerate(self.intervals)):
                raise ValueError("Invalid EV connection intervals")
        if not (
            0 < self.rated_kw < math.inf
            and 0 < self.capacity_kwh < math.inf
            and 0 <= self.soc_min <= self.soc <= self.soc_max <= 1
            and 0 < self.eta_c <= 1
            and 0 < self.eta_d <= 1
            and 0 <= self.target <= self.capacity_kwh * self.soc_max
            and 0 <= self.plugin < 24
            and 0 <= self.departure <= 24
        ):
            raise ValueError("Invalid EV parameters")

    def _windows(self, epoch, dt):
        if self.intervals is not None:
            return self.intervals
        midnight = datetime.fromtimestamp(epoch, self.zone).replace(hour=0, minute=0, second=0, microsecond=0)
        end = self.departure + (24 if self.departure <= self.plugin else 0)
        return [
            (
                (midnight + timedelta(days=d, hours=self.plugin)).timestamp(),
                (midnight + timedelta(days=d, hours=end)).timestamp(),
            )
            for d in range(-1, dt // 86400 + 2)
        ]

    def _limits(self, epoch, dt, soc):
        if dt <= 0:
            raise ValueError("Expected a positive EV timestep")
        h = dt / 3600
        energy = soc * self.capacity_kwh
        for start, end in self._windows(epoch, dt):
            connected = min(end, epoch + dt) - max(start, epoch)
            if connected <= 0:
                continue
            limit = self.rated_kw * connected / dt
            max_charge = min(limit, (self.soc_max * self.capacity_kwh - energy) / (h * self.eta_c))
            natural = min(max_charge, max(0, self.target - energy) / (h * self.eta_c))
            recoverable = max(0, end - epoch - dt) / 3600 * self.rated_kw * self.eta_c
            floor = max(self.soc_min * self.capacity_kwh, self.target - recoverable)
            upper = -min(max_charge, max(0, floor - energy) / (h * self.eta_c))
            if self.v2g_enabled and energy > floor:
                upper = min(limit, (energy - floor) * self.eta_d / h)
            return -max_charge, upper, -natural, end
        return 0.0, 0.0, 0.0, None

    def bounds(self, epoch, dt):
        return self._limits(epoch, dt, self.soc)[:2]

    def compute_flexibility(self, step_idx, epoch_s, dt_s, scenario):
        _, upper, natural, _ = self._limits(epoch_s, dt_s, self.soc)
        baseline = self._limits(epoch_s, dt_s, self._shadow_soc)[2]
        shed = max(0, min(0, upper) - baseline) if scenario != "baseline" else 0
        bid = 0 if scenario == "baseline" else natural
        if scenario in ("blackstart", "reserve"):
            bid = shed
        return DERFlexibility(bid, reservation_wh(bid, dt_s), dt_s, shed, dt_s if shed else 0, baseline)

    def step(self, dt_s, epoch_s, scenario, scheduled_kw, dr_shed_active, q_kvar=0, esi_bid_kw=0):
        lower, upper, natural, end = self._limits(epoch_s, dt_s, self.soc)
        baseline = self._limits(epoch_s, dt_s, self._shadow_soc)[2]
        target = natural if scenario == "baseline" or scheduled_kw is None else scheduled_kw
        if scenario in ("blackstart", "reserve") and not dr_shed_active:
            target = natural
        power = max(lower, min(upper, 0 if dr_shed_active else target))
        scale = dt_s / (3600 * self.capacity_kwh)
        self._shadow_soc = min(self.soc_max, self._shadow_soc - baseline * scale * self.eta_c)
        self.soc -= power * scale * (self.eta_c if power < 0 else 1 / self.eta_d)
        self.soc = min(self.soc_max, max(self.soc_min, self.soc))
        departing = end is not None and end <= epoch_s + dt_s
        return DERStepOutcome(
            power,
            0,
            baseline,
            esi_bid_kw,
            {
                "connected": end is not None,
                "soc": self.soc,
                "departure_epoch": end,
                "departure_shortfall_kwh": max(0, self.target - self.soc * self.capacity_kwh)
                if departing
                else 0,
            },
        )


class SolarPVModel(DERPhysicalModel):
    """Solar PV inverter tied to simulated clock hour + IEEE 1547 S-circle reactive limit."""

    der_type = "pv"

    def __init__(self, params: Dict[str, Any]) -> None:
        self.rated_kw = float(params.get("rated_kw", 6.0))
        self.rated_kvar = float(params.get("rated_kvar", 3.0))
        self.s_rated_kva = float(
            params.get(
                "s_rated_kva",
                max(math.hypot(self.rated_kw, self.rated_kvar), 1.1 * self.rated_kw),
            )
        )
        self.zone = ZoneInfo(params.get("timezone", "UTC"))
        self.sunrise_hour = float(params.get("sunrise_hour", 6.0))
        self.sunset_hour = float(params.get("sunset_hour", 18.5))
        self.cloud_factor = float(params.get("cloud_factor", 1.0))
        self.shape_exp = float(params.get("shape_exp", 1.3))

    def available_power_kw(self, epoch_s: int) -> Tuple[float, float]:
        """Return ``(p_avail_kw, irradiance_wm2)`` at simulated timestamp ``epoch_s``."""
        local = datetime.fromtimestamp(epoch_s, tz=self.zone)
        hour = local.hour + local.minute / 60.0 + local.second / 3600.0
        if hour <= self.sunrise_hour or hour >= self.sunset_hour:
            return 0.0, 0.0
        x = math.pi * (hour - self.sunrise_hour) / (self.sunset_hour - self.sunrise_hour)
        norm = max(0.0, math.sin(x)) ** self.shape_exp
        irr = round(1000.0 * self.cloud_factor * norm, 2)
        p_avail = round(min(self.rated_kw, self.rated_kw * self.cloud_factor * norm), 4)
        return p_avail, irr

    def reactive_headroom_kvar(self, p_kw: float) -> float:
        """Apparent power circle limit: ``|Q| <= sqrt(max(0, S_rated^2 - P^2))``."""
        return round(math.sqrt(max(0.0, self.s_rated_kva ** 2 - p_kw ** 2)), 4)

    def compute_reactive_kvar(
        self,
        p_kw: float,
        v_pu: float,
        curve_eval_fn: Callable[[float], float],
    ) -> float:
        q_curve = float(curve_eval_fn(v_pu))
        q_headroom = self.reactive_headroom_kvar(p_kw)
        return round(max(-q_headroom, min(q_headroom, q_curve)), 4)

    def compute_flexibility(
        self,
        step_idx: int,
        epoch_s: int,
        dt_s: int,
        scenario: str,
    ) -> DERFlexibility:
        del step_idx
        p_avail, _ = self.available_power_kw(epoch_s)
        if scenario == "baseline":
            return DERFlexibility(
                bid_kw=0.0,
                energy_wh=0,
                duration_s=dt_s,
                sheddable_kw=0.0,
                availability_duration_s=0,
                baseline_kw=p_avail,
            )

        bid_kw = round(p_avail, 3)
        energy_wh = reservation_wh(bid_kw, dt_s)
        return DERFlexibility(
            bid_kw=bid_kw,
            energy_wh=energy_wh,
            duration_s=dt_s,
            sheddable_kw=0.0,
            availability_duration_s=0,
            baseline_kw=p_avail,
        )

    def step(
        self,
        dt_s: int,
        epoch_s: int,
        scenario: str,
        scheduled_kw: Optional[float],
        dr_shed_active: bool,
        q_kvar: float = 0.0,
        esi_bid_kw: float = 0.0,
    ) -> DERStepOutcome:
        del dt_s, dr_shed_active
        p_avail, irr = self.available_power_kw(epoch_s)
        if scenario == "baseline":
            # In zero-dispatch baseline, DER actuation is 0 kW (or uncoordinated reference
            # recorded in baseline_kw so baseline vs. ESI remains apples-to-apples).
            actual_kw = 0.0
        elif scheduled_kw is not None:
            actual_kw = round(max(0.0, min(p_avail, scheduled_kw)), 4)
        else:
            actual_kw = 0.0

        q_max = self.reactive_headroom_kvar(actual_kw)
        clamped_q = round(max(-q_max, min(q_max, q_kvar)), 4)
        curtailed_kw = round(max(0.0, p_avail - actual_kw), 4)

        return DERStepOutcome(
            actual_kw=actual_kw,
            actual_kvar=clamped_q,
            baseline_kw=p_avail,
            esi_bid_kw=round(esi_bid_kw, 4),
            internal_state={
                "irradiance_wm2": irr,
                "p_avail_kw": p_avail,
                "curtailed_kw": curtailed_kw,
                "s_rated_kva": round(self.s_rated_kva, 3),
                "q_headroom_kvar": q_max,
            },
        )


# ---------------------------------------------------------------------------
# 4. Cycle-Based Deferrable Appliances (Washer / Dryer / Dishwasher)
# ---------------------------------------------------------------------------


def default_appliance_cycle_kw(
    appliance_role: str,
    rated_kw: Optional[float] = None,
    step_seconds: int = 300,
    dryer_duration_min: float = 45.0,
) -> List[float]:
    """Build a realistic multi-stage power vector ``cycle_kw`` (kW >= 0) for ``cw``, ``dw``, or ``dryer``."""
    role = (appliance_role or "").strip().lower()
    if step_seconds <= 0:
        raise ValueError("step_seconds must be positive")
    if role == "cw":
        peak = rated_kw if rated_kw is not None else 0.8
        curve = [0.22, 0.92, 0.82, 0.30, 1.00, 0.45]
    elif role == "dw":
        peak = rated_kw if rated_kw is not None else 1.2
        curve = [0.20, 1.00, 1.00, 0.25, 0.25, 0.90, 0.20, 0.80, 0.80, 0.70, 0.25]
    elif role == "dryer":
        peak = rated_kw if rated_kw is not None else 4.5
        n = max(1, math.ceil(dryer_duration_min / 5))
        curve = [0.76 if i % 3 == 2 else 1.0 for i in range(n - 1)] + [0.18]
    else:
        peak = rated_kw if rated_kw is not None else 2.4
        curve = [0.20, 1.0, 0.85, 0.30]

    duration = dryer_duration_min * 60 if role == "dryer" else len(curve) * 300
    # Piecewise-constant reference stages. Zero-pad the last partial bin.
    return [
        sum(peak * p * max(0, min(t + step_seconds, (j+1)*300, duration) - max(t, j*300))
            for j, p in enumerate(curve)) / step_seconds
        for t in range(0, math.ceil(duration), step_seconds)
    ]


class CycleApplianceModel(DERPhysicalModel):
    """Discrete multi-step power cycle model for deferrable residential appliances."""

    der_type = "appliance"

    def __init__(self, params: Dict[str, Any]) -> None:
        self.appliance_role = str(params.get("appliance_role", "")).strip().lower()
        self.disaggregated = bool(params.get("disaggregated", False))
        step_s = int(params.get("step_seconds", 300))
        dryer_dur = float(params.get("dryer_duration_min", 45.0))

        raw_cycle = params.get("cycle_kw")
        if isinstance(raw_cycle, list) and raw_cycle:
            self.cycle_kw = [max(0.0, float(v)) for v in raw_cycle]
        else:
            rated_ovr = (
                float(params["rated_kw"])
                if "rated_kw" in params and params["rated_kw"] is not None
                else None
            )
            self.cycle_kw = default_appliance_cycle_kw(
                self.appliance_role,
                rated_kw=rated_ovr,
                step_seconds=step_s,
                dryer_duration_min=dryer_dur,
            )

        self.rated_kw = max(self.cycle_kw) if self.cycle_kw else 2.4
        self.cycle_index = int(params.get("cycle_index", 0))
        self.auto_restart = bool(params.get("auto_restart", False))
        self.completed = self.cycle_index >= len(self.cycle_kw)

        self.events = None
        self._scheduled_starts: Dict[int, int] = {}
        self.has_scheduled_starts = False
        self._triggered_steps: set[int] = set()
        self._queued_runs: int = 0
        self._pending_step_idx: Optional[int] = None
        self._step_cursor: int = 0

        raw_starts = params.get("scheduled_start_steps")
        if isinstance(raw_starts, list):
            self.set_scheduled_starts([int(s) for s in raw_starts])

    def set_scheduled_starts(self, start_steps: List[int]) -> None:
        """Configure event-triggered start steps from ``extract_appliance_start_times``."""
        counts: Dict[int, int] = {}
        for s in start_steps:
            idx = max(0, int(s))
            counts[idx] = counts.get(idx, 0) + 1
        self._scheduled_starts = counts
        self.has_scheduled_starts = True
        self._triggered_steps = set()
        self._queued_runs = 0
        self._pending_step_idx = None
        self._step_cursor = 0
        # Wait idle until the first generated appliance event start_step arrives.
        self.cycle_index = len(self.cycle_kw)
        self.completed = True

    def queue_start(self, step):
        self._scheduled_starts[step] = self._scheduled_starts.get(step, 0) + 1

    def _check_scheduled_triggers(self, step_idx: int) -> None:
        if not self.has_scheduled_starts:
            return
        if step_idx not in self._triggered_steps and step_idx in self._scheduled_starts:
            self._triggered_steps.add(step_idx)
            arrivals = self._scheduled_starts[step_idx]
            if self.completed or self.cycle_index >= len(self.cycle_kw):
                self.cycle_index = 0
                self.completed = False
                self._queued_runs += max(0, arrivals - 1)
            else:
                self._queued_runs += arrivals
        elif (self.completed or self.cycle_index >= len(self.cycle_kw)) and self._queued_runs > 0:
            self._queued_runs -= 1
            self.cycle_index = 0
            self.completed = False

    def _baseline_load(self, idx):
        if self.events is not None and self.appliance_role in self.events.bundle.shadow_kw:
            return self.events.bundle.shadow_kw[self.appliance_role][idx]
        return 0 if self.completed else self.cycle_kw[self.cycle_index]

    def remaining_steps(self) -> int:
        if self.completed or self.cycle_index >= len(self.cycle_kw):
            return 0
        return len(self.cycle_kw) - self.cycle_index

    def remaining_energy_kwh(self, dt_s: int) -> float:
        if self.completed or self.cycle_index >= len(self.cycle_kw):
            return 0.0
        dt_h = dt_s / 3600.0
        return round(sum(self.cycle_kw[self.cycle_index :]) * dt_h, 6)

    def compute_flexibility(
        self,
        step_idx: int,
        epoch_s: int,
        dt_s: int,
        scenario: str,
    ) -> DERFlexibility:
        del epoch_s
        self._pending_step_idx = int(step_idx)
        self._check_scheduled_triggers(int(step_idx))

        if self.completed and self.auto_restart and not self.has_scheduled_starts:
            self.cycle_index = 0
            self.completed = False

        baseline = self._baseline_load(step_idx)
        if self.completed or self.cycle_index >= len(self.cycle_kw):
            return DERFlexibility(
                bid_kw=0.0,
                energy_wh=0,
                duration_s=dt_s,
                sheddable_kw=0.0,
                availability_duration_s=0,
                baseline_kw=-baseline,
            )

        stage_load_kw = self.cycle_kw[self.cycle_index]
        if scenario == "baseline":
            return DERFlexibility(
                bid_kw=0.0,
                energy_wh=0,
                duration_s=dt_s,
                sheddable_kw=0.0,
                availability_duration_s=0,
                baseline_kw=-baseline,
            )

        if scenario in ("blackstart", "reserve"):
            # Can defer/pause current cycle stage to provide load-shed relief
            bid_kw = min(baseline, stage_load_kw)
        else:
            bid_kw = -stage_load_kw

        return DERFlexibility(
            bid_kw=bid_kw,
            energy_wh=reservation_wh(bid_kw, dt_s),
            duration_s=dt_s,
            sheddable_kw=min(baseline, stage_load_kw),
            availability_duration_s=dt_s,
            baseline_kw=-baseline,
        )

    def _advance_stage(self) -> None:
        self.cycle_index += 1
        if self.cycle_index >= len(self.cycle_kw):
            if self._queued_runs > 0:
                self._queued_runs -= 1
                self.cycle_index = 0
                self.completed = False
            else:
                self.completed = True

    def step(
        self,
        dt_s: int,
        epoch_s: int,
        scenario: str,
        scheduled_kw: Optional[float],
        dr_shed_active: bool,
        q_kvar: float = 0.0,
        esi_bid_kw: float = 0.0,
    ) -> DERStepOutcome:
        del epoch_s
        if self._pending_step_idx is not None:
            active_step = self._pending_step_idx
            self._pending_step_idx = None
            self._step_cursor = active_step + 1
        else:
            active_step = self._step_cursor
            self._step_cursor += 1
        self._check_scheduled_triggers(active_step)
        baseline_kw = -self._baseline_load(active_step)
        embedded = self.events is not None and not self.disaggregated

        if self.completed or self.cycle_index >= len(self.cycle_kw):
            return DERStepOutcome(
                actual_kw=-baseline_kw if embedded else 0,
                physical_kw=0,
                actual_kvar=0.0,
                baseline_kw=baseline_kw,
                esi_bid_kw=0.0,
                internal_state={
                    "appliance_role": self.appliance_role or "appliance",
                    "cycle_index": self.cycle_index,
                    "total_stages": len(self.cycle_kw),
                    "stage_active": False,
                    "completed": True,
                    "queued_runs": self._queued_runs,
                    "elec_load_kw": 0.0,
                    "remaining_energy_kwh": 0.0,
                },
            )

        stage_kw = self.cycle_kw[self.cycle_index]
        stage_before = self.cycle_index

        if scenario == "baseline":
            if self.disaggregated or self.has_scheduled_starts:
                # Uncoordinated household execution starts immediately at the generated start_step.
                elec_load_kw = stage_kw
                actual_kw = -stage_kw if self.disaggregated else 0.0
                self._advance_stage()
                stage_ran = True
            else:
                # Standalone zero-dispatch baseline compatibility mode
                elec_load_kw = 0.0
                actual_kw = 0.0
                stage_ran = False
        elif dr_shed_active:
            # Deferrable cycle pauses cleanly during DR load shed
            elec_load_kw = 0.0
            actual_kw = 0.0
            stage_ran = False
        elif scheduled_kw is not None and scheduled_kw < -1e-6:
            # Approved FlowReservation slot -> advance cycle by one discrete stage
            elec_load_kw = stage_kw
            actual_kw = -stage_kw
            self._advance_stage()
            stage_ran = True
        elif scheduled_kw is not None and scheduled_kw > 1e-6:
            # Curtailment / deferral relief granted
            elec_load_kw = 0.0
            actual_kw = 0.0
            stage_ran = False
        elif self.has_scheduled_starts and scenario in ("blackstart", "reserve"):
            # In Blackstart once DR cold-load shed releases, resume deferred household cycle.
            elec_load_kw = stage_kw
            actual_kw = -stage_kw
            self._advance_stage()
            stage_ran = True
        else:
            elec_load_kw = 0.0
            actual_kw = 0.0
            stage_ran = False

        if stage_ran and self.events is not None:
            self.events.run_stage(self.appliance_role, active_step, stage_before, len(self.cycle_kw))
        return DERStepOutcome(
            actual_kw=-elec_load_kw - baseline_kw if embedded else actual_kw,
            physical_kw=-elec_load_kw,
            actual_kvar=round(q_kvar, 4),
            baseline_kw=baseline_kw,
            esi_bid_kw=round(esi_bid_kw, 4),
            internal_state={
                "appliance_role": self.appliance_role or "appliance",
                "cycle_index_before": stage_before,
                "cycle_index": self.cycle_index,
                "total_stages": len(self.cycle_kw),
                "stage_active": stage_ran,
                "completed": self.completed,
                "queued_runs": self._queued_runs,
                "elec_load_kw": round(elec_load_kw, 4),
                "remaining_energy_kwh": self.remaining_energy_kwh(dt_s),
            },
        )


class ApplianceModel(CycleApplianceModel):
    """Discrete deferrable appliance model (``cw``, ``dw``, ``dryer``) coupled to ``dhw-event-gen``."""


def create_der_model(der_type: str, params: Dict[str, Any]) -> DERPhysicalModel:
    """Instantiate a physics-based DER model for ``der_type``."""
    kind = (der_type or "").strip().lower()
    if kind == "water_heater":
        return WaterHeaterModel(params)
    if kind == "hvac":
        return ETPThermalModel(kind, params)
    if kind == "battery":
        return BatteryStorageModel(params)
    if kind == "ev":
        return EVModel(params)
    if kind == "pv":
        return SolarPVModel(params)
    if kind in ("appliance", "cw", "dw", "dryer"):
        merged = dict(params)
        if kind in ("cw", "dw", "dryer") and not merged.get("appliance_role"):
            merged["appliance_role"] = kind
        return ApplianceModel(merged)
    raise ValueError(f"Unsupported DER type: {der_type!r}")
