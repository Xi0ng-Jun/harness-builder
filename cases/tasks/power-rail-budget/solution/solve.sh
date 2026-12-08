#!/usr/bin/env bash
set -eu
WORKDIR="${WORKDIR:-/work}"
export WORKDIR

python3 - <<'PY'
import csv
import json
import os
from pathlib import Path

workdir = Path(os.environ["WORKDIR"])
spec = json.loads((workdir / "spec.json").read_text(encoding="utf-8"))
derate = float(spec["leakage_temp_derate"])
budgets = {k: float(v) for k, v in spec["rail_budgets_mw"].items()}

def parse_mw(token: str) -> float:
    s = token.strip()
    if s.endswith("mW"):
        return float(s[:-2])
    if s.endswith("uW"):
        return float(s[:-2]) / 1000.0
    raise ValueError(f"Unsupported power unit: {token!r}")

rail_totals = {rail: 0.0 for rail in budgets}
peak_block = ""
peak_mw = -1.0

for csv_path in sorted((workdir / "blocks").glob("*.csv")):
    with csv_path.open(encoding="utf-8", newline="") as f:
        for row in csv.DictReader(f):
            block = row["block"].strip()
            rail = row["rail"].strip()
            dyn_mw = parse_mw(row["dynamic"])
            leak_mw = parse_mw(row["leakage"])
            total_mw = dyn_mw + leak_mw * derate
            rail_totals[rail] = rail_totals.get(rail, 0.0) + total_mw
            if total_mw > peak_mw:
                peak_mw = total_mw
                peak_block = block

rounded_rails = {k: round(rail_totals[k], 3) for k in sorted(rail_totals)}
total_power = round(sum(rail_totals.values()), 3)
over_budget = sorted(r for r, val in rail_totals.items() if val > budgets[r])

out = {
    "rail_totals_mw": rounded_rails,
    "total_power_mw": total_power,
    "peak_block": peak_block,
    "over_budget_rails": over_budget,
    "status": "FAIL" if over_budget else "PASS",
}
(workdir / "signoff.json").write_text(json.dumps(out, indent=2) + "\n", encoding="utf-8")
PY
