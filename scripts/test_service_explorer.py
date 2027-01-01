#!/usr/bin/env python3
"""Unit and integration tests for the headless Grid Service Algorithm Explorer."""

from __future__ import annotations

import json
import os
import subprocess
import sys
import unittest

SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
REPO_ROOT = os.path.dirname(SCRIPT_DIR)
if SCRIPT_DIR not in sys.path:
    sys.path.insert(0, SCRIPT_DIR)

import explore_service  # noqa: E402
from services import build_feeder_context, get_algorithm, list_schemas  # noqa: E402

EXPECTED_ALGO_IDS = [
    "volt_var",
    "day_ahead",
    "eim",
    "reserve",
    "blackstart",
    "deconfliction",
]


class TestServiceExplorer(unittest.TestCase):
    def test_list_schema_cli_returns_all_six_algorithms(self) -> None:
        proc = subprocess.run(
            [sys.executable, os.path.join(SCRIPT_DIR, "explore_service.py"), "--list-schema"],
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
            check=True,
        )
        payload = json.loads(proc.stdout)
        algos = payload.get("algorithms", [])
        ids = [a["id"] for a in algos]
        self.assertEqual(ids, EXPECTED_ALGO_IDS)

        required_param_keys = {"key", "label", "group", "type", "min", "max", "step", "default", "unit"}
        for algo in algos:
            self.assertTrue(algo.get("name"))
            self.assertTrue(algo.get("subtitle"))
            self.assertTrue(algo.get("objective_label"))
            params = algo.get("params", [])
            self.assertGreaterEqual(len(params), 4, f"{algo['id']} should expose >=4 schema params")
            for p in params:
                self.assertTrue(required_param_keys.issubset(p.keys()), f"missing keys in {algo['id']}:{p}")
                self.assertLessEqual(p["min"], p["default"])
                self.assertLessEqual(p["default"], p["max"])
                self.assertGreater(p["step"], 0)

    def test_all_six_algorithms_run_headlessly_and_score_attainment(self) -> None:
        dss_path = os.path.join(REPO_ROOT, "model", "IEEE13Nodeckt.dss")
        steps = 24
        ctx = build_feeder_context(feeder_path=dss_path, fleet_config=None, steps=steps, step_seconds=300)
        self.assertEqual(ctx.backend.is_opendss, True)
        self.assertGreaterEqual(ctx.home_count, 1)
        self.assertGreaterEqual(ctx.der_count, 1)

        for algo_id in EXPECTED_ALGO_IDS:
            algo = get_algorithm(algo_id)
            res = algo.run(ctx, {})
            # Validate strict RFC 8259 JSON serializability (no NaN / Inf)
            encoded = json.dumps(res, allow_nan=False)
            self.assertGreater(len(encoded), 100)

            meta = res["meta"]
            self.assertEqual(meta["steps"], steps)
            self.assertGreaterEqual(meta["solve_sec"], 0.0)

            series = res["series"]
            for key in ("timestamps", "base_kw", "algo_kw", "target_kw", "v_min_pu", "v_med_pu", "v_max_pu", "obj_pct"):
                self.assertEqual(len(series[key]), steps, f"{algo_id} series.{key} length mismatch")

            self.assertEqual(meta["scored_intervals"], sum(v is not None for v in series["obj_pct"]))
            for val in series["obj_pct"]:
                if val is None:
                    self.assertIn(algo_id, {"reserve", "blackstart"})
                    continue
                self.assertGreaterEqual(val, 0.0, f"{algo_id} obj_pct < 0")
                self.assertLessEqual(val, 100.0, f"{algo_id} obj_pct > 100")

            viols = res["violations"]
            for key in ("voltage", "thermal", "clamp"):
                self.assertEqual(len(viols[key]), steps)
                self.assertTrue(all(s in (0, 1, 2) for s in viols[key]))

            self.assertEqual(len(res["der_snapshots"]), steps)
            self.assertGreater(len(res["der_snapshots"][0]), 0)

            if algo_id == "deconfliction":
                bd = res.get("deconfliction_breakdown")
                self.assertIsNotNone(bd)
                svc_ids = {s["id"] for s in bd["services"]}
                self.assertEqual(svc_ids, {"volt_var", "eim", "reserve", "comfort"})
                for svc in bd["services"]:
                    self.assertGreaterEqual(svc["achieved_pct"], 0.0)
                    self.assertLessEqual(svc["achieved_pct"], 100.0)
                    if svc["ideal_pct"]:
                        self.assertAlmostEqual(svc["retention_pct"] + svc["loss_pct"], 100.0, places=1)
                    else:
                        self.assertIsNone(svc["retention_pct"])
                self.assertGreaterEqual(bd["mean_retention_pct"], 0.0)
                self.assertLessEqual(bd["mean_retention_pct"], 100.0)
                self.assertGreaterEqual(bd["services_above_85"], 0)
                self.assertGreaterEqual(bd["max_single_service_loss_pct"], 0.0)
                self.assertGreaterEqual(bd["nash_residual"], 0.0)

    def test_weight_changes_deterministically_alter_dispatch_and_attainment(self) -> None:
        # Run with synthetic feeder fallback (no --feeder) to test fallback path + sensitivity
        ctx = build_feeder_context(feeder_path=None, fleet_config=None, steps=36, step_seconds=300)
        self.assertEqual(ctx.backend.is_opendss, False)

        deconf = get_algorithm("deconfliction")
        p_eim_heavy = {"w_volt_var": 0.2, "w_eim": 2.0, "w_reserve": 0.2, "w_comfort": 0.2}
        p_comf_heavy = {"w_volt_var": 0.2, "w_eim": 0.1, "w_reserve": 0.1, "w_comfort": 2.0}

        r1 = deconf.run(ctx, p_eim_heavy)
        r1_repeat = deconf.run(ctx, p_eim_heavy)
        r2 = deconf.run(ctx, p_comf_heavy)

        # Deterministic reproducibility for identical weights
        self.assertEqual(r1["series"]["algo_kw"], r1_repeat["series"]["algo_kw"])
        self.assertEqual(r1["series"]["obj_pct"], r1_repeat["series"]["obj_pct"])
        self.assertEqual(r1["deconfliction_breakdown"], r1_repeat["deconfliction_breakdown"])

        # Changing weights must change both dispatch trajectory and attainment / breakdown
        self.assertNotEqual(r1["series"]["algo_kw"], r2["series"]["algo_kw"])
        self.assertNotEqual(r1["series"]["obj_pct"], r2["series"]["obj_pct"])

        bd1 = {s["id"]: s["achieved_pct"] for s in r1["deconfliction_breakdown"]["services"]}
        bd2 = {s["id"]: s["achieved_pct"] for s in r2["deconfliction_breakdown"]["services"]}
        self.assertGreater(bd1["eim"], bd2["eim"], "Higher w_eim must improve EIM retention")

        # Also verify CLI --run invocation end-to-end
        proc = subprocess.run(
            [
                sys.executable,
                os.path.join(SCRIPT_DIR, "explore_service.py"),
                "--run",
                "--synthetic",
                "--algorithm",
                "volt_var",
                "--params-json",
                json.dumps({"q_max_pu": 0.55, "alpha_damp": 0.8}),
                "--steps",
                "16",
            ],
            cwd=REPO_ROOT,
            capture_output=True,
            text=True,
            check=True,
        )
        cli_out = json.loads(proc.stdout)
        self.assertEqual(cli_out["algorithm"]["id"], "volt_var")
        self.assertEqual(len(cli_out["series"]["obj_pct"]), 16)
        self.assertEqual(len(list_schemas()), 6)
        self.assertEqual(explore_service.main(["--list-schema"]), 0)


if __name__ == "__main__":
    unittest.main()
