#!/usr/bin/env python3
"""Initial buggy telemetry normalizer inside /app/app.py."""
from __future__ import annotations

import json
from pathlib import Path
import sys


def summarize_telemetry(lines: list[str]) -> dict[str, object]:
    by_route: dict[str, list[float]] = {}
    for ln in lines:
        # BUG 1: crashes on blank/malformed lines instead of counting malformed_count
        obj = json.loads(ln)
        route = str(obj["route"])
        lat = float(obj["latency_ms"])
        # BUG 2: accepts negative latency_ms instead of rejecting as malformed
        by_route.setdefault(route, []).append(lat)
    averages = {r: round(sum(vals) / len(vals), 2) for r, vals in sorted(by_route.items())}
    return {"routes": averages, "malformed_count": 0}


if __name__ == "__main__":
    src = Path(sys.argv[1]).read_text(encoding="utf-8").splitlines()
    print(json.dumps(summarize_telemetry(src), sort_keys=True))
