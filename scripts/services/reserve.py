"""DR Reserve contingency load-shed service with thermal rebound damping."""

from __future__ import annotations

import time
import math
from typing import Any, Dict, List

from der_models import BatteryStorageModel, ETPThermalModel, EVModel

from .base import FeederContext, GridServiceAlgorithm, ParamSpec, natural_step


def reserve_event_window(steps: int) -> tuple[int, int, int]:
    """Return (event_start, event_end, rebound_end) indices scaled to any horizon length."""
    if steps <= 2:
        return 0, 1, steps
    if steps >= 228:
        # 24h 5-min horizon: 17:00-19:00 event (steps 204..228), rebound 19:00-20:30 (228..246)
        return 204, min(steps, 228), min(steps, 246)
    s0 = max(1, int(steps * 0.45))
    s1 = min(steps - 1, max(s0 + 2, int(steps * 0.70)))
    s2 = min(steps, max(s1 + 2, int(steps * 0.90)))
    return s0, s1, s2


def reserve_metrics(base, actual, seconds, requested, *, voltages=()):
    """Count capped delivered kWh only within the contingency window."""
    start, end, recovery = reserve_event_window(len(base))
    scores = [None] * len(base)
    delivered = requested_energy = 0.0
    rebound = []
    hours = seconds / 3600
    for i in range(start, recovery):
        if not all(math.isfinite(series[i]) for series in (base, actual, *voltages)):
            continue
        if i < end:
            response = min(requested, max(0.0, base[i] - actual[i]))
            delivered += response * hours
            requested_energy += requested * hours
            scores[i] = 100 * response / requested
        else:
            rebound.append(max(0.0, actual[i] - base[i]))
    return scores, {
        "event_start_step": start, "event_end_step_exclusive": end,
        "requested_kwh": requested_energy, "delivered_kwh": delivered,
        "attainment_pct": 100 * delivered / requested_energy if requested_energy else None,
        "rebound_peak_kw": max(rebound, default=0), "rebound_kwh": sum(rebound) * hours,
    }


class ReserveService(GridServiceAlgorithm):
    id = "reserve"
    name = "DR Reserve"
    subtitle = "Contingency load shed prioritization with staggered post-event rebound damping"
    objective_label = (
        "Deliver the requested contingency load reduction throughout the reserve window "
        "and damp post-event thermal rebound spikes."
    )
    PARAM_SCHEMA = [
        ParamSpec(
            key="target_shed_kw",
            label="Target Contingency Shed",
            group="Event Target",
            type="float",
            min=1.0,
            max=200.0,
            step=1.0,
            default=20.0,
            unit="kW",
            description="Aggregate feeder net load reduction requested during the contingency event.",
        ),
        ParamSpec(
            key="wh_priority",
            label="Water Heater Shed Priority",
            group="Asset Prioritization",
            type="float",
            min=0.0,
            max=2.0,
            step=0.1,
            default=1.2,
            unit="",
            description="Dispatch preference for shedding water heaters first.",
        ),
        ParamSpec(
            key="hvac_priority",
            label="HVAC Shed Priority",
            group="Asset Prioritization",
            type="float",
            min=0.0,
            max=2.0,
            step=0.1,
            default=1.0,
            unit="",
            description="Dispatch preference for shedding air-conditioning / heat pumps.",
        ),
        ParamSpec(
            key="rebound_damping",
            label="Post-Event Rebound Damping",
            group="Recovery Control",
            type="float",
            min=0.0,
            max=1.0,
            step=0.05,
            default=0.65,
            unit="",
            description="Fraction of deferred TCLs restored in staggered waves after the event.",
        ),
    ]

    def run(self, feeder_ctx: FeederContext, params: Dict[str, Any]) -> Dict[str, Any]:
        t0 = time.perf_counter()
        p = self.resolve_params(params)

        target_shed = float(p["target_shed_kw"])
        wh_prio = float(p["wh_priority"])
        hvac_prio = float(p["hvac_priority"])
        rebound_damp = float(p["rebound_damping"])

        assets = feeder_ctx.spawn_assets()
        assets_by_id = {a.der_id: a for a in assets}
        ev_start, ev_end, reb_end = reserve_event_window(feeder_ctx.steps)

        algo_kw: List[float] = []
        target_kw: List[float] = []
        v_min_pu: List[float] = []
        v_med_pu: List[float] = []
        v_max_pu: List[float] = []
        v_sev_list: List[int] = []
        t_sev_list: List[int] = []
        c_sev_list: List[int] = []
        snapshots: List[List[Dict[str, Any]]] = []

        # Deterministic stagger cohorts for post-event rebound restoration
        cohort_by_id = {a.der_id: (idx % 4) for idx, a in enumerate(assets)}

        for step_idx in range(feeder_ctx.steps):
            epoch_s = feeder_ctx.start_epoch + step_idx * feeder_ctx.step_seconds
            base_val = feeder_ctx.base_kw[step_idx]
            in_event = ev_start <= step_idx < ev_end
            in_rebound = ev_end <= step_idx < reb_end

            step_target = base_val - target_shed if in_event else base_val
            target_kw.append(step_target)

            # Rank candidate assets by priority during the reserve event
            ranked: List[tuple[float, int]] = []
            for idx, a in enumerate(assets):
                fmin, fmax = feeder_ctx.compute_flex_bounds(a, step_idx, epoch_s)
                a.flex_min_kw, a.flex_max_kw = fmin, fmax
                if a.der_type == "water_heater":
                    score_p = wh_prio
                elif a.der_type == "hvac":
                    score_p = hvac_prio
                elif isinstance(a.model, BatteryStorageModel):
                    score_p = 0.85
                else:
                    score_p = 0.25
                ranked.append((score_p, idx))
            ranked.sort(key=lambda pair: (-pair[0], pair[1]))

            remaining_shed = target_shed if in_event else 0.0
            chosen_shed: Dict[str, bool] = {}
            chosen_bess_kw: Dict[str, float] = {}

            if in_event:
                for prio, idx in ranked:
                    if remaining_shed <= 0.05 or prio <= 0.0:
                        break
                    a = assets[idx]
                    m = a.model
                    if isinstance(m, (ETPThermalModel, EVModel)):
                        available = m.compute_flexibility(
                            step_idx, epoch_s, feeder_ctx.step_seconds, "reserve").sheddable_kw
                        if available > 0:
                            chosen_shed[a.der_id] = True
                            remaining_shed = max(0.0, remaining_shed - available)
                    elif isinstance(m, BatteryStorageModel) and a.flex_max_kw > 0.05:
                        dis = min(a.flex_max_kw, remaining_shed)
                        chosen_bess_kw[a.der_id] = dis
                        remaining_shed = max(0.0, remaining_shed - dis)

            der_p: Dict[str, float] = {}
            der_q: Dict[str, float] = {}
            rebound_progress = (
                (step_idx - ev_end + 1) / max(1, reb_end - ev_end) if in_rebound else 1.0
            )

            for a in assets:
                m = a.model
                if m is None:
                    der_p[a.der_id] = 0.0
                    der_q[a.der_id] = 0.0
                    continue

                flex = m.compute_flexibility(step_idx, epoch_s, feeder_ctx.step_seconds, "reserve")
                if in_event and chosen_shed.get(a.der_id, False):
                    out = m.step(feeder_ctx.step_seconds, epoch_s, "reserve", scheduled_kw=0.0, dr_shed_active=True)
                elif in_event and a.der_id in chosen_bess_kw:
                    out = m.step(
                        feeder_ctx.step_seconds,
                        epoch_s,
                        "reserve",
                        scheduled_kw=chosen_bess_kw[a.der_id],
                        dr_shed_active=False,
                    )
                elif in_rebound and isinstance(m, ETPThermalModel) and rebound_damp > 0.05:
                    # Hold later cohorts offline briefly so post-DR thermal rebound stays flat
                    cohort_frac = (cohort_by_id[a.der_id] + 1) / 4.0
                    hold_shed = rebound_progress < (cohort_frac * rebound_damp) and flex.sheddable_kw > 0
                    out = m.step(
                        feeder_ctx.step_seconds,
                        epoch_s,
                        "reserve" if hold_shed else "baseline",
                        scheduled_kw=0.0,
                        dr_shed_active=hold_shed,
                    )
                elif in_rebound and isinstance(m, BatteryStorageModel) and rebound_damp > 0.1:
                    # BESS cushions any residual post-event thermal rebound
                    cushion = min(a.flex_max_kw, a.rated_kw * 0.35 * rebound_damp)
                    out = m.step(feeder_ctx.step_seconds, epoch_s, "reserve", scheduled_kw=cushion, dr_shed_active=False)
                else:
                    out = natural_step(m, feeder_ctx.step_seconds, epoch_s)

                der_p[a.der_id] = float(out.actual_kw)
                der_q[a.der_id] = float(out.actual_kvar)

            snap = feeder_ctx.backend.solve(
                step_idx, der_p, der_q, assets_by_id, feeder_ctx.load_updates_for_step(step_idx)
            )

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

        obj_pct, summary = reserve_metrics(feeder_ctx.base_kw, algo_kw, feeder_ctx.step_seconds, target_shed,
                                          voltages=(v_min_pu, v_med_pu, v_max_pu))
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
        result["reserve"] = summary
        return result
