#!/usr/bin/env bash
set -eu
WORKDIR="${WORKDIR:-/work}"
REWARD_DIR="${REWARD_DIR:-/logs/verifier}"
mkdir -p "$REWARD_DIR"
export WORKDIR

reward=0
if python3 - <<'PY'
import json
import os
from pathlib import Path

path = Path(os.environ["WORKDIR"]) / "signoff.json"
data = json.loads(path.read_text(encoding="utf-8"))

expected_keys = {
    "worst_skew_ps",
    "violating_paths",
    "checked_paths",
    "status",
}
assert isinstance(data, dict) and set(data) == expected_keys

worst = data["worst_skew_ps"]
assert isinstance(worst, dict) and set(worst) == {"func", "scan"}
for mode, exp_v in (("func", 41.8), ("scan", 72.0)):
    assert isinstance(worst[mode], (int, float)) and not isinstance(worst[mode], bool)
    assert abs(float(worst[mode]) - exp_v) <= 0.01

assert data["violating_paths"] == [
    "func:CLK_P02",
    "func:CLK_P04",
    "scan:SCAN_P02",
    "scan:SCAN_P05",
]
assert type(data["checked_paths"]) is int and data["checked_paths"] == 10
assert data["status"] == "FAIL"
PY
then
  reward=1
fi

printf '%s\n' "$reward" > "$REWARD_DIR/reward.txt"
