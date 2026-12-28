from __future__ import annotations
import json
from pathlib import Path

class KVStore:
    def __init__(self, path: Path) -> None:
        self.path = path

    def _rows(self) -> list[dict[str, object]]:
        if not self.path.is_file():
            return []
        return [json.loads(ln) for ln in self.path.read_text("utf-8").splitlines() if ln.strip()]

    def put_assignment(self, expr: str) -> None:
        # BUG 1: values containing '=' fail with ValueError on unpack!
        k, v = expr.split("=", 1)
        with self.path.open("a", encoding="utf-8") as fh:
            fh.write(json.dumps({"op": "set", "k": k, "v": v}) + "\n")

    def delete(self, key: str) -> None:
        # BUG 2: forgets to append delete tombstone!
        return None

    def get(self, key: str) -> str | None:
        cur: str | None = None
        for r in self._rows():
            if r.get("k") == key and r.get("op") == "set":
                cur = str(r.get("v"))
        return cur
