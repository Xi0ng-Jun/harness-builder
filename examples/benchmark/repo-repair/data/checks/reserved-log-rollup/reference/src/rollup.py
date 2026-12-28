from __future__ import annotations
import json

def rollup_events(lines: list[str]) -> dict[str, int]:
    counts: dict[str, int] = {}
    seen: set[str] = set()
    for ln in lines:
        if not ln.strip():
            continue
        try:
            obj = json.loads(ln)
        except ValueError:
            continue
        if not isinstance(obj, dict) or "service" not in obj:
            continue
        eid = obj.get("event_id")
        if eid is not None:
            key = str(eid)
            if key in seen:
                continue
            seen.add(key)
        svc = str(obj["service"]).strip()
        if svc:
            counts[svc] = counts.get(svc, 0) + 1
    return counts
