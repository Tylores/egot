"""Day-Ahead TOU arbitrage, peak shaving, and water-heater preheating service."""

from __future__ import annotations

import time
from typing import Any, Dict, List

from der_models import BatteryStorageModel, ETPThermalModel, EVModel, SolarPVModel

from .base import FeederContext, GridServiceAlgorithm, ParamSpec


def _tou_price_signal(hour: float) -> float:
    """Normalized 24h Time-of-Use tariff signal in [-1.0 (off-peak), +1.0 (peak)]."""
    if 16.0 <= hour < 21.0:
        return 1.0  # Evening peak
    if 11.0 <= hour < 15.0:
        return -0.75  # Midday solar surplus valley
    if 0.0 <= hour < 6.0:
        return -0.85  # Overnight off-peak
    return 0.15  # Shoulder hours


class DayAheadService(GridServiceAlgorithm):
    id = "day_ahead"
    name = "Day-Ahead"
    subtitle = "24h Time-of-Use arbitrage, peak shaving, and ETP water-heater preheating"
    objective_label = (
        "Flatten evening feeder peak load and shift flexible energy into low-price "
        "hours while maintaining battery SoC reserve and thermal comfort."
    )
    PARAM_SCHEMA = [
        ParamSpec(
            key="price_weight",
            label="TOU Price Arbitrage Weight",
            group="Economic Weights",
            type="float",
            min=0.0,
            max=2.0,
            step=0.05,
            default=1.0,
            unit="",
            description="Strength of Time-of-Use charge/discharge arbitrage response.",
        ),
        ParamSpec(
            key="peak_shave_weight",
            label="Feeder Peak-Shave Weight",
            group="Economic Weights",
            type="float",
            min=0.0,
            max=2.0,
            step=0.05,
            default=0.8,
            unit="",
            description="Priority placed on clipping net substation load above the daily mean.",
        ),
        ParamSpec(
            key="soc_reserve_pct",
            label="Battery SoC Reserve Floor",
            group="Asset Guardrails",
            type="float",
            min=10.0,
            max=50.0,
            step=2.5,
            default=20.0,
            unit="%",
            description="Minimum battery state-of-charge reserved for backup/contingency.",
        ),
        ParamSpec(
            key="preheat_margin_c",
            label="WH Preheat Margin",
            group="Asset Guardrails",
            type="float",
            min=0.0,
            max=4.0,
            step=0.25,
            default=1.5,
            unit="°C",
            description="Extra thermal headroom used to preheat water heaters ahead of peak.",
        ),
    ]

    def run(self, feeder_ctx: FeederContext, params: Dict[str, Any]) -> Dict[str, Any]:
        t0 = time.perf_counter()
        p = self.resolve_params(params)

        price_w = float(p["price_weight"])
        peak_w = float(p["peak_shave_weight"])
        soc_reserve = float(p["soc_reserve_pct"]) / 100.0
        preheat_c = float(p["preheat_margin_c"])

        assets = feeder_ctx.spawn_assets()
        assets_by_id = {a.der_id: a for a in assets}

        base_mean_kw = sum(feeder_ctx.base_kw) / max(1, len(feeder_ctx.base_kw))
        base_peak_kw = max(feeder_ctx.base_kw) if feeder_ctx.base_kw else 1.0
        total_bess_kw = sum(a.rated_kw for a in assets if isinstance(a.model, BatteryStorageModel))
        total_wh_kw = sum(a.rated_kw for a in assets if a.der_type == "water_heater")
        flex_cap_kw = max(2.0, total_bess_kw + 0.5 * total_wh_kw)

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

        for step_idx in range(feeder_ctx.steps):
            epoch_s = feeder_ctx.start_epoch + step_idx * feeder_ctx.step_seconds
            hour = feeder_ctx.backend.local_hour(step_idx)
            tou = _tou_price_signal(hour)
            base_val = feeder_ctx.base_kw[step_idx]

            # Desired feeder target blends valley-filling during off-peak with peak clipping
            peak_excess = max(0.0, base_val - base_mean_kw)
            peak_cut = peak_excess * min(0.85, 0.45 * peak_w)
            tou_shift = tou * 0.35 * price_w * flex_cap_kw
            desired_delta_inject = peak_cut + tou_shift
            # Cap desired shift to realistic feeder/fleet envelope
            desired_delta_inject = max(-0.65 * flex_cap_kw, min(0.85 * flex_cap_kw, desired_delta_inject))
            step_target = max(0.0, base_val - desired_delta_inject)
            target_kw.append(step_target)

            der_p: Dict[str, float] = {}
            der_q: Dict[str, float] = {}
            for a in assets:
                fmin, fmax = feeder_ctx.compute_flex_bounds(a, step_idx, epoch_s)
                a.flex_min_kw, a.flex_max_kw = fmin, fmax
                m = a.model
                if m is None:
                    der_p[a.der_id] = 0.0
                    der_q[a.der_id] = 0.0
                    continue

                flex = m.compute_flexibility(step_idx, epoch_s, feeder_ctx.step_seconds, "day-ahead")
                sched_p = 0.0
                dr_shed = False
                scenario_mode = "day-ahead"

                if isinstance(m, BatteryStorageModel):
                    # Enforce user-selected SoC reserve floor dynamically
                    eff_soc_min = max(m.soc_min, soc_reserve)
                    dt_h = feeder_ctx.step_seconds / 3600.0
                    avail_dis = max(0.0, (m.soc - eff_soc_min) * m.capacity_kwh * m.eta_d / max(1e-6, dt_h))
                    avail_dis = min(m.rated_kw, avail_dis)
                    a.flex_max_kw = round(avail_dis, 3)

                    drive = 0.55 * price_w * tou + 0.45 * peak_w * (peak_excess / max(1.0, base_peak_kw - base_mean_kw + 1.0))
                    if drive > 0.15:
                        sched_p = min(avail_dis, m.rated_kw * min(1.0, drive))
                    elif drive < -0.15:
                        sched_p = max(fmin, m.rated_kw * max(-1.0, drive))
                    else:
                        sched_p = 0.0
                elif isinstance(m, EVModel):
                    sched_p = fmax if tou > 0.2 else flex.bid_kw
                elif isinstance(m, SolarPVModel):
                    sched_p, _ = m.available_power_kw(epoch_s)
                elif isinstance(m, ETPThermalModel) and a.der_type == "water_heater":
                    # Preheat ahead of evening peak (13:00-16:00), coast during peak (16:00-21:00)
                    if 13.0 <= hour < 16.0 and preheat_c > 0.05 and m.t_in_c < (m.t_max_c + preheat_c):
                        # Force heating ON within preheat margin
                        sched_p = -m.rated_kw
                    elif 16.0 <= hour < 21.0 and (price_w > 0.2 or peak_w > 0.2) and flex.sheddable_kw > 0:
                        dr_shed = True
                        scenario_mode = "reserve"
                    else:
                        scenario_mode = "baseline"
                else:
                    scenario_mode = "baseline"

                out = m.step(
                    dt_s=feeder_ctx.step_seconds,
                    epoch_s=epoch_s,
                    scenario=scenario_mode,
                    scheduled_kw=sched_p,
                    dr_shed_active=dr_shed,
                )
                der_p[a.der_id] = float(out.actual_kw)
                der_q[a.der_id] = float(out.actual_kvar)

            snap = feeder_ctx.backend.solve(
                step_idx, der_p, der_q, assets_by_id, feeder_ctx.load_updates_for_step(step_idx)
            )
            achieved_err = abs(snap.substation_kw - step_target)
            denom = max(3.0, abs(base_val - step_target) + 0.08 * base_mean_kw)
            score = 100.0 * max(0.0, 1.0 - achieved_err / denom)
            if snap.v_min_pu < 0.95 or snap.v_max_pu > 1.05:
                score *= 0.85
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
