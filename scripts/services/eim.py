"""EIM Real-Time 5-minute Energy Imbalance Market AGC tracking service."""

from __future__ import annotations

import math
import time
from typing import Any, Dict, List

from der_models import BatteryStorageModel, ETPThermalModel, EVModel, SolarPVModel

from .base import FeederContext, GridServiceAlgorithm, ParamSpec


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
        ramp_lim = float(p["ramp_limit_kw"])

        assets = feeder_ctx.spawn_assets()
        assets_by_id = {a.der_id: a for a in assets}

        flex_cap = sum(
            a.rated_kw
            for a in assets
            if isinstance(a.model, (BatteryStorageModel, ETPThermalModel, EVModel))
        )
        flex_cap = max(5.0, flex_cap)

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
            step_target = max(0.0, base_val - desired_delta)
            target_kw.append(step_target)

            # Apply deadband, gain, and fleet ramp limit
            if abs(desired_delta) <= deadband:
                cmd_delta = 0.0
            else:
                effective_err = math.copysign(abs(desired_delta) - deadband, desired_delta)
                raw_cmd = gain * effective_err
                delta_change = max(-ramp_lim, min(ramp_lim, raw_cmd - prev_fleet_delta_kw))
                cmd_delta = prev_fleet_delta_kw + delta_change

            # Compute per-DER participation weights (BESS first, TCLs modulated by comfort_penalty)
            weights: Dict[str, float] = {}
            for a in assets:
                fmin, fmax = feeder_ctx.compute_flex_bounds(a, step_idx, epoch_s)
                a.flex_min_kw, a.flex_max_kw = fmin, fmax
                m = a.model
                if isinstance(m, BatteryStorageModel):
                    weights[a.der_id] = max(0.1, a.rated_kw * 1.4)
                elif isinstance(m, EVModel):
                    weights[a.der_id] = max(0, fmax - fmin)
                elif isinstance(m, ETPThermalModel):
                    # Distance to comfort edge reduces participation when comfort_penalty is high
                    mid = 0.5 * (m.t_min_c + m.t_max_c)
                    half = max(0.5, 0.5 * (m.t_max_c - m.t_min_c))
                    proximity = min(1.0, abs(m.t_in_c - mid) / half)
                    attenuation = max(0.05, 1.0 - comfort_pen * 0.55 * proximity)
                    weights[a.der_id] = a.rated_kw * 0.7 * attenuation
                else:
                    weights[a.der_id] = 0.0

            w_sum = sum(weights.values())
            der_p: Dict[str, float] = {}
            der_q: Dict[str, float] = {}
            actual_fleet_delta = 0.0

            for a in assets:
                m = a.model
                if m is None:
                    der_p[a.der_id] = 0.0
                    der_q[a.der_id] = 0.0
                    continue

                flex = m.compute_flexibility(step_idx, epoch_s, feeder_ctx.step_seconds, "eim")
                alloc = (cmd_delta * weights[a.der_id] / w_sum) if w_sum > 1e-9 else 0.0

                if isinstance(m, BatteryStorageModel):
                    sched = max(a.flex_min_kw, min(a.flex_max_kw, alloc))
                    out = m.step(feeder_ctx.step_seconds, epoch_s, "eim", scheduled_kw=sched, dr_shed_active=False)
                    actual_fleet_delta += float(out.actual_kw)
                elif isinstance(m, EVModel):
                    out = m.step(feeder_ctx.step_seconds, epoch_s, "eim", flex.baseline_kw + alloc, False)
                    actual_fleet_delta += out.relief_kw
                elif isinstance(m, SolarPVModel):
                    out = m.step(feeder_ctx.step_seconds, epoch_s, "baseline", scheduled_kw=0.0, dr_shed_active=False)
                elif isinstance(m, ETPThermalModel):
                    if alloc > 0.35 * a.rated_kw and flex.sheddable_kw > 0:
                        # Shed TCL load to provide upward regulation
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "reserve", scheduled_kw=0.0, dr_shed_active=True)
                    elif alloc < -0.35 * a.rated_kw:
                        # Pre-cool / pre-heat to absorb excess energy
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "eim", scheduled_kw=-a.rated_kw, dr_shed_active=False)
                    else:
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "baseline", scheduled_kw=0.0, dr_shed_active=False)
                    actual_fleet_delta += out.relief_kw
                else:
                    out = m.step(feeder_ctx.step_seconds, epoch_s, "baseline", scheduled_kw=0.0, dr_shed_active=False)

                der_p[a.der_id] = float(out.actual_kw)
                der_q[a.der_id] = float(out.actual_kvar)

            prev_fleet_delta_kw = actual_fleet_delta

            snap = feeder_ctx.backend.solve(
                step_idx, der_p, der_q, assets_by_id, feeder_ctx.load_updates_for_step(step_idx)
            )

            track_err = abs(snap.substation_kw - step_target)
            if abs(desired_delta) <= deadband and track_err <= max(deadband, 1.5):
                score = 100.0
            else:
                denom = max(deadband + 1.5, abs(desired_delta))
                score = 100.0 * max(0.0, 1.0 - track_err / denom)
            obj_pct.append(score)

            v_sev, t_sev, c_sev, top_rows = feeder_ctx.evaluate_step_constraints(
                snap, assets, der_p, der_q
            )
            algo_kw.append(snap.substation_kw)
            v_min_pu.append(snap.v_min_pu)
            v_med_pu.append(snap.v_med_pu)
            v_max_pu.append(snap.v_max_pu)
            v_sev_list.append(v_sev)
            t_sev_list.append(t_sev)
            c_sev_list.append(c_sev)
            snapshots.append(top_rows)

        return feeder_ctx.build_result(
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
