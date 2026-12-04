#!/usr/bin/env python3
"""Read-only, capped export of one ALW development run, as a text envelope.

Two parts, because the developer transcript is much larger than everything else:

  core     provenance, ledger, version lineage and the v0 -> delivery diff, the
           delivery MANIFEST, session/run/score/enter records, request totals.
  process  the developer's workspace files and a filtered transcript of its
           tool calls (assistant text and tool inputs, not tool results).
  all      both, in one envelope.

Nothing is written under the state directory. Secrets in the ledger are dropped,
long strings clipped, and each part is capped; the cap report says what was cut.
"""
from __future__ import annotations

import base64
import hashlib
import io
import json
import os
import re
import sys
import tarfile
from pathlib import Path

SKIP_DIRS = {"__pycache__", ".git", "node_modules"}
DROP_KEYS = {"key", "api_key", "apikey", "token", "secret", "authorization", "password"}
CLIP = 4000
CORE_CAP = 3 << 20
PROCESS_CAP = 3 << 20


def safe(root, rel):
    p = (root / rel).resolve()
    if p != root and root not in p.parents:
        raise ValueError("unsafe path: " + str(rel))
    return p


def read_json(path, default=None):
    try:
        return json.loads(path.read_bytes())
    except (OSError, ValueError):
        return default


def sanitize(value, depth=0):
    if depth > 8:
        return "<deep>"
    if isinstance(value, dict):
        return {str(k): sanitize(v, depth + 1) for k, v in value.items()
                if str(k).lower() not in DROP_KEYS}
    if isinstance(value, (list, tuple)):
        return [sanitize(v, depth + 1) for v in list(value)[:200]]
    if isinstance(value, str):
        return value if len(value) <= CLIP else value[:CLIP] + f"\n[... {len(value) - CLIP} more characters]"
    if isinstance(value, float) and not (value == value and abs(value) != float("inf")):
        return None
    return value


def dump(name, obj):
    return json.dumps(obj, indent=1, sort_keys=True, allow_nan=False, default=str) + "\n"


def tree(version_dir):
    files = {}
    for dirpath, dirnames, filenames in os.walk(version_dir):
        dirnames[:] = sorted(d for d in dirnames if d not in SKIP_DIRS)
        for f in sorted(filenames):
            p = Path(dirpath) / f
            rel = p.relative_to(version_dir).as_posix()
            try:
                data = p.read_bytes()
            except OSError:
                continue
            files[rel] = {"bytes": len(data), "sha256": hashlib.sha256(data).hexdigest(),
                          "text": p.suffix.lower() in {".md", ".txt", ".py", ".mjs", ".js",
                                                       ".json", ".sh", ".toml", ".yaml", ".yml",
                                                       ".ts", ".jsonc", ".cfg", ".ini", ".tex"},
                          "exec": bool(p.stat().st_mode & 0o111)}
    return files


def text_of(version_dir, rel, limit=200_000):
    try:
        data = (version_dir / rel).read_bytes()
    except OSError:
        return None
    if len(data) > limit:
        return None
    try:
        return data.decode()
    except UnicodeDecodeError:
        return None


def unified(left, right, rel, from_name="v0", to_name="delivery"):
    import difflib
    def side(d):
        if d is None or not (d / rel).exists():
            return ""
        return text_of(d, rel)
    a, b = side(left), side(right)
    if a is None or b is None:
        return None
    return "".join(difflib.unified_diff(a.splitlines(True), b.splitlines(True),
                                        fromfile=f"{from_name}/{rel}", tofile=f"{to_name}/{rel}", n=3))


def files_diff(before, after):
    added = sorted(set(after) - set(before))
    removed = sorted(set(before) - set(after))
    changed = sorted(k for k in set(before) & set(after) if before[k]["sha256"] != after[k]["sha256"])
    def brief(names, side):
        return [{"path": n, "bytes": side[n]["bytes"]} for n in names]
    return {"added": brief(added, after), "removed": brief(removed, before),
            "changed": brief(changed, after),
            "bytes_before": sum(x["bytes"] for x in before.values()),
            "bytes_after": sum(x["bytes"] for x in after.values())}


def workspace_harness(ws, ddir):
    """Compare the developer's working copy with the nominated version."""
    if not (ws / "MANIFEST.md").exists() and not any(ws.glob("start")):
        return {"note": "no workspace/harness"}, None
    have, want = tree(ws), tree(ddir)
    changes = files_diff(want, have)
    pieces, size = [], 0
    for rel in [c["path"] for c in changes["added"] + changes["changed"]]:
        d = unified(ddir, ws, rel, "delivery", "workspace/harness")
        if d and size < 200_000:
            pieces.append(d)
            size += len(d)
    return changes, ("\n".join(pieces) if pieces else None)


def build_core(root, notes):
    state = safe(root, "state")
    if not (state / "harness" / "versions" / "v0.json").is_file():
        raise ValueError(f"{root}: no harness versions under state/harness/versions")
    if not (root / "dev-launch").is_dir():
        raise ValueError(f"{root}: no dev-launch directory")
    files = {}
    launch = safe(root, "dev-launch")
    exit_code = None
    for name in ("exit", "stop-reason", "host.rev", "limits.json"):
        p = launch / name
        if p.is_file():
            txt = p.read_text(errors="replace").strip()
            if name == "exit":
                exit_code = int(txt) if txt.lstrip("-").isdigit() else txt
            files[f"launch/{name}"] = txt
    scenario = read_json(root / "scenario" / "scenario.json", {}) or read_json(state / "scenario.json", {}) or {}
    lock = read_json(state / "split.lock.json", {}) or {}
    versions_dir = state / "harness" / "versions"
    metas = []
    for p in sorted(versions_dir.glob("v*.json"), key=lambda p: int(re.sub(r"\D", "", p.stem))):
        meta = read_json(p, {}) or {}
        metas.append(meta)
    if not metas:
        raise ValueError("no harness versions")
    built = []
    for i, meta in enumerate(metas):
        v = meta["version"]
        cur = tree(versions_dir / v)
        prev = tree(versions_dir / metas[i - 1]["version"]) if i else None
        built.append({"version": v, "hash": meta.get("hash"), "note": meta.get("note"),
                      "created": meta.get("created"), "files": sorted(cur),
                      "diff": files_diff(prev, cur) if prev else None})
    v0 = metas[0]["version"]
    delivery = None
    for line in (state / "ledger" / "ledger.jsonl").read_text(errors="replace").splitlines():
        try:
            e = json.loads(line)
        except ValueError:
            continue
        if e.get("kind") == "delivery_designated":
            delivery = e["data"]["version"]
    if delivery is None:
        delivery = metas[-1]["version"]
    v0dir, ddir = versions_dir / v0, versions_dir / delivery
    dmeta = next(m for m in metas if m["version"] == delivery)
    changes = files_diff(tree(v0dir), tree(ddir))
    diffs = []
    for rel in [c["path"] for c in changes["added"] if "changed" in c] + [c["path"] for c in changes["changed"]]:
        d = unified(v0dir, ddir, rel)
        if d:
            diffs.append(d)
    files["provenance.json"] = dump("provenance", {
        "run_dir": str(root), "host_rev": (launch / "host.rev").read_text().strip()
        if (launch / "host.rev").is_file() else None,
        "code_rev": (root / "code.rev").read_text().strip() if (root / "code.rev").is_file() else None,
        "alw_rev": (root / "alw.rev").read_text().strip() if (root / "alw.rev").is_file() else None,
        "solver_image": (root / "solver-image.id").read_text().strip()
        if (root / "solver-image.id").is_file() else None,
        "baseline_exit": (root / "baseline.exit").read_text().strip()
        if (root / "baseline.exit").is_file() else None,
        "development_exit": exit_code, "split": lock.get("split") or scenario.get("split"),
        "split_hash": lock.get("hash"), "models": scenario.get("models"),
        "solver_settings": scenario.get("solver_settings"), "limits": scenario.get("limits"),
        "v0": metas[0], "delivery": dmeta})
    ledger = []
    for line in (state / "ledger" / "ledger.jsonl").read_text(errors="replace").splitlines():
        try:
            ledger.append(json.dumps(sanitize(json.loads(line)), sort_keys=True))
        except ValueError:
            ledger.append(json.dumps({"kind": "unparsed", "text": line[:1000]}))
    files["ledger.jsonl"] = "\n".join(ledger) + "\n"
    files["versions.json"] = dump("versions", built)
    files["delivery.json"] = dump("delivery", {
        "version": delivery, "hash": dmeta.get("hash"),
        "manifest": text_of(ddir, "MANIFEST.md"), "start": text_of(ddir, "start"),
        "files": tree(ddir), "changes_from_v0": changes})
    files["delivery.diff"] = "\n".join(diffs) if diffs else "(no text differences)\n"
    ws_changes, ws_diff = workspace_harness(state / "workspace" / "harness", ddir)
    files["workspace-harness.json"] = dump("workspace-harness", ws_changes)
    if ws_diff:
        files["workspace-harness.diff"] = ws_diff
    files["sessions.json"] = dump("sessions", session_records(state))
    files["runs.json"] = dump("runs", dev_records(state))
    files["usage.json"] = dump("usage", usage_summary(state))
    files["scenario.json"] = dump("scenario", sanitize(scenario))
    brief = state / "sandbox" / "BRIEF.md"
    if brief.is_file():
        files["BRIEF.md"] = brief.read_text(errors="replace")
    mat = state / "materials"
    if mat.is_dir():
        files["materials.json"] = dump("materials", {
            p_.relative_to(mat).as_posix(): p_.stat().st_size
            for p_ in sorted(mat.rglob("*")) if p_.is_file()})
    files["README.txt"] = notes.format(part="core")
    total = sum(len(v.encode()) for v in files.values())
    return fit(files, total, CORE_CAP, notes)


def session_records(state):
    out = []
    for d in sorted((state / "sessions").glob("s*")):
        rec = read_json(d / "record.json")
        item = {"session": d.name, "record": sanitize(rec) if rec else None}
        for name in ("agent.stdout", "agent.stderr"):
            p = d / name
            if p.is_file():
                txt = p.read_text(errors="replace")
                item[name] = {"bytes": len(txt), "head": txt[:2000], "tail": txt[-2000:]}
        out.append(item)
    return out


def dev_records(state):
    out = {"runs": [], "scores": [], "enters": []}
    for d in sorted((state / "dev" / "runs").glob("r*")):
        rec = read_json(d / "record.json", {}) or {}
        meta = read_json(d / "out" / "meta.json", {}) or {}
        metrics = read_json(d / "score" / "verify" / "verifier" / "evaluation" / "metrics.json", {}) or {}
        usage = read_json(d / "usage.json", {}) or {}
        gds = d / "out" / "submission" / "layout.gds"
        out["runs"].append({
            "run": d.name, "task": rec.get("task"), "version": rec.get("version"),
            "run_seconds_requested": rec.get("run_seconds"),
            "invalid": sanitize(rec.get("invalid")),
            "run_result": sanitize(rec.get("run_result")), "score_result": sanitize(rec.get("score_result")),
            "agent": {k: meta.get(k) for k in ("started", "seconds", "timed_out", "exit_code",
                                               "submission_present", "harbor_exit_code")},
            "agent_detail": sanitize(meta.get("agent")),
            "official_score": metrics.get("score"), "official_status": metrics.get("status"),
            "stages": {k: v.get("status") for k, v in (metrics.get("stages") or {}).items()
                       if isinstance(v, dict)},
            "gds_bytes": gds.stat().st_size if gds.is_file() else 0,
            "usage": sanitize(usage)})
    for d in sorted((state / "dev" / "scores").glob("s*")):
        rec = read_json(d / "record.json", {}) or {}
        metrics = read_json(d / "score" / "verify" / "verifier" / "evaluation" / "metrics.json", {}) or {}
        out["scores"].append({"score": d.name, "task": rec.get("task"), "source": rec.get("source"),
                              "official_score": metrics.get("score"),
                              "official_status": metrics.get("status"),
                              "score_result": sanitize(rec.get("score_result")),
                              "stages": {k: v.get("status") for k, v in (metrics.get("stages") or {}).items()
                                         if isinstance(v, dict)}})
    for d in sorted((state / "dev" / "enters").glob("e*")):
        rec = read_json(d / "record.json", {}) or {}
        item = {"enter": d.name, "task": rec.get("task"), "command": sanitize(rec.get("command")),
                "work": rec.get("work"), "enter_result": sanitize(rec.get("enter_result"))}
        for name in ("enter.stdout", "enter.stderr"):
            p = d / name
            if p.is_file():
                txt = p.read_text(errors="replace")
                item[name] = {"bytes": len(txt), "tail": txt[-1000:]}
        out["enters"].append(item)
    return out


def usage_summary(state):
    groups = {}
    total = {}
    path = state / "model-requests.jsonl"
    if not path.is_file():
        return {"note": "no model-requests.jsonl"}
    for line in path.read_text(errors="replace").splitlines():
        try:
            e = json.loads(line)
        except ValueError:
            continue
        owner = (e.get("owner") or "?").split("/")[0]
        params = e.get("params")
        key = (e.get("pool"), owner, e.get("status"), json.dumps(params, sort_keys=True) if params else None)
        g = groups.setdefault(key, {"requests": 0, "input_tokens": 0, "output_tokens": 0,
                                    "cache_read_tokens": 0, "cache_write_tokens": 0,
                                    "upstream_errors": 0, "seconds": 0.0, "wait_seconds": 0.0,
                                    "paths": {}})
        for k in ("requests", "input_tokens", "output_tokens", "cache_read_tokens",
                  "cache_write_tokens", "upstream_errors", "seconds", "wait_seconds"):
            g[k] += e.get(k, 0) or 0
        g["paths"][e.get("path") or "?"] = g["paths"].get(e.get("path") or "?", 0) + 1
        for k in ("requests", "upstream_errors"):
            total[k] = total.get(k, 0) + (e.get(k, 0) or 0)
    rows = []
    for (pool, owner, status, params), g in sorted(groups.items(), key=lambda x: str(x[0])):
        rows.append({"pool": pool, "owner": owner, "status": status,
                     "params": json.loads(params) if params else None, **g})
    return {"totals": total, "groups": rows}


def workspace_files(state, notes):
    root = state / "workspace"
    files = {}
    cap = 1 << 20
    total = 0
    listing = []
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(d for d in dirnames if d not in SKIP_DIRS and d != ".home")
        if Path(dirpath) == root and "harness" in dirnames:
            dirnames.remove("harness")
        for f in sorted(filenames):
            p = Path(dirpath) / f
            rel = p.relative_to(root).as_posix()
            try:
                size = p.stat().st_size
            except OSError:
                continue
            entry = {"path": rel, "bytes": size}
            listing.append(entry)
            if total < cap and size <= 262_144:
                try:
                    txt = p.read_text()
                except (UnicodeDecodeError, OSError):
                    continue
                entry["included"] = True
                files[f"workspace/{rel}"] = txt
                total += len(txt)
    files["workspace-tree.json"] = dump("workspace", {"files": listing,
                                                      "included_bytes": total, "cap": cap})
    return files


def transcript_files(state):
    home = state / "workspace" / ".home"
    out = {}
    cap = 2 << 20
    total = 0
    for p in sorted(home.rglob("*.jsonl")):
        if total >= cap:
            break
        rel = p.relative_to(home).as_posix()
        lines = []
        with p.open(errors="replace") as f:
            for line in f:
                if total >= cap:
                    lines.append(json.dumps({"cut": "size cap reached"}))
                    break
                try:
                    e = json.loads(line)
                except ValueError:
                    continue
                item = compact_transcript(e)
                if item:
                    txt = json.dumps(item, sort_keys=True)
                    lines.append(txt)
                    total += len(txt)
        if lines:
            out[f"transcript/{rel}"] = "\n".join(lines) + "\n"
    return out


def compact_transcript(e):
    if not isinstance(e, dict):
        return None
    msg = e.get("message") if isinstance(e.get("message"), dict) else None
    base = {"t": e.get("timestamp") or e.get("time"), "type": e.get("type")}
    if msg:
        base["role"] = msg.get("role")
        content = msg.get("content")
        if isinstance(content, str):
            base["text"] = content[:600]
        elif isinstance(content, list):
            texts, tools = [], []
            for c in content:
                if not isinstance(c, dict):
                    continue
                if c.get("type") == "text":
                    texts.append((c.get("text") or "")[:600])
                elif c.get("type") == "tool_use":
                    inp = c.get("input") or {}
                    detail = inp.get("file_path") or inp.get("path") or inp.get("notebook_path")
                    cmd = inp.get("command")
                    tools.append({"tool": c.get("name"), "path": detail,
                                  "command": (cmd if isinstance(cmd, str) else None) and cmd[:300],
                                  "bytes": len(json.dumps(inp))})
                elif c.get("type") == "thinking":
                    texts.append("[thinking] " + (c.get("thinking") or "")[:400])
                elif c.get("type") == "tool_result":
                    continue
            if texts:
                base["text"] = "\n".join(texts)[:900]
            if tools:
                base["tools"] = tools
        if not (base.get("text") or base.get("tools")):
            return None
        return base
    return None


def build_process(root, notes):
    state = safe(root, "state")
    files = workspace_files(state, notes)
    files.update(transcript_files(state))
    files["README.txt"] = notes.format(part="process")
    total = sum(len(v.encode()) for v in files.values())
    return fit(files, total, PROCESS_CAP, notes)


CUT_ORDER = ["delivery.diff", "workspace-harness.diff", "workspace/", "transcript/"]


def fit(files, total, cap, notes):
    if total <= cap:
        return files
    cut = []
    for prefix in CUT_ORDER:
        for name in sorted(files, reverse=True):
            if total <= cap:
                break
            if name == "README.txt" or not name.startswith(prefix):
                continue
            data = files.pop(name)
            total -= len(data.encode())
            cut.append(name)
            if total <= cap:
                break
    files.setdefault("cut.json", dump("cut", {"cap": cap, "omitted": cut,
                                              "bytes_kept": total}))
    return files


def envelope(files):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:xz") as tar:
        for name, data in sorted(files.items()):
            blob = data.encode() if isinstance(data, str) else data
            header = tarfile.TarInfo(name)
            header.size, header.mode, header.mtime = len(blob), 0o600, 0
            tar.addfile(header, io.BytesIO(blob))
    data = buf.getvalue()
    return hashlib.sha256(data).hexdigest() + "\n" + base64.encodebytes(data).decode("ascii")


NOTES = """ALW development export, part {part}.

Taken read-only from a completed formal run. Nothing was executed and no file
under the state directory was changed. Secrets are dropped from ledger entries,
strings longer than 4000 characters are clipped, and each part has a size cap;
cut.json lists anything omitted. The first line of this file is the SHA-256 of
the .tar.xz that the rest of the file encodes in base64.
"""


if __name__ == "__main__":
    args = sys.argv[1:]
    chunk = 0
    rest = []
    for a in args:
        if a.startswith("--chunk="):
            chunk = int(a.split("=", 1)[1])
        else:
            rest.append(a)
    if not rest or rest[0].startswith("-"):
        sys.exit("usage: export_development.py FORMAL_RUN_DIR [core|process|all] [--chunk=BYTES]")
    root = Path(rest[0]).resolve(strict=True)
    part = rest[1] if len(rest) > 1 else "all"
    if part not in ("core", "process", "all"):
        sys.exit("part must be core, process or all")
    files = {}
    if part in ("core", "all"):
        files.update(build_core(root, NOTES))
    if part in ("process", "all"):
        files.update(build_process(root, NOTES))
    text = envelope(files)
    if chunk <= 0:
        sys.stdout.write(text)
    else:
        digest, body = text.split("\n", 1)
        sys.stdout.write(f"#SHA256 {digest}\n")
        size = max(chunk - chunk % 4, 4)
        parts = [body[i:i + size] for i in range(0, len(body), size)]
        for i, piece in enumerate(parts, 1):
            sys.stdout.write(f"#CHUNK {i}/{len(parts)}\n{piece}\n")
        sys.stderr.write(f"{len(parts)} chunk(s); drop # lines, join the rest in order\n")
