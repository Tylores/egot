#!/usr/bin/env python3
"""Unit and live integration tests for physics DER models, ESI privacy analysis, and LaTeX PNG/EPS plots."""

from __future__ import annotations

import json
import math
import os
import subprocess
import sys
import tempfile
import unittest

from PIL import Image

REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SCRIPTS_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPTS_DIR not in sys.path:
    sys.path.insert(0, SCRIPTS_DIR)

import analyze_privacy  # noqa: E402
import der_models  # noqa: E402
import egot_sim  # noqa: E402
import gen_topology  # noqa: E402
import generate_dissertation_plots  # noqa: E402
from test_egot_sim_live import (  # noqa: E402
    _free_tcp_port,
    generate_ephemeral_pki,
    wait_for_port,
)


class TestPhysicsDERModels(unittest.TestCase):
    def test_etp_water_heater_deadband_and_post_dr_rebound(self) -> None:
        wh = der_models.ETPThermalModel(
            "water_heater",
            {
                "rated_kw": 4.5,
                "cop": 1.0,
                "r_degc_per_kw": 12.0,
                "c_kwh_per_degc": 0.22,
                "t_min_c": 50.0,
                "t_max_c": 54.0,
                "t_amb_c": 20.0,
                "t_init_c": 51.3,
                "water_draw_kw_th": 0.65,
                "thermostat_on": True,
            },
        )
        epoch = 1735128000  # 12:00 UTC

        # Step 0: Active DR shed forces element OFF; tank cools down across [T_min, T_max] edge.
        flex0 = wh.compute_flexibility(0, epoch, 300, "blackstart")
        self.assertGreater(flex0.sheddable_kw, 0.0)
        out0 = wh.step(
            dt_s=300,
            epoch_s=epoch,
            scenario="blackstart",
            scheduled_kw=4.5,
            dr_shed_active=True,
            esi_bid_kw=flex0.bid_kw,
        )
        self.assertEqual(out0.internal_state["duty_cycle"], 0.0)
        self.assertLess(out0.internal_state["t_in_c"], 50.4)
        self.assertGreater(out0.actual_kw, 0.0)  # Delivered positive DR load-shed relief

        # Step 1: DR shed releases once tank is at/below T_min + 0.15 -> post-DR thermal rebound fires!
        out1 = wh.step(
            dt_s=300,
            epoch_s=epoch + 300,
            scenario="blackstart",
            scheduled_kw=0.0,
            dr_shed_active=False,
            esi_bid_kw=0.0,
        )
        self.assertTrue(out1.internal_state["rebound_active"])
        self.assertEqual(out1.internal_state["duty_cycle"], 1.0)
        self.assertAlmostEqual(out1.physical_kw, -4.5, places=3)
        self.assertEqual(out1.relief_kw, 0.0)
        self.assertGreater(out1.internal_state["t_in_c"], out0.internal_state["t_in_c"])

    def test_etp_hvac_cooling_deadband(self) -> None:
        hvac = der_models.ETPThermalModel(
            "hvac",
            {
                "rated_kw": 3.5,
                "cop": 3.2,
                "r_degc_per_kw": 2.0,
                "c_kwh_per_degc": 0.5,
                "t_min_c": 21.5,
                "t_max_c": 23.5,
                "t_amb_c": 34.0,
                "t_init_c": 23.4,
                "thermostat_on": True,
            },
        )
        epoch = 1735138800  # 15:00 UTC
        # Only the fraction before crossing T_max can be curtailed.
        self.assertEqual(hvac.compute_flexibility(0, epoch, 300, "reserve").sheddable_kw, 0)
        s0 = hvac.step(300, epoch, "blackstart", scheduled_kw=3.5, dr_shed_active=True)
        self.assertLess(s0.internal_state["t_in_c"], 23.5)
        self.assertTrue(0 < s0.internal_state["duty_cycle"] < 1)
        self.assertTrue(0 < s0.relief_kw < 3.5)
        s1 = hvac.step(300, epoch + 300, "blackstart", scheduled_kw=0.0, dr_shed_active=False)
        self.assertAlmostEqual(s1.physical_kw, -3.5, places=3)
        self.assertLess(s1.internal_state["t_in_c"], s0.internal_state["t_in_c"])

    def test_battery_soc_clamping_min_and_max(self) -> None:
        # Near soc_min: 10 kWh battery at SoC=0.16, soc_min=0.15 -> only 0.1 * eta_d kWh usable
        b_low = der_models.BatteryStorageModel(
            {
                "rated_kw": 5.0,
                "capacity_kwh": 10.0,
                "soc_min": 0.15,
                "soc_max": 0.90,
                "soc_init": 0.16,
                "eta_c": 0.95,
                "eta_d": 0.95,
            }
        )
        # Over a 1-hour (3600s) step, max discharge is 0.1 * 0.95 = 0.095 kW (< 5.0 kW rated)
        flex_dis = b_low.compute_flexibility(0, 1735128000, 3600, "eim")
        self.assertAlmostEqual(flex_dis.bid_kw, 0.095, places=3)
        out_dis = b_low.step(3600, 1735128000, "eim", scheduled_kw=5.0, dr_shed_active=False)
        self.assertAlmostEqual(out_dis.actual_kw, 0.095, places=3)
        self.assertAlmostEqual(out_dis.internal_state["soc"], 0.15, places=4)

        # Near soc_max: SoC=0.89, soc_max=0.90 -> max charge over 3600s is 0.1 / 0.95 = 0.1053 kW
        b_high = der_models.BatteryStorageModel(
            {
                "rated_kw": 5.0,
                "capacity_kwh": 10.0,
                "soc_min": 0.15,
                "soc_max": 0.90,
                "soc_init": 0.89,
                "eta_c": 0.95,
                "eta_d": 0.95,
            }
        )
        out_chg = b_high.step(3600, 1735128000, "eim", scheduled_kw=-5.0, dr_shed_active=False)
        self.assertAlmostEqual(out_chg.actual_kw, -0.1053, places=3)
        self.assertAlmostEqual(out_chg.internal_state["soc"], 0.90, places=4)

    def test_pv_irradiance_and_apparent_power_reactive_headroom(self) -> None:
        pv = der_models.SolarPVModel(
            {
                "rated_kw": 6.0,
                "rated_kvar": 4.0,
                "s_rated_kva": 6.2,
                "sunrise_hour": 6.0,
                "sunset_hour": 18.0,
            }
        )
        # Midnight UTC -> 0 kW available
        night_epoch = 1735084800  # 2024-12-25 00:00:00 UTC
        p_night, irr_night = pv.available_power_kw(night_epoch)
        self.assertEqual(p_night, 0.0)
        self.assertEqual(irr_night, 0.0)

        # Solar noon (12:00 UTC) -> full rated 6.0 kW available
        noon_epoch = 1735128000  # 2024-12-25 12:00:00 UTC
        p_noon, irr_noon = pv.available_power_kw(noon_epoch)
        self.assertAlmostEqual(p_noon, 6.0, places=3)
        self.assertAlmostEqual(irr_noon, 1000.0, places=1)

        # At P = 6.0 kW with S_rated = 6.2 kVA, max |Q| = sqrt(6.2^2 - 6.0^2) = sqrt(2.44) = 1.5620 kvar.
        # Even if Volt-Var curve requests -3.5 kvar, reactive output is clamped to -1.5620 kvar!
        q_clamped = pv.compute_reactive_kvar(6.0, 1.06, lambda _v: -3.5)
        self.assertAlmostEqual(q_clamped, -math.sqrt(6.2 ** 2 - 6.0 ** 2), places=3)

    def test_appliance_discrete_cycle_stepping_without_padded_energy(self) -> None:
        app = der_models.CycleApplianceModel(
            {"cycle_kw": [0.6, 2.4, 1.2]}
        )
        dt_s = 900  # 15-min stages -> total energy = (0.6 + 2.4 + 1.2) * 0.25 = 1.05 kWh = 1050 Wh
        f0 = app.compute_flexibility(0, 1735128000, dt_s, "day-ahead")
        self.assertAlmostEqual(f0.bid_kw, -0.6, places=3)
        self.assertEqual(f0.energy_wh, -150)
        self.assertEqual(f0.duration_s, dt_s)

        # Active DR shed pauses cycle without advancing index
        s_pause = app.step(dt_s, 1735128000, "day-ahead", scheduled_kw=-0.6, dr_shed_active=True)
        self.assertEqual(s_pause.actual_kw, 0.0)
        self.assertEqual(app.cycle_index, 0)

        # Step through all 3 discrete stages
        expected_kw = [-0.6, -2.4, -1.2]
        for idx, exp in enumerate(expected_kw):
            out = app.step(dt_s, 1735128000 + idx * dt_s, "day-ahead", scheduled_kw=exp, dr_shed_active=False)
            self.assertAlmostEqual(out.actual_kw, exp, places=3)

        self.assertTrue(app.completed)
        f_done = app.compute_flexibility(3, 1735131600, dt_s, "day-ahead")
        self.assertEqual(f_done.bid_kw, 0.0)
        self.assertEqual(f_done.energy_wh, 0)


class TestPrivacyAndLatexFigures(unittest.TestCase):
    def test_privacy_metrics_and_latex_png_eps_generation(self) -> None:
        with tempfile.TemporaryDirectory(prefix="egot_priv_plot_test_") as tmp:
            base_dir = os.path.join(tmp, "run_baseline")
            svc_dir = os.path.join(tmp, "run_service")
            fig_dir = os.path.join(tmp, "figures")
            os.makedirs(base_dir, exist_ok=True)
            os.makedirs(svc_dir, exist_ok=True)

            # Create baseline & service summaries with 5 DERs:
            # 4 DERs blend into 2 equivalence classes of size k=2 over ESI envelopes,
            # plus 1 high-power commercial outlier DER (k=1) while all 5 have distinct raw internal traces!
            der_specs = [
                ("der_1", "water_heater", 4.5, -0.375, {"t_in_c": 51.2}),
                ("der_2", "hvac", 3.8, -0.320, {"t_in_c": 22.4}),
                ("der_3", "pv", 5.8, 0.480, {"irradiance_wm2": 880.0}),
                ("der_4", "battery", 5.5, 0.460, {"soc": 0.62}),
                ("der_5", "battery", 25.0, 2.083, {"soc": 0.81}),  # Outlier DER
            ]

            for r_dir, scen, scale in ((base_dir, "baseline", 0.0), (svc_dir, "eim", 1.0)):
                der_records = []
                state_trace = {}
                for idx, (did, dtype, rkw, ekwh, istate) in enumerate(der_specs):
                    bid_kw = (ekwh * 12.0) * scale
                    der_records.append(
                        {
                            "der_id": did,
                            "lfdi": f"{idx + 1:040X}",
                            "sfdi": f"{idx + 1:012d}",
                            "bus": f"sec_{idx + 1}",
                            "der_type": dtype,
                            "kv": 0.24,
                            "rated_kw": rkw,
                            "rated_kvar": 2.0,
                            "scheduled_kwh": round(ekwh * scale, 4),
                            "verified_kwh": round(ekwh * scale, 4),
                            "verified_kvarh": 0.0,
                            "compliance_ratio": 1.0,
                            "bill_credit_usd": round(max(0.0, ekwh * scale * 0.15), 4),
                            "ppy_credit_usd": round(max(0.0, ekwh * scale * 0.15), 4),
                        }
                    )
                    state_trace[did] = [
                        {
                            "step": s,
                            "epoch": 1735128000 + s * 300,
                            "der_type": dtype,
                            "raw_physical_kw": ekwh * 12.0,
                            "esi_bid_kw": bid_kw,
                            "scheduled_kw": bid_kw,
                            "actual_kw": bid_kw,
                            "actual_kvar": 0.0,
                            "internal_state": istate,
                        }
                        for s in range(3)
                    ]

                steps = [
                    {
                        "step": s,
                        "epoch": 1735128000 + s * 300,
                        "iso_time": f"2024-12-25T12:0{s * 5}:00+00:00",
                        "scenario": scen,
                        "feeder": "SMART-DS-Test",
                        "scheduled_events": 0 if scale == 0 else 5,
                        "dr_events": 0,
                        "bus_min_pu": (0.944 if scale == 0 else 0.962) + 0.002 * s,
                        "bus_avg_pu": (0.975 if scale == 0 else 0.992) + 0.001 * s,
                        "bus_max_pu": (1.054 if scale == 0 else 1.031) - 0.001 * s,
                        "losses_kw": (12.4 if scale == 0 else 8.9) - 0.2 * s,
                        "scheduled_kwh": 2.33 * scale,
                        "verified_kwh": 2.33 * scale,
                        "verified_kvarh": 0.35 * scale,
                        "total_q_kvar": 4.2 * scale,
                        "cumulative_bill_credit_usd": round(0.35 * (s + 1) * scale, 4),
                        "cumulative_ppy_credit_usd": round(0.35 * (s + 1) * scale, 4),
                        "http_requests": 10 if scale == 0 else 35,
                        "http_errors": 0,
                        "http_p50_ms": 1.8,
                        "http_p95_ms": 4.2,
                        "http_max_ms": 6.0,
                        "http_status_counts": '{"200": 20, "201": 15}',
                    }
                    for s in range(3)
                ]

                summary = {
                    "mode": "live",
                    "scenario": scen,
                    "feeder": "SMART-DS-Test",
                    "default_kv": 0.24,
                    "der_count": 5,
                    "steps": 3,
                    "step_seconds": 300,
                    "workers": 3,
                    "der_records": der_records,
                    "der_state_trace": state_trace,
                    "step_records": steps,
                }
                with open(os.path.join(r_dir, f"{scen}_summary.json"), "w", encoding="utf-8") as f:
                    json.dump(summary, f, indent=2)

            rep = analyze_privacy.analyze_run_dir(
                svc_dir,
                p_bin_kw=2.5,
                t_bin_s=300,
                e_bin_kwh=0.3,
                baseline_run_dir=base_dir,
            )
            self.assertEqual(len(rep["phase_exposure"]), 5)
            # Identical raw and ESI kW/kWh cannot gain anonymity from a binning
            # difference or a device-specific internal state marker.
            self.assertEqual(rep["raw_physical_distinguishability"]["equivalence_class_count"], 3)
            self.assertEqual(rep["identifier_aware"]["der"]["equivalence_class_count"], 5)
            # Quantized ESI envelope blends {der_1, der_2} (k=2) and {der_3, der_4} (k=2), leaving der_5 as k=1 outlier!
            self.assertEqual(rep["esi_crowd_blending"]["equivalence_class_count"], 3)
            self.assertEqual(rep["esi_crowd_blending"]["k_median"], 2.0)
            self.assertEqual(
                rep["esi_crowd_blending"]["shannon_entropy_bits"],
                rep["raw_physical_distinguishability"]["shannon_entropy_bits"],
            )
            outlier_ids = [o["der_id"] for o in rep["esi_crowd_blending"]["outlier_ders"]]
            self.assertIn("der_5", outlier_ids)

            tex_path = os.path.join(svc_dir, "privacy_table.tex")
            self.assertTrue(os.path.exists(tex_path))
            with open(tex_path, "r", encoding="utf-8") as f:
                tex_content = f.read()
            self.assertIn(r"\toprule", tex_content)
            self.assertIn(r"\bottomrule", tex_content)

            # Generate all 4 dissertation figure pairs (.png + .eps) via native backend
            outputs = generate_dissertation_plots.generate_all_figures(
                baseline_dir=base_dir,
                service_dir=svc_dir,
                out_dir=fig_dir,
                renderer="native",
            )
            self.assertEqual(len(outputs), 4)
            for stem in generate_dissertation_plots.FIGURE_STEMS:
                png_path = outputs[stem]["png"]
                eps_path = outputs[stem]["eps"]
                self.assertTrue(os.path.exists(png_path), f"missing {png_path}")
                self.assertTrue(os.path.exists(eps_path), f"missing {eps_path}")

                with Image.open(png_path) as img:
                    self.assertEqual(img.size, (2400, 1680))
                    dpi = img.info.get("dpi", (0, 0))
                    self.assertEqual(round(dpi[0]), 300)
                    self.assertEqual(round(dpi[1]), 300)

                with open(eps_path, "r", encoding="utf-8") as ef:
                    eps_text = ef.read()
                self.assertTrue(eps_text.startswith("%!PS-Adobe-3.0 EPSF-3.0"))
                self.assertIn("%%BoundingBox: 0 0 576 403", eps_text)
                self.assertIn("moveto", eps_text)
                self.assertIn("lineto", eps_text)
                self.assertIn("%%EOF", eps_text)


class TestHeterogeneousPhysicsFleetLiveMTLS(unittest.TestCase):
    def test_heterogeneous_physics_fleet_live_eim_and_privacy_export(self) -> None:
        with tempfile.TemporaryDirectory(prefix="egot_phys_live_") as tmp:
            binary = os.path.join(tmp, "egot-server")
            subprocess.run(
                ["go", "build", "-o", binary, "./cmd/egot-server"],
                cwd=REPO_ROOT,
                check=True,
            )

            ssl_dir = os.path.join(tmp, "ssl")
            out_dir = os.path.join(tmp, "out_eim")
            os.makedirs(ssl_dir, exist_ok=True)
            generate_ephemeral_pki(ssl_dir, num_clients=4)

            topo = gen_topology.build_topology(
                ssl_dir=ssl_dir,
                feeder="SMART-DS-Physics-Fleet",
                default_kv=0.24,
                buses=["sec_bus_a", "sec_bus_b"],
                phases=1,
                capacity_kw=50.0,
                rated_kw=5.0,
                rated_kvar=2.5,
            )
            # Assign distinct physical DER models across the 4 client certificates
            der_keys = sorted(topo["ders"].keys())
            topo["ders"][der_keys[0]].update({"der_type": "pv", "rated_kw": 6.0, "s_rated_kva": 6.6})
            topo["ders"][der_keys[1]].update({"der_type": "battery", "rated_kw": 5.0, "capacity_kwh": 13.5, "soc_init": 0.60})
            topo["ders"][der_keys[2]].update({"der_type": "water_heater", "rated_kw": 4.5, "t_init_c": 51.0})
            topo["ders"][der_keys[3]].update({"der_type": "appliance", "cycle_kw": [0.8, 2.4, 1.6]})

            topo_path = os.path.join(tmp, "topology.json")
            with open(topo_path, "w", encoding="utf-8") as f:
                json.dump(topo, f, indent=2)

            port = _free_tcp_port()
            operator_port = _free_tcp_port()
            proc = subprocess.Popen(
                [
                    binary,
                    "-addr",
                    f"127.0.0.1:{port}",
                    "-ui-addr",
                    "",
                    "-operator-addr",
                    f"127.0.0.1:{operator_port}",
                    "-db",
                    os.path.join(tmp, "egot.db"),
                    "-ssl",
                    ssl_dir,
                    "-cert",
                    os.path.join(ssl_dir, "server.crt"),
                    "-key",
                    os.path.join(ssl_dir, "server.key"),
                ],
                cwd=REPO_ROOT,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
            )
            try:
                wait_for_port("127.0.0.1", port, timeout=10.0)
                wait_for_port("127.0.0.1", operator_port, timeout=10.0)
                rc = egot_sim.main(
                    [
                        "--mode",
                        "live",
                        "--mock-dss",
                        "--server",
                        f"https://127.0.0.1:{port}",
                        "--operator-url",
                        f"http://127.0.0.1:{operator_port}",
                        "--ca",
                        os.path.join(ssl_dir, "ca.crt"),
                        "--topology",
                        topo_path,
                        "--scenario",
                        "eim",
                        "--step-seconds",
                        "300",
                        "--steps",
                        "2",
                        "--workers",
                        "4",
                        "--start-epoch",
                        "1735128000",  # 12:00 UTC so PV generates power
                        "--out-dir",
                        out_dir,
                    ]
                )
                self.assertEqual(rc, 0)
            finally:
                proc.terminate()
                try:
                    proc.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait(timeout=5)
                if proc.stdout is not None:
                    proc.stdout.close()
                if proc.stderr is not None:
                    proc.stderr.close()

            with open(os.path.join(out_dir, "eim_summary.json"), "r", encoding="utf-8") as f:
                summary = json.load(f)

            for srec in summary["step_records"]:
                self.assertEqual(srec["http_errors"], 0)
                # All 4 heterogeneous DERs (+kW PV/Battery and -kW WaterHeater/Appliance) are scheduled!
                self.assertEqual(srec["scheduled_events"], 4)

            trace = summary["der_state_trace"]
            self.assertIn("irradiance_wm2", trace[der_keys[0]][0]["internal_state"])
            self.assertIn("soc", trace[der_keys[1]][0]["internal_state"])
            self.assertIn("t_in_c", trace[der_keys[2]][0]["internal_state"])
            self.assertIn("cycle_index", trace[der_keys[3]][0]["internal_state"])

            self.assertTrue(os.path.exists(os.path.join(out_dir, "traffic_stats.json")))
            self.assertTrue(os.path.exists(os.path.join(out_dir, "privacy_report.json")))
            self.assertTrue(os.path.exists(os.path.join(out_dir, "privacy_table.tex")))


if __name__ == "__main__":
    unittest.main(verbosity=2)
