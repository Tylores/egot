"""Schema-driven Grid Service Algorithm registry for /ui/explorer."""

from __future__ import annotations

from typing import Any, Dict, List

from .base import FeederContext, GridServiceAlgorithm, ParamSpec, build_feeder_context
from .blackstart import BlackstartService
from .day_ahead import DayAheadService
from .deconfliction import DeconflictionService
from .eim import EIMService
from .reserve import ReserveService
from .volt_var import VoltVarService

ALGORITHMS: List[GridServiceAlgorithm] = [
    VoltVarService(),
    DayAheadService(),
    EIMService(),
    ReserveService(),
    BlackstartService(),
    DeconflictionService(),
]

REGISTRY: Dict[str, GridServiceAlgorithm] = {algo.id: algo for algo in ALGORITHMS}


def list_schemas() -> List[Dict[str, Any]]:
    """Return ordered list of algorithm schema dicts for /ui/explorer auto-rendering."""
    return [algo.schema_dict() for algo in ALGORITHMS]


def get_algorithm(algorithm_id: str) -> GridServiceAlgorithm:
    """Look up a registered algorithm by ID (supporting hyphen or underscore aliases)."""
    key = (algorithm_id or "").strip().lower().replace("-", "_")
    if key not in REGISTRY:
        valid = ", ".join(REGISTRY.keys())
        raise KeyError(f"unknown algorithm {algorithm_id!r} (valid: {valid})")
    return REGISTRY[key]


__all__ = [
    "ALGORITHMS",
    "FeederContext",
    "GridServiceAlgorithm",
    "ParamSpec",
    "REGISTRY",
    "build_feeder_context",
    "get_algorithm",
    "list_schemas",
]
