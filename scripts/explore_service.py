#!/usr/bin/env python3
"""Headless OpenDSS + dhw-event-gen Grid Service Algorithm Explorer CLI.

Bypasses IEEE 2030.5 HTTP/mTLS and SQLite so individual grid service algorithms
and the uncalibrated deconfliction prototype can be evaluated, tuned via
schema-driven parameters, and inspected directly on the full SMART-DS / OpenDSS
feeder.

Usage:
    uv run python scripts/explore_service.py --list-schema
    uv run python scripts/explore_service.py --run --algorithm deconfliction \
        --params-json '{"w_volt_var": 1.2, "w_eim": 1.0}' \
        --feeder model/IEEE13Nodeckt.dss \
        --fleet-config config/der_topology.example.json \
        --steps 288
"""

from __future__ import annotations

import argparse
import json
import os
import sys
from typing import Any, Dict, List, Optional

_SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if _SCRIPT_DIR not in sys.path:
    sys.path.insert(0, _SCRIPT_DIR)

from services import build_feeder_context, get_algorithm, list_schemas  # noqa: E402


def parse_args(argv: Optional[List[str]] = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Headless OpenDSS + dhw-event-gen Grid Service Algorithm Explorer"
    )
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument(
        "--list-schema",
        action="store_true",
        help="Output JSON describing all registered grid service algorithms and their PARAM_SCHEMA.",
    )
    mode.add_argument(
        "--run",
        action="store_true",
        help="Execute one algorithm headlessly and print the normalized JSON horizon trace.",
    )
    parser.add_argument(
        "--algorithm",
        default="deconfliction",
        help="Registered algorithm ID (volt_var, day_ahead, eim, reserve, blackstart, deconfliction).",
    )
    parser.add_argument(
        "--params-json",
        default="{}",
        help="JSON object of parameter overrides matching the algorithm's PARAM_SCHEMA.",
    )
    backend = parser.add_mutually_exclusive_group()
    backend.add_argument("--synthetic", action="store_true", help="Use the synthetic residential feeder.")
    parser.add_argument("--start-epoch", type=int, default=1750032000, help="Simulation start as Unix seconds.")
    backend.add_argument(
        "--feeder",
        default="",
        help="Path to the OpenDSS master .dss file.",
    )
    parser.add_argument(
        "--fleet-config",
        default="",
        help="Optional generated fleet topology JSON. Supply an empty ders mapping for zero adoption.",
    )
    parser.add_argument(
        "--steps",
        type=int,
        default=288,
        help="Number of 5-minute steps to simulate (default: 288 = 24h).",
    )
    parser.add_argument(
        "--step-seconds",
        type=int,
        default=300,
        help="Step interval in seconds (default: 300 = 5m).",
    )
    return parser.parse_args(argv)


def _load_fleet_config(path: str) -> Optional[Dict[str, Any]]:
    cleaned = (path or "").strip()
    if not cleaned:
        return None
    with open(cleaned, "r", encoding="utf-8") as f:
        data = json.load(f)
    if not isinstance(data, dict):
        raise ValueError("Fleet configuration must be an object")
    return data


def main(argv: Optional[List[str]] = None) -> int:
    args = parse_args(argv)

    if args.list_schema:
        payload = {"algorithms": list_schemas()}
        sys.stdout.write(json.dumps(payload, indent=2) + "\n")
        return 0

    try:
        raw_params = json.loads(args.params_json) if args.params_json else {}
        if not isinstance(raw_params, dict):
            raise ValueError("--params-json must decode to a JSON object")
    except Exception as exc:  # noqa: BLE001
        sys.stderr.write(f"invalid --params-json: {exc}\n")
        return 2

    try:
        algo = get_algorithm(args.algorithm)
    except KeyError as exc:
        sys.stderr.write(f"{exc}\n")
        return 2

    try:
        if not args.synthetic and not args.feeder.strip():
            raise ValueError("Choose --feeder PATH or --synthetic")
        ctx = build_feeder_context(
            feeder_path=args.feeder.strip() or None,
            fleet_config=_load_fleet_config(args.fleet_config),
            steps=args.steps,
            step_seconds=args.step_seconds,
            start_epoch=args.start_epoch,
        )
        result = algo.run(ctx, raw_params)
        sys.stdout.write(json.dumps(result, allow_nan=False) + "\n")
    except (ValueError, OSError, TypeError, KeyError, RuntimeError) as exc:
        sys.stderr.write(f"Service evaluation failed: {exc}\n")
        return 2
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
