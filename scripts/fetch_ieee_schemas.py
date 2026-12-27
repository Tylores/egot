#!/usr/bin/env python3
"""Download and extract IEEE Std 2030.5-2023 supplemental XML schema & WADL on demand.

Downloads the official IEEE 2030.5-2023 supplemental ZIP archive into the
gitignored ``.cache/ieee-2030.5/`` directory and extracts ``sep.xsd`` and
``sep_wadl.xml`` for local CGO-free ``lxml`` XSD validation.

Usage::

    uv run python scripts/fetch_ieee_schemas.py
    uv run python scripts/fetch_ieee_schemas.py --force
"""

from __future__ import annotations

import argparse
import os
from pathlib import Path
import sys
import urllib.request
import zipfile

IEEE_2030_5_2023_ZIP_URL = (
    "https://standards.ieee.org/wp-content/uploads/2024/12/2030.5-2023_downloads.zip"
)
REPO_ROOT = Path(__file__).resolve().parent.parent
DEFAULT_CACHE_DIR = REPO_ROOT / ".cache" / "ieee-2030.5"
TARGET_FILES = ("sep.xsd", "sep_wadl.xml")


def _extract_targets(zip_path: Path, out_dir: Path) -> dict[str, Path]:
    extracted: dict[str, Path] = {}
    target_lookup = {name.lower(): name for name in TARGET_FILES}

    with zipfile.ZipFile(zip_path, "r") as zf:
        for info in zf.infolist():
            if info.is_dir():
                continue
            base = os.path.basename(info.filename).lower()
            canonical = target_lookup.get(base)
            if canonical is None:
                continue
            dest = out_dir / canonical
            with zf.open(info, "r") as src, open(dest, "wb") as dst:
                dst.write(src.read())
            extracted[canonical] = dest

    missing = [name for name in TARGET_FILES if name not in extracted]
    if missing:
        raise RuntimeError(
            f"Archive {zip_path} did not contain expected schema file(s): {', '.join(missing)}"
        )
    return extracted


def fetch_ieee_schemas(
    cache_dir: Path = DEFAULT_CACHE_DIR,
    url: str = IEEE_2030_5_2023_ZIP_URL,
    force: bool = False,
    timeout: float = 30.0,
) -> dict[str, Path]:
    """Ensure IEEE 2030.5-2023 ``sep.xsd`` and ``sep_wadl.xml`` exist under ``cache_dir``."""
    cache_dir = Path(cache_dir)
    cache_dir.mkdir(parents=True, exist_ok=True)

    existing = {name: cache_dir / name for name in TARGET_FILES}
    if not force and all(p.is_file() and p.stat().st_size > 0 for p in existing.values()):
        print(f"Using cached IEEE 2030.5-2023 schemas in {cache_dir}")
        for name, path in existing.items():
            print(f"  - {path} ({path.stat().st_size:,} bytes)")
        print(
            "Note: IEEE 2030.5-2023 schema files (sep.xsd, sep_wadl.xml) are copyrighted by "
            "IEEE and intentionally gitignored under .cache/."
        )
        return existing

    zip_path = cache_dir / "2030.5-2023_downloads.zip"
    if force or not (zip_path.is_file() and zip_path.stat().st_size > 0):
        print(f"Downloading IEEE 2030.5-2023 supplemental archive from {url} ...")
        req = urllib.request.Request(
            url,
            headers={"User-Agent": "egot-schema-fetcher/1.0"},
        )
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            data = resp.read()
        tmp_zip = zip_path.with_suffix(".zip.tmp")
        tmp_zip.write_bytes(data)
        tmp_zip.replace(zip_path)

    extracted = _extract_targets(zip_path, cache_dir)
    print(f"Extracted IEEE 2030.5-2023 schemas into {cache_dir}:")
    for name, path in extracted.items():
        print(f"  - {path} ({path.stat().st_size:,} bytes)")
    print(
        "Note: IEEE 2030.5-2023 schema files (sep.xsd, sep_wadl.xml) are copyrighted by "
        "IEEE and intentionally gitignored under .cache/."
    )
    return extracted


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Fetch and extract IEEE Std 2030.5-2023 sep.xsd and sep_wadl.xml into .cache/ieee-2030.5/."
    )
    parser.add_argument(
        "--cache-dir",
        type=Path,
        default=DEFAULT_CACHE_DIR,
        help=f"Target cache directory (default: {DEFAULT_CACHE_DIR}).",
    )
    parser.add_argument(
        "--url",
        default=IEEE_2030_5_2023_ZIP_URL,
        help="Override IEEE 2030.5-2023 supplemental ZIP URL.",
    )
    parser.add_argument(
        "--force",
        action="store_true",
        help="Re-download and re-extract even if cached files already exist.",
    )
    parser.add_argument(
        "--timeout",
        type=float,
        default=30.0,
        help="HTTP download timeout in seconds (default: 30).",
    )
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = parse_args(argv)
    try:
        fetch_ieee_schemas(
            cache_dir=args.cache_dir,
            url=args.url,
            force=args.force,
            timeout=args.timeout,
        )
    except Exception as exc:  # noqa: BLE001
        print(f"Error fetching IEEE 2030.5-2023 schemas: {exc}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
