from __future__ import annotations
import csv, io

def summarize_csv(text: str) -> dict[str, float | int]:
    reader = csv.DictReader(io.StringIO(text))
    net = 0.0
    count = 0
    for row in reader:
        kind = row["kind"]
        amt = float(row["amount"])
        # BUG 1: refund rows should subtract amt, not add!
        # BUG 2: padded headers / blank whitespace rows crash on row["kind"].
        net += amt
        count += 1
    return {"net": round(net, 2), "count": count}
