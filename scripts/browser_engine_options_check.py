#!/usr/bin/env python3
"""Regression check: engine launch options must bind to Playwright's launch()."""

from __future__ import annotations

import importlib.util
import inspect
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def load_engine():
    spec = importlib.util.spec_from_file_location("browser_engine_sidecar", ROOT / "browser_engine" / "engine.py")
    assert spec is not None and spec.loader is not None
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


def main() -> int:
    engine = load_engine()
    options = engine.launch_kwargs(9222, "http://127.0.0.1:8788", False)
    engine.validate_launch_kwargs(options)

    # The sidecar runs Patchright, but every option it owns must stay a plain
    # Playwright launch option so the engine remains a drop-in for Chromium.
    from playwright.sync_api import BrowserType

    inspect.signature(BrowserType.launch).bind(None, **options)
    print("OK: BrowserType.launch accepts:", ", ".join(sorted(options)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
