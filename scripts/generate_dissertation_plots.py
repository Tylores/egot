#!/usr/bin/env python3
"""Publication-ready LaTeX figure generator (300-DPI PNG + vector EPS) for EGoT.

Reads completed Baseline and Grid Service run directories produced by
``scripts/egot_sim.py`` (``*_steps.csv``, ``*_summary.json``,
``traffic_stats.json``, and ``privacy_report.json``) and exports four
two-panel academic figures in **both 300-DPI ``.png`` and vector ``.eps``**:

  1. ``voltage_losses_comparison.{png,eps}`` — Min/avg/max bus voltage (pu)
     with ANSI C84.1 [0.95, 1.05] bounds + feeder real power losses (kW).
  2. ``energy_settlement.{png,eps}`` — Scheduled vs. MUP-verified energy
     (kWh / kvarh) + cumulative settled IEEE 2030.5 Bill / PPY credit ($).
  3. ``protocol_overhead.{png,eps}`` — mTLS HTTP p50/p95 latency (ms) and
     wire volume / request counts across the 5 ESI lifecycle phases.
  4. ``privacy_analysis.{png,eps}`` — Fleet k-anonymity & distinguishability
     (raw behind-the-meter physical state vs. ESI capability envelopes) +
     per-phase exposed vs. withheld SEP2 schema attributes.

Supports ``matplotlib`` when installed and includes a built-in dependency-free
dual renderer (2x-supersampled 300-DPI Pillow PNG + Level-2 vector PostScript
EPS) so LaTeX vector figures build cleanly in minimal environments.
"""

from __future__ import annotations

import argparse
import csv
import glob
import json
import math
import os
import sys
from typing import Any, Dict, List, Optional, Sequence, Tuple

_SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if _SCRIPT_DIR not in sys.path:
    sys.path.insert(0, _SCRIPT_DIR)

import analyze_privacy  # noqa: E402

try:
    import matplotlib

    matplotlib.use("Agg")
    import matplotlib.pyplot as plt

    _HAS_MATPLOTLIB = True
except ImportError:
    matplotlib = None  # type: ignore[assignment]
    plt = None  # type: ignore[assignment]
    _HAS_MATPLOTLIB = False

from PIL import Image, ImageDraw, ImageFont  # noqa: E402

ESI_PHASES: Tuple[str, ...] = (
    "Registration",
    "Scheduling",
    "Operation",
    "Verify",
    "Settlement",
)

# Academic publication palette (hex)
COL_NAVY = "#1A365D"
COL_BLUE = "#2B6CB0"
COL_TEAL = "#0D9488"
COL_CRIMSON = "#C53030"
COL_AMBER = "#D97706"
COL_SLATE = "#64748B"
COL_LIGHT_GRID = "#CBD5E1"
COL_BORDER = "#334155"
COL_TEXT = "#0F172A"
COL_BG = "#FFFFFF"

FIGURE_STEMS: Tuple[str, ...] = (
    "voltage_losses_comparison",
    "energy_settlement",
    "protocol_overhead",
    "privacy_analysis",
)


# ---------------------------------------------------------------------------
# Run Artifact Loading
# ---------------------------------------------------------------------------


def _load_steps_csv(run_dir: str) -> List[Dict[str, Any]]:
    candidates = sorted(glob.glob(os.path.join(run_dir, "*_steps.csv")))
    if not candidates:
        return []
    rows: List[Dict[str, Any]] = []
    with open(candidates[0], "r", encoding="utf-8") as f:
        reader = csv.DictReader(f)
        for raw in reader:
            parsed: Dict[str, Any] = {}
            for k, v in raw.items():
                if k in ("iso_time", "scenario", "feeder", "http_status_counts"):
                    parsed[k] = v
                elif k in ("step", "epoch", "scheduled_events", "dr_events", "http_requests", "http_errors"):
                    parsed[k] = int(float(v or 0))
                else:
                    try:
                        parsed[k] = float(v or 0.0)
                    except ValueError:
                        parsed[k] = v
            rows.append(parsed)
    return rows


def load_run_bundle(run_dir: str) -> Dict[str, Any]:
    abs_dir = os.path.abspath(run_dir)
    sum_files = sorted(glob.glob(os.path.join(abs_dir, "*_summary.json")))
    if not sum_files:
        raise FileNotFoundError(f"No *_summary.json found in {abs_dir}")
    with open(sum_files[0], "r", encoding="utf-8") as f:
        summary = json.load(f)

    steps = _load_steps_csv(abs_dir)
    if not steps:
        steps = list(summary.get("step_records", []))

    priv_path = os.path.join(abs_dir, "privacy_report.json")
    if os.path.exists(priv_path):
        with open(priv_path, "r", encoding="utf-8") as f:
            privacy = json.load(f)
    else:
        privacy = analyze_privacy.analyze_run_dir(abs_dir)

    traffic_path = os.path.join(abs_dir, "traffic_stats.json")
    if os.path.exists(traffic_path):
        with open(traffic_path, "r", encoding="utf-8") as f:
            traffic = json.load(f)
    else:
        traffic = {
            "by_phase": {
                row["phase"]: {
                    "phase": row["phase"],
                    "requests": row["request_count"],
                    "total_bytes": row["total_bytes"],
                    "p50_ms": row["p50_ms"],
                    "p95_ms": row["p95_ms"],
                }
                for row in privacy.get("phase_exposure", [])
                if row.get("active", True)
            }
        }

    return {
        "dir": abs_dir,
        "summary": summary,
        "steps": steps,
        "traffic": traffic,
        "privacy": privacy,
    }


# ---------------------------------------------------------------------------
# Dual Vector-EPS + 300-DPI Pillow Canvas Renderer
# ---------------------------------------------------------------------------


def _hex_to_rgb255(hex_color: str) -> Tuple[int, int, int]:
    h = hex_color.lstrip("#")
    return int(h[0:2], 16), int(h[2:4], 16), int(h[4:6], 16)


def _hex_to_rgb01(hex_color: str) -> Tuple[float, float, float]:
    r, g, b = _hex_to_rgb255(hex_color)
    return r / 255.0, g / 255.0, b / 255.0


def _ps_escape(text: str) -> str:
    # Keep PostScript strings strictly ASCII-safe for standard Times fonts.
    ascii_text = (
        text.replace("Δ", "Delta ")
        .replace("≥", ">=")
        .replace("≤", "<=")
        .replace("—", "-")
        .replace("–", "-")
        .replace("·", "|")
    )
    ascii_text = ascii_text.encode("ascii", errors="replace").decode("ascii")
    return (
        ascii_text.replace("\\", "\\\\")
        .replace("(", "\\(")
        .replace(")", "\\)")
    )


def _load_ttf(size_px: int, bold: bool = False) -> ImageFont.FreeTypeFont | ImageFont.ImageFont:
    candidates = (
        [
            "/usr/share/fonts/truetype/dejavu/DejaVuSerif-Bold.ttf",
            "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf",
        ]
        if bold
        else [
            "/usr/share/fonts/truetype/dejavu/DejaVuSerif.ttf",
            "/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf",
        ]
    )
    for path in candidates:
        if os.path.exists(path):
            try:
                return ImageFont.truetype(path, size=max(8, size_px))
            except OSError:
                continue
    return ImageFont.load_default()


class DualAcademicCanvas:
    """Simultaneously records vector PostScript (EPS) and 300-DPI supersampled PNG."""

    def __init__(self, width_in: float = 8.0, height_in: float = 5.6, dpi: int = 300) -> None:
        self.width_pt = int(round(width_in * 72.0))
        self.height_pt = int(round(height_in * 72.0))
        self.dpi = dpi
        self.target_w_px = int(round(width_in * dpi))
        self.target_h_px = int(round(height_in * dpi))
        self._ss = 2  # 2x supersampling for crisp anti-aliased lines and typography
        self._scale = (self.target_w_px * self._ss) / float(self.width_pt)

        self._img = Image.new(
            "RGB",
            (self.target_w_px * self._ss, self.target_h_px * self._ss),
            _hex_to_rgb255(COL_BG),
        )
        self._draw = ImageDraw.Draw(self._img)
        self._font_cache: Dict[Tuple[int, bool], Any] = {}

        self._eps: List[str] = [
            "%!PS-Adobe-3.0 EPSF-3.0",
            f"%%BoundingBox: 0 0 {self.width_pt} {self.height_pt}",
            f"%%HiResBoundingBox: 0.0 0.0 {self.width_pt:.1f} {self.height_pt:.1f}",
            "%%Title: EGoT IEEE 2030.5 Dissertation Figure",
            "%%Creator: EGoT generate_dissertation_plots.py",
            "%%LanguageLevel: 2",
            "%%Pages: 1",
            "%%EndComments",
            "save",
            "1 setlinejoin 1 setlinecap",
            f"1 1 1 setrgbcolor 0 0 {self.width_pt} {self.height_pt} rectfill",
        ]

    def _px(self, x_pt: float, y_pt: float) -> Tuple[int, int]:
        return int(round(x_pt * self._scale)), int(round(y_pt * self._scale))

    def _ps_y(self, y_pt: float) -> float:
        return self.height_pt - y_pt

    def _font(self, size_pt: float, bold: bool) -> Any:
        px_size = int(round(size_pt * self._scale))
        key = (px_size, bold)
        if key not in self._font_cache:
            self._font_cache[key] = _load_ttf(px_size, bold=bold)
        return self._font_cache[key]

    def rect(
        self,
        x_pt: float,
        y_pt: float,
        w_pt: float,
        h_pt: float,
        fill: Optional[str] = None,
        stroke: Optional[str] = None,
        line_width_pt: float = 0.8,
    ) -> None:
        x0, y0 = self._px(x_pt, y_pt)
        x1, y1 = self._px(x_pt + w_pt, y_pt + h_pt)
        if x1 < x0:
            x0, x1 = x1, x0
        if y1 < y0:
            y0, y1 = y1, y0
        self._draw.rectangle(
            [x0, y0, x1, y1],
            fill=_hex_to_rgb255(fill) if fill else None,
            outline=_hex_to_rgb255(stroke) if stroke else None,
            width=max(1, int(round(line_width_pt * self._scale))) if stroke else 0,
        )

        ps_x = x_pt
        ps_y = self._ps_y(y_pt + h_pt)
        if fill:
            r, g, b = _hex_to_rgb01(fill)
            self._eps.append(
                f"{r:.4f} {g:.4f} {b:.4f} setrgbcolor {ps_x:.2f} {ps_y:.2f} {w_pt:.2f} {h_pt:.2f} rectfill"
            )
        if stroke:
            r, g, b = _hex_to_rgb01(stroke)
            self._eps.append(
                f"{line_width_pt:.2f} setlinewidth [] 0 setdash "
                f"{r:.4f} {g:.4f} {b:.4f} setrgbcolor {ps_x:.2f} {ps_y:.2f} {w_pt:.2f} {h_pt:.2f} rectstroke"
            )

    def polyline(
        self,
        pts: Sequence[Tuple[float, float]],
        color: str,
        width_pt: float = 1.4,
        dashed: bool = False,
        dotted: bool = False,
    ) -> None:
        if len(pts) < 2:
            return
        rgb = _hex_to_rgb255(color)
        w_px = max(1, int(round(width_pt * self._scale)))

        if not dashed and not dotted:
            px_pts = [self._px(x, y) for x, y in pts]
            self._draw.line(px_pts, fill=rgb, width=w_px)
        else:
            on_pt = 2.0 if dotted else 5.0
            off_pt = 2.5 if dotted else 3.5
            for i in range(len(pts) - 1):
                x0, y0 = pts[i]
                x1, y1 = pts[i + 1]
                seg_len = math.hypot(x1 - x0, y1 - y0)
                if seg_len < 1e-6:
                    continue
                ux, uy = (x1 - x0) / seg_len, (y1 - y0) / seg_len
                pos = 0.0
                while pos < seg_len:
                    end_pos = min(seg_len, pos + on_pt)
                    p_start = self._px(x0 + ux * pos, y0 + uy * pos)
                    p_end = self._px(x0 + ux * end_pos, y0 + uy * end_pos)
                    self._draw.line([p_start, p_end], fill=rgb, width=w_px)
                    pos += on_pt + off_pt

        r, g, b = _hex_to_rgb01(color)
        dash_ps = "[2 2.5] 0" if dotted else ("[5 3.5] 0" if dashed else "[] 0")
        cmds = [
            f"{width_pt:.2f} setlinewidth {dash_ps} setdash {r:.4f} {g:.4f} {b:.4f} setrgbcolor newpath",
            f"{pts[0][0]:.2f} {self._ps_y(pts[0][1]):.2f} moveto",
        ]
        for x, y in pts[1:]:
            cmds.append(f"{x:.2f} {self._ps_y(y):.2f} lineto")
        cmds.append("stroke [] 0 setdash")
        self._eps.append(" ".join(cmds))

    def circle_markers(
        self,
        pts: Sequence[Tuple[float, float]],
        color: str,
        radius_pt: float = 2.0,
    ) -> None:
        rgb = _hex_to_rgb255(color)
        r_px = max(2, int(round(radius_pt * self._scale)))
        r01, g01, b01 = _hex_to_rgb01(color)
        for x, y in pts:
            cx, cy = self._px(x, y)
            self._draw.ellipse([cx - r_px, cy - r_px, cx + r_px, cy + r_px], fill=rgb)
            self._eps.append(
                f"{r01:.4f} {g01:.4f} {b01:.4f} setrgbcolor newpath "
                f"{x:.2f} {self._ps_y(y):.2f} {radius_pt:.2f} 0 360 arc fill"
            )

    def text(
        self,
        x_pt: float,
        y_pt: float,
        content: str,
        size_pt: float = 9.0,
        color: str = COL_TEXT,
        bold: bool = False,
        align: str = "left",
        rotate_deg: float = 0.0,
    ) -> None:
        if not content:
            return
        font = self._font(size_pt, bold)
        rgb = _hex_to_rgb255(color)

        if abs(rotate_deg - 90.0) < 1e-3:
            bbox = self._draw.textbbox((0, 0), content, font=font)
            tw = max(1, bbox[2] - bbox[0])
            th = max(1, bbox[3] - bbox[1])
            txt_img = Image.new("RGBA", (tw + 8, th + 8), (255, 255, 255, 0))
            txt_draw = ImageDraw.Draw(txt_img)
            txt_draw.text((4 - bbox[0], 4 - bbox[1]), content, font=font, fill=(*rgb, 255))
            rot = txt_img.rotate(90, expand=True)
            px_x, px_y = self._px(x_pt, y_pt)
            paste_x = px_x - rot.width // 2
            paste_y = px_y - rot.height // 2
            self._img.paste(rot, (paste_x, paste_y), rot)

            ps_font = "Times-Bold" if bold else "Times-Roman"
            r01, g01, b01 = _hex_to_rgb01(color)
            esc = _ps_escape(content)
            self._eps.append(
                f"gsave /{ps_font} findfont {size_pt:.1f} scalefont setfont "
                f"{r01:.4f} {g01:.4f} {b01:.4f} setrgbcolor "
                f"{x_pt:.2f} {self._ps_y(y_pt):.2f} translate 90 rotate "
                f"({esc}) dup stringwidth pop 2 div neg -{size_pt * 0.32:.2f} moveto show grestore"
            )
            return

        px_x, px_y = self._px(x_pt, y_pt)
        bbox = self._draw.textbbox((0, 0), content, font=font)
        tw = bbox[2] - bbox[0]
        th = bbox[3] - bbox[1]
        if align == "center":
            draw_x = px_x - tw // 2 - bbox[0]
        elif align == "right":
            draw_x = px_x - tw - bbox[0]
        else:
            draw_x = px_x - bbox[0]
        draw_y = px_y - th // 2 - bbox[1]
        self._draw.text((draw_x, draw_y), content, font=font, fill=rgb)

        ps_font = "Times-Bold" if bold else "Times-Roman"
        r01, g01, b01 = _hex_to_rgb01(color)
        esc = _ps_escape(content)
        ps_y = self._ps_y(y_pt) - size_pt * 0.32
        if align == "center":
            align_ps = f"({esc}) dup stringwidth pop 2 div neg {x_pt:.2f} add {ps_y:.2f} moveto show"
        elif align == "right":
            align_ps = f"({esc}) dup stringwidth pop neg {x_pt:.2f} add {ps_y:.2f} moveto show"
        else:
            align_ps = f"{x_pt:.2f} {ps_y:.2f} moveto ({esc}) show"
        self._eps.append(
            f"/{ps_font} findfont {size_pt:.1f} scalefont setfont "
            f"{r01:.4f} {g01:.4f} {b01:.4f} setrgbcolor {align_ps}"
        )

    def save(self, png_path: str, eps_path: str) -> None:
        os.makedirs(os.path.dirname(os.path.abspath(png_path)), exist_ok=True)
        final_img = self._img.resize(
            (self.target_w_px, self.target_h_px),
            resample=Image.Resampling.LANCZOS,
        )
        final_img.save(png_path, format="PNG", dpi=(self.dpi, self.dpi))

        eps_lines = list(self._eps) + ["restore", "showpage", "%%EOF", ""]
        with open(eps_path, "w", encoding="utf-8") as f:
            f.write("\n".join(eps_lines))


# ---------------------------------------------------------------------------
# High-Level Native Chart Primitives (Line Panel & Grouped Bar Panel)
# ---------------------------------------------------------------------------


def _nice_bounds(vals: Sequence[float], pad_frac: float = 0.12) -> Tuple[float, float]:
    clean = [float(v) for v in vals if math.isfinite(float(v))]
    if not clean:
        return 0.0, 1.0
    lo, hi = min(clean), max(clean)
    if abs(hi - lo) < 1e-6:
        span = max(0.1, abs(hi) * 0.2)
        return lo - span, hi + span
    pad = (hi - lo) * pad_frac
    return lo - pad, hi + pad


def _draw_line_panel(
    canvas: DualAcademicCanvas,
    box: Tuple[float, float, float, float],
    title: str,
    x_label: str,
    y_label: str,
    x_labels: Sequence[str],
    series: Sequence[Dict[str, Any]],
    y_range: Optional[Tuple[float, float]] = None,
    ref_lines: Sequence[Dict[str, Any]] = (),
    y_fmt: str = "{:.2f}",
) -> None:
    bx, by, bw, bh = box
    canvas.text(bx + bw / 2.0, by - 11.0, title, size_pt=10.5, bold=True, align="center")
    canvas.text(bx - 42.0, by + bh / 2.0, y_label, size_pt=9.0, align="center", rotate_deg=90.0)
    if x_label:
        canvas.text(bx + bw / 2.0, by + bh + 25.0, x_label, size_pt=9.0, align="center")

    all_vals: List[float] = []
    for s in series:
        all_vals.extend(float(v) for v in s.get("values", []))
    for rl in ref_lines:
        all_vals.append(float(rl["value"]))
    y_min, y_max = y_range if y_range is not None else _nice_bounds(all_vals)

    def map_y(val: float) -> float:
        t = (val - y_min) / max(1e-9, y_max - y_min)
        t = max(0.0, min(1.0, t))
        return by + bh - t * bh

    n_pts = max(1, max((len(s.get("values", [])) for s in series), default=len(x_labels)))

    def map_x(idx: int) -> float:
        if n_pts <= 1:
            return bx + bw / 2.0
        return bx + (idx / float(n_pts - 1)) * bw

    # Background + horizontal grid
    canvas.rect(bx, by, bw, bh, fill="#FFFFFF", stroke=COL_BORDER, line_width_pt=0.9)
    n_ticks = 5
    for ti in range(n_ticks + 1):
        val = y_min + (ti / float(n_ticks)) * (y_max - y_min)
        yy = map_y(val)
        if 0 < ti < n_ticks:
            canvas.polyline([(bx, yy), (bx + bw, yy)], color=COL_LIGHT_GRID, width_pt=0.5, dotted=True)
        canvas.polyline([(bx - 3.0, yy), (bx, yy)], color=COL_BORDER, width_pt=0.8)
        canvas.text(bx - 6.0, yy, y_fmt.format(val), size_pt=8.0, color=COL_SLATE, align="right")

    # X ticks
    max_x_ticks = min(len(x_labels), 8)
    if max_x_ticks > 0:
        stride = max(1, int(math.ceil(len(x_labels) / float(max_x_ticks))))
        for idx in range(0, len(x_labels), stride):
            xx = map_x(idx)
            canvas.polyline([(xx, by + bh), (xx, by + bh + 3.0)], color=COL_BORDER, width_pt=0.8)
            canvas.text(xx, by + bh + 11.0, str(x_labels[idx]), size_pt=8.0, color=COL_SLATE, align="center")

    # Reference threshold lines
    for rl in ref_lines:
        yy = map_y(float(rl["value"]))
        canvas.polyline(
            [(bx, yy), (bx + bw, yy)],
            color=str(rl.get("color", COL_CRIMSON)),
            width_pt=1.0,
            dotted=True,
        )
        if rl.get("label"):
            canvas.text(
                bx + bw - 4.0,
                yy - 6.0,
                str(rl["label"]),
                size_pt=7.5,
                color=str(rl.get("color", COL_CRIMSON)),
                align="right",
            )

    # Data series
    for s in series:
        vals = [float(v) for v in s.get("values", [])]
        if not vals:
            continue
        pts = [(map_x(i), map_y(v)) for i, v in enumerate(vals)]
        col = str(s.get("color", COL_NAVY))
        if len(pts) >= 2:
            canvas.polyline(
                pts,
                color=col,
                width_pt=float(s.get("width", 1.6)),
                dashed=bool(s.get("dashed", False)),
            )
        if len(pts) <= 24:
            canvas.circle_markers(pts, color=col, radius_pt=1.9)

    # Compact inline top legend
    leg_x = bx + 8.0
    leg_y = by + 10.0
    for s in series:
        label = str(s.get("label", ""))
        col = str(s.get("color", COL_NAVY))
        canvas.polyline(
            [(leg_x, leg_y), (leg_x + 14.0, leg_y)],
            color=col,
            width_pt=1.8,
            dashed=bool(s.get("dashed", False)),
        )
        canvas.text(leg_x + 18.0, leg_y, label, size_pt=7.8, color=COL_TEXT, align="left")
        leg_x += 24.0 + len(label) * 4.3


def _draw_bar_panel(
    canvas: DualAcademicCanvas,
    box: Tuple[float, float, float, float],
    title: str,
    y_label: str,
    categories: Sequence[str],
    groups: Sequence[Dict[str, Any]],
    y_fmt: str = "{:.1f}",
) -> None:
    bx, by, bw, bh = box
    canvas.text(bx + bw / 2.0, by - 11.0, title, size_pt=10.5, bold=True, align="center")
    canvas.text(bx - 42.0, by + bh / 2.0, y_label, size_pt=9.0, align="center", rotate_deg=90.0)

    max_val = 0.0
    for g in groups:
        for v in g.get("values", []):
            max_val = max(max_val, float(v))
    y_min = 0.0
    y_max = max(1.0, max_val * 1.22)

    def map_y(val: float) -> float:
        t = max(0.0, min(1.0, (val - y_min) / max(1e-9, y_max - y_min)))
        return by + bh - t * bh

    canvas.rect(bx, by, bw, bh, fill="#FFFFFF", stroke=COL_BORDER, line_width_pt=0.9)
    n_ticks = 4
    for ti in range(n_ticks + 1):
        val = y_min + (ti / float(n_ticks)) * (y_max - y_min)
        yy = map_y(val)
        if 0 < ti < n_ticks:
            canvas.polyline([(bx, yy), (bx + bw, yy)], color=COL_LIGHT_GRID, width_pt=0.5, dotted=True)
        canvas.polyline([(bx - 3.0, yy), (bx, yy)], color=COL_BORDER, width_pt=0.8)
        canvas.text(bx - 6.0, yy, y_fmt.format(val), size_pt=8.0, color=COL_SLATE, align="right")

    n_cat = max(1, len(categories))
    n_grp = max(1, len(groups))
    slot_w = bw / float(n_cat)
    cluster_w = slot_w * 0.68
    bar_w = cluster_w / float(n_grp)

    for ci, cat in enumerate(categories):
        cx = bx + (ci + 0.5) * slot_w
        start_x = cx - cluster_w / 2.0
        for gi, g in enumerate(groups):
            vals = g.get("values", [])
            val = float(vals[ci]) if ci < len(vals) else 0.0
            x0 = start_x + gi * bar_w + 1.0
            y_top = map_y(val)
            h_bar = max(0.5, (by + bh) - y_top)
            canvas.rect(
                x0,
                y_top,
                max(2.0, bar_w - 2.0),
                h_bar,
                fill=str(g.get("color", COL_NAVY)),
                stroke=COL_BORDER,
                line_width_pt=0.4,
            )
        canvas.text(cx, by + bh + 11.0, cat, size_pt=8.0, color=COL_TEXT, align="center")

    leg_x = bx + 8.0
    leg_y = by + 10.0
    for g in groups:
        label = str(g.get("label", ""))
        col = str(g.get("color", COL_NAVY))
        canvas.rect(leg_x, leg_y - 3.5, 9.0, 7.0, fill=col, stroke=COL_BORDER, line_width_pt=0.4)
        canvas.text(leg_x + 13.0, leg_y, label, size_pt=7.8, color=COL_TEXT, align="left")
        leg_x += 22.0 + len(label) * 4.4


# ---------------------------------------------------------------------------
# Figure Builders (Native Dual PNG/EPS + Optional Matplotlib Backend)
# ---------------------------------------------------------------------------


def _save_mpl(fig: Any, png_path: str, eps_path: str) -> None:
    os.makedirs(os.path.dirname(os.path.abspath(png_path)), exist_ok=True)
    fig.savefig(png_path, format="png", dpi=300, bbox_inches="tight")
    fig.savefig(eps_path, format="eps", bbox_inches="tight")
    plt.close(fig)


def _step_labels(steps: Sequence[Dict[str, Any]], step_seconds: int) -> List[str]:
    out: List[str] = []
    for idx, row in enumerate(steps):
        st = int(row.get("step", idx))
        mins = (st * step_seconds) / 60.0
        if step_seconds >= 3600:
            out.append(f"{mins / 60.0:.0f}h")
        else:
            out.append(f"{mins:.0f}m")
    return out or ["0m"]


def _generate_native_all(
    base: Dict[str, Any],
    svc: Dict[str, Any],
    out_dir: str,
) -> Dict[str, Dict[str, str]]:
    b_steps = base["steps"]
    s_steps = svc["steps"]
    step_sec = int(svc["summary"].get("step_seconds", 300))
    svc_name = str(svc["summary"].get("scenario", "service")).upper()
    feeder = str(svc["summary"].get("feeder", "Feeder"))
    n_aligned = min(len(b_steps), len(s_steps)) if b_steps and s_steps else len(s_steps)
    b_al = b_steps[:n_aligned] if b_steps else s_steps[:n_aligned]
    s_al = s_steps[:n_aligned]
    x_lbls = _step_labels(s_al, step_sec)

    outputs: Dict[str, Dict[str, str]] = {}

    # ── Figure 1: Voltage & Losses Comparison ──
    c1 = DualAcademicCanvas()
    c1.text(
        c1.width_pt / 2.0,
        14.0,
        f"Baseline vs. {svc_name} Grid Service Impact ({feeder})",
        size_pt=12.0,
        bold=True,
        align="center",
    )
    v_vals = (
        [float(r.get("bus_min_pu", 1.0)) for r in b_al + s_al]
        + [float(r.get("bus_max_pu", 1.0)) for r in b_al + s_al]
        + [0.945, 1.055]
    )
    _draw_line_panel(
        c1,
        box=(62.0, 38.0, 492.0, 142.0),
        title="(a) Feeder Bus Voltage Envelope vs. ANSI C84.1 Bounds",
        x_label="",
        y_label="Voltage (pu)",
        x_labels=x_lbls,
        y_range=(min(v_vals) - 0.008, max(v_vals) + 0.012),
        ref_lines=[
            {"value": 0.95, "color": COL_AMBER, "label": "0.95 pu"},
            {"value": 1.05, "color": COL_CRIMSON, "label": "1.05 pu"},
        ],
        series=[
            {
                "label": "Baseline Min pu",
                "color": COL_CRIMSON,
                "dashed": True,
                "values": [float(r.get("bus_min_pu", 1.0)) for r in b_al],
            },
            {
                "label": f"{svc_name} Min pu",
                "color": COL_NAVY,
                "values": [float(r.get("bus_min_pu", 1.0)) for r in s_al],
            },
            {
                "label": "Baseline Max pu",
                "color": COL_SLATE,
                "dashed": True,
                "values": [float(r.get("bus_max_pu", 1.0)) for r in b_al],
            },
            {
                "label": f"{svc_name} Max pu",
                "color": COL_TEAL,
                "values": [float(r.get("bus_max_pu", 1.0)) for r in s_al],
            },
        ],
        y_fmt="{:.3f}",
    )
    _draw_line_panel(
        c1,
        box=(62.0, 218.0, 492.0, 142.0),
        title="(b) Feeder Real Power Losses Comparison",
        x_label="Simulated Horizon",
        y_label="Losses (kW)",
        x_labels=x_lbls,
        series=[
            {
                "label": "Baseline Losses (kW)",
                "color": COL_CRIMSON,
                "dashed": True,
                "values": [float(r.get("losses_kw", 0.0)) for r in b_al],
            },
            {
                "label": f"{svc_name} Coordinated Losses (kW)",
                "color": COL_NAVY,
                "values": [float(r.get("losses_kw", 0.0)) for r in s_al],
            },
        ],
        y_fmt="{:.2f}",
    )
    p1_png = os.path.join(out_dir, "voltage_losses_comparison.png")
    p1_eps = os.path.join(out_dir, "voltage_losses_comparison.eps")
    c1.save(p1_png, p1_eps)
    outputs["voltage_losses_comparison"] = {"png": p1_png, "eps": p1_eps}

    # ── Figure 2: Energy Verification & Settlement ──
    c2 = DualAcademicCanvas()
    c2.text(
        c2.width_pt / 2.0,
        14.0,
        f"IEEE 2030.5 MUP Energy Verification & On-Protocol Settlement ({svc_name})",
        size_pt=12.0,
        bold=True,
        align="center",
    )
    _draw_line_panel(
        c2,
        box=(62.0, 38.0, 492.0, 142.0),
        title="(a) Scheduled Dispatch vs. MUP-Verified Active & Reactive Energy",
        x_label="",
        y_label="Energy (kWh / kvarh)",
        x_labels=x_lbls,
        series=[
            {
                "label": "Scheduled (kWh)",
                "color": COL_NAVY,
                "dashed": True,
                "values": [float(r.get("scheduled_kwh", 0.0)) for r in s_al],
            },
            {
                "label": "MUP Verified (kWh)",
                "color": COL_TEAL,
                "values": [float(r.get("verified_kwh", 0.0)) for r in s_al],
            },
            {
                "label": "MUP Reactive (kvarh)",
                "color": COL_AMBER,
                "values": [float(r.get("verified_kvarh", 0.0)) for r in s_al],
            },
        ],
        y_fmt="{:.2f}",
    )
    _draw_line_panel(
        c2,
        box=(62.0, 218.0, 492.0, 142.0),
        title="(b) Cumulative Settled IEEE 2030.5 Bill & Prepayment (PPY) Credit",
        x_label="Simulated Horizon",
        y_label="Settled Credit ($)",
        x_labels=x_lbls,
        series=[
            {
                "label": "Bill Period Credit ($)",
                "color": COL_NAVY,
                "values": [float(r.get("cumulative_bill_credit_usd", 0.0)) for r in s_al],
            },
            {
                "label": "PPY AccountBalance ($)",
                "color": COL_TEAL,
                "dashed": True,
                "values": [float(r.get("cumulative_ppy_credit_usd", 0.0)) for r in s_al],
            },
            {
                "label": "Baseline Credit ($)",
                "color": COL_SLATE,
                "dashed": True,
                "values": [float(r.get("cumulative_bill_credit_usd", 0.0)) for r in b_al],
            },
        ],
        y_fmt="{:.3f}",
    )
    p2_png = os.path.join(out_dir, "energy_settlement.png")
    p2_eps = os.path.join(out_dir, "energy_settlement.eps")
    c2.save(p2_png, p2_eps)
    outputs["energy_settlement"] = {"png": p2_png, "eps": p2_eps}

    # ── Figure 3: 5-Phase ESI Protocol Latency & Wire Overhead ──
    s_by_ph = svc["traffic"].get("by_phase", {})
    b_by_ph = base["traffic"].get("by_phase", {})
    c3 = DualAcademicCanvas()
    c3.text(
        c3.width_pt / 2.0,
        14.0,
        f"IEEE 2030.5 mTLS Protocol Latency & Wire Overhead by ESI Phase ({svc_name})",
        size_pt=12.0,
        bold=True,
        align="center",
    )
    _draw_bar_panel(
        c3,
        box=(62.0, 38.0, 492.0, 142.0),
        title="(a) Per-Phase mTLS HTTP Latency Percentiles (p50 vs. p95)",
        y_label="Latency (ms)",
        categories=ESI_PHASES,
        groups=[
            {
                "label": f"{svc_name} p50 (ms)",
                "color": COL_TEAL,
                "values": [float(s_by_ph.get(ph, {}).get("p50_ms", 0.0)) for ph in ESI_PHASES],
            },
            {
                "label": f"{svc_name} p95 (ms)",
                "color": COL_NAVY,
                "values": [float(s_by_ph.get(ph, {}).get("p95_ms", 0.0)) for ph in ESI_PHASES],
            },
        ],
        y_fmt="{:.1f}",
    )
    _draw_bar_panel(
        c3,
        box=(62.0, 218.0, 492.0, 142.0),
        title="(b) Per-Phase Protocol Wire Volume (KB) — Baseline vs. Grid Service",
        y_label="Wire Volume (KB)",
        categories=ESI_PHASES,
        groups=[
            {
                "label": "Baseline Wire (KB)",
                "color": COL_SLATE,
                "values": [
                    float(b_by_ph.get(ph, {}).get("total_bytes", 0.0)) / 1024.0
                    for ph in ESI_PHASES
                ],
            },
            {
                "label": f"{svc_name} Wire (KB)",
                "color": COL_BLUE,
                "values": [
                    float(s_by_ph.get(ph, {}).get("total_bytes", 0.0)) / 1024.0
                    for ph in ESI_PHASES
                ],
            },
        ],
        y_fmt="{:.1f}",
    )
    p3_png = os.path.join(out_dir, "protocol_overhead.png")
    p3_eps = os.path.join(out_dir, "protocol_overhead.eps")
    c3.save(p3_png, p3_eps)
    outputs["protocol_overhead"] = {"png": p3_png, "eps": p3_eps}

    # ── Figure 4: Fleet Privacy, Crowd-Blending & SEP2 Schema Exposure ──
    priv = svc["privacy"]
    esi_cb = priv.get("esi_crowd_blending", {})
    raw_cb = priv.get("raw_physical_distinguishability", {})
    ph_exp = {r["phase"]: r for r in priv.get("phase_exposure", [])}

    c4 = DualAcademicCanvas()
    c4.text(
        c4.width_pt / 2.0,
        14.0,
        f"ESI Boundary Privacy, Crowd-Blending & Schema Exposure ({svc_name})",
        size_pt=12.0,
        bold=True,
        align="center",
    )
    priv_cats = ["Classes |C|", "k-min", "k-median", "Entropy H (bits)", "Outliers"]
    _draw_bar_panel(
        c4,
        box=(62.0, 38.0, 492.0, 142.0),
        title="(a) Raw Physical DER State Trace vs. IEEE 2030.5 ESI Envelope Distinguishability",
        y_label="Count / Bits",
        categories=priv_cats,
        groups=[
            {
                "label": "Raw Behind-the-Meter Physical State",
                "color": COL_CRIMSON,
                "values": [
                    float(raw_cb.get("equivalence_class_count", 0)),
                    float(raw_cb.get("k_min", 0)),
                    float(raw_cb.get("k_median", 0.0)),
                    float(raw_cb.get("shannon_entropy_bits", 0.0)),
                    float(len(raw_cb.get("outlier_ders", []))),
                ],
            },
            {
                "label": "IEEE 2030.5 ESI Capability Envelope",
                "color": COL_TEAL,
                "values": [
                    float(esi_cb.get("equivalence_class_count", 0)),
                    float(esi_cb.get("k_min", 0)),
                    float(esi_cb.get("k_median", 0.0)),
                    float(esi_cb.get("shannon_entropy_bits", 0.0)),
                    float(len(esi_cb.get("outlier_ders", []))),
                ],
            },
        ],
        y_fmt="{:.1f}",
    )
    _draw_bar_panel(
        c4,
        box=(62.0, 218.0, 492.0, 142.0),
        title="(b) Per-Phase SEP2 Exposed Protocol Fields vs. Withheld Local PII / State",
        y_label="Attribute Count",
        categories=ESI_PHASES,
        groups=[
            {
                "label": "Exposed SEP2 Fields",
                "color": COL_AMBER,
                "values": [
                    float(ph_exp.get(ph, {}).get("exposed_field_count", 0))
                    for ph in ESI_PHASES
                ],
            },
            {
                "label": "Withheld Local State / PII",
                "color": COL_NAVY,
                "values": [
                    float(ph_exp.get(ph, {}).get("withheld_field_count", 0))
                    for ph in ESI_PHASES
                ],
            },
        ],
        y_fmt="{:.0f}",
    )
    p4_png = os.path.join(out_dir, "privacy_analysis.png")
    p4_eps = os.path.join(out_dir, "privacy_analysis.eps")
    c4.save(p4_png, p4_eps)
    outputs["privacy_analysis"] = {"png": p4_png, "eps": p4_eps}

    return outputs


def _generate_matplotlib_all(
    base: Dict[str, Any],
    svc: Dict[str, Any],
    out_dir: str,
) -> Dict[str, Dict[str, str]]:
    plt.rcParams.update(
        {
            "font.family": "serif",
            "font.size": 10,
            "axes.labelsize": 10.5,
            "axes.titlesize": 11.5,
            "legend.fontsize": 8.5,
            "figure.dpi": 300,
            "grid.alpha": 0.3,
            "grid.linestyle": "--",
        }
    )
    b_steps = base["steps"]
    s_steps = svc["steps"]
    step_sec = int(svc["summary"].get("step_seconds", 300))
    svc_name = str(svc["summary"].get("scenario", "service")).upper()
    feeder = str(svc["summary"].get("feeder", "Feeder"))
    n_aligned = min(len(b_steps), len(s_steps)) if b_steps and s_steps else len(s_steps)
    b_al = b_steps[:n_aligned] if b_steps else s_steps[:n_aligned]
    s_al = s_steps[:n_aligned]
    xs = [(i * step_sec) / 60.0 for i in range(n_aligned)]
    outputs: Dict[str, Dict[str, str]] = {}

    # 1. Voltage & Losses
    fig, (ax1, ax2) = plt.subplots(2, 1, figsize=(8.0, 5.6), sharex=True)
    ax1.plot(xs, [r.get("bus_min_pu", 1.0) for r in b_al], "--", color=COL_CRIMSON, label="Baseline Min pu")
    ax1.plot(xs, [r.get("bus_min_pu", 1.0) for r in s_al], "-", color=COL_NAVY, linewidth=1.8, label=f"{svc_name} Min pu")
    ax1.plot(xs, [r.get("bus_max_pu", 1.0) for r in b_al], "--", color=COL_SLATE, label="Baseline Max pu")
    ax1.plot(xs, [r.get("bus_max_pu", 1.0) for r in s_al], "-", color=COL_TEAL, linewidth=1.8, label=f"{svc_name} Max pu")
    ax1.axhline(0.95, color=COL_AMBER, linestyle=":", label="ANSI 0.95 pu")
    ax1.axhline(1.05, color=COL_CRIMSON, linestyle=":", label="ANSI 1.05 pu")
    ax1.set_ylabel("Bus Voltage (pu)")
    ax1.set_title(f"(a) Bus Voltage Envelope ({feeder})")
    ax1.grid(True)
    ax1.legend(ncol=3, loc="best")

    ax2.plot(xs, [r.get("losses_kw", 0.0) for r in b_al], "--", color=COL_CRIMSON, label="Baseline Losses")
    ax2.plot(xs, [r.get("losses_kw", 0.0) for r in s_al], "-", color=COL_NAVY, linewidth=1.8, label=f"{svc_name} Losses")
    ax2.set_xlabel("Simulated Time (Minutes)")
    ax2.set_ylabel("Losses (kW)")
    ax2.set_title("(b) Feeder Real Power Losses")
    ax2.grid(True)
    ax2.legend(loc="best")
    fig.tight_layout()
    p1_png = os.path.join(out_dir, "voltage_losses_comparison.png")
    p1_eps = os.path.join(out_dir, "voltage_losses_comparison.eps")
    _save_mpl(fig, p1_png, p1_eps)
    outputs["voltage_losses_comparison"] = {"png": p1_png, "eps": p1_eps}

    # 2. Energy & Settlement
    fig, (ax1, ax2) = plt.subplots(2, 1, figsize=(8.0, 5.6), sharex=True)
    ax1.plot(xs, [r.get("scheduled_kwh", 0.0) for r in s_al], "--", color=COL_NAVY, label="Scheduled (kWh)")
    ax1.plot(xs, [r.get("verified_kwh", 0.0) for r in s_al], "-", color=COL_TEAL, linewidth=1.8, label="MUP Verified (kWh)")
    ax1.plot(xs, [r.get("verified_kvarh", 0.0) for r in s_al], "-", color=COL_AMBER, label="MUP Reactive (kvarh)")
    ax1.set_ylabel("Energy (kWh / kvarh)")
    ax1.set_title("(a) Scheduled vs. MUP-Verified Energy")
    ax1.grid(True)
    ax1.legend(loc="best")

    ax2.plot(xs, [r.get("cumulative_bill_credit_usd", 0.0) for r in s_al], "-", color=COL_NAVY, linewidth=1.8, label="Bill Credit ($)")
    ax2.plot(xs, [r.get("cumulative_ppy_credit_usd", 0.0) for r in s_al], "--", color=COL_TEAL, label="PPY Credit ($)")
    ax2.set_xlabel("Simulated Time (Minutes)")
    ax2.set_ylabel("Credit ($)")
    ax2.set_title("(b) Cumulative IEEE 2030.5 Bill & Prepayment Settlement")
    ax2.grid(True)
    ax2.legend(loc="best")
    fig.tight_layout()
    p2_png = os.path.join(out_dir, "energy_settlement.png")
    p2_eps = os.path.join(out_dir, "energy_settlement.eps")
    _save_mpl(fig, p2_png, p2_eps)
    outputs["energy_settlement"] = {"png": p2_png, "eps": p2_eps}

    # 3. Protocol Overhead
    s_by_ph = svc["traffic"].get("by_phase", {})
    b_by_ph = base["traffic"].get("by_phase", {})
    idx_ph = list(range(len(ESI_PHASES)))
    fig, (ax1, ax2) = plt.subplots(2, 1, figsize=(8.0, 5.6))
    ax1.bar([i - 0.18 for i in idx_ph], [s_by_ph.get(p, {}).get("p50_ms", 0.0) for p in ESI_PHASES], width=0.35, color=COL_TEAL, label="p50 (ms)")
    ax1.bar([i + 0.18 for i in idx_ph], [s_by_ph.get(p, {}).get("p95_ms", 0.0) for p in ESI_PHASES], width=0.35, color=COL_NAVY, label="p95 (ms)")
    ax1.set_xticks(idx_ph, ESI_PHASES)
    ax1.set_ylabel("Latency (ms)")
    ax1.set_title("(a) mTLS HTTP Latency by ESI Lifecycle Phase")
    ax1.grid(True, axis="y")
    ax1.legend()

    ax2.bar([i - 0.18 for i in idx_ph], [b_by_ph.get(p, {}).get("total_bytes", 0.0) / 1024.0 for p in ESI_PHASES], width=0.35, color=COL_SLATE, label="Baseline (KB)")
    ax2.bar([i + 0.18 for i in idx_ph], [s_by_ph.get(p, {}).get("total_bytes", 0.0) / 1024.0 for p in ESI_PHASES], width=0.35, color=COL_BLUE, label=f"{svc_name} (KB)")
    ax2.set_xticks(idx_ph, ESI_PHASES)
    ax2.set_ylabel("Wire Volume (KB)")
    ax2.set_title("(b) Protocol Wire Overhead by ESI Phase")
    ax2.grid(True, axis="y")
    ax2.legend()
    fig.tight_layout()
    p3_png = os.path.join(out_dir, "protocol_overhead.png")
    p3_eps = os.path.join(out_dir, "protocol_overhead.eps")
    _save_mpl(fig, p3_png, p3_eps)
    outputs["protocol_overhead"] = {"png": p3_png, "eps": p3_eps}

    # 4. Privacy Analysis
    priv = svc["privacy"]
    esi_cb = priv.get("esi_crowd_blending", {})
    raw_cb = priv.get("raw_physical_distinguishability", {})
    ph_exp = {r["phase"]: r for r in priv.get("phase_exposure", [])}
    p_cats = ["Classes |C|", "k-min", "k-median", "Entropy H", "Outliers"]
    p_idx = list(range(len(p_cats)))
    fig, (ax1, ax2) = plt.subplots(2, 1, figsize=(8.0, 5.6))
    ax1.bar(
        [i - 0.18 for i in p_idx],
        [
            raw_cb.get("equivalence_class_count", 0),
            raw_cb.get("k_min", 0),
            raw_cb.get("k_median", 0.0),
            raw_cb.get("shannon_entropy_bits", 0.0),
            len(raw_cb.get("outlier_ders", [])),
        ],
        width=0.35,
        color=COL_CRIMSON,
        label="Raw Behind-the-Meter Trace",
    )
    ax1.bar(
        [i + 0.18 for i in p_idx],
        [
            esi_cb.get("equivalence_class_count", 0),
            esi_cb.get("k_min", 0),
            esi_cb.get("k_median", 0.0),
            esi_cb.get("shannon_entropy_bits", 0.0),
            len(esi_cb.get("outlier_ders", [])),
        ],
        width=0.35,
        color=COL_TEAL,
        label="IEEE 2030.5 ESI Boundary",
    )
    ax1.set_xticks(p_idx, p_cats)
    ax1.set_ylabel("Count / Bits")
    ax1.set_title("(a) Fleet Crowd-Blending & k-Anonymity Contrast")
    ax1.grid(True, axis="y")
    ax1.legend()

    ax2.bar([i - 0.18 for i in idx_ph], [ph_exp.get(p, {}).get("exposed_field_count", 0) for p in ESI_PHASES], width=0.35, color=COL_AMBER, label="Exposed SEP2 Fields")
    ax2.bar([i + 0.18 for i in idx_ph], [ph_exp.get(p, {}).get("withheld_field_count", 0) for p in ESI_PHASES], width=0.35, color=COL_NAVY, label="Withheld Local State / PII")
    ax2.set_xticks(idx_ph, ESI_PHASES)
    ax2.set_ylabel("Attribute Count")
    ax2.set_title("(b) Per-Phase SEP2 Schema Exposure vs. Withheld State")
    ax2.grid(True, axis="y")
    ax2.legend()
    fig.tight_layout()
    p4_png = os.path.join(out_dir, "privacy_analysis.png")
    p4_eps = os.path.join(out_dir, "privacy_analysis.eps")
    _save_mpl(fig, p4_png, p4_eps)
    outputs["privacy_analysis"] = {"png": p4_png, "eps": p4_eps}

    return outputs


def generate_all_figures(
    baseline_dir: str,
    service_dir: str,
    out_dir: str,
    renderer: str = "auto",
) -> Dict[str, Dict[str, str]]:
    """Generate all 4 dissertation figure pairs (.png + .eps) into out_dir."""
    os.makedirs(os.path.abspath(out_dir), exist_ok=True)
    base_bundle = load_run_bundle(baseline_dir)
    svc_bundle = load_run_bundle(service_dir)

    mode = renderer.strip().lower()
    if mode == "matplotlib":
        if not _HAS_MATPLOTLIB:
            raise RuntimeError("matplotlib renderer requested, but matplotlib is not installed")
        return _generate_matplotlib_all(base_bundle, svc_bundle, os.path.abspath(out_dir))
    if mode == "auto" and _HAS_MATPLOTLIB:
        return _generate_matplotlib_all(base_bundle, svc_bundle, os.path.abspath(out_dir))
    return _generate_native_all(base_bundle, svc_bundle, os.path.abspath(out_dir))


def parse_args(argv: Optional[Sequence[str]] = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Export 300-DPI PNG and vector EPS dissertation figures from Baseline + Service runs."
    )
    parser.add_argument(
        "--baseline",
        required=True,
        help="Completed Baseline run directory (data/runs/<runA>)",
    )
    parser.add_argument(
        "--service",
        required=True,
        help="Completed Grid Service run directory (data/runs/<runB>)",
    )
    parser.add_argument(
        "--out-dir",
        required=True,
        help="Target directory for exported .png and .eps LaTeX figures",
    )
    parser.add_argument(
        "--renderer",
        choices=("auto", "matplotlib", "native"),
        default="auto",
        help="Plotting backend: auto (matplotlib if available, else native 300-DPI PNG + vector EPS)",
    )
    return parser.parse_args(argv)


def main(argv: Optional[Sequence[str]] = None) -> int:
    args = parse_args(argv)
    outputs = generate_all_figures(
        baseline_dir=args.baseline,
        service_dir=args.service,
        out_dir=args.out_dir,
        renderer=args.renderer,
    )
    for stem, paths in outputs.items():
        print(f"Generated {stem}: {paths['png']} | {paths['eps']}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
