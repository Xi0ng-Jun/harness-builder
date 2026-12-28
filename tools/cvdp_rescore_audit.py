#!/usr/bin/env python3
"""Standalone read-only Stage 2 CVDP Heavy Docker rescore & original log audit CLI.

Zero third-party dependencies (Python 3.11+ stdlib only), zero model/API calls
(all Docker invocations enforce `--network none`), and strictly read-only on
`--exp-root`, `--state-root`, and `--cvdp-data-root` (writes only to `--audit-out`).
"""
from __future__ import annotations

import argparse
import base64
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor, as_completed
from datetime import datetime, timezone
import gzip
import hashlib
import io
import json
import lzma
import math
import os
from pathlib import Path
import re
import shutil
import stat
import statistics
import subprocess
import sys
import tarfile
import tempfile
import threading
import tomllib
from uuid import uuid4

REPO_ROOT = Path(__file__).resolve().parents[1]
ASSETS_DIR = REPO_ROOT / "tools/cvdp_matrix/assets"
HEAVY_TASKSET = "cvdp-heavy-oss"
DEFAULT_SIM_IMAGE = "nvidia/cvdp-sim:v1.0.0"
DEFAULT_VERIFY_CPUS = "2"
DEFAULT_VERIFY_MEMORY = "6g"
DEFAULT_SCORE_SECONDS = 300

HOST_ENV_ALLOW = (
    "PATH", "HOME", "USER", "LANG", "LC_ALL", "TERM",
    "TMPDIR", "DOCKER_HOST", "DOCKER_CONFIG", "VIRTUAL_ENV",
)
_PROXY_RE = re.compile(r"(?i)^.*_proxy$")

# Exact 29 Heavy tasks (30 services) whose docker-compose.yml omitted `working_dir: /rundir`
# and therefore received `/code/rundir` under v1 plan compilation. Used only as fallback when
# `--cvdp-data-root` is not mounted locally (e.g. archive dry-run) and for cross-checking.
HISTORICAL_V1_CWD_DIFF_SERVICES: dict[str, list[str]] = {
    "cvdp_agentic_heavy_802.11a_0001": ["direct"],
    "cvdp_agentic_heavy_SoomRV_0002": ["01-new-tb"],
    "cvdp_agentic_heavy_axi4_lite_0002": ["01-new-tb"],
    "cvdp_agentic_heavy_axis_0001": ["sanity"],
    "cvdp_agentic_heavy_cv32e40p_1_0001": ["sanity"],
    "cvdp_agentic_heavy_cva6_riscv_core_0005": ["sanity_v"],
    "cvdp_agentic_heavy_cva6_riscv_core_0013": ["sanity_v"],
    "cvdp_agentic_heavy_cva6_riscv_core_0029": ["sanity_v"],
    "cvdp_agentic_heavy_cva6_riscv_core_0037": ["sanity_v"],
    "cvdp_agentic_heavy_detect_human_faces_0002": ["01-new-tb"],
    "cvdp_agentic_heavy_edma_0001": ["01-new-tb"],
    "cvdp_agentic_heavy_edma_0008": ["08-new-tb"],
    "cvdp_agentic_heavy_enso_0003": ["tb_test"],
    "cvdp_agentic_heavy_enso_0045": ["tb_test"],
    "cvdp_agentic_heavy_enso_0054": ["tb_test"],
    "cvdp_agentic_heavy_enso_0060": ["tb_test"],
    "cvdp_agentic_heavy_fpga_nes_0003": ["sanity"],
    "cvdp_agentic_heavy_fpu_wrappers_0002": ["01-new-tb"],
    "cvdp_agentic_heavy_i2c_0007": ["xrun"],
    "cvdp_agentic_heavy_i2c_0046": ["xrun"],
    "cvdp_agentic_heavy_i2c_0049": ["xrun"],
    "cvdp_agentic_heavy_opene902_0001": ["sanity"],
    "cvdp_agentic_heavy_pulpino_0004": ["direct_axi2mem", "direct_core2axi"],
    "cvdp_agentic_heavy_rvx_0002": ["sanity"],
    "cvdp_agentic_heavy_rvx_0004": ["sanity"],
    "cvdp_agentic_heavy_verilog_axi_0001": ["tb_test"],
    "cvdp_agentic_heavy_verilog_pcie_0004": ["direct"],
    "cvdp_agentic_heavy_verilog_pcie_0025": ["direct"],
    "cvdp_agentic_heavy_verilog_pcie_0028": ["direct"],
}

SERVICE_HDR_RE = re.compile(r"^===\s*service:\s*(\S+)\s*\(rc=(-?\d+)\)\s*===\s*$")
COCOTB_SUMMARY_RE = re.compile(r"TESTS=(\d+)\s+PASS=(\d+)\s+FAIL=(\d+)\s+SKIP=(\d+)")
PYTEST_PASS_RE = re.compile(r"(\d+)\s+passed")
PYTEST_FAIL_RE = re.compile(r"(\d+)\s+(?:failed|error)")
COMPILE_ERR_RE = re.compile(
    r"(?:syntax error|Error-\[|%Error|elaboration failed|iverilog.*failed|"
    r"CalledProcessError.*iverilog|CalledProcessError.*verilator)",
    re.IGNORECASE,
)
TEST_FAIL_BANNER_RE = re.compile(r"\bTESTS?\s+FAILED\b(?!\s*[:=]\s*0\b)", re.IGNORECASE)
ZERO_TEST_FAIL_RE = re.compile(r"\b(?:0|no|zero)\s+tests?\s+failed\b", re.IGNORECASE)
COCOTB_FAIL_SUMMARY_RE = re.compile(r"TESTS=\d+\s+PASS=\d+\s+FAIL=[1-9]\d*\s+SKIP=\d+")
PYTEST_FAIL_SUMMARY_RE = re.compile(r"^=+.*\b[1-9]\d*\s+(?:failed|errors?)\b.*=+\s*$")
IVERILOG_ERR_LINE_RE = re.compile(
    r"^(?:[^\n]+:\d+:\s*(?:syntax\s+error\b|error:(?!\s*0\b)).*|I\s+give\s+up\.\s*|"
    r".*\b(?:\d+\s+error\(s\)\s+during\s+elaboration|elaboration\s+failed|Unable\s+to\s+open\s+input\s+file)\b.*)$",
    re.IGNORECASE,
)
HARD_SIM_FAIL_LINE_RE = re.compile(
    r"^\s*(?:%Error(?:-|\b).*|\*\*\s*Fatal\b.*|ASSERT(?:ION)?\s+FAIL(?:ED|URE)?\b.*)$"
)
GENERIC_SV_ERROR_LINE_RE = re.compile(
    r"^\s*(?:ERROR:\s+(?!0\b)\S+.*|\*\*\s*Error\b.*)$"
)
DIAG_LINE_RE = re.compile(
    r"(?:TESTS?\s+(?:PASSED|FAILED)|TESTS=\d+\s+PASS=|^\s*ERROR:\s+|%Error|"
    r"syntax\s+error|elaboration\s+failed|I\s+give\s+up\.|Unable\s+to\s+open\s+input\s+file|"
    r"ASSERT(?:ION)?\s+FAIL|TIMEOUT\s+after|^=+.*\b(?:passed|failed|errors?)\b.*=+$)",
    re.IGNORECASE,
)


def host_env(extra: dict[str, str] | None = None) -> dict[str, str]:
    env = {k: v for k, v in os.environ.items() if k in HOST_ENV_ALLOW and not _PROXY_RE.match(k)}
    if extra:
        env.update(extra)
    return env


def validate_readonly_boundaries(
    audit_out: Path,
    protected_roots: list[tuple[str, Path | None]],
) -> Path:
    """Refuse if `--audit-out` is equal to, inside, or an ancestor of any input root."""
    out_real = audit_out.expanduser().resolve(strict=False)
    for label, root in protected_roots:
        if root is None:
            continue
        r_real = root.expanduser().resolve(strict=False)
        if out_real == r_real or out_real.is_relative_to(r_real) or r_real.is_relative_to(out_real):
            raise ValueError(
                f"Refusing --audit-out ({out_real}): overlaps protected read-only {label} ({r_real}). "
                f"Choose a separate output directory outside exp_root, state_root, and cvdp_data_root."
            )
    return out_real


def redact_log(raw: str, max_chars: int = 12000) -> str:
    kept: list[str] = []
    for line in raw.splitlines():
        s = line.lstrip()
        if s.startswith(">") and "/src/" in line:
            continue
        if re.match(r"^>+\s+", s):
            continue
        kept.append(line.replace("/src/", "<verifier>/"))
    out = "\n".join(kept)
    return out[-max_chars:] if len(out) > max_chars else out


def detect_log_failure_banner(raw: str) -> str | None:
    lines = [ln.strip() for ln in raw.splitlines() if ln.strip()]
    for ln in lines:
        scrubbed = ZERO_TEST_FAIL_RE.sub("", ln)
        if TEST_FAIL_BANNER_RE.search(scrubbed):
            return redact_log(ln, max_chars=240)
    coco = COCOTB_SUMMARY_RE.findall(raw)
    authoritative_cocotb_pass = (
        bool(coco)
        and sum(int(m[1]) for m in coco) > 0
        and all(int(m[2]) == 0 for m in coco)
    )
    ordered_rxs = [
        COCOTB_FAIL_SUMMARY_RE,
        PYTEST_FAIL_SUMMARY_RE,
        IVERILOG_ERR_LINE_RE,
        HARD_SIM_FAIL_LINE_RE,
    ]
    if not authoritative_cocotb_pass:
        ordered_rxs.append(GENERIC_SV_ERROR_LINE_RE)
    for rx in ordered_rxs:
        for ln in lines:
            if rx.search(ln):
                return redact_log(ln, max_chars=240)
    return None


def extract_diagnostic_log_lines(raw: str, *, max_diag_lines: int = 60, tail_chars: int = 2400) -> dict:
    service_rcs: list[dict] = []
    diag_lines: list[str] = []
    for line in raw.splitlines():
        stripped = line.strip()
        if not stripped:
            continue
        m_svc = SERVICE_HDR_RE.match(stripped)
        if m_svc:
            service_rcs.append({"service": m_svc.group(1), "rc": int(m_svc.group(2))})
            continue
        if DIAG_LINE_RE.search(stripped) and len(diag_lines) < max_diag_lines:
            diag_lines.append(redact_log(stripped, max_chars=240))
    return {
        "service_rcs": service_rcs,
        "log_failure_banner": detect_log_failure_banner(raw),
        "diagnostic_lines": diag_lines,
        "log_tail": redact_log(raw, max_chars=tail_chars),
    }


def _read_json_ro(path: Path | None):
    if path is None:
        return None
    try:
        if path.is_file():
            return json.loads(path.read_text("utf-8", errors="replace"))
    except (OSError, ValueError):
        pass
    return None


def load_heavy_split_and_v2_plans(
    repo_root: Path = REPO_ROOT,
) -> tuple[list[str], list[str], dict[str, list[dict]]]:
    split_toml = repo_root / "src/harness_builder/tasksets" / f"{HEAVY_TASKSET}.toml"
    split_data = tomllib.loads(split_toml.read_text("utf-8"))
    practice_ids = list(split_data["sets"]["practice"])
    exam_ids = list(split_data["sets"]["exam"])
    plans_gz = repo_root / "tools/cvdp_matrix/assets/verifier_plans.json.gz"
    with gzip.open(plans_gz, "rt", encoding="utf-8") as pf:
        all_plans = json.load(pf)
    heavy_set = set(practice_ids) | set(exam_ids)
    v2_plans = {tid: all_plans[tid] for tid in sorted(heavy_set) if tid in all_plans}
    if len(v2_plans) != len(heavy_set):
        missing = sorted(heavy_set - set(v2_plans))
        raise RuntimeError(f"Canonical verifier_plans.json.gz missing Heavy tasks: {missing}")
    for tid, svcs in v2_plans.items():
        for svc in svcs:
            if svc.get("workdir") != "/rundir":
                raise RuntimeError(f"Canonical v2 plan for {tid}/{svc.get('name')} has workdir={svc.get('workdir')!r}")
    return practice_ids, exam_ids, v2_plans


def inspect_server_plans(
    cvdp_data_root: Path | None,
    practice_ids: list[str],
    exam_ids: list[str],
    v2_plans: dict[str, list[dict]],
) -> dict:
    all_heavy = sorted(set(practice_ids) | set(exam_ids))
    tasks_dir = (cvdp_data_root / "tasks" / HEAVY_TASKSET) if cvdp_data_root is not None else None
    if tasks_dir is None or not tasks_dir.is_dir():
        cwd_diff = {k: list(v) for k, v in HISTORICAL_V1_CWD_DIFF_SERVICES.items() if k in v2_plans}
        return {
            "cvdp_data_available": False,
            "tasks_root": str(tasks_dir) if tasks_dir else None,
            "plan_source": "historical_v1_fallback_no_cvdp_data",
            "materialized_marker": None,
            "tasks_inspected": 0,
            "server_plans": {},
            "cwd_diff_services": cwd_diff,
            "cwd_diff_practice_tasks": sorted(set(practice_ids) & set(cwd_diff)),
            "cwd_diff_exam_tasks": sorted(set(exam_ids) & set(cwd_diff)),
            "matches_historical_29_v1": set(cwd_diff) == set(HISTORICAL_V1_CWD_DIFF_SERVICES),
            "command_or_env_mismatches": [],
        }

    marker = _read_json_ro(tasks_dir / ".materialized.json")
    server_plans: dict[str, dict] = {}
    cwd_diff: dict[str, list[str]] = {}
    cmd_env_mismatches: list[dict] = []
    inspected = 0
    for tid in all_heavy:
        pfile = tasks_dir / tid / "verifier/plan.json"
        pdata = _read_json_ro(pfile)
        if not isinstance(pdata, dict) or not isinstance(pdata.get("services"), list):
            continue
        inspected += 1
        server_plans[tid] = pdata
        s_svcs = pdata["services"]
        v2_svcs = v2_plans[tid]
        if [x.get("name") for x in s_svcs] != [x.get("name") for x in v2_svcs]:
            cmd_env_mismatches.append({"task": tid, "issue": "service_order_or_names"})
        v2_by_name = {x.get("name"): x for x in v2_svcs}
        for s_item in s_svcs:
            sname = str(s_item.get("name") or "")
            if s_item.get("workdir") != "/rundir":
                cwd_diff.setdefault(tid, []).append(sname)
            v2_item = v2_by_name.get(sname)
            if v2_item is None or s_item.get("argv") != v2_item.get("argv") or s_item.get("environment") != v2_item.get("environment"):
                cmd_env_mismatches.append({"task": tid, "service": sname, "issue": "argv_or_env"})

    server_already_v2 = (inspected == len(all_heavy) and len(cwd_diff) == 0)
    eff_cwd_diff = (
        {k: list(v) for k, v in HISTORICAL_V1_CWD_DIFF_SERVICES.items() if k in server_plans}
        if server_already_v2
        else cwd_diff
    )
    return {
        "cvdp_data_available": True,
        "tasks_root": str(tasks_dir),
        "plan_source": "server_materialized_plan_json",
        "server_already_v2": server_already_v2,
        "repro_v1_plan_mode": (
            "reconstructed_historical_v1_from_upgraded_v2_disk"
            if server_already_v2
            else "exact_server_disk_plan_json"
        ),
        "materialized_marker": marker,
        "tasks_inspected": inspected,
        "server_plans": server_plans,
        "server_raw_cwd_diff_services": cwd_diff,
        "cwd_diff_services": eff_cwd_diff,
        "cwd_diff_practice_tasks": sorted(set(practice_ids) & set(eff_cwd_diff)),
        "cwd_diff_exam_tasks": sorted(set(exam_ids) & set(eff_cwd_diff)),
        "matches_historical_29_v1": (
            set(cwd_diff) == set(HISTORICAL_V1_CWD_DIFF_SERVICES) if inspected == len(all_heavy) else None
        ),
        "command_or_env_mismatches": cmd_env_mismatches,
    }


def resolve_submission_code_ro(product: Path | None) -> tuple[Path | None, bool]:
    """Read-only resolver matching SCORE_PY's resolve_submission_code contract."""
    if product is None or not product.exists() or product.is_symlink():
        return None, True
    for cand in (product / "submission/code", product / "code"):
        if cand.is_symlink():
            return None, True
        if cand.is_dir():
            has_files = any(p.is_file() for p in cand.rglob("*") if not p.is_symlink())
            return (cand if has_files else None), not has_files
    if product.is_dir():
        direct_files = [
            p for p in product.iterdir()
            if p.name not in ("meta.json", "hb", "logs", "submission") and not p.is_symlink()
        ]
        if direct_files:
            return product, False
    return None, True


def _resolve_cell_state_dir(
    exp_root: Path,
    state_root: Path | None,
    pair_key: str,
    arm: str,
    slug: str,
    role: str,
    manifest_path_str: str | None,
) -> Path | None:
    cands: list[Path] = []
    if state_root is not None:
        cands.append(state_root / slug / role)
    if manifest_path_str:
        cands.append(Path(manifest_path_str))
    cands.append(exp_root / "transfer" / pair_key / arm / role)
    for cand in cands:
        if cand.is_dir():
            return cand
    return None


def _read_site_config_ro(exp_root: Path, cell: dict, slug: str, role: str) -> dict:
    key_map = {
        "exam-state": "exam_dir",
        "practice-eval-state": "practice_eval_dir",
        "dev-state": "scenario",
    }
    scen_map = {
        "exam-state": "exam-scenario",
        "practice-eval-state": "practice-eval-scenario",
        "dev-state": "dev-scenario",
    }
    cands: list[Path] = []
    mkey = key_map.get(role)
    if mkey and cell.get(mkey):
        cands.append(Path(cell[mkey]) / "site.json")
    if role in scen_map:
        cands.append(exp_root / "runs" / slug / scen_map[role] / "site.json")
    raw = {}
    for c in cands:
        obj = _read_json_ro(c)
        if isinstance(obj, dict):
            raw = obj
            break
    return {
        "sim_image": str(raw.get("sim_image") or DEFAULT_SIM_IMAGE),
        "verify_cpus": str(raw.get("verify_cpus") or DEFAULT_VERIFY_CPUS),
        "verify_memory": str(raw.get("verify_memory") or DEFAULT_VERIFY_MEMORY),
        "score_seconds": int(raw.get("score_seconds") or DEFAULT_SCORE_SECONDS),
    }


def _load_state_events_and_digest(state_dir: Path) -> tuple[dict[str, list[dict]], dict[str, dict]]:
    events: dict[str, list[dict]] = defaultdict(list)
    ledger_p = state_dir / "ledger/ledger.jsonl"
    if not ledger_p.is_file():
        ledger_p = state_dir / "ledger_events.jsonl"
    if ledger_p.is_file():
        for line in ledger_p.read_text("utf-8", errors="replace").splitlines():
            s = line.strip()
            if not s:
                continue
            try:
                ev = json.loads(s)
            except ValueError:
                continue
            kind = str(ev.get("kind") or "")
            data = ev.get("data") or {}
            if isinstance(data, str):
                try:
                    data = json.loads(data)
                except ValueError:
                    data = {}
            if isinstance(data, dict):
                events[kind].append(data)
    digest: dict[str, dict] = {}
    dig_p = state_dir / "runs_digest.jsonl"
    if dig_p.is_file():
        for line in dig_p.read_text("utf-8", errors="replace").splitlines():
            s = line.strip()
            if not s:
                continue
            try:
                row = json.loads(s)
                if isinstance(row, dict) and isinstance(row.get("r"), str):
                    digest[row["r"]] = row
            except ValueError:
                continue
    return events, digest


def inspect_stage2_workspace(
    exp_root: Path,
    state_root: Path | None,
    cvdp_data_root: Path | None,
    repo_root: Path = REPO_ROOT,
) -> dict:
    tf_path = exp_root / "TRANSFER_PREFLIGHT.json"
    if not tf_path.is_file():
        raise FileNotFoundError(f"Missing TRANSFER_PREFLIGHT.json in {exp_root}")
    tm = json.loads(tf_path.read_text("utf-8"))
    eff_cvdp = cvdp_data_root
    if eff_cvdp is None and tm.get("cvdp_data_root"):
        cand_cvdp = Path(tm["cvdp_data_root"])
        if cand_cvdp.is_dir():
            eff_cvdp = cand_cvdp

    practice_ids, exam_ids, v2_plans = load_heavy_split_and_v2_plans(repo_root)
    plan_info = inspect_server_plans(eff_cvdp, practice_ids, exam_ids, v2_plans)
    cwd_diff_map = plan_info["cwd_diff_services"]
    repeats = int(tm.get("exam_repeats", 3))

    items: list[dict] = []
    seen_item_ids: set[str] = set()
    suspicious_count_runs: list[dict] = []
    timeout_runs: list[dict] = []
    missing_states: list[str] = []
    artifact_counts: Counter[str] = Counter()

    pairs_dict = tm.get("pairs") or {}
    for pair_key in sorted(pairs_dict.keys()):
        for arm in ("control", "treatment"):
            cell = (pairs_dict.get(pair_key) or {}).get(arm)
            if not isinstance(cell, dict):
                continue
            cell_label = f"{pair_key}/{arm}"
            slug = str(cell.get("slug") or f"transfer-{pair_key}-{arm}")
            role_specs = [
                ("exam-state", cell.get("exam_state")),
                ("practice-eval-state", cell.get("practice_eval_state")),
                ("dev-state", cell.get("state")),
            ]
            for role, mpath in role_specs:
                sdir = _resolve_cell_state_dir(exp_root, state_root, pair_key, arm, slug, role, mpath)
                if sdir is None:
                    missing_states.append(f"{cell_label}/{role}")
                    continue
                site_cfg = _read_site_config_ro(exp_root, cell, slug, role)
                events, digest = _load_state_events_and_digest(sdir)
                b_by_run_task = {
                    (str(b.get("run")), str(b.get("task"))): b
                    for b in events.get("baseline_run", [])
                    if b.get("run") and b.get("task")
                }

                for rf in events.get("run_finished", []):
                    if str(rf.get("area") or "dev") != "dev":
                        continue
                    rid = str(rf.get("run") or "")
                    task = str(rf.get("task") or "")
                    if not rid or not task:
                        continue
                    b_ev = b_by_run_task.get((rid, task)) or {}
                    d_ev = digest.get(rid) or {}
                    rdir = sdir / "dev/runs" / rid
                    sub_dir, missing_sub = resolve_submission_code_ro(rdir / "out" if rdir.is_dir() else None)
                    m_obj = _read_json_ro(rdir / "score/verify/metrics.json") if rdir.is_dir() else None
                    slog_p = (rdir / "score/verify/summary.log") if rdir.is_dir() else None
                    has_slog = bool(slog_p and slog_p.is_file())
                    slog_txt = slog_p.read_text("utf-8", errors="replace") if has_slog else ""
                    log_diag = extract_diagnostic_log_lines(slog_txt) if has_slog else None

                    inv = rf.get("invalid") if isinstance(rf.get("invalid"), dict) else {}
                    verdict = str(inv.get("verdict") or b_ev.get("invalid") or d_ev.get("ok") or "unknown")
                    sc_raw = rf.get("score") if rf.get("score") is not None else d_ev.get("sc")
                    orig_score = float(sc_raw) if isinstance(sc_raw, (int, float)) else 0.0
                    pt = (m_obj or {}).get("passed_tests", d_ev.get("pt"))
                    tt = (m_obj or {}).get("total_tests", d_ev.get("tt"))
                    comp = (m_obj or {}).get("compile_ok", d_ev.get("comp"))
                    fkind = str((m_obj or {}).get("failure_kind") or d_ev.get("fk") or "")
                    count_anom = bool(
                        verdict == "valid" and orig_score == 1.0
                        and isinstance(pt, int) and isinstance(tt, int) and pt < tt
                    )
                    is_timeout = (fkind == "verifier_timeout")
                    is_cwd = task in cwd_diff_map

                    artifact_counts["runs_total"] += 1
                    artifact_counts["run_dirs_on_disk"] += int(rdir.is_dir())
                    artifact_counts["run_submissions_available"] += int(sub_dir is not None and not missing_sub)
                    artifact_counts["run_metrics_available"] += int(m_obj is not None)
                    artifact_counts["run_summary_logs_available"] += int(has_slog)

                    item_id = f"{cell_label}|{role}|run|{rid}"
                    if item_id in seen_item_ids:
                        raise RuntimeError(f"Duplicate item_id detected in ledger: {item_id}")
                    seen_item_ids.add(item_id)
                    item = {
                        "item_id": item_id,
                        "cell": cell_label, "pair": pair_key, "arm": arm, "slug": slug,
                        "state": role, "kind": "run", "id": rid, "task": task,
                        "repeat": int(b_ev["repeat"]) if b_ev.get("repeat") is not None else d_ev.get("rep"),
                        "attempt": int(b_ev["attempt"]) if b_ev.get("attempt") is not None else None,
                        "in_baseline_slots": bool(b_ev),
                        "verdict": verdict, "original_score": orig_score,
                        "passed_tests": pt, "total_tests": tt, "compile_ok": comp, "failure_kind": fkind,
                        "cwd_diff": is_cwd, "cwd_services": cwd_diff_map.get(task, []),
                        "count_anomaly": count_anom, "verifier_timeout": is_timeout,
                        "record_dir_exists": rdir.is_dir(),
                        "submission_dir": str(sub_dir) if sub_dir else None,
                        "missing_submission": missing_sub,
                        "summary_log_available": has_slog,
                        "original_log_diag": log_diag,
                        "prediction": rf.get("prediction"),
                        "site": site_cfg,
                    }
                    items.append(item)
                    if count_anom:
                        suspicious_count_runs.append({
                            **{k: item[k] for k in (
                                "item_id", "cell", "state", "id", "task", "repeat", "attempt",
                                "verdict", "original_score", "passed_tests", "total_tests",
                                "failure_kind", "summary_log_available",
                            )},
                            "original_log_diag": log_diag,
                            "full_summary_log": redact_log(slog_txt, max_chars=24000) if has_slog else None,
                        })
                    if is_timeout:
                        timeout_runs.append({
                            **{k: item[k] for k in (
                                "item_id", "cell", "state", "id", "task", "repeat", "attempt",
                                "verdict", "original_score", "failure_kind", "summary_log_available",
                            )},
                            "original_log_diag": log_diag,
                        })

                if role == "dev-state":
                    for sf in events.get("score_finished", []):
                        if str(sf.get("area") or "dev") != "dev":
                            continue
                        sid = str(sf.get("score") or "")
                        task = str(sf.get("task") or "")
                        if not sid or not task:
                            continue
                        s_entry = sdir / "dev/scores" / sid
                        prod_dir = s_entry / "product"
                        if not prod_dir.exists() and sf.get("source"):
                            cand_src = Path(str(sf["source"]))
                            if cand_src.is_dir():
                                prod_dir = cand_src
                        sub_dir, missing_sub = resolve_submission_code_ro(prod_dir if prod_dir.exists() else None)
                        m_obj = _read_json_ro(s_entry / "score/verify/metrics.json") if s_entry.is_dir() else None
                        slog_p = (s_entry / "score/verify/summary.log") if s_entry.is_dir() else None
                        has_slog = bool(slog_p and slog_p.is_file())
                        slog_txt = slog_p.read_text("utf-8", errors="replace") if has_slog else ""
                        log_diag = extract_diagnostic_log_lines(slog_txt) if has_slog else None
                        sv_raw = sf.get("score_value")
                        orig_score = float(sv_raw) if isinstance(sv_raw, (int, float)) else 0.0
                        artifact_counts["dev_scores_total"] += 1
                        artifact_counts["dev_score_dirs_on_disk"] += int(s_entry.is_dir())
                        artifact_counts["dev_score_submissions_available"] += int(sub_dir is not None and not missing_sub)
                        artifact_counts["dev_score_summary_logs_available"] += int(has_slog)
                        s_item_id = f"{cell_label}|dev-state|score|{sid}"
                        if s_item_id in seen_item_ids:
                            raise RuntimeError(f"Duplicate item_id detected in ledger: {s_item_id}")
                        seen_item_ids.add(s_item_id)
                        items.append({
                            "item_id": s_item_id,
                            "cell": cell_label, "pair": pair_key, "arm": arm, "slug": slug,
                            "state": "dev-state", "kind": "score", "id": sid, "task": task,
                            "repeat": None, "attempt": None, "in_baseline_slots": False,
                            "verdict": "probe", "original_score": orig_score,
                            "passed_tests": (m_obj or {}).get("passed_tests"),
                            "total_tests": (m_obj or {}).get("total_tests"),
                            "compile_ok": (m_obj or {}).get("compile_ok"),
                            "failure_kind": str((m_obj or {}).get("failure_kind") or ""),
                            "cwd_diff": task in cwd_diff_map,
                            "cwd_services": cwd_diff_map.get(task, []),
                            "count_anomaly": False,
                            "verifier_timeout": (m_obj or {}).get("failure_kind") == "verifier_timeout",
                            "record_dir_exists": s_entry.is_dir(),
                            "submission_dir": str(sub_dir) if sub_dir else None,
                            "missing_submission": missing_sub,
                            "summary_log_available": has_slog,
                            "original_log_diag": log_diag,
                            "prediction": sf.get("prediction"),
                            "site": site_cfg,
                        })

    return {
        "exp_root": str(exp_root),
        "state_root": str(state_root) if state_root else None,
        "cvdp_data_root": str(eff_cvdp) if eff_cvdp else None,
        "taskset": HEAVY_TASKSET,
        "exam_repeats": repeats,
        "practice_ids": practice_ids,
        "exam_ids": exam_ids,
        "v2_plans": v2_plans,
        "plan_inspection": plan_info,
        "missing_states": missing_states,
        "artifact_counts": dict(artifact_counts),
        "suspicious_count_runs": suspicious_count_runs,
        "timeout_runs": timeout_runs,
        "items": items,
    }


def copy_regular_tree_ro(src: Path, dst: Path) -> None:
    """Copy regular files/dirs from `src` to `dst` without touching `src` or following symlinks."""
    if not src.exists() or src.is_symlink():
        return
    mode = src.lstat().st_mode
    if stat.S_ISDIR(mode):
        dst.mkdir(parents=True, exist_ok=True)
        for child in sorted(src.iterdir(), key=lambda p: p.name):
            copy_regular_tree_ro(child, dst / child.name)
    elif stat.S_ISREG(mode):
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(src, dst)


def clean_solver_leftovers(work_code: Path, public_code: Path | None) -> list[str]:
    """Remove solver-created build/sim clutter from `work_code` not present in `public_code`."""
    cleaned: list[str] = []
    if not work_code.is_dir():
        return cleaned

    def _in_public(rel: Path) -> bool:
        return bool(public_code is not None and (public_code / rel).exists())

    rundir_p = work_code / "rundir"
    if rundir_p.is_symlink():
        rundir_p.unlink(missing_ok=True)
        cleaned.append("rundir")
    elif rundir_p.is_dir():
        for child in sorted(rundir_p.iterdir(), key=lambda p: p.name):
            rel = child.relative_to(work_code)
            if not _in_public(rel):
                if child.is_dir() and not child.is_symlink():
                    shutil.rmtree(child)
                else:
                    child.unlink(missing_ok=True)
                cleaned.append(rel.as_posix())
    rundir_p.mkdir(parents=True, exist_ok=True)
    if public_code is not None and (public_code / "rundir").is_dir():
        copy_regular_tree_ro(public_code / "rundir", rundir_p)

    artifact_dir_names = {"sim_build", "obj_dir", "__pycache__", ".pytest_cache"}
    artifact_file_names = {"a.out", "results.xml", "dump.vcd"}
    artifact_exts = {".vcd", ".fst", ".vvp"}

    for cur_root, dirs, files in os.walk(work_code, topdown=True, followlinks=False):
        cur_p = Path(cur_root)
        if cur_p == rundir_p or rundir_p in cur_p.parents:
            dirs[:] = []
            continue
        for dname in list(dirs):
            dp = cur_p / dname
            rel = dp.relative_to(work_code)
            if dname in artifact_dir_names and not _in_public(rel):
                if dp.is_symlink():
                    dp.unlink(missing_ok=True)
                else:
                    shutil.rmtree(dp)
                dirs.remove(dname)
                cleaned.append(rel.as_posix())
        for fname in files:
            fp = cur_p / fname
            rel = fp.relative_to(work_code)
            if (fname in artifact_file_names or fp.suffix.lower() in artifact_exts) and not _in_public(rel):
                fp.unlink(missing_ok=True)
                cleaned.append(rel.as_posix())
    return sorted(set(cleaned))


def _cleanup_temp_dir(tmp_dir: Path, sim_image: str, subprocess_runner=subprocess.run) -> None:
    if not tmp_dir.exists():
        return
    try:
        shutil.rmtree(tmp_dir)
        return
    except OSError:
        pass
    for root, dirs, files in os.walk(tmp_dir, topdown=True, followlinks=False):
        rp = Path(root)
        for d in dirs:
            dp = rp / d
            if not dp.is_symlink():
                try:
                    os.chmod(dp, 0o700)
                except OSError:
                    pass
        for f in files:
            fp = rp / f
            if not fp.is_symlink():
                try:
                    os.chmod(fp, 0o600)
                except OSError:
                    pass
    try:
        shutil.rmtree(tmp_dir)
        return
    except OSError:
        pass
    try:
        subprocess_runner(
            ["docker", "run", "--rm", "--network", "none", "--entrypoint", "sh",
             "--mount", f"type=bind,src={tmp_dir.resolve()},dst=/x", sim_image, "-c",
             f"chown -R {os.getuid()}:{os.getgid()} /x; chmod -R u+rwX /x"],
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL, timeout=90, env=host_env(), check=False,
        )
    except (OSError, subprocess.TimeoutExpired):
        pass
    shutil.rmtree(tmp_dir, ignore_errors=True)


def run_single_verifier_mode(
    *,
    mode_name: str,
    task_id: str,
    sub_code: Path,
    task_root_ro: Path,
    services: list[dict],
    site_cfg: dict,
    tmp_parent: Path,
    clean_leftovers: bool = False,
    subprocess_runner=subprocess.run,
) -> dict:
    """Execute one offline (`--network none`) Docker verifier pass inside an isolated temp dir."""
    tmp_parent.mkdir(parents=True, exist_ok=True)
    tmp_dir = Path(tempfile.mkdtemp(prefix=f"rescore_{mode_name}_", dir=str(tmp_parent)))
    sim_image = str(site_cfg.get("sim_image") or DEFAULT_SIM_IMAGE)
    try:
        work_code = tmp_dir / "work/code"
        work_rundir = tmp_dir / "work/rundir"
        (work_code / "rundir").mkdir(parents=True, exist_ok=True)
        (work_rundir / "harness").mkdir(parents=True, exist_ok=True)
        copy_regular_tree_ro(sub_code, work_code)
        ver_rundir = task_root_ro / "verifier/rundir"
        if ver_rundir.is_dir():
            copy_regular_tree_ro(ver_rundir, work_rundir)
        pub_code = task_root_ro / "public/code"
        cleaned = clean_solver_leftovers(work_code, pub_code if pub_code.is_dir() else None) if clean_leftovers else []

        src_dir = (task_root_ro / "verifier/src").resolve(strict=True)
        uid_gid = f"{os.getuid()}:{os.getgid()}"
        per_timeout = max(30, int(site_cfg.get("score_seconds") or DEFAULT_SCORE_SECONDS) - 15)

        svc_passed = 0
        timed_out = False
        tool_error = False
        service_rcs: list[dict] = []
        combined_logs: list[str] = []

        for svc in services:
            cname = f"hb-cvdp-audit-{uuid4().hex[:14]}"
            wdir = str(svc["workdir"])
            home_dir = "/rundir" if wdir == "/rundir" else "/code/rundir"
            argv = [
                "docker", "run", "--rm", "--init", "--name", cname,
                "--network", "none", "--user", uid_gid,
                "--cpus", str(site_cfg.get("verify_cpus") or DEFAULT_VERIFY_CPUS),
                "--memory", str(site_cfg.get("verify_memory") or DEFAULT_VERIFY_MEMORY),
                "--label", f"hb.audit={cname}",
                "--mount", f"type=bind,src={work_code.resolve()},dst=/code",
                "--mount", f"type=bind,src={work_rundir.resolve()},dst=/rundir",
                "--mount", f"type=bind,src={src_dir},dst=/src,readonly",
                "-w", wdir,
                "-e", f"HOME={home_dir}",
                "-e", f"XDG_CACHE_HOME={home_dir}/.cache",
                "-e", "PATH=/venv/bin:/usr/local/bin:/usr/bin:/bin",
            ]
            for k, v in (svc.get("environment") or {}).items():
                argv += ["-e", f"{k}={v}"]
            argv += [sim_image, *svc["argv"]]
            try:
                res = subprocess_runner(
                    argv, stdin=subprocess.DEVNULL, capture_output=True,
                    text=True, errors="replace", timeout=per_timeout, env=host_env(),
                )
                rc = int(res.returncode)
                out_txt = (res.stdout or "") + "\n" + (res.stderr or "")
                if rc in (125, 126, 127):
                    tool_error = True
            except subprocess.TimeoutExpired as exc:
                subprocess_runner(
                    ["docker", "rm", "-f", cname],
                    stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env=host_env(),
                )
                rc = 124
                timed_out = True
                raw_out = exc.stdout.decode("utf-8", "replace") if isinstance(exc.stdout, bytes) else (exc.stdout or "")
                out_txt = f"{raw_out}\nTIMEOUT after {per_timeout}s\n"
            except BaseException:
                try:
                    subprocess_runner(
                        ["docker", "rm", "-f", cname],
                        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env=host_env(),
                    )
                except OSError:
                    pass
                raise
            service_rcs.append({"service": svc["name"], "workdir": wdir, "rc": rc})
            combined_logs.append(f"=== service: {svc['name']} (rc={rc}) ===\n{out_txt}")
            if rc == 0:
                svc_passed += 1

        full_log = "\n".join(combined_logs)
        coco = COCOTB_SUMMARY_RE.findall(full_log)
        if coco:
            total_t = sum(int(m[0]) for m in coco)
            pass_t = sum(int(m[1]) for m in coco)
        else:
            pass_t = sum(int(x) for x in PYTEST_PASS_RE.findall(full_log))
            fail_t = sum(int(x) for x in PYTEST_FAIL_RE.findall(full_log))
            total_t = pass_t + fail_t

        all_ok = (svc_passed == len(services)) and len(services) > 0 and not timed_out and not tool_error
        compile_failed = bool(COMPILE_ERR_RE.search(full_log)) and total_t == 0 and not all_ok
        if all_ok:
            fkind = "none"
            if total_t == 0:
                total_t = pass_t = len(services)
        elif timed_out:
            fkind = "verifier_timeout"
        elif tool_error:
            fkind = "tool_error"
        elif compile_failed:
            fkind = "compile_error"
        else:
            fkind = "assertion_or_sim_failure"

        banner = detect_log_failure_banner(full_log)
        score = 1.0 if all_ok else 0.0
        strict_score = 1.0 if (all_ok and banner is None) else 0.0
        return {
            "mode": mode_name,
            "score": score,
            "strict_functional_score": strict_score,
            "log_failure_banner": banner,
            "compile_ok": 0 if compile_failed else 1,
            "passed_tests": pass_t,
            "total_tests": total_t,
            "services_passed": svc_passed,
            "services_total": len(services),
            "service_rcs": service_rcs,
            "failure_kind": fkind,
            "tool_error": tool_error,
            "timed_out": timed_out,
            "cleaned_artifacts": cleaned,
            "log_tail": redact_log(full_log, max_chars=2400),
        }
    finally:
        _cleanup_temp_dir(tmp_dir, sim_image, subprocess_runner=subprocess_runner)


def select_rescore_candidates(
    inventory: dict,
    *,
    all_exam: bool = False,
    all_practice: bool = False,
) -> list[dict]:
    cwd_exam = set(inventory["plan_inspection"]["cwd_diff_exam_tasks"])
    cwd_prac = set(inventory["plan_inspection"]["cwd_diff_practice_tasks"])
    selected: list[dict] = []
    for item in inventory["items"]:
        role = item["state"]
        task = item["task"]
        reasons: list[str] = []
        if role == "exam-state":
            if task in cwd_exam:
                reasons.append("cwd")
            if item.get("count_anomaly"):
                reasons.append("counts")
            if item.get("verifier_timeout"):
                reasons.append("timeout")
            if all_exam and not reasons:
                reasons.append("all_exam")
        elif role in ("practice-eval-state", "dev-state"):
            if task in cwd_prac:
                reasons.append("cwd_practice")
            if item.get("count_anomaly"):
                reasons.append("counts")
            if item.get("verifier_timeout") and all_practice:
                reasons.append("timeout")
            if all_practice and not reasons:
                reasons.append("all_practice")
        if reasons:
            cand = dict(item)
            cand["rescore_reasons"] = reasons
            selected.append(cand)
    return selected


def rescore_one_item(
    item: dict,
    *,
    tasks_root_ro: Path,
    server_plans: dict[str, dict],
    v2_plans: dict[str, list[dict]],
    tmp_parent: Path,
    server_already_v2: bool = False,
    subprocess_runner=subprocess.run,
) -> dict:
    task = item["task"]
    troot = tasks_root_ro / task
    if not (troot / "verifier/src").is_dir():
        raise FileNotFoundError(f"Missing materialized verifier directory for {task} under {tasks_root_ro}")
    if not item.get("record_dir_exists"):
        raise FileNotFoundError(
            f"Run/probe directory not present on disk for {item['item_id']}; "
            f"use --dry-run / --phase inspect on compact archive bundles."
        )

    orig_sc = float(item["original_score"])
    if item.get("missing_submission") or not item.get("submission_dir"):
        zero_mode = lambda mname: {
            "mode": mname, "score": 0.0, "strict_functional_score": 0.0,
            "log_failure_banner": None, "compile_ok": 0, "passed_tests": 0,
            "total_tests": 0, "services_passed": 0, "services_total": 0,
            "service_rcs": [], "failure_kind": "missing_submission",
            "tool_error": False, "timed_out": False, "cleaned_artifacts": [], "log_tail": "",
        }
        return {
            "item_id": item["item_id"],
            "cell": item["cell"], "pair": item["pair"], "arm": item["arm"],
            "state": item["state"], "kind": item["kind"], "id": item["id"], "task": task,
            "repeat": item["repeat"], "attempt": item["attempt"], "verdict": item["verdict"],
            "rescore_reasons": item.get("rescore_reasons", []),
            "missing_submission": True,
            "original_score": orig_sc,
            "repro_v1_score": 0.0,
            "official_v2_score": 0.0,
            "clean_v2_score": 0.0,
            "strict_functional_v2_score": 0.0,
            "repro_v1_matches_original": (orig_sc == 0.0),
            "mode_repro_v1": zero_mode("mode_repro_v1"),
            "mode_official_v2": zero_mode("mode_official_v2"),
            "mode_clean_v2": zero_mode("mode_clean_v2"),
        }

    sub_code = Path(item["submission_dir"])
    v2_svcs = v2_plans[task]
    s_plan = server_plans.get(task)
    base_svcs = list(s_plan["services"]) if isinstance(s_plan, dict) and s_plan.get("services") else v2_svcs
    if server_already_v2:
        hist_bad = set(HISTORICAL_V1_CWD_DIFF_SERVICES.get(task, ()))
        server_svcs = [
            dict(svc, workdir=("/code/rundir" if svc.get("name") in hist_bad else "/rundir"))
            for svc in base_svcs
        ]
    else:
        server_svcs = base_svcs
    site_cfg = item["site"]

    m_repro = run_single_verifier_mode(
        mode_name="mode_repro_v1", task_id=task, sub_code=sub_code,
        task_root_ro=troot, services=server_svcs, site_cfg=site_cfg,
        tmp_parent=tmp_parent, clean_leftovers=False, subprocess_runner=subprocess_runner,
    )
    m_off = run_single_verifier_mode(
        mode_name="mode_official_v2", task_id=task, sub_code=sub_code,
        task_root_ro=troot, services=v2_svcs, site_cfg=site_cfg,
        tmp_parent=tmp_parent, clean_leftovers=False, subprocess_runner=subprocess_runner,
    )
    m_clean = run_single_verifier_mode(
        mode_name="mode_clean_v2", task_id=task, sub_code=sub_code,
        task_root_ro=troot, services=v2_svcs, site_cfg=site_cfg,
        tmp_parent=tmp_parent, clean_leftovers=True, subprocess_runner=subprocess_runner,
    )
    return {
        "item_id": item["item_id"],
        "cell": item["cell"], "pair": item["pair"], "arm": item["arm"],
        "state": item["state"], "kind": item["kind"], "id": item["id"], "task": task,
        "repeat": item["repeat"], "attempt": item["attempt"], "verdict": item["verdict"],
        "rescore_reasons": item.get("rescore_reasons", []),
        "missing_submission": False,
        "original_score": orig_sc,
        "repro_v1_score": m_repro["score"],
        "official_v2_score": m_off["score"],
        "clean_v2_score": m_clean["score"],
        "strict_functional_v2_score": m_clean["strict_functional_score"],
        "repro_v1_matches_original": (m_repro["score"] == orig_sc),
        "mode_repro_v1": m_repro,
        "mode_official_v2": m_off,
        "mode_clean_v2": m_clean,
    }


def load_rescore_results_jsonl(jsonl_path: Path) -> dict[str, dict]:
    done: dict[str, dict] = {}
    if not jsonl_path.is_file():
        return done
    for line in jsonl_path.read_text("utf-8", errors="replace").splitlines():
        s = line.strip()
        if not s:
            continue
        try:
            row = json.loads(s)
            if isinstance(row, dict) and isinstance(row.get("item_id"), str):
                done[row["item_id"]] = row
        except ValueError:
            continue
    return done


def execute_rescore_phase(
    inventory: dict,
    audit_out: Path,
    *,
    jobs: int = 8,
    all_exam: bool = False,
    all_practice: bool = False,
    force_rescore: bool = False,
    subprocess_runner=subprocess.run,
) -> dict[str, dict]:
    plan_info = inventory["plan_inspection"]
    if not plan_info.get("cvdp_data_available") or not plan_info.get("tasks_root"):
        raise FileNotFoundError(
            "Cannot run Docker rescore without --cvdp-data-root (tasks/cvdp-heavy-oss not found). "
            "Pass --cvdp-data-root or use --dry-run / --phase inspect."
        )
    tasks_root_ro = Path(plan_info["tasks_root"])
    server_plans = plan_info["server_plans"]
    server_already_v2 = bool(plan_info.get("server_already_v2"))
    v2_plans = inventory["v2_plans"]

    results_path = audit_out / "rescore_results.jsonl"
    audit_out.mkdir(parents=True, exist_ok=True)
    if force_rescore and results_path.is_file():
        results_path.unlink()
    completed = load_rescore_results_jsonl(results_path)

    candidates = select_rescore_candidates(inventory, all_exam=all_exam, all_practice=all_practice)
    pending = [c for c in candidates if c["item_id"] not in completed]
    tmp_parent = audit_out / "tmp"
    tmp_parent.mkdir(parents=True, exist_ok=True)
    write_lock = threading.Lock()

    try:
        if pending:
            with results_path.open("a", encoding="utf-8") as out_f:
                with ThreadPoolExecutor(max_workers=max(1, int(jobs))) as pool:
                    fut_map = {
                        pool.submit(
                            rescore_one_item, item,
                            tasks_root_ro=tasks_root_ro, server_plans=server_plans,
                            v2_plans=v2_plans, tmp_parent=tmp_parent,
                            server_already_v2=server_already_v2,
                            subprocess_runner=subprocess_runner,
                        ): item["item_id"]
                        for item in pending
                    }
                    for idx, fut in enumerate(as_completed(fut_map), 1):
                        rec = fut.result()
                        line = json.dumps(rec, ensure_ascii=False, separators=(",", ":")) + "\n"
                        with write_lock:
                            out_f.write(line)
                            out_f.flush()
                            os.fsync(out_f.fileno())
                            completed[rec["item_id"]] = rec
                        if idx % 25 == 0 or idx == len(pending):
                            print(f"  [rescore] {idx}/{len(pending)} newly scored (total={len(completed)})", flush=True)
    finally:
        shutil.rmtree(tmp_parent, ignore_errors=True)
    return completed


SCORING_MODES = (
    "original",
    "repro_v1",
    "official_v2",
    "clean_v2",
    "strict_functional_v2",
)


def _item_scores_by_mode(item: dict, res: dict | None) -> dict[str, float]:
    orig = float(item["original_score"])
    if res is not None:
        return {
            "original": orig,
            "repro_v1": float(res["repro_v1_score"]),
            "official_v2": float(res["official_v2_score"]),
            "clean_v2": float(res["clean_v2_score"]),
            "strict_functional_v2": float(res["strict_functional_v2_score"]),
        }
    orig_banner = (item.get("original_log_diag") or {}).get("log_failure_banner")
    strict_fallback = 0.0 if (orig_banner is not None or item.get("count_anomaly")) else orig
    return {
        "original": orig,
        "repro_v1": orig,
        "official_v2": orig,
        "clean_v2": orig,
        "strict_functional_v2": strict_fallback,
    }


def _compute_arm_slot_metrics(
    arm_items: list[dict],
    task_subset: list[str],
    repeats: int,
    rescored: dict[str, dict],
    mode: str,
    *,
    state_available: bool,
) -> dict:
    if not state_available or not task_subset:
        return {
            "available": False, "pass_slots": 0, "valid_slots": 0,
            "scheduled_slots": len(task_subset) * repeats,
            "scheduled_pct": None, "valid_pct": None, "pass_at_k_pct": None,
        }
    tset = set(task_subset)
    slot_valid_score: dict[tuple[str, int], float] = {}
    for it in arm_items:
        if it["kind"] != "run" or not it.get("in_baseline_slots") or it["task"] not in tset:
            continue
        rep = int(it["repeat"] or 1)
        if not (1 <= rep <= repeats):
            continue
        if it["verdict"] == "valid":
            sc = _item_scores_by_mode(it, rescored.get(it["item_id"]))[mode]
            slot_valid_score[(it["task"], rep)] = sc

    sched = len(task_subset) * repeats
    v_slots = len(slot_valid_score)
    p_slots = sum(1 for v in slot_valid_score.values() if v >= 0.999)
    pass_any = sum(
        1 for t in task_subset
        if any(slot_valid_score.get((t, r), 0.0) >= 0.999 for r in range(1, repeats + 1))
    )
    return {
        "available": True,
        "pass_slots": p_slots,
        "valid_slots": v_slots,
        "scheduled_slots": sched,
        "scheduled_pct": round(100.0 * p_slots / sched, 2) if sched > 0 else 0.0,
        "valid_pct": round(100.0 * p_slots / v_slots, 2) if v_slots > 0 else 0.0,
        "pass_at_k_tasks": pass_any,
        "total_tasks": len(task_subset),
        "pass_at_k_pct": round(100.0 * pass_any / len(task_subset), 2),
    }


def _build_paired_subset_table(
    inventory: dict,
    rescored: dict[str, dict],
    *,
    state_role: str,
    task_subset: list[str],
    repeats: int,
) -> dict:
    missing_set = set(inventory["missing_states"])
    by_cell: dict[str, list[dict]] = defaultdict(list)
    for it in inventory["items"]:
        if it["state"] == state_role:
            by_cell[it["cell"]].append(it)

    pairs = sorted({it["pair"] for it in inventory["items"]} or {"pair1", "pair2", "pair3"})
    out_modes: dict[str, dict] = {}
    for mode in SCORING_MODES:
        per_pair: dict[str, dict] = {}
        c_pass = t_pass = c_valid = t_valid = c_sched = t_sched = 0
        paired_sched_diffs: list[float] = []
        paired_valid_diffs: list[float] = []
        complete_pairs = 0
        for pkey in pairs:
            c_lbl, t_lbl = f"{pkey}/control", f"{pkey}/treatment"
            c_avail = f"{c_lbl}/{state_role}" not in missing_set
            t_avail = f"{t_lbl}/{state_role}" not in missing_set
            cm = _compute_arm_slot_metrics(by_cell[c_lbl], task_subset, repeats, rescored, mode, state_available=c_avail)
            tm = _compute_arm_slot_metrics(by_cell[t_lbl], task_subset, repeats, rescored, mode, state_available=t_avail)
            row: dict = {"control": cm, "treatment": tm, "paired_available": bool(cm["available"] and tm["available"])}
            if cm["available"] and tm["available"]:
                complete_pairs += 1
                d_sched = round(tm["scheduled_pct"] - cm["scheduled_pct"], 2)
                d_valid = round(tm["valid_pct"] - cm["valid_pct"], 2)
                row["delta_pass_slots"] = tm["pass_slots"] - cm["pass_slots"]
                row["delta_scheduled_pp"] = d_sched
                row["delta_valid_pp"] = d_valid
                paired_sched_diffs.append(d_sched)
                paired_valid_diffs.append(d_valid)
                c_pass += cm["pass_slots"]
                t_pass += tm["pass_slots"]
                c_valid += cm["valid_slots"]
                t_valid += tm["valid_slots"]
                c_sched += cm["scheduled_slots"]
                t_sched += tm["scheduled_slots"]
            per_pair[pkey] = row

        c_agg_sched = round(100.0 * c_pass / c_sched, 2) if c_sched > 0 else None
        t_agg_sched = round(100.0 * t_pass / t_sched, 2) if t_sched > 0 else None
        c_agg_valid = round(100.0 * c_pass / c_valid, 2) if c_valid > 0 else None
        t_agg_valid = round(100.0 * t_pass / t_valid, 2) if t_valid > 0 else None
        out_modes[mode] = {
            "pairs": per_pair,
            "aggregate_complete_pairs": {
                "complete_pairs": complete_pairs,
                "control_pass_slots": c_pass,
                "control_valid_slots": c_valid,
                "control_scheduled_slots": c_sched,
                "control_scheduled_pct": c_agg_sched,
                "control_valid_pct": c_agg_valid,
                "treatment_pass_slots": t_pass,
                "treatment_valid_slots": t_valid,
                "treatment_scheduled_slots": t_sched,
                "treatment_scheduled_pct": t_agg_sched,
                "treatment_valid_pct": t_agg_valid,
                "delta_pass_slots": t_pass - c_pass,
                "delta_scheduled_pp": round(100.0 * (t_pass - c_pass) / c_sched, 2) if c_sched > 0 else None,
                "delta_valid_pp": (
                    round(t_agg_valid - c_agg_valid, 2)
                    if (c_agg_valid is not None and t_agg_valid is not None)
                    else None
                ),
                "paired_mean_delta_valid_pp": round(statistics.mean(paired_valid_diffs), 2) if paired_valid_diffs else None,
                "paired_std_delta_valid_pp": (
                    round(statistics.stdev(paired_valid_diffs), 2) if len(paired_valid_diffs) > 1 else 0.0
                ),
            },
        }
    return {
        "state_role": state_role,
        "num_tasks": len(task_subset),
        "repeats": repeats,
        "modes": out_modes,
    }


def build_audit_report_artifacts(
    inventory: dict,
    rescored: dict[str, dict],
    audit_out: Path,
) -> dict:
    audit_out.mkdir(parents=True, exist_ok=True)
    plan_info = inventory["plan_inspection"]
    exam_ids = inventory["exam_ids"]
    practice_ids = inventory["practice_ids"]
    cwd_exam = plan_info["cwd_diff_exam_tasks"]
    same_exam = sorted(set(exam_ids) - set(cwd_exam))
    cwd_prac = plan_info["cwd_diff_practice_tasks"]
    repeats = int(inventory["exam_repeats"])

    tables = {
        "exam_all_55": _build_paired_subset_table(
            inventory, rescored, state_role="exam-state", task_subset=exam_ids, repeats=repeats,
        ),
        "exam_cwd_diff_25": _build_paired_subset_table(
            inventory, rescored, state_role="exam-state", task_subset=cwd_exam, repeats=repeats,
        ),
        "exam_same_cwd_30": _build_paired_subset_table(
            inventory, rescored, state_role="exam-state", task_subset=same_exam, repeats=repeats,
        ),
        "practice_all_20": _build_paired_subset_table(
            inventory, rescored, state_role="practice-eval-state", task_subset=practice_ids, repeats=1,
        ),
        "practice_cwd_diff_4": _build_paired_subset_table(
            inventory, rescored, state_role="practice-eval-state", task_subset=cwd_prac, repeats=1,
        ),
    }

    repro_by_state: dict[str, Counter[str]] = defaultdict(Counter)
    repro_mismatches: list[dict] = []
    flipped_runs: list[dict] = []

    item_by_id = {it["item_id"]: it for it in inventory["items"]}
    for item_id, res in sorted(rescored.items()):
        st = res["state"]
        repro_by_state[st]["rescored"] += 1
        repro_by_state["overall"]["rescored"] += 1
        if res.get("repro_v1_matches_original"):
            repro_by_state[st]["matched"] += 1
            repro_by_state["overall"]["matched"] += 1
        else:
            repro_mismatches.append({
                "item_id": item_id, "cell": res["cell"], "state": st, "kind": res["kind"],
                "id": res["id"], "task": res["task"],
                "original_score": res["original_score"], "repro_v1_score": res["repro_v1_score"],
                "repro_v1_service_rcs": res["mode_repro_v1"]["service_rcs"],
                "repro_v1_failure_kind": res["mode_repro_v1"]["failure_kind"],
            })

    for it in inventory["items"]:
        res = rescored.get(it["item_id"])
        sc_map = _item_scores_by_mode(it, res)
        orig = sc_map["original"]
        changed_modes = {
            m: f"{orig:.1f}->{sc_map[m]:.1f}"
            for m in ("repro_v1", "official_v2", "clean_v2", "strict_functional_v2")
            if sc_map[m] != orig
        }
        if changed_modes:
            m_clean = (res or {}).get("mode_clean_v2") or {}
            m_off = (res or {}).get("mode_official_v2") or {}
            orig_diag = it.get("original_log_diag") or {}
            flipped_runs.append({
                "item_id": it["item_id"],
                "cell": it["cell"], "pair": it["pair"], "arm": it["arm"],
                "state": it["state"], "kind": it["kind"], "id": it["id"], "task": it["task"],
                "repeat": it["repeat"], "attempt": it["attempt"], "verdict": it["verdict"],
                "rescored_with_docker": res is not None,
                "scores": sc_map,
                "changed_modes": changed_modes,
                "official_v2_service_rcs": m_off.get("service_rcs"),
                "clean_v2_service_rcs": m_clean.get("service_rcs") or orig_diag.get("service_rcs"),
                "clean_v2_failure_kind": m_clean.get("failure_kind") or it.get("failure_kind"),
                "log_failure_banner": m_clean.get("log_failure_banner") or orig_diag.get("log_failure_banner"),
                "cleaned_artifacts": m_clean.get("cleaned_artifacts", []),
                "log_tail": m_clean.get("log_tail") or orig_diag.get("log_tail"),
            })

    # Developer feedback impact on the 4 CWD-divergent Practice tasks inside dev-state
    dev_cwd_items = [it for it in inventory["items"] if it["state"] == "dev-state" and it["task"] in set(cwd_prac)]
    dev_changed: list[dict] = []
    dev_per_cell: dict[str, dict] = defaultdict(lambda: {"runs": 0, "scores": 0, "rescored": 0, "changed": 0})
    for it in dev_cwd_items:
        c_stat = dev_per_cell[it["cell"]]
        c_stat["runs" if it["kind"] == "run" else "scores"] += 1
        res = rescored.get(it["item_id"])
        if res is not None:
            c_stat["rescored"] += 1
        sc_map = _item_scores_by_mode(it, res)
        if any(sc_map[m] != sc_map["original"] for m in ("official_v2", "clean_v2", "strict_functional_v2")):
            c_stat["changed"] += 1
            dev_changed.append({
                "item_id": it["item_id"], "cell": it["cell"], "kind": it["kind"],
                "id": it["id"], "task": it["task"], "scores": sc_map,
                "prediction": it.get("prediction"),
            })

    suspicious_out = []
    for s_row in inventory["suspicious_count_runs"]:
        res = rescored.get(s_row["item_id"])
        enriched = dict(s_row)
        if res is not None:
            enriched["rescore_scores"] = {
                "repro_v1": res["repro_v1_score"],
                "official_v2": res["official_v2_score"],
                "clean_v2": res["clean_v2_score"],
                "strict_functional_v2": res["strict_functional_v2_score"],
            }
            enriched["clean_v2_banner"] = res["mode_clean_v2"]["log_failure_banner"]
            enriched["clean_v2_service_rcs"] = res["mode_clean_v2"]["service_rcs"]
            enriched["clean_v2_log_tail"] = res["mode_clean_v2"]["log_tail"]
        suspicious_out.append(enriched)

    repro_summary = {
        k: {
            "matched": v["matched"],
            "rescored": v["rescored"],
            "match_rate": round(v["matched"] / v["rescored"], 4) if v["rescored"] else None,
        }
        for k, v in sorted(repro_by_state.items())
    }
    summary = {
        "generated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "exp_root": inventory["exp_root"],
        "state_root": inventory["state_root"],
        "cvdp_data_root": inventory["cvdp_data_root"],
        "plan_inspection_summary": {
            k: v for k, v in plan_info.items() if k != "server_plans"
        },
        "missing_states": inventory["missing_states"],
        "artifact_counts": inventory["artifact_counts"],
        "total_items_inventoried": len(inventory["items"]),
        "total_items_rescored": len(rescored),
        "repro_v1_fidelity": {
            "by_state": repro_summary,
            "mismatches": repro_mismatches,
        },
        "tables": tables,
        "flipped_runs_count": len(flipped_runs),
        "suspicious_count_runs_count": len(suspicious_out),
        "original_timeout_runs_count": len(inventory["timeout_runs"]),
        "original_timeout_runs": inventory["timeout_runs"],
        "dev_feedback_impact_4_practice_tasks": {
            "cwd_diff_practice_tasks": cwd_prac,
            "total_dev_items": len(dev_cwd_items),
            "total_rescored": sum(v["rescored"] for v in dev_per_cell.values()),
            "any_dev_feedback_changed": len(dev_changed) > 0,
            "changed_count": len(dev_changed),
            "per_cell": dict(sorted(dev_per_cell.items())),
            "changed_items": dev_changed,
        },
    }

    (audit_out / "audit_summary.json").write_text(json.dumps(summary, indent=2) + "\n", encoding="utf-8")
    (audit_out / "flipped_runs.json").write_text(json.dumps(flipped_runs, indent=2) + "\n", encoding="utf-8")
    (audit_out / "suspicious_7_logs.json").write_text(json.dumps(suspicious_out, indent=2) + "\n", encoding="utf-8")
    inv_slim = {
        k: v for k, v in inventory.items()
        if k not in ("v2_plans", "items", "plan_inspection")
    }
    inv_slim["plan_inspection"] = summary["plan_inspection_summary"]
    (audit_out / "inspect_inventory_summary.json").write_text(json.dumps(inv_slim, indent=2) + "\n", encoding="utf-8")
    md_text = format_markdown_report(summary, flipped_runs, suspicious_out)
    (audit_out / "audit_report.md").write_text(md_text, encoding="utf-8")
    return summary


def format_markdown_report(summary: dict, flipped_runs: list[dict], suspicious_out: list[dict]) -> str:
    lines: list[str] = [
        "# CVDP Heavy Stage 2 Read-Only Rescore & Log Audit Report",
        "",
        f"- Generated: `{summary['generated_at']}`",
        f"- Plan source: `{summary['plan_inspection_summary'].get('plan_source')}` "
        f"(CWD-diff Heavy tasks: `{len(summary['plan_inspection_summary']['cwd_diff_practice_tasks'])}` practice, "
        f"`{len(summary['plan_inspection_summary']['cwd_diff_exam_tasks'])}` exam)",
        f"- Missing states handled: `{summary['missing_states']}`",
        f"- Total items inventoried: `{summary['total_items_inventoried']}` | Rescored via `--network none` Docker: `{summary['total_items_rescored']}`",
    ]
    ov = summary["repro_v1_fidelity"]["by_state"].get("overall")
    if ov:
        lines.append(
            f"- `repro_v1` exact match rate: **`{ov['matched']}/{ov['rescored']}`** "
            f"(`{100.0 * (ov['match_rate'] or 0.0):.2f}%`)"
        )
    dev_imp = summary["dev_feedback_impact_4_practice_tasks"]
    lines.append(
        f"- `dev-state` feedback on 4 CWD-diff Practice tasks: "
        f"`{dev_imp['total_dev_items']}` items (`{dev_imp['total_rescored']}` rescored), "
        f"changed = **`{dev_imp['changed_count']}`** (`any_dev_feedback_changed={dev_imp['any_dev_feedback_changed']}`)"
    )
    lines.append("")

    subset_titles = (
        ("exam_all_55", "All 55 Heavy Exam Tasks (165 slots/arm, 495 slots/condition)"),
        ("exam_cwd_diff_25", "25 CWD-Divergent Heavy Exam Tasks (75 slots/arm, 225 slots/condition)"),
        ("exam_same_cwd_30", "30 Same-CWD Heavy Exam Tasks (90 slots/arm, 270 slots/condition)"),
        ("practice_all_20", "All 20 Heavy Practice Tasks (`practice-eval-state`, complete pairs)"),
        ("practice_cwd_diff_4", "4 CWD-Divergent Heavy Practice Tasks (`practice-eval-state`, complete pairs)"),
    )
    for key, title in subset_titles:
        tbl = summary["tables"][key]
        lines.append(f"## {title}")
        lines.append("")
        lines.append("| Mode | Pair1 C / T (Δ) | Pair2 C / T (Δ) | Pair3 C / T (Δ) | Aggregate Control | Aggregate Treatment | Aggregate Δ (Sched / Valid) |")
        lines.append("|---|---:|---:|---:|---:|---:|---:|")
        for mode in SCORING_MODES:
            mdata = tbl["modes"][mode]
            p_cells: list[str] = []
            for pkey in ("pair1", "pair2", "pair3"):
                pr = mdata["pairs"].get(pkey) or {}
                cm, tm = pr.get("control") or {}, pr.get("treatment") or {}
                c_str = f"{cm['pass_slots']}/{cm['scheduled_slots']}" if cm.get("available") else "N/A"
                t_str = f"{tm['pass_slots']}/{tm['scheduled_slots']}" if tm.get("available") else "N/A"
                d_str = f"{pr['delta_pass_slots']:+d}" if pr.get("paired_available") else "N/A"
                p_cells.append(f"{c_str} vs {t_str} ({d_str})")
            agg = mdata["aggregate_complete_pairs"]
            if agg["complete_pairs"] > 0:
                ac = f"{agg['control_pass_slots']}/{agg['control_scheduled_slots']} ({agg['control_scheduled_pct']:.2f}%)"
                at = f"{agg['treatment_pass_slots']}/{agg['treatment_scheduled_slots']} ({agg['treatment_scheduled_pct']:.2f}%)"
                ad = f"{agg['delta_pass_slots']:+d} ({agg['delta_scheduled_pp']:+.2f} / {agg['delta_valid_pp']:+.2f} pp)"
            else:
                ac = at = ad = "N/A"
            lines.append(f"| `{mode}` | {p_cells[0]} | {p_cells[1]} | {p_cells[2]} | {ac} | {at} | {ad} |")
        lines.append("")

    lines.append(f"## Suspicious Count-Mismatch `score=1.0` Runs (`{len(suspicious_out)}` total)")
    lines.append("")
    for s in suspicious_out:
        orig_b = (s.get("original_log_diag") or {}).get("log_failure_banner")
        clean_b = s.get("clean_v2_banner")
        lines.append(
            f"- `{s['cell']} {s['state']} {s['id']}` (`{s['task']}`, pt=`{s['passed_tests']}`, tt=`{s['total_tests']}`): "
            f"orig_log=`{s['summary_log_available']}`, orig_banner=`{orig_b}`, clean_v2_banner=`{clean_b}`"
        )
    lines.append("")
    lines.append(f"## Flipped Runs (`{len(flipped_runs)}` total)")
    lines.append("")
    for fl in flipped_runs[:80]:
        lines.append(
            f"- `{fl['cell']} {fl['state']} {fl['kind']}:{fl['id']}` (`{fl['task']}`): "
            f"`{fl['changed_modes']}` | fk=`{fl['clean_v2_failure_kind']}` | banner=`{fl['log_failure_banner']}`"
        )
    if len(flipped_runs) > 80:
        lines.append(f"- ... ({len(flipped_runs) - 80} more in `flipped_runs.json`)")
    lines.append("")
    return "\n".join(lines)


_CHUNK_RE = re.compile(
    r"# HB-CVDP-CHUNK (\d+)/(\d+) chunk_sha256=([0-9a-f]+) archive_sha256=([0-9a-f]{64})\r?\n"
    r"(.*?)\r?\n# END-HB-CVDP-CHUNK \1/\2",
    re.DOTALL,
)


def pack_audit_chunks(
    audit_out: Path,
    *,
    max_lines: int = 220,
    line_width: int = 64,
    max_kb: float = 12.0,
) -> dict:
    if not (20 <= max_lines <= 220):
        raise ValueError("--max-lines must be between 20 and 220")
    if max_kb <= 0 or max_kb > 12.0:
        raise ValueError("--max-kb must be in (0, 12.0]")
    hard_byte_cap = int(max_kb * 1024)
    # Header + footer is ~155 bytes; reserve 220 bytes so payload + header + footer <= hard_byte_cap.
    max_payload_by_kb = max(1, (hard_byte_cap - 220) // (line_width + 1))
    payload_per_chunk = max(1, min(max_lines - 2, max_payload_by_kb))

    pack_files = (
        "audit_summary.json",
        "flipped_runs.json",
        "suspicious_7_logs.json",
        "inspect_inventory_summary.json",
        "audit_report.md",
        "rescore_results.jsonl",
    )
    tar_buf = io.BytesIO()
    packed_names: list[str] = []
    with tarfile.open(fileobj=tar_buf, mode="w") as tf:
        for fname in pack_files:
            fp = audit_out / fname
            if fp.is_file() and not fp.is_symlink():
                raw = fp.read_bytes()
                info = tarfile.TarInfo(name=fname)
                info.size = len(raw)
                info.mode = 0o644
                tf.addfile(info, io.BytesIO(raw))
                packed_names.append(fname)

    raw_tar = tar_buf.getvalue()
    xz_bytes = lzma.compress(raw_tar, format=lzma.FORMAT_XZ, preset=9 | lzma.PRESET_EXTREME)
    arc_sha = hashlib.sha256(xz_bytes).hexdigest()
    b64_str = base64.b64encode(xz_bytes).decode("ascii")
    b64_lines = [b64_str[i:i + line_width] for i in range(0, len(b64_str), line_width)]
    chunks = [b64_lines[i:i + payload_per_chunk] for i in range(0, len(b64_lines), payload_per_chunk)] or [[]]

    chunks_dir = audit_out / "export_chunks"
    chunks_dir.mkdir(parents=True, exist_ok=True)
    for old in chunks_dir.glob("part_*.txt"):
        old.unlink()

    written: list[Path] = []
    n_total = len(chunks)
    for idx, body_lines in enumerate(chunks, 1):
        body_joined = "\n".join(body_lines)
        c_sha = hashlib.sha256(body_joined.encode("ascii")).hexdigest()[:16]
        hdr = f"# HB-CVDP-CHUNK {idx:03d}/{n_total:03d} chunk_sha256={c_sha} archive_sha256={arc_sha}"
        ftr = f"# END-HB-CVDP-CHUNK {idx:03d}/{n_total:03d}"
        full_lines = [hdr, *body_lines, ftr]
        text_out = "\n".join(full_lines) + "\n"
        raw_out = text_out.encode("utf-8")
        if len(full_lines) > max_lines or len(raw_out) > hard_byte_cap:
            raise AssertionError(
                f"Chunk {idx} exceeded limits: lines={len(full_lines)}/{max_lines}, bytes={len(raw_out)}/{hard_byte_cap}"
            )
        p = chunks_dir / f"part_{idx:03d}_of_{n_total:03d}.txt"
        p.write_bytes(raw_out)
        written.append(p)

    return {
        "packed_files": packed_names,
        "raw_tar_bytes": len(raw_tar),
        "xz_bytes": len(xz_bytes),
        "archive_sha256": arc_sha,
        "num_chunks": n_total,
        "max_chunk_lines": max((len(p.read_text("utf-8").splitlines()) for p in written), default=0),
        "max_chunk_bytes": max((p.stat().st_size for p in written), default=0),
        "files": [str(p) for p in written],
    }


def unpack_audit_chunks(sources: list[Path], out_dir: Path) -> dict:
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
    expected_total: int | None = None
    expected_arc_sha: str | None = None
    for txt in raw_texts:
        for m in _CHUNK_RE.finditer(txt):
            idx, total = int(m.group(1)), int(m.group(2))
            if not (1 <= idx <= total):
                raise RuntimeError(f"Out-of-range chunk index {idx}/{total}")
            if idx in found:
                raise RuntimeError(f"Duplicate chunk index {idx:03d}/{total:03d} detected")
            c_sha, arc_sha, body = m.group(3), m.group(4), m.group(5)
            body_norm = "\n".join(ln.strip() for ln in body.splitlines() if ln.strip())
            got_c_sha = hashlib.sha256(body_norm.encode("ascii")).hexdigest()[:len(c_sha)]
            if got_c_sha != c_sha:
                raise RuntimeError(f"Chunk {idx:03d}/{total:03d} SHA-256 mismatch ({got_c_sha} != {c_sha})")
            if expected_total is None:
                expected_total, expected_arc_sha = total, arc_sha
            elif (total, arc_sha) != (expected_total, expected_arc_sha):
                raise RuntimeError("Mixed chunks from different exports detected")
            found[idx] = body_norm.replace("\n", "")

    if not expected_total:
        raise RuntimeError("No valid `# HB-CVDP-CHUNK` blocks found")
    missing = [i for i in range(1, expected_total + 1) if i not in found]
    if missing:
        raise RuntimeError(f"Missing chunk(s): {missing} (have {sorted(found)} of 1..{expected_total})")

    b64_all = "".join(found[i] for i in range(1, expected_total + 1))
    xz_bytes = base64.b64decode(b64_all)
    if hashlib.sha256(xz_bytes).hexdigest() != expected_arc_sha:
        raise RuntimeError("Archive SHA-256 mismatch after reassembly")

    raw_tar = lzma.decompress(xz_bytes, format=lzma.FORMAT_XZ)
    out_dir.mkdir(parents=True, exist_ok=True)
    out_real = out_dir.resolve()
    with tarfile.open(fileobj=io.BytesIO(raw_tar), mode="r") as tf:
        for member in tf.getmembers():
            if member.issym() or member.islnk() or not (member.isfile() or member.isdir()):
                raise RuntimeError(f"Unsafe tar member type in chunk archive: {member.name!r}")
            dest_p = (out_real / member.name).resolve()
            if dest_p != out_real and not dest_p.is_relative_to(out_real):
                raise RuntimeError(f"Path traversal in chunk archive: {member.name!r}")
        if hasattr(tarfile, "data_filter"):
            tf.extractall(out_dir, filter="data")
        else:
            tf.extractall(out_dir)
    return {
        "chunks_verified": expected_total,
        "archive_sha256": expected_arc_sha,
        "extracted_bytes": len(raw_tar),
        "out_dir": str(out_dir.resolve()),
    }


def run_audit_pipeline(
    *,
    exp_root: Path,
    audit_out: Path,
    state_root: Path | None = None,
    cvdp_data_root: Path | None = None,
    phase: str = "all",
    dry_run: bool = False,
    jobs: int = 8,
    all_exam: bool = False,
    all_practice: bool = False,
    force_rescore: bool = False,
    max_lines: int = 220,
    max_kb: float = 12.0,
    repo_root: Path = REPO_ROOT,
    subprocess_runner=subprocess.run,
) -> dict:
    exp_real = exp_root.expanduser().resolve(strict=True)
    st_real = state_root.expanduser().resolve(strict=True) if state_root else None
    cv_real = cvdp_data_root.expanduser().resolve(strict=True) if cvdp_data_root else None

    # Also protect any paths referenced inside TRANSFER_PREFLIGHT.json!
    extra_protected: list[tuple[str, Path | None]] = [
        ("exp_root", exp_real),
        ("state_root", st_real),
        ("cvdp_data_root", cv_real),
    ]
    tf_obj = _read_json_ro(exp_real / "TRANSFER_PREFLIGHT.json")
    if isinstance(tf_obj, dict):
        if tf_obj.get("cvdp_data_root"):
            extra_protected.append(("manifest_cvdp_data_root", Path(str(tf_obj["cvdp_data_root"]))))
        for pkey, arms in (tf_obj.get("pairs") or {}).items():
            if not isinstance(arms, dict):
                continue
            for arm, cell in arms.items():
                if not isinstance(cell, dict):
                    continue
                for skey in ("state", "exam_state", "practice_eval_state"):
                    if cell.get(skey):
                        sp = Path(str(cell[skey]))
                        extra_protected.append((f"manifest_{pkey}_{arm}_{skey}", sp))
                        extra_protected.append((f"manifest_{pkey}_{arm}_slug_root", sp.parent))
                        extra_protected.append((f"manifest_{pkey}_{arm}_state_root", sp.parent.parent))
                for dkey in ("scenario", "exam_dir", "practice_eval_dir"):
                    if cell.get(dkey):
                        dp = Path(str(cell[dkey]))
                        extra_protected.append((f"manifest_{pkey}_{arm}_{dkey}", dp))
                        extra_protected.append((f"manifest_{pkey}_{arm}_runs_slug", dp.parent))
    out_real = validate_readonly_boundaries(audit_out, extra_protected)

    print(f"=== [1/3] Inspecting Stage 2 Workspace & Original Logs (Read-Only: {exp_real}) ===", flush=True)
    inventory = inspect_stage2_workspace(exp_real, st_real, cv_real, repo_root=repo_root)
    p_info = inventory["plan_inspection"]
    print(
        f"  [inspect] plan_source={p_info['plan_source']} | "
        f"cwd_diff_practice={len(p_info['cwd_diff_practice_tasks'])} | "
        f"cwd_diff_exam={len(p_info['cwd_diff_exam_tasks'])} | "
        f"items={len(inventory['items'])} | suspicious_counts={len(inventory['suspicious_count_runs'])} | "
        f"timeouts={len(inventory['timeout_runs'])} | missing_states={inventory['missing_states']}",
        flush=True,
    )

    cands = select_rescore_candidates(inventory, all_exam=all_exam, all_practice=all_practice)
    by_state_cand = Counter(c["state"] for c in cands)
    print(f"  [inspect] candidate rescore scope: {len(cands)} items ({dict(by_state_cand)})", flush=True)

    results_jsonl = out_real / "rescore_results.jsonl"
    if dry_run or phase == "inspect":
        rescored = load_rescore_results_jsonl(results_jsonl)
    elif phase == "report":
        rescored = load_rescore_results_jsonl(results_jsonl)
    else:
        print(f"=== [2/3] Running Paired Zero-Token Offline Docker Rescore (--network none, jobs={jobs}) ===", flush=True)
        rescored = execute_rescore_phase(
            inventory, out_real, jobs=jobs, all_exam=all_exam,
            all_practice=all_practice, force_rescore=force_rescore,
            subprocess_runner=subprocess_runner,
        )

    print(f"=== [3/3] Generating Paired Audit Tables & Compact Chunks -> {out_real} ===", flush=True)
    summary = build_audit_report_artifacts(inventory, rescored, out_real)
    chunk_meta = pack_audit_chunks(out_real, max_lines=max_lines, max_kb=max_kb)
    (out_real / "export_chunks/manifest.json").write_text(json.dumps(chunk_meta, indent=2) + "\n", encoding="utf-8")
    summary["export_chunks"] = chunk_meta
    print((out_real / "audit_report.md").read_text("utf-8"), flush=True)
    print(
        f"=== Exported {chunk_meta['num_chunks']} Audit Chunk(s) "
        f"(max {chunk_meta['max_chunk_lines']} lines, max {chunk_meta['max_chunk_bytes']:,} bytes) "
        f"under {out_real / 'export_chunks'} ===",
        flush=True,
    )
    return summary


def build_arg_parser() -> argparse.ArgumentParser:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--exp-root", default=None, help="Stage 2 experiment root (containing TRANSFER_PREFLIGHT.json)")
    ap.add_argument("--state-root", default=None, help="Optional Stage 2 state root (e.g. $S2_STATE)")
    ap.add_argument("--cvdp-data-root", default=None, help="Optional CVDP data root (e.g. $CVDP_DATA)")
    ap.add_argument("--audit-out", default=None, help="Separate output directory outside exp/state/cvdp roots")
    ap.add_argument("--phase", choices=("all", "inspect", "rescore", "report"), default="all")
    ap.add_argument("--dry-run", action="store_true", help="Run inspect + report + chunk export without invoking Docker")
    ap.add_argument("--jobs", type=int, default=8, help="Parallel offline Docker verifier workers (default: 8)")
    ap.add_argument("--all-exam", action="store_true", help="Rescore all 990 exam slots (all 55 Heavy exam tasks)")
    ap.add_argument("--all-practice", action="store_true", help="Rescore all 20 Heavy practice tasks")
    ap.add_argument("--force-rescore", action="store_true", help="Ignore existing rescore_results.jsonl and rerun")
    ap.add_argument("--max-lines", type=int, default=220, help="Max lines per export chunk (<=220)")
    ap.add_argument("--max-kb", type=float, default=12.0, help="Max KB per export chunk (<=12.0)")
    ap.add_argument("--unpack-chunks", nargs="+", default=None, help="Decode chunk directory/files locally and exit")
    ap.add_argument("--unpack-out", default="cvdp_rescore_audit_unpacked", help="Destination directory for --unpack-chunks")
    return ap


def main(argv: list[str] | None = None) -> int:
    ap = build_arg_parser()
    args = ap.parse_args(argv)
    if args.unpack_chunks:
        res = unpack_audit_chunks([Path(p) for p in args.unpack_chunks], Path(args.unpack_out))
        print(
            f"=== Unpacked {res['chunks_verified']} Audit Chunk(s) -> {res['out_dir']} "
            f"({res['extracted_bytes']:,} bytes, sha256={res['archive_sha256']}) ==="
        )
        return 0
    if not args.exp_root or not args.audit_out:
        ap.error("--exp-root and --audit-out are required unless --unpack-chunks is used")
    run_audit_pipeline(
        exp_root=Path(args.exp_root),
        audit_out=Path(args.audit_out),
        state_root=Path(args.state_root) if args.state_root else None,
        cvdp_data_root=Path(args.cvdp_data_root) if args.cvdp_data_root else None,
        phase=args.phase,
        dry_run=bool(args.dry_run),
        jobs=int(args.jobs),
        all_exam=bool(args.all_exam),
        all_practice=bool(args.all_practice),
        force_rescore=bool(args.force_rescore),
        max_lines=int(args.max_lines),
        max_kb=float(args.max_kb),
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
