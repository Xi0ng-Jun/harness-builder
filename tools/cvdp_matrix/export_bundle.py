"""Pack fine-grained CVDP server experiment details into <=250-line text chunks and reassemble locally."""
from __future__ import annotations

import base64
from collections import Counter
import difflib
import hashlib
import io
import json
import lzma
from pathlib import Path
import re
import shutil
import tarfile

TEXT_EXTS = {
    ".md", ".txt", ".json", ".toml", ".yml", ".yaml", ".py", ".sh",
    ".mjs", ".js", ".ts", ".v", ".sv", ".vh", ".svh", ".csv", ".patch",
}
SKIP_DIRS = {".home", "sessions", "__pycache__", ".git", ".cache", "sim_build", "node_modules", "vcd"}
SKIP_EXTS = {".vcd", ".fst", ".vvp", ".o", ".a", ".so", ".pyc", ".tgz", ".gz", ".bundle"}
EDA_TOOLS = ("iverilog", "vvp", "verilator", "yosys", "pytest", "cocotb")


def _read_json(path: Path):
    try:
        if path.is_file():
            return json.loads(path.read_text("utf-8", errors="replace"))
    except (OSError, ValueError):
        pass
    return None


def _add_bytes(tf: tarfile.TarFile, arcname: str, data: bytes) -> None:
    info = tarfile.TarInfo(name=arcname)
    info.size = len(data)
    info.mode = 0o644
    tf.addfile(info, io.BytesIO(data))


def _add_file_if_exists(tf: tarfile.TarFile, src: Path, arcname: str, max_bytes: int | None = None) -> None:
    try:
        if not src.is_file() or src.is_symlink():
            return
        raw = src.read_bytes()
        if max_bytes is not None and len(raw) > max_bytes:
            raw = b"...[truncated head]...\n" + raw[-max_bytes:]
        _add_bytes(tf, arcname, raw)
    except OSError:
        pass


def _summarize_stream_file(stream_path: Path, *, max_events: int | None = None, max_cmds: int = 10) -> dict:
    """Extract compact tool & reasoning summary from Claude stream-json or DSH ndjson."""
    turns = 0
    tool_counts: Counter[str] = Counter()
    eda_hits: Counter[str] = Counter()
    bash_cmds: list[str] = []
    edited_files: list[str] = []
    events_digest: list[dict] = []
    final_reason = None

    try:
        with stream_path.open("r", encoding="utf-8", errors="replace") as f:
            for line in f:
                s = line.strip()
                if not s:
                    continue
                try:
                    ev = json.loads(s)
                except ValueError:
                    continue
                if not isinstance(ev, dict):
                    continue
                etype = str(ev.get("type") or "")
                if etype == "final":
                    final_reason = (ev.get("reason") or {}).get("kind") or ev.get("reason")

                # Claude stream-json assistant message blocks
                msg = ev.get("message") if isinstance(ev.get("message"), dict) else ev
                content = msg.get("content")
                if etype in ("assistant", "turn", "model") or msg.get("role") == "assistant":
                    turns += 1
                if isinstance(content, list):
                    for blk in content:
                        if not isinstance(blk, dict):
                            continue
                        btype = blk.get("type")
                        if btype == "text" and max_events is not None and len(events_digest) < max_events:
                            txt = str(blk.get("text") or "").strip()
                            if txt:
                                events_digest.append({"kind": "text", "text": txt[:600]})
                        elif btype in ("tool_use", "tool_call"):
                            tname = str(blk.get("name") or "tool")
                            tool_counts[tname] += 1
                            inp = blk.get("input") if isinstance(blk.get("input"), dict) else {}
                            cmd = str(inp.get("command") or inp.get("cmd") or "")
                            fp = str(inp.get("file_path") or inp.get("path") or "")
                            if cmd:
                                if len(bash_cmds) < 60:
                                    bash_cmds.append(cmd[:240])
                                for tool_kw in EDA_TOOLS:
                                    if tool_kw in cmd:
                                        eda_hits[tool_kw] += 1
                            if fp and fp not in edited_files and len(edited_files) < 40:
                                edited_files.append(fp)
                            if max_events is not None and len(events_digest) < max_events:
                                events_digest.append({
                                    "kind": "tool", "name": tname,
                                    "cmd": cmd[:300] if cmd else None,
                                    "path": fp or None,
                                })

                # DSH ndjson tool events
                if "tool" in etype or "command" in ev or "toolName" in ev:
                    tname = str(ev.get("toolName") or ev.get("tool") or etype)
                    if tname and btype if "btype" in locals() else True:
                        if not isinstance(content, list):
                            tool_counts[tname] += 1
                    args_obj = ev.get("input") or ev.get("args") or ev
                    if isinstance(args_obj, dict):
                        cmd = str(args_obj.get("command") or args_obj.get("cmd") or "")
                        fp = str(args_obj.get("path") or args_obj.get("filePath") or "")
                        if cmd:
                            if len(bash_cmds) < 60:
                                bash_cmds.append(cmd[:240])
                            for tool_kw in EDA_TOOLS:
                                if tool_kw in cmd:
                                    eda_hits[tool_kw] += 1
                        if fp and fp not in edited_files and len(edited_files) < 40:
                            edited_files.append(fp)
                        if max_events is not None and len(events_digest) < max_events and (cmd or fp):
                            events_digest.append({"kind": "dsh_tool", "name": tname, "cmd": cmd[:300], "path": fp})
                if max_events is not None and len(events_digest) < max_events:
                    txt_val = ev.get("text") or ev.get("delta")
                    if isinstance(txt_val, str) and len(txt_val.strip()) > 30 and etype not in ("delta", "content_block_delta"):
                        events_digest.append({"kind": etype or "msg", "text": txt_val.strip()[:600]})
    except OSError:
        pass

    res = {
        "file": stream_path.name,
        "bytes": stream_path.stat().st_size if stream_path.exists() else 0,
        "turns": turns,
        "tool_counts": dict(tool_counts),
        "eda_tool_mentions": dict(eda_hits),
        "edited_files": edited_files,
        "sample_commands": bash_cmds[:max_cmds],
        "final_reason": final_reason,
    }
    if max_events is not None:
        res["events_digest"] = events_digest
    return res


def _collect_stock_hashes(dsh_stock_prod: Path | None) -> set[str]:
    hashes: set[str] = set()
    if not dsh_stock_prod or not dsh_stock_prod.is_dir():
        return hashes
    for p in dsh_stock_prod.rglob("*"):
        try:
            if p.is_file() and not p.is_symlink():
                hashes.add(hashlib.sha256(p.read_bytes()).hexdigest())
        except OSError:
            continue
    return hashes


def _pack_harness_tree(
    tf: tarfile.TarFile, hdir: Path, arc_prefix: str,
    dsh_stock_prod: Path | None, stock_hashes: set[str] | None = None,
) -> None:
    if not hdir.is_dir():
        return
    stock_prod = dsh_stock_prod if (dsh_stock_prod and dsh_stock_prod.is_dir()) else None
    diff_chunks: list[str] = []
    for p in sorted(hdir.rglob("*")):
        try:
            if not p.is_file() or p.is_symlink():
                continue
            rel = p.relative_to(hdir)
            if any(part in SKIP_DIRS for part in rel.parts) or p.suffix.lower() in SKIP_EXTS:
                continue
            cur_bytes = p.read_bytes()
            if stock_hashes and hashlib.sha256(cur_bytes).hexdigest() in stock_hashes:
                continue
            if rel.parts[0] == "product" and stock_prod is not None:
                sub_rel = Path(*rel.parts[1:])
                orig = stock_prod / sub_rel
                if orig.is_file() and orig.read_bytes() == cur_bytes:
                    continue
                orig_lines = orig.read_text("utf-8", errors="replace").splitlines(True) if orig.is_file() else []
                cur_lines = cur_bytes.decode("utf-8", errors="replace").splitlines(True)
                diff_chunks.extend(difflib.unified_diff(
                    orig_lines, cur_lines, fromfile=f"a/product/{sub_rel}", tofile=f"b/product/{sub_rel}",
                ))
            _add_file_if_exists(tf, p, f"{arc_prefix}/{rel.as_posix()}", max_bytes=131072)
        except OSError:
            continue
    if diff_chunks:
        _add_bytes(tf, f"{arc_prefix}/_product_vs_stock.patch", "".join(diff_chunks).encode("utf-8"))


def _pack_workspace_notes(
    tf: tarfile.TarFile, ws: Path, arc_prefix: str,
    stock_hashes: set[str] | None = None, max_total_bytes: int = 1_572_864,
) -> None:
    if not ws.is_dir():
        return
    cands: list[tuple[int, Path, Path]] = []
    for p in sorted(ws.rglob("*")):
        try:
            if not p.is_file() or p.is_symlink():
                continue
            rel = p.relative_to(ws)
            if any(part in SKIP_DIRS for part in rel.parts) or p.suffix.lower() in SKIP_EXTS:
                continue
            st_size = p.stat().st_size
            if st_size == 0 or st_size > 98304:
                continue
            if p.suffix.lower() in TEXT_EXTS or p.name in ("MANIFEST.md", "CLAUDE.md", "GUIDE.md", "start", "Dockerfile"):
                prio = 0 if rel.parts[0] in ("experience", "research", "harness", "researcher", "tools") else 1
                cands.append((prio, rel, p))
        except OSError:
            continue
    cands.sort(key=lambda item: (item[0], item[1].as_posix()))
    used = 0
    for _, rel, p in cands:
        if used >= max_total_bytes:
            break
        try:
            raw = p.read_bytes()
            if stock_hashes and hashlib.sha256(raw).hexdigest() in stock_hashes:
                continue
            _add_bytes(tf, f"{arc_prefix}/{rel.as_posix()}", raw)
            used += len(raw)
        except OSError:
            continue


def _pack_state_dir(
    tf: tarfile.TarFile, state_dir: Path, arc_prefix: str, *,
    is_dev: bool, dsh_stock_prod: Path | None, stock_hashes: set[str] | None, with_rtl: bool,
) -> int:
    if not state_dir.is_dir():
        return 0
    _add_file_if_exists(tf, state_dir / "ledger/head.json", f"{arc_prefix}/ledger/head.json")
    _add_file_if_exists(tf, state_dir / "ledger/ledger.jsonl", f"{arc_prefix}/ledger/ledger.jsonl")

    if is_dev:
        vroot = state_dir / "harness/versions"
        if vroot.is_dir():
            for vp in sorted(vroot.iterdir()):
                if vp.is_file() and vp.suffix == ".json":
                    _add_file_if_exists(tf, vp, f"{arc_prefix}/harness_versions/{vp.name}")
                elif vp.is_dir():
                    _pack_harness_tree(tf, vp, f"{arc_prefix}/harness_versions/{vp.name}", dsh_stock_prod, stock_hashes)
        rroot = state_dir / "researcher/versions"
        if rroot.is_dir():
            for rp in sorted(rroot.iterdir()):
                if rp.is_file() and rp.suffix == ".json":
                    _add_file_if_exists(tf, rp, f"{arc_prefix}/researcher_versions/{rp.name}")
                elif rp.is_dir():
                    _pack_harness_tree(tf, rp, f"{arc_prefix}/researcher_versions/{rp.name}", dsh_stock_prod, stock_hashes)
        kroot = state_dir / "knowledge/versions"
        if kroot.is_dir():
            for kp in sorted(kroot.rglob("*")):
                if kp.is_file() and not kp.is_symlink():
                    _add_file_if_exists(tf, kp, f"{arc_prefix}/knowledge/{kp.relative_to(kroot).as_posix()}", 98304)
        mroot = state_dir / "frozen/materials"
        if mroot.is_dir():
            for mp in sorted(mroot.rglob("*")):
                if mp.is_file() and not mp.is_symlink():
                    _add_file_if_exists(tf, mp, f"{arc_prefix}/frozen_materials/{mp.relative_to(mroot).as_posix()}", 98304)
        sroot = state_dir / "sessions"
        if sroot.is_dir():
            for sp in sorted(sroot.glob("s*")):
                for fn in ("record.json", "usage.json", "brief.md", "BRIEF.md"):
                    _add_file_if_exists(tf, sp / fn, f"{arc_prefix}/sessions/{sp.name}/{fn}", 65536)
        _pack_workspace_notes(tf, state_dir / "workspace", f"{arc_prefix}/workspace", stock_hashes)
        stream_files: list[Path] = []
        ws_sess = state_dir / "workspace/sessions"
        if ws_sess.is_dir():
            stream_files.extend(
                fp for fp in sorted(ws_sess.iterdir())
                if fp.is_file() and fp.suffix in (".jsonl", ".ndjson")
            )
        dsh_sess = state_dir / "workspace/.home/.dsh"
        if dsh_sess.is_dir():
            stream_files.extend(sorted(p for p in dsh_sess.rglob("*.jsonl") if p.is_file())[:12])
        if stream_files:
            digests = [_summarize_stream_file(fp, max_events=220) for fp in stream_files]
            _add_bytes(tf, f"{arc_prefix}/dev_session_streams_digest.json",
                       (json.dumps(digests, indent=2, ensure_ascii=False) + "\n").encode("utf-8"))

    runs_dir = state_dir / "dev/runs"
    if not runs_dir.is_dir():
        return 0
    rows: list[str] = []
    for rdir in sorted(runs_dir.glob("r*")):
        if not rdir.is_dir():
            continue
        rec = _read_json(rdir / "record.json") or {"run": rdir.name}
        usage = None if "usage" in rec else _read_json(rdir / "usage.json")
        meta = _read_json(rdir / "out/meta.json")
        vmetrics = _read_json(rdir / "score/verify/metrics.json")
        slog_p = rdir / "score/verify/summary.log"
        slog_tail = None
        if slog_p.is_file() and (is_dev or rec.get("score") != 1.0):
            try:
                tail_lim = 1500 if is_dev else 650
                slog_tail = slog_p.read_text("utf-8", errors="replace")[-tail_lim:]
            except OSError:
                pass
        hb_logs = rdir / "out/logs/agent/hb"
        trace_sum = None
        for cand in ("claude.jsonl", "dsh.ndjson"):
            if (hb_logs / cand).is_file():
                trace_sum = _summarize_stream_file(
                    hb_logs / cand, max_events=None, max_cmds=(25 if is_dev else 8),
                )
                break
        stderr_tail = None
        for err_cand in ("claude.stderr", "dsh.stderr"):
            ep = hb_logs / err_cand
            if ep.is_file() and ep.stat().st_size > 0:
                try:
                    stderr_tail = ep.read_text("utf-8", errors="replace")[-800:]
                except OSError:
                    pass
        row = {
            "run": rdir.name, "record": rec, "usage": usage,
            "meta": meta, "verify_metrics": vmetrics,
            "solver_trace": trace_sum, "stderr_tail": stderr_tail,
            "verify_log_tail": slog_tail,
        }
        rows.append(json.dumps(row, ensure_ascii=False))
        if with_rtl and (rdir / "out/submission/code").is_dir():
            for sv in sorted((rdir / "out/submission/code").rglob("*")):
                if sv.is_file() and sv.suffix.lower() in (".v", ".sv", ".vh", ".svh") and sv.stat().st_size <= 65536:
                    rel_sv = sv.relative_to(rdir / "out/submission/code").as_posix()
                    _add_file_if_exists(tf, sv, f"{arc_prefix}/submissions/{rdir.name}/{rel_sv}", 65536)
    if rows:
        _add_bytes(tf, f"{arc_prefix}/runs_digest.jsonl", ("\n".join(rows) + "\n").encode("utf-8"))
    return len(rows)


def _pack_one_exp_root(
    tf: tarfile.TarFile, exp_root: Path, root_prefix: str, *,
    only: list[str] | None, with_rtl: bool,
) -> tuple[list[str], int]:
    pf_path = exp_root / "PREFLIGHT.json"
    tf_path = exp_root / "TRANSFER_PREFLIGHT.json"
    if not pf_path.is_file() and not tf_path.is_file():
        raise RuntimeError(f"Neither PREFLIGHT.json nor TRANSFER_PREFLIGHT.json found in {exp_root}")

    pfx = f"{root_prefix}/" if root_prefix else ""
    dsh_stock_prod = exp_root / "shared/dsh-v0-stock/product"
    stock_hashes = _collect_stock_hashes(dsh_stock_prod)

    for top_fn in ("PREFLIGHT.json", "TRANSFER_PREFLIGHT.json", "WEEKEND_QUEUE.json"):
        _add_file_if_exists(tf, exp_root / top_fn, f"{pfx}{top_fn}")
    if (exp_root / "logs").is_dir():
        for lp in sorted((exp_root / "logs").glob("*.log")):
            _add_file_if_exists(tf, lp, f"{pfx}logs/{lp.name}", max_bytes=98304)
    for aux_dir in ("stage1_exports", "stage1_memory_pack"):
        ad = exp_root / aux_dir
        if ad.is_dir():
            for ap in sorted(ad.rglob("*")):
                if ap.is_file() and not ap.is_symlink():
                    _add_file_if_exists(tf, ap, f"{pfx}{aux_dir}/{ap.relative_to(ad).as_posix()}", max_bytes=131072)

    packed_labels: list[str] = []
    total_runs = 0

    if pf_path.is_file():
        manifest = json.loads(pf_path.read_text("utf-8"))
        selected = only or list((manifest.get("experiments") or {}).keys())
        for key in selected:
            e = (manifest.get("experiments") or {}).get(key)
            if not e:
                continue
            packed_labels.append(f"{root_prefix}:{key}" if root_prefix else key)
            if e["kind"] == "baseline":
                for part in ("practice", "exam"):
                    for fn in ("scenario.json", "site.json", "evaluation.toml"):
                        _add_file_if_exists(tf, Path(e[part]["scenario"]) / fn, f"{pfx}experiments/{key}/{part}-scenario/{fn}")
                    total_runs += _pack_state_dir(
                        tf, Path(e[part]["state"]), f"{pfx}experiments/{key}/{part}-state",
                        is_dev=False, dsh_stock_prod=dsh_stock_prod, stock_hashes=stock_hashes, with_rtl=with_rtl,
                    )
            else:
                for fn in ("scenario.json", "site.json", "evaluation.toml"):
                    _add_file_if_exists(tf, Path(e["dev"]["scenario"]) / fn, f"{pfx}experiments/{key}/dev-scenario/{fn}")
                exp_harness = Path(e["dev"]["scenario"]).parent / "exported/harness"
                _pack_harness_tree(tf, exp_harness, f"{pfx}experiments/{key}/exported_harness", dsh_stock_prod, stock_hashes)
                total_runs += _pack_state_dir(
                    tf, Path(e["dev"]["state"]), f"{pfx}experiments/{key}/dev-state",
                    is_dev=True, dsh_stock_prod=dsh_stock_prod, stock_hashes=stock_hashes, with_rtl=with_rtl,
                )
                total_runs += _pack_state_dir(
                    tf, Path(e["practice_eval_state"]), f"{pfx}experiments/{key}/practice-eval-state",
                    is_dev=False, dsh_stock_prod=dsh_stock_prod, stock_hashes=stock_hashes, with_rtl=with_rtl,
                )
                total_runs += _pack_state_dir(
                    tf, Path(e["exam_state"]), f"{pfx}experiments/{key}/exam-state",
                    is_dev=False, dsh_stock_prod=dsh_stock_prod, stock_hashes=stock_hashes, with_rtl=with_rtl,
                )

    if tf_path.is_file() and not only:
        tm = json.loads(tf_path.read_text("utf-8"))
        for pkey in sorted((tm.get("pairs") or {}).keys()):
            for arm in ("control", "treatment"):
                cell = (tm["pairs"][pkey] or {}).get(arm)
                if not cell:
                    continue
                tlabel = f"{pkey}/{arm}"
                packed_labels.append(f"{root_prefix}:{tlabel}" if root_prefix else tlabel)
                t_arc = f"{pfx}transfer/{pkey}/{arm}"
                for fn in ("scenario.json", "site.json", "evaluation.toml"):
                    _add_file_if_exists(tf, Path(cell["scenario"]) / fn, f"{t_arc}/dev-scenario/{fn}")
                exp_harness = Path(cell["scenario"]).parent / "exported/harness"
                _pack_harness_tree(tf, exp_harness, f"{t_arc}/exported_harness", dsh_stock_prod, stock_hashes)
                total_runs += _pack_state_dir(
                    tf, Path(cell["state"]), f"{t_arc}/dev-state",
                    is_dev=True, dsh_stock_prod=dsh_stock_prod, stock_hashes=stock_hashes, with_rtl=with_rtl,
                )
                p_eval_st = cell.get("practice_eval_state")
                if p_eval_st:
                    total_runs += _pack_state_dir(
                        tf, Path(p_eval_st), f"{t_arc}/practice-eval-state",
                        is_dev=False, dsh_stock_prod=dsh_stock_prod, stock_hashes=stock_hashes, with_rtl=with_rtl,
                    )
                total_runs += _pack_state_dir(
                    tf, Path(cell["exam_state"]), f"{t_arc}/exam-state",
                    is_dev=False, dsh_stock_prod=dsh_stock_prod, stock_hashes=stock_hashes, with_rtl=with_rtl,
                )

    return packed_labels, total_runs


def export_experiment_chunks(
    exp_root: Path, out_dir: Path, *,
    extra_exp_roots: list[Path] | None = None,
    only: list[str] | None = None, max_lines: int = 240,
    line_width: int = 800, with_rtl: bool = False,
) -> dict:
    if not 20 <= max_lines <= 250:
        raise ValueError("--max-lines must be between 20 and 250")
    roots = [exp_root.resolve()] + [Path(p).expanduser().resolve() for p in (extra_exp_roots or [])]
    multi = len(roots) > 1

    tar_buf = io.BytesIO()
    selected: list[str] = []
    total_runs = 0
    with tarfile.open(fileobj=tar_buf, mode="w") as tf:
        for r in roots:
            lbls, n_runs = _pack_one_exp_root(
                tf, r, (r.name if multi else ""), only=only, with_rtl=with_rtl,
            )
            selected.extend(lbls)
            total_runs += n_runs

    raw_tar = tar_buf.getvalue()
    xz_bytes = lzma.compress(raw_tar, format=lzma.FORMAT_XZ, preset=9 | lzma.PRESET_EXTREME)
    arc_sha = hashlib.sha256(xz_bytes).hexdigest()
    b64_str = base64.b64encode(xz_bytes).decode("ascii")
    b64_lines = [b64_str[i:i + line_width] for i in range(0, len(b64_str), line_width)]

    payload_per_chunk = max_lines - 2  # reserve line 1 header + last line footer => total <= max_lines (<=250)
    chunks = [b64_lines[i:i + payload_per_chunk] for i in range(0, len(b64_lines), payload_per_chunk)] or [[]]

    out_dir.mkdir(parents=True, exist_ok=True)
    for old in out_dir.glob("part_*.txt"):
        old.unlink()

    written_files: list[Path] = []
    n_total = len(chunks)
    for idx, body_lines in enumerate(chunks, start=1):
        body_joined = "\n".join(body_lines)
        c_sha = hashlib.sha256(body_joined.encode("ascii")).hexdigest()[:16]
        hdr = f"# HB-CVDP-CHUNK {idx:03d}/{n_total:03d} chunk_sha256={c_sha} archive_sha256={arc_sha}"
        ftr = f"# END-HB-CVDP-CHUNK {idx:03d}/{n_total:03d}"
        full_lines = [hdr, *body_lines, ftr]
        assert len(full_lines) <= max_lines <= 250
        p = out_dir / f"part_{idx:03d}_of_{n_total:03d}.txt"
        p.write_text("\n".join(full_lines) + "\n", encoding="utf-8")
        written_files.append(p)

    return {
        "experiments": selected,
        "runs_packed": total_runs,
        "raw_tar_bytes": len(raw_tar),
        "xz_bytes": len(xz_bytes),
        "archive_sha256": arc_sha,
        "num_chunks": n_total,
        "max_lines_per_chunk": max_lines,
        "files": [str(p) for p in written_files],
    }


_CHUNK_RE = re.compile(
    r"# HB-CVDP-CHUNK (\d+)/(\d+) chunk_sha256=([0-9a-f]+) archive_sha256=([0-9a-f]{64})\r?\n"
    r"(.*?)\r?\n# END-HB-CVDP-CHUNK \1/\2",
    re.DOTALL,
)


def import_experiment_chunks(sources: list[Path], out_dir: Path) -> dict:
    raw_texts: list[str] = []
    for src in sources:
        if src.is_dir():
            for fp in sorted(src.glob("*.txt")):
                raw_texts.append(fp.read_text("utf-8"))
        elif src.is_file():
            raw_texts.append(src.read_text("utf-8"))
        else:
            raise FileNotFoundError(f"Chunk source not found: {src}")

    found: dict[int, str] = {}
    expected_total = None
    expected_arc_sha = None
    for txt in raw_texts:
        for m in _CHUNK_RE.finditer(txt):
            idx, total = int(m.group(1)), int(m.group(2))
            c_sha, arc_sha, body = m.group(3), m.group(4), m.group(5)
            body_norm = "\n".join(ln.strip() for ln in body.splitlines() if ln.strip())
            got_c_sha = hashlib.sha256(body_norm.encode("ascii")).hexdigest()[:len(c_sha)]
            if got_c_sha != c_sha:
                raise RuntimeError(f"Chunk {idx:03d}/{total:03d} corrupted (sha256 {got_c_sha} != {c_sha})")
            if expected_total is None:
                expected_total, expected_arc_sha = total, arc_sha
            elif (total, arc_sha) != (expected_total, expected_arc_sha):
                raise RuntimeError("Mixed chunks from different exports detected!")
            found[idx] = body_norm.replace("\n", "")

    if not expected_total:
        raise RuntimeError("No valid `# HB-CVDP-CHUNK` blocks found in input path(s).")
    missing = [i for i in range(1, expected_total + 1) if i not in found]
    if missing:
        raise RuntimeError(f"Missing chunk(s): {missing} (have {sorted(found)} of 1..{expected_total})")

    b64_all = "".join(found[i] for i in range(1, expected_total + 1))
    xz_bytes = base64.b64decode(b64_all)
    if hashlib.sha256(xz_bytes).hexdigest() != expected_arc_sha:
        raise RuntimeError("Full archive SHA-256 mismatch after reassembly!")

    raw_tar = lzma.decompress(xz_bytes, format=lzma.FORMAT_XZ)
    if out_dir.exists():
        shutil.rmtree(out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)
    with tarfile.open(fileobj=io.BytesIO(raw_tar), mode="r") as tf:
        tf.extractall(out_dir, filter="data")
    return {
        "chunks_verified": expected_total,
        "archive_sha256": expected_arc_sha,
        "extracted_bytes": len(raw_tar),
        "out_dir": str(out_dir.resolve()),
    }
