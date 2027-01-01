#!/usr/bin/env python3
"""Generate a feeder-agnostic DER topology JSON from client X.509 certificates or
statistically distribute a residential DER fleet across an OpenDSS / SMART-DS feeder.

Supports two modes:
1. Classic cert-driven mode (default): scans ``ssl/client-*.crt``, computes each DER's
   canonical IEEE 2030.5 §6.3.3 LFDI / 12-digit SFDI, and assigns buses round-robin.
2. House-Centric Statistical Fleet Distributor mode (``--distribute-config`` or ``--dss``
   with ``--preset``): mirrors the Go Workbench ``FleetDistributionConfig`` JSON schema
   so headless CLI / ``uv`` batch runs generate residential fleets with:
   - 6 residential DER categories (PV, BESS, HVAC, EV L2, WH, Smart Appliances)
   - Literature-backed adoption horizons (RECS Baseline, 2030 Mid-Electrification, 2040 High-DER)
   - Uniform Random vs. Clustered Peer-Effect lateral placement (Bollinger & Gillingham 2012)
   - Preferential BESS-with-PV pairing and 100% ``dhw-event-gen`` Option B per-house config
   - ``per_der`` (1 client / DER) mTLS assignment
"""

from __future__ import annotations

import argparse
import base64
from collections import deque
import copy
import glob
import hashlib
import json
import math
import os
import random
import re
import sys
from typing import Any, Dict, List, Optional, Tuple

_SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if _SCRIPT_DIR not in sys.path:
    sys.path.insert(0, _SCRIPT_DIR)


_PEM_CERT_RE = re.compile(
    rb"-----BEGIN CERTIFICATE-----\s*(.*?)\s*-----END CERTIFICATE-----",
    re.DOTALL,
)

ORDERED_DEVICE_KEYS: Tuple[str, ...] = ("pv", "bess", "hvac", "ev", "wh", "appliances")

LITERATURE_DEVICE_DEFAULTS: Dict[str, Dict[str, Any]] = {
    "pv": {
        "penetration_pct": 20.0,
        "rating_mode": "distribution",
        "mean_kw": 7.2,
        "min_kw": 4.0,
        "max_kw": 11.0,
    },
    "bess": {
        "penetration_pct": 10.0,
        "rating_mode": "distribution",
        "mean_kw": 5.0,
        "min_kw": 3.5,
        "max_kw": 7.6,
        "mean_kwh": 13.5,
        "min_kwh": 10.0,
        "max_kwh": 20.0,
    },
    "hvac": {
        "penetration_pct": 80.0,
        "rating_mode": "distribution",
        "mean_kw": 3.5,
        "min_kw": 2.5,
        "max_kw": 5.0,
    },
    "ev": {
        "penetration_pct": 25.0,
        "rating_mode": "distribution",
        "mean_kw": 7.2,
        "min_kw": 3.6,
        "max_kw": 11.5,
    },
    "wh": {
        "penetration_pct": 60.0,
        "rating_mode": "distribution",
        "mean_kw": 4.5,
        "min_kw": 0.55,
        "max_kw": 4.5,
    },
    "appliances": {
        "penetration_pct": 45.0,
        "rating_mode": "distribution",
        "mean_kw": 3.0,
        "min_kw": 1.5,
        "max_kw": 4.5,
    },
}

FLEET_PRESET_PENETRATIONS: Dict[str, Dict[str, float]] = {
    "recs_baseline": {
        "pv": 6.0,
        "bess": 2.0,
        "ev": 5.0,
        "wh": 45.0,
        "hvac": 70.0,
        "appliances": 20.0,
    },
    "mid_2030": {
        "pv": 20.0,
        "bess": 10.0,
        "ev": 25.0,
        "wh": 60.0,
        "hvac": 80.0,
        "appliances": 45.0,
    },
    "high_2040": {
        "pv": 45.0,
        "bess": 30.0,
        "ev": 60.0,
        "wh": 85.0,
        "hvac": 92.0,
        "appliances": 75.0,
    },
}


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


def default_fleet_distribution_config(preset: str = "mid_2030") -> Dict[str, Any]:
    """Return a validated FleetDistributionConfig dict matching internal/webui/distributor.go."""
    p = (preset or "mid_2030").strip().lower()
    if p not in FLEET_PRESET_PENETRATIONS:
        p = "mid_2030"
    devices = copy.deepcopy(LITERATURE_DEVICE_DEFAULTS)
    for k, pct in FLEET_PRESET_PENETRATIONS[p].items():
        devices[k]["penetration_pct"] = float(pct)
    return {
        "preset": p,
        "feeder_dss": "",
        "spatial_mode": "clustered",
        "peer_alpha": 0.70,
        "pair_bess_with_pv": True,
        "enforce_all_dhw": True,
        "mtls_mode": "per_der",
        "seed": 20305,
        "climate_location": "Denver Intl AP, CO",
        "start_day": 180,
        "devices": devices,
    }


def normalize_fleet_distribution_config(raw: Optional[Dict[str, Any]]) -> Dict[str, Any]:
    """Normalize a raw dict (or saved TopologyDoc with a 'distribution' key) to canonical form."""
    if isinstance(raw, dict) and isinstance(raw.get("distribution"), dict):
        raw = raw["distribution"]
    preset = str((raw or {}).get("preset") or "mid_2030").strip().lower()
    cfg = default_fleet_distribution_config(preset if preset in FLEET_PRESET_PENETRATIONS else "mid_2030")
    if not isinstance(raw, dict):
        return cfg

    if raw.get("preset"):
        cfg["preset"] = str(raw["preset"]).strip().lower()
    if raw.get("feeder_dss"):
        cfg["feeder_dss"] = str(raw["feeder_dss"]).strip()
    if raw.get("spatial_mode"):
        sm = str(raw["spatial_mode"]).strip().lower()
        if sm not in ("uniform", "clustered"):
            raise ValueError(f"Invalid spatial_mode {sm!r}")
        cfg["spatial_mode"] = sm
    if "peer_alpha" in raw and raw["peer_alpha"] is not None:
        alpha = float(raw["peer_alpha"])
        if not (0.0 <= alpha <= 1.0):
            raise ValueError(f"peer_alpha must be in [0.0, 1.0], got {alpha}")
        cfg["peer_alpha"] = alpha
    if "pair_bess_with_pv" in raw:
        cfg["pair_bess_with_pv"] = bool(raw["pair_bess_with_pv"])
    cfg["enforce_all_dhw"] = True
    if raw.get("mtls_mode"):
        mm = str(raw["mtls_mode"]).strip().lower()
        if mm != "per_der":
            raise ValueError(f"Invalid mtls_mode {mm!r}")
        cfg["mtls_mode"] = mm
    if raw.get("seed") is not None:
        cfg["seed"] = int(raw["seed"])
    if raw.get("climate_location"):
        cfg["climate_location"] = str(raw["climate_location"]).strip()
    if raw.get("start_day") is not None:
        cfg["start_day"] = int(raw["start_day"])

    raw_devs = raw.get("devices")
    if isinstance(raw_devs, dict):
        for k in ORDERED_DEVICE_KEYS:
            if k not in raw_devs or not isinstance(raw_devs[k], dict):
                continue
            d = copy.deepcopy(cfg["devices"][k])
            src = raw_devs[k]
            if "penetration_pct" in src:
                pct = float(src["penetration_pct"])
                if not (0.0 <= pct <= 100.0):
                    raise ValueError(f"{k}.penetration_pct must be in [0, 100], got {pct}")
                d["penetration_pct"] = pct
            if src.get("rating_mode"):
                rm = str(src["rating_mode"]).strip().lower()
                if rm not in ("average", "distribution"):
                    raise ValueError(f"{k}.rating_mode invalid: {rm!r}")
                d["rating_mode"] = rm
            for fkey in ("mean_kw", "min_kw", "max_kw", "mean_kwh", "min_kwh", "max_kwh"):
                if fkey in src and src[fkey] is not None and float(src[fkey]) > 0:
                    d[fkey] = float(src[fkey])
            if d["min_kw"] > d["max_kw"]:
                d["min_kw"], d["max_kw"] = d["max_kw"], d["min_kw"]
            d["mean_kw"] = max(d["min_kw"], min(d["max_kw"], d["mean_kw"]))
            if k == "bess":
                if d["min_kwh"] > d["max_kwh"]:
                    d["min_kwh"], d["max_kwh"] = d["max_kwh"], d["min_kwh"]
                d["mean_kwh"] = max(d["min_kwh"], min(d["max_kwh"], d["mean_kwh"]))
            cfg["devices"][k] = d
    return cfg


def _sanitize_bus_id(bus: str) -> str:
    return re.sub(r"[^A-Za-z0-9._-]", "_", str(bus or "").strip()) or "bus"


def _resolve_residential_buses(graph: Dict[str, Any]) -> List[Dict[str, Any]]:
    buses = list(graph.get("buses") or [])
    sec = [b for b in buses if b.get("is_secondary")]
    if sec:
        return sorted(sec, key=lambda b: str(b.get("id", "")).lower())
    fallback = [
        b
        for b in buses
        if str(b.get("id", "")).strip().lower() not in ("", "sourcebus")
        and float(b.get("kv_base", 0.0)) < 30.0
    ]
    if not fallback:
        raise ValueError("Feeder has no residential service buses")
    return sorted(fallback, key=lambda b: str(b.get("id", "")).lower())


def assign_bus_laterals(
    graph: Dict[str, Any], res_buses: List[Dict[str, Any]]
) -> Tuple[Dict[str, str], List[str], Dict[str, Tuple[float, float]]]:
    """Deterministically group residential buses into feeder lateral / transformer clusters."""
    if not res_buses:
        return {}, [], {}
    res_map = {str(b["id"]).lower(): b for b in res_buses}
    bus_map = {str(b["id"]).lower(): b for b in (graph.get("buses") or [])}
    adj: Dict[str, List[Tuple[str, str, str]]] = {k: [] for k in bus_map}
    for br in graph.get("branches") or []:
        u = str(br.get("from", "")).lower()
        v = str(br.get("to", "")).lower()
        if not u or not v or u == v:
            continue
        kind = str(br.get("kind", "")).lower()
        name = str(br.get("name", ""))
        adj.setdefault(u, []).append((v, kind, name))
        adj.setdefault(v, []).append((u, kind, name))
    for k in adj:
        adj[k].sort(key=lambda t: t[0])

    root = next(iter(bus_map.keys()))
    best_kv = -1.0
    for low, b in bus_map.items():
        if low == "sourcebus":
            root = low
            break
        if float(b.get("kv_base", 0.0)) > best_kv:
            best_kv = float(b.get("kv_base", 0.0))
            root = low

    parent: Dict[str, str] = {}
    parent_edge: Dict[str, Tuple[str, str, str]] = {}
    visited: set[str] = set()
    bfs_order: List[str] = []

    def _bfs(start: str) -> None:
        visited.add(start)
        q: deque[str] = deque([start])
        while q:
            cur = q.popleft()
            bfs_order.append(cur)
            for nxt, kind, name in adj.get(cur, []):
                if nxt not in visited:
                    visited.add(nxt)
                    parent[nxt] = cur
                    parent_edge[nxt] = (nxt, kind, name)
                    q.append(nxt)

    _bfs(root)
    for k in sorted(bus_map.keys()):
        if k not in visited:
            _bfs(k)

    children: Dict[str, List[str]] = {}
    for node, par in parent.items():
        children.setdefault(par, []).append(node)
    branch_root = root
    while len(children.get(branch_root, [])) == 1 and children[branch_root][0] not in res_map:
        branch_root = children[branch_root][0]

    tx_cand: Dict[str, str] = {}
    tx_counts: Dict[str, int] = {}
    for low in res_map:
        cur = low
        found = ""
        while cur and cur != root and cur in parent_edge:
            _, kind, name = parent_edge[cur]
            par = parent[cur]
            if kind == "transformer" and par != root and float(bus_map[par].get("kv_base", 0.0)) < 30.0:
                found = f"tx:{name.lower()}" if name else f"tx:{par}"
                break
            cur = par
        if found:
            tx_cand[low] = found
            tx_counts[found] = tx_counts.get(found, 0) + 1

    bus_lateral: Dict[str, str] = {}
    if len(tx_cand) == len(res_map) and len(tx_counts) >= 2 and (len(res_map) / len(tx_counts)) >= 2.0:
        bus_lateral = tx_cand
    else:
        lat_counts: Dict[str, int] = {}
        for low in res_map:
            cur = low
            lat = ""
            while cur and cur != branch_root:
                if cur not in parent:
                    lat = f"lat:{cur}"
                    break
                par = parent[cur]
                if par == branch_root:
                    lat = f"lat:{cur}"
                    break
                cur = par
            lat = lat or f"lat:{low}"
            bus_lateral[low] = lat
            lat_counts[lat] = lat_counts.get(lat, 0) + 1

        if len(res_map) >= 4 and (len(lat_counts) < 2 or len(lat_counts) == len(res_map)):
            num_clusters = max(2, min(24, round(math.sqrt(len(res_map)))))
            ordered = [bid for bid in bfs_order if bid in res_map]
            chunk = max(1, math.ceil(len(ordered) / num_clusters))
            for i, bid in enumerate(ordered):
                bus_lateral[bid] = f"lat_{i // chunk + 1:02d}"

    lat_members: Dict[str, List[str]] = {}
    for low, lat in bus_lateral.items():
        lat_members.setdefault(lat, []).append(low)
    lateral_order = sorted(lat_members.keys())

    centroids: Dict[str, Tuple[float, float]] = {}
    all_coords = True
    for lat in lateral_order:
        xs, ys = [], []
        for low in lat_members[lat]:
            b = res_map[low]
            if b.get("has_coord") and b.get("x") is not None and b.get("y") is not None:
                xs.append(float(b["x"]))
                ys.append(float(b["y"]))
        if xs:
            centroids[lat] = (sum(xs) / len(xs), sum(ys) / len(ys))
        else:
            all_coords = False

    # Keep one coordinate per lateral. A dense matrix of pairwise
    # distances can dominate memory on a feeder with thousands of transformers.
    if not all_coords:
        centroids = {lat: (float(i), 0.0) for i, lat in enumerate(lateral_order)}
    return bus_lateral, lateral_order, centroids


def _cluster_scale(centroids):
    """Preserve the diameter-based decay radius without storing pairwise distances."""
    from itertools import combinations

    diameter = max((math.dist(a, b) for a, b in combinations(centroids.values(), 2)), default=0.0)
    return max(1e-9, diameter * 0.22)


def _ratings(seed, key, spec, count, unit="kw"):
    """Location-calibrated clipped Gaussian, sigma = range/4.

    Solve for the shift of this realized sample, then apportion hundredths
    by largest remainder. A mean at a support endpoint forces zero variance.
    Independent streams keep the rating multiset fixed across placements.
    """
    mean, low, high = (spec[f"{name}_{unit}"] for name in ("mean", "min", "max"))
    if not count:
        return []
    if spec["rating_mode"] == "average" or mean in (low, high):
        return [mean] * count
    rng = random.Random(f"{seed}:ratings:{key}:{unit}")
    draws = [rng.gauss(0, (high - low) / 4) for _ in range(count)]
    left, right = low - max(draws), high - min(draws)
    for _ in range(48):
        shift = (left + right) / 2
        values = [max(low, min(high, shift + x)) for x in draws]
        if math.fsum(values) < mean * count:
            left = shift
        else:
            right = shift
    if any(round(x, 2) != x for x in (low, high, mean)):
        return values
    cents = [math.floor(x * 100) for x in values]
    remainder = round(mean * count * 100) - sum(cents)
    order = sorted(range(count), key=lambda i: cents[i] - values[i] * 100)
    for i in order[:remainder]:
        cents[i] += 1
    return [v / 100 for v in cents]


def _weighted_select(
    rng: random.Random, candidates: List[int], weights: List[float], target_k: int
) -> List[int]:
    if target_k <= 0 or not candidates:
        return []
    if target_k >= len(candidates):
        return list(candidates)
    scored = []
    for idx in candidates:
        w = max(1e-9, weights[idx])
        u = max(1e-12, rng.random())
        scored.append((math.log(u) / w, -idx, idx))
    scored.sort(reverse=True)
    return [item[2] for item in scored[:target_k]]


def _build_clustered_weights(
    rng: random.Random,
    home_laterals: List[str],
    lateral_order: List[str],
    centroids: Dict[str, Tuple[float, float]],
    sigma: float,
    pen_frac: float,
    alpha: float,
) -> List[float]:
    num_lat = len(lateral_order)
    if num_lat <= 1 or alpha <= 1e-9:
        return [1.0] * len(home_laterals)
    perm = list(lateral_order)
    rng.shuffle(perm)
    seed_frac = max(0.12, min(0.60, pen_frac * 0.65))
    num_seeds = max(1, min(num_lat - 1, round(num_lat * seed_frac)))
    seeds = perm[:num_seeds]

    lat_w: Dict[str, float] = {}
    for lat in lateral_order:
        min_d = min(math.dist(centroids[lat], centroids[sd]) for sd in seeds)
        prox = math.exp(-min_d / sigma)
        lat_w[lat] = (1.0 - alpha) + alpha * (0.03 + 25.0 * prox * prox)
    return [lat_w.get(lat, 1.0) for lat in home_laterals]


def validate_identities(identities):
    """Reject aliases, including copies of one leaf under different filenames."""
    seen = {}
    for device, cert, lfdi, sfdi in identities:
        if not device or not cert or not lfdi or not sfdi:
            raise ValueError(f"Missing identity for {device}")
        for field, value in (("certificate", os.path.realpath(cert)), ("LFDI", lfdi.upper()), ("SFDI", int(sfdi))):
            key = field, value
            if key in seen:
                raise ValueError(f"Duplicate {field} for {device} and {seen[key]}")
            seen[key] = device


def _validate_manifest(ders):
    validate_identities((key, d["cert"], d["lfdi"], d["sfdi"]) for key, d in ders.items())


def index_loads(loads):
    """Index service terminals once, even for large residential feeders."""
    by_bus = {}
    for name, (terminal, _, _) in loads.items():
        base, *nodes = terminal.lower().split(".")
        by_bus.setdefault(base, {})[name.lower()] = nodes
    return by_bus


def resolve_load_name(bus, by_bus, requested=""):
    """Match only an unambiguous Load terminal on the specified bus."""
    base, *nodes = bus.lower().split(".")
    matches = []
    for name, available in by_bus.get(base, {}).items():
        if all(n in available for n in nodes):
            matches.append(name)
    key = requested.lower().removeprefix("load.")
    if key in matches:
        return key
    if key and key != bus.lower():
        return ""
    return matches[0] if len(matches) == 1 else ""


def distribute_fleet_on_graph(
    graph: Dict[str, Any],
    dist_cfg: Dict[str, Any],
    ssl_dir: str = "ssl",
) -> Dict[str, Any]:
    """Deterministically distribute residential DERs across a FeederGraph dict."""
    cfg = normalize_fleet_distribution_config(dist_cfg)
    loads = {}
    if cfg["feeder_dss"]:
        from egot_sim import _compile_circuit, _load_services
        loads = index_loads(_load_services(_compile_circuit(cfg["feeder_dss"])))
    res_buses = _resolve_residential_buses(graph)
    if not res_buses:
        raise ValueError("Feeder graph contains no buses for distribution")

    rng = random.Random(int(cfg["seed"]))
    n_homes = len(res_buses)
    bus_lateral, lateral_order, centroids = assign_bus_laterals(graph, res_buses)

    base_seed = abs(int(cfg["seed"])) % 1000000 or 42
    home_ids: List[str] = []
    home_laterals: List[str] = []
    houses: Dict[str, Dict[str, Any]] = {}
    node_capacities: Dict[str, float] = {}

    for i, b in enumerate(res_buses):
        bus_id = str(b["id"])
        hid = f"house_{_sanitize_bus_id(bus_id)}"
        home_ids.append(hid)
        home_laterals.append(bus_lateral[bus_id.lower()])
        bedrooms = rng.randint(2, 4)
        houses[hid] = {
            "bus": bus_id,
            "load_name": resolve_load_name(bus_id, loads) if loads else b.get("load_name", ""),
            "dhw_profile": {
                "enabled": True,
                "bedrooms": bedrooms,
                "climate_location": cfg["climate_location"],
                "tank_temp_f": 130.0,
                "mixed_temp_f": 110.0,
                "start_day": int(cfg["start_day"]),
                "num_days": 1,
                "seed": base_seed + i + 1,
                "include_dryer": True,
                "dryer_delay_min": 10.0,
                "dryer_duration_min": 45.0,
            },
        }
        node_capacities[bus_id] = 50.0

    all_idx = list(range(n_homes))
    adopted_by_cat: Dict[str, List[bool]] = {}
    spatial_mode = cfg["spatial_mode"]
    alpha = float(cfg["peer_alpha"])
    sigma = _cluster_scale(centroids) if spatial_mode == "clustered" and alpha else 0.0

    for key in ORDERED_DEVICE_KEYS:
        spec = cfg["devices"][key]
        p = float(spec["penetration_pct"]) / 100.0
        adopted = [False] * n_homes

        target_k = round(n_homes * p)
        rng = random.Random(f"{cfg['seed']}:placement:{key}")
        weights = ([1.0] * n_homes if spatial_mode == "uniform" else
                   _build_clustered_weights(rng, home_laterals, lateral_order, centroids, sigma, p, alpha))
        groups = [all_idx]
        if key == "bess" and cfg["pair_bess_with_pv"]:
            pv_mask = adopted_by_cat["pv"]
            groups = [[i for i in all_idx if pv_mask[i] == paired] for paired in (True, False)]
        for group in groups:
            chosen = _weighted_select(rng, group, weights, min(len(group), target_k))
            for idx in chosen:
                adopted[idx] = True
            target_k -= len(chosen)
        adopted_by_cat[key] = adopted

    ratings = {key: iter(_ratings(cfg["seed"], key, cfg["devices"][key], sum(mask)))
               for key, mask in adopted_by_cat.items()}
    capacities = iter(_ratings(cfg["seed"], "bess", cfg["devices"]["bess"],
                               sum(adopted_by_cat["bess"]), "kwh"))
    ders: Dict[str, Dict[str, Any]] = {}
    paths = sorted(glob.glob(os.path.join(ssl_dir, "client-*.crt"))) if ssl_dir else []

    def _assign_cert() -> Tuple[str, str, str, str]:
        idx = len(ders)
        if idx >= len(paths):
            raise ValueError("Insufficient client certificates for per_der fleet")
        cert = os.path.abspath(paths[idx])
        return cert, os.path.splitext(cert)[0] + ".key", *derive_ids_from_cert(cert)

    for i, b in enumerate(res_buses):
        bus_id = str(b["id"])
        hid = home_ids[i]
        safe_bus = _sanitize_bus_id(bus_id)
        for key in ORDERED_DEVICE_KEYS:
            if not adopted_by_cat[key][i]:
                continue
            spec = cfg["devices"][key]
            kw = next(ratings[key])
            kvar = 0.0
            cap_kwh = 0.0
            if key == "pv":
                der_type, role, suffix = "pv", "pv", "pv"
                kvar = round(0.44 * kw, 2)
            elif key == "bess":
                der_type, role, suffix = "battery", "battery", "bess"
                kvar = round(0.44 * kw, 2)
                cap_kwh = next(capacities)
            elif key == "hvac":
                der_type, role, suffix = "hvac", "hvac", "hvac"
            elif key == "ev":
                der_type, role, suffix = "ev", "ev", "ev"
            elif key == "wh":
                der_type, role, suffix = "water_heater", "water_heater", "wh"
            else:
                der_type, role, suffix = "appliance", "dryer", "app"

            cert_rel, key_rel, lfdi, sfdi = _assign_cert()
            entry: Dict[str, Any] = {
                "bus": bus_id,
                "house_id": hid,
                "kv": 0.0,  # Resolve from DSS service conductors at startup.
                "phases": 1,
                "der_type": der_type,
                "appliance_role": role,
                "rated_kw": kw,
                "rated_kvar": kvar,
                "cert": cert_rel,
                "key": key_rel,
                "lfdi": lfdi,
                "sfdi": sfdi,
            }
            if cap_kwh > 0:
                entry["capacity_kwh"] = cap_kwh
            der_id = f"der_{safe_bus}_{suffix}"
            if der_id in ders:
                raise ValueError(f"Duplicate DER identifier {der_id}")
            ders[der_id] = entry

    _validate_manifest(ders)

    return {
        "feeder": str(graph.get("feeder") or "unknown-feeder"),
        "default_kv": 0.0,
        "mtls_mode": cfg["mtls_mode"],
        "distribution": cfg,
        "node_capacities": node_capacities,
        "houses": houses,
        "ders": ders,
    }


def build_topology(
    ssl_dir: str,
    pattern: str = "client-*.crt",
    feeder: str = "IEEE13Nodeckt",
    default_kv: float = 0.0,
    buses: List[str] | None = None,
    phases: int = 1,
    capacity_kw: float = 50.0,
    rated_kw: float = 10.0,
    rated_kvar: float = 5.0,
    rel_base: str | None = None,
) -> Dict[str, object]:
    """Scan ``ssl_dir`` for client certs and construct a feeder-agnostic topology dict."""
    if buses is None and feeder.lower() in {"ieee13nodeckt", "ieee13node"}:
        buses = ["671"]
    bus_list = [b.strip() for b in (buses or []) if b.strip()]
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
        if der_id in ders:
            raise ValueError(f"Duplicate DER identifier {der_id}")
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

    _validate_manifest(ders)
    return {
        "mtls_mode": "per_der",
        "feeder": feeder,
        "default_kv": float(default_kv),
        "node_capacities": node_capacities,
        "ders": ders,
    }


def parse_args(argv: List[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Generate a feeder-agnostic DER topology JSON from ssl/client-*.crt or statistically distribute across an OpenDSS feeder."
    )
    parser.add_argument("--ssl-dir", default="ssl", help="Directory containing client-*.crt/key files (default: ssl)")
    parser.add_argument("--pattern", default="client-*.crt", help="Glob pattern inside --ssl-dir (default: client-*.crt)")
    parser.add_argument("--feeder", default="IEEE13Nodeckt", help="Feeder identifier (default: IEEE13Nodeckt)")
    parser.add_argument("--default-kv", type=float, default=0.0, help="DER service kV (0 = resolve from feeder)")
    parser.add_argument("--buses", help="Comma-separated DSS terminals (IEEE13 default: 671)")
    parser.add_argument("--phases", type=int, default=1, help="Number of phases per DER generator (default: 1)")
    parser.add_argument("--capacity-kw", type=float, default=50.0, help="Per-bus feeder capacity limit in kW (default: 50.0)")
    parser.add_argument("--rated-kw", type=float, default=10.0, help="Classic mode rated active power kW (default: 10.0)")
    parser.add_argument("--rated-kvar", type=float, default=5.0, help="Classic mode rated reactive power kvar (default: 5.0)")

    # House-Centric Statistical Fleet Distributor CLI options
    parser.add_argument("--distribute-config", default=None, help="Path to FleetDistributionConfig JSON (or topology JSON with 'distribution' key)")
    parser.add_argument("--dss", default=None, help="OpenDSS master .dss file for statistical fleet distribution")
    parser.add_argument("--preset", choices=["recs_baseline", "mid_2030", "high_2040"], default=None, help="Literature adoption horizon preset")
    parser.add_argument("--spatial-mode", choices=["uniform", "clustered"], default=None, help="Spatial placement mode override")
    parser.add_argument("--peer-alpha", type=float, default=None, help="Peer-effect clustering strength alpha in [0.0, 1.0]")
    parser.add_argument("--no-pair-bess-pv", action="store_true", help="Disable preferential BESS-with-PV pairing")
    parser.add_argument("--mtls-mode", choices=["per_der"], default=None, help="mTLS client granularity")
    parser.add_argument("--seed", type=int, default=None, help="RNG seed for reproducible fleet distribution")
    parser.add_argument("--output", "-o", default="-", help="Output JSON path (default: '-' for stdout)")
    return parser.parse_args(argv)


def main(argv: List[str] | None = None) -> int:
    args = parse_args(argv)
    if args.distribute_config or args.dss or args.preset:
        raw_cfg: Dict[str, Any] = {}
        if args.distribute_config:
            with open(args.distribute_config, "r", encoding="utf-8") as f:
                raw_cfg = json.load(f)
        cfg = normalize_fleet_distribution_config(raw_cfg)
        if args.preset:
            cfg["preset"] = args.preset
            for key, pct in FLEET_PRESET_PENETRATIONS[args.preset].items():
                cfg["devices"][key]["penetration_pct"] = pct
        if args.dss:
            cfg["feeder_dss"] = args.dss
        if args.spatial_mode:
            cfg["spatial_mode"] = args.spatial_mode
        if args.peer_alpha is not None:
            cfg["peer_alpha"] = float(args.peer_alpha)
        if args.no_pair_bess_pv:
            cfg["pair_bess_with_pv"] = False
        if args.mtls_mode:
            cfg["mtls_mode"] = args.mtls_mode
        if args.seed is not None:
            cfg["seed"] = int(args.seed)

        dss_path = cfg.get("feeder_dss") or "model/IEEE13Nodeckt.dss"
        from export_feeder_graph import extract_feeder_graph

        cfg["feeder_dss"] = dss_path
        graph = extract_feeder_graph(dss_path)
        topo = distribute_fleet_on_graph(graph, cfg, ssl_dir=args.ssl_dir)
    else:
        buses = args.buses.split(",") if args.buses else None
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
