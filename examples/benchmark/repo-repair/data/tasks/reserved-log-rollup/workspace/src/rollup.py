from __future__ import annotations
import json

def rollup_events(lines: list[str]) -> dict[str, int]:
    counts: dict[str, int] = {}
    for ln in lines:
        obj = json.loads(ln)
        svc = str(obj["service"])
        # BUG: ignores duplicate event_id deduplication and crashes on blank/malformed lines!
        counts[svc] = counts.get(svc, 0) + 1
    return counts
