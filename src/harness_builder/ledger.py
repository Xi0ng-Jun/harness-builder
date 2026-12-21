"""Append-only record of everything the outside program does (rule 3).

One JSON object per line in ``ledger.jsonl``. Each entry carries the hash of the
previous one and its own hash; ``head.json`` holds the count and the last hash, so
editing, deleting, reordering or cutting off entries is found by ``verify``.
"""
from __future__ import annotations

import atexit
import fcntl
import hashlib
import json
import os
import subprocess
import threading
from contextlib import contextmanager
from datetime import datetime, timezone
from pathlib import Path


class LedgerError(Exception):
    """The ledger does not verify."""


class _Pending(LedgerError):
    """Only a verified native snapshot may be read until recovery."""


def _canonical(obj) -> str:
    return json.dumps(obj, sort_keys=True, separators=(",", ":"), ensure_ascii=False)


def _entry_hash(entry: dict) -> str:
    body = {k: v for k, v in entry.items() if k != "hash"}
    return hashlib.sha256(_canonical(body).encode()).hexdigest()


def now() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="seconds")


_pipe_lock = threading.Lock()
_writer = None


@atexit.register
def _close_writer():
    global _writer
    writer, _writer = _writer, None
    if writer:
        try:
            writer.stdin.close()
        except BrokenPipeError:
            pass
        writer.stdout.close()
        try:
            writer.wait(timeout=5)
        except subprocess.TimeoutExpired:
            writer.kill()
            writer.wait()


def _request(root, action, **fields):
    global _writer
    from .portable import NATIVE_BINARY
    if not NATIVE_BINARY or 'HB_INTAKE_DEADLINE' in os.environ:
        raise LedgerError('Native ledger unavailable in this session')
    packet = json.dumps(dict(dir=str(root.absolute()), action=action, **fields),
                        allow_nan=False, ensure_ascii=False).encode() + b'\n'
    with _pipe_lock:
        if _writer is None:
            _writer = subprocess.Popen([NATIVE_BINARY, '_ledger'], env={}, stdin=subprocess.PIPE,
                                       stdout=subprocess.PIPE, start_new_session=True)
        try:
            _writer.stdin.write(packet)
            _writer.stdin.flush()
            response = json.loads(_writer.stdout.readline())
        except BaseException as exc:
            _close_writer()
            if isinstance(exc, (OSError, ValueError)):
                raise LedgerError('Lost ledger connection; inspect history before resuming') from exc
            raise
        if isinstance(response, dict) and 'error' in response:
            raise LedgerError(response['error'])
        return response


class Ledger:
    def __init__(self, root: str | Path):
        self.root = Path(root)
        self.root.mkdir(parents=True, exist_ok=True)
        self.path = self.root / "ledger.jsonl"
        self.head_path = self.root / "head.json"
        self.lock_path = self.root / "lock"
        self.pending = self.root / 'pending.jsonl'

    def preview_pending(self):
        snapshot = _request(self.root, 'preview')
        problems = self._problems(map(_canonical, snapshot['entries']), snapshot['head'])
        if problems:
            raise LedgerError('; '.join(problems))
        return snapshot

    def recover(self, expected):
        return _request(self.root, 'recover', expected=expected)

    def _clean(self):
        if os.path.lexists(self.pending):
            raise _Pending('Interrupted ledger write: resume the approved experiment')

    @contextmanager
    def _locked(self, *, write=False):
        with open(self.lock_path, "a") as lock:
            fcntl.flock(lock, fcntl.LOCK_EX if write else fcntl.LOCK_SH)
            try:
                self._clean()
                yield
            finally:
                fcntl.flock(lock, fcntl.LOCK_UN)

    def _head(self) -> dict:
        try:
            return json.loads(self.head_path.read_text())
        except FileNotFoundError:
            return {"count": 0, "hash": ""}

    def append(self, kind: str, /, **data) -> dict:
        """Add one entry and return it. ``data`` must be JSON-serialisable."""
        return self.append_batch([(kind, data)])[0]

    def append_batch(self, items):
        from .portable import NATIVE_BINARY
        if not items:
            raise ValueError('empty ledger batch')
        if NATIVE_BINARY:
            return _request(self.root, 'append', entries=[dict(kind=k, data=d) for k, d in items])
        with self._locked(write=True):
            head = self._head()
            entries = []
            for kind, data in items:
                entry = {"seq": head["count"], "time": now(), "kind": kind, "data": data,
                         "prev": head["hash"]}
                entry["hash"] = _entry_hash(entry)
                entries.append(entry)
                head = {"count": head["count"] + 1, "hash": entry["hash"]}
            lines = ''.join(_canonical(e) + '\n' for e in entries)
            with open(self.path, "a", encoding="utf-8") as f:
                f.write(lines)
                f.flush()
                os.fsync(f.fileno())
            tmp = self.head_path.with_suffix(".tmp")
            tmp.write_text(_canonical(head))
            os.replace(tmp, self.head_path)
        return entries

    def entries(self, kind: str | None = None) -> list[dict]:
        try:
            with self._locked():  # never a half-written last line
                lines = self.path.read_bytes().splitlines()
        except _Pending:
            out = self.preview_pending()['entries']
        except FileNotFoundError:
            return []
        else:
            out = [json.loads(line) for line in lines if line.strip()]
        return [e for e in out if kind is None or e["kind"] == kind]

    def last(self, kind: str) -> dict | None:
        # Search backwards in bytes so UTF-8 may straddle a block. Keep long
        # lines as fragments and join once, without rescanning each prefix.
        try:
            with self._locked(), self.path.open('rb') as stream:
                pos = stream.seek(0, os.SEEK_END)
                fragments = []
                while pos:
                    size = min(pos, 32768)
                    pos -= size
                    stream.seek(pos)
                    parts = stream.read(size).split(b'\n')
                    for line in reversed(parts[1:]):
                        if fragments:
                            line += b''.join(reversed(fragments))
                            fragments.clear()
                        if line.strip() and (entry := json.loads(line))['kind'] == kind:
                            return entry
                    fragments.append(parts[0])
                first = b''.join(reversed(fragments))
                if first.strip() and (entry := json.loads(first))['kind'] == kind:
                    return entry
        except _Pending:
            entries = self.preview_pending()['entries']
            return next((e for e in reversed(entries) if e['kind'] == kind), None)
        except FileNotFoundError:
            pass
        return None

    def verify(self) -> list[str]:
        """Problems found; an empty list means the ledger is intact."""
        try:
            with self._locked():  # not between an append's two writes
                try:
                    lines = self.path.read_bytes().splitlines()
                except FileNotFoundError:
                    lines = []
                head = self._head()
        except _Pending:
            self.preview_pending()
            return []
        return self._problems(lines, head)

    def verified_entries(self) -> list[dict]:
        """Read a recorded experiment once, even when its archive is read-only."""
        with self.lock_path.open('rb') as lock:
            fcntl.flock(lock, fcntl.LOCK_SH)
            self._clean()
            lines = self.path.read_bytes().splitlines()
            head = self._head()
        entries = []
        problems = self._problems(lines, head, entries)
        if problems:
            raise LedgerError(f'{self.path}: ' + '; '.join(problems))
        return entries

    @staticmethod
    def _problems(lines, head, entries=None):
        problems = []
        prev, count = "", 0
        for i, line in enumerate(lines):
            try:
                e = json.loads(line)
            except ValueError:
                problems.append(f"line {i + 1}: not JSON")
                prev = None
                continue
            if not isinstance(e, dict):
                problems.append(f"line {i + 1}: not an entry")
                continue
            if e.get("seq") != i:
                problems.append(f"line {i + 1}: seq {e.get('seq')} != {i}")
            if prev is not None and e.get("prev") != prev:
                problems.append(f"line {i + 1}: does not follow the previous entry")
            if e.get("hash") != _entry_hash(e):
                problems.append(f"line {i + 1}: content does not match its hash")
            if entries is not None:
                entries.append(e)
            prev, count = e.get("hash"), i + 1
        if head != {"count": count, "hash": prev or ""}:
            problems.append(f"head says {head!r}, file has {count} ending {str(prev or '')[:12]}")
        return problems

    def check(self) -> None:
        problems = self.verify()
        if problems:
            raise LedgerError(f"{self.path}: " + "; ".join(problems))
