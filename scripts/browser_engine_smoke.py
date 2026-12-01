#!/usr/bin/env python3
"""Smoke test for the CloakBrowser engine: start it, attach over CDP, print a title."""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
import time
import urllib.request
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def wait_cdp(port: int, timeout: float) -> dict:
    url = f"http://127.0.0.1:{port}/json/version"
    deadline = time.time() + timeout
    last = "no attempt"
    while time.time() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=2) as resp:
                if resp.status == 200:
                    return json.loads(resp.read().decode())
        except Exception as exc:  # noqa: BLE001 - retried until the deadline
            last = str(exc)
        time.sleep(0.5)
    raise SystemExit(f"CDP endpoint {url} not ready after {timeout:.0f}s: {last}")


def main() -> int:
    parser = argparse.ArgumentParser(description="CloakBrowser engine smoke test")
    parser.add_argument("--port", type=int, default=9222)
    parser.add_argument("--proxy", default=os.environ.get("ARTIFEX_PROXY_URL", ""))
    parser.add_argument("--url", default="https://example.com")
    parser.add_argument("--timeout", type=float, default=180)
    args = parser.parse_args()

    engine = [sys.executable, str(ROOT / "browser_engine" / "engine.py"), "--port", str(args.port)]
    if args.proxy:
        engine += ["--proxy", args.proxy]
    proc = subprocess.Popen(engine, cwd=str(ROOT))
    try:
        version = wait_cdp(args.port, args.timeout)
        print("CDP:", version.get("Browser", version.get("Browser/Protocol-Version", "unknown")))

        from playwright.sync_api import sync_playwright

        with sync_playwright() as pw:
            browser = pw.chromium.connect_over_cdp(f"http://127.0.0.1:{args.port}")
            context = browser.contexts[0] if browser.contexts else browser.new_context()
            page = context.new_page()
            page.goto(args.url, wait_until="load", timeout=60000)
            print("TITLE:", page.title())
            page.close()
            browser.close()
    finally:
        proc.terminate()
        try:
            proc.wait(timeout=20)
        except subprocess.TimeoutExpired:
            proc.kill()
    return 0


if __name__ == "__main__":
    sys.exit(main())
