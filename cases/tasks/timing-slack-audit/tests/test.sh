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
    "worst_setup_slack_ps",
    "worst_hold_slack_ps",
    "violating_endpoints",
    "total_paths_checked",
    "status",
}
assert isinstance(data, dict) and set(data) == expected_keys
assert isinstance(data["worst_setup_slack_ps"], (int, float)) and not isinstance(data["worst_setup_slack_ps"], bool)
assert isinstance(data["worst_hold_slack_ps"], (int, float)) and not isinstance(data["worst_hold_slack_ps"], bool)
assert abs(float(data["worst_setup_slack_ps"]) - (-24.0)) <= 0.01
assert abs(float(data["worst_hold_slack_ps"]) - (-8.6)) <= 0.01
assert data["violating_endpoints"] == [
    "u_core/reg_alu_q",
    "u_core/reg_mac_q",
    "u_dma/fifo_rd_ptr",
    "u_pcie/rx_sync_ff",
]
assert type(data["total_paths_checked"]) is int and data["total_paths_checked"] == 15
assert data["status"] == "FAIL"
PY
then
  reward=1
fi

printf '%s\n' "$reward" > "$REWARD_DIR/reward.txt"
