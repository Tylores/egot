#!/usr/bin/env python3
"""Generate a feeder-agnostic DER topology JSON from client X.509 certificates.

Reads generated ``ssl/client-*.crt`` certificates, computes each DER's canonical
IEEE 2030.5 §6.3.3 identifiers:
  - LFDI: first 20 bytes (40 uppercase hex chars) of SHA-256(cert DER)
  - SFDI: top 36 bits of LFDI zero-padded to 11 decimal digits + plain
    sum-of-digits check digit ``(10 - (sum % 10)) % 10`` (12-digit string)

and emits a topology mapping suitable for both ``model/IEEE13Nodeckt.dss`` and
OEDISI / SMART-DS OpenDSS circuits.

Secondary voltage note:
  ``default_kv`` defaults to ``0.24`` kV (standard North American split-phase
  secondary). On primary-only models such as ``model/IEEE13Nodeckt.dss`` where
  buses like ``671`` operate at 4.16 kV L-L (2.4 kV L-N), either connect DERs
  to secondary buses behind a service transformer (as in SMART-DS / OEDISI
  feeders) or explicitly set ``kv`` per DER in the topology JSON; the simulator
  never silently overrides ``0.24`` kV to ``2.4`` kV.
"""

from __future__ import annotations

import argparse
import base64
import glob
import hashlib
import json
import os
import re
import sys
from typing import Dict, List


_PEM_CERT_RE = re.compile(
    rb"-----BEGIN CERTIFICATE-----\s*(.*?)\s*-----END CERTIFICATE-----",
    re.DOTALL,
)


def cert_pem_to_der(pem_bytes: bytes) -> bytes:
    """Extract raw DER bytes from the first PEM-encoded X.509 certificate."""
    match = _PEM_CERT_RE.search(pem_bytes)
    if not match:
        raise ValueError("No PEM CERTIFICATE block found")
    b64_body = re.sub(rb"\s+", b"", match.group(1))
    return base64.b64decode(b64_body)


def compute_lfdi(cert_der: bytes) -> str:
    """Compute canonical 40-character uppercase hex LFDI from certificate DER bytes."""
    return hashlib.sha256(cert_der).hexdigest()[:40].upper()


def compute_sfdi(lfdi: str) -> str:
    """Compute canonical 12-digit IEEE 2030.5 §6.3.3 SFDI from an LFDI hex string.

    Left-truncates the first 36 bits (9 hex characters) of the SHA-256/LFDI,
    zero-pads to 11 decimal digits, and appends the plain sum-of-digits check
    digit ``(10 - (sum % 10)) % 10`` (NOT Luhn).
    """
    cleaned = lfdi.strip().upper()
    if len(cleaned) < 9:
        raise ValueError(f"LFDI too short ({len(cleaned)} chars): {lfdi!r}")
    top36 = int(cleaned[:9], 16)
    dec11 = f"{top36:011d}"
    digit_sum = sum(ord(ch) - ord("0") for ch in dec11)
    check_digit = (10 - (digit_sum % 10)) % 10
    return f"{dec11}{check_digit}"


def derive_ids_from_cert(cert_path: str) -> tuple[str, str]:
    """Read a PEM certificate file and return ``(lfdi, sfdi)``."""
    with open(cert_path, "rb") as f:
        der = cert_pem_to_der(f.read())
    lfdi = compute_lfdi(der)
    sfdi = compute_sfdi(lfdi)
    return lfdi, sfdi


def build_topology(
    ssl_dir: str,
    pattern: str = "client-*.crt",
    feeder: str = "IEEE13Nodeckt",
    default_kv: float = 0.24,
    buses: List[str] | None = None,
    phases: int = 1,
    capacity_kw: float = 50.0,
    rated_kw: float = 10.0,
    rated_kvar: float = 5.0,
    rel_base: str | None = None,
) -> Dict[str, object]:
    """Scan ``ssl_dir`` for client certs and construct a feeder-agnostic topology dict."""
    bus_list = [b.strip() for b in (buses or ["671"]) if b.strip()]
    if not bus_list:
        raise ValueError("At least one OpenDSS bus must be provided")

    cert_paths = sorted(glob.glob(os.path.join(ssl_dir, pattern)))
    if not cert_paths:
        raise FileNotFoundError(
            f"No client certificates matched {os.path.join(ssl_dir, pattern)}"
        )

    ders: Dict[str, Dict[str, object]] = {}
    node_capacities: Dict[str, float] = {bus: float(capacity_kw) for bus in bus_list}

    for idx, cert_path in enumerate(cert_paths, start=1):
        lfdi, sfdi = derive_ids_from_cert(cert_path)
        stem = os.path.splitext(os.path.basename(cert_path))[0]
        # Derive a clean DER identifier such as der_0001 from client-0001.crt.
        suffix = stem.removeprefix("client-") if stem.startswith("client-") else f"{idx:04d}"
        der_id = f"der_{suffix}"
        key_path = os.path.splitext(cert_path)[0] + ".key"

        if rel_base:
            cert_ref = os.path.relpath(cert_path, rel_base)
            key_ref = os.path.relpath(key_path, rel_base)
        else:
            cert_ref = cert_path
            key_ref = key_path

        bus = bus_list[(idx - 1) % len(bus_list)]
        ders[der_id] = {
            "bus": bus,
            "kv": float(default_kv),
            "phases": int(phases),
            "rated_kw": float(rated_kw),
            "rated_kvar": float(rated_kvar),
            "cert": cert_ref,
            "key": key_ref,
            "lfdi": lfdi,
            "sfdi": sfdi,
        }

    return {
        "feeder": feeder,
        "default_kv": float(default_kv),
        "node_capacities": node_capacities,
        "ders": ders,
    }


def parse_args(argv: List[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Generate a feeder-agnostic DER topology JSON from ssl/client-*.crt certificates."
    )
    parser.add_argument(
        "--ssl-dir",
        default="ssl",
        help="Directory containing client-*.crt and client-*.key files (default: ssl)",
    )
    parser.add_argument(
        "--pattern",
        default="client-*.crt",
        help="Glob pattern for client certificates inside --ssl-dir (default: client-*.crt)",
    )
    parser.add_argument(
        "--feeder",
        default="IEEE13Nodeckt",
        help="Feeder identifier recorded in the topology JSON (default: IEEE13Nodeckt)",
    )
    parser.add_argument(
        "--default-kv",
        type=float,
        default=0.24,
        help="Default DER base voltage in kV (default: 0.24 secondary; override explicitly if attaching to primary buses without a service transformer)",
    )
    parser.add_argument(
        "--buses",
        default="671",
        help="Comma-separated OpenDSS bus names assigned round-robin to DERs (default: 671)",
    )
    parser.add_argument(
        "--phases",
        type=int,
        default=1,
        help="Number of phases per DER generator (default: 1)",
    )
    parser.add_argument(
        "--capacity-kw",
        type=float,
        default=50.0,
        help="Per-bus feeder capacity limit in kW for operator FeederTopology (default: 50.0)",
    )
    parser.add_argument(
        "--rated-kw",
        type=float,
        default=10.0,
        help="Nameplate active power rating per DER in kW (default: 10.0)",
    )
    parser.add_argument(
        "--rated-kvar",
        type=float,
        default=5.0,
        help="Nameplate reactive power rating per DER in kvar for Volt-Var (default: 5.0)",
    )
    parser.add_argument(
        "--output",
        "-o",
        default="-",
        help="Output JSON path (default: '-' for stdout)",
    )
    return parser.parse_args(argv)


def main(argv: List[str] | None = None) -> int:
    args = parse_args(argv)
    buses = [b.strip() for b in args.buses.split(",") if b.strip()]
    topo = build_topology(
        ssl_dir=args.ssl_dir,
        pattern=args.pattern,
        feeder=args.feeder,
        default_kv=args.default_kv,
        buses=buses,
        phases=args.phases,
        capacity_kw=args.capacity_kw,
        rated_kw=args.rated_kw,
        rated_kvar=args.rated_kvar,
    )
    rendered = json.dumps(topo, indent=2) + "\n"
    if args.output == "-":
        sys.stdout.write(rendered)
    else:
        os.makedirs(os.path.dirname(os.path.abspath(args.output)), exist_ok=True)
        with open(args.output, "w", encoding="utf-8") as f:
            f.write(rendered)
        print(f"Wrote topology for {len(topo['ders'])} DER(s) to {args.output}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
