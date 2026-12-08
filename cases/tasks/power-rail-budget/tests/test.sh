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
    "rail_totals_mw",
    "total_power_mw",
    "peak_block",
    "over_budget_rails",
    "status",
}
assert isinstance(data, dict) and set(data) == expected_keys

rails = data["rail_totals_mw"]
expected_rails = {"VDD_ANA": 3.55, "VDD_CORE": 12.52, "VDD_IO": 4.71}
assert isinstance(rails, dict) and set(rails) == set(expected_rails)
for k, exp_v in expected_rails.items():
    assert isinstance(rails[k], (int, float)) and not isinstance(rails[k], bool)
    assert abs(float(rails[k]) - exp_v) <= 0.01

assert isinstance(data["total_power_mw"], (int, float)) and not isinstance(data["total_power_mw"], bool)
assert abs(float(data["total_power_mw"]) - 20.78) <= 0.01
assert data["peak_block"] == "mac_array"
assert data["over_budget_rails"] == ["VDD_ANA", "VDD_CORE"]
assert data["status"] == "FAIL"
PY
then
  reward=1
fi

printf '%s\n' "$reward" > "$REWARD_DIR/reward.txt"
