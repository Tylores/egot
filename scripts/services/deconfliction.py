"""Socially concave multi-service deconfliction game coordinating competing grid services."""

from __future__ import annotations

import math
import time
from typing import Any, Dict, List

from der_models import BatteryStorageModel, ETPThermalModel, SolarPVModel

from .base import (
    FeederContext,
    GridServiceAlgorithm,
    ParamSpec,
    eval_volt_var_curve_pu,
)
from .eim import EIMService, eim_imbalance_signal_kw
from .reserve import ReserveService, reserve_event_window
from .volt_var import VoltVarService


class DeconflictionService(GridServiceAlgorithm):
    id = "deconfliction"
    name = "Deconfliction"
    subtitle = "Socially concave weighted-direction game coordinating Volt-Var, EIM, Reserve, and Comfort"
    objective_label = (
        "Coordinate competing Volt-Var, EIM Real-Time, DR Reserve, and Thermal Comfort "
        "objectives simultaneously while bounding single-service loss and respecting physical limits."
    )
    PARAM_SCHEMA = [
        ParamSpec(
            key="w_volt_var",
            label="Volt-Var Priority Weight",
            group="Service Weights",
            type="float",
            min=0.0,
            max=2.0,
            step=0.05,
            default=1.0,
            unit="",
            description="Relative emphasis on keeping feeder bus voltages near nominal 1.00 pu.",
        ),
        ParamSpec(
            key="w_eim",
            label="EIM Tracking Weight",
            group="Service Weights",
            type="float",
            min=0.0,
            max=2.0,
            step=0.05,
            default=1.0,
            unit="",
            description="Relative emphasis on following 5-minute Energy Imbalance Market signals.",
        ),
        ParamSpec(
            key="w_reserve",
            label="DR Reserve Weight",
            group="Service Weights",
            type="float",
            min=0.0,
            max=2.0,
            step=0.05,
            default=0.8,
            unit="",
            description="Relative emphasis on delivering contingency reserve load shed.",
        ),
        ParamSpec(
            key="w_comfort",
            label="Thermal Comfort Weight",
            group="Service Weights",
            type="float",
            min=0.0,
            max=2.0,
            step=0.05,
            default=1.2,
            unit="",
            description="Relative emphasis on keeping water heaters and HVAC inside comfort bands.",
        ),
        ParamSpec(
            key="step_size_eta",
            label="Equilibrium Step Size (η)",
            group="Game Solver",
            type="float",
            min=0.05,
            max=0.80,
            step=0.05,
            default=0.25,
            unit="",
            description="Projected gradient step size for the socially concave Nash update.",
        ),
        ParamSpec(
            key="max_iters",
            label="Max Equilibrium Iterations",
            group="Game Solver",
            type="int",
            min=2,
            max=30,
            step=1,
            default=10,
            unit="iters",
            description="Maximum projected-gradient equilibrium iterations per timestep.",
        ),
    ]

    def _get_or_compute_ideals(self, feeder_ctx: FeederContext) -> Dict[str, float]:
        """Run (and cache on FeederContext) standalone uncontested ideal attainment per service."""
        if not feeder_ctx._ideal_cache:
            vv = VoltVarService()
            eim = EIMService()
            res = ReserveService()
            feeder_ctx._ideal_cache["volt_var"] = vv.run(feeder_ctx, vv.default_params())
            feeder_ctx._ideal_cache["eim"] = eim.run(feeder_ctx, eim.default_params())
            feeder_ctx._ideal_cache["reserve"] = res.run(feeder_ctx, res.default_params())

        return {
            "volt_var": max(1.0, float(feeder_ctx._ideal_cache["volt_var"]["meta"]["mean_attainment_pct"])),
            "eim": max(1.0, float(feeder_ctx._ideal_cache["eim"]["meta"]["mean_attainment_pct"])),
            "reserve": max(1.0, float(feeder_ctx._ideal_cache["reserve"]["meta"]["mean_attainment_pct"])),
            "comfort": 100.0,
        }

    def run(self, feeder_ctx: FeederContext, params: Dict[str, Any]) -> Dict[str, Any]:
        t0 = time.perf_counter()
        p = self.resolve_params(params)

        w_vv = float(p["w_volt_var"])
        w_eim = float(p["w_eim"])
        w_res = float(p["w_reserve"])
        w_comf = float(p["w_comfort"])
        eta = float(p["step_size_eta"])
        max_iters = max(2, int(p["max_iters"]))

        ideals = self._get_or_compute_ideals(feeder_ctx)

        assets = feeder_ctx.spawn_assets()
        assets_by_id = {a.der_id: a for a in assets}
        ev_start, ev_end, _ = reserve_event_window(feeder_ctx.steps)

        flex_cap = max(
            5.0,
            sum(a.rated_kw for a in assets if isinstance(a.model, (BatteryStorageModel, ETPThermalModel))),
        )
        reserve_target_kw = 20.0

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

        # Per-service attainment traces for deconfliction breakdown
        vv_scores: List[float] = []
        eim_scores: List[float] = []
        res_scores: List[float] = []
        comf_scores: List[float] = []
        residuals: List[float] = []

        prev_bus_pu: Dict[str, float] = dict(feeder_ctx.base_bus_pu[0]) if feeder_ctx.base_bus_pu else {}

        for step_idx in range(feeder_ctx.steps):
            epoch_s = feeder_ctx.start_epoch + step_idx * feeder_ctx.step_seconds
            base_val = feeder_ctx.base_kw[step_idx]
            in_reserve = ev_start <= step_idx < ev_end

            # Individual service desired targets at step t
            eim_delta = eim_imbalance_signal_kw(step_idx, feeder_ctx.step_seconds, flex_cap)
            res_delta = reserve_target_kw if in_reserve else 0.0

            # Normalized active weights for blending target trajectory
            w_p_sum = max(1e-6, w_eim + (w_res if in_reserve else 0.0) + 0.35 * w_comf)
            blended_delta = (w_eim * eim_delta + (w_res * res_delta if in_reserve else 0.0)) / w_p_sum
            step_target = max(0.0, base_val - blended_delta)
            target_kw.append(step_target)

            # Compute per-asset feasible intervals and natural (comfort-preferred) baseline
            p_cur: Dict[str, float] = {}
            q_cur: Dict[str, float] = {}
            p_comfort: Dict[str, float] = {}
            p_bounds: Dict[str, tuple[float, float]] = {}
            q_bounds: Dict[str, float] = {}
            vv_q_target: Dict[str, float] = {}

            for a in assets:
                fmin, fmax = feeder_ctx.compute_flex_bounds(a, step_idx, epoch_s)
                a.flex_min_kw, a.flex_max_kw = fmin, fmax
                p_bounds[a.der_id] = (fmin, fmax)
                bus_v = prev_bus_pu.get(a.bus.lower(), 1.0)

                m = a.model
                if isinstance(m, SolarPVModel):
                    p_nat, _ = m.available_power_kw(epoch_s)
                    s_kva = m.s_rated_kva
                    q_pu = eval_volt_var_curve_pu(bus_v, 0.92, 0.98, 1.02, 1.08, 0.44)
                    vv_q_target[a.der_id] = q_pu * s_kva
                    q_bounds[a.der_id] = math.sqrt(max(0.0, s_kva * s_kva - p_nat * p_nat))
                    p_comfort[a.der_id] = p_nat
                elif isinstance(m, BatteryStorageModel):
                    p_nat = 0.0
                    s_kva = max(a.rated_kw, math.hypot(a.rated_kw, a.rated_kvar))
                    q_pu = eval_volt_var_curve_pu(bus_v, 0.92, 0.98, 1.02, 1.08, 0.44)
                    vv_q_target[a.der_id] = q_pu * s_kva
                    q_bounds[a.der_id] = math.sqrt(max(0.0, s_kva * s_kva - p_nat * p_nat))
                    p_comfort[a.der_id] = p_nat
                elif isinstance(m, ETPThermalModel):
                    # Comfort-preferred operating point from thermostat hysteresis
                    if m.is_heating:
                        want_on = m.t_in_c < m.t_min_c + 0.5 or (m.thermostat_on and m.t_in_c < m.t_max_c)
                    else:
                        want_on = m.t_in_c > m.t_max_c - 0.5 or (m.thermostat_on and m.t_in_c > m.t_min_c)
                    p_nat = -a.rated_kw if want_on else 0.0
                    p_comfort[a.der_id] = p_nat
                    vv_q_target[a.der_id] = 0.0
                    q_bounds[a.der_id] = 0.0
                else:
                    p_comfort[a.der_id] = 0.0
                    vv_q_target[a.der_id] = 0.0
                    q_bounds[a.der_id] = 0.0

                p_cur[a.der_id] = p_comfort[a.der_id]
                q_cur[a.der_id] = 0.0

            # Projected gradient / socially concave multi-service Nash equilibrium iterations
            n_ctrl = max(1, sum(1 for a in assets if isinstance(a.model, (BatteryStorageModel, ETPThermalModel))))
            last_res = 0.0
            for _ in range(max_iters):
                # Aggregate active shift relative to comfort baseline (+ = injection / load shed)
                agg_shift = sum(
                    p_cur[a.der_id] - p_comfort[a.der_id]
                    for a in assets
                    if isinstance(a.model, (BatteryStorageModel, ETPThermalModel))
                )
                eim_err = agg_shift - eim_delta
                res_err = (agg_shift - res_delta) if in_reserve else 0.0

                max_step_diff = 0.0
                for a in assets:
                    did = a.der_id
                    fmin, fmax = p_bounds[did]
                    bus_v = prev_bus_pu.get(a.bus.lower(), 1.0)
                    v_err = bus_v - 1.0  # >0 high voltage -> absorb P/Q; <0 low voltage -> inject P/Q

                    # Active power gradient from weighted socially concave utilities
                    if isinstance(a.model, (BatteryStorageModel, ETPThermalModel)):
                        grad_p = (
                            (w_eim * eim_err) / n_ctrl
                            + (w_res * res_err) / n_ctrl
                            + w_comf * (p_cur[did] - p_comfort[did])
                            + w_vv * 18.0 * v_err
                        )
                        p_next = max(fmin, min(fmax, p_cur[did] - eta * grad_p))
                    else:
                        p_next = p_cur[did]

                    # Reactive power gradient for inverter Volt-Var vs. apparent power headroom
                    q_lim = q_bounds[did]
                    if q_lim > 1e-6 and isinstance(a.model, (SolarPVModel, BatteryStorageModel)):
                        s_kva = a.model.s_rated_kva if isinstance(a.model, SolarPVModel) else max(a.rated_kw, math.hypot(a.rated_kw, a.rated_kvar))
                        q_lim_dyn = math.sqrt(max(0.0, s_kva * s_kva - p_next * p_next))
                        grad_q = w_vv * (q_cur[did] - vv_q_target[did]) + 0.12 * q_cur[did]
                        q_next = max(-q_lim_dyn, min(q_lim_dyn, q_cur[did] - eta * grad_q))
                    else:
                        q_next = 0.0

                    diff = abs(p_next - p_cur[did]) + abs(q_next - q_cur[did])
                    if diff > max_step_diff:
                        max_step_diff = diff
                    p_cur[did] = p_next
                    q_cur[did] = q_next

                last_res = max_step_diff
                if last_res < 1e-4:
                    break

            residuals.append(last_res)

            # Apply equilibrium dispatch through physical DER models
            der_p: Dict[str, float] = {}
            der_q: Dict[str, float] = {}
            tcl_comfort_hits = 0
            tcl_total = 0

            for a in assets:
                m = a.model
                if m is None:
                    der_p[a.der_id] = 0.0
                    der_q[a.der_id] = 0.0
                    continue
                m.compute_flexibility(step_idx, epoch_s, feeder_ctx.step_seconds, "eim")
                did = a.der_id
                if isinstance(m, BatteryStorageModel):
                    out = m.step(
                        feeder_ctx.step_seconds,
                        epoch_s,
                        "eim",
                        scheduled_kw=p_cur[did],
                        dr_shed_active=False,
                        q_kvar=q_cur[did],
                    )
                elif isinstance(m, SolarPVModel):
                    out = m.step(
                        feeder_ctx.step_seconds,
                        epoch_s,
                        "volt-var",
                        scheduled_kw=p_cur[did],
                        dr_shed_active=False,
                        q_kvar=q_cur[did],
                    )
                elif isinstance(m, ETPThermalModel):
                    tcl_total += 1
                    shed_now = p_cur[did] > -0.45 * a.rated_kw and p_comfort[did] < -0.5 * a.rated_kw
                    force_on = p_cur[did] < -0.55 * a.rated_kw and p_comfort[did] >= -0.1
                    if shed_now:
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "reserve", scheduled_kw=0.0, dr_shed_active=True)
                    elif force_on:
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "eim", scheduled_kw=-a.rated_kw, dr_shed_active=False)
                    else:
                        out = m.step(feeder_ctx.step_seconds, epoch_s, "baseline", scheduled_kw=0.0, dr_shed_active=False)
                    if m.t_min_c - 0.05 <= m.t_in_c <= m.t_max_c + 0.05:
                        tcl_comfort_hits += 1
                else:
                    out = m.step(feeder_ctx.step_seconds, epoch_s, "baseline", scheduled_kw=0.0, dr_shed_active=False)

                der_p[did] = float(out.actual_kw)
                der_q[did] = float(out.actual_kvar)

            snap = feeder_ctx.backend.solve(
                step_idx, der_p, der_q, assets_by_id, feeder_ctx.load_updates_for_step(step_idx)
            )
            prev_bus_pu = snap.bus_pu

            # Per-service attainment evaluation at step t
            worst_dev = max(abs(snap.v_max_pu - 1.0), abs(1.0 - snap.v_min_pu))
            ansi_excess = max(0.0, snap.v_max_pu - 1.05) + max(0.0, 0.95 - snap.v_min_pu)
            s_vv = max(0.0, min(100.0, 100.0 - (max(0.0, worst_dev - 0.02) / 0.05) * 45.0 - (ansi_excess / 0.03) * 55.0))

            eim_target_kw = max(0.0, base_val - eim_delta)
            eim_err_val = abs(snap.substation_kw - eim_target_kw)
            s_eim = max(0.0, min(100.0, 100.0 * (1.0 - eim_err_val / max(3.5, abs(eim_delta)))))

            if in_reserve:
                achieved_shed = max(0.0, base_val - snap.substation_kw)
                s_res = max(0.0, min(100.0, 100.0 * min(1.0, achieved_shed / max(0.5, reserve_target_kw))))
            else:
                s_res = 100.0

            s_comf = 100.0 * (tcl_comfort_hits / max(1, tcl_total)) if tcl_total > 0 else 100.0

            vv_scores.append(s_vv)
            eim_scores.append(s_eim)
            res_scores.append(s_res)
            comf_scores.append(s_comf)

            # Weighted aggregate objective attainment
            w_tot = max(1e-6, w_vv + w_eim + w_res + w_comf)
            step_obj = (w_vv * s_vv + w_eim * s_eim + w_res * s_res + w_comf * s_comf) / w_tot
            obj_pct.append(max(0.0, min(100.0, step_obj)))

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

        # Normalize deconflicted retention relative to each service's standalone uncontested ideal (100%)
        raw_means = {
            "volt_var": sum(vv_scores) / max(1, len(vv_scores)),
            "eim": sum(eim_scores) / max(1, len(eim_scores)),
            "reserve": sum(res_scores) / max(1, len(res_scores)),
            "comfort": sum(comf_scores) / max(1, len(comf_scores)),
        }
        labels = [
            ("volt_var", "Volt-Var"),
            ("eim", "EIM Real-Time"),
            ("reserve", "DR Reserve"),
            ("comfort", "Thermal Comfort"),
        ]
        svc_rows: List[Dict[str, Any]] = []
        for sid, sname in labels:
            ideal_val = ideals[sid]
            retention = min(100.0, max(0.0, (raw_means[sid] / max(1.0, ideal_val)) * 100.0))
            loss = max(0.0, 100.0 - retention)
            svc_rows.append(
                {
                    "id": sid,
                    "name": sname,
                    "ideal_pct": 100.0,
                    "achieved_pct": round(retention, 2),
                    "loss_pct": round(loss, 2),
                }
            )

        mean_retention = round(sum(r["achieved_pct"] for r in svc_rows) / len(svc_rows), 2)
        above_85 = sum(1 for r in svc_rows if r["achieved_pct"] >= 85.0)
        max_loss = round(max(r["loss_pct"] for r in svc_rows), 2)
        mean_residual = round(sum(residuals) / max(1, len(residuals)), 5)

        breakdown = {
            "services": svc_rows,
            "mean_retention_pct": mean_retention,
            "services_above_85": above_85,
            "total_services": len(svc_rows),
            "max_single_service_loss_pct": max_loss,
            "nash_residual": mean_residual,
            "iterations_run": max_iters,
        }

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
            deconfliction_breakdown=breakdown,
        )
