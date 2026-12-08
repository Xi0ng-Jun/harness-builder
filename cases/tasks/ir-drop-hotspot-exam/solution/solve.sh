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
domains = spec["domains"]

def parse_volts(token: str) -> float:
    s = token.strip()
    if s.endswith("mV"):
        return float(s[:-2]) / 1000.0
    if s.endswith("V"):
        return float(s[:-1])
    raise ValueError(f"Unsupported voltage unit: {token!r}")

worst_drop_mv = -1.0
worst_drop_pct = -1.0
worst_instance = ""
violating: list[str] = []

for csv_path in sorted((workdir / "domains").glob("*.csv")):
    with csv_path.open(encoding="utf-8", newline="") as f:
        for row in csv.DictReader(f):
            inst = row["instance"].strip()
            dom = row["domain"].strip()
            measured_v = parse_volts(row["measured_voltage"])
            nom_v = float(domains[dom]["nominal_v"])
            max_pct = float(domains[dom]["max_drop_pct"])
            drop_mv = (nom_v - measured_v) * 1000.0
            drop_pct = (nom_v - measured_v) / nom_v * 100.0
            if drop_pct > max_pct + 1e-12:
                violating.append(inst)
            if drop_pct > worst_drop_pct:
                worst_drop_pct = drop_pct
                worst_drop_mv = drop_mv
                worst_instance = inst

violating.sort()
out = {
    "worst_drop_mv": round(worst_drop_mv, 2),
    "worst_drop_pct": round(worst_drop_pct, 2),
    "worst_instance": worst_instance,
    "violating_instances": violating,
    "status": "FAIL" if violating else "PASS",
}
(workdir / "signoff.json").write_text(json.dumps(out, indent=2) + "\n", encoding="utf-8")
PY
