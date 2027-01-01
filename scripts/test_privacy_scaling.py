"""Gate 7, 8 and 10 regressions for privacy, fleet sampling and traffic."""

import json
import os
from pathlib import Path
import statistics
import subprocess
import sys

import pytest

import dhw_coupling
import egot_sim as sim
import gen_topology
from test_egot_sim_live import generate_ephemeral_pki
from test_opendss_electrical import secondary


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
