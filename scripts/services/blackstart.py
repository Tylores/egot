"""Energized feeder cold-load pickup. The upstream source regulates voltage
throughout the run. Island formation and grid-forming dynamics are outside this model.
"""

from __future__ import annotations

import math
import time
from typing import Any, Dict, List

from der_models import BatteryStorageModel, ETPThermalModel, SolarPVModel

from .base import FeederContext, GridServiceAlgorithm, ParamSpec, natural_step


class BlackstartService(GridServiceAlgorithm):
    id = "blackstart"
    name = "Blackstart"
    subtitle = "Energized feeder cold-load pickup with battery support and water-heater delay"
    objective_label = (
        "Energize post-outage residential loads in staggered groups while holding "
        "inrush below the feeder cap and keeping bus voltages above 0.95 pu."
    )
    PARAM_SCHEMA = [
        ParamSpec("pickup_minutes", "Pickup Duration", "Pickup Sequencing", "int", 1, 240, 1, 60, "min"),
        ParamSpec(
            key="stagger_groups",
            label="Restoration Stagger Groups",
            group="Pickup Sequencing",
            type="int",
            min=1,
            max=8,
            step=1,
            default=4,
            unit="groups",
            description="Number of sequential load restoration cohorts during cold-load pickup.",
        ),
        ParamSpec(
            key="inrush_cap_pu",
            label="Feeder Inrush Cap",
            group="Pickup Sequencing",
            type="float",
            min=1.05,
            max=2.00,
            step=0.05,
            default=1.25,
            unit="pu",
            description="Maximum allowable pickup demand relative to steady-state baseline.",
        ),
        ParamSpec(
            key="bess_support_w",
            label="BESS Restoration Support",
            group="Pickup Support",
            type="float",
            min=0.0,
            max=10000.0,
            step=250.0,
            default=4000.0,
            unit="W",
            description="Per-battery active injection dispatched to cushion cold-load pickup.",
        ),
        ParamSpec(
            key="wh_delay_min",
            label="Water Heater Hold-Off Delay",
            group="Pickup Support",
            type="float",
            min=0.0,
            max=90.0,
            step=5.0,
            default=25.0,
            unit="min",
            description="Minutes water heaters remain held off after feeder re-energization.",
        ),
    ]

    def run(self, feeder_ctx: FeederContext, params: Dict[str, Any]) -> Dict[str, Any]:
        t0 = time.perf_counter()
        p = self.resolve_params(params)

        groups = max(1, int(p["stagger_groups"]))
        inrush_cap = float(p["inrush_cap_pu"])
        bess_support_kw = float(p["bess_support_w"]) / 1000.0
        wh_delay_steps = int(math.ceil(float(p["wh_delay_min"]) * 60.0 / max(1, feeder_ctx.step_seconds)))

        assets = feeder_ctx.spawn_assets()
        assets_by_id = {a.der_id: a for a in assets}

        duration_s = p["pickup_minutes"] * 60
        pickup_steps = math.ceil(duration_s / feeder_ctx.step_seconds)
        multipliers = []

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

        group_by_id = {a.der_id: (idx % groups) for idx, a in enumerate(assets)}

        for step_idx in range(feeder_ctx.steps):
            epoch_s = feeder_ctx.start_epoch + step_idx * feeder_ctx.step_seconds
            base_val = feeder_ctx.base_kw[step_idx]
            cap_kw = base_val + max(0, base_val) * (inrush_cap - 1)
            in_pickup = step_idx < pickup_steps

            # Target stays bounded by the inrush cap during cold-load pickup
            target_kw.append(cap_kw if in_pickup else base_val)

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

                m.compute_flexibility(step_idx, epoch_s, feeder_ctx.step_seconds, "blackstart")
                g_idx = group_by_id[a.der_id]
                group_release_step = math.ceil(g_idx * duration_s / (groups * feeder_ctx.step_seconds))

                if isinstance(m, BatteryStorageModel):
                    if in_pickup:
                        inj = min(fmax, bess_support_kw)
                        q_sup = min(0.35 * a.rated_kvar, math.sqrt(max(0, m.s_rated_kva**2 - inj**2)))
                        out = m.step(
                            feeder_ctx.step_seconds,
                            epoch_s,
                            "blackstart",
                            scheduled_kw=inj,
                            dr_shed_active=False,
                            q_kvar=q_sup,
                        )
                    else:
                        out = natural_step(m, feeder_ctx.step_seconds, epoch_s)
                elif isinstance(m, ETPThermalModel):
                    hold_wh = a.der_type == "water_heater" and step_idx < wh_delay_steps
                    hold_group = in_pickup and step_idx < group_release_step
                    if hold_wh or hold_group:
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "blackstart", scheduled_kw=0.0, dr_shed_active=True)
                    else:
                        out = natural_step(m, feeder_ctx.step_seconds, epoch_s)
                elif isinstance(m, SolarPVModel):
                    out = natural_step(m, feeder_ctx.step_seconds, epoch_s)
                else:
                    if in_pickup and step_idx < group_release_step:
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "blackstart", scheduled_kw=0.0, dr_shed_active=True)
                    else:
                        out = natural_step(m, feeder_ctx.step_seconds, epoch_s)

                der_p[a.der_id] = float(out.actual_kw)
                der_q[a.der_id] = float(out.actual_kvar)

            # Average each cohort's exponential surge over this physical interval.
            elapsed = step_idx * feeder_ctx.step_seconds
            end = min(duration_s, elapsed + feeder_ctx.step_seconds)
            tau = duration_s * 0.45
            boost = 0.0
            for group in range(groups):
                release = group * duration_s / groups
                start = max(elapsed, release)
                if end > start:
                    boost += (math.exp(-(start - release) / tau) - math.exp(-(end - release) / tau))
            multiplier = 1 + 0.65 * tau * boost / (groups * feeder_ctx.step_seconds)
            multipliers.append(multiplier)
            snap = feeder_ctx.backend.solve(
                step_idx, der_p, der_q, assets_by_id, feeder_ctx.load_updates_for_step(step_idx),
                pickup_multiplier=multiplier,
            )
            effective_kw = snap.substation_kw

            if in_pickup:
                inrush_over = max(0.0, effective_kw - cap_kw)
                volt_under = max(0.0, 0.95 - snap.v_min_pu)
                score = 100.0 - (inrush_over / max(2.0, 0.35 * base_val)) * 60.0 - (volt_under / 0.04) * 50.0
            obj_pct.append(max(0.0, score) if in_pickup else None)

            v_sev, t_sev, c_sev, top_rows = feeder_ctx.evaluate_step_constraints(
                snap, assets, der_p, der_q
            )
            algo_kw.append(effective_kw)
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
        valid = [i for i in range(min(pickup_steps, feeder_ctx.steps))
                 if result["series"]["obj_pct"][i] is not None]
        recovery = next((i for i in range(pickup_steps, feeder_ctx.steps)
                         if 0.95 <= v_min_pu[i] and v_max_pu[i] <= 1.05
                         and abs(algo_kw[i] - feeder_ctx.base_kw[i]) <= 0.05 * max(1, abs(feeder_ctx.base_kw[i]))), None)
        result["series"]["pickup_multiplier"] = multipliers
        result["pickup"] = {
            "model": "energized_cold_load_pickup",
            "peak_kw": max((algo_kw[i] for i in valid), default=None),
            "excess_energy_kwh": sum(max(0, algo_kw[i] - feeder_ctx.base_kw[i])
                                     * min(feeder_ctx.step_seconds, duration_s - i * feeder_ctx.step_seconds)
                                     / 3600 for i in valid),
            "recovery_seconds_after_pickup": (recovery * feeder_ctx.step_seconds - duration_s
                                               if recovery is not None else None),
        }
        return result
