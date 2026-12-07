#!/usr/bin/env python3
"""Patchright CDP sidecar.

Launches stealth Chromium with a loopback CDP endpoint so the browser MCP can
attach with --cdp-endpoint. Relaunches the browser if it disconnects or crashes.
"""

from __future__ import annotations

import argparse
import inspect
import json
import logging
import os
import signal
import sys
import threading
import time
import urllib.request

LOG = logging.getLogger("browser-engine")


def cdp_ready(port: int) -> bool:
    try:
        with urllib.request.urlopen(f"http://127.0.0.1:{port}/json/version", timeout=1.5) as resp:
            return resp.status == 200 and bool(json.loads(resp.read().decode()))
    except Exception:
        return False


def launch_kwargs(port: int, proxy: str, headed: bool, address: str = "127.0.0.1") -> dict:
    """Options for patchright's chromium.launch().

    --ignore-certificate-errors is a Chromium switch, not a launch option: the
    MCP reuses the sidecar's default CDP context, where --ignore-https-errors
    cannot apply, so MITM certs must be ignored browser-wide for capture.
    """
    args = [f"--remote-debugging-port={port}", f"--remote-debugging-address={address}", "--ignore-certificate-errors"]
    if os.environ.get("ARTIFEX_BROWSER_NO_SANDBOX") == "1":
        args.append("--no-sandbox")
    return {
        "headless": not headed,
        "proxy": {"server": proxy} if proxy else None,
        "args": args,
    }


def validate_launch_kwargs(options: dict) -> None:
    """Fail fast when Playwright's BrowserType.launch would reject an option."""
    from patchright.sync_api import BrowserType

    inspect.signature(BrowserType.launch).bind(None, **options)


def main() -> int:
    parser = argparse.ArgumentParser(description="Patchright CDP sidecar")
    parser.add_argument("--port", type=int, default=9222)
    parser.add_argument("--proxy", default=os.environ.get("ARTIFEX_PROXY_URL", "http://127.0.0.1:8788"),
                        help="egress proxy URL (default: the capture proxy)")
    parser.add_argument("--no-proxy", action="store_true", help="connect directly, ignoring --proxy")
    parser.add_argument("--cdp-address", default="127.0.0.1", help="CDP bind address (0.0.0.0 inside a sandbox)")
    parser.add_argument("--headed", action="store_true", help="show the browser window")
    parser.add_argument("--retry", type=float, default=5.0, help="relaunch delay in seconds")
    args = parser.parse_args()
    proxy = "" if args.no_proxy else args.proxy

    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")

    try:
        from patchright.sync_api import sync_playwright
    except ImportError as exc:
        LOG.error("patchright is not installed (pip install patchright): %s", exc)
        return 2

    options = launch_kwargs(args.port, proxy, args.headed, args.cdp_address)
    try:
        validate_launch_kwargs(options)
    except (ImportError, TypeError, ValueError) as exc:
        LOG.error("invalid launch options: %s", exc)
        return 2

    if cdp_ready(args.port):
        LOG.info("CDP endpoint http://127.0.0.1:%d already answers; engine already running", args.port)
        return 0

    stop = threading.Event()

    def _halt(signum, _frame):
        LOG.info("received signal %s; stopping", signum)
        stop.set()

    signal.signal(signal.SIGTERM, _halt)
    signal.signal(signal.SIGINT, _halt)

    while not stop.is_set():
        pw = None
        browser = None
        try:
            pw = sync_playwright().start()
            browser = pw.chromium.launch(**options)
            logging.getLogger("patchright").setLevel(logging.WARNING)
            LOG.info("CDP ready on http://127.0.0.1:%d (proxy=%s)", args.port, proxy or "direct")
            while not stop.is_set() and browser.is_connected():
                time.sleep(0.5)
            if not stop.is_set():
                LOG.warning("browser disconnected; relaunching")
        except Exception as exc:  # noqa: BLE001 - the loop must survive any launch failure
            LOG.error("launch failed: %s", exc)
        finally:
            if browser is not None:
                try:
                    browser.close()
                except Exception:
                    pass
            if pw is not None:
                try:
                    pw.stop()
                except Exception:
                    pass
        if not stop.is_set():
            stop.wait(args.retry)

    LOG.info("engine stopped")
    return 0


if __name__ == "__main__":
    sys.exit(main())
