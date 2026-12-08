#!/usr/bin/env python3
"""Check that VERSION, frontend metadata and the release tag agree."""

import json
import re
import sys
from pathlib import Path
from typing import NoReturn

VERSION_RE = re.compile(r"\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?")
TAG_PREFIX = "v"


def fail(message: str) -> NoReturn:
    raise SystemExit(f"error: {message}")


def read_version() -> str:
    path = Path("VERSION")
    if not path.is_file():
        fail("VERSION is missing")
    version = path.read_text().strip()
    if not VERSION_RE.fullmatch(version):
        fail(f"VERSION is not a semantic version: {version!r}")
    if "+" in version:
        fail(f"VERSION {version!r} carries build metadata; Docker image tags cannot contain '+'")
    return version


def read_json(name: str) -> dict:
    path = Path(name)
    if not path.is_file():
        fail(f"{name} is missing")
    try:
        return json.loads(path.read_text())
    except json.JSONDecodeError as exc:
        fail(f"{name} is not valid JSON: {exc}")


def main() -> int:
    version = read_version()
    package = read_json("web/package.json")
    lock = read_json("web/package-lock.json")
    versions = {
        "web/package.json": package.get("version"),
        "web/package-lock.json": lock.get("version"),
        "web/package-lock.json packages['']": lock.get("packages", {}).get("", {}).get("version"),
    }
    for name, value in versions.items():
        if value != version:
            fail(f"{name} is {value!r}, expected {version!r} (update it with 'npm version --no-git-tag-version')")
    if len(sys.argv) > 1:
        tag = sys.argv[1]
        expected = f"{TAG_PREFIX}{version}"
        if tag != expected:
            fail(f"release tag {tag!r} does not match VERSION {version!r} (expected {expected!r})")
    print(f"version metadata consistent: {version}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
