#!/usr/bin/env python3
"""End-to-end live mTLS co-simulation tests for scripts/egot_sim.py and scripts/gen_topology.py.

Spins up a real compiled ``cmd/egot-server`` binary with ephemeral ECDSA P-256
PKI (CA + localhost server cert + 3 distinct DER client certs) and a temporary
SQLite database, then runs ``egot_sim.py --mode live --mock-dss`` concurrently
across multiple scenarios (eim, volt-var, blackstart, reserve) to verify all 5
ESI lifecycle phases over real TLS 1.2+ mTLS.
"""

from __future__ import annotations

import csv
import datetime
import ipaddress
import json
import os
import socket
import subprocess
import sys
import tempfile
import time
import unittest

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import ExtendedKeyUsageOID, NameOID

REPO_ROOT = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
SCRIPTS_DIR = os.path.dirname(os.path.abspath(__file__))
if SCRIPTS_DIR not in sys.path:
    sys.path.insert(0, SCRIPTS_DIR)

import egot_sim  # noqa: E402
import gen_topology  # noqa: E402


def _free_tcp_port() -> int:
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def _write_key_and_cert(
    cert: x509.Certificate,
    key: ec.EllipticCurvePrivateKey,
    cert_path: str,
    key_path: str,
) -> None:
    with open(cert_path, "wb") as f:
        f.write(cert.public_bytes(serialization.Encoding.PEM))
    with open(key_path, "wb") as f:
        f.write(
            key.private_bytes(
                encoding=serialization.Encoding.PEM,
                format=serialization.PrivateFormat.TraditionalOpenSSL,
                encryption_algorithm=serialization.NoEncryption(),
            )
        )


def generate_ephemeral_pki(ssl_dir: str, num_clients: int = 3) -> None:
    """Create ephemeral CA, localhost server cert, and N client certs in ssl_dir."""
    now = datetime.datetime.now(datetime.timezone.utc)
    ca_key = ec.generate_private_key(ec.SECP256R1())
    ca_subj = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "EGoT Test CA")])
    ca_cert = (
        x509.CertificateBuilder()
        .subject_name(ca_subj)
        .issuer_name(ca_subj)
        .public_key(ca_key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - datetime.timedelta(hours=1))
        .not_valid_after(now + datetime.timedelta(days=1))
        .add_extension(x509.BasicConstraints(ca=True, path_length=None), critical=True)
        .add_extension(
            x509.KeyUsage(
                digital_signature=False,
                content_commitment=False,
                key_encipherment=False,
                data_encipherment=False,
                key_agreement=False,
                key_cert_sign=True,
                crl_sign=True,
                encipher_only=False,
                decipher_only=False,
            ),
            critical=True,
        )
        .sign(ca_key, hashes.SHA256())
    )
    _write_key_and_cert(
        ca_cert, ca_key, os.path.join(ssl_dir, "ca.crt"), os.path.join(ssl_dir, "ca.key")
    )

    srv_key = ec.generate_private_key(ec.SECP256R1())
    srv_cert = (
        x509.CertificateBuilder()
        .subject_name(x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "localhost")]))
        .issuer_name(ca_subj)
        .public_key(srv_key.public_key())
        .serial_number(x509.random_serial_number())
        .not_valid_before(now - datetime.timedelta(hours=1))
        .not_valid_after(now + datetime.timedelta(days=1))
        .add_extension(
            x509.SubjectAlternativeName(
                [
                    x509.DNSName("localhost"),
                    x509.IPAddress(ipaddress.IPv4Address("127.0.0.1")),
                ]
            ),
            critical=False,
        )
        .add_extension(
            x509.ExtendedKeyUsage([ExtendedKeyUsageOID.SERVER_AUTH]), critical=False
        )
        .sign(ca_key, hashes.SHA256())
    )
    _write_key_and_cert(
        srv_cert,
        srv_key,
        os.path.join(ssl_dir, "server.crt"),
        os.path.join(ssl_dir, "server.key"),
    )

    for idx in range(1, num_clients + 1):
        cli_key = ec.generate_private_key(ec.SECP256R1())
        cli_cert = (
            x509.CertificateBuilder()
            .subject_name(
                x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, f"user-{idx:04d}")])
            )
            .issuer_name(ca_subj)
            .public_key(cli_key.public_key())
            .serial_number(x509.random_serial_number())
            .not_valid_before(now - datetime.timedelta(hours=1))
            .not_valid_after(now + datetime.timedelta(days=1))
            .add_extension(
                x509.ExtendedKeyUsage([ExtendedKeyUsageOID.CLIENT_AUTH]), critical=False
            )
            .sign(ca_key, hashes.SHA256())
        )
        _write_key_and_cert(
            cli_cert,
            cli_key,
            os.path.join(ssl_dir, f"client-{idx:04d}.crt"),
            os.path.join(ssl_dir, f"client-{idx:04d}.key"),
        )


def wait_for_port(host: str, port: int, timeout: float = 10.0) -> None:
    deadline = time.time() + timeout
    while time.time() < deadline:
        try:
            with socket.create_connection((host, port), timeout=0.25):
                return
        except OSError:
            time.sleep(0.05)
    raise RuntimeError(f"Server on {host}:{port} did not become ready within {timeout}s")


class TestTopologyAndVoltVarMath(unittest.TestCase):
    def test_sfdi_matches_ieee_2030_5_canonical_vectors(self) -> None:
        # Must match sep/utils_test.go §6.3.3 test vectors verbatim.
        self.assertEqual(
            gen_topology.compute_sfdi("090B816C10000000000000000000000000000000"),
            "024279835532",
        )
        self.assertEqual(
            gen_topology.compute_sfdi("3E4F45AB30000000000000000000000000000000"),
            "167261211391",
        )

    def test_volt_var_curve_evaluation(self) -> None:
        pts = [(92.0, 44.0), (98.0, 0.0), (102.0, 0.0), (108.0, -44.0)]
        # Inside deadband -> 0 kvar
        self.assertAlmostEqual(egot_sim.eval_volt_var_curve(1.00, pts, 5.0), 0.0)
        # High voltage (1.05 pu = halfway between 102% and 108%) -> -22% of 5 kvar = -1.1 kvar
        self.assertAlmostEqual(egot_sim.eval_volt_var_curve(1.05, pts, 5.0), -1.1, places=4)
        # Low voltage (0.95 pu = halfway between 92% and 98%) -> +22% of 5 kvar = +1.1 kvar
        self.assertAlmostEqual(egot_sim.eval_volt_var_curve(0.95, pts, 5.0), 1.1, places=4)
        # Clamped beyond 108% -> -44% of 5 kvar = -2.2 kvar
        self.assertAlmostEqual(egot_sim.eval_volt_var_curve(1.12, pts, 5.0), -2.2, places=4)


class TestLiveMTLSClosedLoop(unittest.TestCase):
    @classmethod
    def setUpClass(cls) -> None:
        cls._tmpdir = tempfile.TemporaryDirectory(prefix="egot_live_test_")
        cls.tmpdir = cls._tmpdir.name
        cls.binary = os.path.join(cls.tmpdir, "egot-server")
        cls.client_binary = os.path.join(cls.tmpdir, "egot-client")
        subprocess.run(
            ["go", "build", "-o", cls.binary, "./cmd/egot-server"],
            cwd=REPO_ROOT,
            check=True,
        )
        subprocess.run(
            ["go", "build", "-o", cls.client_binary, "./cmd/egot-client"],
            cwd=REPO_ROOT,
            check=True,
        )

    @classmethod
    def tearDownClass(cls) -> None:
        cls._tmpdir.cleanup()

    def _run_scenario(
        self,
        scenario: str,
        steps: int = 2,
        step_seconds: int = 300,
        mup_post_rate: int = 300,
        client_backend: str = "python",
        rates=None,
    ) -> dict:
        run_dir = tempfile.mkdtemp(prefix=f"run_{scenario}_", dir=self.tmpdir)
        ssl_dir = os.path.join(run_dir, "ssl")
        out_dir = os.path.join(run_dir, "out")
        os.makedirs(ssl_dir, exist_ok=True)
        generate_ephemeral_pki(ssl_dir, num_clients=3)

        # Use non-IEEE-13-node SMART-DS-style secondary bus names at 0.24 kV
        # to prove zero hardcoded bus "671" or silent 2.4 kV overrides.
        topo_path = os.path.join(run_dir, "topology.json")
        topo_dict = gen_topology.build_topology(
            ssl_dir=ssl_dir,
            feeder="SMART-DS-Secondary-Test",
            default_kv=0.24,
            buses=["smartds_sec_101", "smartds_sec_202"],
            phases=1,
            capacity_kw=50.0,
            rated_kw=10.0,
            rated_kvar=5.0,
        )
        with open(topo_path, "w", encoding="utf-8") as f:
            json.dump(topo_dict, f, indent=2)

        port = _free_tcp_port()
        operator_port = _free_tcp_port()
        db_path = os.path.join(run_dir, "egot.db")
        proc = subprocess.Popen(
            [
                self.binary,
                "-addr",
                f"127.0.0.1:{port}",
                "-ui-addr",
                "",
                "-operator-addr",
                f"127.0.0.1:{operator_port}",
                "-db",
                db_path,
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
        prev_client_bin = os.environ.get("EGOT_CLIENT_BIN")
        os.environ["EGOT_CLIENT_BIN"] = self.client_binary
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
                    scenario,
                    "--step-seconds",
                    str(step_seconds),
                    "--mup-post-rate",
                    str(mup_post_rate),
                    "--interval-rates", json.dumps(rates or []),
                    "--client-backend",
                    client_backend,
                    "--steps",
                    str(steps),
                    "--workers",
                    "3",
                    "--start-epoch",
                    "1735128000",
                    "--out-dir",
                    out_dir,
                ]
            )
            self.assertEqual(rc, 0)
        finally:
            if prev_client_bin is None:
                os.environ.pop("EGOT_CLIENT_BIN", None)
            else:
                os.environ["EGOT_CLIENT_BIN"] = prev_client_bin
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

        summary_path = os.path.join(out_dir, f"{scenario}_summary.json")
        csv_path = os.path.join(out_dir, f"{scenario}_steps.csv")
        self.assertTrue(os.path.exists(summary_path))
        self.assertTrue(os.path.exists(csv_path))

        with open(csv_path, "r", encoding="utf-8") as f:
            rows = list(csv.DictReader(f))
        self.assertEqual(len(rows), steps)

        with open(summary_path, "r", encoding="utf-8") as f:
            return json.load(f)

    def test_eim_bidirectional_concurrent_mtls(self) -> None:
        summary = self._run_scenario(
            "eim", steps=2, step_seconds=300, mup_post_rate=300, client_backend="python"
        )
        self.assertEqual(summary["feeder"], "SMART-DS-Secondary-Test")
        self.assertAlmostEqual(summary["default_kv"], 0.24)
        self.assertEqual(summary["boot_latency"]["errors"], 0)

        s0, s1 = summary["step_records"]
        self.assertEqual(s0["http_errors"], 0)
        self.assertEqual(s1["http_errors"], 0)
        # Step 0 injects (+2.0 kWh, FlowDirection=19 Reverse -> $0.300).
        # Step 1 absorbs (-1.5 kWh, FlowDirection=1 Forward -> gross 3.5 kWh -> $0.525).
        self.assertEqual(s0["scheduled_events"], 3)
        self.assertEqual(s1["scheduled_events"], 3)
        self.assertAlmostEqual(s0["verified_kwh"], 2.0, places=4)
        self.assertAlmostEqual(s1["verified_kwh"], -1.5, places=4)
        self.assertAlmostEqual(s0["cumulative_bill_credit_usd"], 0.300, places=3)
        self.assertAlmostEqual(summary["net_delivered_kwh"], 0.5, places=5)
        self.assertAlmostEqual(summary["gross_delivered_kwh"], 3.5, places=5)
        self.assertAlmostEqual(s1["cumulative_bill_credit_usd"], 0.525, places=3)
        self.assertEqual(s1["cumulative_bill_credit_usd"], s1["cumulative_ppy_credit_usd"])

    def test_go_fleet_worker_hourly_mup_batching(self) -> None:
        summary = self._run_scenario(
            "eim", steps=2, step_seconds=300, mup_post_rate=3600, client_backend="go"
        )
        self.assertEqual(summary["client_backend"], "go")
        self.assertEqual(summary["mup_post_rate"], 3600)
        self.assertEqual(summary["boot_latency"]["errors"], 0)

        with open(summary["traffic_stats_path"], encoding="utf-8") as f:
            traffic = json.load(f)
        self.assertEqual(sum(traffic["latency_us"].values()), traffic["total_requests"])
        self.assertEqual(sum(traffic["endpoints"].values()), traffic["total_requests"])
        self.assertGreater(traffic["by_phase"]["Verify"]["req_bytes"], 0)
        self.assertGreater(traffic["by_phase"]["Settlement"]["resp_bytes"], 0)
        self.assertEqual(traffic["by_phase"]["Verify"]["endpoints"]["POST /mup/{mup_id}/mr"], 3)
        self.assertLessEqual(traffic["p99_ms"], traffic["max_ms"])

        s0, s1 = summary["step_records"]
        self.assertEqual(s0["http_errors"], 0)
        self.assertEqual(s1["http_errors"], 0)
        self.assertEqual(s0["scheduled_events"], 3)
        self.assertEqual(s1["scheduled_events"], 3)
        self.assertAlmostEqual(s0["verified_kwh"], 2.0, places=4)
        self.assertAlmostEqual(s1["verified_kwh"], -1.5, places=4)
        # Final pre-settlement flush transmits the hourly <MirrorReadingSet>, settling both intervals ($0.525).
        self.assertAlmostEqual(summary["net_delivered_kwh"], 0.5, places=5)
        self.assertAlmostEqual(summary["gross_delivered_kwh"], 3.5, places=5)
        self.assertAlmostEqual(s1["cumulative_bill_credit_usd"], 0.525, places=3)
        self.assertEqual(s1["cumulative_bill_credit_usd"], s1["cumulative_ppy_credit_usd"])

    def test_two_rate_settlement_and_backend_parity(self):
        rates = [
            {"start": 1735128000, "duration": 300, "rate_usd_per_kwh": 0.12},
            {"start": 1735128300, "duration": 300, "rate_usd_per_kwh": 0.30},
        ]
        for scenario in ("eim", "reserve", "blackstart"):
            with self.subTest(scenario=scenario):
                summaries = [
                    self._run_scenario(scenario, client_backend=backend, rates=rates)
                    for backend in ("python", "go")
                ]

                def results(run):
                    return [(row["accepted_events"], row["verified_kwh"]) for row in run["step_records"]]

                self.assertEqual(results(summaries[0]), results(summaries[1]))
                for summary in summaries:
                    self.assertTrue(all(n > 0 for n, _ in results(summary)))
                    if scenario == "eim":
                        final = summary["step_records"][-1]
                        self.assertAlmostEqual(final["cumulative_bill_credit_usd"], 2 * 0.12 + 1.5 * 0.30)
                        self.assertEqual(
                            final["cumulative_bill_credit_usd"], final["cumulative_ppy_credit_usd"]
                        )

    def test_duplicate_leaf_rejected_by_both_backends(self):
        folder = tempfile.mkdtemp(dir=self.tmpdir)
        generate_ephemeral_pki(folder, num_clients=1)
        cert = os.path.join(folder, "client-0001.crt")
        spec = {"cert": cert, "key": cert[:-3] + "key", "bus": "sec.1"}
        manifest = os.path.join(folder, "fleet.json")
        with open(manifest, "w") as f:
            json.dump({"ders": {"a": spec, "b": spec}}, f)
        with self.assertRaisesRegex(ValueError, "Duplicate"):
            egot_sim.load_topology(manifest)
        proc = subprocess.run(
            [
                self.client_binary,
                "--mode=fleet-worker",
                "--manifest",
                manifest,
                "--ca",
                os.path.join(folder, "ca.crt"),
            ],
            input="",
            capture_output=True,
            text=True,
            timeout=10,
        )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("duplicate", proc.stderr)

    def test_volt_var_closed_loop_curve_dispatch(self) -> None:
        summary = self._run_scenario("volt-var", steps=2, step_seconds=300)
        s0, s1 = summary["step_records"]
        self.assertEqual(s0["http_errors"], 0)
        self.assertEqual(s1["http_errors"], 0)
        # Step 0 sees high voltage (1.055 pu) -> absorbs vars (Q < 0).
        # Step 1 sees low voltage (0.945 pu) -> injects vars (Q > 0).
        self.assertLess(s0["total_q_kvar"], 0.0)
        self.assertGreater(s1["total_q_kvar"], 0.0)
        self.assertLess(s0["verified_kvarh"], 0.0)
        self.assertGreater(s1["verified_kvarh"], 0.0)
        self.assertGreater(s1["cumulative_bill_credit_usd"], 0.0)

    def test_blackstart_dr_dispatch(self) -> None:
        summary = self._run_scenario("blackstart", steps=2, step_seconds=300)
        s0, s1 = summary["step_records"]
        self.assertEqual(s0["http_errors"], 0)
        self.assertEqual(s1["http_errors"], 0)
        self.assertEqual(s0["dr_events"], 3)
        self.assertGreater(s0["verified_kwh"], 0.0)

    def test_reserve_combined_dr_and_frq(self) -> None:
        summary = self._run_scenario("reserve", steps=2, step_seconds=300)
        s0, s1 = summary["step_records"]
        self.assertEqual(s0["http_errors"], 0)
        self.assertEqual(s1["http_errors"], 0)
        self.assertEqual(s0["dr_events"], 3)
        self.assertEqual(s0["scheduled_events"], 3)
        self.assertGreater(s1["cumulative_bill_credit_usd"], 0.0)
        self.assertEqual(len(summary["der_records"]), 3)
        self.assertIn("smartds_sec_101", summary["bus_voltages_pu"])

    def test_baseline_zero_dispatch_and_exports(self) -> None:
        summary = self._run_scenario("baseline", steps=2, step_seconds=300)
        s0, s1 = summary["step_records"]
        self.assertEqual(s0["http_errors"], 0)
        self.assertEqual(s1["http_errors"], 0)
        self.assertEqual(s0["scheduled_events"], 0)
        self.assertEqual(s0["dr_events"], 0)
        self.assertEqual(s0["scheduled_kwh"], 0.0)
        self.assertEqual(s0["verified_kwh"], 0.0)
        self.assertEqual(s0["verified_kvarh"], 0.0)
        self.assertEqual(s1["cumulative_bill_credit_usd"], 0.0)
        self.assertEqual(s1["cumulative_ppy_credit_usd"], 0.0)

        # Verify bus_voltages_pu and der_records contract
        self.assertIn("bus_voltages_pu", summary)
        self.assertIn("smartds_sec_101", summary["bus_voltages_pu"])
        self.assertIn("smartds_sec_202", summary["bus_voltages_pu"])
        self.assertEqual(len(summary["der_records"]), 3)
        for drec in summary["der_records"]:
            self.assertEqual(drec["scheduled_kwh"], 0.0)
            self.assertEqual(drec["verified_kwh"], 0.0)
            self.assertEqual(drec["bill_credit_usd"], 0.0)
            self.assertEqual(drec["compliance_ratio"], 1.0)

    def test_extended_topology_fields_and_feeder_graph_export(self) -> None:
        import export_feeder_graph

        # Verify curve normalization from [v_pu, q_pu] pairs
        pts = egot_sim.normalize_volt_var_curve(
            [[0.92, 0.50], [0.98, 0.0], [1.02, 0.0], [1.08, -0.50]]
        )
        self.assertEqual(pts[0], (92.0, 50.0))
        self.assertEqual(pts[-1], (108.0, -50.0))

        # Verify feeder graph extraction on IEEE13Nodeckt.dss + SMART-DS style synthetic .dss
        dss_13 = os.path.join(REPO_ROOT, "model", "IEEE13Nodeckt.dss")
        g13 = export_feeder_graph.extract_feeder_graph(dss_13, force_static=True)
        bus_ids = {b["id"].lower() for b in g13["buses"]}
        self.assertTrue({"sourcebus", "650", "632", "671"}.issubset(bus_ids))
        self.assertFalse(g13["has_coordinates"])
        self.assertGreaterEqual(len(g13["branches"]), 3)

        # Synthetic SMART-DS style split-phase secondary with Buscoords.dss + run summary pu overlay
        sub_dir = tempfile.mkdtemp(prefix="graph_test_", dir=self.tmpdir)
        with open(os.path.join(sub_dir, "Buscoords.dss"), "w", encoding="utf-8") as f:
            f.write("p1rdt49 -97.4628 30.4113\np1rdt49lv -97.4627 30.4112\np1rlv50 -97.4626 30.4111\n")
        master_dss = os.path.join(sub_dir, "Master.dss")
        with open(master_dss, "w", encoding="utf-8") as f:
            f.write(
                "Clear\n"
                "New Circuit.smartds_mini bus1=p1rdt49 basekV=12.47\n"
                "New Transformer.tr1 phases=1 windings=3 wdg=1 bus=p1rdt49.2 Kv=7.2 "
                "wdg=2 bus=p1rdt49lv.1.0 Kv=0.12 wdg=3 bus=p1rdt49lv.0.2 Kv=0.12\n"
                "New Line.l1 bus1=p1rdt49lv.1.2 bus2=p1rlv50.1.2 phases=2\n"
                "Buscoords Buscoords.dss\n"
            )
        summary_file = os.path.join(sub_dir, "volt-var_summary.json")
        with open(summary_file, "w", encoding="utf-8") as f:
            json.dump({"bus_voltages_pu": {"p1rlv50": 1.0123, "p1rdt49": 0.9985}}, f)

        gs = export_feeder_graph.extract_feeder_graph(
            master_dss, run_summary_path=summary_file, force_static=True
        )
        self.assertTrue(gs["has_coordinates"])
        self.assertEqual(gs["missing_coord_count"], 0)
        by_id = {b["id"].lower(): b for b in gs["buses"]}
        self.assertFalse(by_id["p1rdt49"]["is_secondary"])
        self.assertTrue(by_id["p1rdt49lv"]["is_secondary"])
        self.assertTrue(by_id["p1rlv50"]["is_secondary"])
        self.assertAlmostEqual(by_id["p1rlv50"]["pu"], 1.0123, places=4)


if __name__ == "__main__":
    unittest.main(verbosity=2)
