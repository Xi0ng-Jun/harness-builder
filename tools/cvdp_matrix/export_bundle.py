"""Package scrubbed, GitHub-safe CVDP experiment artifacts, traces, submissions, and HTML views for offline analysis."""
from __future__ import annotations

from collections import Counter
import gzip
import io
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tarfile

from urllib.parse import urlsplit

from . import EXPERIMENTS
from .report import print_cvdp_report

_CRED_RE = re.compile(r"(https?://)[^/@\s\"']+@", re.IGNORECASE)
_BEARER_RE = re.compile(r"(Bearer\s+)[A-Za-z0-9._\-]{12,}", re.IGNORECASE)
_SKIP_DIRS = {".home", "__pycache__", ".cache", ".pytest_cache", "node_modules", "sim_build", ".git"}
_SKIP_EXTS = {".vcd", ".fst", ".out", ".o", ".a", ".so", ".pyc", ".whl", ".tar", ".gz", ".bundle"}
_RTL_EXTS = {".v", ".sv", ".vh", ".svh"}
_TOOL_KW = ("iverilog", "vvp", "verilator", "yosys", "pytest", "cocotb")


def _build_scrubber() -> list[tuple[str, str]]:
    repls: list[tuple[str, str]] = []
    for k in ("ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "SSAP_UPSTREAM_KEY", "HB_MODEL_KEY"):
        v = (os.environ.get(k) or "").strip()
        if len(v) >= 6:
            repls.append((v, "<REDACTED_SECRET>"))
    for uvar, tag in (
        ("ANTHROPIC_BASE_URL", "<INTERNAL_GATEWAY_HOST>"),
        ("SSAP_GATEWAY", "<INTERNAL_GATEWAY_HOST>"),
        ("HTTP_PROXY", "<INTERNAL_PROXY_HOST>"),
        ("HTTPS_PROXY", "<INTERNAL_PROXY_HOST>"),
        ("http_proxy", "<INTERNAL_PROXY_HOST>"),
        ("https_proxy", "<INTERNAL_PROXY_HOST>"),
    ):
        raw = (os.environ.get(uvar) or "").strip()
        if raw:
            h = urlsplit(raw).hostname
            if h and h not in ("127.0.0.1", "localhost", "::1"):
                repls.append((h, tag))
    # Sort longest-first to avoid partial substring clobbering
    return sorted(set(repls), key=lambda x: -len(x[0]))


def _scrub(text: str, secrets: list[tuple[str, str]]) -> str:
    out = _CRED_RE.sub(r"\1<REDACTED>@", text)
    out = _BEARER_RE.sub(r"\1<REDACTED>", out)
    for needle, tag in secrets:
        out = out.replace(needle, tag)
    return out


def _write_scrubbed(src: Path, dst: Path, secrets: list[str], max_bytes: int = 2_000_000) -> bool:
    if not src.is_file() or src.is_symlink() or src.stat().st_size > max_bytes:
        return False
    raw = src.read_text("utf-8", errors="replace")
    dst.parent.mkdir(parents=True, exist_ok=True)
    dst.write_text(_scrub(raw, secrets), encoding="utf-8")
    return True


def _copy_filtered_tree(src_root: Path, dst_root: Path, secrets: list[str], *, skip_sessions: bool = False) -> int:
    if not src_root.is_dir() or src_root.is_symlink():
        return 0
    copied = 0
    for root, dirs, files in os.walk(src_root, followlinks=False):
        rp = Path(root)
        rel_dir = rp.relative_to(src_root)
        dirs[:] = [
            d for d in dirs
            if d not in _SKIP_DIRS
            and not (skip_sessions and rel_dir == Path(".") and d == "sessions")
            and not (rp / d).is_symlink()
        ]
        for fname in files:
            fp = rp / fname
            if fp.is_symlink() or fp.suffix.lower() in _SKIP_EXTS:
                continue
            if _write_scrubbed(fp, dst_root / rel_dir / fname, secrets, max_bytes=524_288):
                copied += 1
    return copied


def _summarize_agent_stream(hb_log_dir: Path) -> dict:
    counts: Counter[str] = Counter()
    for sname in ("claude.jsonl", "dsh.ndjson"):
        sp = hb_log_dir / sname
        if not sp.is_file() or sp.is_symlink():
            continue
        counts["stream_bytes"] += sp.stat().st_size
        try:
            with sp.open("r", encoding="utf-8", errors="replace") as f:
                for line in f:
                    counts["events"] += 1
                    low = line.lower()
                    if '"tool_use"' in low or '"tool_call"' in low or '"bash"' in low:
                        counts["tool_events"] += 1
                    for kw in _TOOL_KW:
                        if kw in low:
                            counts[f"{kw}_mentions"] += 1
        except OSError:
            pass
    return dict(counts)


def _export_one_state(state_dir: Path, dst_dir: Path, hb_host: Path, hb_env: dict, secrets: list[str]) -> dict:
    if not state_dir.is_dir():
        return {"exists": False}
    dst_dir.mkdir(parents=True, exist_ok=True)

    # 1. Ledger & harness versions & knowledge snapshots
    for lfile in ("ledger/ledger.jsonl", "ledger/head.json"):
        _write_scrubbed(state_dir / lfile, dst_dir / lfile, secrets, max_bytes=25_000_000)
    _copy_filtered_tree(state_dir / "harness/versions", dst_dir / "harness_versions", secrets)
    _copy_filtered_tree(state_dir / "knowledge", dst_dir / "knowledge", secrets)

    # 2. Developer workspace, session metadata, and compressed dev session streams
    ws_files = _copy_filtered_tree(state_dir / "workspace", dst_dir / "dev_workspace", secrets, skip_sessions=True)
    _copy_filtered_tree(state_dir / "sessions", dst_dir / "dev_sessions_meta", secrets)
    ws_sess = state_dir / "workspace/sessions"
    if ws_sess.is_dir():
        gz_dir = dst_dir / "dev_session_streams"
        gz_dir.mkdir(parents=True, exist_ok=True)
        for sf in sorted(ws_sess.iterdir()):
            if sf.is_file() and not sf.is_symlink() and sf.stat().st_size <= 200_000_000:
                txt = _scrub(sf.read_text("utf-8", errors="replace"), secrets).encode("utf-8")
                gz_bytes = gzip.compress(txt, compresslevel=6)
                if len(gz_bytes) <= 45_000_000:
                    (gz_dir / (sf.name + ".gz")).write_bytes(gz_bytes)

    # 3. Native hb-host HTML view (read-only, lock-free)
    view_html = dst_dir / "view.html"
    if hb_host.is_file():
        res = subprocess.run(
            [str(hb_host), "--state", str(state_dir), "view", "--out", str(view_html)],
            env=hb_env, capture_output=True, text=True,
        )
        if res.returncode == 0 and view_html.is_file():
            view_html.write_text(_scrub(view_html.read_text("utf-8", errors="replace"), secrets), encoding="utf-8")

    # 4. Merge all Solver runs -> runs_index.jsonl + verify_logs.jsonl.gz + submissions.tar.gz
    runs_root = state_dir / "dev/runs"
    n_runs = 0
    if runs_root.is_dir():
        idx_lines: list[str] = []
        vlog_buf = io.StringIO()
        sub_tar_p = dst_dir / "submissions.tar.gz"
        with tarfile.open(sub_tar_p, "w:gz") as stf:
            for rdir in sorted(runs_root.glob("r*")):
                if not rdir.is_dir() or rdir.is_symlink():
                    continue
                n_runs += 1
                rid = rdir.name
                row: dict = {"run": rid}
                for key, rel in (
                    ("record", "record.json"),
                    ("usage", "usage.json"),
                    ("meta", "out/meta.json"),
                    ("verify_metrics", "score/verify/metrics.json"),
                    ("agent_run", "out/logs/agent/hb/run.json"),
                ):
                    p = rdir / rel
                    if p.is_file() and not p.is_symlink():
                        try:
                            row[key] = json.loads(_scrub(p.read_text("utf-8", errors="replace"), secrets))
                        except ValueError:
                            pass
                row["trace_telemetry"] = _summarize_agent_stream(rdir / "out/logs/agent/hb")
                idx_lines.append(json.dumps(row, ensure_ascii=False))

                slog = rdir / "score/verify/summary.log"
                if slog.is_file() and not slog.is_symlink():
                    vlog_buf.write(json.dumps({
                        "run": rid,
                        "task": (row.get("record") or {}).get("task"),
                        "summary_log": _scrub(slog.read_text("utf-8", errors="replace")[-12000:], secrets),
                    }, ensure_ascii=False) + "\n")

                sub_code = rdir / "out/submission/code"
                if sub_code.is_dir() and not sub_code.is_symlink():
                    for fp in sorted(sub_code.rglob("*")):
                        if fp.is_file() and not fp.is_symlink() and fp.suffix.lower() in _RTL_EXTS and fp.stat().st_size <= 262_144:
                            arcname = f"{rid}/{fp.relative_to(sub_code)}"
                            data = _scrub(fp.read_text("utf-8", errors="replace"), secrets).encode("utf-8")
                            ti = tarfile.TarInfo(name=arcname)
                            ti.size = len(data)
                            ti.mode = 0o644
                            stf.addfile(ti, io.BytesIO(data))

        (dst_dir / "runs_index.jsonl").write_text("\n".join(idx_lines) + ("\n" if idx_lines else ""), encoding="utf-8")
        with gzip.open(dst_dir / "verify_logs.jsonl.gz", "wt", encoding="utf-8", compresslevel=6) as vf:
            vf.write(vlog_buf.getvalue())

    return {"exists": True, "runs": n_runs, "workspace_files": ws_files}


def export_analysis_bundle(
    repo_root: Path, exp_root: Path, hb_host: Path, hb_env: dict, hb_status_fn, out_dir: Path
) -> tuple[Path, Path]:
    secrets = _build_scrubber()
    if out_dir.exists():
        shutil.rmtree(out_dir)
    out_dir.mkdir(parents=True, exist_ok=True)

    pf = exp_root / "PREFLIGHT.json"
    if not pf.is_file():
        raise RuntimeError(f"Missing {pf}")
    _write_scrubbed(pf, out_dir / "PREFLIGHT.json", secrets)
    if (exp_root / "TRANSFER_PREFLIGHT.json").is_file():
        _write_scrubbed(exp_root / "TRANSFER_PREFLIGHT.json", out_dir / "TRANSFER_PREFLIGHT.json", secrets)

    # Capture text report
    import contextlib
    rep_buf = io.StringIO()
    with contextlib.redirect_stdout(rep_buf):
        print_cvdp_report(repo_root, exp_root, hb_status_fn)
    (out_dir / "SUMMARY_REPORT.txt").write_text(_scrub(rep_buf.getvalue(), secrets), encoding="utf-8")

    # Outer logs
    if (exp_root / "logs").is_dir():
        for lf in sorted((exp_root / "logs").glob("*.log")):
            _write_scrubbed(lf, out_dir / "logs" / lf.name, secrets, max_bytes=5_000_000)

    manifest = json.loads(pf.read_text("utf-8"))
    summary_stats: dict = {}
    for key, entry in manifest.get("experiments", {}).items():
        slug = EXPERIMENTS[key]["slug"]
        exp_dst = out_dir / "experiments" / f"{key}-{slug}"
        summary_stats[key] = {}
        if entry["kind"] == "baseline":
            for part in ("practice", "exam"):
                summary_stats[key][part] = _export_one_state(
                    Path(entry[part]["state"]), exp_dst / part, hb_host, hb_env, secrets
                )
        else:
            exp_h = exp_root / "runs" / slug / "exported/harness"
            if exp_h.is_dir():
                _copy_filtered_tree(exp_h, exp_dst / "exported_harness", secrets)
            for label, skey in (("dev", "dev"), ("practice_eval", "practice_eval_state"), ("exam", "exam_state")):
                sp = Path(entry["dev"]["state"]) if skey == "dev" else Path(entry[skey])
                summary_stats[key][label] = _export_one_state(sp, exp_dst / label, hb_host, hb_env, secrets)

    (out_dir / "EXPORT_MANIFEST.json").write_text(json.dumps(summary_stats, indent=2) + "\n", encoding="utf-8")
    tar_path = out_dir.parent / f"{out_dir.name}.tar.gz"
    with tarfile.open(tar_path, "w:gz") as tf:
        tf.add(out_dir, arcname=out_dir.name)
    return out_dir, tar_path
