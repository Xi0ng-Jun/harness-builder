from __future__ import annotations
import csv, io

def summarize_csv(text: str) -> dict[str, float | int]:
    lines = [ln for ln in text.splitlines() if ln.strip()]
    if not lines:
        return {"net": 0.0, "count": 0}
    reader = csv.DictReader(io.StringIO("\n".join(lines)))
    net = 0.0
    count = 0
    for raw_row in reader:
        row = {(k or "").strip(): (v or "").strip() for k, v in raw_row.items()}
        if not row.get("kind"):
            continue
        amt = float(row["amount"])
        if row["kind"].lower() == "refund":
            net -= amt
        else:
            net += amt
        count += 1
    return {"net": round(net, 2), "count": count}
