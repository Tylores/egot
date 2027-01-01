#!/usr/bin/env python3
"""Benchmark synthetic interval export and privacy in a fresh Python process.

Run with uv run python scripts/benchmark_privacy.py --ders 10000 --steps 288.
Includes device and voltage JSONL, summary, privacy_report.json and LaTeX I/O.
Excludes network, certificate registration, physics and power flow.
"""

import argparse
import json
from pathlib import Path
import resource
import sys
import tempfile
import time

from analyze_privacy import analyze_run_dir
from egot_sim import TraceWriter


def benchmark(root, count, steps):
    start = time.perf_counter()
    records = [
        dict(der_id=str(i), lfdi=f"{i:040X}", bus=f"bus{i // 2}", house_id=str(i // 2)) for i in range(count)
    ]
    writer = TraceWriter(root, "baseline", steps)
    for step in range(steps):
        samples = {}
        for i, row in enumerate(records):
            p = ((step * i) % 101 - 50) / 10
            samples[row["der_id"]] = dict(
                step=step,
                epoch=step * 300,
                raw_physical_kw=p,
                esi_bid_kw=round(p),
                actual_kw=p,
                measured_kw=p,
                commanded_kw=p,
                voltage_pu=1.0,
                internal_state={"soc": 0.5},
            )
        writer.write(step, samples, {row["bus"]: 1.0 for row in records})
    summary = dict(
        der_records=records,
        der_count=count,
        steps=steps,
        step_seconds=300,
        scenario="baseline",
        **writer.fields(),
    )
    (root / "baseline_summary.json").write_text(json.dumps(summary))
    del samples, records, writer, summary
    exported = time.perf_counter()
    report = analyze_run_dir(root)
    end = time.perf_counter()
    assert report["esi_crowd_blending"]["der_count"] == count
    rss = resource.getrusage(resource.RUSAGE_SELF).ru_maxrss
    return dict(
        ders=count,
        steps=steps,
        export_s=round(exported - start, 3),
        privacy_s=round(end - exported, 3),
        total_s=round(end - start, 3),
        peak_rss_mib=round(rss / (1048576 if sys.platform == "darwin" else 1024), 2),
    )


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--ders", type=int, default=1000)
    parser.add_argument("--steps", type=int, default=288)
    args = parser.parse_args()
    if args.ders <= 0 or args.steps <= 0:
        parser.error("Expected positive --ders and --steps")
    with tempfile.TemporaryDirectory() as directory:
        print(json.dumps(benchmark(Path(directory), args.ders, args.steps)))
