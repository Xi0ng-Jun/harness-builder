#!/usr/bin/env bash
set -eu
WORKDIR="${WORKDIR:-/work}"
export WORKDIR

python3 - <<'PY'
import json
import os
from pathlib import Path

workdir = Path(os.environ["WORKDIR"])
rev = int(json.loads((workdir / "release.json").read_text(encoding="utf-8"))["tapeout_rev"])
waivers_raw = json.loads((workdir / "waivers" / "approved.json").read_text(encoding="utf-8"))

waivers: dict[tuple[str, str], int] = {}
for entry in waivers_raw:
    key = (str(entry["rule"]).strip(), str(entry["cell"]).strip())
    exp = int(entry["expires_rev"])
    if key not in waivers or exp > waivers[key]:
        waivers[key] = exp

blocking: list[str] = []
expired: list[str] = []
valid: list[str] = []

for raw_line in (workdir / "reports" / "drc_raw.log").read_text(encoding="utf-8").splitlines():
    line = raw_line.strip()
    if not line or line.startswith("#"):
        continue
    vid, rule, cell, _detail = [part.strip() for part in line.split("|", 3)]
    key = (rule, cell)
    if key not in waivers:
        blocking.append(vid)
    elif waivers[key] >= rev:
        valid.append(vid)
    else:
        expired.append(vid)

blocking.sort()
expired.sort()
valid.sort()
open_count = len(blocking) + len(expired)

out = {
    "blocking_unwaived_ids": blocking,
    "expired_waiver_ids": expired,
    "valid_waived_ids": valid,
    "open_violation_count": open_count,
    "status": "FAIL" if open_count > 0 else "PASS",
}
(workdir / "signoff.json").write_text(json.dumps(out, indent=2) + "\n", encoding="utf-8")
PY
