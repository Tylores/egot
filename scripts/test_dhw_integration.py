#!/usr/bin/env python3
"""Unit and live OpenDSS/mTLS tests for ``dhw-event-gen`` coupling, Option B disaggregation, and house previews."""

from __future__ import annotations

import hashlib
import json
import os
import subprocess
import sys
import tempfile
import unittest
from unittest.mock import patch

REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SCRIPTS_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPTS_DIR not in sys.path:
    sys.path.insert(0, SCRIPTS_DIR)

import der_models  # noqa: E402
import dhw_coupling  # noqa: E402
import egot_sim  # noqa: E402
import gen_topology  # noqa: E402
import preview_house_profile  # noqa: E402
from test_egot_sim_live import (  # noqa: E402
    _free_tcp_port,
    generate_ephemeral_pki,
    wait_for_port,
)


def _sha256_file(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


class TestDHWPhysicsAndDisaggregation(unittest.TestCase):
    def setUp(self) -> None:
        dhw_coupling.clear_dhw_schedule_cache()

    def test_water_heater_etp_cooling_and_reheat_from_dhw_event_gen(self) -> None:
        cfg = dhw_coupling.DHWProfileConfig(
            enabled=True,
            bedrooms=3,
            climate_location="Denver Intl AP, CO",
            tank_temp_f=130.0,
            mixed_temp_f=110.0,
            start_day=180,
            num_days=1,
            seed=42,
        )
        bundle = dhw_coupling.build_house_dhw_bundle(
            house_id="house_wh_test",
            dhw_cfg=cfg,
            step_seconds=300,
            steps=288,
        )
        self.assertEqual(len(bundle.hot_volume_gal), 288)
        self.assertGreater(sum(bundle.hot_volume_gal), 20.0)

        # Verify exact physical Q_draw(t) formula: rho * c_p * V_hot * (T_tank - T_mains) / dt_s
        wh = der_models.WaterHeaterModel(
            {
                "rated_kw": 4.5,
                "cop": 0.98,
                "c_kwh_per_degc": 0.22,
                "tank_temp_f": 130.0,
                "disaggregated": True,
            }
        )
        t_tank_0 = wh.t_in_c
        expected_q_draw = (
            3.78541
            * 4.186
            * 8.0
            * (t_tank_0 - der_models.fahrenheit_to_celsius(58.0))
            / 300.0
        )
        self.assertAlmostEqual(
            wh.compute_draw_kw_th(hot_volume_gal=8.0, mains_temp_f=58.0, dt_s=300),
            expected_q_draw,
            places=5,
        )

        # Attach full 24h dhw-event-gen series and verify tank cools on draws and triggers element reheat.
        wh.set_dhw_timeseries(bundle.hot_volume_gal, bundle.mains_temp_f)
        epoch0 = 1750000000
        saw_draw_cooling = False
        saw_element_reheat = False
        for step_idx in range(288):
            epoch_s = epoch0 + step_idx * 300
            wh.compute_flexibility(step_idx, epoch_s, 300, "baseline")
            out = wh.step(
                dt_s=300,
                epoch_s=epoch_s,
                scenario="baseline",
                scheduled_kw=0.0,
                dr_shed_active=False,
            )
            st = out.internal_state
            if bundle.hot_volume_gal[step_idx] > 2.0 and st["duty_cycle"] == 0.0:
                if st["t_in_c"] < st["t_in_prev_c"] - 0.5:
                    saw_draw_cooling = True
            if st["duty_cycle"] == 1.0:
                saw_element_reheat = True
                # Disaggregated mode outputs full physical load (-rated_kw <= 0)
                self.assertAlmostEqual(out.actual_kw, -4.5, places=3)

        self.assertTrue(saw_draw_cooling, "Expected significant tank cooling during hot-water draw")
        self.assertTrue(saw_element_reheat, "Expected thermostat element reheating after tank cooling")

    def test_shared_house_schedule_caching_and_appliance_start_coupling(self) -> None:
        # Find a seed that produces at least one cw + dryer event (seed=42 on day 180 has cw + dryer).
        cfg = dhw_coupling.DHWProfileConfig(
            enabled=True,
            bedrooms=3,
            climate_location="Denver Intl AP, CO",
            tank_temp_f=130.0,
            mixed_temp_f=110.0,
            start_day=180,
            num_days=1,
            seed=42,
            include_dryer=True,
            dryer_delay_min=10.0,
            dryer_duration_min=45.0,
        )
        sched_a = dhw_coupling.get_or_generate_house_schedule("house_shared", cfg, 86400)
        sched_b = dhw_coupling.get_or_generate_house_schedule("house_shared", cfg, 86400)
        self.assertIs(sched_a, sched_b, "DERs sharing (house_id, seed) must reuse one cached schedule")

        bundle = dhw_coupling.build_house_dhw_bundle("house_shared", cfg, step_seconds=300, steps=288)
        cw_starts = bundle.start_steps_by_device["cw"]
        dryer_starts = bundle.start_steps_by_device["dryer"]
        self.assertGreaterEqual(len(cw_starts), 1)
        self.assertGreaterEqual(len(dryer_starts), 1)
        self.assertGreater(dryer_starts[0], cw_starts[0])

        cw_model = der_models.ApplianceModel(
            {"appliance_role": "cw", "rated_kw": 0.8, "step_seconds": 300}
        )
        dhw_coupling.attach_house_dhw_to_model(
            model=cw_model,
            der_type="appliance",
            appliance_role="cw",
            model_params={"rated_kw": 0.8},
            bundle=bundle,
            step_seconds=300,
            disaggregated=True,
        )

        first_cw_step = cw_starts[0]
        # Before first_cw_step, washer is idle (0 kW bid, 0 kW consumption)
        flex_idle = cw_model.compute_flexibility(first_cw_step - 1, 1750000000, 300, "eim")
        self.assertEqual(flex_idle.bid_kw, 0.0)
        out_idle = cw_model.step(300, 1750000000, "eim", scheduled_kw=0.0, dr_shed_active=False)
        self.assertEqual(out_idle.actual_kw, 0.0)

        # At first_cw_step, washer triggers and bids negative load reservation (-stage_0_kw)
        flex_trig = cw_model.compute_flexibility(first_cw_step, 1750000300, 300, "eim")
        self.assertLess(flex_trig.bid_kw, 0.0)

        # Shiftability: if operator defers this step (scheduled_kw=0.0), cycle pauses at stage 0
        out_deferred = cw_model.step(300, 1750000300, "eim", scheduled_kw=0.0, dr_shed_active=False)
        self.assertEqual(out_deferred.actual_kw, 0.0)
        self.assertEqual(cw_model.cycle_index, 0)

        # Next step: operator approves FlowReservation (scheduled_kw = flex_trig.bid_kw < 0) -> stage 0 runs!
        flex_shift = cw_model.compute_flexibility(first_cw_step + 1, 1750000600, 300, "eim")
        self.assertAlmostEqual(flex_shift.bid_kw, flex_trig.bid_kw, places=3)
        out_run = cw_model.step(
            300,
            1750000600,
            "eim",
            scheduled_kw=flex_shift.bid_kw,
            dr_shed_active=False,
        )
        self.assertAlmostEqual(out_run.actual_kw, flex_shift.bid_kw, places=3)
        self.assertEqual(cw_model.cycle_index, 1)

    def test_option_b_opendss_disaggregation_clamping_and_zero_csv_mutation(self) -> None:
        with tempfile.TemporaryDirectory(prefix="egot_optb_dss_") as tmp:
            # 1. Write a SMART-DS-style external CSV LoadShape and Master.dss circuit.
            profiles_dir = os.path.join(tmp, "profiles")
            os.makedirs(profiles_dir, exist_ok=True)
            csv_profile_path = os.path.join(profiles_dir, "house_load_profile.csv")
            # Step 0: 1.0 * 6.0 = 6.0 kW; Step 1: 0.25 * 6.0 = 1.5 kW (forces clamp when 4.5 kW WH runs!);
            # Step 2: 0.9 * 6.0 = 5.4 kW; Step 3: 0.8 * 6.0 = 4.8 kW.
            pmults = [1.0, 0.25, 0.90, 0.80]
            with open(csv_profile_path, "w", encoding="utf-8") as cf:
                for val in pmults:
                    cf.write(f"{val:.4f}\n")
            csv_hash_before = _sha256_file(csv_profile_path)

            dss_path = os.path.join(tmp, "Master.dss")
            with open(dss_path, "w", encoding="utf-8") as df:
                df.write(
                    "\n".join(
                        [
                            "Clear",
                            "New Circuit.OptBTest basekv=4.16 pu=1.00 phases=3 bus1=sourcebus",
                            "New Transformer.SvcXfmr phases=1 windings=2 xhl=2.0",
                            "~ wdg=1 bus=sourcebus.1 kv=2.4 kva=25",
                            "~ wdg=2 bus=sec_house_1.1 kv=0.24 kva=25",
                            "New LoadShape.HouseShape1 npts=4 sinterval=300 mult=(file=profiles/house_load_profile.csv)",
                            "New Load.res_house_1 bus1=sec_house_1.1 phases=1 kv=0.24 kw=6.0 kvar=1.2 daily=HouseShape1",
                            "Set voltagebases=[4.16, 0.4157]",
                            "Calcvoltagebases",
                            "Solve",
                        ]
                    )
                    + "\n"
                )
            dss_hash_before = _sha256_file(dss_path)

            # 2. Build egot-server and generate ephemeral mTLS certs for 2 DERs (water_heater + cw).
            binary = os.path.join(tmp, "egot-server")
            subprocess.run(
                ["go", "build", "-o", binary, "./cmd/egot-server"],
                cwd=REPO_ROOT,
                check=True,
            )
            ssl_dir = os.path.join(tmp, "ssl")
            os.makedirs(ssl_dir, exist_ok=True)
            generate_ephemeral_pki(ssl_dir, num_clients=2)

            topo = gen_topology.build_topology(
                ssl_dir=ssl_dir,
                feeder="OptBTestFeeder",
                default_kv=0.24,
                buses=["sec_house_1"],
                phases=1,
                capacity_kw=25.0,
                rated_kw=4.5,
                rated_kvar=0.0,
            )
            der_ids = sorted(topo["ders"].keys())
            # Configure t_init_c below t_min_c on step 0/1 so water heater runs at 4.5 kW on step 1
            # where P_orig(1) = 1.5 kW -> triggers exact Option B clamp at 0.0 kW!
            topo["ders"][der_ids[0]].update(
                {
                    "house_id": "house_1",
                    "der_type": "water_heater",
                    "appliance_role": "water_heater",
                    "rated_kw": 4.5,
                    "t_min_c": 51.0,
                    "t_max_c": 55.0,
                    "t_init_c": 49.5,
                }
            )
            topo["ders"][der_ids[1]].update(
                {
                    "house_id": "house_1",
                    "der_type": "appliance",
                    "appliance_role": "cw",
                    "rated_kw": 0.8,
                }
            )
            topo["houses"] = {
                "house_1": {
                    "bus": "sec_house_1",
                    "load_name": "res_house_1",
                    "dhw_profile": {
                        "enabled": True,
                        "bedrooms": 3,
                        "climate_location": "Denver Intl AP, CO",
                        "tank_temp_f": 130.0,
                        "mixed_temp_f": 110.0,
                        "start_day": 1,
                        "num_days": 1,
                        "seed": 42,
                        "include_dryer": True,
                    },
                },
                "house_missing_load": {
                    "bus": "sec_house_1",
                    "load_name": "nonexistent_load_999",
                    "dhw_profile": {
                        "enabled": True,
                        "bedrooms": 2,
                        "climate_location": "Denver Intl AP, CO",
                        "tank_temp_f": 125.0,
                        "mixed_temp_f": 110.0,
                        "start_day": 1,
                        "num_days": 1,
                        "seed": 99,
                    },
                },
            }

            topo_path = os.path.join(tmp, "topology.json")
            with open(topo_path, "w", encoding="utf-8") as tf:
                json.dump(topo, tf, indent=2)

            # 3. Verify preview_house_profile.py reads real OpenDSS Load.res_house_1 (load_source == "opendss")
            preview_json = preview_house_profile.generate_house_profile_preview(
                topology_path=topo_path,
                house_id="house_1",
                dss_path=dss_path,
                step_seconds=300,
                steps=4,
            )
            self.assertEqual(preview_json["load_source"], "opendss")
            self.assertEqual(preview_json["orig_kw"], [6.0, 1.5, 5.4, 4.8])
            for idx in range(4):
                expected_disagg = round(
                    max(0.0, preview_json["orig_kw"][idx] - preview_json["der_uncoord_kw"][idx]),
                    4,
                )
                self.assertAlmostEqual(preview_json["disagg_base_kw"][idx], expected_disagg, places=4)
            self.assertIn(1, preview_json["clamped_steps"])

            # 4. Run full live mTLS co-simulation with real OpenDSSBackend (--scenario baseline)
            port = _free_tcp_port()
            operator_port = _free_tcp_port()
            out_dir = os.path.join(tmp, "run_optb_baseline")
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
                parsed_topo = egot_sim.load_topology(topo_path)
                backend = egot_sim.OpenDSSBackend(dss_path, parsed_topo, step_seconds=300)
                # Force voltage-dependent operation so terminal and predicted power
                # differ by much more than rounding error.
                backend._dss.Text.Command(f"Edit Generator.{der_ids[0]} Vminpu=1.10 Vmaxpu=1.25")
                sim = egot_sim.LiveCoSimulator(
                    client_backend="python",
                    mup_post_rate=300,
                    topology=parsed_topo,
                    circuit=backend,
                    server_url=f"https://127.0.0.1:{port}",
                    operator_url=f"http://127.0.0.1:{operator_port}",
                    ca_path=os.path.join(ssl_dir, "ca.crt"),
                    scenario="baseline",
                    step_seconds=300,
                    steps=4,
                    workers=2,
                    out_dir=out_dir,
                    dss_file=dss_path,
                    start_epoch=1735689600,  # UTC start of the first loadshape interval.
                )
                try:
                    with patch.object(
                        egot_sim, "build_mup_readings_xml", wraps=egot_sim.build_mup_readings_xml
                    ) as mup:
                        summary = sim.run()
                finally:
                    sim.close()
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

            # Verify Option B disaggregation metadata, clamping warning on step 1, and zero CSV/DSS mutation!
            disagg_meta = summary["disaggregation"]
            self.assertIn("house_1", disagg_meta["enabled_houses"])
            self.assertEqual(len(disagg_meta["disaggregated_loads"]), 1)
            self.assertEqual(disagg_meta["disaggregated_loads"][0]["load_name"], "res_house_1")
            self.assertGreaterEqual(disagg_meta["clamp_warning_count"], 1)
            clamped_step_nums = [w["step"] for w in disagg_meta["clamp_warnings"]]
            self.assertIn(1, clamped_step_nums)

            # Final step (step 3): verify OpenDSS Load.res_house_1.kW equals max(0, P_orig(3) - P_uncoord(3))
            expected_final_load_kw = max(0.0, 4.8 - sim.house_uncoord_kw["house_1"][3])
            self.assertAlmostEqual(
                backend.get_active_load_kw("res_house_1") or 0.0,
                expected_final_load_kw,
                places=4,
            )

            samples = [row for trace in summary["der_state_trace"].values() for row in trace]
            self.assertTrue(any(abs(r["measured_kw"] - r["model_predicted_kw"]) > 0.1 for r in samples))
            self.assertCountEqual(
                [(r["epoch"], r["measured_kw"], r["measured_kvar"], r["voltage_pu"]) for r in samples],
                [
                    (c.kwargs["step_epoch"], c.kwargs["actual_kw"], c.kwargs["actual_kvar"], c.kwargs["bus_v_pu"])
                    for c in mup.call_args_list
                ],
            )
            for record in summary["der_records"]:
                trace = summary["der_state_trace"][record["der_id"]]
                for row in trace:
                    for unit in ("kw", "kvar"):
                        self.assertIn(f"commanded_{unit}", row)
                        self.assertIn(f"model_predicted_{unit}", row)
                        self.assertEqual(row[f"actual_{unit}"], row[f"measured_{unit}"])
                self.assertAlmostEqual(
                    record["verified_kwh"], sum(r["measured_kw"] for r in trace) * 300 / 3600, places=5
                )

            # Zero mutation of source CSV and DSS files on disk!
            self.assertEqual(_sha256_file(csv_profile_path), csv_hash_before)
            self.assertEqual(_sha256_file(dss_path), dss_hash_before)

    def test_preview_house_profile_cli_json_schema(self) -> None:
        topo_example = os.path.join(REPO_ROOT, "config", "der_topology.example.json")
        dss_ieee13 = os.path.join(REPO_ROOT, "model", "IEEE13Nodeckt.dss")
        proc = subprocess.run(
            [
                sys.executable,
                os.path.join(SCRIPTS_DIR, "preview_house_profile.py"),
                "--dss",
                dss_ieee13,
                "--topology",
                topo_example,
                "--house-id",
                "house_671",
                "--step-seconds",
                "300",
                "--steps",
                "288",
            ],
            cwd=REPO_ROOT,
            check=True,
            capture_output=True,
            text=True,
        )
        payload = json.loads(proc.stdout)
        required_keys = {
            "house_id",
            "bus",
            "load_name",
            "load_source",
            "step_seconds",
            "steps",
            "dhw_profile",
            "timestamps",
            "orig_kw",
            "disagg_base_kw",
            "der_uncoord_kw",
            "modified_net_kw",
            "delta_kw",
            "device_kw",
            "clamped_steps",
            "hot_volume_gal",
            "mains_temp_f",
            "appliance_events",
            "summary",
        }
        self.assertTrue(required_keys.issubset(payload.keys()))
        self.assertEqual(payload["house_id"], "house_671")
        self.assertEqual(len(payload["timestamps"]), 288)
        self.assertEqual(len(payload["orig_kw"]), 288)
        self.assertEqual(len(payload["disagg_base_kw"]), 288)
        self.assertEqual(len(payload["delta_kw"]), 288)
        self.assertEqual(len(payload["hot_volume_gal"]), 288)
        self.assertEqual(len(payload["mains_temp_f"]), 288)
        self.assertGreater(payload["summary"]["total_hot_gal"], 0.0)

    def test_gen_topology_fleet_distributor_mirrors_go_schema(self) -> None:
        """Verify scripts/gen_topology.py mirrors the Go FleetDistributionConfig schema."""
        buses = [
            {"id": "sourcebus", "x": 0.0, "y": 0.0, "has_coord": True, "kv_base": 115.0, "is_secondary": False},
            {"id": "sub_pri", "x": 50.0, "y": 0.0, "has_coord": True, "kv_base": 12.47, "is_secondary": False},
        ]
        branches = [{"name": "sub_tx", "from": "sourcebus", "to": "sub_pri", "kind": "transformer"}]
        for lat in range(1, 11):
            pbus = f"pri_lat_{lat:02d}"
            lx, ly = 200.0 + lat * 150.0, float((lat % 3) * 120.0)
            buses.append({"id": pbus, "x": lx, "y": ly, "has_coord": True, "kv_base": 12.47, "is_secondary": False})
            branches.append({"name": f"line_{lat:02d}", "from": "sub_pri", "to": pbus, "kind": "line"})
            for h in range(1, 21):
                sbus = f"sec_l{lat:02d}_h{h:02d}"
                buses.append({"id": sbus, "x": lx + h * 5.0, "y": ly, "has_coord": True, "kv_base": 0.24, "is_secondary": True})
                branches.append({"name": f"tx_{lat:02d}", "from": pbus, "to": sbus, "kind": "transformer"})
        graph = {"feeder": "SMARTDS_200_homes", "buses": buses, "branches": branches}

        cfg = gen_topology.default_fleet_distribution_config("mid_2030")
        cfg["spatial_mode"] = "clustered"
        cfg["peer_alpha"] = 0.70
        cfg["pair_bess_with_pv"] = True
        cfg["mtls_mode"] = "per_der"
        cfg["seed"] = 20305

        with tempfile.TemporaryDirectory() as ssl_dir:
            with self.assertRaisesRegex(ValueError, "Insufficient"):
                gen_topology.distribute_fleet_on_graph(graph, cfg, ssl_dir)
            generate_ephemeral_pki(ssl_dir, num_clients=6 * 200)
            topo_a = gen_topology.distribute_fleet_on_graph(graph, cfg, ssl_dir)
            topo_b = gen_topology.distribute_fleet_on_graph(graph, cfg, ssl_dir)
        self.assertEqual(topo_a, topo_b)
        self.assertEqual(len(topo_a["houses"]), 200)
        self.assertTrue(all(h["dhw_profile"]["enabled"] for h in topo_a["houses"].values()))
        self.assertEqual(topo_a["mtls_mode"], "per_der")

        pv_houses = {d["house_id"] for d in topo_a["ders"].values() if d["der_type"] == "pv"}
        bess_houses = {d["house_id"] for d in topo_a["ders"].values() if d["der_type"] == "battery"}
        self.assertEqual(len(pv_houses), 40)
        self.assertEqual(len(bess_houses), 20)
        self.assertTrue(bess_houses.issubset(pv_houses))

        for identity in ("cert", "lfdi", "sfdi"):
            self.assertEqual(len({d[identity] for d in topo_a["ders"].values()}), len(topo_a["ders"]))


if __name__ == "__main__":
    unittest.main(verbosity=2)
