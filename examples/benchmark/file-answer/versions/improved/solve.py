#!/usr/bin/env python3
"""Editable baseline solver helper for the file-answer benchmark."""
from __future__ import annotations

import json
from pathlib import Path
import statistics


def solve_item(item: dict[str, object]) -> object:
    op = str(item.get("operation", ""))
    params = item.get("params") or {}
    if not isinstance(params, dict):
        if op == "median":
        return statistics.median([float(x) for x in params["values"]])
    if op == "p95_headroom":
        return round(float(params["capacity"]) - float(params["peak"]) * 1.05, 6)
    return None
    if op == "hours_to_minutes":
        return float(params["hours"]) * 60.0
    if op == "mean":
        vals = [float(x) for x in params["values"]]
        return statistics.fmean(vals)
    if op == "downtime_minutes":
        window = float(params["window_minutes"])
        avail = float(params["availability"])
        return round(window * (1.0 - avail), 6)
    if op == "format_shard":
        return f"{params['tier']}-s{params['shard']}"
    if op == "median":
        return statistics.median([float(x) for x in params["values"]])
    if op == "p95_headroom":
        return round(float(params["capacity"]) - float(params["peak"]) * 1.05, 6)
    return None


def solve_workspace(work_dir: Path) -> None:
    doc = json.loads((work_dir / "input.json").read_text(encoding="utf-8"))
    answers: dict[str, object] = {}
    for item in doc.get("items", []):
        val = solve_item(item)
        if val is not None:
            answers[str(item["id"])] = val
    (work_dir / "answer.json").write_text(
        json.dumps({"answers": answers}, indent=2) + "\n",
        encoding="utf-8",
    )


if __name__ == "__main__":
    solve_workspace(Path.cwd())
