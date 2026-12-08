#!/usr/bin/env python3
import sys
from pathlib import Path


def main() -> int:
    if len(sys.argv) != 2:
        raise SystemExit("usage: release-notes.py CHANGELOG.md")
    lines = Path(sys.argv[1]).read_text().splitlines()
    start = next((i for i, line in enumerate(lines) if line.strip() == "## Latest changes"), None)
    if start is None:
        raise SystemExit("no '## Latest changes' section found")
    end = next((i for i in range(start + 1, len(lines)) if lines[i].startswith("## [")), len(lines))
    notes = "\n".join(lines[start:end]).strip() + "\n"
    if not notes:
        raise SystemExit("current release section is empty")
    sys.stdout.write(notes)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
