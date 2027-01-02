#!/usr/bin/env python3
"""EGoT OpenDSS Co-Simulation Driver (Offline CSV & Live Concurrent mTLS).

Couples OpenDSS (``model/IEEE13Nodeckt.dss`` or OEDISI / SMART-DS feeders) to
the unified IEEE 2030.5 mTLS server (``cmd/egot-server``) across all 5 ESI
lifecycle phases:

    Registration -> Scheduling -> Operation -> Verify -> Settlement

Sign-Convention Table (IEEE 2030.5 MUP <-> internal/operator <-> OpenDSS)
========================================================================
IEEE 2030.5 uses IEC 61968-9 FlowDirectionType in the Generator/Producer frame:

  Service Mode       | IEEE 2030.5 MUP (ReadingType + Reading)         | internal/operator | OpenDSS Generator
  -------------------+-------------------------------------------------+-------------------+--------------------
  Generation/Inject  | FlowDirection=19 (Reverse), value >= 0, Uom=72  | +kW / +kWh        | Generator.kW > 0
  Load/Charge/Absorb | FlowDirection=1  (Forward), value >= 0, Uom=72  | -kW / -kWh        | Generator.kW < 0
  Net (Signed)       | FlowDirection=4  (Net = |Fwd| - |Rev|)          | -value            | -value
  Reactive Inject    | FlowDirection=19 (Reverse), value >= 0, Uom=73  | +kvar / +kvarh    | Generator.kvar > 0
  Reactive Absorb    | FlowDirection=1  (Forward), value >= 0, Uom=73  | -kvar / -kvarh    | Generator.kvar < 0
  Bus Voltage        | FlowDirection=0  (N/A),     value = V,  Uom=29  | Ignored for kWh   | AllBusMagPu * kV * 1e3

Scope Notes
===========
- Volt-Var (``CurveType=11``) runs closed-loop in OpenDSS: read bus voltage pu
  from ``AllBusMagPu``, evaluate piecewise-linear curve locally in Python,
  apply ``Generator.<dev>.kvar``, solve single-threaded, and post ``MUP``.
- Frequency Response (``CurveType=14``) is intentionally out of scope for
  transient simulation (no ParaEMT or synthetic frequency sweeps); ``CurveType=14``
  remains readable/configurable via IEEE 2030.5 ``DER``/``DERCurve`` routes only.
- Omitted or zero kV requests the feeder's nominal service voltage. Explicit
  ratings must match the selected bus, phases and connection.
"""

from __future__ import annotations

import argparse
import hashlib
from concurrent.futures import ThreadPoolExecutor, as_completed
import csv
from dataclasses import dataclass, field
from datetime import datetime, timezone
from zoneinfo import ZoneInfo
import ipaddress
import json
import logging
import math
import os
import selectors
import shutil
from collections import Counter, deque
import subprocess
import sys
import tempfile
import threading
import time
from typing import Any, Dict, List, Optional, Tuple
from urllib.parse import urlsplit
import xml.etree.ElementTree as ET

# Allow sibling import of gen_topology helpers regardless of CWD.
_SCRIPT_DIR = os.path.dirname(os.path.abspath(__file__))
if _SCRIPT_DIR not in sys.path:
    sys.path.insert(0, _SCRIPT_DIR)

from der_models import (  # noqa: E402
    DERFlexibility,
    DERPhysicalModel,
    EVModel,
    create_der_model,
    reservation_wh,
)
from dhw_coupling import (  # noqa: E402
    DHWProfileConfig,
    HouseConfig,
    HouseDHWBundle,
    OpenDSSLoadProfile,
    HouseEvents,
    reconcile_loads,
    attach_house_dhw_to_model,
    build_house_dhw_bundle,
    capture_opendss_loads,
    compute_house_uncoordinated_kw,
    effective_appliance_role,
    effective_house_id_for_der,
)
from gen_topology import derive_ids_from_cert, index_loads, resolve_load_name, validate_identities  # noqa: E402

try:
    import requests
    from requests.adapters import HTTPAdapter

    _HAS_REQUESTS = True
except ImportError:  # pragma: no cover - fallback uses urllib3
    requests = None  # type: ignore[assignment]
    HTTPAdapter = None  # type: ignore[assignment]
    _HAS_REQUESTS = False

try:
    import urllib3
    from urllib3.util import Timeout as Urllib3Timeout

    _HAS_URLLIB3 = True
except ImportError:  # pragma: no cover
    urllib3 = None  # type: ignore[assignment]
    Urllib3Timeout = None  # type: ignore[assignment]
    _HAS_URLLIB3 = False

logging.basicConfig(
    level=logging.INFO,
    format="%(asctime)s - %(levelname)s - %(message)s",
)
logger = logging.getLogger("egot_sim")

SEP_CONTENT_TYPE = "application/sep+xml"

# IEEE 2030.5 FlowDirectionType & UomType constants (matching internal/operator/settlement.go)
FLOW_DIRECTION_NA = 0
FLOW_DIRECTION_FORWARD = 1  # Grid -> premises (load / absorption)
FLOW_DIRECTION_NET = 4      # |Forward| - |Reverse|
FLOW_DIRECTION_REVERSE = 19 # DER -> grid (generation / injection)

UOM_VOLTAGE_V = 29
UOM_REAL_POWER_W = 38
UOM_REACTIVE_POWER_VAR = 63
UOM_REAL_ENERGY_WH = 72
UOM_REACTIVE_ENERGY_VARH = 73

# Default IEEE 1547 Category B Volt-Var curve (% Vnom -> % Qmax) fallback
DEFAULT_VOLT_VAR_POINTS: List[Tuple[float, float]] = [
    (92.0, 44.0),
    (98.0, 0.0),
    (102.0, 0.0),
    (108.0, -44.0),
]

ESI_PHASES: Tuple[str, ...] = (
    "Registration",
    "Scheduling",
    "Operation",
    "Verify",
    "Settlement",
)

_PHYSICS_PARAM_KEYS: Tuple[str, ...] = (
    "rated_kw",
    "rated_kvar",
    "s_rated_kva",
    "capacity_kwh",
    "soc_init",
    "soc_min",
    "soc_max",
    "eta_c",
    "eta_d",
    "cop",
    "r_degc_per_kw",
    "c_kwh_per_degc",
    "t_init_c",
    "t_min_c",
    "t_max_c",
    "t_amb_c",
    "thermal_mode",
    "thermostat_on",
    "water_draw_kw_th",
    "sunrise_hour",
    "sunset_hour",
    "cloud_factor",
    "shape_exp",
    "cycle_kw",
    "cycle_index",
    "auto_restart",
    "y_ref_type",
    "plug_in_hour", "plugin_hour", "departure_hour", "departure_soc", "departure_energy_kwh",
    "v2g_enabled", "connection_intervals", "tank_temp_f", "tank_volume_gal", "min_on_minutes", "min_off_minutes",
)

_DEFAULT_RATED_KW_BY_TYPE: Dict[str, float] = {
    "water_heater": 4.5,
    "hvac": 3.5,
    "battery": 5.0,
    "pv": 6.0,
    "ev": 7.2,
    "appliance": 2.4,
    "cw": 0.8,
    "dw": 1.2,
    "dryer": 4.5,
}


def classify_esi_phase(path: str) -> str:
    """Classify an IEEE 2030.5 / operator HTTP path into one of the 5 ESI phases."""
    p = path.split("?", 1)[0].strip().lower()
    if p.startswith("https://"):
        parts = p.split("/", 3)
        p = "/" + parts[3] if len(parts) >= 4 else "/"

    if (
        p == "/tp"
        or p.startswith("/tp/")
        or p == "/bill"
        or p.startswith("/bill/")
        or p == "/ppy"
        or p.startswith("/ppy/")
        or p.startswith("/operator/settlement")
    ):
        return "Settlement"
    if (p.startswith("/mup/") and "/mr" in p) or p == "/rsps" or p.startswith("/rsps/"):
        return "Verify"
    if (
        "/frq" in p
        or "/lsl" in p
        or p.endswith("/dc")
        or p.startswith("/operator/schedule")
        or p.startswith("/operator/dr")
        or p.startswith("/operator/clock")
    ):
        return "Scheduling"
    if (
        "/frp" in p
        or p == "/derp"
        or p.startswith("/derp/")
        or p == "/dr"
        or p.startswith("/dr/")
        or "/der" in p
    ):
        return "Operation"
    return "Registration"


def normalize_endpoint_pattern(path: str) -> str:
    """Normalize dynamic device/MUP IDs in SEP2 paths for traffic aggregation."""
    p = path.split("?", 1)[0].strip()
    if p.startswith("https://"):
        parts = p.split("/", 3)
        p = "/" + parts[3] if len(parts) >= 4 else "/"
    segs = [s for s in p.split("/") if s]
    if not segs:
        return "/"
    if segs[0] in ("edev", "bill", "ppy") and len(segs) >= 2:
        segs[1] = "{id}"
    elif segs[0] == "mup" and len(segs) >= 2:
        segs[1] = "{mup_id}"
    return "/" + "/".join(segs)


# ---------------------------------------------------------------------------
# Topology Schema & Loading
# ---------------------------------------------------------------------------


def normalize_volt_var_curve(raw_points: Any) -> List[Tuple[float, float]]:
    """Normalize Volt-Var curve points to (% Vnom, % Qmax) tuples.

    Accepts either per-unit pairs ``[[0.92, 0.44], ...]`` (auto-detected when
    max |v| <= 5.0) or percent pairs ``[[92, 44], ...]`` or dicts with
    ``v_pu``/``q_pu`` or ``x``/``y`` keys.
    """
    if not isinstance(raw_points, list) or not raw_points:
        return []
    parsed: List[Tuple[float, float]] = []
    for pt in raw_points:
        if isinstance(pt, (list, tuple)) and len(pt) >= 2:
            parsed.append((float(pt[0]), float(pt[1])))
        elif isinstance(pt, dict):
            if "v_pu" in pt and "q_pu" in pt:
                parsed.append((float(pt["v_pu"]), float(pt["q_pu"])))
            elif "x" in pt and "y" in pt:
                parsed.append((float(pt["x"]), float(pt["y"])))
    if not parsed:
        return []
    max_x = max(abs(p[0]) for p in parsed)
    if max_x <= 5.0:
        parsed = [(round(x * 100.0, 4), round(y * 100.0, 4)) for x, y in parsed]
    parsed.sort(key=lambda p: p[0])
    return parsed


@dataclass
class DERConfig:
    der_id: str
    bus: str
    kv: float
    phases: int
    cert: str
    key: str
    lfdi: str
    sfdi: str
    rated_kw: float = 10.0
    rated_kvar: float = 5.0
    der_type: str = ""
    house_id: str = ""
    appliance_role: str = ""
    schedule: List[Dict[str, Any]] = field(default_factory=list)
    volt_var_curve: List[Tuple[float, float]] = field(default_factory=list)
    model_params: Dict[str, Any] = field(default_factory=dict)
    conn: str = ""

    @property
    def sfdi_numeric(self) -> str:
        """Numeric SFDI string matching Go's fmt.Sprintf('%d', sfdi) route IDs."""
        return str(int(self.sfdi))

    @property
    def effective_house_id(self) -> str:
        return effective_house_id_for_der(self.bus, self.house_id)


@dataclass
class TopologyConfig:
    feeder: str
    default_kv: float
    node_capacities: Dict[str, float]
    ders: Dict[str, DERConfig]
    houses: Dict[str, HouseConfig] = field(default_factory=dict)
    mtls_mode: str = "per_der"
    timezone: str = "UTC"

    def validate_manifest(self) -> None:
        if self.mtls_mode != "per_der" or not self.ders:
            raise ValueError("Expected a nonempty per_der fleet")
        validate_identities((key, d.cert, d.lfdi, d.sfdi) for key, d in self.ders.items())
        for key, d in self.ders.items():
            if key != d.der_id or derive_ids_from_cert(d.cert) != (d.lfdi, d.sfdi):
                raise ValueError(f"Certificate identity mismatch for {key}")

    def to_operator_feeder_topology(self) -> Dict[str, Any]:
        """Build JSON payload matching internal/operator.FeederTopology."""
        capacities = [
            {"node_id": node, "capacity_kw": float(cap)}
            for node, cap in sorted(self.node_capacities.items())
        ]
        # Ensure every bus referenced by a DER has a capacity entry.
        known_nodes = set(self.node_capacities.keys())
        for der in self.ders.values():
            if der.bus not in known_nodes:
                capacities.append({"node_id": der.bus, "capacity_kw": 50.0})
                known_nodes.add(der.bus)

        mappings = [
            {"device_lfdi": der.lfdi, "node_id": der.bus}
            for der in self.ders.values()
        ]
        if any(not c["node_id"] or not math.isfinite(c["capacity_kw"]) or c["capacity_kw"] < 0 for c in capacities):
            raise ValueError("Invalid node capacity")
        return {"capacities": capacities, "mappings": mappings}


def _resolve_path(path: str, topo_dir: str) -> str:
    if os.path.isabs(path) or os.path.exists(path):
        return os.path.abspath(path)
    candidate = os.path.join(topo_dir, path)
    if os.path.exists(candidate):
        return os.path.abspath(candidate)
    return os.path.abspath(path)


def _normalize_schedule(raw_sched: Any) -> List[Dict[str, Any]]:
    if not isinstance(raw_sched, list):
        return []
    out: List[Dict[str, Any]] = []
    for item in raw_sched:
        if isinstance(item, dict):
            out.append(dict(item))
        elif isinstance(item, (list, tuple)) and len(item) >= 2:
            win: Dict[str, Any] = {"start_step": int(item[0]), "end_step": int(item[1])}
            if len(item) >= 3:
                win["kw"] = float(item[2])
            out.append(win)
    return out


def _is_missing_or_placeholder_id(val: str) -> bool:
    s = (val or "").strip()
    return not s or s.startswith("<")


def house_seed(house_id: str) -> int:
    return int.from_bytes(hashlib.sha256(house_id.encode()).digest()[:4], "big")


def load_topology(topology_path: str, require_certs: bool = True) -> TopologyConfig:
    """Load feeder-agnostic DER & house topology JSON (see config/der_topology.example.json)."""
    abs_path = os.path.abspath(topology_path)
    topo_dir = os.path.dirname(abs_path)
    with open(abs_path, "r", encoding="utf-8") as f:
        raw = json.load(f)

    feeder = str(raw.get("feeder", "unknown-feeder"))
    default_kv = float(raw.get("default_kv", 0.0))
    node_capacities = {
        str(k): float(v) for k, v in raw.get("node_capacities", {}).items()
    }

    raw_ders = raw.get("ders", {})
    if not isinstance(raw_ders, dict) or (not raw_ders and require_certs):
        raise ValueError(f"Topology file {topology_path} contains no 'ders' entries")

    ders: Dict[str, DERConfig] = {}
    for idx, (der_id, cfg) in enumerate(raw_ders.items(), start=1):
        if "bus" not in cfg or not str(cfg["bus"]).strip():
            raise ValueError(f"DER {der_id} in {topology_path} is missing required 'bus'")
        cert_raw = str(cfg.get("cert", f"ssl/client-{idx:04d}.crt"))
        key_raw = str(cfg.get("key", f"ssl/client-{idx:04d}.key"))
        cert_path = _resolve_path(cert_raw, topo_dir)
        key_path = _resolve_path(key_raw, topo_dir)
        lfdi = str(cfg.get("lfdi", "")).strip().upper()
        sfdi = str(cfg.get("sfdi", "")).strip()
        if _is_missing_or_placeholder_id(lfdi) or _is_missing_or_placeholder_id(sfdi):
            if os.path.exists(cert_path) or require_certs:
                derived_lfdi, derived_sfdi = derive_ids_from_cert(cert_path)
                if _is_missing_or_placeholder_id(lfdi):
                    lfdi = derived_lfdi
                if _is_missing_or_placeholder_id(sfdi):
                    sfdi = derived_sfdi
            else:
                lfdi = f"{idx:040X}"
                sfdi = f"{idx:012d}"

        kv = float(cfg.get("kv", default_kv))
        house_id = str(cfg.get("house_id", "")).strip()
        appliance_role = str(cfg.get("appliance_role", "")).strip().lower()
        der_type = str(cfg.get("der_type", "")).strip().lower()
        if not der_type and appliance_role:
            der_type = "appliance" if appliance_role in ("cw", "dw", "dryer") else appliance_role
        eff_role = effective_appliance_role(der_type, appliance_role)

        default_rated = _DEFAULT_RATED_KW_BY_TYPE.get(
            eff_role,
            _DEFAULT_RATED_KW_BY_TYPE.get(der_type, 10.0),
        )
        nested_params = cfg.get("model_params") or {}
        rated_kw = float(cfg.get("rated_kw", nested_params.get("rated_kw", default_rated)))
        rated_kvar = float(cfg.get("rated_kvar", round(0.5 * rated_kw, 3) if der_type else 5.0))

        model_params: Dict[str, Any] = {}
        if isinstance(nested_params, dict):
            model_params.update(nested_params)
        for p_key in _PHYSICS_PARAM_KEYS:
            if p_key in cfg and cfg[p_key] is not None:
                model_params[p_key] = cfg[p_key]
        if eff_role:
            model_params.setdefault("appliance_role", eff_role)
        model_params.setdefault("rated_kw", rated_kw)
        model_params.setdefault("rated_kvar", rated_kvar)

        ders[der_id] = DERConfig(
            der_id=str(der_id),
            bus=str(cfg["bus"]).strip(),
            kv=kv,
            phases=int(cfg.get("phases", 1)),
            cert=cert_path,
            key=key_path,
            lfdi=lfdi,
            sfdi=sfdi,
            rated_kw=rated_kw,
            rated_kvar=rated_kvar,
            der_type=der_type,
            house_id=house_id,
            appliance_role=appliance_role,
            schedule=_normalize_schedule(cfg.get("schedule")),
            volt_var_curve=normalize_volt_var_curve(cfg.get("volt_var_curve")),
            model_params=model_params,
            conn=str(cfg.get("conn") or cfg.get("connection") or ""),
        )

    houses: Dict[str, HouseConfig] = {}
    house_buses = {}
    for device in ders.values():
        house_buses.setdefault(device.effective_house_id, device.bus)
    raw_houses = raw.get("houses")
    if isinstance(raw_houses, dict):
        for h_id, h_raw in raw_houses.items():
            if not isinstance(h_raw, dict):
                continue
            hid = str(h_id).strip()
            if not hid:
                continue
            bus = str(h_raw.get("bus", "")).strip()
            bus = bus or house_buses.get(hid, hid)
            load_name = str(h_raw.get("load_name", "")).strip() or bus
            dhw_raw = h_raw.get("dhw_profile")
            dhw_cfg = DHWProfileConfig.from_dict(
                dhw_raw if isinstance(dhw_raw, dict) else None,
                enabled_default=isinstance(dhw_raw, dict),
            )
            if not isinstance(dhw_raw, dict) or dhw_raw.get("seed") is None:
                dhw_cfg.seed = house_seed(hid)
            houses[hid] = HouseConfig(
                house_id=hid,
                bus=bus,
                load_name=load_name,
                dhw_profile=dhw_cfg,
            )

    # Ensure implicit bus-grouped houses exist (disabled by default unless declared in "houses").
    for d in ders.values():
        hid = d.effective_house_id
        if hid and hid not in houses:
            houses[hid] = HouseConfig(
                house_id=hid,
                bus=d.bus,
                load_name=d.bus,
                dhw_profile=DHWProfileConfig(enabled=False, seed=house_seed(hid)),
            )

    for section in (raw, raw.get("distribution")):
        if isinstance(section, dict) and section.get("mtls_mode", "per_der") != "per_der":
            raise ValueError("Only per_der mTLS is supported")
    topology = TopologyConfig(
        feeder=feeder,
        default_kv=default_kv,
        node_capacities=node_capacities,
        ders=ders,
        houses=houses,
        timezone=raw.get("timezone", "UTC"),
    )
    if require_certs:
        topology.validate_manifest()
    return topology



# ---------------------------------------------------------------------------
# Latency Tracking & Persistent Per-DER mTLS HTTP Session
# ---------------------------------------------------------------------------


class _Traffic:
    """Bounded log-linear histogram of inclusive microsecond upper edges."""

    def __init__(self):
        self.requests = self.errors = 0
        self.req_bytes = self.resp_bytes = 0
        self.max_ms = 0.0
        self.hist = Counter()
        self.endpoints = Counter()
        self.endpoint_errors = Counter()
        self.status = Counter()
        self.missing = set()

    def add(self, n, errors, stats, endpoint=None):
        self.requests += n
        self.errors += errors
        for key in ("req_bytes", "resp_bytes"):
            if stats.get(key) is None:
                self.missing.add(key)
            else:
                setattr(self, key, getattr(self, key) + int(stats[key]))
        if stats.get("max_ms") is None:
            self.missing.add("max_ms")
        else:
            self.max_ms = max(self.max_ms, stats["max_ms"])
        hist = stats.get("latency_us") or {}
        if sum(hist.values()) != n:
            self.missing.add("latency_us")
        else:
            for edge, count in hist.items():
                self.hist[int(edge)] += count
        if endpoint:
            self.endpoints[endpoint] += n
            self.endpoint_errors[endpoint] += errors
        if not stats.get("status_counts"):
            self.missing.add("status_counts")
        for code, count in (stats.get("status_counts") or {}).items():
            self.status["ERR" if str(code) == "0" else str(code)] += count

    def summary(self):
        result = {
            "requests": self.requests, "errors": self.errors,
            "status_counts": dict(self.status),
            "endpoints": dict(self.endpoints), "endpoint_errors": dict(self.endpoint_errors),
            "unique_endpoints": len(self.endpoints),
            "latency_us": dict(self.hist),
            "req_bytes": self.req_bytes, "resp_bytes": self.resp_bytes,
            "total_bytes": self.req_bytes + self.resp_bytes,
            "max_ms": self.max_ms,
        }
        for key in self.missing:
            result[key] = None
        if self.missing.intersection(("req_bytes", "resp_bytes")):
            result["total_bytes"] = None
        if "endpoints" in self.missing:
            result["endpoint_errors"] = result["unique_endpoints"] = None
        for pct in (50, 95, 99):
            rank = (pct * self.requests + 99) // 100
            value = None if self.requests else 0.0
            if "latency_us" not in self.missing:
                for edge in sorted(self.hist):
                    rank -= self.hist[edge]
                    if rank <= 0:
                        value = edge / 1000
                        if result["max_ms"] is not None:
                            value = min(value, self.max_ms)
                        break
            result[f"p{pct}_ms"] = value
        return result


class LatencyTracker:
    """Merge Python and worker requests using the same nearest-rank estimator."""

    def __init__(self):
        self._lock = threading.Lock()
        self._step = _Traffic()
        self._total = _Traffic()
        self._phases = {ph: _Traffic() for ph in ESI_PHASES}

    def record(self, status_code, latency_ms, method="", path="", req_bytes=0, resp_bytes=0):
        if not math.isfinite(latency_ms) or latency_ms < 0:
            raise ValueError("invalid HTTP duration")
        us = math.ceil(latency_ms * 1000)
        width = 10 ** max(0, len(str(us)) - 3)
        edge = ((us + width - 1) // width) * width
        endpoint = f"{method.upper()} {normalize_endpoint_pattern(path)}".strip()
        stats = dict(latency_us={edge: 1}, max_ms=latency_ms, req_bytes=req_bytes,
                     resp_bytes=resp_bytes, status_counts={str(status_code or 0): 1})
        with self._lock:
            for bucket in (self._total, self._step, self._phases[classify_esi_phase(path)]):
                bucket.add(1, int(not status_code or status_code >= 400), stats, endpoint)

    def merge_external_stats(self, http_stats, phase):
        n = http_stats.get("total_requests", 0)
        if not n:
            return
        errors = http_stats.get("error_count", 0)
        endpoints = http_stats.get("endpoints") or {}
        if endpoints and sum(e["requests"] for e in endpoints.values()) != n:
            raise ValueError("worker endpoint counts disagree with request total")
        with self._lock:
            for bucket in (self._step, self._total):
                bucket.add(n, errors, http_stats)
                if not endpoints:
                    bucket.missing.add("endpoints")
                for key, ep in endpoints.items():
                    bucket.endpoints[key] += ep["requests"]
                    bucket.endpoint_errors[key] += ep["errors"]
            if not endpoints:
                pb = self._phases.get(phase, self._phases["Operation"])
                pb.add(n, errors, http_stats)
                pb.missing.add("endpoints")
            for key, ep in endpoints.items():
                pb = self._phases[classify_esi_phase(key.split(" ", 1)[-1])]
                pb.add(ep["requests"], ep["errors"], ep, key)

    def snapshot_and_reset(self):
        with self._lock:
            result = self._step.summary()
            self._step = _Traffic()
            return result

    def export_traffic_stats(self, run_id=""):
        with self._lock:
            result = self._total.summary()
            phases = {ph: dict(phase=ph, **pb.summary()) for ph, pb in self._phases.items()}
        n = result.pop("requests")
        errors = result.pop("errors")
        return dict(result, run_id=run_id, captured_at=datetime.now(timezone.utc).isoformat(),
                    total_requests=n, total_errors=errors, by_phase=phases,
                    latency_estimator="nearest rank, inclusive upper us edge (3 significant digits)",
                    byte_basis="request payload and decoded response body, excluding HTTP/TLS framing",
                    error_pct=round(100 * errors / n, 3) if n else 0.0)


@dataclass
class HTTPResult:
    status_code: int
    headers: Dict[str, str]
    content: bytes

    @property
    def text(self) -> str:
        return self.content.decode("utf-8", errors="replace")

    def json(self) -> Any:
        return json.loads(self.text)


class _HTTPSession:
    """Shared HTTP transport for DER and loopback operator sessions.

    Uses ``requests.Session()`` with ``session.cert = (cert, key)`` and
    ``session.verify = ca`` when ``requests`` is installed; falls back cleanly
    to ``urllib3.PoolManager`` with equivalent persistent TLS 1.2+ mTLS
    keep-alive pooling when ``requests`` is unavailable.
    """

    def __init__(
        self,
        base_url: str,
        cert_path: Optional[str],
        key_path: Optional[str],
        ca_path: Optional[str],
        timeout: float = 10.0,
        retries: int = 2,
        tracker: Optional[LatencyTracker] = None,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.cert_path = cert_path
        self.key_path = key_path
        self.ca_path = ca_path
        self.timeout = timeout
        self.retries = max(0, retries)
        self.tracker = tracker

        if _HAS_REQUESTS:
            self._backend = "requests"
            sess = requests.Session()
            # Ignore REQUESTS_CA_BUNDLE / HTTPS_PROXY env vars so explicit --ca private PKI is always honored.
            sess.trust_env = False
            if cert_path:
                sess.cert = (cert_path, key_path)
                sess.verify = ca_path
            adapter = HTTPAdapter(pool_connections=4, pool_maxsize=4)
            sess.mount("https://", adapter)
            self._session = sess
            self._pool = None
        elif _HAS_URLLIB3:
            self._backend = "urllib3"
            self._session = None
            self._pool = urllib3.PoolManager(
                num_pools=4,
                maxsize=4,
                cert_file=cert_path,
                key_file=key_path,
                ca_certs=ca_path,
                cert_reqs="CERT_REQUIRED",
            )
        else:  # pragma: no cover
            raise RuntimeError("Neither 'requests' nor 'urllib3' is installed")

    def request(
        self,
        method: str,
        path: str,
        body: Optional[bytes | str] = None,
        headers: Optional[Dict[str, str]] = None,
    ) -> HTTPResult:
        url = path if path.startswith("https://") else f"{self.base_url}{path}"
        req_headers = dict(headers or {})
        payload = body.encode("utf-8") if isinstance(body, str) else body
        req_len = len(payload) if payload is not None else 0

        last_exc: Optional[Exception] = None
        retries = self.retries if method in ("GET", "HEAD") else 0
        for attempt in range(retries + 1):
            t0 = time.perf_counter()
            try:
                if self._backend == "requests":
                    resp = self._session.request(
                        method=method,
                        url=url,
                        data=payload,
                        headers=req_headers,
                        timeout=self.timeout,
                        verify=self.ca_path,
                        allow_redirects=False,
                    )
                    res = HTTPResult(
                        status_code=resp.status_code,
                        headers={k.lower(): v for k, v in resp.headers.items()},
                        content=resp.content,
                    )
                else:
                    resp = self._pool.request(
                        method=method,
                        url=url,
                        body=payload,
                        headers=req_headers,
                        timeout=Urllib3Timeout(connect=self.timeout, read=self.timeout),
                        retries=False,
                        redirect=False,
                    )
                    res = HTTPResult(
                        status_code=int(resp.status),
                        headers={k.lower(): v for k, v in resp.headers.items()},
                        content=bytes(resp.data),
                    )
                elapsed_ms = (time.perf_counter() - t0) * 1000.0
                if self.tracker is not None:
                    self.tracker.record(
                        res.status_code,
                        elapsed_ms,
                        method=method,
                        path=path,
                        req_bytes=req_len,
                        resp_bytes=len(res.content),
                    )

                if res.status_code in (502, 503, 504) and attempt < retries:
                    time.sleep(0.05 * (attempt + 1))
                    continue
                return res
            except Exception as exc:  # noqa: BLE001
                elapsed_ms = (time.perf_counter() - t0) * 1000.0
                if self.tracker is not None:
                    self.tracker.record(
                        None,
                        elapsed_ms,
                        method=method,
                        path=path,
                        req_bytes=req_len,
                        resp_bytes=0,
                    )
                last_exc = exc
                if attempt < retries:
                    time.sleep(0.05 * (attempt + 1))
                    continue
                raise

        raise RuntimeError(f"HTTP {method} {url} failed: {last_exc}")

    def get(self, path: str, headers: Optional[Dict[str, str]] = None) -> HTTPResult:
        return self.request("GET", path, headers=headers)

    def post_xml(self, path: str, xml_body: str) -> HTTPResult:
        headers = {"Content-Type": SEP_CONTENT_TYPE}
        if path.endswith(("/frq", "/mr", "/lsl")):
            headers["Idempotency-Key"] = hashlib.sha256((path + xml_body).encode()).hexdigest()
        return self.request(
            "POST",
            path,
            body=xml_body,
            headers=headers,
        )

    def post_json(self, path: str, payload: Dict[str, Any]) -> HTTPResult:
        body = json.dumps(payload, allow_nan=False)
        headers = {"Content-Type": "application/json"}
        if path in ("/operator/dr", "/operator/schedule"):
            headers["Idempotency-Key"] = hashlib.sha256((path + body).encode()).hexdigest()
        return self.request(
            "POST",
            path,
            body=body,
            headers=headers,
        )

    def close(self) -> None:
        if self._session is not None:
            self._session.close()
        if self._pool is not None:
            self._pool.clear()


class MTLSSession(_HTTPSession):
    """Persistent per-DER session using a client certificate."""

    def __init__(
        self,
        base_url: str,
        cert_path: str,
        key_path: str,
        ca_path: str,
        timeout: float = 10.0,
        retries: int = 2,
        tracker: Optional[LatencyTracker] = None,
    ) -> None:
        super().__init__(base_url, cert_path, key_path, ca_path, timeout, retries, tracker)


DEFAULT_OPERATOR_URL = "http://127.0.0.1:8080"


class OperatorSession(_HTTPSession):
    """Loopback-only operator transport, independent of the fleet's certificates."""

    def __init__(
        self,
        base_url: str,
        timeout: float = 10.0,
        retries: int = 2,
        tracker: Optional[LatencyTracker] = None,
    ) -> None:
        url = urlsplit(base_url)
        if url.scheme != "http" or not url.hostname or (
            url.hostname != "localhost" and not ipaddress.ip_address(url.hostname).is_loopback
        ):
            raise ValueError("--operator-url must be an HTTP loopback URL")
        super().__init__(base_url, None, None, None, timeout, retries, tracker)


# ---------------------------------------------------------------------------
# IEEE 2030.5 XML Builders & Parsers
# ---------------------------------------------------------------------------


def _local_tag(tag: str) -> str:
    return tag.rsplit("}", 1)[-1] if "}" in tag else tag


def _find_child_text(elem: ET.Element, name: str) -> Optional[str]:
    for child in elem.iter():
        if _local_tag(child.tag) == name and child.text is not None:
            return child.text.strip()
    return None


def encode_active_power(power_kw: float) -> Tuple[int, int]:
    """Encode signed kW into IEEE 2030.5 ActivePower (int16 value, multiplier).

    Uses multiplier=0 (Watts) for |kW| <= 32.0, multiplier=1 (10 W) up to
    320 kW, and multiplier=3 (kW) beyond that so int16 never overflows.
    """
    watts = power_kw * 1000.0
    if abs(watts) <= 32000.0:
        return int(round(watts)), 0
    if abs(watts) <= 320000.0:
        return int(round(watts / 10.0)), 1
    return int(round(power_kw)), 3


def build_end_device_xml(der: DERConfig) -> str:
    return (
        "<EndDevice>"
        f"<lFDI>{der.lfdi}</lFDI>"
        f"<sFDI>{der.sfdi_numeric}</sFDI>"
        "<enabled>true</enabled>"
        "</EndDevice>"
    )


def build_registration_xml(pin: int = 111115) -> str:
    return f"<Registration><pIN>{pin}</pIN></Registration>"


def build_load_shed_availability_xml(rated_kw: float, duration_s: int) -> str:
    val, mult = encode_active_power(abs(rated_kw))
    return (
        "<LoadShedAvailability>"
        f"<availabilityDuration>{int(duration_s)}</availabilityDuration>"
        "<sheddablePower>"
        f"<multiplier>{mult}</multiplier>"
        f"<value>{val}</value>"
        "</sheddablePower>"
        "</LoadShedAvailability>"
    )


def fnv1a_32(text: str) -> int:
    """Compute 32-bit FNV-1a hash matching Go's hash/fnv.New32a() for deterministic stagger."""
    h = 0x811C9DC5
    for b in text.encode("utf-8"):
        h ^= b
        h = (h * 0x01000193) & 0xFFFFFFFF
    return h


def normalize_mrid(raw: str) -> str:
    """Use the same HexBinary128 representation as sep.NormalizeMRID."""
    value = raw.strip().upper()
    if 2 <= len(value) <= 32 and len(value) % 2 == 0 and all(c in "0123456789ABCDEF" for c in value):
        return value
    return hashlib.sha256(raw.strip().encode()).hexdigest()[:32].upper()


def build_mup_xml(mup_id: str, der: DERConfig, post_rate: int = 3600) -> str:
    return (
        "<MirrorUsagePoint>"
        f"<mRID>{normalize_mrid(mup_id)}</mRID>"
        f"<description>{der.der_id} ({der.bus})</description>"
        f"<deviceLFDI>{der.lfdi}</deviceLFDI>"
        f"<postRate>{int(post_rate)}</postRate>"
        "</MirrorUsagePoint>"
    )


def check_duration(seconds: int) -> int:
    if type(seconds) is not int or not 0 < seconds <= 0xFFFFFFFF:
        raise ValueError(f"Invalid duration_sec: {seconds!r}")
    return seconds


def normalize_frq_duration(step_seconds: int) -> int:
    check_duration(step_seconds)
    if step_seconds in (300, 900) or (step_seconds <= 65535 and step_seconds % 3600 == 0):
        return step_seconds
    raise ValueError("Reservation requires 300, 900 or a whole number of hours up to 18 hours")


def build_frq_xml(
    mrid: str,
    start_epoch: int,
    duration_s: int,
    power_kw: float,
    energy_wh_override: Optional[int] = None,
) -> str:
    normalize_frq_duration(duration_s)
    val, mult = encode_active_power(power_kw)
    energy_wh = reservation_wh(power_kw, duration_s)
    if energy_wh_override is not None and energy_wh_override != energy_wh:
        raise ValueError("Energy does not match reservation power and duration")
    return (
        "<FlowReservationRequest>"
        f"<mRID>{normalize_mrid(mrid)}</mRID>"
        f"<creationTime>{int(start_epoch)}</creationTime>"
        f"<durationRequested>{int(duration_s)}</durationRequested>"
        "<energyRequested>"
        "<multiplier>0</multiplier>"
        f"<value>{energy_wh}</value>"
        "</energyRequested>"
        "<intervalRequested>"
        f"<duration>{int(duration_s)}</duration>"
        f"<start>{int(start_epoch)}</start>"
        "</intervalRequested>"
        "<powerRequested>"
        f"<multiplier>{mult}</multiplier>"
        f"<value>{val}</value>"
        "</powerRequested>"
        "</FlowReservationRequest>"
    )


def build_mup_readings_xml(
    step_epoch: int,
    step_seconds: int,
    actual_kw: float,
    actual_kvar: float,
    bus_v_pu: float,
    base_kv: float,
) -> str:
    """Build MirrorMeterReadingList XML with explicit FlowDirection and Uom.

    Sign-convention mapping:
      - actual_kw >= 0 (injection): FlowDirection=19 (Reverse), Wh = round(|Wh|)
      - actual_kw <  0 (load):      FlowDirection=1  (Forward), Wh = round(|Wh|)
      - actual_kvar >= 0 (inject):  FlowDirection=19 (Reverse), varh = round(|varh|)
      - actual_kvar <  0 (absorb):  FlowDirection=1  (Forward), varh = round(|varh|)
      - bus voltage (V):            FlowDirection=0  (N/A),     Uom=29
    """
    dt_hours = step_seconds / 3600.0
    wh_dir = FLOW_DIRECTION_REVERSE if actual_kw >= 0 else FLOW_DIRECTION_FORWARD
    wh_val = int(round(abs(actual_kw * 1000.0 * dt_hours)))

    varh_dir = FLOW_DIRECTION_REVERSE if actual_kvar >= 0 else FLOW_DIRECTION_FORWARD
    varh_val = int(round(abs(actual_kvar * 1000.0 * dt_hours)))

    volts = int(round(bus_v_pu * base_kv * 1000.0))

    return (
        "<MirrorMeterReadingList>"
        "<MirrorMeterReading>"
        "<Reading>"
        f"<timePeriod><duration>{int(step_seconds)}</duration><start>{int(step_epoch)}</start></timePeriod>"
        f"<value>{wh_val}</value>"
        "</Reading>"
        "<ReadingType>"
        f"<flowDirection>{wh_dir}</flowDirection>"
        "<powerOfTenMultiplier>0</powerOfTenMultiplier>"
        f"<uom>{UOM_REAL_ENERGY_WH}</uom>"
        "</ReadingType>"
        "</MirrorMeterReading>"
        "<MirrorMeterReading>"
        "<Reading>"
        f"<timePeriod><duration>{int(step_seconds)}</duration><start>{int(step_epoch)}</start></timePeriod>"
        f"<value>{varh_val}</value>"
        "</Reading>"
        "<ReadingType>"
        f"<flowDirection>{varh_dir}</flowDirection>"
        "<powerOfTenMultiplier>0</powerOfTenMultiplier>"
        f"<uom>{UOM_REACTIVE_ENERGY_VARH}</uom>"
        "</ReadingType>"
        "</MirrorMeterReading>"
        "<MirrorMeterReading>"
        "<Reading>"
        f"<timePeriod><duration>{int(step_seconds)}</duration><start>{int(step_epoch)}</start></timePeriod>"
        f"<value>{volts}</value>"
        "</Reading>"
        "<ReadingType>"
        f"<flowDirection>{FLOW_DIRECTION_NA}</flowDirection>"
        "<powerOfTenMultiplier>0</powerOfTenMultiplier>"
        f"<uom>{UOM_VOLTAGE_V}</uom>"
        "</ReadingType>"
        "</MirrorMeterReading>"
        "</MirrorMeterReadingList>"
    )


def build_mup_reading_set_xml(
    mup_id: str,
    samples: List[Dict[str, Any]],
    batch_seq: int = 1,
) -> str:
    """Build strict IEEE 2030.5-2023 MirrorMeterReadingList XML with <MirrorReadingSet>
    for a batch of per-step readings (Wh, varh, V) in the Python backend.
    """
    if not samples:
        return ""
    buckets: Dict[Tuple[int, int, int], List[Tuple[int, int, int]]] = {}
    order: List[Tuple[int, int, int]] = []

    def _add(uom: int, fdir: int, mult: int, start: int, dur: int, val: int) -> None:
        key = (uom, fdir, mult)
        if key not in buckets:
            buckets[key] = []
            order.append(key)
        buckets[key].append((start, dur, val))

    for s in samples:
        step_epoch = int(s["timestamp"])
        step_seconds = int(s["duration_sec"])
        actual_kw = float(s["actual_kw"])
        actual_kvar = float(s["actual_kvar"])
        bus_v_pu = float(s["bus_v_pu"])
        base_kv = float(s["base_kv"])
        dt_hours = step_seconds / 3600.0

        wh_dir = FLOW_DIRECTION_REVERSE if actual_kw >= 0 else FLOW_DIRECTION_FORWARD
        wh_val = int(round(abs(actual_kw * 1000.0 * dt_hours)))
        _add(UOM_REAL_ENERGY_WH, wh_dir, 0, step_epoch, step_seconds, wh_val)

        varh_dir = FLOW_DIRECTION_REVERSE if actual_kvar >= 0 else FLOW_DIRECTION_FORWARD
        varh_val = int(round(abs(actual_kvar * 1000.0 * dt_hours)))
        _add(UOM_REACTIVE_ENERGY_VARH, varh_dir, 0, step_epoch, step_seconds, varh_val)

        volts = int(round(bus_v_pu * base_kv * 1000.0))
        _add(UOM_VOLTAGE_V, FLOW_DIRECTION_NA, 0, step_epoch, step_seconds, volts)

    parts = [f'<MirrorMeterReadingList href="/mup/{mup_id}/mr" all="{len(order)}" results="{len(order)}">']
    for uom, fdir, mult in order:
        pts = buckets[(uom, fdir, mult)]
        min_start = min(p[0] for p in pts)
        max_end = max(p[0] + p[1] for p in pts)
        rs_dur = max(pts[0][1], max_end - min_start)
        mmr_mrid = f"{mup_id}-u{uom}-d{fdir}"
        rs_mrid = f"{mup_id}-u{uom}-d{fdir}-rs-{batch_seq}"
        readings_xml = "".join(
            "<Reading>"
            f"<timePeriod><duration>{dur}</duration><start>{start}</start></timePeriod>"
            f"<value>{val}</value>"
            "</Reading>"
            for start, dur, val in pts
        )
        rt_dir = f"<flowDirection>{fdir}</flowDirection>" if fdir != FLOW_DIRECTION_NA else ""
        parts.append(
            "<MirrorMeterReading>"
            f"<mRID>{normalize_mrid(mmr_mrid)}</mRID>"
            "<MirrorReadingSet>"
            f"<mRID>{normalize_mrid(rs_mrid)}</mRID>"
            f"<timePeriod><duration>{rs_dur}</duration><start>{min_start}</start></timePeriod>"
            f"{readings_xml}"
            "</MirrorReadingSet>"
            "<ReadingType>"
            f"{rt_dir}"
            f"<powerOfTenMultiplier>{mult}</powerOfTenMultiplier>"
            f"<uom>{uom}</uom>"
            "</ReadingType>"
            "</MirrorMeterReading>"
        )
    parts.append("</MirrorMeterReadingList>")
    return "".join(parts)


def build_response_xml(lfdi: str, subject_mrid: str, status: int = 3) -> str:
    return (
        "<Response>"
        f"<endDeviceLFDI>{lfdi}</endDeviceLFDI>"
        f"<status>{int(status)}</status>"
        f"<subject>{normalize_mrid(subject_mrid)}</subject>"
        "</Response>"
    )


def parse_time_xml(xml_text: str) -> Optional[int]:
    try:
        root = ET.fromstring(xml_text)
    except ET.ParseError:
        return None
    val = _find_child_text(root, "currentTime")
    return int(val) if val is not None else None


class VoltVarCurve(list):
    """Percentage points plus the IEEE 2030.5 DERUnitRefType on the Y axis."""

    def __init__(self, points, y_ref_type=2):
        super().__init__(points)
        self.y_ref_type = y_ref_type


def limit_kvar(q_kvar, active_kw, apparent_kva, rated_kvar):
    """Project the final command onto both nameplate and instantaneous limits."""
    if not all(map(math.isfinite, (q_kvar, active_kw, apparent_kva, rated_kvar))):
        raise ValueError("Non-finite inverter command or rating")
    headroom = min(rated_kvar, math.sqrt(max(0, apparent_kva**2 - active_kw**2)))
    return max(-headroom, min(headroom, q_kvar))


def parse_volt_var_curve_xml(xml_text: str) -> VoltVarCurve:
    """Extract CurveType=11 (Volt-Var) points from a DERCurveList XML payload."""
    try:
        root = ET.fromstring(xml_text)
    except ET.ParseError:
        return VoltVarCurve(DEFAULT_VOLT_VAR_POINTS)

    for elem in root.iter():
        if _local_tag(elem.tag) != "DERCurve":
            continue
        ct_text = _find_child_text(elem, "curveType")
        if ct_text is None or int(ct_text) != 11:
            continue
        x_mult = int(_find_child_text(elem, "xMultiplier") or "0")
        y_mult = int(_find_child_text(elem, "yMultiplier") or "0")
        x_scale = 10.0 ** x_mult
        y_scale = 10.0 ** y_mult

        pts: List[Tuple[float, float]] = []
        for child in elem:
            if _local_tag(child.tag) == "CurveData":
                xv = _find_child_text(child, "xvalue")
                yv = _find_child_text(child, "yvalue")
                if xv is not None and yv is not None:
                    pts.append((float(xv) * x_scale, float(yv) * y_scale))
        if pts:
            pts.sort(key=lambda p: p[0])
            return VoltVarCurve(pts, int(_find_child_text(elem, "yRefType") or 2))

    return VoltVarCurve(DEFAULT_VOLT_VAR_POINTS)


def eval_volt_var_curve(
    v_pu: float,
    curve_points: List[Tuple[float, float]],
    rated_kvar: float,
    *,
    rated_kw: Optional[float] = None,
    apparent_kva: Optional[float] = None,
    active_kw: float = 0,
) -> float:
    """Interpolate signed percentages and convert to grid-side kvar.

    IEEE 2030.5-2023 uses 1 for setMaxW, 2 for setMaxVar, 3 for statVarAvail
    and 8 for setMaxVA. Point-only curves and the legacy EGoT operator's
    value 4 use setMaxVar. The inverter has symmetric limits in both directions.
    """
    ref = getattr(curve_points, "y_ref_type", 2)
    if not math.isfinite(v_pu) or any(not math.isfinite(v) for pair in curve_points or [] for v in pair):
        raise ValueError("Non-finite Volt-Var input")
    if ref in (2, 4):
        basis = rated_kvar
    elif ref == 1 and rated_kw is not None:
        basis = rated_kw
    elif ref == 8 and apparent_kva is not None:
        basis = apparent_kva
    elif ref == 3 and apparent_kva is not None:
        basis = limit_kvar(rated_kvar, active_kw, apparent_kva, rated_kvar)
    else:
        raise ValueError(f"Unsupported or missing Volt-Var rating for yRefType={ref}")
    pts = sorted(curve_points or DEFAULT_VOLT_VAR_POINTS, key=lambda p: p[0])
    v_pct = v_pu * 100.0
    if v_pct <= pts[0][0]:
        y_pct = pts[0][1]
    elif v_pct >= pts[-1][0]:
        y_pct = pts[-1][1]
    else:
        y_pct = 0.0
        for (x0, y0), (x1, y1) in zip(pts, pts[1:]):
            if x0 <= v_pct <= x1:
                if abs(x1 - x0) < 1e-9:
                    y_pct = y1
                else:
                    frac = (v_pct - x0) / (x1 - x0)
                    y_pct = y0 + frac * (y1 - y0)
                break
    requested = basis * y_pct / 100
    if apparent_kva is None:
        return requested
    return limit_kvar(requested, active_kw, apparent_kva, rated_kvar)


def _invalid_number(value):
    raise ValueError(f"Invalid JSON number {value}")


def _number(value):
    if type(value) not in (float, int) or not math.isfinite(value):
        raise ValueError("Expected a finite number")
    return value


def _check_curve(points):
    if not isinstance(points, list) or not points:
        raise ValueError("Invalid curve")
    for x, y in points:
        _number(x)
        _number(y)


def _active(identity, epoch):
    status, start = identity["current_status"], identity["start"]
    return (
        type(status) is int
        and status in (0, 1)
        and type(start) is int
        and 0 <= start <= epoch < start + check_duration(identity["duration_sec"])
    )


def _matched_events(xml_text, kind, expected, epoch, owner):
    if not expected or not owner:
        return
    for elem in ET.fromstring(xml_text).iter():
        if _local_tag(elem.tag) != kind:
            continue
        subject = "subject" if kind == "FlowReservationResponse" else "mRID"
        if _find_child_text(elem, subject) != expected or not _find_child_text(elem, "mRID"):
            continue
        # SEP list endpoints are owner-scoped by mTLS. Reject conflicting explicit owners.
        if any(_find_child_text(elem, key) not in (None, owner) for key in ("deviceLFDI", "endDeviceLFDI")):
            continue
        try:
            if _active(
                {
                    "current_status": int(elem.findtext("{*}EventStatus/{*}currentStatus")),
                    "start": int(elem.findtext("{*}interval/{*}start")),
                    "duration_sec": int(elem.findtext("{*}interval/{*}duration")),
                },
                epoch,
            ):
                yield elem
        except (ValueError, TypeError):
            continue


def _scheduled_power(xml_text, kind, target, epoch, owner):
    tag = "opModTargetW" if kind == "DERControl" else "powerAvailable"
    for elem in _matched_events(xml_text, kind, target, epoch, owner):
        power = elem.find(".//{*}" + tag)
        if power is not None:
            return _number(
                int(_find_child_text(power, "value"))
                * 10.0 ** int(_find_child_text(power, "multiplier"))
                / 1000
            )
    return None


def parse_scheduled_kw_from_derc(xml_text, target_mrid, step_epoch, owner=None):
    return _scheduled_power(xml_text, "DERControl", target_mrid, step_epoch, owner)


def parse_scheduled_kw_from_frp(xml_text, target_mrid, step_epoch, owner=None):
    return _scheduled_power(xml_text, "FlowReservationResponse", target_mrid, step_epoch, owner)


def parse_active_dr_event(xml_text, step_epoch, target_mrid=None, owner=None):
    for event in _matched_events(xml_text, "EndDeviceControl", target_mrid, step_epoch, owner):
        reduction = event.find("{*}TargetReduction")
        if reduction is None:
            continue
        unit = _find_child_text(reduction, "type")
        value = int(_find_child_text(reduction, "value") or 0)
        if unit in ("1", "2") and value > 0:
            return target_mrid, value / (1000 if unit == "2" else 1)
    return None, 0.0


def parse_bill_to_date(xml_text: str) -> Optional[int]:
    try:
        root = ET.fromstring(xml_text)
    except ET.ParseError:
        return None
    val = _find_child_text(root, "billToDate")
    return int(val) if val is not None else None


def parse_account_balance(xml_text: str) -> Optional[int]:
    try:
        root = ET.fromstring(xml_text)
    except ET.ParseError:
        return None
    for elem in root.iter():
        if _local_tag(elem.tag) == "availableCredit":
            val = _find_child_text(elem, "value")
            if val is not None:
                return int(val)
    return None


# ---------------------------------------------------------------------------
# Circuit Backends (OpenDSS & Deterministic Mock Surrogate)
# ---------------------------------------------------------------------------


@dataclass
class SolveSnapshot:
    min_pu: float
    avg_pu: float
    max_pu: float
    losses_kw: float
    bus_pu: Dict[str, float]
    measured: Dict[str, Tuple[float, float]] = field(default_factory=dict)


class CircuitBackend:
    """Single-threaded circuit solver interface."""

    def voltage_key(self, der: DERConfig) -> str:
        return der.bus.lower()

    def get_bus_voltages_pu(self) -> Dict[str, float]:
        raise NotImplementedError

    def set_der_power(self, der_id: str, kw: float, kvar: float) -> None:
        raise NotImplementedError

    def has_load(self, load_name: str) -> bool:
        del load_name
        return False

    def prepare_disaggregated_load(self, load_name: str) -> bool:
        del load_name
        return False

    def get_original_load_kw(
        self,
        load_name: str,
        step_idx: int,
        step_seconds: int,
        start_day: int = 1,
    ) -> float:
        del load_name, step_idx, step_seconds, start_day
        return 0.0

    def set_load_kw(self, load_name: str, kw: float, *, step_idx: int = 0) -> None:
        del load_name, kw

    def solve(self, step_idx: int) -> SolveSnapshot:
        raise NotImplementedError


def compile_dss_file(dss: Any, abs_dss: str) -> None:
    """Compile an OpenDSS file safely, rewriting multi-step yearly solves and GUI plots.

    SMART-DS Master.dss files typically end with ``Solve mode=yearly stepsize=15m number=35040``
    plus ``Export monitors`` and ``Plot`` directives. Executing those verbatim on initial
    compile would block for thousands of steps or pop up GUI plot errors. When such
    directives are detected, we run in the file's directory and strip ``Plot``/``Export``
    lines and use a single snapshot solve.
    """
    with open(abs_dss, "r", encoding="utf-8", errors="replace") as f:
        raw_text = f.read()

    lowered = raw_text.lower()
    needs_sanitize = (
        "\nplot " in lowered
        or "\nexport " in lowered
        or "number=35040" in lowered
        or "mode=yearly" in lowered
    )
    if not needs_sanitize:
        dss.Text.Command(f"Compile ({abs_dss})")
        if any(line.strip().lower().startswith("solve") for line in raw_text.splitlines()):
            _require_solution(dss)
        return

    prev_cwd = os.getcwd()
    dss_dir = os.path.dirname(abs_dss)
    try:
        os.chdir(dss_dir)
        for raw_line in raw_text.splitlines():
            stripped = raw_line.strip()
            if not stripped or stripped.startswith("//") or stripped.startswith("!"):
                continue
            low = stripped.lower()
            if low.startswith("plot ") or low.startswith("export "):
                continue
            if low.startswith("solve"):
                dss.Text.Command("Set mode=snapshot")
                dss.Solution.SolveSnap()
                _require_solution(dss)
                continue
            dss.Text.Command(stripped)
    finally:
        os.chdir(prev_cwd)


def _require_solution(dss: Any) -> None:
    if not dss.Solution.Converged():
        raise RuntimeError(f"OpenDSS did not converge at hour {dss.Solution.DblHour()}")
    for label, values in (
        ("node voltages", dss.Circuit.AllBusMagPu()),
        ("node phasors", dss.Circuit.AllBusVolts()),
        ("losses", dss.Circuit.Losses()),
        ("substation power", dss.Circuit.TotalPower()),
    ):
        if not len(values) or not all(math.isfinite(x) for x in values):
            raise RuntimeError(f"Invalid OpenDSS {label}")


def _compile_circuit(path: str) -> Any:
    import opendssdirect

    dss = opendssdirect.NewContext()
    cwd = os.getcwd()
    try:
        compile_dss_file(dss, os.path.abspath(path))
    finally:
        os.chdir(cwd)
    dss.Text.Command("Set mode=snapshot")
    dss.Solution.SolveSnap()
    _require_solution(dss)
    return dss


@dataclass(frozen=True)
class _Connection:
    bus: str
    nodes: Tuple[int, ...]
    phases: int
    conn: str
    kv: float

    @property
    def terminal(self) -> str:
        return self.bus + "".join(f".{node}" for node in self.nodes)

    def voltage(self, volts: Dict[Tuple[str, int], complex]) -> float:
        v = [volts[self.bus, node] if node else 0j for node in self.nodes]
        if self.phases == 1:
            return abs(v[0] - v[1]) / (1000 * self.kv)
        # DSS specifies multiphase kV line-to-line.
        if self.conn == "delta":
            pairs = list(zip(v, v[1:] + v[:1]))[:self.phases]
            return sum(abs(a - b) for a, b in pairs) / len(pairs) / (1000 * self.kv)
        return sum(abs(x - v[-1]) for x in v[:-1]) / self.phases / (1000 * self.kv / math.sqrt(3))


def _resolve_connection(dss: Any, bus: str, phases: int, kv: float, conn: str = "") -> _Connection:
    name, *suffix = bus.lower().split(".")
    if dss.Circuit.SetActiveBus(name) < 0:
        raise ValueError(f"Unknown OpenDSS bus {bus}")
    base = dss.Bus.kVBase()
    if not math.isfinite(base) or base <= 0:
        raise ValueError(f"Missing voltage base at {bus}, run CalcVoltageBases")
    available = list(dss.Bus.Nodes())
    nodes = [int(x) for x in suffix]
    if phases not in (1, 2, 3):
        raise ValueError(f"Unsupported phase count {phases} at {bus}")
    conn = conn.lower() or ("delta" if phases == 1 and len(nodes) == 2 and nodes[-1] else "wye")
    if conn not in ("wye", "delta"):
        raise ValueError(f"Unsupported connection {conn} at {bus}")
    count = phases if conn == "wye" else min(3, phases + 1)
    if not nodes:
        nodes = sorted(n for n in available if n > 0)[:count]
    if conn == "wye" and len(nodes) == phases:
        nodes.append(0)
    if (
        len(nodes) != count + int(conn == "wye")
        or len(set(nodes)) != len(nodes)
        or 0 in nodes[:count]
        or any(n and n not in available for n in nodes)
    ):
        raise ValueError(f"Invalid conductors {nodes} for {phases}-phase {conn} service at {bus}")
    nominal = base
    if phases > 1:
        nominal *= math.sqrt(3)
    elif conn == "delta":
        # Center-tapped secondary legs are 180 degrees apart, unlike a 120 degree pair.
        va = dss.Bus.VMagAngle()
        angle = abs(va[2 * available.index(nodes[0]) + 1] - va[2 * available.index(nodes[1]) + 1])
        nominal *= 2 if math.cos(math.radians(angle)) < -0.866 else math.sqrt(3)
    if kv and not math.isclose(kv, nominal, rel_tol=0.02):
        raise ValueError(f"Incompatible voltage at {bus}: {kv} kV, expected {nominal:.5g} kV ({conn})")
    return _Connection(name, tuple(nodes), phases, conn, nominal)


def _add_generator(dss: Any, der_id: str, service: _Connection, kw: float = 0.0) -> None:
    # DSS derives its voltage base when kV is assigned. Set phases and connection first.
    dss.Text.Command(
        f"New Generator.{der_id} Phases={service.phases} Bus1={service.terminal} "
        f"Conn={service.conn} kV={service.kv} kW={kw} kvar=0"
    )


def _voltages(dss: Any, services: Dict[str, _Connection]) -> Tuple[Dict[str, float], List[float]]:
    names = dss.Circuit.AllNodeNames()
    mags = dss.Circuit.AllBusMagPu()
    raw = dss.Circuit.AllBusVolts()
    phasors = {}
    grouped: Dict[str, List[float]] = {}
    pu = {}
    energized = []
    for key, mag, re, im in zip(names, mags, raw[::2], raw[1::2], strict=True):
        bus, node = key.lower().rsplit(".", 1)
        phasors[bus, int(node)] = complex(re, im)
        pu[key.lower()] = mag
        if mag > 0:
            energized.append(mag)
            grouped.setdefault(bus, []).append(mag)
    if not energized:
        raise RuntimeError("OpenDSS returned no energized nodes")
    for bus, values in grouped.items():
        pu[bus] = sum(values) / len(values)
    for service in services.values():
        pu[service.terminal] = service.voltage(phasors)
    if not all(math.isfinite(v) for v in pu.values()):
        raise RuntimeError("Non-finite service voltage")
    return pu, energized


def _terminal_power(dss: Any, index: int) -> Tuple[float, float]:
    dss.Generators.Idx(index)
    element = dss.CktElement
    size = 2 * element.NumConductors()
    powers = element.Powers()[:size]
    if not size or len(powers) != size or not all(math.isfinite(v) for v in powers):
        raise RuntimeError(f"Invalid terminal powers on {element.Name()}")
    # Powers are into the first terminal, in kW and kvar, including the neutral once.
    p, q = -sum(powers[::2]), -sum(powers[1::2])
    if not math.isfinite(p) or not math.isfinite(q):
        raise RuntimeError(f"Non-finite total power on {element.Name()}")
    return p, q


def _epoch_seconds(epoch: int, zone=timezone.utc) -> int:
    dt = datetime.fromtimestamp(epoch, zone)
    return int((dt - datetime(dt.year, 1, 1, tzinfo=zone)).total_seconds())


def _load_services(dss: Any) -> Dict[str, Tuple[str, str, int]]:
    """Map each load to its explicit terminal, including non-default phase and neutral."""
    result = {}
    idx = dss.Loads.First()
    while idx:
        element = dss.CktElement
        bus = element.BusNames()[0].lower().split(".")[0]
        terminal = bus + "".join(f".{node}" for node in element.NodeOrder()[:element.NumConductors()])
        result[dss.Loads.Name().lower()] = (
            terminal, "delta" if dss.Loads.IsDelta() else "wye", element.NumPhases()
        )
        idx = dss.Loads.Next()
    return result


class OpenDSSBackend(CircuitBackend):
    """Real OpenDSSDirect backend. Must be called strictly single-threaded."""

    def __init__(
        self,
        dss_file: str,
        topology: TopologyConfig,
        step_seconds: int,
        start_epoch: Optional[int] = None,
        *,
        compiled: Any = None,
    ) -> None:
        if step_seconds <= 0:
            raise ValueError("OpenDSS step duration must be positive")
        self.step_seconds = step_seconds
        self._dss = dss = compiled if compiled is not None else _compile_circuit(dss_file)
        self._load_profiles: Dict[str, OpenDSSLoadProfile] = capture_opendss_loads(dss, step_seconds)
        loads = _load_services(dss)
        self.zone = ZoneInfo(topology.timezone)
        load_index = index_loads(loads)
        self.matched_houses = set()
        for house in topology.houses.values():
            match = resolve_load_name(house.bus, load_index, house.load_name)
            if match:
                house.load_name = match
                self.matched_houses.add(house.house_id)
        by_bus = {}
        for service in loads.values():
            by_bus.setdefault(service[0].split(".")[0], set()).add(service)

        self.services: Dict[str, _Connection] = {}
        for der in topology.ders.values():
            bus, conn = der.bus.lower(), der.conn.lower()
            if "." not in bus:
                house = topology.houses.get(der.effective_house_id)
                matched = loads.get(house.load_name.lower()) if house else None
                choices = {
                    svc for svc in by_bus.get(bus, ())
                    if svc[2] == der.phases and (not conn or conn == svc[1])
                }
                if matched in choices:
                    bus, conn, _ = matched
                elif len(choices) == 1:
                    bus, conn, _ = next(iter(choices))
                elif choices:
                    raise ValueError(f"Ambiguous service at {bus} for {der.der_id}. Specify conductor nodes.")
            svc = _resolve_connection(dss, bus, der.phases, der.kv, conn)
            self.services[der.der_id] = svc
            der.kv = svc.kv
        for der_id, svc in self.services.items():
            _add_generator(dss, der_id, svc)

        # Cache OpenDSS integer indices once so per-step updates write directly to
        # dss.Loads / dss.Generators properties without per-element string parsing.
        self._load_idx: Dict[str, int] = {}
        l_idx = dss.Loads.First()
        while l_idx > 0:
            self._load_idx[str(dss.Loads.Name()).strip().lower()] = int(l_idx)
            l_idx = dss.Loads.Next()

        self._gen_idx: Dict[str, int] = {}
        g_idx = dss.Generators.First()
        while g_idx > 0:
            self._gen_idx[str(dss.Generators.Name()).strip().lower()] = int(g_idx)
            g_idx = dss.Generators.Next()

        dss.Text.Command(f"Set mode=yearly stepsize={step_seconds}s number=1")
        self._replay: Dict[str, OpenDSSLoadProfile] = {}
        self.set_epoch(start_epoch)

    def set_epoch(self, epoch: Optional[int]) -> None:
        self._epoch = epoch
        offset = _epoch_seconds(epoch, self.zone) if epoch is not None else 0
        if getattr(self, "_offset_s", None) == offset:
            return
        self._offset_s = offset
        # Native DSS rounds to the nearest interval end. For irregular shapes or
        # differing cadences this can select yesterday's last point at step zero.
        for key, profile in self._load_profiles.items():
            if profile.pmult and (profile.interval_s != self.step_seconds or offset % self.step_seconds):
                self._detach_shape(key)
                self._replay[key] = profile
        self._replay_shapes(0)
        # Fixed-interval DSS shapes label sample zero by the end of interval zero.
        # Prime the controller at that sample without consuming a time-series step.
        solution = self._dss.Solution
        solution.DblHour((self._offset_s + self.step_seconds) / 3600)
        solution.SolveSnap()
        _require_solution(self._dss)
        solution.DblHour(self._offset_s / 3600)

    def voltage_key(self, der: DERConfig) -> str:
        return self.services[der.der_id].terminal

    def has_load(self, load_name: str) -> bool:
        return (load_name or "").strip().lower() in self._load_profiles

    def _detach_shape(self, key: str) -> None:
        self._dss.Loads.Idx(self._load_idx[key])
        self._dss.Loads.Daily("")
        self._dss.Loads.Yearly("")

    def _write_load(self, key: str, kw: float, kvar: float) -> None:
        if not math.isfinite(kw) or not math.isfinite(kvar):
            raise ValueError(f"Non-finite demand for load {key}")
        self._dss.Loads.Idx(self._load_idx[key])
        self._dss.Loads.kW(kw)
        # DSS recomputes kvar from power factor when kW is set. Restore Q last.
        self._dss.Loads.kvar(kvar)

    def _profile_offset(self, step_idx):
        if self._epoch is None:
            return self._offset_s
        elapsed = step_idx * self.step_seconds
        return _epoch_seconds(self._epoch + elapsed, self.zone) - elapsed

    def _replay_shapes(self, step_idx: int) -> None:
        for key, profile in self._replay.items():
            self._write_load(key, *profile.power_at(step_idx, self.step_seconds, offset_s=self._profile_offset(step_idx)))

    def prepare_disaggregated_load(self, load_name: str) -> bool:
        key = load_name.strip().lower()
        if key not in self._load_idx:
            return False
        self._replay.pop(key, None)
        self._detach_shape(key)
        return True

    def get_original_load_kw(
        self,
        load_name: str,
        step_idx: int,
        step_seconds: int,
        start_day: int = 1,
    ) -> float:
        prof = self._load_profiles.get((load_name or "").strip().lower())
        if prof is None:
            return 0.0
        p, _ = prof.power_at(step_idx, step_seconds, start_day, offset_s=self._profile_offset(step_idx))
        return max(0.0, p)

    def set_load_kw(
        self, load_name: str, kw: float, kvar: Optional[float] = None, *, step_idx: int = 0
    ) -> None:
        prof = self._load_profiles.get((load_name or "").strip().lower())
        if prof is None:
            return
        if kvar is None:
            _, kvar = prof.power_at(step_idx, self.step_seconds, offset_s=self._profile_offset(step_idx))
        self._write_load(prof.dss_name.lower(), max(float(kw), 0.0), float(kvar))

    def get_active_load_kw(self, load_name: str) -> Optional[float]:
        idx = self._load_idx.get(load_name.strip().lower())
        if idx is None:
            return None
        self._dss.Loads.Idx(idx)
        return float(self._dss.Loads.kW())

    def get_bus_voltages_pu(self) -> Dict[str, float]:
        return _voltages(self._dss, self.services)[0]

    def set_der_power(self, der_id: str, kw: float, kvar: float) -> None:
        if not math.isfinite(kw) or not math.isfinite(kvar):
            raise ValueError(f"Non-finite dispatch for {der_id}")
        generators = self._dss.Generators
        generators.Idx(self._gen_idx[der_id.lower()])
        generators.kW(float(kw))
        generators.kvar(float(kvar))

    def solve(self, step_idx: int) -> SolveSnapshot:
        dss = self._dss
        self._replay_shapes(step_idx)
        dss.Solution.DblHour((self._profile_offset(step_idx) + step_idx * self.step_seconds) / 3600)
        dss.Solution.Solve()
        _require_solution(dss)
        bus_pu, mags = _voltages(dss, self.services)
        return SolveSnapshot(
            min_pu=min(mags),
            avg_pu=sum(mags) / len(mags),
            max_pu=max(mags),
            losses_kw=dss.Circuit.Losses()[0] / 1000.0,
            bus_pu=bus_pu,
            measured={name: _terminal_power(dss, self._gen_idx[name.lower()]) for name in self.services},
        )


class MockOpenDSSBackend(CircuitBackend):
    """Deterministic linear power-flow surrogate for testing without OpenDSSDirect.

    Uses a scenario-independent native feeder load & voltage excursion profile so
    ``--scenario baseline`` and grid-service runs experience identical native
    feeder conditions for apples-to-apples comparisons.
    """

    def __init__(
        self,
        topology: TopologyConfig,
        scenario: str,
        mock_loads: Optional[Dict[str, List[float]]] = None,
    ) -> None:
        self._topology = topology
        for der in topology.ders.values():
            if not der.kv:  # Synthetic feeders have no DSS voltage bases.
                der.kv = 0.24
        self._scenario = scenario
        all_buses = (
            set(topology.node_capacities.keys())
            | {der.bus for der in topology.ders.values()}
            | {h.bus for h in topology.houses.values() if h.bus}
        )
        self._buses = sorted({b.lower() for b in all_buses if b})
        self._der_power: Dict[str, Tuple[float, float]] = {
            der_id: (0.0, 0.0) for der_id in topology.ders
        }
        self._mock_load_series: Dict[str, List[float]] = {
            k.strip().lower(): [max(0.0, float(v)) for v in vals]
            for k, vals in (mock_loads or {}).items()
            if vals
        }
        self._load_bus: Dict[str, str] = {
            h.load_name.strip().lower(): h.bus.strip().lower()
            for h in topology.houses.values()
            if h.load_name and h.bus
        }
        self._active_load_kw: Dict[str, float] = {}
        self._last_orig_load_kw: Dict[str, float] = {}
        self._bus_pu: Dict[str, float] = {}
        self._init_base_voltages(step_idx=0)

    @staticmethod
    def _base_v_for_step(step_idx: int) -> float:
        # Native feeder voltage profile alternates high-voltage (1.055 pu) and
        # low-voltage (0.945 pu) conditions outside the [0.98, 1.02] deadband.
        return 1.055 if step_idx % 2 == 0 else 0.945

    def _init_base_voltages(self, step_idx: int) -> None:
        base_v = self._base_v_for_step(step_idx)
        for bus in self._buses:
            self._bus_pu[bus] = base_v

    def has_load(self, load_name: str) -> bool:
        return (load_name or "").strip().lower() in self._mock_load_series

    def prepare_disaggregated_load(self, load_name: str) -> bool:
        return self.has_load(load_name)

    def get_original_load_kw(
        self,
        load_name: str,
        step_idx: int,
        step_seconds: int,
        start_day: int = 1,
    ) -> float:
        del step_seconds, start_day
        key = (load_name or "").strip().lower()
        series = self._mock_load_series.get(key)
        if not series:
            return 0.0
        val = float(series[int(step_idx) % len(series)])
        self._last_orig_load_kw[key] = val
        return val

    def set_load_kw(self, load_name: str, kw: float, *, step_idx: int = 0) -> None:
        key = (load_name or "").strip().lower()
        if key in self._mock_load_series:
            self._active_load_kw[key] = max(0.0, float(kw))

    def get_active_load_kw(self, load_name: str) -> Optional[float]:
        return self._active_load_kw.get((load_name or "").strip().lower())

    def get_bus_voltages_pu(self) -> Dict[str, float]:
        return dict(self._bus_pu)

    def set_der_power(self, der_id: str, kw: float, kvar: float) -> None:
        self._der_power[der_id] = (float(kw), float(kvar))

    def solve(self, step_idx: int) -> SolveSnapshot:
        base_v = self._base_v_for_step(step_idx)
        bus_p: Dict[str, float] = {b: 0.0 for b in self._buses}
        bus_q: Dict[str, float] = {b: 0.0 for b in self._buses}

        for der_id, der in self._topology.ders.items():
            p_kw, q_kvar = self._der_power.get(der_id, (0.0, 0.0))
            b = der.bus.lower()
            bus_p[b] = bus_p.get(b, 0.0) + p_kw
            bus_q[b] = bus_q.get(b, 0.0) + q_kvar

        # Incorporate Option B base-load reduction (+kW relief relative to original house load)
        for lkey, active_kw in self._active_load_kw.items():
            orig_kw = self._last_orig_load_kw.get(
                lkey, self.get_original_load_kw(lkey, step_idx, 300)
            )
            b = self._load_bus.get(lkey, lkey)
            if b in bus_p:
                bus_p[b] += orig_kw - active_kw

        solved_pu: Dict[str, float] = {}
        net_sq_sum = 0.0
        base_load_kw = 18.0
        base_load_kvar = 6.0
        for idx, b in enumerate(self._buses):
            # Slight spatial impedance gradient across buses + LinDistFlow P/Q sensitivity.
            spatial_offset = -0.0015 * idx
            solved_pu[b] = round(
                base_v + spatial_offset + 0.0015 * bus_p[b] + 0.0035 * bus_q[b], 5
            )
            net_p = base_load_kw - bus_p[b]
            net_q = base_load_kvar - bus_q[b]
            net_sq_sum += net_p * net_p + net_q * net_q

        vals = list(solved_pu.values()) or [1.0]
        losses_kw = round(6.5 + 0.006 * net_sq_sum, 4)
        snap = SolveSnapshot(
            min_pu=min(vals),
            avg_pu=sum(vals) / len(vals),
            max_pu=max(vals),
            losses_kw=losses_kw,
            bus_pu=solved_pu,
        )
        # Prepare next step's pre-dispatch base voltage for closed-loop Volt-Var sensing.
        next_base = self._base_v_for_step(step_idx + 1)
        for idx, b in enumerate(self._buses):
            self._bus_pu[b] = round(next_base - 0.0015 * idx, 5)
        return snap


# ---------------------------------------------------------------------------
# Live Concurrent 5-Phase ESI Co-Simulator
# ---------------------------------------------------------------------------


def resolve_egot_client_binary(explicit: Optional[str] = None) -> Optional[str]:
    """Locate the compiled Go egot-client binary (if available)."""
    candidates: List[str] = []
    if explicit:
        candidates.append(explicit)
    env_bin = os.environ.get("EGOT_CLIENT_BIN", "").strip()
    if env_bin:
        candidates.append(env_bin)
    repo_root = os.path.dirname(_SCRIPT_DIR)
    candidates.append(os.path.join(repo_root, "bin", "egot-client"))
    which_bin = shutil.which("egot-client")
    if which_bin:
        candidates.append(which_bin)
    for path in candidates:
        if path and os.path.isfile(path) and os.access(path, os.X_OK):
            return os.path.abspath(path)
    return None


class GoFleetWorkerBridge:
    """JSON-lines IPC bridge driving `egot-client --mode=fleet-worker` for up to 10,000+ mTLS DERs."""

    def __init__(
        self,
        binary_path: str,
        server_url: str,
        ca_path: str,
        topology: TopologyConfig,
        concurrency: int,
        step_seconds: int,
        mup_post_rate: int,
        command_timeout: float = 120.0,
    ) -> None:
        topology.validate_manifest()
        self._ders = topology.ders
        self._timeout = command_timeout
        self._stderr = deque(maxlen=16)
        self._proc = None
        self._drainer = None
        check_duration(step_seconds)
        check_duration(mup_post_rate)
        fd, self._manifest_path = tempfile.mkstemp(prefix="egot_fleet_", suffix=".json")
        try:
            with os.fdopen(fd, "w") as f:
                json.dump(
                    {
                        "ders": {
                            key: {
                                "cert": d.cert,
                                "key": d.key,
                                "rated_kw": d.rated_kw,
                                "lfdi": d.lfdi,
                                "sfdi": d.sfdi,
                            }
                            for key, d in self._ders.items()
                        }
                    },
                    f,
                    allow_nan=False,
                )
            self._proc = subprocess.Popen(
                [
                    binary_path,
                    "--mode=fleet-worker",
                    "--server",
                    server_url,
                    "--ca",
                    ca_path,
                    "--manifest",
                    self._manifest_path,
                    "--concurrency",
                    str(max(1, concurrency)),
                    "--step-seconds",
                    str(step_seconds),
                    "--post-rate",
                    str(mup_post_rate),
                ],
                stdin=subprocess.PIPE,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                bufsize=0,
            )
            os.set_blocking(self._proc.stdin.fileno(), False)
            self._drainer = threading.Thread(target=self._drain, args=(self._proc.stderr,), daemon=True)
            self._drainer.start()
        except BaseException:
            self._dispose()
            raise

    MAX_FRAME = 64 << 20

    def _drain(self, stream):
        while chunk := stream.read(4096):
            self._stderr.append(chunk)

    def _exchange(self, frame, timeout):
        # One outstanding command. Bound writes too, in case the worker stops reading.
        deadline = time.monotonic() + timeout
        with selectors.DefaultSelector() as selector:

            def ready():
                if not selector.select(max(0, deadline - time.monotonic())) or time.monotonic() >= deadline:
                    raise TimeoutError("fleet-worker command deadline exceeded")

            proc = self._proc
            selector.register(proc.stdin, selectors.EVENT_WRITE)
            view = memoryview(frame)
            while view:
                ready()
                view = view[os.write(proc.stdin.fileno(), view) :]
            selector.unregister(proc.stdin)
            selector.register(proc.stdout, selectors.EVENT_READ)
            line = bytearray()
            while True:
                ready()
                chunk = os.read(proc.stdout.fileno(), 65536)
                if not chunk:
                    raise RuntimeError("unexpected EOF from fleet-worker")
                line.extend(chunk)
                if len(line) > self.MAX_FRAME:
                    raise ValueError("oversized response")
                if b"\n" in chunk:
                    if not line.endswith(b"\n") or line.count(b"\n") != 1:
                        raise ValueError("unexpected response framing")
                    return json.loads(
                        line, parse_constant=_invalid_number, parse_float=lambda x: _number(float(x))
                    )

    def _validate(self, payload, result):
        cmd = payload["cmd"]
        if not isinstance(result, dict) or result.get("cmd") != cmd:
            raise ValueError(f"expected response for {cmd}")
        if result.get("ok") is not True or type(result.get("errors")) is not int or result["errors"] != 0:
            raise RuntimeError(result.get("error") or result.get("first_error") or f"{cmd} failed")
        if result.get("error") or result.get("first_error"):
            raise ValueError("contradictory worker error")
        if not isinstance(result.get("http_stats"), dict):
            raise ValueError("missing HTTP statistics")
        if cmd != "shutdown" and (
            type(result.get("processed")) is not int or result["processed"] != len(self._ders)
        ):
            raise ValueError("incomplete fleet coverage")
        if cmd == "register" and (
            type(result.get("registered")) is not int or result["registered"] != len(self._ders)
        ):
            raise ValueError("incomplete registration")
        if cmd in ("step", "flush_mup"):
            for counter in ("flushed_clients", "flushed_readings"):
                if type(result.get(counter)) is not int or result[counter] < 0:
                    raise ValueError(f"invalid {counter}")
            if (
                result["flushed_clients"] > len(self._ders)
                or result["flushed_clients"] > result["flushed_readings"]
            ):
                raise ValueError("inconsistent flush counts")
            if cmd == "step" and payload.get("force_flush") and result["flushed_clients"] != len(self._ders):
                raise ValueError("incomplete final telemetry flush")
        field = {"register": "der_meta", "poll_controls": "controls", "settle": "settlement"}.get(cmd)
        if payload.get("poll_controls"):
            field = "controls"
        if field:
            if not isinstance(result.get(field), dict) or result[field].keys() != self._ders.keys():
                raise ValueError(f"incomplete {field}")
            for key, item in result[field].items():
                der = self._ders[key]
                if field == "settlement":
                    for amount in ("bill_credit_usd", "ppy_credit_usd"):
                        _number(item[amount])
                    continue
                if item["lfdi"] != der.lfdi:
                    raise ValueError(f"wrong owner for {key}")
                if field == "der_meta":
                    if item["sfdi"] != der.sfdi or item["edev_id"] != der.sfdi_numeric or not item["mup_id"]:
                        raise ValueError(f"wrong device registration for {key}")
                    continue
                for flag, power, event, target in (
                    ("has_power", "power_kw", "power_event", "subject"),
                    ("shed_active", "shed_kw", "shed_event", "dr_mrid"),
                ):
                    _number(item[power])
                    if type(item[flag]) is not bool or item[flag] != (event in item):
                        raise ValueError(f"invalid control for {key}")
                    if item[flag]:
                        identity = item[event]
                        expected = payload["awards"][key][target]
                        if (
                            not expected
                            or identity["subject"] != expected
                            or not identity["mrid"]
                            or (flag == "shed_active" and (identity["mrid"] != expected or item[power] <= 0))
                            or not _active(identity, payload["epoch"])
                        ):
                            raise ValueError(f"unexpected {event} for {key}")
                if "volt_var_curve" in item:
                    _check_curve(item["volt_var_curve"])
        if cmd == "bid" and payload.get("scenario") == "volt-var":
            if result["volt_var_curves"].keys() != self._ders.keys():
                raise ValueError("incomplete volt-var curves")
        for key, curve in result.get("volt_var_curves", {}).items():
            if key not in self._ders:
                raise ValueError("unknown curve owner")
            _check_curve(curve)

    def send(self, payload: Dict[str, Any]) -> Dict[str, Any]:
        for name in ("lsl", "bids", "telemetry"):
            for sample in payload.get(name, {}).values():
                check_duration(sample["duration_sec"])
                if "shed_duration_sec" in sample:
                    check_duration(sample["shed_duration_sec"])
        frame = json.dumps(payload, separators=(",", ":"), allow_nan=False).encode() + b"\n"
        if len(frame) > self.MAX_FRAME:
            raise ValueError("oversized fleet-worker command")
        cmd = payload["cmd"]
        if self._proc is None:
            raise RuntimeError("fleet-worker is closed")
        try:
            result = self._exchange(frame, min(3, self._timeout) if cmd == "shutdown" else self._timeout)
            self._validate(payload, result)
            return result
        except BaseException as exc:
            self._dispose()
            if not isinstance(exc, Exception):
                raise
            tail = b"".join(self._stderr).decode(errors="replace")[-2048:]
            raise RuntimeError(f"fleet-worker {cmd}: {exc} {tail}") from exc

    def _dispose(self):
        proc, self._proc = self._proc, None
        try:
            if proc is not None:
                if proc.poll() is None:
                    proc.terminate()
                try:
                    proc.wait(timeout=2)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()
                except BaseException:
                    proc.kill()
                    proc.wait()
                    raise
                if self._drainer and self._drainer.ident is not None:
                    self._drainer.join(timeout=1)
                for stream in (proc.stdin, proc.stdout, proc.stderr):
                    stream.close()
        finally:
            try:
                os.unlink(self._manifest_path)
            except FileNotFoundError:
                pass

    def close(self) -> None:
        try:
            if self._proc is not None and self._proc.poll() is None:
                self.send({"cmd": "shutdown"})
                self._proc.wait(timeout=2)
        except (RuntimeError, subprocess.TimeoutExpired) as exc:
            logger.warning("Worker shutdown failed: %s", exc)
        finally:
            self._dispose()


@dataclass
class DERRuntimeState:
    config: DERConfig
    session: Optional[MTLSSession]
    edev_href: str = ""
    mup_id: str = ""
    volt_var_points: List[Tuple[float, float]] = field(
        default_factory=lambda: list(DEFAULT_VOLT_VAR_POINTS)
    )
    has_custom_vv_curve: bool = False
    last_frq_mrid: Optional[str] = None
    last_dr_mrid: Optional[str] = None
    model: Optional[DERPhysicalModel] = None
    last_flex: Optional[DERFlexibility] = None
    mup_buffer: List[Dict[str, Any]] = field(default_factory=list)
    mup_stagger_offset: int = 0
    mup_batch_seq: int = 0


class TraceWriter:
    """One JSONL partition per interval. Keep only small legacy previews inline."""

    INLINE_LIMIT = 4096

    def __init__(self, root, scenario, steps):
        self.root, self.steps = root, steps
        self.directory = f"{scenario}_traces"
        os.makedirs(os.path.join(root, self.directory), exist_ok=True)
        self.devices, self.voltages = {}, []
        self.parts = []

    def write(self, step, samples, voltages):
        if step != len(self.parts):
            raise ValueError("Expected contiguous trace partitions")
        part = os.path.join(self.directory, f"{step:06d}.jsonl")
        with open(os.path.join(self.root, part), "w", encoding="utf-8") as stream:
            stream.write(json.dumps({"step": step, "bus_voltages_pu": voltages}, allow_nan=False) + "\n")
            for device, item in samples.items():
                stream.write(json.dumps(dict(item, der_id=device), separators=(",", ":"), allow_nan=False) + "\n")
                if len(samples) * self.steps <= self.INLINE_LIMIT:
                    self.devices.setdefault(device, []).append(item)
        if len(voltages) * self.steps <= self.INLINE_LIMIT and len(self.voltages) == step:
            self.voltages.append(voltages)
        else:
            self.voltages.clear()
        self.parts.append(part)

    def fields(self):
        if len(self.parts) != self.steps:
            raise ValueError("Incomplete state trace")
        return dict(trace_partitions=self.parts, der_state_trace=self.devices,
                    step_bus_voltages_pu=self.voltages)


def postprocess_privacy(summary):
    import analyze_privacy
    import gc

    # Detached HouseEvents and appliance models can reference one another.
    gc.collect()

    path = summary["json_path"]
    directory = os.path.dirname(path)
    report = analyze_privacy.analyze_run_dir(directory, summary_path=path)
    summary.update(privacy_report_path=os.path.join(directory, "privacy_report.json"),
                   privacy_table_tex_path=os.path.join(directory, "privacy_table.tex"),
                   privacy_k_min=report["esi_crowd_blending"]["k_min"])


class LiveCoSimulator:
    """Runs the 5-phase IEEE 2030.5 ESI loop concurrently over per-DER mTLS."""

    def __init__(
        self,
        topology: TopologyConfig,
        circuit: CircuitBackend,
        server_url: str,
        ca_path: str,
        scenario: str,
        step_seconds: int,
        steps: int,
        workers: int,
        out_dir: str,
        dss_file: str = "",
        start_epoch: Optional[int] = None,
        power_kw_override: Optional[float] = None,
        timeout: float = 10.0,
        retries: int = 2,
        mup_post_rate: int = 3600,
        client_backend: Optional[str] = None,
        egot_client_bin: Optional[str] = None,
        operator_url: str = DEFAULT_OPERATOR_URL,
        interval_rates: Optional[List[Dict[str, Any]]] = None,
    ) -> None:
        topology.validate_manifest()
        normalize_frq_duration(step_seconds)
        check_duration(mup_post_rate)
        if mup_post_rate > step_seconds and mup_post_rate % step_seconds:
            raise ValueError("MUP post rate must span a whole number of steps")
        if steps < 1 or (start_epoch is not None and start_epoch <= 0):
            raise ValueError("Live runs require positive steps and start epoch")
        self.topology = topology
        self.interval_rates = interval_rates or []
        self.circuit = circuit
        self.server_url = server_url.rstrip("/")
        self.ca_path = os.path.abspath(ca_path)
        self.scenario = scenario
        self.step_seconds = int(step_seconds)
        self.steps = int(steps)
        self.workers = max(1, int(workers))
        self.out_dir = os.path.abspath(out_dir)
        self.dss_file = dss_file
        self.power_kw_override = power_kw_override
        self.mup_post_rate = max(60, int(mup_post_rate))
        self.steps_per_mup_post = max(1, self.mup_post_rate // max(1, self.step_seconds))
        self.tracker = LatencyTracker()

        resolved_bin = resolve_egot_client_binary(egot_client_bin)
        if client_backend == "go":
            if not resolved_bin:
                raise RuntimeError(
                    "client-backend=go requested but egot-client binary not found; run `make build-client`"
                )
            self.client_backend = "go"
        elif client_backend == "python":
            self.client_backend = "python"
        else:
            # Default to Go fleet-worker when egot-client binary is built, else fallback to Python.
            self.client_backend = "go" if resolved_bin else "python"

        self._go_bridge: Optional[GoFleetWorkerBridge] = None
        if start_epoch is not None:
            self.start_epoch = int(start_epoch)
        else:
            # Align to a clean boundary divisible by step_seconds.
            now_s = int(time.time())
            self.start_epoch = now_s - (now_s % max(60, self.step_seconds))

        if isinstance(self.circuit, OpenDSSBackend):
            self.circuit.set_epoch(self.start_epoch)

        # Persistent MTLSSession per DER when using the Python backend; Go fleet-worker
        # owns per-DER mTLS sessions inside a single Go process when client_backend == "go".
        self.states: Dict[str, DERRuntimeState] = {}
        for der_id, der_cfg in topology.ders.items():
            sess: Optional[MTLSSession] = None
            if self.client_backend == "python":
                sess = MTLSSession(
                    base_url=self.server_url, cert_path=der_cfg.cert, key_path=der_cfg.key,
                    ca_path=self.ca_path, timeout=timeout, retries=retries, tracker=self.tracker,
                )
            vv_pts = (
                list(der_cfg.volt_var_curve)
                if der_cfg.volt_var_curve
                else list(DEFAULT_VOLT_VAR_POINTS)
            )
            vv_pts = VoltVarCurve(vv_pts, int(der_cfg.model_params.get("y_ref_type", 2)))
            m_params = dict(der_cfg.model_params)
            m_params["step_seconds"] = self.step_seconds
            m_params["timezone"] = topology.timezone
            m_params.setdefault("rated_kw", der_cfg.rated_kw)
            phys_model = create_der_model(der_cfg.der_type, m_params) if der_cfg.der_type else None
            self.states[der_id] = DERRuntimeState(
                config=der_cfg,
                session=sess,
                edev_href=f"/edev/{der_cfg.sfdi_numeric}",
                mup_id=normalize_mrid(f"mup-{der_id}"),
                volt_var_points=vv_pts,
                has_custom_vv_curve=bool(der_cfg.volt_var_curve),
                model=phys_model,
                mup_stagger_offset=fnv1a_32(der_id) % self.steps_per_mup_post,
            )

        # Couple house-level dhw-event-gen schedules & precompute Option B uncoordinated P_der_uncoord(t).
        self.house_bundles: Dict[str, HouseDHWBundle] = {}
        self.house_uncoord_kw: Dict[str, List[float]] = {}
        self.disaggregated_houses: List[HouseConfig] = []
        self.missing_house_loads: List[Dict[str, str]] = []

        members = {}
        for _, st in sorted(self.states.items()):
            members.setdefault(st.config.effective_house_id, []).append(st)
        self.by_owner = {st.config.lfdi: key for key, st in self.states.items()}
        self.physics_order = sorted(self.states.items(), key=lambda item: item[1].config.der_type == "water_heater")
        for house_id, house_cfg in sorted(self.topology.houses.items()):
            if not house_cfg.dhw_profile.enabled:
                continue
            member_states = members.get(house_id)
            if not member_states:
                continue
            bundle = build_house_dhw_bundle(
                house_id=house_id,
                dhw_cfg=house_cfg.dhw_profile,
                step_seconds=self.step_seconds,
                steps=self.steps, start_epoch=self.start_epoch, timezone=topology.timezone,
            )
            events = HouseEvents(bundle)
            matched = (not isinstance(self.circuit, OpenDSSBackend) or house_id in self.circuit.matched_houses)
            enabled = matched and self.circuit.prepare_disaggregated_load(house_cfg.load_name)
            self.house_bundles[house_id] = bundle

            member_specs: List[Tuple[str, str, Dict[str, Any]]] = []
            for st in member_states:
                attach_house_dhw_to_model(
                    model=st.model,
                    der_type=st.config.der_type,
                    appliance_role=st.config.appliance_role,
                    model_params=st.config.model_params,
                    bundle=bundle,
                    step_seconds=self.step_seconds,
                    disaggregated=enabled, events=events,
                )
                member_specs.append(
                    (
                        st.config.der_type,
                        st.config.appliance_role,
                        st.config.model_params,
                    )
                )

            uncoord_kw, _, _ = compute_house_uncoordinated_kw(
                der_specs=member_specs,
                bundle=bundle,
                step_seconds=self.step_seconds,
                steps=self.steps,
                start_epoch=self.start_epoch,
            )
            self.house_uncoord_kw[house_id] = uncoord_kw

            if enabled:
                self.disaggregated_houses.append(house_cfg)
                logger.info(
                    "Option B disaggregation active for house '%s' -> Load.%s (bus=%s, seed=%d)",
                    house_id,
                    house_cfg.load_name,
                    house_cfg.bus,
                    house_cfg.dhw_profile.seed,
                )
            else:
                logger.warning(
                    "Option B fallback: House '%s' mapped to Load.%s (not found in feeder '%s'); "
                    "leaving the original load intact and applying incremental changes only.",
                    house_id,
                    house_cfg.load_name,
                    self.topology.feeder,
                )
                self.missing_house_loads.append(
                    {
                        "house_id": house_id,
                        "load_name": house_cfg.load_name,
                        "bus": house_cfg.bus,
                    }
                )

        self.coord_session = OperatorSession(
            operator_url, timeout=timeout, retries=retries, tracker=self.tracker,
        )

        if self.client_backend == "go":
            assert resolved_bin is not None
            self._go_bridge = GoFleetWorkerBridge(
                binary_path=resolved_bin,
                server_url=self.server_url,
                ca_path=self.ca_path,
                topology=topology,
                concurrency=max(self.workers, min(256, max(1, len(topology.ders)))),
                step_seconds=self.step_seconds,
                mup_post_rate=self.mup_post_rate,
            )

    def close(self) -> None:
        if self._go_bridge is not None:
            self._go_bridge.close()
            self._go_bridge = None
        for st in self.states.values():
            if st.session is not None:
                st.session.close()
        self.coord_session.close()

    def _run_concurrent(self, fn) -> Dict[str, Any]:
        results: Dict[str, Any] = {}
        with ThreadPoolExecutor(max_workers=self.workers) as pool:
            futures = {
                pool.submit(fn, st): der_id
                for der_id, st in self.states.items()
            }
            for fut in as_completed(futures):
                der_id = futures[fut]
                results[der_id] = fut.result()
        return results

    # ── Phase 1 (Boot): Initial Clock Pin & Concurrent Registration ──

    def _register_der(self, st: DERRuntimeState) -> Dict[str, Any]:
        assert st.session is not None
        sess = st.session
        der = st.config

        r_dcap = sess.get("/dcap")
        r_tm = sess.get("/tm")
        r_edev = sess.post_xml("/edev", build_end_device_xml(der))
        loc = r_edev.headers.get("location")
        if loc != st.edev_href:
            raise RuntimeError(f"Unexpected EndDevice location for {der.der_id}: {loc}")

        r_rg = sess.post_xml(f"{st.edev_href}/rg", build_registration_xml())
        lsl_status = 0
        if self.scenario != "baseline":
            lsa_dur = max(self.step_seconds, 3600)
            r_lsl = sess.post_xml(
                f"{st.edev_href}/lsl",
                build_load_shed_availability_xml(der.rated_kw, lsa_dur),
            )
            lsl_status = r_lsl.status_code
        r_der = sess.get(f"{st.edev_href}/der")
        r_mup = sess.post_xml("/mup", build_mup_xml(st.mup_id, der, post_rate=self.mup_post_rate))

        statuses = {
            "dcap": r_dcap.status_code,
            "tm": r_tm.status_code,
            "edev": r_edev.status_code,
            "rg": r_rg.status_code,
            "lsl": lsl_status,
            "der": r_der.status_code,
            "mup": r_mup.status_code,
        }
        if any(code and not 200 <= code < 300 for code in statuses.values()):
            raise RuntimeError(f"Registration failed for {der.der_id}: {statuses}")
        return statuses

    # ── Scenario Power Profile Helper ──

    def _default_der_bid_kw(self, der: DERConfig, step_idx: int) -> float:
        """Default scenario active power bid (kW; + injection, - load/absorption)."""
        if self.scenario == "baseline":
            return 0.0
        if self.scenario == "eim":
            # Alternate injection (+) and charging/load (-) across steps to verify both FlowDirections.
            return 0.8 * der.rated_kw if (step_idx % 2 == 0) else -0.6 * der.rated_kw
        if self.scenario == "day-ahead":
            # Smooth diurnal-style positive injection curve.
            frac = 0.6 + 0.3 * math.sin(math.pi * (step_idx + 1) / max(2, self.steps + 1))
            return round(frac * der.rated_kw, 3)
        if self.scenario == "volt-var":
            return round(0.5 * der.rated_kw, 3)
        if self.scenario == "reserve":
            return round(0.75 * der.rated_kw, 3)
        # blackstart (cold-load pickup / DR load shed)
        return round(der.rated_kw, 3)

    def _apply_schedule_window(
        self,
        der: DERConfig,
        base_kw: float,
        step_idx: int,
        step_epoch: Optional[int] = None,
    ) -> float:
        """Gate or override ``base_kw`` against optional per-DER schedule windows."""
        if not der.schedule:
            return base_kw

        local_hour: Optional[int] = None
        if step_epoch is not None:
            local_hour = datetime.fromtimestamp(step_epoch, tz=ZoneInfo(self.topology.timezone)).hour

        for win in der.schedule:
            matched = False
            if "start_step" in win or "end_step" in win:
                st_step = int(win.get("start_step", 0))
                en_step = int(win.get("end_step", self.steps))
                if en_step == st_step:
                    matched = step_idx == st_step
                else:
                    matched = st_step <= step_idx < en_step
            elif local_hour is not None and ("start_hour" in win or "end_hour" in win):
                st_hr = int(win.get("start_hour", 0))
                en_hr = int(win.get("end_hour", 24))
                matched = st_hr <= local_hour < en_hr

            if matched:
                if "kw" in win and win["kw"] is not None:
                    return round(float(win["kw"]), 3)
                if "power_kw" in win and win["power_kw"] is not None:
                    return round(float(win["power_kw"]), 3)
                if "scale" in win and win["scale"] is not None:
                    return round(base_kw * float(win["scale"]), 3)
                return base_kw

        return 0.0

    def _der_bid_kw(
        self,
        der: DERConfig,
        step_idx: int,
        step_epoch: Optional[int] = None,
    ) -> float:
        """Return signed per-DER bid power (kW), honoring optional per-DER schedule windows."""
        if self.scenario == "baseline":
            return 0.0
        default_kw = self._default_der_bid_kw(der, step_idx)
        return self._apply_schedule_window(der, default_kw, step_idx, step_epoch)

    def _prepare_step_flexibility(
        self,
        step_idx: int,
        step_epoch: int,
    ) -> Dict[str, Tuple[float, Optional[int]]]:
        """Compute per-DER ``(bid_kw, energy_wh_override)`` from physics models or generic profile."""
        bids: Dict[str, Tuple[float, Optional[int]]] = {}
        for der_id, st in self.states.items():
            if st.model is not None:
                flex = st.model.compute_flexibility(
                    step_idx=step_idx,
                    epoch_s=step_epoch,
                    dt_s=self.step_seconds,
                    scenario=self.scenario,
                )
                st.last_flex = flex
                bid_kw = self._apply_schedule_window(
                    st.config, flex.bid_kw, step_idx, step_epoch
                )
                if isinstance(st.model, EVModel) and self.scenario not in ("blackstart", "reserve"):
                    low, high = st.model.bounds(step_epoch, self.step_seconds)
                    if self.scenario != "baseline":
                        bid_kw = max(low, min(high, bid_kw))
                elif hasattr(st.model, "clamp_power_kw"):
                    bid_kw = round(st.model.clamp_power_kw(bid_kw, self.step_seconds), 3)  # type: ignore[attr-defined]
                elif bid_kw and (bid_kw * flex.bid_kw <= 0 or abs(bid_kw) > abs(flex.bid_kw)):
                    raise ValueError(f"Schedule exceeds feasible one-step power for {der_id}")
                if flex.duration_s != self.step_seconds:
                    raise ValueError(f"Incompatible reservation interval for {der_id}")
                energy_wh = reservation_wh(bid_kw, self.step_seconds)
                bids[der_id] = (bid_kw, energy_wh)
            else:
                st.last_flex = None
                bids[der_id] = (self._der_bid_kw(st.config, step_idx, step_epoch), None)
        return bids

    def _set_clock(self, epoch):
        result = self.coord_session.post_json("/operator/clock", {"epoch_seconds": epoch})
        if result.status_code != 200 or result.json().get("unix") != epoch:
            raise RuntimeError(f"Operator clock did not confirm {epoch}: {result.text}")

    def _dispatch(self, path, target, step_iso, topology, awards, warnings):
        payload = dict(
            start_time=step_iso, duration_seconds=self.step_seconds, power_kw=target, topology=topology
        )
        if self.scenario == "day-ahead" and self.step_seconds >= 3600:
            payload["window"] = "day_ahead"
        response = self.coord_session.post_json(path, payload)
        if response.status_code != 200:
            raise RuntimeError(f"{path} failed: {response.status_code} {response.text}")
        result = response.json()
        events = result.get("events") or []
        if result["scheduled_count"] != len(events):
            raise RuntimeError(f"Inconsistent event count from {path}")
        field = "dr_mrid" if path == "/operator/dr" else "subject"
        delivered = 0.0
        for event in events:
            key = self.by_owner.get(event["DeviceLFDI"].upper())
            mrid = event["Control"]["MRID"]
            if (
                key is None
                or not mrid
                or awards[key][field]
                or (field == "subject" and mrid != self.states[key].last_frq_mrid)
            ):
                raise RuntimeError(f"Unexpected owner or event from {path}: {mrid}")
            awards[key][field] = mrid
            control = event["Control"]
            if field == "subject":
                power = control["DERControlBase"]["OpModTargetW"]
                delivered += power["Value"] * 10 ** power["Multiplier"] / 1000
            else:
                reduction = control["TargetReduction"]
                delivered += reduction["Value"] * {1: 1, 2: 0.001}[reduction["Type"]]
        if result.get("warning") or not events or math.copysign(1, target) * (target - delivered) > 0.001:
            reason = result.get("warning") or ("no events scheduled" if not events else "shortfall")
            message = f"{path} target {target:g} kW, scheduled {delivered:g} kW: {reason}"
            warnings.append(message)
            logger.warning("%s", message)
        return len(events)

    def _schedule(self, step_idx, epoch, step_iso, step_bids, topology, warnings):
        awards = {key: {"subject": "", "dr_mrid": ""} for key in self.states}
        duration = self.step_seconds
        dr = self.scenario in ("blackstart", "reserve")
        frq = self.scenario in ("day-ahead", "eim", "volt-var", "reserve")
        bids = {}
        for key, st in self.states.items():
            kw = step_bids[key][0]
            st.last_dr_mrid = None
            st.last_frq_mrid = normalize_mrid(f"frq-{key}-{epoch}") if frq and abs(kw) > 1e-9 else None
            bid = dict(
                power_w=kw * 1000,
                energy_wh=reservation_wh(kw, duration),
                duration_sec=duration,
                skip_frq=not st.last_frq_mrid,
            )
            if dr:
                flex = st.last_flex
                capacity = (
                    abs(kw)
                    if flex is None
                    else (flex.sheddable_kw if flex.availability_duration_s >= duration else 0.0)
                )
                bid.update(shed_kw=capacity, shed_duration_sec=duration)
            bids[key] = bid

        def publish(availability):
            if self._go_bridge is not None:
                payload = {}
                for key, bid in bids.items():
                    item = bid.copy()
                    if availability:
                        item["skip_frq"] = True
                    else:
                        item.pop("shed_kw", None)
                        item.pop("shed_duration_sec", None)
                    payload[key] = item
                result = self._go_bridge.send(
                    dict(cmd="bid", step=step_idx, epoch=epoch, scenario=self.scenario, bids=payload)
                )
                self.tracker.merge_external_stats(result["http_stats"], "Scheduling")
                for key, pts in result.get("volt_var_curves", {}).items():
                    if not self.states[key].has_custom_vv_curve:
                        self.states[key].volt_var_points = pts
                return

            def post(st):
                key = st.config.der_id
                if self.scenario in ("volt-var", "blackstart"):
                    curve = st.session.get("/derp/1/dc")
                    if curve.status_code == 200 and not st.has_custom_vv_curve:
                        st.volt_var_points = parse_volt_var_curve_xml(curve.text)
                if availability:
                    path = f"{st.edev_href}/lsl"
                    xml = build_load_shed_availability_xml(bids[key]["shed_kw"], duration)
                elif st.last_frq_mrid:
                    path = f"{st.edev_href}/frq"
                    xml = build_frq_xml(st.last_frq_mrid, epoch, duration, *step_bids[key])
                else:
                    return
                response = st.session.post_xml(path, xml)
                if not 200 <= response.status_code < 300:
                    raise RuntimeError(f"{path} failed: {response.status_code} {response.text}")

            self._run_concurrent(post)

        scheduled = shed = 0
        if dr:
            publish(True)
            target = (
                abs(self.power_kw_override)
                if self.power_kw_override is not None
                else sum(b["shed_kw"] for b in bids.values())
            )
            if target > 1e-9:
                shed = self._dispatch("/operator/dr", target, step_iso, topology, awards, warnings)
        if frq:
            publish(False)
            targets = (
                [self.power_kw_override]
                if self.power_kw_override is not None
                else [sum(kw for kw, _ in step_bids.values() if kw * sign > 1e-9) for sign in (1, -1)]
            )
            for target in targets:
                if abs(target) > 1e-9:
                    scheduled += self._dispatch(
                        "/operator/schedule", target, step_iso, topology, awards, warnings
                    )
        return awards, scheduled, shed

    def _controls(self, step_idx, epoch, awards):
        if self.scenario == "baseline":
            return {key: dict(scheduled_kw=0.0, active_dr_mrid=None) for key in self.states}
        if self._go_bridge is not None:
            response = self._go_bridge.send(
                dict(cmd="poll_controls", step=step_idx, epoch=epoch, scenario=self.scenario, awards=awards)
            )
            self.tracker.merge_external_stats(response["http_stats"], "Operation")
            controls = {}
            for key, item in response["controls"].items():
                st = self.states[key]
                st.last_dr_mrid = item["shed_event"]["mrid"] if item["shed_active"] else None
                kw = item["power_kw"] if item["has_power"] else 0.0
                if self.scenario == "blackstart":
                    kw = item["shed_kw"] if item["shed_active"] else 0.0
                if item.get("volt_var_curve") and not st.has_custom_vv_curve:
                    st.volt_var_points = item["volt_var_curve"]
                controls[key] = dict(
                    scheduled_kw=kw, active_dr_mrid=st.last_dr_mrid, accepted=item["has_power"]
                )
            return controls

        def fetch(st):
            award = awards[st.config.der_id]
            owner = st.config.lfdi
            kw = None
            if award["subject"]:
                args = award["subject"], epoch, owner
                derc = st.session.get("/derp/1/actderc")
                frp = st.session.get(f"{st.edev_href}/frp")
                if derc.status_code != 200 or frp.status_code != 200:
                    raise RuntimeError(f"Control read failed for {owner}")
                kw = parse_scheduled_kw_from_derc(derc.text, *args)
                if kw is None:
                    kw = parse_scheduled_kw_from_frp(frp.text, *args)
            accepted = kw is not None
            if award["dr_mrid"]:
                edc = st.session.get("/dr/1/actedc")
                if edc.status_code != 200:
                    raise RuntimeError(f"DR read failed for {owner}")
                st.last_dr_mrid, shed = parse_active_dr_event(edc.text, epoch, award["dr_mrid"], owner)
                if self.scenario == "blackstart":
                    kw = shed
            return dict(scheduled_kw=kw or 0.0, active_dr_mrid=st.last_dr_mrid, accepted=accepted)

        return self._run_concurrent(fetch)

    # ── Main Run Loop ──

    def run(self, *, postprocess=True) -> Dict[str, Any]:
        summary = self._simulate()
        if postprocess:
            postprocess_privacy(summary)
        return summary

    def _simulate(self):
        os.makedirs(self.out_dir, exist_ok=True)
        logger.info(
            "Starting live mTLS co-simulation: backend=%s scenario=%s feeder=%s ders=%d steps=%d step=%ds post_rate=%ds workers=%d",
            self.client_backend,
            self.scenario,
            self.topology.feeder,
            len(self.states),
            self.steps,
            self.step_seconds,
            self.mup_post_rate,
            self.workers,
        )

        self._set_clock(self.start_epoch)

        # Boot registration across all DERs concurrently.
        if self._go_bridge is not None:
            lsa_dur = max(self.step_seconds, 3600)
            lsl_map = {
                der_id: {"shed_kw": st.config.rated_kw, "duration_sec": lsa_dur}
                for der_id, st in self.states.items()
            }
            reg_resp = self._go_bridge.send({"cmd": "register", "lsl": lsl_map})
            self.tracker.merge_external_stats(reg_resp["http_stats"], "Registration")
            for der_id, meta in reg_resp["der_meta"].items():
                self.states[der_id].mup_id = meta["mup_id"]
            reg_count = reg_resp["registered"]
        else:
            reg_results = self._run_concurrent(self._register_der)
            reg_count = len(reg_results)
        boot_latency = self.tracker.snapshot_and_reset()
        logger.info(
            "Boot registration complete for %d DER(s) [backend=%s]: requests=%d errors=%d p50=%sms p95=%sms",
            reg_count,
            self.client_backend,
            boot_latency["requests"],
            boot_latency["errors"],
            boot_latency["p50_ms"],
            boot_latency["p95_ms"],
        )

        feeder_topo = self.topology.to_operator_feeder_topology()
        step_records: List[Dict[str, Any]] = []
        traces = TraceWriter(self.out_dir, self.scenario, self.steps)
        final_bus_voltages: Dict[str, float] = {}
        clamp_warnings: List[Dict[str, Any]] = []
        clamp_count = 0
        clamped_kwh = 0.0

        # Per-DER cumulative energy, compliance, and settlement trackers.
        cum_sched_kwh: Dict[str, float] = {d: 0.0 for d in self.states}
        cum_ver_kwh: Dict[str, float] = {d: 0.0 for d in self.states}
        cum_ver_kvarh: Dict[str, float] = {d: 0.0 for d in self.states}
        cum_abs_sched_kwh: Dict[str, float] = {d: 0.0 for d in self.states}
        cum_abs_ver_kwh: Dict[str, float] = {d: 0.0 for d in self.states}
        cum_abs_err_kwh: Dict[str, float] = {d: 0.0 for d in self.states}
        latest_bill_milli: Dict[str, int] = {d: 0 for d in self.states}
        latest_ppy_milli: Dict[str, int] = {d: 0 for d in self.states}

        for step_idx in range(self.steps):
            is_last_step = step_idx == self.steps - 1

            # ── Phase 1: Advance Simulated Clock & Sync /tm ──
            step_epoch = self.start_epoch + step_idx * self.step_seconds
            if step_idx:  # Step zero was confirmed before registration.
                self._set_clock(step_epoch)
            step_iso = datetime.fromtimestamp(step_epoch, tz=timezone.utc).isoformat()

            if self._go_bridge is None:
                self._run_concurrent(
                    lambda st: parse_time_xml(st.session.get("/tm").text)  # type: ignore[union-attr]
                )

            # Evaluate physical DER state flexibility before advertising bids/LSL.
            step_bids = self._prepare_step_flexibility(step_idx, step_epoch)

            # ── Phase 2: Scheduling (skipped in zero-dispatch baseline) ──
            warnings = []
            awards, sched_count, dr_scheduled_count = self._schedule(
                step_idx, step_epoch, step_iso, step_bids, feeder_topo, warnings
            )
            ctrl_by_der = self._controls(step_idx, step_epoch, awards)
            accepted = sum(bool(c.get("accepted")) for c in ctrl_by_der.values())
            accepted_dr = sum(bool(c["active_dr_mrid"]) for c in ctrl_by_der.values())
            if (accepted, accepted_dr) != (sched_count, dr_scheduled_count):
                raise RuntimeError(f"Unmatched control awards at {step_epoch}: {accepted}/{sched_count} FRQ, "
                                   f"{accepted_dr}/{dr_scheduled_count} DR")

            # Strictly single-threaded physics state step, Volt-Var evaluation & OpenDSS solve.
            pre_bus_pu = self.circuit.get_bus_voltages_pu()
            der_dispatch: Dict[str, Tuple[float, float, float]] = {}  # (sched_kw, actual_kw, q_kvar)
            # Appliance stages release their water fills before integrating tanks.
            samples = {}
            for der_id, st in self.physics_order:
                sched_kw = float(ctrl_by_der[der_id]["scheduled_kw"])
                dr_active = ctrl_by_der[der_id]["active_dr_mrid"] is not None
                bus_v_pu = pre_bus_pu[self.circuit.voltage_key(st.config)]
                bid_kw = step_bids[der_id][0]

                commanded_q = 0.0
                if self.scenario == "volt-var":
                    commanded_q = eval_volt_var_curve(
                        bus_v_pu, st.volt_var_points, st.config.rated_kvar,
                        rated_kw=st.config.rated_kw, active_kw=sched_kw,
                        apparent_kva=getattr(st.model, "s_rated_kva", None),
                    )
                q_kvar = commanded_q
                if self.scenario == "volt-var" and st.model is not None and st.config.der_type in ("pv", "battery"):
                    q_kvar = st.model.compute_reactive_kvar(sched_kw, bus_v_pu, lambda _: commanded_q)

                if st.model is not None:
                    outcome = st.model.step(
                        dt_s=self.step_seconds,
                        epoch_s=step_epoch,
                        scenario=self.scenario,
                        scheduled_kw=sched_kw,
                        dr_shed_active=dr_active,
                        q_kvar=q_kvar,
                        esi_bid_kw=bid_kw,
                    )
                    actual_kw = outcome.actual_kw
                    q_kvar = outcome.actual_kvar
                    if self.scenario == "volt-var" and st.config.der_type in ("pv", "battery"):
                        q_kvar = limit_kvar(q_kvar, actual_kw, st.model.s_rated_kva, st.config.rated_kvar)
                    raw_kw = outcome.physical_kw
                    internal = outcome.internal_state
                else:
                    actual_kw = raw_kw = sched_kw
                    internal = {}

                samples[der_id] = {
                    "step": step_idx,
                    "epoch": step_epoch,
                    "der_type": st.config.der_type or "generic",
                    "raw_physical_kw": raw_kw,
                    "esi_bid_kw": bid_kw,
                    "scheduled_kw": round(sched_kw, 4),
                    "internal_state": internal,
                }
                if st.model is not None:
                    samples[der_id].update(
                        physical_kw=raw_kw, relief_kw=outcome.relief_kw, baseline_kw=outcome.baseline_kw,
                    )
                samples[der_id].update(
                    commanded_kw=sched_kw, commanded_kvar=commanded_q,
                    model_predicted_kw=actual_kw, model_predicted_kvar=q_kvar,
                )
                self.circuit.set_der_power(der_id, kw=actual_kw, kvar=q_kvar)
                der_dispatch[der_id] = (sched_kw, actual_kw, q_kvar)

            updates, mismatches = reconcile_loads(
                self.disaggregated_houses, self.house_uncoord_kw, step_idx, self.step_seconds,
                lambda name, idx, start_day: self.circuit.get_original_load_kw(
                    name, idx, self.step_seconds, start_day),
            )
            clamp_count += len(mismatches)
            clamped_kwh += sum(w["mismatch_kwh"] for w in mismatches)
            clamp_warnings.extend(mismatches[:100 - len(clamp_warnings)])
            for name, residual in updates.items():
                self.circuit.set_load_kw(name, residual, step_idx=step_idx)

            snap = self.circuit.solve(step_idx)
            # Both MUP clients and the interval energy integrals use the same solved terminal.
            for der_id, st in self.states.items():
                sched_kw, predicted_p, predicted_q = der_dispatch[der_id]
                measured = snap.measured.get(der_id)
                p, q = measured if measured is not None else (predicted_p, predicted_q)
                der_dispatch[der_id] = (sched_kw, p, q)
                samples[der_id].update(
                    actual_kw=p, actual_kvar=q,
                    measured_kw=p if measured is not None else None,
                    measured_kvar=q if measured is not None else None,
                    voltage_pu=snap.bus_pu[self.circuit.voltage_key(st.config)],
                )
            rounded_bus_pu = {b: round(float(v), 5) for b, v in sorted(snap.bus_pu.items())}
            final_bus_voltages = rounded_bus_pu
            traces.write(step_idx, samples, rounded_bus_pu)
            del samples

            # ── Phase 4: Verify (Staggered MUP Batching + Pre-Settlement Final Flush) ──
            dt_hours = self.step_seconds / 3600.0
            if self._go_bridge is not None:
                telem_payload: Dict[str, Dict[str, Any]] = {}
                for der_id, st in self.states.items():
                    _, actual_kw, q_kvar = der_dispatch[der_id]
                    v_pu = snap.bus_pu[self.circuit.voltage_key(st.config)]
                    telem_payload[der_id] = {
                        "timestamp": step_epoch,
                        "duration_sec": self.step_seconds,
                        "power_w": actual_kw * 1000.0,
                        "reactive_var": q_kvar * 1000.0,
                        "energy_wh": actual_kw * 1000.0 * dt_hours,
                        "reactive_varh": q_kvar * 1000.0 * dt_hours,
                        "voltage_pu": v_pu,
                    }
                step_resp = self._go_bridge.send(
                    {
                        "cmd": "step",
                        "step": step_idx,
                        "epoch": step_epoch,
                        "scenario": self.scenario,
                        "force_flush": is_last_step,
                        "telemetry": telem_payload,
                    }
                )
                self.tracker.merge_external_stats(step_resp["http_stats"], "Verify")
                if is_last_step:
                    flush_resp = self._go_bridge.send({"cmd": "flush_mup"})
                    self.tracker.merge_external_stats(flush_resp["http_stats"], "Verify")
            else:
                def _post_verify(st: DERRuntimeState) -> Dict[str, Any]:
                    assert st.session is not None
                    _, actual_kw, q_kvar = der_dispatch[st.config.der_id]
                    v_pu = snap.bus_pu[self.circuit.voltage_key(st.config)]
                    mr_status = 0

                    if self.steps_per_mup_post <= 1:
                        mr_xml = build_mup_readings_xml(
                            step_epoch=step_epoch,
                            step_seconds=self.step_seconds,
                            actual_kw=actual_kw,
                            actual_kvar=q_kvar,
                            bus_v_pu=v_pu,
                            base_kv=st.config.kv,
                        )
                        r_mr = st.session.post_xml(f"/mup/{st.mup_id}/mr", mr_xml)
                        mr_status = r_mr.status_code
                    else:
                        st.mup_buffer.append(
                            {
                                "timestamp": step_epoch,
                                "duration_sec": self.step_seconds,
                                "actual_kw": actual_kw,
                                "actual_kvar": q_kvar,
                                "bus_v_pu": v_pu,
                                "base_kv": st.config.kv,
                            }
                        )
                        should_flush = (
                            is_last_step
                            or len(st.mup_buffer) >= self.steps_per_mup_post
                            or ((step_idx + st.mup_stagger_offset + 1) % self.steps_per_mup_post == 0)
                        )
                        if should_flush and st.mup_buffer:
                            st.mup_batch_seq += 1
                            batch_xml = build_mup_reading_set_xml(
                                st.mup_id, st.mup_buffer, batch_seq=st.mup_batch_seq
                            )
                            r_mr = st.session.post_xml(f"/mup/{st.mup_id}/mr", batch_xml)
                            mr_status = r_mr.status_code
                            if 200 <= r_mr.status_code < 300:
                                st.mup_buffer.clear()

                    if mr_status and not 200 <= mr_status < 300:
                        raise RuntimeError(f"MUP upload failed for {st.config.der_id}: {mr_status}")
                    if is_last_step and st.mup_buffer:
                        raise RuntimeError(f"Unflushed readings for {st.config.der_id}")
                    rsp_status = 0
                    subj = st.last_dr_mrid or awards[st.config.der_id]["subject"]
                    if subj:
                        r_rsp = st.session.post_xml(
                            "/rsps/1/rsp",
                            build_response_xml(st.config.lfdi, subj, status=3),
                        )
                        rsp_status = r_rsp.status_code
                    return {
                        "mr_status": mr_status,
                        "rsp_status": rsp_status,
                        "v_pu": v_pu,
                    }

                self._run_concurrent(_post_verify)

            # ── Phase 5: Settlement (POST /operator/settlement + Concurrent Bill/PPY Readback) ──
            should_settle = self.scenario != "baseline" and (
                is_last_step or self.steps_per_mup_post <= 1
            )
            if not should_settle:
                settle_readbacks = {
                    der_id: {
                        "bill_status": 0,
                        "ver_status": 0,
                        "ppy_status": 0,
                        "bill_milli_usd": latest_bill_milli[der_id],
                        "ppy_milli_usd": latest_ppy_milli[der_id],
                    }
                    for der_id in self.states
                }
            else:
                r_settle = self.coord_session.post_json("/operator/settlement", {
                    "step_seconds": self.step_seconds, "interval_rates": self.interval_rates,
                })
                if r_settle.status_code != 200:
                    raise RuntimeError(f"Settlement failed: {r_settle.status_code} {r_settle.text}")
                owners = {d.sfdi_numeric: d.lfdi for d in self.topology.ders.values()}
                settle_by_sfdi = {}
                for rec in r_settle.json()["records"] or []:
                    sfdi = str(int(rec["device_sfdi"]))
                    if sfdi not in owners:
                        continue
                    if rec["device_lfdi"].upper() != owners[sfdi]:
                        raise RuntimeError(f"Settlement identity mismatch for {sfdi}")
                    if sfdi in settle_by_sfdi:
                        raise RuntimeError(f"Duplicate settlement for {sfdi}")
                    settle_by_sfdi[sfdi] = rec

                if self._go_bridge is not None:
                    settle_resp = self._go_bridge.send({"cmd": "settle"})
                    self.tracker.merge_external_stats(settle_resp["http_stats"], "Settlement")
                    raw_settle = settle_resp["settlement"]
                    settle_readbacks = {}
                    for der_id in self.states:
                        s_item = raw_settle[der_id]
                        settle_readbacks[der_id] = {
                            "bill_status": 200,
                            "ver_status": 200,
                            "ppy_status": 200,
                            "bill_milli_usd": int(round(float(s_item["bill_credit_usd"]) * 1000.0)),
                            "ppy_milli_usd": int(round(float(s_item["ppy_credit_usd"]) * 1000.0)),
                        }
                else:
                    def _fetch_settlement(st: DERRuntimeState) -> Dict[str, Any]:
                        assert st.session is not None
                        rec = settle_by_sfdi.get(st.config.sfdi_numeric)
                        sfdi_num = st.config.sfdi_numeric
                        actbp_href = (
                            rec["active_billing_href"]
                            if rec and rec.get("active_billing_href")
                            else f"/bill/{sfdi_num}/ca/1/actbp"
                        )
                        ver_href = (
                            rec["historical_reading_href"]
                            if rec and rec.get("historical_reading_href")
                            else f"/bill/{sfdi_num}/ca/1/ver"
                        )
                        ab_href = (
                            rec["account_balance_href"]
                            if rec and rec.get("account_balance_href")
                            else f"/ppy/{sfdi_num}/ab"
                        )

                        r_bp = st.session.get(actbp_href)
                        r_ver = st.session.get(ver_href)
                        r_ab = st.session.get(ab_href)

                        bill_milli = parse_bill_to_date(r_bp.text) if r_bp.status_code == 200 else 0
                        ppy_milli = parse_account_balance(r_ab.text) if r_ab.status_code == 200 else 0
                        return {
                            "bill_status": r_bp.status_code,
                            "ver_status": r_ver.status_code,
                            "ppy_status": r_ab.status_code,
                            "bill_milli_usd": bill_milli or 0,
                            "ppy_milli_usd": ppy_milli or 0,
                        }

                    settle_readbacks = self._run_concurrent(_fetch_settlement)

            step_latency = self.tracker.snapshot_and_reset()

            dt_hours = self.step_seconds / 3600.0
            for der_id, (s_kw, a_kw, q_kv) in der_dispatch.items():
                s_kwh = s_kw * dt_hours
                v_kwh = a_kw * dt_hours
                v_kvarh = q_kv * dt_hours
                cum_sched_kwh[der_id] += s_kwh
                cum_ver_kwh[der_id] += v_kwh
                cum_ver_kvarh[der_id] += v_kvarh
                cum_abs_sched_kwh[der_id] += abs(s_kwh)
                cum_abs_ver_kwh[der_id] += abs(v_kwh)
                cum_abs_err_kwh[der_id] += abs(s_kwh - v_kwh)
                latest_bill_milli[der_id] = int(settle_readbacks[der_id]["bill_milli_usd"])
                latest_ppy_milli[der_id] = int(settle_readbacks[der_id]["ppy_milli_usd"])

            scheduled_kwh = sum(v[0] * dt_hours for v in der_dispatch.values())
            verified_kwh = sum(v[1] * dt_hours for v in der_dispatch.values())
            verified_kvarh = sum(v[2] * dt_hours for v in der_dispatch.values())
            total_q_kvar = sum(v[2] for v in der_dispatch.values())
            total_bill_milli = sum(v["bill_milli_usd"] for v in settle_readbacks.values())
            total_ppy_milli = sum(v["ppy_milli_usd"] for v in settle_readbacks.values())

            row = {
                "step": step_idx,
                "epoch": step_epoch,
                "iso_time": step_iso,
                "scenario": self.scenario,
                "feeder": self.topology.feeder,
                "scheduled_events": sched_count,
                "accepted_events": accepted + accepted_dr,
                "operator_warnings": warnings,
                "dr_events": dr_scheduled_count,
                "bus_min_pu": round(snap.min_pu, 5),
                "bus_avg_pu": round(snap.avg_pu, 5),
                "bus_max_pu": round(snap.max_pu, 5),
                "losses_kw": round(snap.losses_kw, 4),
                "scheduled_kwh": round(scheduled_kwh, 6),
                "verified_kwh": round(verified_kwh, 6),
                "verified_kvarh": round(verified_kvarh, 6),
                "total_q_kvar": round(total_q_kvar, 4),
                "cumulative_bill_credit_usd": round(total_bill_milli / 1000.0, 4),
                "cumulative_ppy_credit_usd": round(total_ppy_milli / 1000.0, 4),
                "http_requests": step_latency["requests"],
                "http_errors": step_latency["errors"],
                "http_p50_ms": step_latency["p50_ms"],
                "http_p95_ms": step_latency["p95_ms"],
                "http_p99_ms": step_latency["p99_ms"],
                "http_max_ms": step_latency["max_ms"],
                "http_status_counts": json.dumps(step_latency["status_counts"], sort_keys=True),
            }
            step_records.append(row)
            logger.info(
                "Step %d/%d | V=[%.4f, %.4f, %.4f] pu | loss=%.2f kW | sched=%.4f kWh | MUP=%.4f kWh / %.4f kvarh | credit=$%.3f | HTTP n=%d err=%d p50=%sms p95=%sms",
                step_idx + 1,
                self.steps,
                row["bus_min_pu"],
                row["bus_avg_pu"],
                row["bus_max_pu"],
                row["losses_kw"],
                row["scheduled_kwh"],
                row["verified_kwh"],
                row["verified_kvarh"],
                row["cumulative_bill_credit_usd"],
                row["http_requests"],
                row["http_errors"],
                row["http_p50_ms"],
                row["http_p95_ms"],
            )

        # Build per-DER verification & settlement records for UI and comparison reporting.
        der_records: List[Dict[str, Any]] = []
        for der_id in sorted(self.states.keys()):
            st = self.states[der_id]
            abs_s = cum_abs_sched_kwh[der_id]
            if abs_s > 1e-9:
                comp_ratio = max(0.0, 1.0 - (cum_abs_err_kwh[der_id] / abs_s))
            else:
                comp_ratio = 1.0 if cum_abs_ver_kwh[der_id] <= 1e-9 else 0.0
            der_records.append(
                {
                    "der_id": der_id,
                    "lfdi": st.config.lfdi,
                    "sfdi": st.config.sfdi,
                    "bus": st.config.bus,
                    "terminal": self.circuit.voltage_key(st.config),
                    "mup_id": st.mup_id,
                    "house_id": st.config.effective_house_id,
                    "der_type": st.config.der_type or "generic",
                    "appliance_role": effective_appliance_role(
                        st.config.der_type, st.config.appliance_role
                    ),
                    "kv": st.config.kv,
                    "rated_kw": st.config.rated_kw,
                    "rated_kvar": st.config.rated_kvar,
                    "scheduled_kwh": round(cum_sched_kwh[der_id], 6),
                    "verified_kwh": round(cum_ver_kwh[der_id], 6),
                    "verified_kvarh": round(cum_ver_kvarh[der_id], 6),
                    "compliance_ratio": round(comp_ratio, 4),
                    "bill_credit_usd": round(latest_bill_milli[der_id] / 1000.0, 4),
                    "ppy_credit_usd": round(latest_ppy_milli[der_id] / 1000.0, 4),
                }
            )

        # Export step-level CSV, JSON summary, traffic_stats.json, and post-process privacy report.
        csv_path = os.path.join(self.out_dir, f"{self.scenario}_steps.csv")
        json_path = os.path.join(self.out_dir, f"{self.scenario}_summary.json")
        traffic_path = os.path.join(self.out_dir, "traffic_stats.json")

        if step_records:
            with open(csv_path, "w", newline="", encoding="utf-8") as f:
                writer = csv.DictWriter(f, fieldnames=list(step_records[0].keys()))
                writer.writeheader()
                writer.writerows(step_records)

        traffic_stats = self.tracker.export_traffic_stats(
            run_id=os.path.basename(self.out_dir)
        )
        with open(traffic_path, "w", encoding="utf-8") as f:
            json.dump(traffic_stats, f, indent=2)
            f.write("\n")

        summary = {
            "mode": "live",
            "start_epoch": self.start_epoch,
            "client_backend": self.client_backend,
            "mup_post_rate": self.mup_post_rate,
            "scenario": self.scenario,
            "feeder": self.topology.feeder,
            "dss_file": self.dss_file,
            "default_kv": self.topology.default_kv,
            "der_count": len(self.states),
            "steps": self.steps,
            "step_seconds": self.step_seconds,
            "workers": self.workers,
            "boot_latency": boot_latency,
            "csv_path": csv_path,
            "json_path": json_path,
            "traffic_stats_path": traffic_path,
            "bus_voltages_pu": final_bus_voltages,
            **traces.fields(),
            "net_delivered_kwh": round(sum(cum_ver_kwh.values()), 6),
            "gross_delivered_kwh": round(sum(cum_abs_ver_kwh.values()), 6),
            "der_records": der_records,
            "disaggregation": {
                "enabled_houses": sorted(self.house_bundles.keys()),
                "disaggregated_loads": [
                    {"house_id": h.house_id, "load_name": h.load_name, "bus": h.bus}
                    for h in self.disaggregated_houses
                ],
                "missing_loads": self.missing_house_loads,
                "clamped_energy_kwh": clamped_kwh,
                "clamp_warning_count": clamp_count,
                "clamp_warnings_truncated": clamp_count > len(clamp_warnings),
                "clamp_warnings": clamp_warnings,
            },
            "step_records": step_records,
        }
        with open(json_path, "w", encoding="utf-8") as f:
            json.dump(summary, f, indent=2)
            f.write("\n")

        logger.info("Exported live results: %s and %s", csv_path, json_path)
        return summary


# ---------------------------------------------------------------------------
# Offline CSV Mode (Backward-Compatible EGoTGridSim)
# ---------------------------------------------------------------------------


class EGoTGridSim:
    """Backward-compatible offline OpenDSS time-series simulator for CSV logs."""

    def __init__(self, dss_file: str, mapping_file: Optional[str] = None) -> None:
        self.dss_file = os.path.abspath(dss_file)
        self.mapping_file = os.path.abspath(mapping_file) if mapping_file else None
        self.der_mapping: Dict[str, Any] = {}
        self.default_kv: float = 0.0
        self.results: List[Dict[str, Any]] = []

        self._initialize_dss()
        if self.mapping_file:
            self._load_mapping()

    def _initialize_dss(self) -> None:
        logger.info("Loading OpenDSS model: %s", self.dss_file)
        self._dss = _compile_circuit(self.dss_file)
        self.nodes = self._dss.Circuit.AllBusNames()
        logger.info("Model loaded with %d nodes.", len(self.nodes))

    def _load_mapping(self) -> None:
        if self.mapping_file:
            with open(self.mapping_file, "r", encoding="utf-8") as f:
                raw = json.load(f)
            if isinstance(raw, dict) and "ders" in raw:
                self.default_kv = float(raw.get("default_kv", 0.0))
                self.der_mapping = raw["ders"]
            else:
                self.der_mapping = raw
            logger.info("Loaded mapping for %d DERs.", len(self.der_mapping))

    def add_der(
        self,
        device_id: str,
        bus: str,
        kw: float = 0.0,
        kv: float = 0.0,
        phases: int = 1,
        conn: str = "",
    ) -> None:
        """Dynamically add a DER to the OpenDSS circuit."""
        svc = _resolve_connection(self._dss, bus, phases, kv, conn)
        _add_generator(self._dss, device_id, svc, kw)
        logger.debug("Added DER %s at bus %s (kV=%s)", device_id, bus, kv)

    def run_time_series(self, telemetry_csv: str, step_seconds: int = 60, start_epoch: int = 0):
        import pandas as pd

        if step_seconds <= 0:
            raise ValueError("Expected a positive replay timestep")
        df = pd.read_csv(telemetry_csv, dtype={"Device": str})
        if df.empty or not {"Device", "Power(W)"}.issubset(df.columns):
            raise ValueError("Telemetry CSV requires Device, Power(W) and at least one sample")
        df["Power(W)"] = pd.to_numeric(df["Power(W)"], errors="raise")
        if not df["Power(W)"].map(math.isfinite).all() or not df["Device"].fillna("").str.strip().all():
            raise ValueError("Missing device or non-finite telemetry power")
        # Timestamp columns are UTC seconds or ISO-8601. Anchor the first
        # timestamp at replay step zero and preserve gaps on the requested grid.
        time_col = next((key for key in ("Timestamp", "Time", "Epoch", "timestamp") if key in df), None)
        if time_col:
            stamps = df[time_col]
            if not pd.api.types.is_numeric_dtype(stamps):
                stamps = pd.to_datetime(stamps, utc=True, errors="raise").map(lambda t: t.timestamp())
            if not stamps.map(math.isfinite).all():
                raise ValueError("Invalid timestamp")
            origin = stamps.min()
            if not start_epoch:
                start_epoch = int(origin)
            df["Step"] = (stamps - origin) / step_seconds
        elif "Step" not in df:
            # A single device can use implicit sequence order.
            if df["Device"].nunique() > 1:
                raise ValueError("Multi-device telemetry requires Step or Timestamp")
            df["Step"] = range(len(df))
        df["Step"] = pd.to_numeric(df["Step"], errors="raise")
        if not df["Step"].map(lambda i: math.isfinite(i) and i >= 0 and i == int(i)).all():
            raise ValueError("Telemetry is off the requested timestep grid")
        df["Step"] = df["Step"].astype("int64")
        if df.duplicated(["Device", "Step"]).any():
            raise ValueError("Duplicate device sample at replay step")
        self.results.clear()
        # Preserve mapping-free replay on a feeder with a single load bus.
        # Never redirect an unrecognized entry in an explicit mapping.
        if not self.mapping_file:
            buses = {terminal.split(".")[0] for terminal, _, _ in _load_services(self._dss).values()}
            if len(buses) == 1:
                self.der_mapping = dict.fromkeys(df["Device"].unique(), buses.pop())
        ders = {}
        for dev in df["Device"].unique():
            entry = self.der_mapping.get(dev)
            if isinstance(entry, str):
                entry = {"bus": entry}
            if not isinstance(entry, dict) or not entry.get("bus"):
                raise ValueError(f"No OpenDSS bus mapping for {dev}")
            ders[dev] = DERConfig(
                dev, str(entry["bus"]), float(entry.get("kv", self.default_kv)),
                int(entry.get("phases", 1)), "", "", "", "",
                conn=str(entry.get("conn") or entry.get("connection") or ""),
            )

        logger.info("Starting offline time-series simulation...")
        backend = OpenDSSBackend(
            self.dss_file, TopologyConfig(self.dss_file, self.default_kv, {}, ders),
            step_seconds, start_epoch, compiled=self._dss,
        )

        for step, step_data in df.groupby("Step", sort=True):
            # Explicit zero-fill policy. Never carry a previous setpoint
            # forward for a device absent from the current timestamp.
            watts = dict(zip(step_data["Device"], step_data["Power(W)"]))
            for dev in ders:
                # Legacy CSV power is positive for load, negative for generation.
                backend.set_der_power(dev, -watts.get(dev, 0.0) / 1000.0, 0.0)
            snap = backend.solve(int(step))
            self.results.append(
                {
                    "Step": step,
                    "Losses_kW": snap.losses_kw,
                    "Avg_Voltage_pu": snap.avg_pu,
                    "Min_Voltage_pu": snap.min_pu,
                }
            )

        logger.info("Offline simulation complete.")
        return pd.DataFrame(self.results)

    def plot_results(self, res_df, output_file: str = "egot_results.png") -> None:
        import matplotlib.pyplot as plt

        fig, ax1 = plt.subplots(figsize=(10, 6))
        ax1.plot(res_df["Step"], res_df["Avg_Voltage_pu"], color="blue", label="Avg Voltage")
        ax1.plot(res_df["Step"], res_df["Min_Voltage_pu"], color="cyan", linestyle="--", label="Min Voltage")
        ax1.set_xlabel("Time Step")
        ax1.set_ylabel("Voltage (pu)", color="blue")
        ax1.grid(True, alpha=0.3)

        ax2 = ax1.twinx()
        ax2.plot(res_df["Step"], res_df["Losses_kW"], color="red", label="Losses")
        ax2.set_ylabel("Losses (kW)", color="red")

        plt.title("EGoT Grid Impact Analysis")
        fig.tight_layout()
        plt.savefig(output_file)
        logger.info("Plot saved to %s", output_file)


def run_offline_suite(
    dss_path: str,
    topology_path: Optional[str],
    out_dir: str,
    offline_csv: Optional[str] = None,
    step_seconds: int = 60,
    start_epoch: int = 0,
) -> None:
    """Replay an explicit offline telemetry CSV (or CSVs in out_dir) through OpenDSS."""
    os.makedirs(out_dir, exist_ok=True)
    if offline_csv:
        csv_paths = [os.path.abspath(offline_csv)]
    else:
        csv_paths = sorted(
            os.path.join(out_dir, name)
            for name in os.listdir(out_dir)
            if name.endswith(".csv") and not name.endswith("_results.csv")
        )
        def telemetry_file(path):
            with open(path, encoding="utf-8-sig", newline="") as stream:
                return {"Device", "Power(W)"}.issubset(next(csv.reader(stream), []))

        csv_paths = [path for path in csv_paths if telemetry_file(path)]
    if not csv_paths:
        raise SystemExit(
            f"No offline telemetry CSV found in {out_dir}. "
            "Pass --offline-csv <path> or run --mode live."
        )

    for in_path in csv_paths:
        stem = os.path.splitext(os.path.basename(in_path))[0]
        out_path = os.path.join(out_dir, f"{stem}_results.csv")
        logger.info("Running offline OpenDSS simulation for %s...", in_path)
        sim = EGoTGridSim(dss_path, mapping_file=topology_path)
        res = sim.run_time_series(in_path, step_seconds, start_epoch)
        if res is not None:
            res.to_csv(out_path, index=False)
            logger.info("Generated %s", out_path)


# ---------------------------------------------------------------------------
# CLI Entrypoint
# ---------------------------------------------------------------------------


def parse_args(argv: Optional[List[str]] = None) -> argparse.Namespace:
    base_dir = os.path.dirname(_SCRIPT_DIR)
    parser = argparse.ArgumentParser(
        description="EGoT OpenDSS Co-Simulation Driver (live concurrent mTLS or offline CSV replay)."
    )
    parser.add_argument(
        "--mode",
        choices=["live", "offline"],
        default="live",
        help="Execution mode: 'live' runs concurrent mTLS against egot-server; 'offline' replays an explicit CSV (default: live).",
    )
    parser.add_argument(
        "--offline-csv",
        default=None,
        help="Offline CSV with Device, Power(W) and Step or Timestamp. Absent devices use zero power.",
    )
    parser.add_argument(
        "--dss",
        default=os.path.join(base_dir, "model/IEEE13Nodeckt.dss"),
        help="Path to OpenDSS master .dss circuit file (default: model/IEEE13Nodeckt.dss).",
    )
    parser.add_argument(
        "--server",
        default="https://localhost:8443",
        help="Base HTTPS URL of egot-server in live mode (default: https://localhost:8443).",
    )
    parser.add_argument(
        "--operator-url",
        default=DEFAULT_OPERATOR_URL,
        help="Local HTTP operator API on -ui-addr or, when UI is disabled, -operator-addr.",
    )
    parser.add_argument(
        "--ca",
        default=os.path.join(base_dir, "ssl/ca.crt"),
        help="Path to CA certificate for server verification in live mode (default: ssl/ca.crt).",
    )
    parser.add_argument(
        "--topology",
        default=None,
        help="Path to feeder-agnostic DER topology JSON (required for --mode live; see config/der_topology.example.json).",
    )
    parser.add_argument(
        "--scenario",
        choices=["baseline", "day-ahead", "eim", "blackstart", "reserve", "volt-var"],
        default="eim",
        help="Grid service scenario for --mode live, or 'baseline' for zero-dispatch reference (default: eim).",
    )
    parser.add_argument(
        "--step-seconds", "--step",
        type=int,
        default=300,
        help="Simulation step size in seconds (default: 300 = 5m).",
    )
    parser.add_argument(
        "--steps",
        type=int,
        default=4,
        help="Number of simulation steps to execute in live mode (default: 4).",
    )
    parser.add_argument(
        "--workers",
        type=int,
        default=4,
        help="ThreadPoolExecutor worker count for concurrent per-DER mTLS requests; use 1 for deterministic debugging (default: 4).",
    )
    parser.add_argument(
        "--out-dir",
        default=os.path.join(base_dir, "data/runs"),
        help="Directory for live step-level CSV/JSON exports or offline replay outputs (default: data/runs).",
    )
    parser.add_argument(
        "--start-epoch",
        type=int,
        default=None,
        help="Optional initial Unix epoch timestamp for /operator/clock in live mode.",
    )
    parser.add_argument(
        "--power-kw",
        type=float,
        default=None,
        help="Optional aggregate operator target power (kW) override.",
    )
    parser.add_argument(
        "--timeout",
        type=float,
        default=10.0,
        help="Per-request HTTP timeout in seconds (default: 10.0).",
    )
    parser.add_argument(
        "--retries",
        type=int,
        default=2,
        help="Per-request transient retry count (default: 2).",
    )
    parser.add_argument(
        "--mock-dss",
        action="store_true",
        help="Use deterministic mock circuit backend instead of opendssdirect (for CI/smoke tests without OpenDSS).",
    )
    parser.add_argument(
        "--client-backend",
        choices=["go", "python"],
        default=None,
        help="DER mTLS client transport backend: 'go' (egot-client fleet-worker, default when built) or 'python' (requests pool).",
    )
    parser.add_argument(
        "--mup-post-rate",
        type=int,
        default=3600,
        help="Client-side MUP MirrorReadingSet batching interval in seconds (default: 3600 = hourly; supports 300, 900, 3600, 86400).",
    )
    parser.add_argument(
        "--defer-privacy", action="store_true",
        help="Leave privacy analysis to the caller after exporting live run artifacts.",
    )
    parser.add_argument("--interval-rates", type=json.loads, default=[], help="JSON array of settlement interval rate overrides")
    return parser.parse_args(argv)


def main(argv: Optional[List[str]] = None) -> int:
    args = parse_args(argv)

    if args.mode == "offline":
        run_offline_suite(
            args.dss, args.topology, args.out_dir, args.offline_csv, args.step_seconds, args.start_epoch or 0
        )
        return 0

    if not args.topology:
        raise SystemExit("--topology <path> is required when running --mode live")

    topology = load_topology(args.topology)
    if args.mock_dss:
        circuit: CircuitBackend = MockOpenDSSBackend(topology, args.scenario)
    else:
        if args.start_epoch is None:
            now = int(time.time())
            args.start_epoch = now - now % max(60, args.step_seconds)
        circuit = OpenDSSBackend(args.dss, topology, args.step_seconds, args.start_epoch)

    sim = LiveCoSimulator(
        topology=topology,
        circuit=circuit,
        server_url=args.server,
        operator_url=args.operator_url,
        interval_rates=args.interval_rates,
        ca_path=args.ca,
        scenario=args.scenario,
        step_seconds=args.step_seconds,
        steps=args.steps,
        workers=args.workers,
        out_dir=args.out_dir,
        dss_file=args.dss,
        start_epoch=args.start_epoch,
        power_kw_override=args.power_kw,
        timeout=args.timeout,
        retries=args.retries,
        mup_post_rate=args.mup_post_rate,
        client_backend=args.client_backend,
    )
    try:
        summary = sim.run(postprocess=False)
    finally:
        sim.close()
    # Release the worker, circuit, physics state and DHW schedules before analysis.
    del sim, topology, circuit
    from dhw_coupling import clear_dhw_schedule_cache
    clear_dhw_schedule_cache()
    if not args.defer_privacy:
        postprocess_privacy(summary)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
