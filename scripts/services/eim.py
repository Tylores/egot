"""EIM Real-Time 5-minute Energy Imbalance Market AGC tracking service."""

from __future__ import annotations

from copy import copy
import math
import time
from typing import Any, Dict, List

from der_models import BatteryStorageModel, ETPThermalModel, EVModel

from .base import FeederContext, GridServiceAlgorithm, ParamSpec, natural_step


def eim_imbalance_signal_kw(step_idx: int, step_seconds: int, fleet_capacity_kw: float) -> float:
    """Deterministic zero-mean 5-minute EIM balancing target (+ = inject/reduce net load)."""
    t_hr = (step_idx * step_seconds) / 3600.0
    amp = max(4.0, 0.45 * fleet_capacity_kw)
    wave = (
        0.55 * math.sin(2.0 * math.pi * t_hr / 4.0)
        + 0.30 * math.cos(2.0 * math.pi * t_hr / 1.5)
        + 0.25 * math.sin(2.0 * math.pi * t_hr / 0.65)
    )
    return round(amp * wave, 3)


def signal_capacity(assets):
    return max(
        5.0,
        sum(
            a.rated_kw for a in assets if isinstance(a.model, (BatteryStorageModel, ETPThermalModel, EVModel))
        ),
    )


def eim_score(desired, delivered, deadband):
    if not (math.isfinite(desired) and math.isfinite(delivered)):
        return None
    error = abs(desired - delivered)
    if abs(desired) <= deadband and error <= max(deadband, 1.5):
        return 100.0
    return 100 * max(0, 1 - error / max(deadband + 1.5, abs(desired)))


def allocate_continuous(assets, requested, seconds, epoch, powers):
    """Share adjustable power by feasible headroom, including obligatory EV charging."""
    bounds = [(a.flex_min_kw - base, a.flex_max_kw - base) for a, base in assets]
    preferred = [max(low, min(0, high)) for low, high in bounds]
    residual = requested - sum(preferred)
    room = [(high - start if residual > 0 else start - low) for (low, high), start in zip(bounds, preferred)]
    capacity = sum(room)
    fraction = max(-1, min(1, residual / capacity)) if capacity > 0 else 0
    trials = []
    for (asset, base), start, margin in zip(assets, preferred, room):
        trial = copy(asset.model)
        command = base + start + fraction * margin
        powers[asset.der_id] = trial.step(seconds, epoch, "eim", command, False).actual_kw
        trials.append((asset, trial))
    return trials


class EIMService(GridServiceAlgorithm):
    id = "eim"
    name = "EIM Real-Time"
    subtitle = "5-minute Energy Imbalance Market tracking with deadband, comfort, and ramp limits"
    objective_label = (
        "Track 5-minute real-time balancing targets within the deadband and ramp cap "
        "while avoiding thermal comfort excursions."
    )
    PARAM_SCHEMA = [
        ParamSpec(
            key="tracking_gain",
            label="Proportional Tracking Gain",
            group="Tracking Control",
            type="float",
            min=0.20,
            max=1.50,
            step=0.05,
            default=0.95,
            unit="",
            description="Gain applied to the 5-minute imbalance error signal.",
        ),
        ParamSpec(
            key="deadband_kw",
            label="Signal Deadband",
            group="Tracking Control",
            type="float",
            min=0.0,
            max=50.0,
            step=0.5,
            default=2.0,
            unit="kW",
            description="Imbalance deviations smaller than this band require no actuation.",
        ),
        ParamSpec(
            key="comfort_penalty",
            label="Thermal Comfort Penalty",
            group="Fleet Guardrails",
            type="float",
            min=0.0,
            max=2.0,
            step=0.1,
            default=0.6,
            unit="",
            description="Higher values shield HVAC and water heaters near temperature bounds.",
        ),
        ParamSpec(
            key="ramp_limit_kw",
            label="Fleet Ramp Limit",
            group="Fleet Guardrails",
            type="float",
            min=1.0,
            max=100.0,
            step=1.0,
            default=25.0,
            unit="kW/5m",
            description="Maximum step-to-step change in aggregate fleet regulation output.",
        ),
    ]

    def run(self, feeder_ctx: FeederContext, params: Dict[str, Any]) -> Dict[str, Any]:
        t0 = time.perf_counter()
        p = self.resolve_params(params)

        gain = float(p["tracking_gain"])
        deadband = float(p["deadband_kw"])
        comfort_pen = float(p["comfort_penalty"])
        ramp_lim = float(p["ramp_limit_kw"]) * feeder_ctx.step_seconds / 300
        limited_steps = []

        assets = feeder_ctx.spawn_assets()
        assets_by_id = {a.der_id: a for a in assets}

        flex_cap = signal_capacity(assets)

        algo_kw: List[float] = []
        target_kw: List[float] = []
        v_min_pu: List[float] = []
        v_med_pu: List[float] = []
        v_max_pu: List[float] = []
        obj_pct: List[float] = []
        v_sev_list: List[int] = []
        t_sev_list: List[int] = []
        c_sev_list: List[int] = []
        snapshots: List[List[Dict[str, Any]]] = []

        prev_fleet_delta_kw = 0.0

        for step_idx in range(feeder_ctx.steps):
            epoch_s = feeder_ctx.start_epoch + step_idx * feeder_ctx.step_seconds
            base_val = feeder_ctx.base_kw[step_idx]
            desired_delta = eim_imbalance_signal_kw(step_idx, feeder_ctx.step_seconds, flex_cap)
            target_kw.append(base_val - desired_delta)
            effective = math.copysign(max(0.0, abs(desired_delta) - deadband), desired_delta)
            requested = gain * effective
            lower = prev_fleet_delta_kw - ramp_lim
            upper = prev_fleet_delta_kw + ramp_lim
            target = max(lower, min(upper, requested))

            der_p, der_q = {}, {}
            continuous = []
            thermal = []
            fixed = 0.0
            seconds = feeder_ctx.step_seconds
            for a in assets:
                model = a.model
                did = a.der_id
                der_p[did] = der_q[did] = 0.0
                if model is None:
                    continue
                a.flex_min_kw, a.flex_max_kw = feeder_ctx.compute_flex_bounds(a, step_idx, epoch_s)
                flex = model.compute_flexibility(step_idx, epoch_s, seconds, "eim")
                if isinstance(model, (BatteryStorageModel, EVModel)):
                    continuous.append((a, flex.baseline_kw))
                elif isinstance(model, ETPThermalModel):
                    # Preview the discrete switch on an independent thermostat.
                    natural = natural_step(copy(model), seconds, epoch_s)
                    thermal.append((a, flex, natural.relief_kw))
                    fixed += natural.relief_kw
                else:
                    der_p[did] = natural_step(model, seconds, epoch_s).actual_kw

            # Keep sufficient continuously adjustable capacity to cover a switch
            # or a mandatory EV charge without exceeding the aggregate ramp.
            low = sum(a.flex_min_kw - base for a, base in continuous)
            high = sum(a.flex_max_kw - base for a, base in continuous)
            for a, flex, natural_delta in thermal:
                model = a.model
                shed = target > fixed
                can_switch = flex.sheddable_kw > 0 if shed else flex.bid_kw < 0
                command = 0.0 if shed else -a.rated_kw
                if can_switch:
                    proposal = copy(model).step(seconds, epoch_s, "eim", command, shed)
                    candidate = fixed + proposal.relief_kw - natural_delta
                    penalty = comfort_pen * abs(candidate - fixed) * 0.25
                    can_switch = (
                        candidate + low <= upper
                        and candidate + high >= lower
                        and abs(candidate - target) + penalty < abs(fixed - target)
                    )
                if can_switch:
                    out = model.step(seconds, epoch_s, "eim", command, shed)
                else:
                    out = natural_step(model, seconds, epoch_s)
                der_p[a.der_id] = out.actual_kw
                fixed += out.relief_kw - natural_delta

            # Feeder losses and terminal voltage can change the delivered ramp.
            # Re-solve the same clock interval with trial storage states, then
            # advance each battery and vehicle exactly once on the accepted plan.
            updates = feeder_ctx.load_updates_for_step(step_idx)
            residual = max(low, min(high, target - fixed))
            for _ in range(6):
                trials = allocate_continuous(continuous, residual, seconds, epoch_s, der_p)
                snap = feeder_ctx.backend.solve(step_idx, der_p, der_q, assets_by_id, updates)
                delivered = base_val - snap.substation_kw
                if not math.isfinite(delivered) or lower - 1e-8 <= delivered <= upper + 1e-8:
                    break
                # Aim just inside the limit to absorb watt-level rounding.
                margin = min(0.002, ramp_lim / 10)
                boundary = upper - margin if delivered > upper else lower + margin
                revised = max(low, min(high, residual + boundary - delivered))
                if abs(revised - residual) < 1e-6:
                    break
                residual = revised
            for asset, trial in trials:
                asset.model = trial
            if math.isfinite(delivered):
                if abs(delivered - prev_fleet_delta_kw) > ramp_lim + 1e-4:
                    limited_steps.append(step_idx)
                prev_fleet_delta_kw = delivered
            obj_pct.append(eim_score(desired_delta, delivered, deadband))

            v_sev, t_sev, c_sev, top_rows = feeder_ctx.evaluate_step_constraints(snap, assets, der_p, der_q)
            algo_kw.append(snap.substation_kw)
            v_min_pu.append(snap.v_min_pu)
            v_med_pu.append(snap.v_med_pu)
            v_max_pu.append(snap.v_max_pu)
            v_sev_list.append(v_sev)
            t_sev_list.append(t_sev)
            c_sev_list.append(c_sev)
            snapshots.append(top_rows)

        result = feeder_ctx.build_result(
            algorithm=self,
            params=p,
            algo_kw=algo_kw,
            target_kw=target_kw,
            v_min_pu=v_min_pu,
            v_med_pu=v_med_pu,
            v_max_pu=v_max_pu,
            obj_pct=obj_pct,
            v_sev=v_sev_list,
            t_sev=t_sev_list,
            c_sev=c_sev_list,
            der_snapshots=snapshots,
            solve_sec=time.perf_counter() - t0,
        )
        result["meta"]["ramp_limit_kw_per_step"] = ramp_lim
        result["meta"]["ramp_violation_steps"] = limited_steps
        return result
