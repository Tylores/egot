#!/usr/bin/env python3
"""Extract an OpenDSS distribution feeder graph (buses + branches + coordinates + pu) to JSON.

Given ``--dss <path>`` (and optional ``--run-summary <path>``), compiles the
circuit via ``opendssdirect`` when available — or falls back seamlessly to a
recursive static OpenDSS ``.dss`` + ``Buscoords`` parser when ``opendssdirect``
is not installed — and emits JSON for the Workbench HTML5 ``<canvas>`` viewer:

    {
      "feeder": "IEEE13Node",
      "dss_path": "...",
      "source": "opendssdirect" | "static_dss_parser",
      "has_coordinates": false,
      "missing_coord_count": 4,
      "buses": [
        {
          "id": "671",
          "x": null,
          "y": null,
          "has_coord": false,
          "kv_base": 4.16,
          "is_secondary": false,
          "pu": 1.012
        }
      ],
      "branches": [
        {"name": "632671", "from": "632", "to": "671", "kind": "line"}
      ]
    }
"""

from __future__ import annotations

import argparse
from collections import deque
import json
import os
import re
import sys
from typing import Any, Dict, List, Optional, Set, Tuple

_SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if _SCRIPT_DIR not in sys.path:
    sys.path.insert(0, _SCRIPT_DIR)

SECONDARY_KV_THRESHOLD = 0.65  # <= 0.65 kV covers 0.12, 0.208, 0.24, 0.48 kV secondaries


def _base_bus(raw_bus: str) -> str:
    return raw_bus.strip().strip("\"'()[]").split(".", 1)[0].strip()


def _strip_dss_comment(line: str) -> str:
    for marker in ("//", "!"):
        idx = line.find(marker)
        if idx != -1:
            line = line[:idx]
    return line.strip()


_KV_PAIR_RE = re.compile(
    r"([A-Za-z0-9_%]+)\s*=\s*(\[[^\]]*\]|\([^\)]*\)|\"[^\"]*\"|'[^']*'|[^\s]+)"
)


def _parse_bracket_list(raw: str) -> List[str]:
    inner = raw.strip()
    if (inner.startswith("[") and inner.endswith("]")) or (
        inner.startswith("(") and inner.endswith(")")
    ):
        inner = inner[1:-1]
    parts = re.split(r"[\s,]+", inner.strip())
    return [p for p in parts if p]


def _parse_buscoords_file(coord_path: str, coords: Dict[str, Tuple[float, float]]) -> None:
    if not os.path.isfile(coord_path):
        return
    with open(coord_path, "r", encoding="utf-8", errors="replace") as f:
        for raw_line in f:
            line = _strip_dss_comment(raw_line)
            if not line:
                continue
            parts = [p for p in re.split(r"[\s,]+", line) if p]
            if len(parts) < 3:
                continue
            bus_id = _base_bus(parts[0]).lower()
            try:
                x = float(parts[1])
                y = float(parts[2])
            except ValueError:
                continue
            coords[bus_id] = (x, y)


def _extract_via_opendssdirect(abs_dss: str) -> Dict[str, Any]:
    import opendssdirect as dss
    from egot_sim import compile_dss_file

    dss.Basic.ClearAll()
    compile_dss_file(dss, abs_dss)

    feeder_name = dss.Circuit.Name() or os.path.splitext(os.path.basename(abs_dss))[0]
    bus_names = dss.Circuit.AllBusNames()

    buses: List[Dict[str, Any]] = []
    missing_coords = 0
    has_any_coord = False

    for bname in bus_names:
        dss.Circuit.SetActiveBus(bname)
        coord_def = bool(dss.Bus.Coorddefined())
        x_val = float(dss.Bus.X()) if coord_def else None
        y_val = float(dss.Bus.Y()) if coord_def else None
        if coord_def:
            has_any_coord = True
        else:
            missing_coords += 1

        kv_ln = float(dss.Bus.kVBase())
        nodes = dss.Bus.Nodes()
        # OpenDSS Bus.kVBase() is L-N; convert 3-phase primary L-N to L-L nominal display if >= 1 kV and 3-phase,
        # or preserve L-N while classifying secondary <= 0.65 kV unambiguously.
        kv_base = round(kv_ln * (1.7320508 if len(nodes) >= 3 and kv_ln > 0.6 else 1.0), 4)
        is_secondary = 0.0 < kv_ln <= SECONDARY_KV_THRESHOLD

        pu_angles = dss.Bus.puVmagAngle()
        mags = [float(v) for v in pu_angles[0::2] if v > 0]
        pu_val = round(sum(mags) / len(mags), 5) if mags else None

        buses.append(
            {
                "id": bname,
                "x": x_val,
                "y": y_val,
                "has_coord": coord_def,
                "kv_base": kv_base,
                "is_secondary": is_secondary,
                "pu": pu_val,
            }
        )

    branches: List[Dict[str, Any]] = []
    seen_edges: Set[Tuple[str, str, str]] = set()

    idx = dss.Lines.First()
    while idx > 0:
        lname = dss.Lines.Name()
        b1 = _base_bus(dss.Lines.Bus1())
        b2 = _base_bus(dss.Lines.Bus2())
        if b1 and b2 and b1.lower() != b2.lower():
            key = ("line", lname.lower(), f"{b1.lower()}->{b2.lower()}")
            if key not in seen_edges:
                seen_edges.add(key)
                branches.append({"name": lname, "from": b1, "to": b2, "kind": "line"})
        idx = dss.Lines.Next()

    idx = dss.Transformers.First()
    while idx > 0:
        tname = dss.Transformers.Name()
        raw_buses = [_base_bus(b) for b in dss.CktElement.BusNames() if _base_bus(b)]
        dedup_buses: List[str] = []
        for rb in raw_buses:
            if not any(rb.lower() == existing.lower() for existing in dedup_buses):
                dedup_buses.append(rb)
        if len(dedup_buses) >= 2:
            b0 = dedup_buses[0]
            for bi in dedup_buses[1:]:
                key = ("transformer", tname.lower(), f"{b0.lower()}->{bi.lower()}")
                if key not in seen_edges:
                    seen_edges.add(key)
                    branches.append(
                        {"name": tname, "from": b0, "to": bi, "kind": "transformer"}
                    )
        idx = dss.Transformers.Next()

    return {
        "feeder": feeder_name,
        "dss_path": abs_dss,
        "source": "opendssdirect",
        "has_coordinates": has_any_coord and missing_coords < len(buses),
        "missing_coord_count": missing_coords,
        "buses": buses,
        "branches": branches,
    }


def _extract_via_static_parser(abs_dss: str) -> Dict[str, Any]:
    """Recursive static OpenDSS .dss + Buscoords parser (zero external dependencies)."""
    visited_files: Set[str] = set()
    commands: List[Tuple[str, str]] = []  # (base_dir, full_command)
    coords: Dict[str, Tuple[float, float]] = {}

    def _collect_file(path: str) -> None:
        real = os.path.realpath(path)
        if real in visited_files or not os.path.isfile(real):
            return
        visited_files.add(real)
        cur_dir = os.path.dirname(real)

        # Auto-discover sibling Buscoords.dss if present in the same directory.
        for candidate in ("Buscoords.dss", "BusCoords.dss", "buscoords.dss", "BusCoords.dat"):
            cpath = os.path.join(cur_dir, candidate)
            if os.path.isfile(cpath):
                _parse_buscoords_file(cpath, coords)

        pending = ""
        with open(real, "r", encoding="utf-8", errors="replace") as f:
            for raw_line in f:
                line = _strip_dss_comment(raw_line)
                if not line:
                    continue
                if line.startswith("~") or line.lower().startswith("more "):
                    cont = line[1:].strip() if line.startswith("~") else line[5:].strip()
                    pending = f"{pending} {cont}".strip()
                    continue
                if pending:
                    _handle_or_append(cur_dir, pending)
                pending = line
        if pending:
            _handle_or_append(cur_dir, pending)

    def _handle_or_append(cur_dir: str, cmd: str) -> None:
        tokens = cmd.split(None, 1)
        if not tokens:
            return
        verb = tokens[0].lower()
        rest = tokens[1].strip().strip("\"'()") if len(tokens) > 1 else ""
        if verb in ("redirect", "compile") and rest:
            target = os.path.normpath(os.path.join(cur_dir, rest))
            _collect_file(target)
            return
        if verb == "buscoords" and rest:
            target = os.path.normpath(os.path.join(cur_dir, rest))
            _parse_buscoords_file(target, coords)
            return
        commands.append((cur_dir, cmd))

    _collect_file(abs_dss)

    feeder_name = os.path.splitext(os.path.basename(abs_dss))[0]
    bus_display: Dict[str, str] = {}  # lower -> display id
    bus_kv: Dict[str, float] = {}     # lower -> kv_base (direct from transformer/circuit/load)
    bus_kv_soft: Dict[str, float] = {}  # lower -> kv from load/generator fallback
    branches: List[Dict[str, Any]] = []
    seen_edges: Set[Tuple[str, str, str]] = set()
    line_adj: Dict[str, List[str]] = {}

    def _ensure_bus(raw_b: str) -> str:
        clean = _base_bus(raw_b)
        low = clean.lower()
        if low and low not in bus_display:
            bus_display[low] = clean
        return low

    for _, cmd in commands:
        tokens = cmd.split()
        if len(tokens) < 2 or tokens[0].lower() != "new":
            continue
        obj_spec = tokens[1]
        if "." not in obj_spec:
            continue
        obj_class, obj_name = obj_spec.split(".", 1)
        cls_low = obj_class.lower()

        pairs = [(k.lower(), v) for k, v in _KV_PAIR_RE.findall(cmd)]
        kv_map = dict(pairs)

        if cls_low == "circuit":
            feeder_name = obj_name
            b1 = kv_map.get("bus1", "sourcebus")
            low_b1 = _ensure_bus(b1)
            if "basekv" in kv_map:
                try:
                    bus_kv[low_b1] = float(kv_map["basekv"])
                except ValueError:
                    pass

        elif cls_low == "line":
            b1_raw = kv_map.get("bus1", "")
            b2_raw = kv_map.get("bus2", "")
            low_b1 = _ensure_bus(b1_raw)
            low_b2 = _ensure_bus(b2_raw)
            if low_b1 and low_b2 and low_b1 != low_b2:
                key = ("line", obj_name.lower(), f"{low_b1}->{low_b2}")
                if key not in seen_edges:
                    seen_edges.add(key)
                    branches.append(
                        {
                            "name": obj_name,
                            "from": bus_display[low_b1],
                            "to": bus_display[low_b2],
                            "kind": "line",
                        }
                    )
                line_adj.setdefault(low_b1, []).append(low_b2)
                line_adj.setdefault(low_b2, []).append(low_b1)

        elif cls_low == "transformer":
            # Style A: buses=[b1, b2] kvs=[kv1, kv2]
            winding_buses: List[str] = []
            winding_kvs: List[float] = []
            if "buses" in kv_map:
                winding_buses = [_base_bus(b) for b in _parse_bracket_list(kv_map["buses"]) if _base_bus(b)]
            if "kvs" in kv_map:
                for raw_kv in _parse_bracket_list(kv_map["kvs"]):
                    try:
                        winding_kvs.append(float(raw_kv))
                    except ValueError:
                        pass

            # Style B: sequential wdg=1 bus=... kv=... wdg=2 bus=... kv=...
            seq_buses: List[str] = []
            seq_kvs: List[Optional[float]] = []
            for k, v in pairs:
                if k == "bus":
                    b_clean = _base_bus(v)
                    if b_clean:
                        seq_buses.append(b_clean)
                        seq_kvs.append(None)
                elif k == "kv" and seq_kvs:
                    try:
                        seq_kvs[-1] = float(v)
                    except ValueError:
                        pass

            if seq_buses and not winding_buses:
                winding_buses = seq_buses
                winding_kvs = [kv for kv in seq_kvs if kv is not None]
                for b_clean, kv_opt in zip(seq_buses, seq_kvs):
                    low_b = _ensure_bus(b_clean)
                    if kv_opt is not None:
                        bus_kv[low_b] = kv_opt
            else:
                for idx_w, b_clean in enumerate(winding_buses):
                    low_b = _ensure_bus(b_clean)
                    if idx_w < len(winding_kvs):
                        bus_kv[low_b] = winding_kvs[idx_w]

            dedup_lows: List[str] = []
            for b_clean in winding_buses:
                low_b = _ensure_bus(b_clean)
                if low_b and low_b not in dedup_lows:
                    dedup_lows.append(low_b)
            if len(dedup_lows) >= 2:
                b0 = dedup_lows[0]
                for bi in dedup_lows[1:]:
                    key = ("transformer", obj_name.lower(), f"{b0}->{bi}")
                    if key not in seen_edges:
                        seen_edges.add(key)
                        branches.append(
                            {
                                "name": obj_name,
                                "from": bus_display[b0],
                                "to": bus_display[bi],
                                "kind": "transformer",
                            }
                        )

        elif cls_low in ("load", "generator", "pvsystem", "storage", "capacitor"):
            b1_raw = kv_map.get("bus1", "")
            low_b1 = _ensure_bus(b1_raw)
            if low_b1 and "kv" in kv_map:
                try:
                    bus_kv_soft[low_b1] = float(kv_map["kv"])
                except ValueError:
                    pass

    # Seed any un-typed buses from load/generator kV before BFS propagation across lines.
    for low_b, kv_val in bus_kv_soft.items():
        if low_b not in bus_kv:
            bus_kv[low_b] = kv_val

    queue = deque(bus_kv.keys())
    while queue:
        cur = queue.popleft()
        cur_kv = bus_kv[cur]
        for nxt in line_adj.get(cur, []):
            if nxt not in bus_kv:
                bus_kv[nxt] = cur_kv
                queue.append(nxt)

    buses: List[Dict[str, Any]] = []
    missing_coords = 0
    has_any_coord = False

    for low_b in sorted(bus_display.keys()):
        disp_id = bus_display[low_b]
        xy = coords.get(low_b)
        if xy is not None:
            has_any_coord = True
            x_val, y_val = xy
            has_coord = True
        else:
            missing_coords += 1
            x_val, y_val = None, None
            has_coord = False

        kv_val = round(float(bus_kv.get(low_b, 0.0)), 4)
        is_sec = 0.0 < kv_val <= SECONDARY_KV_THRESHOLD
        buses.append(
            {
                "id": disp_id,
                "x": x_val,
                "y": y_val,
                "has_coord": has_coord,
                "kv_base": kv_val,
                "is_secondary": is_sec,
                "pu": None,
            }
        )

    return {
        "feeder": feeder_name,
        "dss_path": abs_dss,
        "source": "static_dss_parser",
        "has_coordinates": has_any_coord and missing_coords < len(buses),
        "missing_coord_count": missing_coords,
        "buses": buses,
        "branches": branches,
    }


def extract_feeder_graph(
    dss_path: str,
    run_summary_path: Optional[str] = None,
    step_idx: Optional[int] = None,
    force_static: bool = False,
) -> Dict[str, Any]:
    abs_dss = os.path.abspath(dss_path)
    if not os.path.isfile(abs_dss):
        raise FileNotFoundError(f"OpenDSS file not found: {abs_dss}")

    graph: Optional[Dict[str, Any]] = None
    if not force_static:
        try:
            graph = _extract_via_opendssdirect(abs_dss)
        except Exception:  # noqa: BLE001
            graph = None

    if graph is None or not graph.get("buses"):
        graph = _extract_via_static_parser(abs_dss)

    if run_summary_path and os.path.isfile(run_summary_path):
        with open(run_summary_path, "r", encoding="utf-8") as f:
            summary = json.load(f)
        pu_map: Dict[str, float] = {}
        step_maps = summary.get("step_bus_voltages_pu")
        if (
            step_idx is not None
            and isinstance(step_maps, list)
            and 0 <= step_idx < len(step_maps)
            and isinstance(step_maps[step_idx], dict)
        ):
            pu_map = {str(k).lower(): float(v) for k, v in step_maps[step_idx].items()}
        elif isinstance(summary.get("bus_voltages_pu"), dict):
            pu_map = {
                str(k).lower(): float(v)
                for k, v in summary["bus_voltages_pu"].items()
            }

        if pu_map:
            for bus in graph["buses"]:
                bid = str(bus["id"]).lower()
                if bid in pu_map:
                    bus["pu"] = round(pu_map[bid], 5)

    return graph


def parse_args(argv: Optional[List[str]] = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Extract OpenDSS feeder graph (buses, coordinates, kV base, branches, pu) as JSON."
    )
    parser.add_argument(
        "--dss",
        required=True,
        help="Path to OpenDSS master .dss circuit file.",
    )
    parser.add_argument(
        "--run-summary",
        default=None,
        help="Optional path to <scenario>_summary.json to overlay solved bus pu voltages.",
    )
    parser.add_argument(
        "--step",
        type=int,
        default=None,
        help="Optional step index into step_bus_voltages_pu when --run-summary is provided.",
    )
    parser.add_argument(
        "--static",
        action="store_true",
        help="Force static .dss parser instead of opendssdirect.",
    )
    parser.add_argument(
        "--output",
        "-o",
        default="-",
        help="Output JSON path (default: '-' for stdout).",
    )
    return parser.parse_args(argv)


def main(argv: Optional[List[str]] = None) -> int:
    args = parse_args(argv)
    graph = extract_feeder_graph(
        dss_path=args.dss,
        run_summary_path=args.run_summary,
        step_idx=args.step,
        force_static=args.static,
    )
    rendered = json.dumps(graph, indent=2) + "\n"
    if args.output == "-":
        sys.stdout.write(rendered)
    else:
        os.makedirs(os.path.dirname(os.path.abspath(args.output)), exist_ok=True)
        with open(args.output, "w", encoding="utf-8") as f:
            f.write(rendered)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
