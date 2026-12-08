#!/usr/bin/env python3
import json
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

REPO = Path(__file__).resolve().parents[1]
SCRIPT = REPO / "scripts" / "check-version.py"


class CheckVersionTest(unittest.TestCase):
    def test_rejects_build_metadata_that_docker_tags_cannot_represent(self):
        version = "2.3.0+build.1"
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "web").mkdir()
            (root / "VERSION").write_text(version + "\n")
            (root / "web" / "package.json").write_text(json.dumps({"version": version}))
            (root / "web" / "package-lock.json").write_text(
                json.dumps({"version": version, "packages": {"": {"version": version}}})
            )
            proc = subprocess.run(
                [sys.executable, str(SCRIPT), "v" + version],
                cwd=root,
                capture_output=True,
                text=True,
            )
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("Docker image tags cannot contain '+'", proc.stderr)


if __name__ == "__main__":
    unittest.main()
