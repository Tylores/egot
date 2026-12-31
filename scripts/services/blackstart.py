"""Blackstart cold-load pickup sequencing with BESS support and WH delay."""

from __future__ import annotations

import math
import time
from typing import Any, Dict, List

from der_models import BatteryStorageModel, ETPThermalModel, SolarPVModel

from .base import FeederContext, GridServiceAlgorithm, ParamSpec


class BlackstartService(GridServiceAlgorithm):
    id = "blackstart"
    name = "Blackstart"
    subtitle = "Cold-load pickup sequencing with BESS inrush support and water-heater delay"
    objective_label = (
        "Energize post-outage residential loads in staggered groups while holding "
        "inrush below the feeder cap and keeping bus voltages above 0.95 pu."
    )
    PARAM_SCHEMA = [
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
            group="Grid-Forming Support",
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
            group="Grid-Forming Support",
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

        # Cold-load pickup window covers the first ~15% of the horizon (min 6 steps, max 24 steps)
        pickup_steps = max(6, min(24, int(feeder_ctx.steps * 0.15)))
        steps_per_group = max(1, pickup_steps // groups)

        # Simulate cold-start initial temperatures slightly below normal deadband
        for a in assets:
            if isinstance(a.model, ETPThermalModel):
                if a.model.is_heating:
                    a.model.t_in_c = a.model.t_min_c - 0.8
                else:
                    a.model.t_in_c = a.model.t_max_c + 0.8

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
            cap_kw = base_val * inrush_cap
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
                group_release_step = g_idx * steps_per_group

                if isinstance(m, BatteryStorageModel):
                    if in_pickup:
                        inj = min(fmax, bess_support_kw)
                        q_sup = min(a.rated_kvar, 0.35 * a.rated_kvar)
                        out = m.step(
                            feeder_ctx.step_seconds,
                            epoch_s,
                            "blackstart",
                            scheduled_kw=inj,
                            dr_shed_active=False,
                            q_kvar=q_sup,
                        )
                    else:
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "baseline", scheduled_kw=0.0, dr_shed_active=False)
                elif isinstance(m, ETPThermalModel):
                    hold_wh = a.der_type == "water_heater" and step_idx < wh_delay_steps
                    hold_group = in_pickup and step_idx < group_release_step
                    if hold_wh or hold_group:
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "blackstart", scheduled_kw=0.0, dr_shed_active=True)
                    else:
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "baseline", scheduled_kw=0.0, dr_shed_active=False)
                elif isinstance(m, SolarPVModel):
                    out = m.step(feeder_ctx.step_seconds, epoch_s, "baseline", scheduled_kw=0.0, dr_shed_active=False)
                else:
                    if in_pickup and step_idx < group_release_step:
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "blackstart", scheduled_kw=0.0, dr_shed_active=True)
                    else:
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "baseline", scheduled_kw=0.0, dr_shed_active=False)

                der_p[a.der_id] = float(out.actual_kw)
                der_q[a.der_id] = float(out.actual_kvar)

            # Model unmitigated cold-load inrush multiplier when loads re-energize simultaneously
            load_updates = feeder_ctx.load_updates_for_step(step_idx)
            if in_pickup:
                # Staggered groups reduce coincident cold-load surge factor
                released_frac = min(1.0, (step_idx // steps_per_group + 1) / groups)
                coincident_boost = 1.0 + (0.65 / groups) * math.exp(-step_idx / max(2.0, pickup_steps * 0.45)) * released_frac
                load_updates = {k: v * coincident_boost for k, v in load_updates.items()}

            snap = feeder_ctx.backend.solve(step_idx, der_p, der_q, assets_by_id, load_updates)

            # Add cold-load inrush surge cleanly on synthetic fallback too
            effective_kw = snap.substation_kw
            if in_pickup and not feeder_ctx.backend.is_opendss:
                coincident_extra = base_val * (0.55 / groups) * math.exp(-step_idx / max(2.0, pickup_steps * 0.45))
                effective_kw = round(max(0.0, snap.substation_kw + coincident_extra), 4)

            if in_pickup:
                inrush_over = max(0.0, effective_kw - cap_kw)
                volt_under = max(0.0, 0.95 - snap.v_min_pu)
                score = 100.0 - (inrush_over / max(2.0, 0.35 * base_val)) * 60.0 - (volt_under / 0.04) * 50.0
            else:
                volt_under = max(0.0, 0.95 - snap.v_min_pu)
                score = 100.0 - (volt_under / 0.04) * 50.0
            obj_pct.append(max(0.0, min(100.0, score)))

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
