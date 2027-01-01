"""Gate 6. Physical and reporting invariants across grid services."""

import json
import math
from datetime import datetime, timezone

import pytest

import egot_sim
import explore_service
from services import build_feeder_context, get_algorithm
from services import eim
from services.reserve import reserve_metrics
from test_opendss_electrical import JAN_1, secondary


def synthetic(ders, steps=8, dt=300, start=JAN_1, **config):
    return build_feeder_context(None, dict(ders=ders, **config), steps, dt, start)


def test_empty_fleet_reserve_and_retention():
    ctx = synthetic({})
    assert ctx.der_count == 0
    res = get_algorithm("reserve").run(ctx, {})
    assert res["meta"]["mean_attainment_pct"] == 0
    assert res["series"]["obj_pct"] == [None, None, None, 0, 0, None, None, None]
    bd = get_algorithm("deconfliction").run(ctx, {})["deconfliction_breakdown"]
    row = next(r for r in bd["services"] if r["id"] == "reserve")
    assert row["ideal_pct"] == row["achieved_pct"] == 0
    assert row["retention_pct"] is None
    assert row["scored_intervals"] == 2
    assert bd["reserve"] == res["reserve"]
    assert bd["solver_status"] == "uncalibrated_prototype"


def test_event_caps_excess_response_and_separates_rebound():
    scores, report = reserve_metrics([10] * 8, [0, 0, 0, -20, 12, 15, 11, 0], 900, 20)
    assert scores[3:5] == [100, 0]
    assert report["requested_kwh"] == 10
    assert report["delivered_kwh"] == 5
    assert report["attainment_pct"] == 50
    assert report["rebound_kwh"] == 1.5
    assert report["rebound_peak_kw"] == 5


def test_canonical_fleet_ratings_and_disabled_dhw(tmp_path):
    path = tmp_path / "topology.json"
    path.write_text(
        json.dumps(
            {
                "houses": {"h": {"bus": "home", "dhw_profile": {"enabled": False}}},
                "ders": {
                    "b": dict(
                        bus="home",
                        house_id="h",
                        der_type="battery",
                        capacity_kwh=16.34,
                        rated_kvar=0,
                        model_params={"capacity_kwh": 12, "soc_init": 0.63},
                    )
                },
            }
        )
    )
    ctx = build_feeder_context(None, explore_service._load_fleet_config(str(path)), steps=4)
    model = ctx.spawn_assets()[0].model
    live = egot_sim.load_topology(str(path), require_certs=False).ders["b"]
    assert model.capacity_kwh == live.model_params["capacity_kwh"] == 16.34
    assert model.soc == 0.63 and model.rated_kvar == 0
    assert "h" not in ctx.house_bundles
    assert get_algorithm("volt_var").run(ctx, {})["der_snapshots"][0][0]["q_kvar"] == 0


def test_cli_requires_backend_and_rejects_bad_inputs(tmp_path, capsys):
    missing = str(tmp_path / "missing")
    assert explore_service.main(["--run"]) == 2
    assert explore_service.main(["--run", "--feeder", missing]) == 2
    assert explore_service.main(["--run", "--synthetic", "--fleet-config", missing]) == 2
    assert (
        explore_service.main(["--run", "--synthetic", "--params-json", '{"w_eim":NaN}', "--steps", "4"]) == 2
    )
    assert not capsys.readouterr().out
    path = tmp_path / "empty.json"
    path.write_text('{"ders":{}}')
    assert explore_service.main(["--run", "--synthetic", "--fleet-config", str(path), "--steps", "8"]) == 0
    meta = json.loads(capsys.readouterr().out)["meta"]
    assert meta["ders"] == 0 and meta["synthetic_feeder"]


def test_pv_export_is_common_to_all_services():
    ctx = synthetic(
        {"p": dict(der_type="pv", bus="home", rated_kw=50, rated_kvar=0)}, start=JAN_1 + 12 * 3600
    )
    assert max(ctx.base_kw) < 0
    for name in ("reserve", "volt_var", "eim", "day_ahead", "deconfliction"):
        result = get_algorithm(name).run(ctx, {})
        assert result["series"]["algo_kw"] == result["series"]["base_kw"]
        assert result["meta"]["counterfactual"] == "no_service"
        if name == "reserve":
            assert result["meta"]["mean_attainment_pct"] == 0


def test_synthetic_baseline_includes_ordinary_thermal_demand():
    empty = synthetic({})
    ctx = synthetic({"h": dict(der_type="hvac", bus="home", rated_kw=3, thermostat_on=True, t_init_c=23)})
    assert ctx.base_kw[0] - empty.base_kw[0] == pytest.approx(3)
    vv = get_algorithm("volt_var").run(ctx, {})["series"]
    assert vv["algo_kw"] == vv["base_kw"]


@pytest.mark.parametrize("dt", [60, 300, 900])
def test_eim_deadband_slews_from_delivered_power(monkeypatch, dt):
    ctx = synthetic({"b": dict(bus="home", der_type="battery", rated_kw=50, capacity_kwh=200)}, dt=dt)
    monkeypatch.setattr(eim, "eim_imbalance_signal_kw", lambda i, *_: 25 if i < 3 else 0)
    result = get_algorithm("eim").run(ctx, {"ramp_limit_kw": 1})
    series = result["series"]
    actual = [b - p for b, p in zip(series["base_kw"], series["algo_kw"])]
    assert actual[3] == pytest.approx(2 * dt / 300)
    assert max(abs(b - a) for a, b in zip([0] + actual, actual)) <= dt / 300 + 1e-6
    assert result["meta"]["ramp_violation_steps"] == []


def test_nonfinite_substation_is_excluded(monkeypatch):
    ctx = synthetic({})
    solve = ctx.backend.solve

    def invalid(i, *args, **kwargs):
        snap = solve(i, *args, **kwargs)
        if i == 3:
            snap.substation_kw = math.nan
        return snap

    monkeypatch.setattr(ctx.backend, "solve", invalid)
    for name in ("reserve", "day_ahead", "eim", "volt_var", "deconfliction", "blackstart"):
        result = get_algorithm(name).run(ctx, {})
        assert result["series"]["algo_kw"][3] is None
        assert result["series"]["obj_pct"][3] is None
        assert result["meta"]["invalid_intervals"] == [3]
        json.dumps(result, allow_nan=False)
        if name == "reserve":
            assert result["meta"]["scored_intervals"] == 1
            assert result["meta"]["mean_attainment_pct"] == 0


@pytest.mark.parametrize("ref,expected", [(1, 2.4), (2, 2), (3, 1.6), (8, 4)])
def test_curve_reference_conversion_and_parity(ref, expected):
    xml = f"""<DERCurveList><DERCurve><curveType>11</curveType><yRefType>{ref}</yRefType>
    <CurveData><xvalue>92</xvalue><yvalue>40</yvalue></CurveData>
    <CurveData><xvalue>108</xvalue><yvalue>40</yvalue></CurveData></DERCurve></DERCurveList>"""
    points = egot_sim.parse_volt_var_curve_xml(xml)
    assert points.y_ref_type == ref
    assert egot_sim.eval_volt_var_curve(
        1, points, 5, rated_kw=6, apparent_kva=10, active_kw=math.sqrt(84)
    ) == pytest.approx(expected)
    ctx = synthetic(
        {
            "b": dict(
                der_type="battery",
                bus="sec",
                rated_kw=6,
                rated_kvar=5,
                s_rated_kva=10,
                volt_var_curve=points,
                model_params={"y_ref_type": ref},
            )
        }
    )
    result = get_algorithm("volt_var").run(ctx, {"alpha_damp": 1})
    expected = egot_sim.eval_volt_var_curve(1, points, 5, rated_kw=6, apparent_kva=10, active_kw=0)
    assert result["der_snapshots"][0][0]["q_kvar"] == pytest.approx(expected)


def test_voltage_damping_cannot_carry_stale_vars_into_full_sun():
    ctx = synthetic(
        {
            "p": dict(
                der_type="pv",
                bus="sec",
                rated_kw=10,
                rated_kvar=10,
                s_rated_kva=10,
                sunrise_hour=6,
                sunset_hour=18,
                volt_var_curve=[[92, 100], [108, 100]],
            )
        },
        dt=3600,
        start=JAN_1 + 6 * 3600,
    )
    rows = get_algorithm("volt_var").run(ctx, {"alpha_damp": 0.4})["der_snapshots"]
    assert rows[0][0]["q_kvar"] > 0
    assert rows[6][0]["p_kw"] == 10 and rows[6][0]["q_kvar"] == 0
    assert all(math.hypot(r[0]["p_kw"], r[0]["q_kvar"]) <= 10 + 1e-9 for r in rows)


def test_pickup_uses_real_feeder_load_and_physical_window(tmp_path):
    path = secondary(tmp_path)

    def run(steps):
        ctx = build_feeder_context(str(path), {"ders": {}}, steps, 300, JAN_1)
        result = get_algorithm("blackstart").run(ctx, {"pickup_minutes": 10, "stagger_groups": 1})
        assert result["series"]["algo_kw"][0] > result["series"]["base_kw"][0]
        assert result["series"]["v_min_pu"][0] < ctx.base_v_min_pu[0]
        assert result["meta"]["scored_intervals"] == 2
        assert result["pickup"]["excess_energy_kwh"] > 0
        assert result["series"]["pickup_multiplier"][2] == 1
        return result["series"]["algo_kw"][:4]

    assert run(4) == run(30)


def test_tou_uses_local_evening():
    start = int(datetime(2025, 1, 2, 0, tzinfo=timezone.utc).timestamp())
    ctx = synthetic({"b": dict(der_type="battery", bus="home")}, start=start, timezone="America/Denver")
    series = get_algorithm("day_ahead").run(ctx, {})["series"]
    assert series["timestamps"][0] == "17:00"
    assert series["algo_kw"][0] < series["base_kw"][0]


def test_eim_corrects_for_losses_without_double_stepping_storage(monkeypatch):
    ctx = synthetic({"b": dict(der_type="battery", rated_kw=8, capacity_kwh=20, bus="home")}, steps=4)
    original = ctx.backend.solve
    calls = []
    final = {}

    def lossy(i, p, q, assets, loads):
        snap = original(i, p, q, assets, loads)
        calls.append(i)
        final[i] = p["b"]
        snap.substation_kw -= 0.05 * p["b"]
        return snap

    monkeypatch.setattr(ctx.backend, "solve", lossy)
    monkeypatch.setattr(eim, "eim_imbalance_signal_kw", lambda *_: 12)
    assets = ctx.spawn_assets()
    monkeypatch.setattr(ctx, "spawn_assets", lambda: assets)
    result = get_algorithm("eim").run(ctx, {"ramp_limit_kw": 1})
    assert len(calls) > 4
    assert result["meta"]["ramp_violation_steps"] == []
    assert assets[0].model.soc == pytest.approx(0.55 - sum(final.values()) / (12 * 20 * 0.95), abs=0.00003)


def test_zero_rating_stays_zero():
    ctx = synthetic({"battery": dict(der_type="battery", bus="home", rated_kw=0, rated_kvar=0)})
    assert ctx.asset_specs[0]["rated_kw"] == 0
    assert get_algorithm("reserve").run(ctx, {})["meta"]["mean_attainment_pct"] == 0
