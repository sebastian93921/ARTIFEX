#!/usr/bin/env python3
import json
import re
import sys
from pathlib import Path


def main() -> int:
    version = Path("VERSION").read_text().strip()
    if not re.fullmatch(r"\d+\.\d+\.\d+(?:[-+][0-9A-Za-z.-]+)?", version):
        raise SystemExit(f"invalid VERSION: {version!r}")
    package = json.loads(Path("web/package.json").read_text())
    lock = json.loads(Path("web/package-lock.json").read_text())
    versions = {
        "web/package.json": package.get("version"),
        "web/package-lock.json": lock.get("version"),
        "web/package-lock.json packages['']": lock.get("packages", {}).get("", {}).get("version"),
    }
    for name, value in versions.items():
        if value != version:
            raise SystemExit(f"{name} is {value!r}, expected {version!r}")
    if len(sys.argv) > 1:
        tag = sys.argv[1]
        if tag.removeprefix("v") != version:
            raise SystemExit(f"tag {tag!r} does not match VERSION {version!r}")
    print(f"version metadata consistent: {version}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
