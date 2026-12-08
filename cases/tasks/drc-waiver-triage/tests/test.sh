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
    "blocking_unwaived_ids",
    "expired_waiver_ids",
    "valid_waived_ids",
    "open_violation_count",
    "status",
}
assert isinstance(data, dict) and set(data) == expected_keys
assert data["blocking_unwaived_ids"] == ["DRC-004", "DRC-005", "DRC-008", "DRC-011"]
assert data["expired_waiver_ids"] == ["DRC-003", "DRC-006", "DRC-010"]
assert data["valid_waived_ids"] == ["DRC-001", "DRC-002", "DRC-007", "DRC-009", "DRC-012"]
assert type(data["open_violation_count"]) is int and data["open_violation_count"] == 7
assert data["status"] == "FAIL"
PY
then
  reward=1
fi

printf '%s\n' "$reward" > "$REWARD_DIR/reward.txt"
