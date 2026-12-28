from __future__ import annotations
import json

def rollup_events(lines: list[str]) -> dict[str, int]:
    counts: dict[str, int] = {}
    for ln in lines:
        if not ln.strip():
            continue
        try:
            obj = json.loads(ln)
        except ValueError:
            continue
        svc = str(obj["service"])
        counts[svc] = counts.get(svc, 0) + 1
    return counts
