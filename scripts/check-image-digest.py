#!/usr/bin/env python3
"""Verify that a pushed digest is a multi-architecture image index.

Takes the raw manifest JSON from `docker buildx imagetools inspect --raw`
and fails unless the media type is an image index and the requested
platforms are all present.
"""

import argparse
import json
from pathlib import Path

INDEX_MEDIA_TYPES = (
    "application/vnd.oci.image.index.v1+json",
    "application/vnd.docker.distribution.manifest.list.v2+json",
)


def parse_platforms(value: str) -> set[tuple[str, str]]:
    platforms = set()
    for item in value.split(","):
        item = item.strip()
        if not item:
            continue
        parts = item.split("/")
        if len(parts) != 2:
            raise SystemExit(f"error: invalid platform {item!r}; expected os/architecture")
        platforms.add((parts[0], parts[1]))
    if not platforms:
        raise SystemExit("error: no platforms requested")
    return platforms


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("manifest", help="raw image index JSON")
    parser.add_argument("--platforms", default="linux/amd64,linux/arm64")
    args = parser.parse_args()

    path = Path(args.manifest)
    if not path.is_file():
        raise SystemExit(f"error: manifest file {args.manifest!r} is missing")
    try:
        manifest = json.loads(path.read_text())
    except json.JSONDecodeError as exc:
        raise SystemExit(f"error: {args.manifest} is not valid JSON: {exc}")

    media_type = manifest.get("mediaType", "")
    if media_type not in INDEX_MEDIA_TYPES:
        raise SystemExit(
            f"error: digest is not a multi-arch image index (mediaType={media_type!r}); "
            "an architecture-specific image digest must not be exported"
        )

    entries = manifest.get("manifests")
    if not isinstance(entries, list):
        raise SystemExit("error: image index has no manifests list")

    # Attestation manifests carry os/architecture "unknown" and are ignored.
    found = {
        (entry.get("platform", {}).get("os"), entry.get("platform", {}).get("architecture"))
        for entry in entries
        if entry.get("platform", {}).get("architecture") not in (None, "unknown")
        and entry.get("platform", {}).get("os") not in (None, "unknown")
    }
    expected = parse_platforms(args.platforms)
    missing = expected - found
    unexpected = found - expected
    if missing:
        raise SystemExit(f"error: image index is missing platforms: {sorted(missing)}")
    if unexpected:
        raise SystemExit(f"error: image index has unexpected platforms: {sorted(unexpected)}")

    print("multi-arch image index verified: " + ", ".join(f"{os}/{arch}" for os, arch in sorted(expected)))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
