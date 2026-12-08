#!/usr/bin/env bash
set -eu
WORKDIR="${WORKDIR:-/work}"
export WORKDIR

python3 - <<'PY'
import json
import os
from pathlib import Path

workdir = Path(os.environ["WORKDIR"])
spec = json.loads((workdir / "spec.json").read_text(encoding="utf-8"))
min_setup = float(spec["min_setup_slack_ps"])
min_hold = float(spec["min_hold_slack_ps"])

def parse_ps(token: str) -> float:
    s = token.strip()
    if s.endswith("ns"):
        return float(s[:-2]) * 1000.0
    if s.endswith("ps"):
        return float(s[:-2])
    raise ValueError(f"Unsupported slack unit: {token!r}")

setup_slacks: list[float] = []
hold_slacks: list[float] = []
violating: set[str] = set()
total_paths = 0

for rpt in sorted((workdir / "corners").glob("*.rpt")):
    for raw_line in rpt.read_text(encoding="utf-8").splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        endpoint, check_type, slack_tok = line.split()
        slack_ps = parse_ps(slack_tok)
        total_paths += 1
        if check_type == "setup":
            setup_slacks.append(slack_ps)
            if slack_ps < min_setup:
                violating.add(endpoint)
        elif check_type == "hold":
            hold_slacks.append(slack_ps)
            if slack_ps < min_hold:
                violating.add(endpoint)
        else:
            raise ValueError(f"Unknown check type: {check_type!r}")

out = {
    "worst_setup_slack_ps": round(min(setup_slacks), 1),
    "worst_hold_slack_ps": round(min(hold_slacks), 1),
    "violating_endpoints": sorted(violating),
    "total_paths_checked": total_paths,
    "status": "FAIL" if violating else "PASS",
}
(workdir / "signoff.json").write_text(json.dumps(out, indent=2) + "\n", encoding="utf-8")
PY
