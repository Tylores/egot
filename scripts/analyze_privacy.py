#!/usr/bin/env python3
"""Post-process IEEE 2030.5 ESI privacy, data-exposure, and k-anonymity analyzer.

Payload-only equivalence compares ordered (kW, seconds, kWh) trajectories
using identical bin widths on both sides. The identifier-aware model assumes
the observer can join persistent identifiers to that envelope. These are
empirical distinguishability metrics, not estimates of identity recovery on
unseen data. Catalog fields describe schema possibilities only.

Outputs:
  - ``<run-dir>/privacy_report.json``
  - ``<run-dir>/privacy_table.tex`` (booktabs LaTeX table for dissertation inclusion)
"""

from __future__ import annotations

import argparse
from collections import defaultdict
import glob
import hashlib
import json
import math
import os
import statistics
from typing import Any, Dict, List, Optional, Sequence, Tuple

ESI_PHASES: Tuple[str, ...] = (
    "Registration",
    "Scheduling",
    "Operation",
    "Verify",
    "Settlement",
)

# Static SEP2 schema exposure catalog derived from sep/sep.go struct definitions.
SEP2_PHASE_EXPOSURE_MAP: Dict[str, Dict[str, List[str]]] = {
    "Registration": {
        "sep_resources": [
            "DeviceCapability",
            "Time",
            "EndDevice",
            "Registration",
            "DER",
            "MirrorUsagePoint",
        ],
        "exposed_fields": [
            "EndDevice.lFDI",
            "EndDevice.sFDI",
            "EndDevice.enabled",
            "Registration.pIN",
            "MirrorUsagePoint.mRID",
            "MirrorUsagePoint.deviceLFDI",
            "MirrorUsagePoint.roleFlags",
        ],
        "withheld_fields": [
            "Customer street address & service GPS coordinates",
            "Homeowner legal identity & contact PII",
            "Building thermal envelope parameters (R, C)",
            "PV array tilt, azimuth & roof shading geometry",
            "Behind-the-meter subpanel & circuit wiring topology",
        ],
    },
    "Scheduling": {
        "sep_resources": [
            "FlowReservationRequest",
            "LoadShedAvailability",
            "DERCurve",
        ],
        "exposed_fields": [
            "FlowReservationRequest.mRID",
            "FlowReservationRequest.intervalRequested.(start,duration)",
            "FlowReservationRequest.durationRequested",
            "FlowReservationRequest.powerRequested.(value,multiplier)",
            "FlowReservationRequest.energyRequested.(value,multiplier)",
            "LoadShedAvailability.availabilityDuration",
            "LoadShedAvailability.sheddablePower.(value,multiplier)",
        ],
        "withheld_fields": [
            "Indoor air / tank water temperature T_in(t)",
            "Thermostat deadband comfort bounds [T_min, T_max]",
            "Battery State-of-Charge SoC(t) & usable kWh bounds",
            "Household occupancy & departure schedule intent",
            "Appliance class & discrete cycle index (cycle_index)",
            "Solar cloud-cover & local plane-of-array irradiance G(t)",
        ],
    },
    "Operation": {
        "sep_resources": [
            "FlowReservationResponse",
            "DERProgram",
            "DERControl",
            "EndDeviceControl",
        ],
        "exposed_fields": [
            "FlowReservationResponse.(subject,currentStatus)",
            "FlowReservationResponse.(energyAvailable,powerAvailable)",
            "DERControl.DERControlBase.(opModFixedW,opModVoltVar)",
            "EndDeviceControl.(drProgramMandatory,loadShiftForward)",
        ],
        "withheld_fields": [
            "Sub-interval compressor/element switching timestamps",
            "Local thermal safety comfort override state",
            "Battery DC bus voltage & cell efficiency (eta_c, eta_d)",
            "PV DC MPPT operating point & active curtailment split",
            "Inverter apparent-power reactive saturation margin",
        ],
    },
    "Verify": {
        "sep_resources": [
            "MirrorMeterReading",
            "Reading",
            "ReadingType",
            "Response",
        ],
        "exposed_fields": [
            "MirrorMeterReading.mRID",
            "Reading.(value,timePeriod)",
            "ReadingType.(flowDirection,uom,powerOfTenMultiplier)",
            "Response.(subject,status,createdDateTime)",
        ],
        "withheld_fields": [
            "High-frequency (kHz / 1-Hz) NILM current & voltage waveform",
            "Disaggregated behind-the-meter appliance plug loads",
            "Post-DR thermal rebound internal temperature trajectory",
            "Internal battery SoC trajectory after efficiency losses",
            "Hot-water draw disturbance events (Q_draw)",
        ],
    },
    "Settlement": {
        "sep_resources": [
            "TariffProfile",
            "ConsumptionTariffInterval",
            "CustomerAccount",
            "BillingPeriod",
            "BillingReadingSet",
            "AccountBalance",
        ],
        "exposed_fields": [
            "ConsumptionTariffInterval.price",
            "BillingPeriod.(billToDate,interval)",
            "BillingReading.value",
            "AccountBalance.availableCredit.(value,multiplier)",
        ],
        "withheld_fields": [
            "External banking & payment instrument credentials",
            "Private retail supply contract outside ESI service tariff",
            "Household income & socioeconomic demographic attributes",
            "Customer private discomfort / reserve valuation function",
        ],
    },
}


def _escape_latex(text: str) -> str:
    replacements = [
        ("\\", r"\textbackslash{}"),
        ("&", r"\&"),
        ("%", r"\%"),
        ("$", r"\$"),
        ("#", r"\#"),
        ("_", r"\_"),
        ("{", r"\{"),
        ("}", r"\}"),
        ("~", r"\textasciitilde{}"),
        ("^", r"\textasciicircum{}"),
    ]
    out = text
    for src, dst in replacements:
        out = out.replace(src, dst)
    return out


def _quantize(val: float, step: float) -> int:
    if not math.isfinite(step) or step <= 0 or not math.isfinite(val):
        raise ValueError("Quantization needs finite data and positive finite bins")
    return int(round(val / step))


def _compute_equivalence_metrics(
    signatures_by_der: Dict[str, Tuple[Any, ...]],
    energy_by_der: Dict[str, float],
) -> Dict[str, Any]:
    """Compute k-anonymity, Shannon entropy, crowd-blending score, and outlier DERs."""
    n_ders = len(signatures_by_der)
    if n_ders == 0:
        return {
            "der_count": 0,
            "equivalence_class_count": 0,
            "k_min": 0,
            "k_median": 0.0,
            "k_mean": 0.0,
            "k_max": 0,
            "shannon_entropy_bits": 0.0,
            "within_class_anonymity_bits": 0.0,
            "crowd_blending_score": 0.0,
            "class_sizes": [],
            "classes": [],
            "outlier_ders": [],
            "singleton_outlier_count": 0,
        }

    grouped: Dict[Tuple[Any, ...], List[str]] = defaultdict(list)
    for der_id in sorted(signatures_by_der.keys()):
        grouped[signatures_by_der[der_id]].append(der_id)

    sorted_groups = sorted(
        grouped.items(), key=lambda kv: (-len(kv[1]), kv[1][0])
    )
    sizes = [len(members) for _, members in sorted_groups]
    sizes_asc = sorted(sizes)

    # Shannon entropy of equivalence-class distribution: H = -sum (|C|/N) log2(|C|/N)
    # Lower H = fewer distinguishable classes (better crowd blending).
    class_entropy = 0.0
    # Expected within-class anonymity entropy: sum (|C|/N) log2(|C|)
    # Higher = larger average anonymity set per DER.
    within_anonymity = 0.0
    for sz in sizes:
        p = sz / float(n_ders)
        if p > 0:
            class_entropy -= p * math.log2(p)
        if sz > 1:
            within_anonymity += p * math.log2(sz)

    num_classes = len(sizes)
    if n_ders <= 1:
        blending_score = 0.0
    else:
        blending_score = max(0.0, min(1.0, (n_ders - num_classes) / float(n_ders - 1)))

    # Statistical energy z-score outlier check (> 2 sigma when fleet variance > 0).
    energies = [energy_by_der.get(d, 0.0) for d in sorted(signatures_by_der.keys())]
    mean_e = statistics.mean(energies) if energies else 0.0
    stdev_e = statistics.pstdev(energies) if len(energies) > 1 else 0.0

    singleton_ids = {
        members[0] for _, members in sorted_groups if len(members) == 1
    }
    outliers: List[Dict[str, Any]] = []
    for der_id in sorted(signatures_by_der.keys()):
        reasons: List[str] = []
        if der_id in singleton_ids and n_ders > 1:
            reasons.append("singleton_equivalence_class (k=1)")
        e_val = energy_by_der.get(der_id, 0.0)
        if stdev_e > 1e-6 and abs(e_val - mean_e) > 2.0 * stdev_e:
            z_val = (e_val - mean_e) / stdev_e
            reasons.append(f"energy_zscore={z_val:.2f}")
        if reasons:
            outliers.append(
                {
                    "der_id": der_id,
                    "verified_kwh": round(e_val, 6),
                    "reasons": reasons,
                }
            )

    classes_meta = [
        {
            "class_id": idx + 1,
            "size": len(members),
            "der_ids": members,
            "envelope_preview": str(sig[:3]),
        }
        for idx, (sig, members) in enumerate(sorted_groups)
    ]

    return {
        "der_count": n_ders,
        "equivalence_class_count": num_classes,
        "k_min": int(sizes_asc[0]),
        "k_median": round(float(statistics.median(sizes_asc)), 3),
        "k_mean": round(float(statistics.mean(sizes_asc)), 3),
        "k_max": int(sizes_asc[-1]),
        "shannon_entropy_bits": class_entropy,
        "within_class_anonymity_bits": within_anonymity,
        "crowd_blending_score": round(blending_score, 4),
        "class_sizes": sizes,
        "classes": classes_meta,
        "outlier_ders": outliers,
        "singleton_outlier_count": len(singleton_ids) if n_ders > 1 else 0,
    }


def _find_summary_json(run_dir, baseline=False):
    candidates = glob.glob(os.path.join(run_dir, "*_summary.json"))
    if not candidates:
        raise FileNotFoundError(f"No *_summary.json found in {run_dir}")
    if baseline:
        selected = []
        for path in candidates:
            with open(path, encoding="utf-8") as stream:
                if json.load(stream).get("scenario") == "baseline":
                    selected.append(path)
        candidates = selected
    if len(candidates) != 1:
        raise ValueError(f"Expected one unambiguous {'baseline ' if baseline else ''}summary in {run_dir}")
    return candidates[0]


def _trace_steps(summary, root, records):
    """Read a single interval at a time, including legacy embedded traces."""
    steps = summary["steps"]
    partitions = summary.get("trace_partitions")
    if partitions is not None:
        if len(partitions) != steps:
            raise ValueError("Incomplete trace manifest")
        for i, part in enumerate(partitions):
            with open(os.path.join(root, part), encoding="utf-8") as stream:
                if json.loads(next(stream, "{}")).get("step") != i:
                    raise ValueError("Trace partition out of order")
                yield ((item["der_id"], item) for item in map(json.loads, stream))
        return
    traces = summary.get("der_state_trace", {})
    if traces:
        if traces.keys() != records.keys() or any(len(items) != steps for items in traces.values()):
            raise ValueError("Incomplete inline trace cohort")
        for i in range(steps):
            yield ((key, values[i]) for key, values in traces.items())
        return
    # Aggregate-only legacy data cannot support trajectory comparisons.
    hours = steps * summary["step_seconds"] / 3600
    yield ((key, dict(raw_physical_kw=row["verified_kwh"] / hours,
                      actual_kw=row["verified_kwh"] / hours,
                      esi_bid_kw=row["scheduled_kwh"] / hours))
           for key, row in records.items())


_FACTORS = (0.5, 1.0, 2.0)
_IDENTIFIERS = ("lfdi", "sfdi", "mrid", "mRID", "mup_id", "bus")


def _identifiers(record):
    return tuple((key, str(record[key])) for key in _IDENTIFIERS if record.get(key) not in (None, ""))


def _compact(metrics):
    return {k: v for k, v in metrics.items() if k not in ("classes", "outlier_ders", "class_sizes")}


class _Signatures:
    """Fixed-memory digests of ordered, delimited (power, duration, energy) bins."""

    def __init__(self, identifiers, bins, seconds):
        self.identifiers = identifiers
        self.energy = {key: [0.0, 0.0] for key in identifiers}
        self.hours = seconds / 3600
        self.streams = []
        p, t, e = bins
        self.time_bin = t
        for factor in _FACTORS:
            self.streams.append((p * factor, _quantize(seconds, t * factor), e * factor,
                                 {key: (hashlib.sha256(), hashlib.sha256()) for key in identifiers}))

    def update(self, key, raw, bid, actual):
        raw_e, verified_e = raw * self.hours, actual * self.hours
        self.energy[key][0] += raw_e
        self.energy[key][1] += verified_e
        for p, duration, e, digests in self.streams:
            a, b = digests[key]
            a.update(f"{_quantize(raw, p)},{duration},{_quantize(raw_e, e)};".encode())
            b.update(f"{_quantize(bid, p)},{duration},{_quantize(verified_e, e)};".encode())

    def report(self):
        raw_e = {key: pair[0] for key, pair in self.energy.items()}
        esi_e = {key: pair[1] for key, pair in self.energy.items()}
        sweep = []
        for factor, (p, _, e, streams) in zip(_FACTORS, self.streams):
            raw = {k: (v[0].hexdigest(),) for k, v in streams.items()}
            esi = {k: (v[1].hexdigest(),) for k, v in streams.items()}
            raw_metrics = _compute_equivalence_metrics(raw, raw_e)
            esi_metrics = _compute_equivalence_metrics(esi, esi_e)
            sweep.append(dict(scale=factor, power_kw=p, duration_s=self.time_bin * factor, energy_kwh=e,
                              raw=_compact(raw_metrics), esi=_compact(esi_metrics)))
            if factor == 1:
                # No synthetic DER ID is included even in the identifier-aware view.
                linked = {k: (esi[k], self.identifiers[k]) for k in esi}
                result = dict(raw=raw_metrics, esi=esi_metrics,
                              identifier_aware=_compact(_compute_equivalence_metrics(linked, esi_e)))
        result["sensitivity"] = sweep
        return result


def _analyze_profiles(summary, root, bins):
    seconds = summary["step_seconds"]
    steps = summary["steps"]
    if any(type(x) is not int or x <= 0 for x in (steps, seconds)):
        raise ValueError("Expected positive integer steps and step_seconds")
    records = {row["der_id"]: row for row in summary["der_records"]}
    if len(records) != len(summary["der_records"]) or len(records) != summary.get("der_count", len(records)):
        raise ValueError("Duplicate or missing DER in cohort")
    detailed = "trace_partitions" in summary or bool(summary.get("der_state_trace"))
    period = seconds if detailed else seconds * steps
    ids = {key: _identifiers(rec) for key, rec in records.items()}
    device = _Signatures(ids, bins, period)
    houses = defaultdict(list)
    if all(rec.get("house_id") for rec in records.values()):
        for key, rec in records.items():
            houses[rec["house_id"]].append(key)
    household = _Signatures({h: tuple(sorted(ids[k] for k in members))
                             for h, members in houses.items()}, bins, period)
    start = summary.get("start_epoch")
    for index, rows in enumerate(_trace_steps(summary, root, records)):
        sample = {}
        for key, item in rows:
            if key not in records or key in sample or item.get("step", index) != index:
                raise ValueError("Trace membership or step mismatch")
            epoch = item.get("epoch")
            if "trace_partitions" in summary and epoch is None:
                raise ValueError("Missing timestamp in trace partition")
            if epoch is not None:
                if start is None:
                    start = epoch - index * seconds
                if epoch != start + index * seconds:
                    raise ValueError("Trace timestamp mismatch")
            actual = float(item["actual_kw"])
            raw = float(item.get("physical_kw", item.get("raw_physical_kw", actual)))
            bid = float(item["esi_bid_kw"] if "esi_bid_kw" in item else item["scheduled_kw"])
            sample[key] = raw, bid, actual
            device.update(key, raw, bid, actual)
        if len(sample) != len(records):
            raise ValueError("Missing DER in trace interval")
        for house, members in houses.items():
            household.update(house, *(math.fsum(sample[k][i] for k in members) for i in range(3)))
    cohort = {k: (v.get("house_id"), v.get("lfdi"), v.get("sfdi"), v.get("bus"), v.get("der_type"))
              for k, v in records.items()}
    alignment = (cohort, summary.get("feeder"), start, steps * seconds, detailed)
    household_report = household.report() if houses else None
    if household_report:
        for row in [household_report, *household_report["sensitivity"]]:
            for name in ("raw", "esi", "identifier_aware"):
                if name in row:
                    row[name]["household_count"] = row[name].pop("der_count")
    return device.report(), household_report, alignment


def _exposure(traffic):
    """Schema inventory is static. Endpoint hits never imply optional field presence."""
    rows = []
    exposed = withheld = 0
    for phase in ESI_PHASES:
        schema = SEP2_PHASE_EXPOSURE_MAP[phase]
        stats = traffic.get("by_phase", {}).get(phase, {})
        endpoints = stats.get("endpoints") or {}
        count = stats.get("requests", stats.get("count", 0))
        a, b = len(schema["exposed_fields"]), len(schema["withheld_fields"])
        if count > 0:
            exposed += a
            withheld += b
        rows.append(dict(
            phase=phase, **schema, active=count > 0, request_count=count,
            endpoint_count=stats.get("unique_endpoints", len(endpoints) if endpoints or not count else None),
            endpoints_hit=sorted(k for k, n in endpoints.items() if n),
            req_bytes=stats.get("req_bytes"), resp_bytes=stats.get("resp_bytes"),
            total_bytes=stats.get("total_bytes"), p50_ms=stats.get("p50_ms"), p95_ms=stats.get("p95_ms"),
            measured_payload_fields=stats.get("payload_field_counts") if count else None,
            exposed_field_count=a, withheld_field_count=b,
            exposed_vs_withheld_ratio=a / (a+b) if count else None,
            withheld_protection_ratio=b / (a+b) if count else None,
        ))
    denom = exposed + withheld
    totals = dict(
        unique_endpoints=traffic.get("unique_endpoints"), total_requests=traffic.get("total_requests"),
        total_bytes=traffic.get("total_bytes"), overall_p50_ms=traffic.get("p50_ms"),
        overall_p95_ms=traffic.get("p95_ms"), total_exposed_fields=exposed, total_withheld_fields=withheld,
        overall_exposure_ratio=exposed / denom if denom else None,
        overall_withheld_ratio=withheld / denom if denom else None,
    )
    return rows, totals


def render_privacy_latex_table(report: Dict[str, Any]) -> str:
    """Render a booktabs LaTeX table summarizing 5-phase ESI exposure and k-anonymity."""
    scenario = _escape_latex(str(report.get("scenario", "")))
    feeder = _escape_latex(str(report.get("feeder", "")))
    lines = [
        "% Auto-generated by scripts/analyze_privacy.py",
        r"\begin{table}[htbp]",
        r"\centering",
        (
            r"\caption{IEEE 2030.5 Five-Phase ESI Exposure \& Crowd-Blending Privacy Summary "
            f"({feeder}, Scenario: \\texttt{{{scenario}}})}}"
        ),
        r"\label{tab:esi_privacy_summary}",
        r"\small",
        r"\begin{tabular}{lrrrrrr}",
        r"\toprule",
        r"ESI Phase & Endpoints & Requests & Body Bytes & p95 (ms) & Catalog E / W & Catalog W \% \\",
        r"\midrule",
    ]

    def display(value, spec=""):
        return "--" if value is None else format(value, spec)

    def percentage(value):
        return "--" if value is None else f"{value * 100:.1f}"

    for row in report["phase_exposure"]:
        ph = _escape_latex(row["phase"])
        ep = display(row["endpoint_count"])
        rq = int(row["request_count"])
        by = display(row["total_bytes"], ",")
        p95 = display(row["p95_ms"], ".2f")
        exp_c = int(row["exposed_field_count"])
        wth_c = int(row["withheld_field_count"])
        wth_pct = percentage(row["withheld_protection_ratio"])
        lines.append(
            f"{ph} & {ep} & {rq} & {by} & {p95} & {exp_c} / {wth_c} & {wth_pct}\\% \\\\"
        )

    tot = report["totals"]
    raw_m = report["raw_physical_distinguishability"]
    esi_m = report["esi_crowd_blending"]
    comp = report["raw_vs_esi_comparison"]

    lines.extend(
        [
            r"\midrule",
            (
                f"\\textbf{{Total / Fleet}} & {display(tot['unique_endpoints'])} & "
                f"{display(tot['total_requests'])} & {display(tot['total_bytes'], ',')} & "
                f"{display(tot['overall_p95_ms'], '.2f')} & "
                f"{tot['total_exposed_fields']} / {tot['total_withheld_fields']} & "
                f"{percentage(tot['overall_withheld_ratio'])}\\% \\\\"
            ),
            r"\midrule",
            (
                r"\multicolumn{7}{l}{\textbf{Distinguishability Contrast (Matched Raw and ESI Bins, Payload Only)}} \\"
            ),
            (
                f"\\multicolumn{{7}}{{l}}{{Raw Behind-the-Meter Trace: "
                f"$|C|={raw_m['equivalence_class_count']}$, "
                f"$k_{{\\min}}={raw_m['k_min']}$, "
                f"$k_{{\\mathrm{{med}}}}={raw_m['k_median']:.1f}$, "
                f"$H={raw_m['shannon_entropy_bits']:.2f}$ bits, "
                f"Outliers $={len(raw_m['outlier_ders'])}$}} \\\\"
            ),
            (
                f"\\multicolumn{{7}}{{l}}{{IEEE 2030.5 ESI Boundary: "
                f"$|C|={esi_m['equivalence_class_count']}$, "
                f"$k_{{\\min}}={esi_m['k_min']}$, "
                f"$k_{{\\mathrm{{med}}}}={esi_m['k_median']:.1f}$, "
                f"$H={esi_m['shannon_entropy_bits']:.2f}$ bits, "
                f"Outliers $={len(esi_m['outlier_ders'])}$ "
                f"($\\Delta H = {comp['entropy_reduction_bits']:+.2f}$ bits)}} \\\\"
            ),
            r"\bottomrule",
            r"\end{tabular}",
            r"\end{table}",
            "",
        ]
    )
    return "\n".join(lines)


def analyze_run_dir(
    run_dir: str,
    p_bin_kw: float = 2.0,
    t_bin_s: int = 300,
    e_bin_kwh: float = 0.25,
    baseline_run_dir: Optional[str] = None,
    summary_path: Optional[str] = None,
) -> Dict[str, Any]:
    """Analyze a completed run directory and write privacy_report.json + privacy_table.tex."""
    abs_dir = os.path.abspath(run_dir)
    bins = (p_bin_kw, t_bin_s, e_bin_kwh)
    for value in bins:
        if type(value) not in (int, float) or not math.isfinite(value) or value <= 0:
            raise ValueError("Bin widths must be finite and positive")
    with open(summary_path or _find_summary_json(abs_dir), encoding="utf-8") as stream:
        summary = json.load(stream)
    traffic_path = os.path.join(abs_dir, "traffic_stats.json")
    traffic = {}
    if os.path.exists(traffic_path):
        with open(traffic_path, encoding="utf-8") as stream:
            traffic = json.load(stream)
    # Synthesized estimates are never evidence of endpoint activity.
    source = traffic.get("traffic_source", traffic.get("source", "observed")) if traffic else "unavailable"
    if traffic.get("synthetic") or source in ("synthetic", "synthesized", "fallback"):
        source = "synthetic"
    phase_exposure, totals = _exposure(traffic if source == "observed" else {})
    device, household, alignment = _analyze_profiles(summary, abs_dir, bins)
    raw_metrics, esi_metrics = device["raw"], device["esi"]
    baseline_cross = None
    if baseline_run_dir:
        with open(_find_summary_json(baseline_run_dir, baseline=True), encoding="utf-8") as stream:
            base = json.load(stream)
        base_device, _, base_alignment = _analyze_profiles(base, baseline_run_dir, bins)
        if alignment != base_alignment:
            raise ValueError("Baseline cohort, feeder, time horizon or trace resolution mismatch")
        baseline_cross = dict(base_device["raw"], step_seconds=base["step_seconds"])

    raw_classes = raw_metrics["equivalence_class_count"]
    esi_classes = int(esi_metrics["equivalence_class_count"])
    class_collapse_ratio = round(1.0 - esi_classes / raw_classes, 4) if raw_classes else None

    comparison = {
        "raw_equivalence_classes": int(raw_metrics["equivalence_class_count"]),
        "esi_equivalence_classes": esi_classes,
        "class_collapse_ratio": class_collapse_ratio,
        "raw_k_min": int(raw_metrics["k_min"]),
        "esi_k_min": int(esi_metrics["k_min"]),
        "k_min_gain": int(esi_metrics["k_min"]) - int(raw_metrics["k_min"]),
        "raw_k_median": float(raw_metrics["k_median"]),
        "esi_k_median": float(esi_metrics["k_median"]),
        "k_median_gain": round(
            float(esi_metrics["k_median"]) - float(raw_metrics["k_median"]), 3
        ),
        "raw_entropy_bits": float(raw_metrics["shannon_entropy_bits"]),
        "esi_entropy_bits": float(esi_metrics["shannon_entropy_bits"]),
        "entropy_reduction_bits": round(
            float(raw_metrics["shannon_entropy_bits"])
            - float(esi_metrics["shannon_entropy_bits"]),
            4,
        ),
        "raw_outliers": len(raw_metrics["outlier_ders"]),
        "esi_outliers": len(esi_metrics["outlier_ders"]),
    }
    if baseline_cross is not None:
        comparison["baseline_run_distinguishability"] = baseline_cross

    report: Dict[str, Any] = {
        "run_id": os.path.basename(abs_dir),
        "scenario": summary.get("scenario", ""),
        "feeder": summary.get("feeder", ""),
        "der_count": len(summary["der_records"]),
        "steps": int(summary.get("steps", 0)),
        "step_seconds": summary["step_seconds"],
        "quantization_bins": {
            "delta_p_kw": p_bin_kw,
            "delta_t_s": t_bin_s,
            "delta_e_kwh": e_bin_kwh,
        },
        "totals": totals,
        "traffic_source": source,
        "observed_endpoint_activity": {
            r["phase"]: {"requests": r["request_count"], "endpoints": r["endpoints_hit"]}
            for r in phase_exposure if r["active"]
        },
        "measured_payload_field_counts": {
            r["phase"]: r["measured_payload_fields"] for r in phase_exposure if r["active"]
        },
        "schema_catalog": SEP2_PHASE_EXPOSURE_MAP,
        "methodology": {
            "payload_only": (
                "Ordered nearest-even bins for physical kW, duration and physical kWh versus "
                "offered kW, duration and verified kWh. These are simulator proxies for the envelope. "
                "They omit identifiers, internal state, device type and capacity."
            ),
            "resolution": "interval" if alignment[-1] else "legacy run averages",
            "identifiers": list(_IDENTIFIERS),
            "identifier_aware": "Assumes the observer knows the available persistent identifiers including bus. Household signatures include their sorted multiset.",
            "household": "Sum aligned powers within each explicit house_id before binning. Null if membership is unavailable.",
            "exposure": "Catalog ratios cover active phases only. Endpoint hits do not measure payload fields. Null means unavailable.",
            "entropy": "Class entropy plus expected within-class anonymity equals log2(population).",
        },
        "payload_only": {"der": {"raw": _compact(raw_metrics), "esi": _compact(esi_metrics)},
                         "household": {k: _compact(household[k]) for k in ("raw", "esi")} if household else None},
        "identifier_aware": {"der": device["identifier_aware"],
                             "household": household["identifier_aware"] if household else None},
        "quantization_sensitivity": {"der": device["sensitivity"],
                                     "household": household["sensitivity"] if household else None},
        "phase_exposure": phase_exposure,
        "esi_crowd_blending": esi_metrics,
        "raw_physical_distinguishability": raw_metrics,
        "raw_vs_esi_comparison": comparison,
    }

    report_path = os.path.join(abs_dir, "privacy_report.json")
    with open(report_path, "w", encoding="utf-8") as f:
        json.dump(report, f, indent=2, allow_nan=False)
        f.write("\n")

    tex_path = os.path.join(abs_dir, "privacy_table.tex")
    with open(tex_path, "w", encoding="utf-8") as f:
        f.write(render_privacy_latex_table(report))

    return report


def parse_args(argv: Optional[Sequence[str]] = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Post-process IEEE 2030.5 ESI privacy & k-anonymity analyzer."
    )
    parser.add_argument(
        "--run-dir",
        required=True,
        help="Completed simulation run directory containing *_summary.json",
    )
    parser.add_argument(
        "--baseline-run-dir",
        default=None,
        help="Optional companion baseline run directory for cross-run comparison",
    )
    parser.add_argument(
        "--p-bin-kw",
        type=float,
        default=2.0,
        help="Active power quantization bin width in kW (default: 2.0)",
    )
    parser.add_argument(
        "--t-bin-s",
        type=int,
        default=300,
        help="Duration quantization bin width in seconds (default: 300)",
    )
    parser.add_argument(
        "--e-bin-kwh",
        type=float,
        default=0.25,
        help="Energy quantization bin width in kWh (default: 0.25)",
    )
    return parser.parse_args(argv)


def main(argv: Optional[Sequence[str]] = None) -> int:
    args = parse_args(argv)
    rep = analyze_run_dir(
        run_dir=args.run_dir,
        p_bin_kw=args.p_bin_kw,
        t_bin_s=args.t_bin_s,
        e_bin_kwh=args.e_bin_kwh,
        baseline_run_dir=args.baseline_run_dir,
    )
    esi = rep["esi_crowd_blending"]
    raw = rep["raw_physical_distinguishability"]
    print(
        f"Privacy analysis written to {os.path.abspath(args.run_dir)}: "
        f"ESI k_min={esi['k_min']} k_med={esi['k_median']} classes={esi['equivalence_class_count']} "
        f"(vs raw k_min={raw['k_min']} classes={raw['equivalence_class_count']})"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
