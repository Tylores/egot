#!/usr/bin/env python3
"""Physics-based residential DER state models for IEEE 2030.5 ESI co-simulation.

Provides discrete-time physical state models for four residential DER classes:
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
     cycle stage and remaining cycle energy without padded bids.

Sign Convention (consistent with scripts/egot_sim.py & internal/operator)
=========================================================================
  - Active power ``kW`` > 0 : net generation / injection (or positive DR load relief)
  - Active power ``kW`` < 0 : net load consumption / charging from grid
  - Reactive power ``kvar`` > 0 : capacitive injection (boosts bus voltage)
  - Reactive power ``kvar`` < 0 : inductive absorption (reduces bus voltage)
"""

from __future__ import annotations

from dataclasses import dataclass, field
from datetime import datetime, timezone
import math
from typing import Any, Callable, Dict, List, Optional, Tuple


@dataclass
class DERFlexibility:
    """ESI-facing capability envelope computed from internal physical state."""

    bid_kw: float               # Signed kW for FlowReservationRequest (+ inject, - load)
    energy_wh: int              # Signed Wh for FlowReservationRequest.energyRequested
    duration_s: int             # Sustainable duration (s) before hitting physical bound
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


WATER_KG_PER_GAL = 3.78541
WATER_CP_KJ_PER_KG_K = 4.186


def fahrenheit_to_celsius(temp_f: float) -> float:
    """Convert temperature in degrees Fahrenheit to degrees Celsius."""
    return (float(temp_f) - 32.0) * (5.0 / 9.0)


class ETPThermalModel(DERPhysicalModel):
    """1st-order Equivalent Thermal Parameter (ETP) TCL model.

    Discrete-time state update (Chassin et al. / Lu 2012):
        T_in(t + dt) = T_in(t) + (dt_h / C) * ((T_amb(t) - T_in(t)) / R + Q_mode(t))

    where:
      - ``T_in``, ``T_amb`` are in degC
      - ``dt_h = dt_s / 3600`` is the step duration in hours
      - ``R`` is equivalent thermal resistance in degC / kW_th
      - ``C`` is equivalent thermal capacitance in kWh_th / degC
        (equivalently ``C_kJ = 3600 * C`` when ``dt`` is in seconds)
      - ``Q_mode(t)`` is thermal power in kW_th:
          * Heating (``water_heater``): ``+COP * P_elec(t) - Q_draw(t)``
          * Cooling (``hvac``): ``-COP * P_elec(t)``
      - When coupled to a ``dhw-event-gen`` schedule, ``Q_draw(t)`` is computed
        from physical hot-water draw volume ``V_hot(t)`` (gal) and mains water
        temperature ``T_mains(t)``:
            Q_draw(t) = rho * c_p * V_hot(t) * max(0, T_tank(t) - T_mains(t)) / dt_s
        with ``rho = 3.78541 kg/gal`` and ``c_p = 4.186 kJ/(kg*K)``.
    """

    def __init__(self, der_type: str, params: Dict[str, Any]) -> None:
        self.der_type = der_type
        is_wh = der_type == "water_heater"
        default_mode = "heating" if is_wh else "cooling"
        self.mode = str(params.get("thermal_mode", default_mode)).lower()
        self.is_heating = self.mode != "cooling"
        self.disaggregated = bool(params.get("disaggregated", False))

        if is_wh:
            self.rated_kw = float(params.get("rated_kw", 4.5))
            self.cop = float(params.get("cop", 0.98))
            self.r_degc_per_kw = float(params.get("r_degc_per_kw", 12.0))
            self.c_kwh_per_degc = float(params.get("c_kwh_per_degc", 0.22))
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
        self._explicit_r_degc = "r_degc_per_kw" in params
        self.thermostat_on = bool(
            params.get("thermostat_on", True if is_wh else (self.t_in_c >= self.t_max_c - 0.3))
        )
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
        if self.has_dhw_schedule and self.der_type == "water_heater" and not self._explicit_r_degc:
            # With explicit dhw-event-gen draws supplying Q_draw(t), use physical insulated
            # 50-gal tank jacket standby resistance (~90 W ambient standby loss).
            self.r_degc_per_kw = 380.0
        if self.has_dhw_schedule and reset_standby and not self._explicit_thermostat_on:
            # Start in physical thermostat standby unless already at/below T_min.
            self.thermostat_on = self.t_in_c <= self.t_min_c

    def _draw_sample_at(self, step_idx: int) -> Tuple[float, float]:
        if not self.has_dhw_schedule or not self._dhw_hot_gal:
            return 0.0, 58.0
        idx = max(0, min(int(step_idx), len(self._dhw_hot_gal) - 1))
        return self._dhw_hot_gal[idx], self._dhw_mains_f[idx]

    def compute_draw_kw_th(
        self,
        hot_volume_gal: float,
        mains_temp_f: float,
        dt_s: int,
    ) -> float:
        """Compute physical draw heat removal rate ``Q_draw(t)`` in ``kW_th`` (= ``kJ/s``).

        Q_draw(t) = rho * c_p * V_hot(t) * max(0, T_tank(t) - T_mains(t)) / dt_s
        """
        v_gal = max(0.0, float(hot_volume_gal))
        if v_gal <= 0.0:
            return 0.0
        t_mains_c = fahrenheit_to_celsius(mains_temp_f)
        delta_t_k = max(0.0, self.t_in_c - t_mains_c)
        energy_kj = WATER_KG_PER_GAL * WATER_CP_KJ_PER_KG_K * v_gal * delta_t_k
        return energy_kj / max(1.0, float(dt_s))

    def _active_draw_kw_th(self, step_idx: int, dt_s: int) -> Tuple[float, float, float]:
        """Return ``(q_draw_kw_th, hot_volume_gal, mains_temp_f)`` for ``step_idx``."""
        if self.has_dhw_schedule:
            v_gal, mains_f = self._draw_sample_at(step_idx)
            return self.compute_draw_kw_th(v_gal, mains_f, dt_s), v_gal, mains_f
        return self.water_draw_kw_th, 0.0, 0.0

    def ambient_temp_c(self, epoch_s: int) -> float:
        if self.der_type == "water_heater":
            return self.t_amb_base_c
        # Diurnal outdoor temperature wave peaking at ~15:00 UTC/local solar time
        dt_utc = datetime.fromtimestamp(epoch_s, tz=timezone.utc)
        hour = dt_utc.hour + dt_utc.minute / 60.0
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

    def remaining_shed_headroom_s(
        self,
        epoch_s: int,
        q_draw_override_kw_th: Optional[float] = None,
    ) -> int:
        """Compute seconds the TCL can remain OFF before violating [T_min, T_max]."""
        t_amb = self.ambient_temp_c(epoch_s)
        if self.is_heating:
            margin_c = self.t_in_c - self.t_min_c
            if margin_c <= 0.0:
                return 0
            q_draw = (
                self.water_draw_kw_th
                if q_draw_override_kw_th is None
                else max(0.0, float(q_draw_override_kw_th))
            )
            # Net heat loss rate while OFF (kW_th > 0 when losing heat)
            loss_kw_th = max(0.05, (self.t_in_c - t_amb) / self.r_degc_per_kw + q_draw)
            dt_hours = (margin_c * self.c_kwh_per_degc) / loss_kw_th
            return max(0, int(round(dt_hours * 3600.0)))

        margin_c = self.t_max_c - self.t_in_c
        if margin_c <= 0.0:
            return 0
        gain_kw_th = max(0.05, (t_amb - self.t_in_c) / self.r_degc_per_kw)
        dt_hours = (margin_c * self.c_kwh_per_degc) / gain_kw_th
        return max(0, int(round(dt_hours * 3600.0)))

    def remaining_on_headroom_s(
        self,
        epoch_s: int,
        q_draw_override_kw_th: Optional[float] = None,
    ) -> int:
        """Compute seconds the TCL can run ON before reaching the opposite deadband limit."""
        t_amb = self.ambient_temp_c(epoch_s)
        q_mag = self.cop * self.rated_kw
        if self.is_heating:
            margin_c = self.t_max_c - self.t_in_c
            if margin_c <= 0.0:
                return 0
            q_draw = (
                self.water_draw_kw_th
                if q_draw_override_kw_th is None
                else max(0.0, float(q_draw_override_kw_th))
            )
            net_gain = max(0.1, q_mag - (self.t_in_c - t_amb) / self.r_degc_per_kw - q_draw)
            return max(0, int(round((margin_c * self.c_kwh_per_degc / net_gain) * 3600.0)))

        margin_c = self.t_in_c - self.t_min_c
        if margin_c <= 0.0:
            return 0
        net_cool = max(0.1, q_mag - (t_amb - self.t_in_c) / self.r_degc_per_kw)
        return max(0, int(round((margin_c * self.c_kwh_per_degc / net_cool) * 3600.0)))

    def compute_flexibility(
        self,
        step_idx: int,
        epoch_s: int,
        dt_s: int,
        scenario: str,
    ) -> DERFlexibility:
        self._pending_step_idx = int(step_idx)
        q_draw_kw_th, _, _ = self._active_draw_kw_th(step_idx, dt_s)
        draw_ovr = q_draw_kw_th if self.has_dhw_schedule else None

        natural_on = self._natural_on_state(self.t_in_c, self.thermostat_on)
        baseline_kw = -self.rated_kw if natural_on else 0.0

        shed_headroom_s = self.remaining_shed_headroom_s(epoch_s, q_draw_override_kw_th=draw_ovr)
        on_headroom_s = self.remaining_on_headroom_s(epoch_s, q_draw_override_kw_th=draw_ovr)

        # Sheddable power for /edev/{id}/lsl: available whenever thermal comfort margin
        # allows turning/keeping the unit OFF across at least part of the step.
        if shed_headroom_s >= max(60, dt_s // 2):
            shed_kw = self.rated_kw
            avail_dur = max(dt_s, shed_headroom_s)
        else:
            shed_kw = 0.0
            avail_dur = 0

        if scenario == "baseline":
            return DERFlexibility(
                bid_kw=0.0,
                energy_wh=0,
                duration_s=dt_s,
                sheddable_kw=0.0,
                availability_duration_s=0,
                baseline_kw=baseline_kw,
            )

        if scenario in ("blackstart", "reserve"):
            # Offer curtailment / cold-load relief proportional to thermal headroom.
            if shed_kw <= 0.0:
                bid_kw = 0.0
                dur = dt_s
            else:
                frac = min(1.0, shed_headroom_s / float(max(1, dt_s)))
                bid_kw = round(min(shed_kw, self.rated_kw * frac), 3)
                dur = max(dt_s, shed_headroom_s)
        else:
            # Flexible load absorption (negative kW = controlled pre-heating / pre-cooling)
            # when thermal capacity remains before hitting T_max (WH) or T_min (HVAC).
            if on_headroom_s >= max(60, dt_s // 2):
                frac = min(1.0, on_headroom_s / float(max(1, dt_s)))
                bid_kw = -round(self.rated_kw * frac, 3)
                dur = max(dt_s, on_headroom_s)
            else:
                bid_kw = 0.0
                dur = dt_s

        energy_wh = int(round(bid_kw * 1000.0 * (dt_s / 3600.0)))
        return DERFlexibility(
            bid_kw=bid_kw,
            energy_wh=energy_wh,
            duration_s=dur,
            sheddable_kw=round(shed_kw, 3),
            availability_duration_s=avail_dur,
            baseline_kw=round(baseline_kw, 3),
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
        if self._pending_step_idx is not None:
            active_step = self._pending_step_idx
            self._pending_step_idx = None
            self._step_cursor = active_step + 1
        else:
            active_step = self._step_cursor
            self._step_cursor += 1

        q_draw_kw_th, hot_vol_gal, mains_f = self._active_draw_kw_th(active_step, dt_s)
        draw_ovr = q_draw_kw_th if self.has_dhw_schedule else None

        t_amb = self.ambient_temp_c(epoch_s)
        dt_h = dt_s / 3600.0
        natural_on = self._natural_on_state(self.t_in_c, self.thermostat_on)
        baseline_kw = -self.rated_kw if natural_on else 0.0

        # Safety comfort override limits (emergency comfort floor/ceiling beyond deadband)
        safety_band = 1.5
        must_run_safety = (
            (self.is_heating and self.t_in_c <= self.t_min_c - safety_band)
            or (not self.is_heating and self.t_in_c >= self.t_max_c + safety_band)
        )
        must_off_safety = (
            (self.is_heating and self.t_in_c >= self.t_max_c + 0.5)
            or (not self.is_heating and self.t_in_c <= self.t_min_c - 0.5)
        )

        rebound_triggered = False
        if scenario == "baseline":
            duty = 1.0 if natural_on else 0.0
            self.thermostat_on = natural_on
            self.was_shed = False
        elif dr_shed_active and not must_run_safety:
            # Active DR load shed forces heating/cooling element OFF.
            duty = 0.0
            self.thermostat_on = False
            self.was_shed = True
        else:
            # Check post-DR thermal rebound: if previously shed and T_in has reached
            # or crossed the deadband edge, thermostat latches ON at 100% rated power!
            at_comfort_edge = (
                (self.is_heating and self.t_in_c <= self.t_min_c + 0.15)
                or (not self.is_heating and self.t_in_c >= self.t_max_c - 0.15)
            )
            if self.was_shed and at_comfort_edge:
                rebound_triggered = True
                duty = 1.0
                self.thermostat_on = True
                self.was_shed = False
            elif scheduled_kw is not None and scheduled_kw < -1e-6 and not must_off_safety:
                # Scheduled load absorption (e.g. EIM / Day-Ahead pre-heating or pre-cooling)
                duty = min(1.0, abs(scheduled_kw) / max(1e-6, self.rated_kw))
                self.thermostat_on = duty > 0.05
                self.was_shed = False
            elif scheduled_kw is not None and scheduled_kw > 1e-6 and not must_run_safety:
                # Positive scheduled_kw on a TCL represents curtailment / load-shed relief
                shed_frac = min(1.0, scheduled_kw / max(1e-6, self.rated_kw))
                duty = max(0.0, (1.0 if natural_on else 0.0) * (1.0 - shed_frac))
                self.thermostat_on = duty > 0.05
                if shed_frac > 0.5:
                    self.was_shed = True
            else:
                duty = 1.0 if natural_on else 0.0
                self.thermostat_on = natural_on
                self.was_shed = False

        if must_off_safety:
            duty = 0.0
            self.thermostat_on = False
        elif must_run_safety:
            duty = 1.0
            self.thermostat_on = True
            rebound_triggered = rebound_triggered or self.was_shed
            self.was_shed = False

        self.rebound_active = rebound_triggered
        elec_load_kw = duty * self.rated_kw  # >= 0 consumed from grid

        if self.is_heating:
            q_mode_kw_th = self.cop * elec_load_kw - q_draw_kw_th
        else:
            q_mode_kw_th = -self.cop * elec_load_kw

        # Exact 1st-order ETP discrete update
        d_temp = (dt_h / self.c_kwh_per_degc) * (
            (t_amb - self.t_in_c) / self.r_degc_per_kw + q_mode_kw_th
        )
        t_prev = self.t_in_c
        self.t_in_c = round(self.t_in_c + d_temp, 4)

        # Map behind-the-meter TCL electrical consumption to OpenDSS Generator kW:
        # - Option B Disaggregated Base Load (self.disaggregated == True): the uncoordinated
        #   DER consumption P_der_uncoord(t) is already subtracted from OpenDSS Load.<house>,
        #   so Generator.<der>.kW receives full physical signed output (-elec_load_kw <= 0)
        #   in BOTH baseline and Grid Service runs.
        # - Non-disaggregated standalone mode (self.disaggregated == False):
        #   * baseline: 0.0 DER dispatch actuation
        #   * active DR / curtailment: positive load-shed relief (+kW)
        #   * post-DR rebound / negative scheduled_kw: negative load absorption (-kW)
        if self.disaggregated:
            actual_kw = -round(elec_load_kw, 4) if elec_load_kw > 0.0 else 0.0
        elif scenario == "baseline":
            actual_kw = 0.0
        elif dr_shed_active or (scheduled_kw is not None and scheduled_kw > 1e-6):
            target_relief = (
                scheduled_kw
                if (scheduled_kw is not None and scheduled_kw > 1e-6)
                else self.rated_kw
            )
            delivered_relief = max(0.0, min(target_relief, self.rated_kw - elec_load_kw))
            actual_kw = round(delivered_relief, 4)
        elif rebound_triggered:
            actual_kw = -round(elec_load_kw, 4)
        elif scheduled_kw is not None and scheduled_kw < -1e-6:
            actual_kw = -round(elec_load_kw, 4)
        else:
            actual_kw = 0.0

        state_dict: Dict[str, Any] = {
            "t_in_prev_c": round(t_prev, 3),
            "t_in_c": self.t_in_c,
            "t_amb_c": t_amb,
            "t_min_c": self.t_min_c,
            "t_max_c": self.t_max_c,
            "duty_cycle": round(duty, 4),
            "elec_load_kw": round(elec_load_kw, 4),
            "q_draw_kw_th": round(q_draw_kw_th, 4),
            "thermostat_on": self.thermostat_on,
            "rebound_active": self.rebound_active,
            "shed_headroom_s": self.remaining_shed_headroom_s(
                epoch_s, q_draw_override_kw_th=draw_ovr
            ),
        }
        if self.has_dhw_schedule:
            state_dict["hot_volume_gal"] = round(hot_vol_gal, 4)
            state_dict["mains_temp_f"] = round(mains_f, 2)

        return DERStepOutcome(
            actual_kw=actual_kw,
            actual_kvar=round(q_kvar, 4),
            baseline_kw=round(baseline_kw, 4),
            esi_bid_kw=round(esi_bid_kw, 4),
            internal_state=state_dict,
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
        if bid_kw >= 0:
            usable_kwh = max(0.0, (self.soc - self.soc_min) * self.capacity_kwh * self.eta_d)
            dur_s = int(round((usable_kwh / max(0.1, bid_kw)) * 3600.0)) if bid_kw > 0 else dt_s
        else:
            headroom_kwh = max(0.0, (self.soc_max - self.soc) * self.capacity_kwh / self.eta_c)
            dur_s = int(round((headroom_kwh / max(0.1, abs(bid_kw))) * 3600.0))

        dur_s = max(dt_s, min(dur_s, 24 * 3600))
        energy_wh = int(round(bid_kw * 1000.0 * (dt_s / 3600.0)))
        return DERFlexibility(
            bid_kw=bid_kw,
            energy_wh=energy_wh,
            duration_s=dur_s,
            sheddable_kw=round(max_dis, 3),
            availability_duration_s=dur_s if max_dis > 0 else 0,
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
# 3. Solar PV Inverter (Irradiance Bell Profile & Apparent Power Circle)
# ---------------------------------------------------------------------------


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
        self.sunrise_hour = float(params.get("sunrise_hour", 6.0))
        self.sunset_hour = float(params.get("sunset_hour", 18.5))
        self.cloud_factor = float(params.get("cloud_factor", 1.0))
        self.shape_exp = float(params.get("shape_exp", 1.3))

    def available_power_kw(self, epoch_s: int) -> Tuple[float, float]:
        """Return ``(p_avail_kw, irradiance_wm2)`` at simulated timestamp ``epoch_s``."""
        dt_utc = datetime.fromtimestamp(epoch_s, tz=timezone.utc)
        hour = dt_utc.hour + dt_utc.minute / 60.0 + dt_utc.second / 3600.0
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
        energy_wh = int(round(bid_kw * 1000.0 * (dt_s / 3600.0)))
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
    step_min = max(1.0, float(step_seconds) / 60.0)

    if role == "cw":
        peak = max(0.3, float(rated_kw if rated_kw is not None else 0.8))
        # ~30-min clothes washer cycle: fill/agitate, wash, drain/rinse, high-speed spin
        template_5m = [0.22, 0.92, 0.82, 0.30, 1.00, 0.45]
        n_steps = max(2, int(round(30.0 / step_min)))
        return [
            round(peak * template_5m[min(len(template_5m) - 1, int(i * len(template_5m) / n_steps))], 3)
            for i in range(n_steps)
        ]

    if role == "dw":
        peak = max(0.4, float(rated_kw if rated_kw is not None else 1.2))
        # ~55-min dishwasher cycle: pre-wash, heated main wash, pump/rinse, heated dry
        template_5m = [0.20, 1.00, 1.00, 0.25, 0.25, 0.90, 0.20, 0.80, 0.80, 0.70, 0.25]
        n_steps = max(3, int(round(55.0 / step_min)))
        return [
            round(peak * template_5m[min(len(template_5m) - 1, int(i * len(template_5m) / n_steps))], 3)
            for i in range(n_steps)
        ]

    if role == "dryer":
        peak = max(0.8, float(rated_kw if rated_kw is not None else 4.5))
        dur_min = max(step_min * 2.0, float(dryer_duration_min or 45.0))
        n_steps = max(2, int(round(dur_min / step_min)))
        stages: List[float] = []
        for idx in range(n_steps):
            if idx == n_steps - 1:
                stages.append(round(0.18 * peak, 3))  # Cool-down tumble
            elif idx % 3 == 2:
                stages.append(round(0.76 * peak, 3))  # Thermostat modulated heat
            else:
                stages.append(round(1.00 * peak, 3))  # Full heating element + drum
        return stages

    peak = max(0.5, float(rated_kw if rated_kw is not None else 2.4))
    return [
        round(0.20 * peak, 3),
        round(1.00 * peak, 3),
        round(0.85 * peak, 3),
        round(0.30 * peak, 3),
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

        if self.completed or self.cycle_index >= len(self.cycle_kw):
            return DERFlexibility(
                bid_kw=0.0,
                energy_wh=0,
                duration_s=dt_s,
                sheddable_kw=0.0,
                availability_duration_s=0,
                baseline_kw=0.0,
            )

        stage_load_kw = self.cycle_kw[self.cycle_index]
        rem_steps = self.remaining_steps()
        rem_dur_s = rem_steps * dt_s
        rem_kwh = self.remaining_energy_kwh(dt_s)

        if scenario == "baseline":
            return DERFlexibility(
                bid_kw=0.0,
                energy_wh=0,
                duration_s=dt_s,
                sheddable_kw=0.0,
                availability_duration_s=0,
                baseline_kw=-stage_load_kw,
            )

        if scenario in ("blackstart", "reserve"):
            # Can defer/pause current cycle stage to provide load-shed relief
            bid_kw = round(stage_load_kw, 3)
        else:
            # Honest cycle-level load reservation (-kW absorption, exact remaining cycle Wh)
            bid_kw = -round(stage_load_kw, 3)

        # Report exact remaining cycle energy (never padded with fake energy)
        signed_rem_wh = int(round((-rem_kwh if bid_kw < 0 else rem_kwh) * 1000.0))
        return DERFlexibility(
            bid_kw=bid_kw,
            energy_wh=signed_rem_wh,
            duration_s=max(dt_s, rem_dur_s),
            sheddable_kw=round(stage_load_kw, 3),
            availability_duration_s=dt_s,
            baseline_kw=-round(stage_load_kw, 3),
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

        if self.completed or self.cycle_index >= len(self.cycle_kw):
            return DERStepOutcome(
                actual_kw=0.0,
                actual_kvar=0.0,
                baseline_kw=0.0,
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
        baseline_kw = -stage_kw
        stage_before = self.cycle_index

        if scenario == "baseline":
            if self.disaggregated or self.has_scheduled_starts:
                # Uncoordinated household execution starts immediately at the generated start_step.
                elec_load_kw = stage_kw
                actual_kw = -round(stage_kw, 4) if self.disaggregated else 0.0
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
            actual_kw = -round(stage_kw, 4)
            self._advance_stage()
            stage_ran = True
        elif scheduled_kw is not None and scheduled_kw > 1e-6:
            # Curtailment / deferral relief granted
            elec_load_kw = 0.0
            actual_kw = 0.0
            stage_ran = False
        elif self.disaggregated and scenario == "blackstart":
            # In Blackstart once DR cold-load shed releases, resume deferred household cycle.
            elec_load_kw = stage_kw
            actual_kw = -round(stage_kw, 4)
            self._advance_stage()
            stage_ran = True
        else:
            elec_load_kw = 0.0
            actual_kw = 0.0
            stage_ran = False

        return DERStepOutcome(
            actual_kw=actual_kw,
            actual_kvar=round(q_kvar, 4),
            baseline_kw=round(baseline_kw, 4),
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


def create_der_model(der_type: str, params: Dict[str, Any]) -> Optional[DERPhysicalModel]:
    """Instantiate a physics-based DER model for ``der_type``, or ``None`` if omitted/generic."""
    kind = (der_type or "").strip().lower()
    if kind == "water_heater":
        return WaterHeaterModel(params)
    if kind == "hvac":
        return ETPThermalModel(kind, params)
    if kind == "battery":
        return BatteryStorageModel(params)
    if kind == "pv":
        return SolarPVModel(params)
    if kind in ("appliance", "cw", "dw", "dryer"):
        merged = dict(params)
        if kind in ("cw", "dw", "dryer") and not merged.get("appliance_role"):
            merged["appliance_role"] = kind
        return ApplianceModel(merged)
    return None

