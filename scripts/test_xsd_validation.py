#!/usr/bin/env python3
"""CGO-free IEEE Std 2030.5-2023 XSD validation tests using ``lxml``.

Automatically skips live XSD checks when ``.cache/ieee-2030.5/sep.xsd`` has not
been downloaded yet. Run ``make fetch-ieee-schemas`` or ``make validate-xsd`` to
populate the gitignored cache and execute the full XSD validation suite.
"""

from __future__ import annotations

import os
from pathlib import Path
import subprocess
import sys
import tempfile
import zipfile

from lxml import etree
import pytest

REPO_ROOT = Path(__file__).resolve().parent.parent
SCRIPTS_DIR = Path(__file__).resolve().parent
if str(SCRIPTS_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPTS_DIR))

import egot_sim  # noqa: E402
import fetch_ieee_schemas  # noqa: E402
import gen_topology  # noqa: E402
from test_egot_sim_live import (  # noqa: E402
    _free_tcp_port,
    generate_ephemeral_pki,
    wait_for_port,
)

SEP_NS = "urn:ieee:std:2030.5:ns"
XSD_PATH = REPO_ROOT / ".cache" / "ieee-2030.5" / "sep.xsd"

requires_ieee_xsd = pytest.mark.skipif(
    not XSD_PATH.is_file(),
    reason="IEEE 2030.5-2023 sep.xsd not cached; run 'make fetch-ieee-schemas' or 'make validate-xsd'.",
)


def _load_schema() -> etree.XMLSchema:
    return etree.XMLSchema(etree.parse(str(XSD_PATH)))


def test_fetch_ieee_schemas_extracts_from_local_zip(tmp_path: Path) -> None:
    """Verify fetch_ieee_schemas extracts sep.xsd and sep_wadl.xml from a local archive."""
    src_zip = tmp_path / "source.zip"
    with zipfile.ZipFile(src_zip, "w") as zf:
        zf.writestr("nested/sep.xsd", "<xs:schema/>")
        zf.writestr("nested/sep_wadl.xml", "<application/>")
        zf.writestr("nested/README.txt", "ignored")

    cache_dir = tmp_path / "cache"
    extracted = fetch_ieee_schemas.fetch_ieee_schemas(
        cache_dir=cache_dir,
        url=src_zip.as_uri(),
        force=True,
    )
    assert set(extracted.keys()) == {"sep.xsd", "sep_wadl.xml"}
    assert (cache_dir / "sep.xsd").read_text(encoding="utf-8") == "<xs:schema/>"
    assert (cache_dir / "sep_wadl.xml").read_text(encoding="utf-8") == "<application/>"


@requires_ieee_xsd
def test_ieee_2030_5_2023_schema_compiles() -> None:
    schema = _load_schema()
    assert schema is not None


@requires_ieee_xsd
def test_canonical_ieee_2030_5_2023_payloads_and_negative_rejection() -> None:
    """Validate canonical IEEE 2030.5-2023 XML payloads and verify malformed XML is rejected."""
    schema = _load_schema()

    valid_payloads = {
        "DeviceCapability": f"""
            <DeviceCapability xmlns="{SEP_NS}" href="/dcap" pollRate="900">
              <TimeLink href="/tm"/>
              <EndDeviceListLink href="/edev" all="1"/>
              <MirrorUsagePointListLink href="/mup" all="1"/>
            </DeviceCapability>
        """,
        "Time": f"""
            <Time xmlns="{SEP_NS}" href="/tm">
              <currentTime>1735128000</currentTime>
              <dstEndTime>0</dstEndTime>
              <dstOffset>0</dstOffset>
              <dstStartTime>0</dstStartTime>
              <localTime>1735128000</localTime>
              <quality>7</quality>
              <tzOffset>0</tzOffset>
            </Time>
        """,
        "EndDevice": f"""
            <EndDevice xmlns="{SEP_NS}" href="/edev/1">
              <lFDI>0123456789ABCDEF0123456789ABCDEF01234567</lFDI>
              <sFDI>123456789012</sFDI>
              <changedTime>1735128000</changedTime>
              <enabled>true</enabled>
            </EndDevice>
        """,
        "FlowReservationRequest": f"""
            <FlowReservationRequest xmlns="{SEP_NS}" href="/edev/1/frq/1">
              <mRID>0123456789ABCDEF0123456789ABCDEF</mRID>
              <creationTime>1735128000</creationTime>
              <durationRequested>300</durationRequested>
              <energyRequested>
                <multiplier>0</multiplier>
                <value>417</value>
              </energyRequested>
              <intervalRequested>
                <duration>300</duration>
                <start>1735128000</start>
              </intervalRequested>
              <powerRequested>
                <multiplier>0</multiplier>
                <value>5000</value>
              </powerRequested>
              <RequestStatus>
                <dateTime>1735128000</dateTime>
                <requestStatus>0</requestStatus>
              </RequestStatus>
            </FlowReservationRequest>
        """,
        "MirrorMeterReading": f"""
            <MirrorMeterReading xmlns="{SEP_NS}">
              <mRID>0123456789ABCDEF0123456789ABCDEF</mRID>
              <Reading>
                <timePeriod>
                  <duration>300</duration>
                  <start>1735128000</start>
                </timePeriod>
                <value>417</value>
              </Reading>
              <ReadingType>
                <flowDirection>19</flowDirection>
                <powerOfTenMultiplier>0</powerOfTenMultiplier>
                <uom>72</uom>
              </ReadingType>
            </MirrorMeterReading>
        """,
    }

    for name, xml_str in valid_payloads.items():
        doc = etree.fromstring(xml_str.encode("utf-8"))
        assert schema.validate(doc), f"Canonical {name} failed XSD: {schema.error_log}"

    # Negative check: omitting required <multiplier> in ActivePower must fail XSD validation.
    invalid_xml = f"""
        <LoadShedAvailability xmlns="{SEP_NS}">
          <availabilityDuration>3600</availabilityDuration>
          <sheddablePower><value>5000</value></sheddablePower>
        </LoadShedAvailability>
    """.encode("utf-8")
    assert not schema.validate(etree.fromstring(invalid_xml))


@requires_ieee_xsd
def test_egot_server_live_xml_validation_and_2023_schema_audit() -> None:
    """Validate live egot-server XML responses against IEEE 2030.5-2023 sep.xsd.

    Strictly asserts XSD conformance for already-conformant endpoints (/dcap, /tm,
    /bill/{id}/ca/1/actbp, /ppy/{id}/ab) and emits structured warnings flagging
    any remaining 2018-to-2023 or struct-tag schema mismatches in sep/sep.go.
    """
    schema = _load_schema()

    with tempfile.TemporaryDirectory(prefix="egot_xsd_val_") as tmp:
        binary = os.path.join(tmp, "egot-server")
        subprocess.run(
            ["go", "build", "-o", binary, "./cmd/egot-server"],
            cwd=str(REPO_ROOT),
            check=True,
        )

        ssl_dir = os.path.join(tmp, "ssl")
        os.makedirs(ssl_dir, exist_ok=True)
        generate_ephemeral_pki(ssl_dir, num_clients=1)
        cert_path = os.path.join(ssl_dir, "client-0001.crt")
        key_path = os.path.join(ssl_dir, "client-0001.key")
        ca_path = os.path.join(ssl_dir, "ca.crt")
        lfdi, sfdi = gen_topology.derive_ids_from_cert(cert_path)
        sfdi_num = str(int(sfdi))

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
            cwd=str(REPO_ROOT),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
        )
        try:
            wait_for_port("127.0.0.1", port, timeout=10.0)
            wait_for_port("127.0.0.1", operator_port, timeout=10.0)
            admin = egot_sim.OperatorSession(f"http://127.0.0.1:{operator_port}")
            sess = egot_sim.MTLSSession(
                base_url=f"https://127.0.0.1:{port}",
                cert_path=cert_path,
                key_path=key_path,
                ca_path=ca_path,
            )
            try:
                der = egot_sim.DERConfig(
                    der_id="der_0001",
                    bus="671",
                    kv=0.24,
                    phases=1,
                    cert=cert_path,
                    key=key_path,
                    lfdi=lfdi,
                    sfdi=sfdi,
                )
                assert admin.post_json("/operator/clock", {"epoch_seconds": 1735128000}).status_code == 200
                assert sess.post_xml("/edev", egot_sim.build_end_device_xml(der)).status_code in (200, 201)
                assert sess.post_xml(f"/edev/{sfdi_num}/rg", egot_sim.build_registration_xml()).status_code in (200, 201)
                assert sess.post_xml(
                    f"/edev/{sfdi_num}/lsl",
                    egot_sim.build_load_shed_availability_xml(5.0, 3600),
                ).status_code in (200, 201)
                assert sess.post_xml("/mup", egot_sim.build_mup_xml("0022", der)).status_code in (200, 201)
                # Exercise the server's fallback when the DER omits energyRequested.
                request = etree.fromstring(
                    egot_sim.build_frq_xml("0123456789ABCDEF0123456789ABCDEF", 1735128000, 300, 5.0).encode()
                )
                request.remove(request.find("energyRequested"))
                assert sess.post_xml(
                    f"/edev/{sfdi_num}/frq", etree.tostring(request, encoding="unicode")
                ).status_code == 201
                assert sess.post_xml(
                    "/dr", "<DemandResponseProgram><mRID>001A</mRID><primacy>1</primacy></DemandResponseProgram>"
                ).status_code == 201
                assert admin.post_json(
                    "/operator/schedule",
                    {"start_time": "2024-12-25T12:00:00Z", "duration_seconds": 300, "power_kw": 5.0},
                ).status_code == 200
                assert admin.post_json(
                    "/operator/dr",
                    {"start_time": "2024-12-25T12:00:00Z", "duration_seconds": 300, "power_kw": 5.0},
                ).status_code == 200
                assert sess.post_xml(
                    "/mup/0022/mr",
                    egot_sim.build_mup_readings_xml(1735128000, 300, 5.0, 1.0, 1.0, 0.24),
                ).status_code in (200, 201)

                # Also POST an hourly batched 12-reading <MirrorReadingSet> payload and
                # strictly validate both the client-side payload and reconstructed server XML.
                hourly_samples = [
                    {
                        "timestamp": 1735128300 + i * 300,
                        "duration_sec": 300,
                        "actual_kw": 4.2,
                        "actual_kvar": -0.5,
                        "bus_v_pu": 1.01,
                        "base_kv": 0.24,
                    }
                    for i in range(12)
                ]
                batch_xml = egot_sim.build_mup_reading_set_xml(
                    "0011", hourly_samples, batch_seq=1
                )
                assert sess.post_xml(
                    "/mup", egot_sim.build_mup_xml("0011", der, post_rate=3600)
                ).status_code in (200, 201)
                assert sess.post_xml("/mup/0011/mr", batch_xml).status_code in (200, 201)

                assert admin.post_json("/operator/settlement", {}).status_code == 200

                # Strictly validate all live egot-server endpoints (including batched
                # MirrorReadingSet reconstruction on /mup, /mup/{id}, and /mup/{id}/mr)
                # directly against IEEE 2030.5-2023 sep.xsd with zero warnings.
                control = f"""<DERControl xmlns="{SEP_NS}">
                    <mRID>ABCD</mRID><creationTime>1735128000</creationTime>
                    <EventStatus><currentStatus>0</currentStatus><dateTime>1735128000</dateTime>
                    <potentiallySuperseded>false</potentiallySuperseded></EventStatus>
                    <interval><duration>300</duration><start>1735128000</start></interval>
                    <DERControlBase><opModConnect>false</opModConnect>
                    <opModEnergize>false</opModEnergize><opModMaxLimW>8000</opModMaxLimW>
                    </DERControlBase></DERControl>"""
                schema.assertValid(etree.fromstring(control.encode()))
                assert sess.post_xml("/derp/1/derc", control).status_code == 201
                strict_paths = [
                    "/derp",
                    "/der",
                    "/derp/1/derc/ABCD",
                    "/dr",
                    "/dr/001A",
                    "/dr/1/edc",
                    "/frp/0123456789ABCDEF0123456789ABCDEF",
                    "/tp/1/rc/1/tti/1/cti",
                    f"/ppy/{sfdi_num}",
                    f"/bill/{sfdi_num}",
                    "/dcap",
                    "/tm",
                    f"/edev/{sfdi_num}",
                    f"/edev/{sfdi_num}/rg",
                    f"/edev/{sfdi_num}/lsl",
                    "/derp/1/dc",
                    "/derp/1/actderc",
                    "/dr/1/actedc",
                    f"/edev/{sfdi_num}/frq",
                    f"/edev/{sfdi_num}/frp",
                    "/mup",
                    "/mup/0011",
                    "/mup/0011/mr",
                    "/tp",
                    f"/bill/{sfdi_num}/ca/1/actbp",
                    f"/bill/{sfdi_num}/ca/1/ver",
                    f"/ppy/{sfdi_num}/ab",
                ]
                for path in strict_paths:
                    resp = sess.get(path)
                    assert resp.status_code == 200, f"GET {path} returned {resp.status_code}"
                    doc = etree.fromstring(resp.content)
                    assert doc.tag.startswith(f"{{{SEP_NS}}}"), (
                        f"GET {path} root element missing xmlns=\"{SEP_NS}\": tag={doc.tag}"
                    )
                    assert schema.validate(doc), (
                        f"GET {path} failed IEEE 2030.5-2023 XSD validation: {schema.error_log}\n"
                        f"Payload:\n{resp.content.decode('utf-8', errors='replace')}"
                    )
                    if path == "/derp/1/derc/ABCD":
                        for field, value in [("opModConnect", "false"), ("opModEnergize", "false"), ("opModMaxLimW", "8000")]:
                            assert doc.findtext(f".//{{{SEP_NS}}}{field}") == value
                    if path == "/dr/1/edc":
                        assert doc.find(f"{{{SEP_NS}}}EndDeviceControl") is not None
                    if path == "/mup/0011/mr":
                        rsets = doc.findall(f".//{{{SEP_NS}}}MirrorReadingSet")
                        readings = doc.findall(f".//{{{SEP_NS}}}MirrorReadingSet/{{{SEP_NS}}}Reading")
                        assert len(rsets) >= 3, f"expected >=3 MirrorReadingSets, got {len(rsets)}"
                        assert len(readings) == 36, f"expected 36 readings (3 channels x 12), got {len(readings)}"
            finally:
                admin.close()
                sess.close()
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
