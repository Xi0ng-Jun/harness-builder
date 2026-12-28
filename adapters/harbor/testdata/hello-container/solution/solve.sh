#!/bin/sh
set -eu
TARGET_DIR="${HARBOR_WORKDIR:-/app}"
cat <<'PY' > "$TARGET_DIR/app.py"
#!/usr/bin/env python3
"""Reference fixed telemetry normalizer inside /app/app.py."""
from __future__ import annotations

import json
import math
from pathlib import Path
import sys


def summarize_telemetry(lines: list[str]) -> dict[str, object]:
    by_route: dict[str, list[float]] = {}
    malformed = 0
    for ln in lines:
        if not ln.strip():
            continue
        try:
            obj = json.loads(ln)
            if not isinstance(obj, dict) or "route" not in obj or "latency_ms" not in obj:
                malformed += 1
                continue
            lat_raw = obj["latency_ms"]
            if isinstance(lat_raw, bool):
                malformed += 1
                continue
            lat = float(lat_raw)
            if not math.isfinite(lat) or lat < 0.0:
                malformed += 1
                continue
            route = str(obj["route"]).strip()
            if not route:
                malformed += 1
                continue
            by_route.setdefault(route, []).append(lat)
        except (ValueError, TypeError):
            malformed += 1
    averages = {r: round(sum(vals) / len(vals), 2) for r, vals in sorted(by_route.items()) if vals}
    return {"routes": averages, "malformed_count": malformed}


if __name__ == "__main__":
    src = Path(sys.argv[1]).read_text(encoding="utf-8").splitlines()
    print(json.dumps(summarize_telemetry(src), sort_keys=True))
PY
chmod 0755 "$TARGET_DIR/app.py"
