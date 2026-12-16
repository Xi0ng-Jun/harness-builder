"""The materials folder (rule 5).

Every addition becomes its own numbered, read-only subdirectory ``NNNN-<name>``
whose tree hash is on the ledger; nothing is ever changed or merged, so ``verify``
can find any edit, removal or unrecorded addition.

Materials are given before development: once the first development session has
started (``dev_session_started`` is on the ledger) nothing more is accepted, also
not between sessions.
"""
from __future__ import annotations

import re
import shutil
from pathlib import Path

from .harness_repo import make_read_only, tree_hash
from .ledger import Ledger


class MaterialsError(Exception):
    pass


def _slug(name: str) -> str:
    s = re.sub(r"[^A-Za-z0-9._-]+", "-", name).strip("-.")
    return s[:60] or "material"


class Materials:
    def __init__(self, root: str | Path, ledger: Ledger, *, create=True):
        self.root = Path(root)
        if create:
            self.root.mkdir(parents=True, exist_ok=True)
        self.ledger = ledger

    def _new_dir(self, name: str) -> Path:
        n = sum(1 for _ in self.root.iterdir()) + 1
        while True:
            d = self.root / f"{n:04d}-{_slug(name)}"
            try:
                d.mkdir()
                return d
            except FileExistsError:
                n += 1

    def _record(self, d: Path, note: str, source: str) -> dict:
        make_read_only(d)
        entry = {"material": d.name, "hash": tree_hash(d), "note": note, "source": source}
        self.ledger.append("material_added", **entry)
        return entry

    def locked(self) -> bool:
        """True once development has started; from then on nothing is added."""
        return self.ledger.last("dev_session_started") is not None

    def add(self, src: str | Path, note: str = "", name: str | None = None) -> dict:
        """Add a copy of a file or directory as a new material."""
        if self.locked():
            raise MaterialsError("development has started; materials are no longer accepted")
        src = Path(src)
        if not src.exists():
            raise MaterialsError(f"{src}: not found")
        d = self._new_dir(name or src.name)
        if src.is_dir():
            shutil.copytree(src, d, symlinks=True, dirs_exist_ok=True)
        else:
            shutil.copy2(src, d / src.name)
        return self._record(d, note, str(src.absolute()))

    def entries(self) -> list[dict]:
        return [e["data"] for e in self.ledger.entries("material_added")]

    def verify(self) -> list[str]:
        """Problems found; empty means every material is exactly as recorded."""
        problems = []
        recorded = {e["material"]: e["hash"] for e in self.entries()}
        for name, digest in recorded.items():
            d = self.root / name
            if not d.is_dir():
                problems.append(f"{name}: missing")
            elif tree_hash(d) != digest:
                problems.append(f"{name}: changed since it was added")
        for d in self.root.iterdir() if self.root.exists() else ():
            if d.name not in recorded:
                problems.append(f"{d.name}: not on record")
        return problems

