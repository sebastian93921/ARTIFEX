#!/usr/bin/env python3
"""Tests for the release-note scripts used by .github/workflows/release.yml.

The extraction tests pin the current scoping (only the CHANGELOG "Latest
changes" section), and the image tests pin the digest section plus every input
the workflow must not accept.
"""

import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parents[1]
NOTES = REPO / "scripts" / "release-notes.py"
IMAGE_NOTES = REPO / "scripts" / "release-image-notes.py"

DIGEST = "sha256:" + "0123456789abcdef" * 4
REPOSITORY = "ghcr.io/sebastian93921/artifex"
REFERENCE = f"{REPOSITORY}@{DIGEST}"

CHANGELOG = """# Changelog

## Latest changes

### Added
- Scoped entry one.
- Scoped entry two.

### Fixed
- Scoped fix.

## [2.2.0] - 2026-11-01

### Added
- Older entry that must not leak.

[2.2.0]: https://example.invalid/compare/v2.1.0...v2.2.0
"""

EXPECTED_SECTION = (
    "## Latest changes\n"
    "\n"
    "### Added\n"
    "- Scoped entry one.\n"
    "- Scoped entry two.\n"
    "\n"
    "### Fixed\n"
    "- Scoped fix.\n"
)


def run(script, *args, cwd=None):
    return subprocess.run(
        [sys.executable, str(script), *args],
        cwd=str(cwd or REPO),
        capture_output=True,
        text=True,
    )


def image_section(*args):
    return run(IMAGE_NOTES, "--repository", REPOSITORY, "--version", "2.3.0", "--digest", DIGEST, *args)


class ExtractNotesTest(unittest.TestCase):
    def test_extracts_only_the_latest_section(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "CHANGELOG.md"
            path.write_text(CHANGELOG)
            proc = run(NOTES, str(path))
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(proc.stdout, EXPECTED_SECTION)

    def test_older_sections_and_link_targets_are_excluded(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "CHANGELOG.md"
            path.write_text(CHANGELOG)
            proc = run(NOTES, str(path))
        self.assertNotIn("Older entry", proc.stdout)
        self.assertNotIn("## [2.2.0]", proc.stdout)
        self.assertNotIn("compare/v2.1.0", proc.stdout)

    def test_repository_changelog_stays_scoped(self):
        changelog = (REPO / "CHANGELOG.md").read_text()
        lines = changelog.splitlines()
        start = lines.index("## Latest changes")
        end = next(i for i in range(start + 1, len(lines)) if lines[i].startswith("## ["))
        expected = "\n".join(lines[start:end]).strip() + "\n"
        proc = run(NOTES, "CHANGELOG.md")
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(proc.stdout, expected)
        self.assertTrue(proc.stdout.startswith("## Latest changes\n"))
        self.assertNotIn("\n## [", proc.stdout)

    def test_header_without_entries_is_preserved(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "CHANGELOG.md"
            path.write_text("# C\n\n## Latest changes\n\n## [1.0.0]\n")
            proc = run(NOTES, str(path))
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(proc.stdout, "## Latest changes\n")

    def test_missing_section_fails(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "CHANGELOG.md"
            path.write_text("# C\n\n## [1.0.0]\n")
            proc = run(NOTES, str(path))
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("no '## Latest changes' section found", proc.stderr)

    def test_usage_error_without_arguments(self):
        proc = run(NOTES)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("usage:", proc.stderr)

    def test_missing_file_fails(self):
        proc = run(NOTES, "does-not-exist.md")
        self.assertNotEqual(proc.returncode, 0)


class ImageSectionTest(unittest.TestCase):
    def test_renders_reference_tag_digest_and_platforms(self):
        proc = image_section()
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertEqual(
            proc.stdout,
            "\n## Container image\n"
            "\n"
            f"`{REFERENCE}`\n"
            "\n"
            f"- Image: `{REPOSITORY}`\n"
            f"- Immutable tag: `{REPOSITORY}:2.3.0`\n"
            f"- Multi-arch index digest: `{DIGEST}`\n"
            "- Platforms: `linux/amd64`, `linux/arm64`\n",
        )

    def test_derives_the_reference_from_the_digest(self):
        proc = image_section()
        self.assertIn(f"`{REPOSITORY}@{DIGEST}`", proc.stdout)

    def test_accepts_the_exported_reference(self):
        proc = image_section("--reference", REFERENCE)
        self.assertEqual(proc.returncode, 0, proc.stderr)
        self.assertIn(f"`{REFERENCE}`", proc.stdout)

    def test_rejects_a_reference_for_another_digest(self):
        other = "sha256:" + "f" * 64
        proc = image_section("--reference", f"{REPOSITORY}@{other}")
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("does not identify the published digest", proc.stderr)
        self.assertEqual(proc.stdout, "")

    def test_rejects_reference_with_tag_instead_of_digest(self):
        proc = image_section("--reference", f"{REPOSITORY}:2.3.0")
        self.assertNotEqual(proc.returncode, 0)
        self.assertEqual(proc.stdout, "")

    def test_rejects_short_or_uppercase_digests(self):
        for digest in ("sha256:" + "0" * 12, "sha256:" + "A" * 64, "0" * 64, "sha512:" + "0" * 64):
            with self.subTest(digest=digest):
                proc = run(IMAGE_NOTES, "--repository", REPOSITORY, "--version", "2.3.0", "--digest", digest)
                self.assertNotEqual(proc.returncode, 0)
                self.assertEqual(proc.stdout, "")

    def test_rejects_tag_qualified_repository(self):
        proc = run(IMAGE_NOTES, "--repository", f"{REPOSITORY}:2.3.0", "--version", "2.3.0", "--digest", DIGEST)
        self.assertNotEqual(proc.returncode, 0)
        self.assertEqual(proc.stdout, "")

    def test_rejects_versions_that_are_not_full_releases(self):
        for version in ("2.3", "latest", "v2.3.0", "2.3.0-", "23.0", "2.3.0+build.1"):
            with self.subTest(version=version):
                proc = run(IMAGE_NOTES, "--repository", REPOSITORY, "--version", version, "--digest", DIGEST)
                self.assertNotEqual(proc.returncode, 0)
                self.assertEqual(proc.stdout, "")

    def test_rejects_a_single_platform_list(self):
        proc = image_section("--platforms", "linux/amd64")
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("at least two platforms", proc.stderr)
        self.assertEqual(proc.stdout, "")

    def test_rejects_duplicate_platforms(self):
        proc = image_section("--platforms", "linux/amd64,linux/amd64")
        self.assertNotEqual(proc.returncode, 0)
        self.assertEqual(proc.stdout, "")

    def test_rejects_malformed_platform(self):
        proc = image_section("--platforms", "linux/amd64,arm64")
        self.assertNotEqual(proc.returncode, 0)
        self.assertEqual(proc.stdout, "")

    def test_missing_required_arguments_fail(self):
        for flag in ("--repository", "--version", "--digest"):
            with self.subTest(flag=flag):
                args = {"--repository": REPOSITORY, "--version": "2.3.0", "--digest": DIGEST}
                args.pop(flag)
                argv = [part for item in args.items() for part in item]
                proc = run(IMAGE_NOTES, *argv)
                self.assertNotEqual(proc.returncode, 0)
                self.assertEqual(proc.stdout, "")

    def test_emits_no_empty_inline_code(self):
        proc = image_section()
        self.assertNotIn("``", proc.stdout)


class ComposedNotesTest(unittest.TestCase):
    """The release body must be the unchanged section plus the image block."""

    def test_scoped_content_is_byte_identical_after_appending(self):
        with tempfile.TemporaryDirectory() as tmp:
            changelog = Path(tmp) / "CHANGELOG.md"
            changelog.write_text(CHANGELOG)
            notes = run(NOTES, str(changelog))
            self.assertEqual(notes.returncode, 0, notes.stderr)
            notes_path = Path(tmp) / "RELEASE_NOTES.md"
            notes_path.write_text(notes.stdout)

            image = image_section()
            self.assertEqual(image.returncode, 0, image.stderr)
            with notes_path.open("a") as handle:
                handle.write(image.stdout)

            body = notes_path.read_text()

        self.assertEqual(body, EXPECTED_SECTION + image.stdout)
        self.assertEqual(body[: len(EXPECTED_SECTION)], notes.stdout)
        self.assertNotIn("Older entry", body)
        self.assertIn(f"`{REFERENCE}`", body)


if __name__ == "__main__":
    unittest.main()
