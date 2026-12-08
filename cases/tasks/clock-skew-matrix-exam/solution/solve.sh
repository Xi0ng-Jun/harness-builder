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
limits = {k: float(v) for k, v in spec["max_skew_ps"].items()}

def parse_ps(token: str) -> float:
    s = token.strip()
    if s.endswith("ns"):
        return float(s[:-2]) * 1000.0
    if s.endswith("ps"):
        return float(s[:-2])
    raise ValueError(f"Unsupported latency unit: {token!r}")

worst_skew: dict[str, float] = {}
violating: list[str] = []
checked_paths = 0

for mode in sorted(limits):
    rpt = workdir / "modes" / f"{mode}.rpt"
    max_allowed = limits[mode]
    mode_worst = 0.0
    for raw_line in rpt.read_text(encoding="utf-8").splitlines():
        line = raw_line.strip()
        if not line or line.startswith("#"):
            continue
        path_id, launch_tok, capture_tok = line.split()
        skew_ps = abs(parse_ps(capture_tok) - parse_ps(launch_tok))
        checked_paths += 1
        if skew_ps > mode_worst:
            mode_worst = skew_ps
        if skew_ps > max_allowed:
            violating.append(f"{mode}:{path_id}")
    worst_skew[mode] = round(mode_worst, 1)

violating.sort()
out = {
    "worst_skew_ps": worst_skew,
    "violating_paths": violating,
    "checked_paths": checked_paths,
    "status": "FAIL" if violating else "PASS",
}
(workdir / "signoff.json").write_text(json.dumps(out, indent=2) + "\n", encoding="utf-8")
PY
