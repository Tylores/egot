#!/usr/bin/env python3
"""Generate a 24-hour Original vs. Disaggregated Base Load preview JSON for ``/ui/ders``.

Invoked via::

    uv run python scripts/preview_house_profile.py \
        --dss model/IEEE13Nodeckt.dss \
        --topology config/der_topology.example.json \
        --house-id house_671 \
        --step-seconds 300 \
        --steps 288
"""

from __future__ import annotations

import argparse
import json
import math
import os
import sys
from typing import Any, Dict, List, Optional, Tuple

_SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if _SCRIPT_DIR not in sys.path:
    sys.path.insert(0, _SCRIPT_DIR)

from dhw_coupling import (  # noqa: E402
    DHWProfileConfig,
    HouseConfig,
    build_house_dhw_bundle,
    capture_opendss_loads,
    compute_house_uncoordinated_kw,
    effective_appliance_role,
    is_dhw_controllable_role,
)
from egot_sim import compile_dss_file, load_topology  # noqa: E402


def synthetic_residential_load_kw(
    steps: int,
    step_seconds: int,
    bedrooms: int,
) -> List[float]:
    """Deterministic diurnal residential whole-house baseline (kW) fallback when Load.<name> is absent."""
    scale = 0.75 + 0.25 * max(1, min(6, int(bedrooms)))
    series: List[float] = []
    for idx in range(max(1, int(steps))):
        hour = ((idx * int(step_seconds)) / 3600.0) % 24.0
        base = 0.65 * scale
        morning = 1.95 * scale * math.exp(-0.5 * ((hour - 7.5) / 1.6) ** 2)
        midday = 0.55 * scale * math.exp(-0.5 * ((hour - 13.0) / 2.8) ** 2)
        evening = 2.85 * scale * math.exp(-0.5 * ((hour - 19.2) / 2.1) ** 2)
        series.append(round(max(0.25, base + morning + midday + evening), 4))
    return series


def extract_orig_load_from_dss(
    dss_path: Optional[str],
    load_name: str,
    step_seconds: int,
    steps: int,
    start_day: int,
    bedrooms: int,
) -> Tuple[List[float], str, str]:
    """Read ``P_orig(t)`` from OpenDSS ``Load.<load_name>`` if present, else return synthetic fallback."""
    if dss_path and os.path.exists(dss_path):
        try:
            import opendssdirect as dss

            abs_dss = os.path.abspath(dss_path)
            dss.Basic.ClearAll()
            compile_dss_file(dss, abs_dss)
            loads = capture_opendss_loads(dss, default_step_s=step_seconds)
            prof = loads.get((load_name or "").strip().lower())
            if prof is not None:
                orig = [
                    round(prof.kw_at(i, step_seconds, start_day=start_day), 4)
                    for i in range(steps)
                ]
                shape_desc = f" (LoadShape={prof.shape_name})" if prof.shape_name else ""
                return (
                    orig,
                    "opendss",
                    f"Matched OpenDSS Load.{prof.dss_name}{shape_desc}, base={prof.base_kw:.2f} kW",
                )
            dss_label = os.path.basename(abs_dss)
            return (
                synthetic_residential_load_kw(steps, step_seconds, bedrooms),
                "synthetic_fallback",
                f"OpenDSS Load.{load_name} not present in {dss_label}; showing synthetic {bedrooms}-BR residential baseline.",
            )
        except Exception as exc:  # noqa: BLE001
            return (
                synthetic_residential_load_kw(steps, step_seconds, bedrooms),
                "synthetic_fallback",
                f"OpenDSS load lookup fallback ({exc}); showing synthetic {bedrooms}-BR residential baseline.",
            )

    return (
        synthetic_residential_load_kw(steps, step_seconds, bedrooms),
        "synthetic_fallback",
        f"No circuit Load.{load_name} matched; showing synthetic {bedrooms}-BR residential baseline.",
    )


def generate_house_profile_preview(
    topology_path: str,
    house_id: str,
    dss_path: Optional[str] = None,
    step_seconds: int = 300,
    steps: int = 288,
) -> Dict[str, Any]:
    """Build the full JSON-serializable Original-vs-Modified preview payload for ``house_id``."""
    dt_s = max(60, int(step_seconds))
    n_steps = max(1, int(steps))
    topo = load_topology(topology_path, require_certs=False)

    hid = str(house_id).strip()
    house_cfg = topo.houses.get(hid)
    if house_cfg is None:
        # Allow previewing any bus or newly-typed house_id even before saving.
        house_cfg = HouseConfig(
            house_id=hid,
            bus=hid,
            load_name=hid,
            dhw_profile=DHWProfileConfig(enabled=True),
        )

    dhw_cfg = DHWProfileConfig.from_dict(house_cfg.dhw_profile.to_dict(), enabled_default=True)
    dhw_cfg.enabled = True

    bundle = build_house_dhw_bundle(
        house_id=hid,
        dhw_cfg=dhw_cfg,
        step_seconds=dt_s,
        steps=n_steps,
    )

    member_specs: List[Tuple[str, str, Dict[str, Any]]] = []
    for _, der in sorted(topo.ders.items()):
        if der.effective_house_id != hid:
            continue
        role = effective_appliance_role(der.der_type, der.appliance_role)
        if is_dhw_controllable_role(role):
            member_specs.append((der.der_type, role, dict(der.model_params)))

    extra_note = ""
    if not member_specs:
        # Synthesize standard controllable residential devices so previewing a house
        # before linking individual DER entries still visualizes the DHW + appliance slice.
        member_specs = [
            ("water_heater", "water_heater", {"rated_kw": 4.5}),
            ("appliance", "cw", {"rated_kw": 0.8}),
            ("appliance", "dw", {"rated_kw": 1.2}),
        ]
        if dhw_cfg.include_dryer:
            member_specs.append(
                ("appliance", "dryer", {"rated_kw": 4.5, "dryer_duration_min": dhw_cfg.dryer_duration_min})
            )
        extra_note = " (using default WH/CW/DW/Dryer ratings; link DERs to this house_id to customize)"

    orig_kw, load_source, load_note = extract_orig_load_from_dss(
        dss_path=dss_path,
        load_name=house_cfg.load_name or house_cfg.bus,
        step_seconds=dt_s,
        steps=n_steps,
        start_day=dhw_cfg.start_day,
        bedrooms=dhw_cfg.bedrooms,
    )
    if extra_note:
        load_note = (load_note + extra_note).strip()

    der_uncoord_kw, device_kw, tank_temp_c = compute_house_uncoordinated_kw(
        der_specs=member_specs,
        bundle=bundle,
        step_seconds=dt_s,
        steps=n_steps,
    )

    disagg_base_kw: List[float] = []
    modified_net_kw: List[float] = []
    delta_kw: List[float] = []
    clamped_steps: List[int] = []

    for idx in range(n_steps):
        p_o = float(orig_kw[idx])
        p_u = float(der_uncoord_kw[idx])
        if p_u > p_o + 1e-6:
            clamped_steps.append(idx)
        p_d = round(max(0.0, p_o - p_u), 4)
        disagg_base_kw.append(p_d)
        modified_net_kw.append(round(p_d + p_u, 4))
        delta_kw.append(round(p_o - p_d, 4))

    dt_h = dt_s / 3600.0
    orig_kwh = round(sum(orig_kw) * dt_h, 3)
    disagg_kwh = round(sum(disagg_base_kw) * dt_h, 3)
    uncoord_kwh = round(sum(der_uncoord_kw) * dt_h, 3)
    subtracted_kwh = round(sum(delta_kw) * dt_h, 3)
    total_hot_gal = round(sum(bundle.hot_volume_gal), 2)
    mean_mains_f = (
        round(sum(bundle.mains_temp_f) / len(bundle.mains_temp_f), 2)
        if bundle.mains_temp_f
        else 58.0
    )
    min_tank_c = round(min(tank_temp_c), 2) if tank_temp_c else 0.0
    max_tank_c = round(max(tank_temp_c), 2) if tank_temp_c else 0.0

    return {
        "house_id": hid,
        "bus": house_cfg.bus,
        "load_name": house_cfg.load_name or house_cfg.bus,
        "load_source": load_source,
        "load_note": load_note,
        "step_seconds": dt_s,
        "steps": n_steps,
        "dhw_profile": dhw_cfg.to_dict(),
        "timestamps": bundle.timestamps,
        "orig_kw": orig_kw,
        "disagg_base_kw": disagg_base_kw,
        "der_uncoord_kw": der_uncoord_kw,
        "modified_net_kw": modified_net_kw,
        "delta_kw": delta_kw,
        "device_kw": device_kw,
        "clamped_steps": clamped_steps,
        "hot_volume_gal": [round(v, 3) for v in bundle.hot_volume_gal],
        "mains_temp_f": [round(v, 2) for v in bundle.mains_temp_f],
        "tank_temp_c": tank_temp_c,
        "appliance_events": bundle.appliance_events,
        "summary": {
            "orig_kwh": orig_kwh,
            "disagg_base_kwh": disagg_kwh,
            "der_uncoord_kwh": uncoord_kwh,
            "subtracted_kwh": subtracted_kwh,
            "total_hot_gal": total_hot_gal,
            "mean_mains_temp_f": mean_mains_f,
            "min_tank_temp_c": min_tank_c,
            "max_tank_temp_c": max_tank_c,
            "clamped_count": len(clamped_steps),
        },
    }


def parse_args(argv: Optional[List[str]] = None) -> argparse.Namespace:
    base_dir = os.path.dirname(_SCRIPT_DIR)
    parser = argparse.ArgumentParser(
        description="Preview 24h house DHW schedule & Option B OpenDSS base-load disaggregation."
    )
    parser.add_argument(
        "--dss",
        default=os.path.join(base_dir, "model/IEEE13Nodeckt.dss"),
        help="Path to OpenDSS .dss feeder file.",
    )
    parser.add_argument(
        "--topology",
        required=True,
        help="Path to DER & house topology JSON.",
    )
    parser.add_argument(
        "--house-id",
        required=True,
        help="House identifier to preview (key in topology 'houses' or implicit DER bus).",
    )
    parser.add_argument(
        "--step-seconds",
        type=int,
        default=300,
        help="Preview time-step resolution in seconds (default: 300 = 5m).",
    )
    parser.add_argument(
        "--steps",
        type=int,
        default=288,
        help="Number of time steps to preview (default: 288 = 24h at 5m).",
    )
    return parser.parse_args(argv)


def main(argv: Optional[List[str]] = None) -> int:
    args = parse_args(argv)
    payload = generate_house_profile_preview(
        topology_path=args.topology,
        house_id=args.house_id,
        dss_path=args.dss,
        step_seconds=args.step_seconds,
        steps=args.steps,
    )
    json.dump(payload, sys.stdout)
    sys.stdout.write("\n")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
