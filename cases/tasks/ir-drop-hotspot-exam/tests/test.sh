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
    "worst_drop_mv",
    "worst_drop_pct",
    "worst_instance",
    "violating_instances",
    "status",
}
assert isinstance(data, dict) and set(data) == expected_keys
assert isinstance(data["worst_drop_mv"], (int, float)) and not isinstance(data["worst_drop_mv"], bool)
assert isinstance(data["worst_drop_pct"], (int, float)) and not isinstance(data["worst_drop_pct"], bool)
assert abs(float(data["worst_drop_mv"]) - 46.0) <= 0.01
assert abs(float(data["worst_drop_pct"]) - 5.75) <= 0.01
assert data["worst_instance"] == "u_dsp/mac_lane2"
assert data["violating_instances"] == ["u_afe/adc_drv", "u_dsp/fft_bfly0", "u_dsp/mac_lane2"]
assert data["status"] == "FAIL"
PY
then
  reward=1
fi

printf '%s\n' "$reward" > "$REWARD_DIR/reward.txt"
