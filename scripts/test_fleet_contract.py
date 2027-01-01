"""Cross-language contract and subprocess failure cases for the live simulator."""

import json
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock

import pytest

import egot_sim as sim
from der_models import ETPThermalModel
from gen_topology import derive_ids_from_cert
from test_egot_sim_live import generate_ephemeral_pki


def test_topology_matches_go_fixture():
    fixture = Path(__file__).parents[1] / "cmd/egot-client/testdata/topology.json"
    der = sim.DERConfig("a", "sec.1", 0, 1, "", "", "0123456789ABCDEF0123456789ABCDEF01234567", "")
    topo = sim.TopologyConfig("t", 0, {"sec.1": 10.5}, {"a": der})
    assert topo.to_operator_feeder_topology() == json.loads(fixture.read_text())


@pytest.fixture
def fleet(tmp_path):
    generate_ephemeral_pki(str(tmp_path), num_clients=1)
    cert = str(tmp_path / "client-0001.crt")
    der = sim.DERConfig("a", "sec", 0, 1, cert, cert[:-3] + "key", *derive_ids_from_cert(cert))
    return sim.TopologyConfig("t", 0, {}, {"a": der})


def worker(tmp_path, fleet, body, timeout=3):
    binary = tmp_path / "worker"
    binary.write_text("#!/usr/bin/env python3\nimport sys, json, time, signal\n" + body)
    binary.chmod(0o700)
    return sim.GoFleetWorkerBridge(str(binary), "", "", fleet, 1, 300, 300, timeout)


def test_stderr_saturation_and_framing(fleet, tmp_path):
    bridge = worker(
        tmp_path,
        fleet,
        """
for line in sys.stdin:
    sys.stderr.write("!" * 1000000)
    cmd = json.loads(line)["cmd"]
    print(json.dumps(dict(cmd=cmd, ok=True, errors=0, processed=1, flushed_clients=0,
                          flushed_readings=0, http_stats={})), flush=True)
    if cmd == "shutdown":
        break
""",
    )
    try:
        for bad in (0, -1, 2**32, 1.5, True):
            with pytest.raises(ValueError):
                bridge.send({"cmd": "step", "telemetry": {"a": {"duration_sec": bad}}})
        with pytest.raises(ValueError):
            bridge.send({"cmd": "step", "p": float("nan")})
        bridge.MAX_FRAME = 256
        with pytest.raises(ValueError, match="oversized"):
            bridge.send({"cmd": "step", "padding": "å" * 150})
        assert bridge.send({"cmd": "flush_mup"})["ok"]
        assert 0 < sum(map(len, bridge._stderr)) <= 65536
    finally:
        bridge.close()
    assert not Path(bridge._manifest_path).exists()


@pytest.mark.parametrize(
    "reply",
    [
        "invalid",
        "null",
        '{"cmd":"wrong","ok":true,"errors":0}',
        '{"cmd":"flush_mup","ok":true,"errors":1}',
        '{"cmd":"flush_mup","ok":true,"http_stats":{},"processed":1}',
        '{"cmd":"flush_mup","ok":true,"errors":0,"http_stats":{},"processed":1}',
        '{"cmd":"flush_mup","ok":false,"errors":1,"first_error":"commit failed"}',
    ],
)
def test_bad_flush_response_aborts_and_reaps_worker(fleet, tmp_path, reply):
    bridge = worker(tmp_path, fleet, f"input()\nprint({reply!r}, flush=True)\ntime.sleep(10)")
    process = bridge._proc
    with pytest.raises(RuntimeError, match="flush_mup"):
        bridge.send({"cmd": "flush_mup"})
    assert process.returncode is not None
    assert not Path(bridge._manifest_path).exists()


def test_deadline_covers_partial_line_and_shutdown(fleet, tmp_path):
    bridge = worker(tmp_path, fleet, "input()\nprint('{',end='',flush=True)\ntime.sleep(20)", 0.2)
    process = bridge._proc
    bridge.close()
    assert process.returncode is not None


def test_interrupt_kills_and_reaps_worker(fleet, tmp_path, monkeypatch):
    bridge = worker(
        tmp_path,
        fleet,
        "signal.signal(signal.SIGTERM, signal.SIG_IGN)\nprint('ready',flush=True)\ntime.sleep(20)",
    )
    process = bridge._proc
    assert process.stdout.readline() == b"ready\n"
    monkeypatch.setattr(bridge, "_exchange", Mock(side_effect=KeyboardInterrupt))
    with pytest.raises(KeyboardInterrupt):
        bridge.send({"cmd": "flush_mup"})
    assert process.returncode == -9
    assert not Path(bridge._manifest_path).exists()


def test_constructor_failure_removes_manifest(fleet, tmp_path, monkeypatch):
    monkeypatch.setattr(sim.tempfile, "tempdir", str(tmp_path))
    with pytest.raises(FileNotFoundError):
        sim.GoFleetWorkerBridge(str(tmp_path / "missing"), "", "", fleet, 1, 300, 300)
    assert not list(tmp_path.glob("egot_fleet_*"))


def test_rejects_wrong_subject_inactive_expired_or_foreign_control():
    xml = """<DERControl><mRID>AA</mRID><deviceLFDI>owner</deviceLFDI>
      <EventStatus><currentStatus>1</currentStatus></EventStatus>
      <interval><start>100</start><duration>300</duration></interval>
      <DERControlBase><opModTargetW><multiplier>1</multiplier><value>250</value>
      </opModTargetW></DERControlBase></DERControl>"""
    parse = sim.parse_scheduled_kw_from_derc
    assert parse(xml, "AA", 100, "owner") == 2.5
    assert parse(xml, "AA", 400, "owner") is None
    assert parse(xml, "BB", 100, "owner") is None
    assert parse(xml, "AA", 100, "other") is None
    assert parse(xml.replace(">1</current", ">2</current"), "AA", 100, "owner") is None
    dr = xml.replace("DERControl", "EndDeviceControl")
    assert sim.parse_active_dr_event(dr, 100, "AA", "owner") == (None, 0)


def test_no_post_replay_and_absolute_clock():
    session = sim.OperatorSession(sim.DEFAULT_OPERATOR_URL, retries=3)
    with pytest.raises(TimeoutError):
        session._session.request = Mock(side_effect=TimeoutError)
        session.post_json("/operator/dr", {})
    session._session.request.assert_called_once()
    session.close()
    coord = Mock()
    coord.post_json.return_value = sim.HTTPResult(200, {}, b'{"unix":9}')
    with pytest.raises(RuntimeError, match="clock"):
        sim.LiveCoSimulator._set_clock(SimpleNamespace(coord_session=coord), 10)
    coord.post_json.assert_called_once_with("/operator/clock", {"epoch_seconds": 10})


def test_short_thermal_headroom_cannot_cover_interval():
    wh = ETPThermalModel(
        "water_heater", {"r_degc_per_kw": 12.0, "t_init_c": 50.8, "t_min_c": 50, "thermostat_on": True, "water_draw_kw_th": 0.65}
    )
    assert 150 < wh.remaining_shed_headroom_s(1) < 300
    bid = wh.compute_flexibility(0, 1, 300, "reserve")
    assert (bid.sheddable_kw, bid.energy_wh, bid.bid_kw) == (0, 0, 0)
    with pytest.raises(ValueError):
        sim.normalize_frq_duration(600)
    with pytest.raises(ValueError):
        sim.build_frq_xml("AA", 1, 300, 1, 300)


def test_failed_flush_prevents_settlement(fleet, tmp_path):
    der = fleet.ders["a"]
    bridge = worker(
        tmp_path,
        fleet,
        f"""
for line in sys.stdin:
    cmd = json.loads(line)["cmd"]
    result = dict(cmd=cmd, ok=True, processed=1, errors=0, http_stats={{}})
    if cmd == "register":
        result.update(registered=1, der_meta=dict(a=dict(lfdi="{der.lfdi}", sfdi="{der.sfdi}",
            edev_id="{der.sfdi_numeric}", mup_id="AA")))
    elif cmd == "poll_controls":
        result.update(controls=dict(a=dict(lfdi="{der.lfdi}",has_power=False,power_kw=0,
            shed_active=False,shed_kw=0)))
    elif cmd == "step":
        result.update(flushed_clients=1, flushed_readings=1)
    elif cmd == "flush_mup":
        result.update(ok=False, errors=1, first_error="commit failed")
    print(json.dumps(result),flush=True)
""",
    )
    live = sim.LiveCoSimulator(
        fleet,
        sim.MockOpenDSSBackend(fleet, "eim"),
        "",
        str(tmp_path / "ca.crt"),
        "eim",
        300,
        1,
        1,
        str(tmp_path),
        start_epoch=100,
        client_backend="python",
    )
    live._go_bridge = bridge

    def operator(path, payload):
        if path == "/operator/clock":
            return sim.HTTPResult(200, {}, b'{"unix":100}')
        assert path == "/operator/schedule"
        return sim.HTTPResult(200, {}, b'{"scheduled_count":0,"events":[],"warning":"insufficient capacity"}')

    live.coord_session.post_json = Mock(side_effect=operator)
    try:
        with pytest.raises(RuntimeError, match="commit failed"):
            live.run()
        assert not any(
            c.args[0] == "/operator/settlement" for c in live.coord_session.post_json.call_args_list
        )
    finally:
        live.close()


def test_worker_rejects_missing_registration_and_wrong_device_coverage(tmp_path, fleet):
    bridge = worker(tmp_path, fleet, "time.sleep(5)")
    try:
        reply = dict(cmd="register", ok=True, errors=0, processed=1, http_stats={}, der_meta={"other": {}})
        with pytest.raises(ValueError, match="registration"):
            bridge._validate({"cmd": "register"}, reply)
        reply["registered"] = 1
        with pytest.raises(ValueError, match="der_meta"):
            bridge._validate({"cmd": "register"}, reply)
    finally:
        bridge._dispose()
