#!/usr/bin/env python3
"""Editable diagnostic checklist helper for the repo-repair solver harness."""
from __future__ import annotations

import os
from pathlib import Path
import subprocess
import sys


def inspect_workspace(root: Path) -> dict[str, object]:
    bin_dir = root / "bin"
    non_exec: list[str] = []
    if bin_dir.is_dir():
        for entry in sorted(bin_dir.iterdir()):
            if entry.is_file() and not os.access(entry, os.X_OK):
                non_exec.append(str(entry.relative_to(root)))
    smoke = subprocess.run(
        [sys.executable, "-B", "-m", "unittest", "discover", "-s", "tests"],
        cwd=str(root),
        capture_output=True,
        text=True,
        check=False,
    )
    return {
        "non_executable_bins": non_exec,
        "public_tests_rc": smoke.returncode,
        "public_tests_stderr": smoke.stderr[-1000:],
    }


if __name__ == "__main__":
    print(inspect_workspace(Path.cwd()))
