"""Go-gateway-aligned ALW invalid.py (A2 param_checks, A4 wait_wall_seconds on timeout, A5 inference/aux)."""

INVALID_PY = '''#!/usr/bin/env python3
"""ALW invalid-run condition aligned with Go hb-host (exit 10 = invalid, 0 = valid)."""
import json
import math
import os
import sys
from pathlib import Path

import common as c


def read_json(p: Path):
    try:
        return json.loads(p.read_text())
    except (OSError, ValueError):
        return None


def invalid(reason: str):
    print(reason)
    sys.exit(10)


def check_receipt(meta: dict, usage: dict, expected_paths: list[str], share):
    inf = usage.get("inference")
    pc = usage.get("param_checks")
    if not isinstance(inf, dict) or not isinstance(pc, dict):
        invalid("missing Go gateway inference or param_checks receipt")
    admitted = inf.get("admitted")
    settled = inf.get("settled")
    inf_inflight = inf.get("in_flight_at_close")
    succ = inf.get("successful_responses")
    up_err = inf.get("upstream_errors")
    aux = inf.get("auxiliary_requests")
    top_req = usage.get("requests")
    top_inflight = usage.get("in_flight_at_close")
    vals = (admitted, settled, inf_inflight, succ, up_err, aux, top_req, top_inflight)
    if any(type(v) is not int or v < 0 for v in vals):
        invalid("malformed request accounting in usage.json")
    if admitted <= 0:
        invalid("the agent made no inference model request")
    if top_inflight != 0 or inf_inflight != 0:
        invalid("in-flight model requests remained unclosed")
    if admitted != settled + inf_inflight or top_req + top_inflight != admitted + aux:
        invalid("inconsistent total vs inference/auxiliary request accounting")
    if succ == 0 and up_err > 0:
        invalid("upstream errors and no successful model response")
    if pc.get("checked") != admitted:
        invalid("param_checks.checked does not match admitted inference count")
    if pc.get("first_failure_path") is not None:
        invalid(f"gateway did not observe the configured {pc['first_failure_path']}")
    rules = pc.get("rules")
    if not isinstance(rules, list):
        invalid("missing param_checks.rules")
    by_path = {}
    for row in rules:
        if not isinstance(row, dict) or not isinstance(row.get("path"), str):
            invalid("malformed param_checks rule entry")
        if row.get("missing") != 0 or row.get("mismatched") != 0:
            invalid(f"gateway did not observe the configured {row['path']}")
        by_path[row["path"]] = row.get("expected")
    if sorted(by_path.keys()) != sorted(expected_paths):
        invalid(f"gateway checked {sorted(by_path.keys())}, expected {sorted(expected_paths)}")

    if share is not None:
        limit = float(share)
        if not math.isfinite(limit) or limit < 0 or limit > 1:
            raise ValueError("invalid gateway_wait_share_max")
        agent_info = meta.get("agent") or {}
        timed_out = meta.get("timed_out") is True or agent_info.get("timed_out") is True
        if timed_out:
            elapsed = agent_info.get("seconds")
            if not isinstance(elapsed, (int, float)) or elapsed <= 0:
                elapsed = meta.get("elapsed_seconds")
            wait_wall = usage.get("wait_wall_seconds")
            if (not isinstance(elapsed, (int, float)) or elapsed <= 0
                    or not isinstance(wait_wall, (int, float)) or wait_wall < 0):
                invalid("missing or malformed gateway timing evidence")
            if wait_wall > elapsed * limit:
                invalid(f"model wall-clock wait ({wait_wall:.1f}s) exceeded {limit:.2f} of solver time ({elapsed:.1f}s)")


def main():
    s = c.site()
    run = Path(c.need("HB_RUN"))
    meta = read_json(run / "out/meta.json") or {}
    if meta.get("refused"):
        sys.exit(0)
    if meta.get("isolation_passed") is not True:
        invalid("task environment did not pass isolation checks")
    if meta.get("agent_started") is not True:
        invalid("the agent never started")

    m = read_json(run / "score/verify/verifier/evaluation/metrics.json")
    if not isinstance(m, dict):
        invalid("the verifier left no readable metrics.json")
    if m.get("evaluation_error") is True:
        invalid("verifier: evaluation_error")
    status = m.get("status")
    if status in ("tool_error", "interrupted"):
        invalid(f"verifier: status {status}")

    if os.environ.get("HB_NO_MODEL") == "1":
        sys.exit(0)
    usage = read_json(run / "usage.json") or {}
    expected_paths = s.get("expected_rule_paths") or ["model", "output_config.effort"]
    check_receipt(meta, usage, expected_paths, s.get("gateway_wait_share_max"))
    sys.exit(0)


if __name__ == "__main__":
    main()
'''
