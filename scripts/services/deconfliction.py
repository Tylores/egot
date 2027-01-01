"""Uncalibrated prototype for exploring competing services. Convergence and feasibility are unverified."""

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
from .eim import EIMService, eim_imbalance_signal_kw, eim_score, signal_capacity
from .reserve import ReserveService, reserve_event_window, reserve_metrics
from .volt_var import VoltVarService, voltage_score


class DeconflictionService(GridServiceAlgorithm):
    id = "deconfliction"
    name = "Deconfliction"
    subtitle = "Uncalibrated prototype coordinating Volt-Var, EIM, reserve, and comfort"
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

        return {key: result["meta"]["mean_attainment_pct"]
                for key, result in feeder_ctx._ideal_cache.items()} | {"comfort": 100.0}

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
        scoring_capacity = signal_capacity(assets)
        deadband = EIMService().default_params()["deadband_kw"]
        curve = VoltVarService().default_params()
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
            step_target = base_val - blended_delta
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

            desired = eim_imbalance_signal_kw(step_idx, feeder_ctx.step_seconds, scoring_capacity)
            vv_scores.append(voltage_score(snap.v_min_pu, snap.v_max_pu, curve["v2_pu"], curve["v3_pu"]))
            eim_scores.append(eim_score(desired, base_val - snap.substation_kw, deadband))
            comf_scores.append(100 * tcl_comfort_hits / tcl_total if tcl_total else 100.0)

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

        res_scores, reserve = reserve_metrics(
            feeder_ctx.base_kw, algo_kw, feeder_ctx.step_seconds, reserve_target_kw,
            voltages=(v_min_pu, v_med_pu, v_max_pu))
        traces = {"volt_var": vv_scores, "eim": eim_scores, "reserve": res_scores, "comfort": comf_scores}
        weights = {"volt_var": w_vv, "eim": w_eim, "reserve": w_res, "comfort": w_comf}
        for i in range(feeder_ctx.steps):
            if not all(math.isfinite(trace[i]) for trace in
                       (feeder_ctx.base_kw, algo_kw, v_min_pu, v_med_pu, v_max_pu)):
                for trace in traces.values():
                    trace[i] = None
            active = [(weights[key], trace[i]) for key, trace in traces.items() if trace[i] is not None]
            total = sum(weight for weight, _ in active)
            obj_pct.append(sum(weight * score for weight, score in active) / total if total else None)

        labels = [
            ("volt_var", "Volt-Var"),
            ("eim", "EIM Real-Time"),
            ("reserve", "DR Reserve"),
            ("comfort", "Thermal Comfort"),
        ]
        svc_rows: List[Dict[str, Any]] = []
        for sid, sname in labels:
            ideal_val = ideals[sid]
            valid = [value for value in traces[sid] if value is not None]
            raw = round(sum(valid) / len(valid), 2) if valid else None
            # A zero standalone result gives no measurable performance to retain.
            retention = min(100.0, 100 * raw / ideal_val) if ideal_val and raw is not None else None
            svc_rows.append({
                "id": sid, "name": sname, "ideal_pct": ideal_val,
                "achieved_pct": raw, "scored_intervals": len(valid),
                "retention_pct": round(retention, 2) if retention is not None else None,
                "loss_pct": round(100 - retention, 2) if retention is not None else None,
            })

        retained = [row["retention_pct"] for row in svc_rows if row["retention_pct"] is not None]
        mean_retention = round(sum(retained) / len(retained), 2) if retained else None
        above_85 = sum(value >= 85 for value in retained)
        max_loss = round(100 - min(retained), 2) if retained else None
        mean_residual = round(sum(residuals) / max(1, len(residuals)), 5)

        breakdown = {
            "solver_status": "uncalibrated_prototype",
            "reserve": reserve,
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
