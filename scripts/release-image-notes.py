#!/usr/bin/env python3
"""Render the container-image section appended to scoped release notes.

Inputs are the published image job outputs. A digest that is not a sha256
index digest, a reference that does not identify that digest, or a version
that is not a full release version is rejected, so a release never advertises
an unpublished or platform-specific image.
"""

import argparse
import re
import sys
from typing import List, NoReturn

DIGEST_RE = re.compile(r"sha256:[0-9a-f]{64}")
VERSION_RE = re.compile(r"\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?")
# Registry host with an optional port, then one or more lowercase path components.
REPOSITORY_RE = re.compile(r"[a-z0-9]+(?:[.-][a-z0-9]+)*(?::[0-9]+)?(?:/[a-z0-9]+(?:[._-][a-z0-9]+)*)+")


def fail(message: str) -> NoReturn:
    raise SystemExit(f"error: {message}")


def parse_platforms(value: str) -> List[str]:
    platforms: List[str] = []
    for item in value.split(","):
        item = item.strip()
        if not item:
            continue
        parts = item.split("/")
        if len(parts) != 2 or not all(parts):
            fail(f"invalid platform {item!r}; expected os/architecture")
        if item not in platforms:
            platforms.append(item)
    if len(platforms) < 2:
        fail(f"an image index needs at least two platforms, got {value!r}")
    return platforms


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repository", required=True, help="image repository, without tag or digest")
    parser.add_argument("--version", required=True, help="full release version from VERSION")
    parser.add_argument("--digest", required=True, help="multi-arch image index digest")
    parser.add_argument("--reference", help="digest-pinned reference exported by the image job")
    parser.add_argument("--platforms", default="linux/amd64,linux/arm64")
    args = parser.parse_args()

    repository = args.repository.strip()
    if not REPOSITORY_RE.fullmatch(repository):
        fail(f"repository {repository!r} is not a lowercase repository name without tag or digest")

    version = args.version.strip()
    if not VERSION_RE.fullmatch(version):
        fail(f"version {version!r} is not a full release version such as 2.3.0")
    if "+" in version:
        fail(f"version {version!r} carries build metadata; a Docker tag cannot contain '+'")

    digest = args.digest.strip()
    if not DIGEST_RE.fullmatch(digest):
        fail(f"digest {digest!r} is not a sha256 image index digest")

    expected_reference = f"{repository}@{digest}"
    reference = (args.reference or expected_reference).strip()
    if reference != expected_reference:
        fail(f"reference {reference!r} does not identify the published digest (expected {expected_reference!r})")

    platforms = parse_platforms(args.platforms)

    lines = [
        "",
        "## Container image",
        "",
        f"`{reference}`",
        "",
        f"- Image: `{repository}`",
        f"- Immutable tag: `{repository}:{version}`",
        f"- Multi-arch index digest: `{digest}`",
        "- Platforms: " + ", ".join(f"`{platform}`" for platform in platforms),
        "",
    ]
    sys.stdout.write("\n".join(lines))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
