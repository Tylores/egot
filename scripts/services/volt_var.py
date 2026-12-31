"""Volt-Var autonomous reactive voltage regulation (IEEE 1547 CurveType=11)."""

from __future__ import annotations

import math
import time
from typing import Any, Dict, List

from der_models import BatteryStorageModel, SolarPVModel

from .base import (
    FeederContext,
    GridServiceAlgorithm,
    ParamSpec,
    eval_volt_var_curve_pu,
)


class VoltVarService(GridServiceAlgorithm):
    id = "volt_var"
    name = "Volt-Var"
    subtitle = "Autonomous reactive power voltage regulation (IEEE 1547 CurveType=11)"
    objective_label = (
        "Hold every feeder bus voltage inside ANSI C84.1 (±5%) and minimize spread "
        "from nominal 1.00 pu using damped inverter reactive support."
    )
    PARAM_SCHEMA = [
        ParamSpec(
            key="v1_pu",
            label="V1 (Full Injection)",
            group="Curve Breakpoints",
            type="float",
            min=0.88,
            max=0.96,
            step=0.005,
            default=0.92,
            unit="pu",
            description="Voltage at or below which maximum capacitive vars are injected.",
        ),
        ParamSpec(
            key="v2_pu",
            label="V2 (Low Deadband)",
            group="Curve Breakpoints",
            type="float",
            min=0.95,
            max=0.995,
            step=0.005,
            default=0.98,
            unit="pu",
            description="Lower edge of the zero-reactive deadband.",
        ),
        ParamSpec(
            key="v3_pu",
            label="V3 (High Deadband)",
            group="Curve Breakpoints",
            type="float",
            min=1.005,
            max=1.05,
            step=0.005,
            default=1.02,
            unit="pu",
            description="Upper edge of the zero-reactive deadband.",
        ),
        ParamSpec(
            key="v4_pu",
            label="V4 (Full Absorption)",
            group="Curve Breakpoints",
            type="float",
            min=1.04,
            max=1.12,
            step=0.005,
            default=1.08,
            unit="pu",
            description="Voltage at or above which maximum inductive vars are absorbed.",
        ),
        ParamSpec(
            key="q_max_pu",
            label="Max Reactive Limit (Qmax)",
            group="Inverter Dynamics",
            type="float",
            min=0.10,
            max=0.60,
            step=0.02,
            default=0.44,
            unit="pu",
            description="Maximum reactive power capability as a fraction of inverter kVA.",
        ),
        ParamSpec(
            key="alpha_damp",
            label="Response Damping (α)",
            group="Inverter Dynamics",
            type="float",
            min=0.10,
            max=1.00,
            step=0.05,
            default=0.65,
            unit="",
            description="First-order smoothing factor preventing Volt-Var hunting.",
        ),
    ]

    def run(self, feeder_ctx: FeederContext, params: Dict[str, Any]) -> Dict[str, Any]:
        t0 = time.perf_counter()
        p = self.resolve_params(params)

        v1 = float(p["v1_pu"])
        v2 = max(v1 + 0.005, float(p["v2_pu"]))
        v3 = max(v2 + 0.005, float(p["v3_pu"]))
        v4 = max(v3 + 0.005, float(p["v4_pu"]))
        q_max_pu = float(p["q_max_pu"])
        alpha = float(p["alpha_damp"])

        assets = feeder_ctx.spawn_assets()
        assets_by_id = {a.der_id: a for a in assets}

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

        prev_bus_pu: Dict[str, float] = dict(feeder_ctx.base_bus_pu[0]) if feeder_ctx.base_bus_pu else {}

        for step_idx in range(feeder_ctx.steps):
            epoch_s = feeder_ctx.start_epoch + step_idx * feeder_ctx.step_seconds
            der_p: Dict[str, float] = {}
            der_q: Dict[str, float] = {}

            for a in assets:
                fmin, fmax = feeder_ctx.compute_flex_bounds(a, step_idx, epoch_s)
                a.flex_min_kw, a.flex_max_kw = fmin, fmax
                bus_v = prev_bus_pu.get(a.bus.lower(), 1.0)

                if a.model is not None:
                    a.model.compute_flexibility(step_idx, epoch_s, feeder_ctx.step_seconds, "volt-var")
                    # Keep natural active power while regulating bus voltage via reactive Q
                    sched_p = 0.0
                    if isinstance(a.model, SolarPVModel):
                        sched_p, _ = a.model.available_power_kw(epoch_s)
                    elif isinstance(a.model, BatteryStorageModel):
                        # Slight autonomous active assist only if bus voltage breaches ANSI bounds
                        if bus_v < 0.955:
                            sched_p = min(fmax, a.rated_kw * 0.25)
                        elif bus_v > 1.045:
                            sched_p = max(fmin, -a.rated_kw * 0.25)

                    q_target = 0.0
                    if isinstance(a.model, (SolarPVModel, BatteryStorageModel)):
                        s_kva = a.model.s_rated_kva if isinstance(a.model, SolarPVModel) else max(a.rated_kw, math.hypot(a.rated_kw, a.rated_kvar))
                        q_pu = eval_volt_var_curve_pu(bus_v, v1, v2, v3, v4, q_max_pu)
                        q_raw = q_pu * s_kva
                        q_avail = math.sqrt(max(0.0, s_kva * s_kva - sched_p * sched_p))
                        q_clamped = max(-q_avail, min(q_avail, q_raw))
                        q_target = alpha * q_clamped + (1.0 - alpha) * a.last_q_kvar
                        a.last_q_kvar = q_target

                    out = a.model.step(
                        dt_s=feeder_ctx.step_seconds,
                        epoch_s=epoch_s,
                        scenario="volt-var" if isinstance(a.model, (SolarPVModel, BatteryStorageModel)) else "baseline",
                        scheduled_kw=sched_p,
                        dr_shed_active=False,
                        q_kvar=q_target,
                    )
                    der_p[a.der_id] = float(out.actual_kw)
                    der_q[a.der_id] = float(out.actual_kvar)
                else:
                    der_p[a.der_id] = 0.0
                    der_q[a.der_id] = 0.0

            snap = feeder_ctx.backend.solve(
                step_idx, der_p, der_q, assets_by_id, feeder_ctx.load_updates_for_step(step_idx)
            )
            prev_bus_pu = snap.bus_pu

            # Objective attainment: 100% when all buses sit inside [v2, v3] & ANSI ±5%,
            # smoothly penalized by excess spread outside deadband and ANSI violations.
            worst_dev = max(abs(snap.v_max_pu - 1.0), abs(1.0 - snap.v_min_pu))
            db_half = max(0.01, 0.5 * (v3 - v2))
            excess_db = max(0.0, worst_dev - db_half)
            ansi_excess = max(0.0, snap.v_max_pu - 1.05) + max(0.0, 0.95 - snap.v_min_pu)
            score = 100.0 - (excess_db / 0.05) * 45.0 - (ansi_excess / 0.03) * 55.0
            obj_pct.append(max(0.0, min(100.0, score)))

            v_sev, t_sev, c_sev, top_rows = feeder_ctx.evaluate_step_constraints(
                snap, assets, der_p, der_q
            )
            algo_kw.append(snap.substation_kw)
            target_kw.append(feeder_ctx.base_kw[step_idx])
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
