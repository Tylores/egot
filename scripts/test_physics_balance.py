"""Physical acceptance gates for thermal, EV and household energy balances."""

from datetime import datetime, timezone
import math

import pytest

from der_models import (
    ETPThermalModel,
    EVModel,
    WaterHeaterModel,
    create_der_model,
    default_appliance_cycle_kw,
)
from dhw_coupling import (
    DHWProfileConfig,
    HouseEvents,
    attach_house_dhw_to_model,
    build_house_dhw_bundle,
)
from services.base import build_feeder_context
from test_opendss_electrical import JAN_1, secondary


@pytest.mark.parametrize("key", ["r_degc_per_kw", "c_kwh_per_degc"])
@pytest.mark.parametrize("value", [0, -1, math.nan, math.inf])
def test_invalid_thermal_constants(key, value):
    with pytest.raises(ValueError):
        ETPThermalModel("hvac", {key: value})


def test_tank_standby_and_draw_energy_balance():
    tank = WaterHeaterModel(dict(t_init_c=50, thermostat_on=False, water_draw_kw_th=0))
    assert tank.r_degc_per_kw == 380
    tank.step(3600, 0, "baseline", 0, False)
    assert tank.t_in_c == pytest.approx(20 + 30 * math.exp(-1 / (380 * 0.22)))
    tank.set_dhw_timeseries([0], [50])
    assert tank.r_degc_per_kw == 380
    # Isolate draw from the element and jacket losses.
    tank = WaterHeaterModel(
        dict(
            t_init_c=50, thermostat_on=False, t_min_c=15, t_max_c=55, r_degc_per_kw=1e10, dhw_draws=[[60, 50]]
        )
    )
    result = tank.step(300, 0, "baseline", 0, False)
    assert tank.t_in_c == pytest.approx(10 + 40 * math.exp(-60 / 50))
    assert result.physical_kw == 0
    assert result.internal_state["delivered_thermal_kwh"] == pytest.approx(0.22 * (50 - tank.t_in_c))
    assert result.internal_state["unmet_thermal_kwh"] > 0


def test_off_equipment_and_sustained_shed_use_uncontrolled_state():
    hvac = ETPThermalModel("hvac", dict(thermostat_on=False, t_init_c=22))
    assert hvac.compute_flexibility(0, 0, 300, "reserve").sheddable_kw == 0
    result = hvac.step(300, 0, "reserve", 0, True)
    assert result.relief_kw == result.physical_kw == result.actual_kw == 0
    params = dict(thermostat_on=True, t_init_c=51, water_draw_kw_th=0, disaggregated=True)
    tank, reference = WaterHeaterModel(params), WaterHeaterModel(params)
    relief = []
    for i in range(5):
        base = reference.step(300, i * 300, "baseline", 0, False)
        offer = tank.compute_flexibility(i, i * 300, 300, "reserve")
        out = tank.step(300, i * 300, "reserve", 0, True)
        assert offer.baseline_kw == pytest.approx(base.physical_kw)
        assert out.relief_kw == pytest.approx(out.physical_kw - base.physical_kw)
        if base.physical_kw == 0:
            assert offer.sheddable_kw == 0
        relief.append(out.relief_kw)
    assert relief[0] == 4.5 and relief[-1] == 0
    assert 0 < relief[1] < 4.5


def test_compressor_lockout_and_exact_switches():
    params = dict(t_init_c=22.5, thermostat_on=False, min_on_minutes=10, min_off_minutes=10)
    hvac = ETPThermalModel("hvac", params)
    assert hvac.step(300, 0, "eim", -3.5, False).physical_kw == -3.5
    assert hvac.step(300, 300, "reserve", 0, True).physical_kw == -3.5
    assert hvac.step(300, 600, "reserve", 0, True).physical_kw == 0
    assert hvac.step(300, 900, "eim", -3.5, False).physical_kw == 0
    tank = WaterHeaterModel(dict(t_init_c=53, thermostat_on=True, water_draw_kw_th=0))
    out = tank.step(3600, 0, "baseline", 0, False)
    assert 0 < out.internal_state["duty_cycle"] < 1
    assert 49 < tank.t_in_c < 54


@pytest.mark.parametrize("role", ["cw", "dw", "dryer", "appliance"])
def test_cycle_integrals(role):
    energy = []
    for dt in (60, 300, 900, 3600):
        curve = default_appliance_cycle_kw(role, step_seconds=dt, dryer_duration_min=43)
        appliance = create_der_model(role, dict(step_seconds=dt, dryer_duration_min=43))
        total = 0
        for i, kw in enumerate(curve):
            out = appliance.step(dt, i * dt, "eim", -kw, False)
            total -= out.physical_kw * dt / 3600
        assert appliance.completed
        energy.append(total)
    assert energy[0] > 0
    assert energy == pytest.approx([energy[0]] * 4)


def test_deferral_moves_fills_and_dryer_release():
    bundle = build_house_dhw_bundle("home", DHWProfileConfig(seed=42), 300, 288)
    first = bundle.start_steps_by_device["cw"][0]
    events = HouseEvents(bundle)
    washer, dryer, tank = [create_der_model(kind, {}) for kind in ("cw", "dryer", "water_heater")]
    for model, kind in zip((washer, dryer, tank), ("cw", "dryer", "water_heater")):
        attach_house_dhw_to_model(model, kind, kind, {}, bundle, 300, events=events)
    before = events.hot.copy()
    release = first + 1 + len(washer.cycle_kw) + 2
    for i in range(first, release + 1):
        washer.compute_flexibility(i, i * 300, 300, "eim")
        washer.step(300, i * 300, "eim", -1 if i > first else 0, False)
        dry = dryer.compute_flexibility(i, i * 300, 300, "eim")
        assert (dry.bid_kw < 0) == (i == release)
        tank.compute_flexibility(i, i * 300, 300, "baseline")
        draw = tank.step(300, i * 300, "baseline", 0, False).internal_state["hot_volume_gal"]
        assert draw == pytest.approx(events.hot[i])
    assert events.hot[first] == pytest.approx(before[first])
    assert events.hot[first + 1] - before[first + 1] == pytest.approx(
        bundle.hot_volume_gal[first] - before[first]
    )
    assert events.hot[first + 1] > before[first + 1]


def test_ev_departure_limits_and_efficiencies():
    params = dict(
        capacity_kwh=40,
        soc_init=0.4,
        departure_energy_kwh=24,
        eta_c=0.8,
        eta_d=0.9,
        rated_kw=5,
        connection_intervals=[[3600, 14400]],
    )
    ev = create_der_model("ev", params)
    assert isinstance(ev, EVModel)
    assert ev.step(3600, 0, "eim", -5, False).physical_kw == 0
    assert ev.step(3600, 3600, "eim", 5, False).physical_kw == 0
    for t in (7200, 10800):
        assert ev.step(3600, t, "reserve", 0, True).physical_kw == -5
    assert ev.soc * 40 == pytest.approx(24)
    assert ev.step(300, 14400, "baseline", -5, False).physical_kw == 0
    ev = EVModel({**params, "v2g_enabled": True})
    assert ev.step(3600, 0, "eim", 5, False).physical_kw == 0
    assert ev.step(3600, 3600, "eim", 5, False).physical_kw == 0  # no recovery margin
    ev = EVModel({**params, "v2g_enabled": True, "soc_init": 0.8})
    assert ev.step(3600, 3600, "eim", 4.5, False).physical_kw == 4.5
    assert ev.soc * 40 == pytest.approx(27)
    with pytest.raises(ValueError):
        create_der_model("unknown", {})


def test_shared_load_reconciliation_and_unmatched_house(tmp_path):
    fleet = {
        "houses": {
            "a": {"bus": "sec.2"},
            "b": {"bus": "sec.2", "load_name": "HOME"},
            "c": {"bus": "sec.2", "load_name": "missing"},
        },
        "ders": {
            key: dict(house_id=key, der_type="water_heater", bus="sec.2", t_init_c=35, rated_kw=2.5)
            for key in "abc"
        },
    }
    ctx = build_feeder_context(str(secondary(tmp_path)), fleet, 4, 300, JAN_1)
    assert {h.house_id for h in ctx.disaggregated_houses} == {"a", "b"}
    assert ctx.houses["a"].load_name == "home"
    for i, source in enumerate((6, 4, 5, 7)):
        demand = sum(ctx.house_uncoord_kw[k][i] for k in "ab")
        updates = ctx.load_updates_for_step(i)
        assert updates == {"home": max(0, source - demand)}
        assert source + ctx.mismatch_kwh[i] * 12 == pytest.approx(updates["home"] + demand)
    assert sum(ctx.mismatch_kwh.values()) == pytest.approx(1 / 12)
    missing = next(a for a in ctx.spawn_assets() if a.house_id == "c")
    assert not missing.model.disaggregated
    assert missing.model.step(300, JAN_1, "baseline", 0, False).actual_kw == 0


def test_local_profiles_at_non_midnight_start():
    epoch = int(datetime(2025, 6, 29, 21, tzinfo=timezone.utc).timestamp())
    ctx = build_feeder_context(
        fleet_config={
            "timezone": "America/Denver",
            "ders": {kind: dict(bus="sec", der_type=kind) for kind in ["hvac", "pv", "ev"]},
        },
        steps=4,
        start_epoch=epoch,
    )
    models = {a.der_type: a.model for a in ctx.spawn_assets()}
    assert ctx.backend.local_hour(0) == 15
    assert ctx.timestamps[0] == "15:00"
    assert ctx.house_bundles["sec"].timestamps[0] == "2025-06-29T15:00:00-06:00"
    assert models["hvac"].ambient_temp_c(epoch) == 34.5
    assert models["pv"].available_power_kw(epoch)[0] > 0
    assert models["ev"].bounds(epoch, 300) == (0, 0)


def test_day_ahead_and_reserve_use_physical_ev_bounds():
    from services.day_ahead import DayAheadService
    from services.reserve import ReserveService

    # 00:00 UTC is 17:00 local, inside the peak tariff.
    ctx = build_feeder_context(
        fleet_config={
            "timezone": "America/Denver",
            "ders": {"car": dict(bus="sec", der_type="ev", plug_in_hour=16, departure_hour=7)},
        },
        steps=8,
        start_epoch=JAN_1,
    )
    day = DayAheadService().run(ctx, {})["series"]
    assert day["base_kw"][0] - day["algo_kw"][0] == pytest.approx(7.2, abs=0.001)
    reserve = ReserveService().run(ctx, {})["series"]
    assert reserve["base_kw"][0] == reserve["algo_kw"][0]
    assert reserve["base_kw"][3] - reserve["algo_kw"][3] == pytest.approx(7.2, abs=0.001)


def test_reserve_skips_idle_thermostat_and_dispatches_storage():
    from services.reserve import ReserveService

    ctx = build_feeder_context(
        fleet_config={
            "ders": {
                "idle": dict(bus="sec", der_type="hvac", thermostat_on=False, t_init_c=21.6),
                "battery": dict(bus="sec", der_type="battery"),
            }
        },
        steps=8,
        start_epoch=JAN_1,
    )
    result = ReserveService().run(ctx, {"hvac_priority": 1, "target_shed_kw": 2})["series"]
    assert result["base_kw"][3] - result["algo_kw"][3] == pytest.approx(2, abs=0.001)


def test_clock_crosses_daylight_saving_gap():
    epoch = int(datetime(2025, 3, 9, 8, 55, tzinfo=timezone.utc).timestamp())
    ctx = build_feeder_context(
        fleet_config={
            "timezone": "America/Denver",
            "ders": {"ev": dict(bus="sec", der_type="ev", departure_hour=3)},
        },
        steps=4,
        start_epoch=epoch,
    )
    assert ctx.timestamps[:2] == ["01:55", "03:00"]
    assert ctx.house_bundles["sec"].timestamps[1] == "2025-03-09T03:00:00-06:00"
    assert ctx.spawn_assets()[0].model.bounds(epoch + 300, 300) == (0, 0)


def test_distribution_uses_load_identifier_from_circuit(tmp_path):
    from gen_topology import default_fleet_distribution_config, distribute_fleet_on_graph
    from test_egot_sim_live import generate_ephemeral_pki

    cfg = default_fleet_distribution_config()
    cfg["feeder_dss"] = str(secondary(tmp_path))
    graph = {"buses": [{"id": "sec", "is_secondary": True}], "branches": []}
    generate_ephemeral_pki(str(tmp_path), num_clients=6)
    result = distribute_fleet_on_graph(graph, cfg, str(tmp_path))
    assert result["houses"]["house_sec"]["load_name"] == "home"


def test_deferred_water_stays_out_of_counterfactual():
    from dhw_coupling import compute_house_uncoordinated_kw

    bundle = build_house_dhw_bundle("deferred", DHWProfileConfig(seed=42), 300, 288)
    _, loads, _ = compute_house_uncoordinated_kw(
        [("cw", "cw", {}), ("water_heater", "water_heater", {})],
        bundle,
        300,
        288,
    )
    events = HouseEvents(bundle)
    washer = create_der_model("cw", {})
    tank = WaterHeaterModel({})
    attach_house_dhw_to_model(washer, "cw", "cw", {}, bundle, 300, events=events)
    attach_house_dhw_to_model(tank, "water_heater", "water_heater", {}, bundle, 300, events=events)
    first = bundle.start_steps_by_device["cw"][0]
    changed = False
    for i in range(288):
        washer.step(300, i * 300, "eim", 0 if first <= i < first + 12 else -1, False)
        flex = tank.compute_flexibility(i, i * 300, 300, "reserve")
        out = tank.step(300, i * 300, "baseline", 0, False)
        assert out.baseline_kw == pytest.approx(-loads["water_heater"][i])
        assert flex.baseline_kw == pytest.approx(out.baseline_kw)
        changed |= abs(out.relief_kw) > 0.01
    assert changed
    assert sum(events.hot) == pytest.approx(sum(bundle.shadow_hot))
