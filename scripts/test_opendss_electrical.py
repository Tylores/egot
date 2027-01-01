"""Electrical acceptance tests using the OpenDSS engine and a small secondary."""

from pathlib import Path
import sys
from types import SimpleNamespace

import pytest

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))

import egot_sim as sim  # noqa: E402
from services.base import build_feeder_context  # noqa: E402

IEEE13 = HERE.parent / "model" / "IEEE13Nodeckt.dss"
JAN_1 = 1735689600


def secondary(tmp_path, shape="sinterval=300", actual="yes"):
    path = tmp_path / "service.dss"
    path.write_text(f"""Clear
New Circuit.test basekv=0.415692 pu=1 phases=3 bus1=sec
New LoadShape.house npts=4 {shape} pmult=(6 4 5 7) qmult=(2 1 -1 3) useactual={actual}
New Load.home bus1=sec.2 phases=1 kv=0.24 kw=5 kvar=4 daily=house
Set VoltageBases=[0.415692]
CalcVoltageBases
Solve
""")
    return path


def backend(path, bus, kv=0.0, phases=1, **kwargs):
    der = sim.DERConfig("der", bus, kv, phases, "", "", "", "")
    topo = sim.TopologyConfig("test", 0, {}, {"der": der})
    return sim.OpenDSSBackend(str(path), topo, 300, **kwargs)


def solved_load(b):
    dss = b._dss
    dss.Loads.Idx(1)
    return dss.CktElement.Powers()[:2]


@pytest.mark.parametrize("sign", [1, -1])
@pytest.mark.parametrize(
    "bus,kv,phases",
    [
        ("671", 2.4, 1),
        ("sec", 0.24, 1),
        ("671.1.2", 4.16, 1),
        ("671", 4.16, 3),
    ],
)
def test_gate_1_solved_terminal_power(tmp_path, sign, bus, kv, phases):
    b = backend(secondary(tmp_path) if bus == "sec" else IEEE13, bus, kv, phases)
    if bus == "sec":
        assert b.services["der"].nodes == (2, 0)  # follow the existing 240 V service
    if bus == "671.1.2":
        assert b.services["der"].conn == "delta"
    p, q = 2.0 * sign, 0.75 * sign
    b.set_der_power("der", p, q)
    snap = b.solve(0)
    assert snap.measured["der"] == pytest.approx((p, q), abs=0.002)
    assert 0.93 < snap.bus_pu[b.services["der"].terminal] < 1.05


@pytest.mark.parametrize("bus,kv", [("671.4", 0), ("bogus.2", 0), ("671", 0.24), ("671.1.2", 2.4)])
def test_invalid_service_rejected(bus, kv):
    with pytest.raises(ValueError):
        backend(IEEE13, bus, kv)


def test_phase_voltage_and_extrema():
    # The average is nominal despite violations in both directions.
    circuit = SimpleNamespace(
        AllNodeNames=lambda: ["671.1", "671.2", "671.3"],
        AllBusMagPu=lambda: [0.92, 1.0, 1.08],
        AllBusVolts=lambda: [920, 0, -500, -866.0254, -540, 935.3074],
    )
    pair = sim._Connection("671", (1, 2), 1, "delta", 3**0.5)
    pu, mags = sim._voltages(SimpleNamespace(Circuit=circuit), {"pair": pair})
    assert pu["671"] == pytest.approx(1)
    assert pu["671.2"] == 1
    assert pu["671.1"] == min(mags) == 0.92
    assert pu["671.3"] == max(mags) == 1.08
    assert pu["671.1.2"] == pytest.approx(abs(1420 + 866.0254j) / (1000 * 3**0.5))
    b = backend(IEEE13, "671.2")
    b.set_der_power("der", 3, 1)
    snap = b.solve(0)
    assert snap.bus_pu["671.2"] != pytest.approx(snap.bus_pu["671"])
    assert snap.bus_pu[b.services["der"].terminal] == pytest.approx(snap.bus_pu["671.2"])


@pytest.mark.parametrize("offset", [0, 300, 600])
def test_epoch_and_step_zero(tmp_path, offset):
    b = backend(secondary(tmp_path), "sec", start_epoch=JAN_1 + offset)
    assert b._dss.Solution.DblHour() == pytest.approx(offset / 3600)
    values = [(6, 2), (4, 1), (5, -1), (7, 3)]
    for step in range(2):
        b.solve(step)
        assert solved_load(b) == pytest.approx(values[offset // 300 + step])
        assert b._dss.Solution.DblHour() == pytest.approx((offset + (step + 1) * 300) / 3600)


@pytest.mark.parametrize(
    "shape,values",
    [
        ("sinterval=300", [(6, 2), (4, 1), (5, -1), (7, 3)]),
        ("sinterval=900", [(6, 2), (6, 2), (6, 2), (4, 1)]),
        ("interval=0 hour=(0 0.25 0.5 1)", [(6, 2), (16 / 3, 5 / 3), (14 / 3, 4 / 3), (4, 1)]),
    ],
)
def test_option_b_preserves_actual_kvar_and_subtracts_only_active_demand(tmp_path, shape, values):
    path = secondary(tmp_path, shape)
    original = backend(path, "sec")
    residual = backend(path, "sec")
    assert residual.prepare_disaggregated_load("home")
    for step, (p, q) in enumerate(values):
        original.solve(step)
        assert solved_load(original) == pytest.approx((p, q))
        assert residual.get_original_load_kw("home", step, 300) == pytest.approx(p)
        residual.set_load_kw("home", p - 1, step_idx=step)
        residual.solve(step)
        assert solved_load(residual) == pytest.approx((p - 1, q))


def test_multiplier_shape_preserves_separate_reactive_multiplier(tmp_path):
    b = backend(secondary(tmp_path, actual="no"), "sec")
    assert b.prepare_disaggregated_load("home")
    assert b.get_original_load_kw("home", 2, 300) == pytest.approx(5 * 5)
    b.set_load_kw("home", 0, step_idx=2)
    b.solve(2)
    assert solved_load(b) == pytest.approx((0, -4), abs=1e-5)


def test_reject_nonconvergence_and_invalid_measurements(tmp_path, monkeypatch):
    b = backend(secondary(tmp_path), "sec")
    with monkeypatch.context() as m:
        m.setattr(type(b._dss.Solution), "Converged", lambda _: False)
        with pytest.raises(RuntimeError, match="did not converge"):
            b.solve(0)
    with monkeypatch.context() as m:
        m.setattr(type(b._dss.Circuit), "AllBusMagPu", lambda _: [float("nan")])
        with pytest.raises(RuntimeError, match="node voltages"):
            b.solve(0)
    with monkeypatch.context() as m:
        m.setattr(type(b._dss.CktElement), "Powers", lambda _: [float("inf"), 0])
        with pytest.raises(RuntimeError, match="terminal powers"):
            b.solve(0)


def test_counterfactual_starts_clean_and_uses_phase_qualified_bus(tmp_path):
    fleet = {
        "ders": {"battery": {"bus": "sec.2", "der_type": "battery", "house_id": "h"}},
        "houses": {"h": {"bus": "sec.2", "load_name": "home"}},
    }
    ctx = build_feeder_context(str(secondary(tmp_path)), fleet, steps=4, start_epoch=JAN_1)
    previous = ctx.backend._dss
    previous.Text.Command("Edit Vsource.source pu=0.96")
    for _ in range(2):
        (asset,) = ctx.spawn_assets()
        assert ctx.backend._dss is not previous
        assert ctx.backend._dss.Solution.DblHour() == 0
        snap = ctx.backend.solve(0, {"battery": 1}, {"battery": -1}, {"battery": asset}, {"home": 3})
        assert snap.bus_pu[asset.bus] == pytest.approx(snap.bus_pu["sec.2"])
        assert snap.bus_pu[asset.bus] == pytest.approx(1.0, abs=0.001)
        assert solved_load(ctx.backend) == pytest.approx((3, 2))
        assert snap.measured["battery"] == pytest.approx((1, -1))
        previous = ctx.backend._dss


def test_split_phase_service_and_independent_generator_indices(tmp_path):
    path = tmp_path / "center-tapped.dss"
    path.write_text("""Clear
New Circuit.split basekv=4.16 phases=3 bus1=source
New Transformer.s phases=1 windings=3 xhl=2 xht=2 xlt=1
~ wdg=1 bus=source.1.0 kv=2.4 kva=50
~ wdg=2 bus=sec.1.0 kv=0.12 kva=25
~ wdg=3 bus=sec.0.2 kv=0.12 kva=25
New Load.house bus1=sec.1.2 phases=1 conn=delta kv=0.24 kw=4 kvar=1
Set VoltageBases=[4.16, 0.207846]
CalcVoltageBases
Solve
""")
    ders = {
        "both": sim.DERConfig("both", "sec", 0, 1, "", "", "", ""),
        "leg": sim.DERConfig("leg", "sec.2", 0, 1, "", "", "", ""),
    }
    b = sim.OpenDSSBackend(str(path), sim.TopologyConfig("split", 0, {}, ders), 300)
    assert b.services["both"].terminal == "sec.1.2"
    assert ders["both"].kv == pytest.approx(0.24)
    assert ders["leg"].kv == pytest.approx(0.12)
    b.set_der_power("leg", -1, -0.5)
    b.set_der_power("both", 2, 1)
    snap = b.solve(0)
    assert snap.measured["leg"] == pytest.approx((-1, -0.5), abs=0.001)
    assert snap.measured["both"] == pytest.approx((2, 1), abs=0.001)
    assert snap.bus_pu["sec.1.2"] == pytest.approx(1, abs=0.01)


def test_offline_csv_uses_service_and_consumption_sign(tmp_path):
    grid = sim.EGoTGridSim(str(secondary(tmp_path)))
    csv = tmp_path / "dispatch.csv"
    csv.write_text("Step,Device,Power(W)\n0,der,1000\n1,der,-2000\n")
    result = grid.run_time_series(str(csv), 300, JAN_1)
    assert len(result) == 2
    assert sim._terminal_power(grid._dss, 1) == pytest.approx((2, 0), abs=0.001)
    assert grid._dss.CktElement.BusNames()[0] == "sec.2.0"
    assert grid._dss.Solution.DblHour() == pytest.approx(600 / 3600)
