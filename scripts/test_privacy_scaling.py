"""Gate 7, 8 and 10 regressions for privacy, fleet sampling and traffic."""

import json
import math
import os
from pathlib import Path
import statistics
import subprocess
import sys

import pytest

import analyze_privacy as privacy
import dhw_coupling
import egot_sim as sim
import gen_topology
from test_egot_sim_live import generate_ephemeral_pki
from test_opendss_electrical import secondary


@pytest.mark.parametrize("sizes", [[1], [5], [1] * 5, [1, 3, 2]])
def test_entropy_decomposition(sizes):
    signatures = {f"{i}-{j}": (i,) for i, size in enumerate(sizes) for j in range(size)}
    metrics = privacy._compute_equivalence_metrics(signatures, {})
    assert metrics["shannon_entropy_bits"] + metrics["within_class_anonymity_bits"] == pytest.approx(
        math.log2(sum(sizes)), abs=1e-12
    )
    assert metrics["k_min"] == min(sizes)
    if sum(sizes) == len(sizes):
        assert metrics["crowd_blending_score"] == 0
    if sizes == [5]:
        assert metrics["crowd_blending_score"] == 1


def _run(directory, scenario="eim", dt=300):
    directory.mkdir(exist_ok=True)
    records = [dict(der_id=str(i), house_id=str(i // 2), lfdi=str(i), bus="same") for i in range(4)]
    writer = sim.TraceWriter(directory, scenario, 600 // dt)
    for step in range(600 // dt):
        samples = {
            str(i): dict(
                step=step,
                epoch=step * dt,
                actual_kw=power,
                raw_physical_kw=power,
                esi_bid_kw=power,
                internal_state={"soc": i / 4},
            )
            for i, power in enumerate((0.1, 0.6, 0.1, 0.6))
        }
        writer.write(step, samples, {"same": 1})
    summary = dict(
        scenario=scenario, steps=600 // dt, step_seconds=dt, der_records=records, **writer.fields()
    )
    path = directory / f"{scenario}_summary.json"
    path.write_text(json.dumps(summary))
    return path


def test_linkability_and_matched_bins(tmp_path, monkeypatch):
    monkeypatch.setattr(sim.TraceWriter, "INLINE_LIMIT", 1)
    doc = json.loads(_run(tmp_path).read_text())
    assert not doc["der_state_trace"] and not doc["step_bus_voltages_pu"]
    report = privacy.analyze_run_dir(tmp_path)
    assert report["traffic_source"] == "unavailable"
    assert report["totals"]["overall_exposure_ratio"] is None
    assert report["identifier_aware"]["der"]["k_min"] == 1
    assert report["identifier_aware"]["household"]["k_min"] == 1
    assert report["payload_only"]["household"]["esi"]["k_min"] == 2
    assert report["payload_only"]["der"]["esi"]["k_min"] == 4
    sweep = report["quantization_sensitivity"]["der"]
    assert [r["raw"]["k_min"] for r in sweep] == [2, 4, 4]
    assert all(r["raw"] == r["esi"] for r in sweep)
    assert report["raw_vs_esi_comparison"]["entropy_reduction_bits"] == 0
    part = tmp_path / doc["trace_partitions"][1]
    part.write_text(part.read_text().splitlines()[0] + "\n")
    with pytest.raises(ValueError, match="Missing DER"):
        privacy.analyze_run_dir(tmp_path)


@pytest.mark.parametrize("bad", [0, -1, float("nan"), float("inf")])
def test_invalid_bins(tmp_path, bad):
    for key in ("p_bin_kw", "t_bin_s", "e_bin_kwh"):
        with pytest.raises(ValueError):
            privacy.analyze_run_dir(tmp_path, **{key: bad})


def test_baseline_selection_and_cohort(tmp_path):
    _run(tmp_path)
    base = tmp_path / "base"
    _run(base, "aaa")
    path = _run(base, "baseline", 60)
    with pytest.raises(ValueError, match="unambiguous"):
        privacy.analyze_run_dir(base)
    report = privacy.analyze_run_dir(tmp_path, baseline_run_dir=base)
    assert report["raw_vs_esi_comparison"]["baseline_run_distinguishability"]["step_seconds"] == 60
    data = json.loads(path.read_text())
    data["der_records"][0]["house_id"] = "other"
    path.write_text(json.dumps(data))
    with pytest.raises(ValueError, match="cohort"):
        privacy.analyze_run_dir(tmp_path, baseline_run_dir=base)


def test_merge_worker_histograms_and_observed_activity(tmp_path):
    tracker = sim.LatencyTracker()
    for count, latency in [(94, 2), (5, 200), (1, 352.222)]:
        stats = dict(
            latency_us={str(round(latency * 1000)): count},
            max_ms=latency,
            req_bytes=count * 13,
            resp_bytes=count * 14,
        )
        ep = dict(stats, requests=count, errors=int(count == 1))
        tracker.merge_external_stats(
            dict(
                stats, total_requests=count, error_count=ep["errors"], endpoints={"POST /mup/{mup_id}/mr": ep}
            ),
            "Operation",
        )
    step = tracker.snapshot_and_reset()
    assert [step[k] for k in ("p50_ms", "p95_ms", "p99_ms", "max_ms")] == [2, 200, 200, 352.222]
    assert tracker.snapshot_and_reset()["requests"] == 0
    traffic = tracker.export_traffic_stats()
    assert traffic["total_bytes"] == 2700
    verify = traffic["by_phase"]["Verify"]
    assert verify["p95_ms"] == 200 and verify["requests"] == 100
    assert verify["endpoint_errors"] == {"POST /mup/{mup_id}/mr": 1}
    _run(tmp_path)
    verify["payload_field_counts"] = {"Reading": 42}
    (tmp_path / "traffic_stats.json").write_text(json.dumps(traffic))
    report = privacy.analyze_run_dir(tmp_path)
    (active,) = [row for row in report["phase_exposure"] if row["active"]]
    assert active["measured_payload_fields"] == {"Reading": 42}
    assert report["totals"]["total_exposed_fields"] == active["exposed_field_count"]
    tracker.merge_external_stats(dict(total_requests=10, p50_ms=2, p95_ms=5), "Verify")
    assert tracker.export_traffic_stats()["p95_ms"] is None
    assert tracker.export_traffic_stats()["total_bytes"] is None


def test_cross_process_matched_fleets(tmp_path):
    generate_ephemeral_pki(str(tmp_path), 40)
    code = """
import sys,json,gen_topology
from services.base import explorer_topology
graph = {"buses":[dict(id=str(i),is_secondary=True) for i in range(12)]}
fleet = gen_topology.distribute_fleet_on_graph(graph,dict(seed=123,spatial_mode=sys.argv[2]),sys.argv[1])
topo = explorer_topology({"ders":{"d":dict(bus="same",der_type="battery")}})
print(json.dumps([fleet,topo.houses["same"].dhw_profile.seed],sort_keys=True))
"""

    def run(seed, mode):
        return json.loads(
            subprocess.check_output(
                [sys.executable, "-c", code, str(tmp_path), mode],
                cwd=Path(__file__).parent,
                env=dict(os.environ, PYTHONHASHSEED=str(seed)),
            )
        )

    first = run(1, "uniform")
    assert first == run(99, "uniform")
    other = run(99, "clustered")

    def ratings(result):
        return sorted(
            (d["der_type"], d["rated_kw"], d.get("capacity_kwh")) for d in result[0]["ders"].values()
        )

    assert ratings(first) == ratings(other)
    assert len(ratings(first)) == sum(
        round(12 * spec["penetration_pct"] / 100) for spec in first[0]["distribution"]["devices"].values()
    )


@pytest.mark.parametrize("mean", [0.55, 0.59, 3.97, 4.49, 4.5])
def test_bounded_post_clip_means(mean):
    spec = dict(gen_topology.LITERATURE_DEVICE_DEFAULTS["wh"], mean_kw=mean)
    samples = gen_topology._ratings(123, "wh", spec, 137)
    assert 0.55 <= min(samples) <= max(samples) <= 4.5
    assert statistics.mean(samples) == pytest.approx(mean)


def test_schedule_cache_bound(monkeypatch):
    import dhw_event_gen

    monkeypatch.setattr(dhw_event_gen, "generate_event_schedule", lambda *a, **kw: object())
    monkeypatch.setattr(dhw_coupling, "_get_reference_data", lambda: None)
    dhw_coupling.clear_dhw_schedule_cache()
    cfg = dhw_coupling.DHWProfileConfig()
    for i in range(50):
        dhw_coupling.get_or_generate_house_schedule(str(i), cfg, 86400)
    assert len(dhw_coupling._SCHEDULE_CACHE) == dhw_coupling._SCHEDULE_LIMIT
    dhw_coupling.clear_dhw_schedule_cache()


def test_offline_group_timestamp_zero_fill_and_cli(tmp_path):
    dss = str(secondary(tmp_path))
    csv = tmp_path / "telemetry.csv"
    csv.write_text("Timestamp,Device,Power(W)\n300,a,2000\n0,a,1000\n0,b,-3000\n")
    summary = tmp_path / "live_steps.csv"
    summary.write_text("step,verified_kwh\n0,1\n")
    sim.main(["--mode", "offline", "--dss", dss, "--out-dir", str(tmp_path), "--step", "300"])
    assert not (tmp_path / "live_steps_results.csv").exists()
    assert len((tmp_path / "telemetry_results.csv").read_text().splitlines()) == 3
    grid = sim.EGoTGridSim(dss)
    with pytest.raises(ValueError, match="Device"):
        grid.run_time_series(str(summary))
    result = grid.run_time_series(str(csv), 300)
    assert result["Step"].tolist() == [0, 1]
    assert sim._terminal_power(grid._dss, 2) == pytest.approx((0, 0), abs=1e-3)
    assert grid._dss.Solution.DblHour() == pytest.approx(600 / 3600)


def test_synthetic_activity_excluded(tmp_path):
    _run(tmp_path)
    traffic = {"source": "synthetic", "by_phase": {"Verify": {"requests": 42}}}
    (tmp_path / "traffic_stats.json").write_text(json.dumps(traffic))
    report = privacy.analyze_run_dir(tmp_path)
    assert report["traffic_source"] == "synthetic"
    assert report["observed_endpoint_activity"] == {}
    assert report["totals"]["overall_exposure_ratio"] is None


def test_preset_only_overrides_adoption(tmp_path, monkeypatch):
    import export_feeder_graph

    config = tmp_path / "config.json"
    output = tmp_path / "out.json"
    config.write_text(
        json.dumps(
            dict(
                seed=77,
                peer_alpha=0.37,
                spatial_mode="uniform",
                feeder_dss="test.dss",
                devices={"wh": dict(mean_kw=3.5)},
            )
        )
    )
    monkeypatch.setattr(export_feeder_graph, "extract_feeder_graph", lambda path: {})
    monkeypatch.setattr(
        gen_topology, "distribute_fleet_on_graph", lambda graph, cfg, ssl_dir: dict(ders={}, distribution=cfg)
    )
    gen_topology.main(["--distribute-config", str(config), "--preset", "high_2040", "--output", str(output)])
    cfg = json.loads(output.read_text())["distribution"]
    assert (cfg["seed"], cfg["peer_alpha"], cfg["spatial_mode"], cfg["feeder_dss"]) == (
        77,
        0.37,
        "uniform",
        "test.dss",
    )
    assert cfg["devices"]["wh"]["mean_kw"] == 3.5
    assert {
        k: v["penetration_pct"] for k, v in cfg["devices"].items()
    } == gen_topology.FLEET_PRESET_PENETRATIONS["high_2040"]
