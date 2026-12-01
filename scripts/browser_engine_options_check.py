#!/usr/bin/env python3
"""Regression check: engine launch options must bind to Playwright's launch()."""

from __future__ import annotations

import importlib.util
import inspect
import os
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

    # Validate the full option set cloakbrowser builds; the local binary override
    # skips the vendor download, which needs a key.
    os.environ.setdefault("CLOAKBROWSER_BINARY_PATH", sys.executable)
    from cloakbrowser import build_launch_options
    from playwright.sync_api import BrowserType

    full = build_launch_options(**options)
    inspect.signature(BrowserType.launch).bind(None, **full)
    print("OK: BrowserType.launch accepts:", ", ".join(sorted(full)))
    return 0


if __name__ == "__main__":
    sys.exit(main())
