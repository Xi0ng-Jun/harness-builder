#!/usr/bin/env python3
"""Stage 1.5 frozen paired scheduler, 408-pair zero-cost simulator, and 4-run smoke gate.

Implements tools/stage15/Stage15-FINAL.md strictly using Python 3.11+ stdlib only.
"""
from __future__ import annotations

import argparse
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor
import csv
from datetime import datetime, timezone
import gzip
import hashlib
import json
import math
import os
from pathlib import Path
import pwd
import random
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
import tomllib
from urllib.parse import urlsplit
import uuid

REPO_ROOT = Path(__file__).resolve().parents[1]
STAGE15_DIR = REPO_ROOT / "tools" / "stage15"
STAGE15_FINAL_MD = STAGE15_DIR / "Stage15-FINAL.md"
STAGE15_PAIRS_CSV = STAGE15_DIR / "stage15-pairs.csv"
STAGE15_PY = STAGE15_DIR / "stage15.py"

LOCKED_BASE_COMMIT = "55192a2010647a271113f3042e53ecaca746a88f"
LOCKED_FINAL_MD_SHA256 = "6408a245437376a456fa8ecb4a85f57e3ced425a3b6e6ea79cce0baf4b127dd4"
LOCKED_SCHEDULE_SHA256 = "080e204e3775a1927907dd373a2748327441138e0eaad618790df524caecc294"
LOCKED_STAGE15_PY_SHA256 = "20553d09ec039d582cf63f97cc4e9bd3764b3c95fcf89a14a821014f710b8680"
LOCKED_SPLIT_SHA256 = "aa641b4b60fa0e5402e657f4943243135983ec14d7b93accd37a196a168cc8be"
LOCKED_DATASET_SHA256 = "2007f4311ed731a985a4ed9187479ad2cfc2462bc4013eba0d72a9f35642fdcf"
LOCKED_DATASET_JSONL = "cvdp_v1.1.0_agentic_code_generation_no_commercial.jsonl"
LOCKED_TASKSET = "cvdp-agentic-oss"

LOCKED_MODEL_ROUTE = "ExternalAPI-Physical-Design-deepseek-v4-1-flash-volcengine-public"
LOCKED_RESPONSE_MODEL = "deepseek-v4-1-flash-261017"
LOCKED_EFFORT = "max"
LOCKED_AGENT_SECONDS = 600
LOCKED_RESERVE_SECONDS = 60
LOCKED_RUN_SECONDS = 660
LOCKED_SCORE_SECONDS = 180
LOCKED_SOLVER_CPUS = "2"
LOCKED_SOLVER_MEMORY = "4g"
LOCKED_VERIFY_CPUS = "2"
LOCKED_VERIFY_MEMORY = "4g"
LOCKED_PARALLEL_RUNS = 1
LOCKED_INVALID_RERUNS = 0
LOCKED_PLAN_SCHEMA = 2

SKEW_PAUSE_SECONDS = 5.0
SKEW_STOP_SECONDS = 30.0
MAX_LATE_PAIRS_PER_POOL = 10
LAUNCH_GAP_SECONDS = 0.030

POOLS: dict[str, tuple[str, str]] = {
    "DSH": ("1a", "2a"),
    "Claude": ("1c", "3a"),
}
ARM_ORDER: tuple[str, ...] = ("1a", "2a", "1c", "3a")
ARM_SPECS: dict[str, dict[str, object]] = {
    "1a": {"slug": "1a-dsh-v0", "solver": "dsh", "prefix": "dabd6037dc1fcbe", "allow_exported_fallback": False},
    "2a": {"slug": "2a-dsh-dev-dsh", "solver": "dsh", "prefix": "cbfb1d28b10e511", "allow_exported_fallback": True},
    "1c": {"slug": "1c-claude-v0", "solver": "claude-code", "prefix": "df9e936a1456bb8", "allow_exported_fallback": False},
    "3a": {"slug": "3a-dsh-dev-claude", "solver": "claude-code", "prefix": "4bc0104fc8f2a9e", "allow_exported_fallback": True},
}

SMOKE_TASKS: tuple[str, str] = (
    "cvdp_agentic_dual_port_memory_0001",
    "cvdp_agentic_dual_port_memory_0004",
)
SMOKE_PAIR_ROWS: tuple[dict[str, str], ...] = (
    {
        "pair_id": "SMOKE-DSH-01", "round": "1", "pool": "DSH", "position": "1",
        "task": "cvdp_agentic_dual_port_memory_0001", "ip": "dual_port_memory",
        "first": "1a", "second": "2a",
    },
    {
        "pair_id": "SMOKE-Claude-01", "round": "1", "pool": "Claude", "position": "1",
        "task": "cvdp_agentic_dual_port_memory_0004", "ip": "dual_port_memory",
        "first": "1c", "second": "3a",
    },
)

HEX64_RE = re.compile(r"^[0-9a-f]{64}$")
_CRED_URL_RE = re.compile(r"(https?://)[^/@\s]+@")
_BEARER_RE = re.compile(r"(?i)\b(Bearer\s+)[A-Za-z0-9._~+/=-]+")
_HB_KEY_RE = re.compile(r"\bhb-[A-Za-z0-9_-]{16,}\b")
_SK_KEY_RE = re.compile(r"\bsk-[A-Za-z0-9_-]{12,}\b")


class Stage15Error(RuntimeError):
    """Raised when a Stage 1.5 protocol invariant or preflight/gate requirement fails."""


def utc_now_iso() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as f:
        for blk in iter(lambda: f.read(1024 * 1024), b""):
            h.update(blk)
    return h.hexdigest()


def fsync_dir(directory: Path) -> None:
    try:
        fd = os.open(str(directory), os.O_RDONLY)
        try:
            os.fsync(fd)
        finally:
            os.close(fd)
    except OSError:
        pass


def atomic_write_bytes(path: Path, data: bytes, mode: int = 0o644) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(dir=str(path.parent), prefix=f".{path.name}.tmp.")
    tmp_path = Path(tmp_name)
    try:
        try:
            os.fchmod(fd, mode)
            view = memoryview(data)
            written = 0
            while written < len(view):
                written += os.write(fd, view[written:])
            os.fsync(fd)
        finally:
            os.close(fd)
        os.replace(tmp_path, path)
        fsync_dir(path.parent)
    finally:
        tmp_path.unlink(missing_ok=True)


def atomic_write_json(path: Path, obj: object, mode: int = 0o644) -> None:
    payload = (json.dumps(obj, indent=2, sort_keys=False) + "\n").encode("utf-8")
    atomic_write_bytes(path, payload, mode=mode)


def sanitize_gateway_log_text(raw: str, extra_secrets: tuple[str, ...] = ()) -> str:
    out = _CRED_URL_RE.sub(r"\1<REDACTED>@", raw)
    out = _BEARER_RE.sub(r"\1<REDACTED>", out)
    out = _HB_KEY_RE.sub("hb-<REDACTED>", out)
    out = _SK_KEY_RE.sub("sk-<REDACTED>", out)
    for sec in extra_secrets:
        if sec and len(sec) >= 6:
            out = out.replace(sec, "<REDACTED_SECRET>")
    return out


def find_python312() -> str:
    candidates: list[str | None] = [
        shutil.which("python3.12"),
        "/usr/bin/python3.12",
        "/usr/local/bin/python3.12",
        str(Path.home() / ".pyenv/shims/python3.12"),
    ]
    for pyenv_bin in sorted(Path.home().glob(".pyenv/versions/3.12*/bin/python3.12"), reverse=True):
        candidates.append(str(pyenv_bin))
    for cand in candidates:
        if cand and Path(cand).is_file() and os.access(cand, os.X_OK):
            return str(Path(cand))
    return sys.executable


def verify_frozen_bundle_hashes(repo_root: Path = REPO_ROOT) -> dict[str, str]:
    s15_dir = repo_root / "tools" / "stage15"
    expected = {
        "Stage15-FINAL.md": (s15_dir / "Stage15-FINAL.md", LOCKED_FINAL_MD_SHA256),
        "stage15-pairs.csv": (s15_dir / "stage15-pairs.csv", LOCKED_SCHEDULE_SHA256),
        "stage15.py": (s15_dir / "stage15.py", LOCKED_STAGE15_PY_SHA256),
        "cvdp-agentic-oss.toml": (
            repo_root / "src/harness_builder/tasksets/cvdp-agentic-oss.toml",
            LOCKED_SPLIT_SHA256,
        ),
    }
    observed: dict[str, str] = {}
    for label, (fpath, want_sha) in expected.items():
        if not fpath.is_file():
            raise Stage15Error(f"Missing frozen protocol file: {fpath}")
        got_sha = sha256_file(fpath)
        if got_sha != want_sha:
            raise Stage15Error(
                f"Frozen SHA-256 mismatch for {label} ({fpath}): got {got_sha}, expected {want_sha}"
            )
        observed[label] = got_sha
    return observed


def run_stage15_py(*op_args: str, repo_root: Path = REPO_ROOT) -> subprocess.CompletedProcess[str]:
    verify_frozen_bundle_hashes(repo_root)
    py_bin = find_python312()
    script_path = repo_root / "tools/stage15/stage15.py"
    proc = subprocess.run(
        [py_bin, "-B", str(script_path), *op_args],
        cwd=str(repo_root),
        text=True,
        capture_output=True,
    )
    if proc.returncode != 0:
        detail = (proc.stderr or "") + (proc.stdout or "")
        raise Stage15Error(
            f"stage15.py {' '.join(op_args)} failed (rc={proc.returncode}): {detail.strip()}"
        )
    return proc


def load_frozen_schedule(csv_path: Path = STAGE15_PAIRS_CSV) -> list[dict[str, str]]:
    if not csv_path.is_file():
        raise Stage15Error(f"Missing frozen schedule CSV: {csv_path}")
    got_sha = sha256_file(csv_path)
    if got_sha != LOCKED_SCHEDULE_SHA256:
        raise Stage15Error(
            f"Schedule CSV SHA-256 mismatch: got {got_sha}, expected {LOCKED_SCHEDULE_SHA256}"
        )
    with csv_path.open("r", encoding="utf-8-sig", newline="") as f:
        rows = list(csv.DictReader(f))
    if len(rows) != 408:
        raise Stage15Error(f"Expected 408 pairs in {csv_path}, got {len(rows)}")
    return rows


def _norm_variants(raw_path: str | Path) -> tuple[Path, Path]:
    expanded = os.path.expanduser(str(raw_path))
    lex_abs = Path(os.path.abspath(expanded))
    resolved = lex_abs.resolve(strict=False)
    return lex_abs, resolved


def _paths_overlap(a: Path, b: Path) -> bool:
    return a == b or a.is_relative_to(b) or b.is_relative_to(a)


def default_s1_exp_root() -> Path:
    return Path.home() / "hb_cvdp_s1"


def current_username() -> str:
    env_u = (os.environ.get("USER") or "").strip()
    if env_u:
        return env_u
    return pwd.getpwuid(os.getuid()).pw_name


def default_s1_state_root() -> Path:
    return Path(f"/localdata/{current_username()}/cvdp/hb_cvdp_s1_state")


def validate_isolated_directories(
    writable_dirs: dict[str, str | Path | None],
    *,
    s1_exp_root: str | Path | None = None,
    s1_state_root: str | Path | None = None,
    repo_root: Path = REPO_ROOT,
) -> dict[str, Path]:
    s1_exp = Path(s1_exp_root) if s1_exp_root is not None else default_s1_exp_root()
    s1_state = Path(s1_state_root) if s1_state_root is not None else default_s1_state_root()
    users = {current_username()}
    try:
        users.add(pwd.getpwuid(os.getuid()).pw_name)
    except KeyError:
        pass
    protected_raw: list[tuple[str, Path]] = [
        ("repo_root", repo_root),
        ("s1_exp_root", s1_exp),
        ("s1_state_root", s1_state),
        ("$HOME/hb_cvdp_s1", Path.home() / "hb_cvdp_s1"),
        ("$HOME/hb_cvdp_s2", Path.home() / "hb_cvdp_s2"),
    ]
    for u in sorted(users):
        if u:
            protected_raw.append((f"/localdata/{u}/cvdp", Path(f"/localdata/{u}/cvdp")))

    protected_variants: list[tuple[str, Path, Path]] = [
        (label, *_norm_variants(p)) for label, p in protected_raw
    ]
    localdata_cvdp_re = re.compile(r"^/localdata/[^/]+/cvdp(?:/|$)")
    localdata_user_root_re = re.compile(r"^/localdata/[^/]+/?$")

    active_writable: dict[str, tuple[Path, Path]] = {}
    for name, val in writable_dirs.items():
        if val is None:
            continue
        lex_p, res_p = _norm_variants(val)
        for variant in (lex_p, res_p):
            if any("_FROZEN_SNAPSHOT_" in part for part in variant.parts):
                raise Stage15Error(
                    f"Refusing writable {name}={val}: overlaps protected _FROZEN_SNAPSHOT_* path"
                )
            s_var = variant.as_posix()
            if (
                localdata_cvdp_re.match(s_var)
                or localdata_user_root_re.match(s_var)
                or s_var in ("/", "/localdata")
            ):
                raise Stage15Error(
                    f"Refusing writable {name}={val}: overlaps or encloses protected /localdata/*/cvdp historical tree"
                )
        for prot_label, prot_lex, prot_res in protected_variants:
            if (
                _paths_overlap(lex_p, prot_lex)
                or _paths_overlap(res_p, prot_res)
                or _paths_overlap(lex_p, prot_res)
                or _paths_overlap(res_p, prot_lex)
            ):
                raise Stage15Error(
                    f"Refusing writable {name}={val}: overlaps read-only protected {prot_label} ({prot_lex})"
                )
        active_writable[name] = (lex_p, res_p)

    names = list(active_writable.keys())
    for i in range(len(names)):
        for j in range(i + 1, len(names)):
            n1, n2 = names[i], names[j]
            l1, r1 = active_writable[n1]
            l2, r2 = active_writable[n2]
            if (
                _paths_overlap(l1, l2)
                or _paths_overlap(r1, r2)
                or _paths_overlap(l1, r2)
                or _paths_overlap(r1, l2)
            ):
                raise Stage15Error(
                    f"Writable directories must be strictly isolated: {n1}={l1} overlaps {n2}={l2}"
                )
    return {name: pair[1] for name, pair in active_writable.items()}


def _assert_safe_clean_target(target_dir: Path, *, forbid_formal_markers: bool = True) -> None:
    if target_dir.is_symlink():
        raise Stage15Error(f"Refusing to clean symlink directory: {target_dir}")
    if not target_dir.exists():
        return
    formal_markers = {"STAGE15_PREFLIGHT.json", "PRELAUNCH_ACCEPTANCE.json", "PRELAUNCH_ACCEPTANCE.md", "FIRST.jsonl"}
    for cur_root, dirnames, filenames in os.walk(target_dir, followlinks=False):
        for entry in (*dirnames, *filenames):
            if "_FROZEN_SNAPSHOT_" in entry:
                raise Stage15Error(
                    f"Refusing to clean {target_dir}: contains protected _FROZEN_SNAPSHOT_ entry in {cur_root}/{entry}"
                )
            if forbid_formal_markers and entry in formal_markers:
                raise Stage15Error(
                    f"Refusing to clean {target_dir}: contains formal Stage 1.5 artifact {entry}"
                )


def _parse_ledger_64_hashes(ledger_file: Path, arm: str) -> list[str]:
    found: list[str] = []
    short_seen: list[str] = []
    for line_no, raw_line in enumerate(ledger_file.read_text("utf-8").splitlines(), 1):
        s = raw_line.strip()
        if not s:
            continue
        try:
            ev = json.loads(s)
        except ValueError as exc:
            raise Stage15Error(f"Malformed JSON in Stage 1 ledger {ledger_file}:{line_no}") from exc
        kind = ev.get("kind")
        data = ev.get("data") or {}
        if isinstance(data, str):
            data = json.loads(data)
        if not isinstance(data, dict):
            continue
        cand: str | None = None
        if kind == "harness_saved" and data.get("version") in (None, "v0"):
            val = data.get("hash")
            cand = val if isinstance(val, str) else None
        elif kind == "plan_accepted":
            inp = data.get("inputs")
            if isinstance(inp, dict) and isinstance(inp.get("harness"), str):
                cand = inp["harness"]
        elif kind == "run_finished":
            val = data.get("harness_hash")
            cand = val if isinstance(val, str) else None
        if cand is not None:
            if HEX64_RE.fullmatch(cand):
                found.append(cand)
            else:
                short_seen.append(cand)
    if not found and short_seen:
        raise Stage15Error(
            f"Stage 1 ledger {ledger_file} for arm {arm} only contains truncated non-64-char "
            f"hashes (e.g. {short_seen[0]!r}, len={len(short_seen[0])}); full 64-char server ledger required"
        )
    return found


def extract_stage1_harness_hash(s1_state_root: Path, arm: str) -> tuple[str, Path]:
    spec = ARM_SPECS[arm]
    slug = str(spec["slug"])
    prefix = str(spec["prefix"])
    exam_state = Path(s1_state_root) / slug / "exam-state"
    candidates = [
        exam_state / "ledger" / "ledger.jsonl",
        exam_state / "ledger_events.jsonl",
    ]
    existing = [p for p in candidates if p.is_file() and not p.is_symlink()]
    if not existing:
        raise Stage15Error(
            f"Missing Stage 1 exam ledger for arm {arm} under {exam_state} "
            f"(checked ledger/ledger.jsonl and ledger_events.jsonl)"
        )
    chosen_path: Path | None = None
    verified_hashes: set[str] = set()
    last_err: Stage15Error | None = None
    for lpath in existing:
        try:
            hashes = _parse_ledger_64_hashes(lpath, arm)
        except Stage15Error as exc:
            last_err = exc
            continue
        if not hashes:
            continue
        uniq = set(hashes)
        if len(uniq) != 1:
            raise Stage15Error(f"Conflicting 64-char harness hashes in {lpath} for arm {arm}: {sorted(uniq)}")
        h = next(iter(uniq))
        if not h.startswith(prefix):
            raise Stage15Error(
                f"Stage 1 harness hash prefix mismatch for arm {arm} in {lpath}: "
                f"got {h}, expected prefix {prefix}"
            )
        verified_hashes.add(h)
        if chosen_path is None:
            chosen_path = lpath
    if not verified_hashes or chosen_path is None:
        if last_err is not None:
            raise last_err
        raise Stage15Error(f"No 64-char harness_saved/run_finished events found for arm {arm} under {exam_state}")
    if len(verified_hashes) != 1:
        raise Stage15Error(f"Ledger mismatch across files in {exam_state} for arm {arm}: {sorted(verified_hashes)}")
    return next(iter(verified_hashes)), chosen_path


def locate_stage1_frozen_harness(s1_exp_root: Path, arm: str) -> Path:
    spec = ARM_SPECS[arm]
    slug = str(spec["slug"])
    run_dir = Path(s1_exp_root) / "runs" / slug
    primary = run_dir / "exam-scenario" / "harness"
    chosen: Path | None = None
    if primary.exists():
        chosen = primary
    elif bool(spec["allow_exported_fallback"]):
        fallback = run_dir / "exported" / "harness"
        if fallback.exists():
            chosen = fallback
    if chosen is None:
        allowed = "exam-scenario/harness (or exported/harness)" if spec["allow_exported_fallback"] else "exam-scenario/harness"
        raise Stage15Error(
            f"Missing frozen Stage 1 harness directory for arm {arm} under {run_dir}/{allowed}; "
            "refusing to generate or substitute default v0"
        )
    if chosen.is_symlink() or not chosen.is_dir():
        raise Stage15Error(f"Frozen harness path for arm {arm} must be a real directory, not symlink: {chosen}")
    start_file = chosen / "start"
    if not start_file.is_file() or start_file.is_symlink():
        raise Stage15Error(f"Frozen harness for arm {arm} is missing regular file 'start': {chosen}")
    return chosen.resolve(strict=True)


def parse_yaml_service_names_stdlib(compose_text: str) -> list[str]:
    in_services = False
    svc_indent: int | None = None
    names: list[str] = []
    for raw in compose_text.splitlines():
        no_comment = re.sub(r"\s+#.*$", "", raw)
        if not no_comment.strip() or no_comment.lstrip().startswith("#"):
            continue
        indent = len(no_comment) - len(no_comment.lstrip(" "))
        stripped = no_comment.strip()
        if not in_services:
            if indent == 0 and re.match(r"^services\s*:\s*$", stripped):
                in_services = True
            continue
        if indent == 0:
            break
        if svc_indent is None:
            m = re.match(r"^([A-Za-z0-9_.-]+)\s*:\s*$", stripped)
            if not m:
                raise Stage15Error(f"Unexpected docker-compose services entry: {raw!r}")
            svc_indent = indent
            names.append(m.group(1))
        elif indent == svc_indent:
            m = re.match(r"^([A-Za-z0-9_.-]+)\s*:\s*$", stripped)
            if not m:
                raise Stage15Error(f"Unexpected docker-compose service header: {raw!r}")
            names.append(m.group(1))
    if not names:
        raise Stage15Error("No services parsed from docker-compose.yml")
    try:
        import yaml  # type: ignore
        y_obj = yaml.safe_load(compose_text) or {}
        y_names = list((y_obj.get("services") or {}).keys())
        if y_names != names:
            raise Stage15Error(f"YAML service order mismatch: stdlib={names} vs pyyaml={y_names}")
    except ImportError:
        pass
    return names


def materialize_and_verify_cvdp_offline(cvdp_data_root: Path, repo_root: Path = REPO_ROOT) -> dict[str, object]:
    if str(repo_root / "tools") not in sys.path:
        sys.path.insert(0, str(repo_root / "tools"))
    from cvdp_matrix.bootstrap import materialize_taskset
    from cvdp_matrix.builder import load_cvdp_split

    gz_asset = repo_root / "tools/cvdp_matrix/assets" / f"{LOCKED_DATASET_JSONL}.gz"
    if not gz_asset.is_file():
        raise Stage15Error(f"Missing bundled offline dataset asset: {gz_asset}")
    jsonl_dest = cvdp_data_root / "dataset" / LOCKED_DATASET_JSONL
    if not jsonl_dest.is_file() or sha256_file(jsonl_dest) != LOCKED_DATASET_SHA256:
        raw_bytes = gzip.decompress(gz_asset.read_bytes())
        got_sha = sha256_bytes(raw_bytes)
        if got_sha != LOCKED_DATASET_SHA256:
            raise Stage15Error(f"Bundled {gz_asset} SHA-256 mismatch: got {got_sha}, expected {LOCKED_DATASET_SHA256}")
        atomic_write_bytes(jsonl_dest, raw_bytes, mode=0o644)

    tasks_root = materialize_taskset(cvdp_data_root, repo_root, LOCKED_TASKSET, sim_image=None)
    practice_ids, exam_ids, groups = load_cvdp_split(repo_root, LOCKED_TASKSET)
    if len(exam_ids) != 68 or len(practice_ids) != 24:
        raise Stage15Error(f"Unexpected split counts: practice={len(practice_ids)}, exam={len(exam_ids)}")

    raw_rows: dict[str, dict] = {}
    for ln in jsonl_dest.read_text("utf-8").splitlines():
        if ln.strip():
            obj = json.loads(ln)
            raw_rows[obj["id"]] = obj

    for tid in sorted(set(exam_ids) | set(practice_ids)):
        if tid not in raw_rows:
            raise Stage15Error(f"Task {tid} missing from raw dataset JSONL")
        tdir = tasks_root / tid
        plan_p = tdir / "verifier/plan.json"
        inst_p = tdir / "public/instruction.md"
        if not plan_p.is_file() or not inst_p.is_file():
            raise Stage15Error(f"Materialized task {tid} incomplete under {tdir}")
        plan_obj = json.loads(plan_p.read_text("utf-8"))
        if (
            plan_obj.get("task_id") != tid
            or plan_obj.get("heavy") is not False
            or plan_obj.get("plan_schema") != LOCKED_PLAN_SCHEMA
        ):
            raise Stage15Error(f"Invalid plan.json metadata for {tid}: {plan_obj}")
        services = plan_obj.get("services")
        if not isinstance(services, list) or not services:
            raise Stage15Error(f"Empty verifier services in {plan_p}")
        dc_text = ((raw_rows[tid].get("harness") or {}).get("docker-compose.yml")) or ""
        expected_order = parse_yaml_service_names_stdlib(dc_text)
        got_order = [svc.get("name") for svc in services]
        if got_order != expected_order:
            raise Stage15Error(f"Service order mismatch for {tid}: got {got_order}, expected {expected_order}")
        for svc in services:
            if svc.get("workdir") != "/code/rundir" or not svc.get("argv"):
                raise Stage15Error(f"Service {tid}/{svc.get('name')} bad workdir/argv: {svc}")

    return {
        "tasks_root": str(tasks_root.resolve()),
        "dataset_jsonl": str(jsonl_dest.resolve()),
        "dataset_sha256": LOCKED_DATASET_SHA256,
        "practice_ids": practice_ids,
        "exam_ids": exam_ids,
        "groups": groups,
    }


def detect_model_env(
    url_env_arg: str | None,
    key_env_arg: str | None,
    *,
    require_set: bool,
) -> tuple[str, str]:
    url_env = url_env_arg or ("SSAP_GATEWAY" if (not os.environ.get("ANTHROPIC_BASE_URL") and os.environ.get("SSAP_GATEWAY")) else "ANTHROPIC_BASE_URL")
    key_env = key_env_arg or ("SSAP_UPSTREAM_KEY" if (not os.environ.get("ANTHROPIC_AUTH_TOKEN") and os.environ.get("SSAP_UPSTREAM_KEY")) else "ANTHROPIC_AUTH_TOKEN")
    if require_set and (not os.environ.get(url_env) or not os.environ.get(key_env)):
        raise Stage15Error(
            f"Model environment variables {url_env!r} and/or {key_env!r} are not set in the current environment"
        )
    return url_env, key_env


def hb_env() -> dict[str, str]:
    env = dict(os.environ, HB_TRUSTED_NATIVE="1")
    hosts = {"127.0.0.1", "localhost", "::1"}
    for uvar in ("ANTHROPIC_BASE_URL", "SSAP_GATEWAY"):
        raw = env.get(uvar, "")
        if raw:
            h = urlsplit(raw).hostname
            if h:
                hosts.add(h)
    cur = [x.strip() for x in (env.get("NO_PROXY") or env.get("no_proxy") or "").split(",") if x.strip()]
    for h in sorted(hosts):
        if h not in cur:
            cur.append(h)
    merged = ",".join(cur)
    env["NO_PROXY"] = merged
    env["no_proxy"] = merged
    return env


def _terminate_process_group(proc: subprocess.Popen, grace_seconds: float = 2.0) -> None:
    if proc.poll() is not None:
        return
    try:
        os.killpg(proc.pid, signal.SIGTERM)
    except OSError:
        try:
            proc.terminate()
        except OSError:
            pass
    try:
        proc.wait(timeout=grace_seconds)
        return
    except subprocess.TimeoutExpired:
        pass
    try:
        os.killpg(proc.pid, signal.SIGKILL)
    except OSError:
        try:
            proc.kill()
        except OSError:
            pass
    try:
        proc.wait(timeout=5.0)
    except subprocess.TimeoutExpired:
        pass


def run_hb_json(
    hb_host: Path,
    *argv: str,
    allow_rc1: bool = False,
    timeout: int = 300,
) -> tuple[int, dict]:
    proc = subprocess.Popen(
        [str(hb_host), "--json", *argv],
        env=hb_env(),
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        start_new_session=True,
    )
    try:
        stdout_txt, stderr_txt = proc.communicate(timeout=timeout)
    except subprocess.TimeoutExpired as exc:
        _terminate_process_group(proc)
        raise Stage15Error(f"hb-host {' '.join(argv)} timed out after {timeout}s") from exc
    try:
        data = json.loads(stdout_txt)
    except ValueError as exc:
        raise Stage15Error(
            f"hb-host {' '.join(argv)} failed to emit JSON (rc={proc.returncode}): "
            f"{(stderr_txt or stdout_txt or '').strip()}"
        ) from exc
    if not isinstance(data, dict):
        raise Stage15Error(f"hb-host {' '.join(argv)} emitted non-object JSON: {type(data)!r}")
    if proc.returncode != 0 and not (allow_rc1 and proc.returncode == 1):
        raise Stage15Error(
            f"hb-host {' '.join(argv)} returned rc={proc.returncode}: {json.dumps(data, indent=2)}"
        )
    return proc.returncode, data


def resolve_hb_host_binary(
    hb_host_arg: str | Path | None,
    exp_root: Path,
    s1_exp_root: Path,
    repo_root: Path = REPO_ROOT,
) -> Path:
    if hb_host_arg:
        p = Path(hb_host_arg).expanduser().resolve()
        if not (p.is_file() and os.access(p, os.X_OK)):
            raise Stage15Error(f"Explicit --hb-host binary is missing or not executable: {p}")
        return p
    candidates = [
        exp_root / "bin/hb-host",
        s1_exp_root / "bin/hb-host",
        repo_root / "dist-release/bin/hb-host",
        Path(shutil.which("hb-host")) if shutil.which("hb-host") else None,
    ]
    for cand in candidates:
        if cand is not None and cand.is_file() and os.access(cand, os.X_OK):
            return cand.resolve()
    if str(repo_root / "tools") not in sys.path:
        sys.path.insert(0, str(repo_root / "tools"))
    from cvdp_matrix.bootstrap import ensure_hb_host_binary
    return ensure_hb_host_binary(repo_root, exp_root / "bin/hb-host", force=False).resolve()


def assemble_and_lock_arm_scenario(
    scen_dir: Path,
    *,
    arm: str,
    practice_ids: list[str],
    exam_ids: list[str],
    groups: dict[str, str],
    cvdp_data_root: Path,
    hb_host: Path,
    harness_src: Path,
    url_env: str,
    key_env: str,
    repo_root: Path = REPO_ROOT,
) -> dict[str, str]:
    if harness_src is None or not harness_src.is_dir() or harness_src.is_symlink():
        raise Stage15Error(f"Refusing scenario assembly for {arm}: valid frozen harness_src required")
    if str(repo_root / "tools") not in sys.path:
        sys.path.insert(0, str(repo_root / "tools"))
    from cvdp_matrix.builder import assemble_scenario

    solver = str(ARM_SPECS[arm]["solver"])
    unused_stock = scen_dir.parent / "_unused_dsh_stock"
    assemble_scenario(
        scen_dir,
        taskset_name=LOCKED_TASKSET,
        solver=solver,
        developer=None,
        practice_ids=practice_ids,
        exam_ids=exam_ids,
        groups=groups,
        cvdp_data_root=cvdp_data_root,
        hb_host=hb_host,
        dsh_stock_shared=unused_stock,
        dev_images={},
        model=LOCKED_MODEL_ROUTE,
        url_env=url_env,
        key_env=key_env,
        run_seconds=LOCKED_RUN_SECONDS,
        parallel_runs=LOCKED_PARALLEL_RUNS,
        exam_repeats=1,
        copy_practice_files=False,
        harness_src=harness_src,
    )

    scen_json_p = scen_dir / "scenario.json"
    site_json_p = scen_dir / "site.json"
    scen_cfg = json.loads(scen_json_p.read_text("utf-8"))
    site_cfg = json.loads(site_json_p.read_text("utf-8"))

    scen_cfg["exam"]["invalid_reruns"] = LOCKED_INVALID_RERUNS
    scen_cfg["exam"]["repeats"] = 1
    scen_cfg["limits"]["parallel_runs"] = LOCKED_PARALLEL_RUNS
    scen_cfg["limits"]["run_seconds"] = LOCKED_RUN_SECONDS
    scen_cfg["limits"]["score_seconds"] = LOCKED_SCORE_SECONDS
    scen_cfg["models"]["solver"] = LOCKED_MODEL_ROUTE
    scen_cfg["models"]["developer"] = LOCKED_MODEL_ROUTE
    atomic_write_json(scen_json_p, scen_cfg, mode=0o644)

    if (
        site_cfg.get("task_agent_seconds") != LOCKED_AGENT_SECONDS
        or site_cfg.get("reserve_seconds") != LOCKED_RESERVE_SECONDS
        or site_cfg.get("score_seconds") != LOCKED_SCORE_SECONDS
        or str(site_cfg.get("solver_cpus")) != LOCKED_SOLVER_CPUS
        or str(site_cfg.get("solver_memory")) != LOCKED_SOLVER_MEMORY
        or str(site_cfg.get("verify_cpus")) != LOCKED_VERIFY_CPUS
        or str(site_cfg.get("verify_memory")) != LOCKED_VERIFY_MEMORY
        or (scen_cfg.get("solver_settings") or {}).get("reasoning_effort") != LOCKED_EFFORT
    ):
        raise Stage15Error(f"Scenario locked parameter verification failed for arm {arm}: site={site_cfg}")

    rel_files = [
        "common.py", "run.py", "score.py", "invalid.py", "enter.py", "isolation.py",
        "container/forward.py", "container/entry.py",
        "container/launch.py" if solver == "dsh" else "container/claude",
        "evaluation.toml", "site.json", "scenario.json",
    ]
    script_hashes: dict[str, str] = {}
    for rel in rel_files:
        fp = scen_dir / rel
        if not fp.is_file():
            raise Stage15Error(f"Missing expected scenario script {fp}")
        script_hashes[rel] = sha256_file(fp)
    return script_hashes


def qualify_arm_scenario_and_verify_hash(
    hb_host: Path,
    scen_dir: Path,
    qual_state_dir: Path,
    *,
    arm: str,
    expected_64_hash: str,
) -> dict[str, object]:
    if qual_state_dir.exists():
        shutil.rmtree(qual_state_dir)
    qual_state_dir.parent.mkdir(parents=True, exist_ok=True)
    _, plan_out = run_hb_json(
        hb_host, "--scenario", str(scen_dir), "--state", str(qual_state_dir), "plan", "--test"
    )
    if plan_out.get("ready") is not True:
        raise Stage15Error(f"hb-host plan --test not ready for arm {arm}: {json.dumps(plan_out, indent=2)}")

    computed_hash = plan_out.get("initial_harness")
    if not isinstance(computed_hash, str) or not HEX64_RE.fullmatch(computed_hash):
        raise Stage15Error(f"hb-host plan --test returned invalid 64-char initial_harness for {arm}: {computed_hash!r}")
    if computed_hash != expected_64_hash:
        raise Stage15Error(
            f"64-char harness hash mismatch for arm {arm}: hb-host computed {computed_hash}, "
            f"Stage 1 server ledger recorded {expected_64_hash}"
        )

    val_tasks = ((plan_out.get("validation") or {}).get("tasks")) or []
    ref_rows = [r for r in val_tasks if isinstance(r, dict) and r.get("id") == "cvdp_agentic_dual_port_memory_0001"]
    if len(ref_rows) != 1:
        raise Stage15Error(f"Missing qualification check row for cvdp_agentic_dual_port_memory_0001 on arm {arm}: {val_tasks}")
    qrow = ref_rows[0]
    if (
        qrow.get("passed") is not True
        or float(qrow.get("reference", -1.0)) != 1.0
        or float(qrow.get("wrong", -1.0)) != 0.0
        or float(qrow.get("nop", -1.0)) != 0.0
        or float(qrow.get("replay", -1.0)) != 1.0
    ):
        raise Stage15Error(f"Qualification scores failed reference=1/wrong=0/empty=0 for arm {arm}: {qrow}")

    if (plan_out.get("scoring") or {}).get("invalid_reruns") != LOCKED_INVALID_RERUNS:
        raise Stage15Error(f"hb-host plan reported non-zero invalid_reruns for arm {arm}: {plan_out.get('scoring')}")

    return {
        "initial_harness": computed_hash,
        "evaluation_id": plan_out.get("evaluation_id"),
        "experiment_plan": plan_out.get("experiment_plan"),
        "plan_id": plan_out.get("plan_id"),
        "qualification": {
            "task": "cvdp_agentic_dual_port_memory_0001",
            "passed": True,
            "reference": float(qrow["reference"]),
            "wrong": float(qrow["wrong"]),
            "empty": float(qrow["nop"]),
            "replay": float(qrow["replay"]),
        },
    }


def git_provenance(repo_root: Path = REPO_ROOT) -> dict[str, object]:
    head = None
    is_ancestor = False
    dirty = None
    try:
        head = subprocess.check_output(
            ["git", "-C", str(repo_root), "rev-parse", "HEAD"],
            text=True, stderr=subprocess.DEVNULL, timeout=10,
        ).strip()
        anc = subprocess.run(
            ["git", "-C", str(repo_root), "merge-base", "--is-ancestor", LOCKED_BASE_COMMIT, "HEAD"],
            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=10,
        )
        is_ancestor = anc.returncode == 0
        st = subprocess.check_output(
            ["git", "-C", str(repo_root), "status", "--porcelain", "--untracked-files=no"],
            text=True, stderr=subprocess.DEVNULL, timeout=10,
        ).strip()
        dirty = bool(st)
    except (OSError, subprocess.SubprocessError):
        pass
    return {
        "git_head": head,
        "locked_base_commit": LOCKED_BASE_COMMIT,
        "base_commit_is_ancestor": is_ancestor,
        "tracked_dirty": dirty,
    }


def cmd_preflight(args: argparse.Namespace) -> int:
    if not args.exp_root or not args.state_root or not args.cvdp_data_root:
        raise Stage15Error("preflight requires --exp-root, --state-root, and --cvdp-data-root")
    s1_exp = Path(args.s1_exp_root).expanduser() if args.s1_exp_root else default_s1_exp_root()
    s1_state = Path(args.s1_state_root).expanduser() if args.s1_state_root else default_s1_state_root()
    dirs = validate_isolated_directories(
        {
            "exp_root": args.exp_root,
            "state_root": args.state_root,
            "cvdp_data_root": args.cvdp_data_root,
        },
        s1_exp_root=s1_exp,
        s1_state_root=s1_state,
    )
    exp_root, state_root, cvdp_data_root = dirs["exp_root"], dirs["state_root"], dirs["cvdp_data_root"]
    if (exp_root / "scheduler_state.json").exists() or (state_root / "slots").exists():
        raise Stage15Error(
            f"Refusing preflight into populated formal run directory ({exp_root} / {state_root}); "
            "use a fresh directory or use `status` / `resume`"
        )

    print("=== [Preflight 1/5] Running Zero-Model Frozen Schedule & Split Check (stage15.py check) ===")
    frozen_hashes = verify_frozen_bundle_hashes(REPO_ROOT)
    chk_proc = run_stage15_py("check", repo_root=REPO_ROOT)
    print(f"  [ok] {chk_proc.stdout.strip()}")

    print("=== [Preflight 2/5] Materializing & Auditing 92 CVDP Tasks 100% Offline (plan_schema=2) ===")
    exp_root.mkdir(parents=True, exist_ok=True)
    state_root.mkdir(parents=True, exist_ok=True)
    cvdp_data_root.mkdir(parents=True, exist_ok=True)
    mat_info = materialize_and_verify_cvdp_offline(cvdp_data_root, REPO_ROOT)
    practice_ids: list[str] = mat_info["practice_ids"]  # type: ignore[assignment]
    exam_ids: list[str] = mat_info["exam_ids"]  # type: ignore[assignment]
    groups: dict[str, str] = mat_info["groups"]  # type: ignore[assignment]
    print(
        f"  [ok] offline materialized & verified {len(exam_ids)} exam + {len(practice_ids)} practice tasks "
        f"(plan_schema={LOCKED_PLAN_SCHEMA}, workdir=/code/rundir, YAML service order verified)"
    )

    print("=== [Preflight 3/5] Verifying Static hb-host & Offline Docker Images ===")
    hb_host = resolve_hb_host_binary(args.hb_host, exp_root, s1_exp.resolve(strict=False), REPO_ROOT)
    if str(REPO_ROOT / "tools") not in sys.path:
        sys.path.insert(0, str(REPO_ROOT / "tools"))
    from cvdp_matrix.builder import check_host_assets
    host_facts = check_host_assets(hb_host, cvdp_data_root, LOCKED_TASKSET, require_docker=True)
    print(f"  [ok] hb-host={hb_host} (version={host_facts.get('hb_host_version')}, sha256={host_facts['hb_host_sha256'][:16]}...)")

    print("=== [Preflight 4/5] Reading 64-char Stage 1 Server Ledger Hashes & Frozen Harnesses (Read-Only) ===")
    s1_hashes: dict[str, str] = {}
    s1_ledgers: dict[str, Path] = {}
    frozen_harnesses: dict[str, Path] = {}
    for arm in ARM_ORDER:
        h64, lpath = extract_stage1_harness_hash(s1_state, arm)
        hdir = locate_stage1_frozen_harness(s1_exp, arm)
        s1_hashes[arm] = h64
        s1_ledgers[arm] = lpath
        frozen_harnesses[arm] = hdir
        print(f"  [ok] arm {arm}: ledger_hash={h64} | harness={hdir}")

    print("=== [Preflight 5/5] Assembling 4 Formal Arm Scenarios & Qualifying via hb-host plan --test (0 Model Calls) ===")
    for stale_name in ("PRELAUNCH_ACCEPTANCE.json", "PRELAUNCH_ACCEPTANCE.md"):
        (exp_root / stale_name).unlink(missing_ok=True)
    url_env, key_env = detect_model_env(args.url_env, args.key_env, require_set=False)
    arms_manifest: dict[str, dict[str, object]] = {}
    for arm in ARM_ORDER:
        scen_dir = exp_root / "arms" / arm / "scenario"
        qual_state = state_root / "preflight_qual" / arm
        script_hashes = assemble_and_lock_arm_scenario(
            scen_dir,
            arm=arm,
            practice_ids=exam_ids,
            exam_ids=practice_ids,
            groups=groups,
            cvdp_data_root=cvdp_data_root,
            hb_host=hb_host,
            harness_src=frozen_harnesses[arm],
            url_env=url_env,
            key_env=key_env,
            repo_root=REPO_ROOT,
        )
        qual_info = qualify_arm_scenario_and_verify_hash(
            hb_host, scen_dir, qual_state, arm=arm, expected_64_hash=s1_hashes[arm]
        )
        arms_manifest[arm] = {
            "arm": arm,
            "slug": ARM_SPECS[arm]["slug"],
            "solver": ARM_SPECS[arm]["solver"],
            "hash_prefix": ARM_SPECS[arm]["prefix"],
            "s1_ledger_path": str(s1_ledgers[arm]),
            "s1_ledger_harness_hash": s1_hashes[arm],
            "hb_host_initial_harness_hash": qual_info["initial_harness"],
            "harness_hash": s1_hashes[arm],
            "hash_verified_64": True,
            "frozen_harness_source": str(frozen_harnesses[arm]),
            "scenario_dir": str(scen_dir.resolve()),
            "evaluation_id": qual_info["evaluation_id"],
            "experiment_plan": qual_info["experiment_plan"],
            "qualification": qual_info["qualification"],
            "script_sha256": script_hashes,
        }
        print(f"  [ok] arm {arm} qualified: 64-char hash parity verified ({s1_hashes[arm][:16]}... == hb-host)")

    preflight_doc = {
        "schema": "stage15-preflight-v1",
        "created_at": utc_now_iso(),
        "git": git_provenance(REPO_ROOT),
        "frozen_hashes": frozen_hashes,
        "schedule_sha256": frozen_hashes["stage15-pairs.csv"],
        "split_sha256": frozen_hashes["cvdp-agentic-oss.toml"],
        "dataset_sha256": LOCKED_DATASET_SHA256,
        "paths": {
            "repo_root": str(REPO_ROOT),
            "exp_root": str(exp_root),
            "state_root": str(state_root),
            "cvdp_data_root": str(cvdp_data_root),
            "s1_exp_root": str(s1_exp.resolve(strict=False)),
            "s1_state_root": str(s1_state.resolve(strict=False)),
            "hb_host": str(hb_host),
        },
        "hb_host": {
            "path": str(hb_host),
            "sha256": host_facts["hb_host_sha256"],
            "version": host_facts.get("hb_host_version"),
        },
        "docker_images": {
            "sim": host_facts["sim_image_id"],
            "dsh": host_facts["dsh_image_id"],
            "claude": host_facts["claude_image_id"],
        },
        "locked_parameters": {
            "taskset": LOCKED_TASKSET,
            "plan_schema": LOCKED_PLAN_SCHEMA,
            "model_route": LOCKED_MODEL_ROUTE,
            "expected_response_model": LOCKED_RESPONSE_MODEL,
            "effort": LOCKED_EFFORT,
            "agent_seconds": LOCKED_AGENT_SECONDS,
            "reserve_seconds": LOCKED_RESERVE_SECONDS,
            "run_seconds": LOCKED_RUN_SECONDS,
            "score_seconds": LOCKED_SCORE_SECONDS,
            "solver_cpus": LOCKED_SOLVER_CPUS,
            "solver_memory": LOCKED_SOLVER_MEMORY,
            "verify_cpus": LOCKED_VERIFY_CPUS,
            "verify_memory": LOCKED_VERIFY_MEMORY,
            "parallel_runs": LOCKED_PARALLEL_RUNS,
            "invalid_reruns": LOCKED_INVALID_RERUNS,
            "url_env": url_env,
            "key_env": key_env,
            "verified_exam_tasks": len(exam_ids),
            "verified_practice_tasks": len(practice_ids),
        },
        "harness_hashes": s1_hashes,
        "arms": arms_manifest,
    }
    for stale_name in ("PRELAUNCH_ACCEPTANCE.json", "PRELAUNCH_ACCEPTANCE.md"):
        (exp_root / stale_name).unlink(missing_ok=True)
    pf_path = exp_root / "STAGE15_PREFLIGHT.json"
    atomic_write_json(pf_path, preflight_doc, mode=0o644)
    fsync_dir(exp_root)
    print(f"\nSTAGE15_PREFLIGHT written to {pf_path} (0 model calls). Next: run `smoke`.")
    return 0


def _is_nonneg_int(val: object) -> bool:
    return isinstance(val, int) and not isinstance(val, bool) and val >= 0


def _read_regular_json(path: Path) -> tuple[dict | None, str | None]:
    try:
        if path.is_symlink() or not path.is_file():
            return None, f"missing_or_symlink:{path}"
        obj = json.loads(path.read_text("utf-8"))
        if not isinstance(obj, dict):
            return None, f"not_json_object:{path}"
        return obj, None
    except (OSError, ValueError) as exc:
        return None, f"unreadable_json:{path}:{exc}"


def inspect_real_slot(
    *,
    pair_id: str,
    arm: str,
    task: str,
    run_uid: str,
    slot_state: Path,
    arm_scen: Path,
    expected_64_hash: str,
    baseline_rc: int | None = None,
    baseline_stdout_text: str | None = None,
    allow_recovered_score: bool = False,
    allow_recovered_record: bool = False,
    allow_infra_rescore: bool = False,
    recovered_score_dir: Path | None = None,
    recovered_verdict: tuple[str, str | None] | None = None,
) -> dict[str, object]:
    errors: list[str] = []

    if baseline_rc is not None:
        if baseline_rc not in (0, 1):
            errors.append(f"hb_host_unexpected_rc:{baseline_rc}")
        try:
            b_out = json.loads(baseline_stdout_text or "")
            if not isinstance(b_out, dict) or b_out.get("stage") != "baseline" or b_out.get("issues") != []:
                errors.append("hb_host_baseline_bad_json_envelope")
            else:
                runs_list = b_out.get("runs")
                wvr_list = b_out.get("without_valid_run")
                if not isinstance(runs_list, list) or len(runs_list) != 1:
                    errors.append(f"hb_host_runs_count:{len(runs_list) if isinstance(runs_list, list) else 'non_list'}")
                if baseline_rc == 0 and wvr_list != []:
                    errors.append("hb_host_rc0_with_missing_valid_run")
                if baseline_rc == 1 and (not isinstance(wvr_list, list) or len(wvr_list) != 1):
                    errors.append("hb_host_rc1_without_single_invalid_slot")
        except ValueError:
            errors.append("hb_host_stdout_not_json")

    runs_root = slot_state / "dev/runs"
    run_dirs = [p for p in sorted(runs_root.iterdir()) if p.is_dir() and not p.is_symlink()] if runs_root.is_dir() else []
    if [p.name for p in run_dirs] != ["r0001"]:
        errors.append(f"expected_single_r0001_got:{[p.name for p in run_dirs]}")
    run_dir = runs_root / "r0001"

    meta, err = _read_regular_json(run_dir / "out/meta.json")
    if err or meta is None:
        errors.append(err or "missing_meta_json")
        meta = {}
    else:
        if meta.get("task") != task:
            errors.append(f"meta_task_mismatch:{meta.get('task')!r}")
        if meta.get("status") != "finished" or meta.get("stopped_by_signal") is not None:
            errors.append(f"meta_status_not_finished:{meta.get('status')!r}/{meta.get('stopped_by_signal')!r}")
        if meta.get("isolation_passed") is not True:
            errors.append("isolation_not_passed")
        if meta.get("agent_started") is not True:
            errors.append("agent_not_started")
        if float(meta.get("agent_seconds") or -1) != float(LOCKED_AGENT_SECONDS):
            errors.append(f"meta_agent_seconds_mismatch:{meta.get('agent_seconds')!r}")
        if (meta.get("settings") or {}).get("reasoning_effort") != LOCKED_EFFORT:
            errors.append(f"meta_effort_mismatch:{meta.get('settings')!r}")

    run_j, err = _read_regular_json(run_dir / "out/logs/agent/hb/run.json")
    started_unix = 0.0
    if err or run_j is None:
        errors.append(err or "missing_container_run_json")
    else:
        raw_st = run_j.get("started_unix")
        if (
            run_j.get("started") is not True
            or not isinstance(raw_st, (int, float))
            or isinstance(raw_st, bool)
            or not math.isfinite(float(raw_st))
            or float(raw_st) <= 0.0
        ):
            errors.append(f"invalid_container_started_unix:{raw_st!r}")
        else:
            started_unix = float(raw_st)

    site_j, site_err = _read_regular_json(arm_scen / "site.json")
    plan_schema = None
    if site_err or site_j is None:
        errors.append(site_err or "missing_site_json")
    else:
        tplan_j, tp_err = _read_regular_json(Path(str(site_j.get("tasks_root", ""))) / task / "verifier/plan.json")
        if tp_err or tplan_j is None:
            errors.append(tp_err or "missing_task_verifier_plan_json")
        else:
            plan_schema = tplan_j.get("plan_schema")
            if plan_schema != LOCKED_PLAN_SCHEMA:
                errors.append(f"unexpected_plan_schema:{plan_schema!r}")

    score_base = recovered_score_dir if (allow_recovered_score and recovered_score_dir is not None) else (run_dir / "score")
    metrics_j, m_err = _read_regular_json(score_base / "verify/metrics.json")
    summary_p = score_base / "verify/summary.log"
    metrics_score_int: int | None = None
    if m_err or metrics_j is None:
        errors.append(m_err or "missing_metrics_json")
    else:
        if metrics_j.get("task_id") != task:
            errors.append(f"metrics_task_mismatch:{metrics_j.get('task_id')!r}")
        if metrics_j.get("evaluation_error") is not False or metrics_j.get("status") != "ok":
            errors.append(f"verifier_infra_error:status={metrics_j.get('status')!r},eval_err={metrics_j.get('evaluation_error')!r}")
        msc = metrics_j.get("score")
        if isinstance(msc, bool) or msc not in (0, 1, 0.0, 1.0):
            errors.append(f"invalid_metrics_score:{msc!r}")
        else:
            metrics_score_int = int(float(msc))
    if summary_p.is_symlink() or not summary_p.is_file():
        errors.append(f"missing_summary_log:{summary_p}")

    ledger_p = slot_state / "ledger/ledger.jsonl"
    if not ledger_p.is_file():
        ledger_p = slot_state / "ledger_events.jsonl"
    run_started_evs: list[dict] = []
    run_aborted_evs: list[dict] = []
    run_finished_evs: list[dict] = []
    baseline_evs: list[dict] = []
    if ledger_p.is_symlink() or not ledger_p.is_file():
        errors.append(f"missing_slot_ledger:{ledger_p}")
    else:
        try:
            for ln in ledger_p.read_text("utf-8").splitlines():
                if not ln.strip():
                    continue
                ev = json.loads(ln)
                kind = ev.get("kind")
                d = ev.get("data") or {}
                if isinstance(d, str):
                    d = json.loads(d)
                if kind == "run_refused":
                    errors.append(f"ledger_run_refused:{d.get('reason')}")
                elif kind == "run_aborted":
                    run_aborted_evs.append(d)
                elif kind == "run_started":
                    run_started_evs.append(d)
                elif kind == "run_finished":
                    run_finished_evs.append(d)
                elif kind == "baseline_run":
                    baseline_evs.append(d)
        except (OSError, ValueError) as exc:
            errors.append(f"corrupt_slot_ledger:{exc}")

    if len(run_started_evs) != 1:
        errors.append(f"expected_1_run_started_got:{len(run_started_evs)}")
    else:
        rs0 = run_started_evs[0]
        if rs0.get("task") != task or rs0.get("run") != "r0001" or rs0.get("harness_hash") != expected_64_hash:
            errors.append("ledger_run_started_mismatch")

    usage_j, u_err = _read_regular_json(run_dir / "usage.json")
    has_usage = u_err is None and usage_j is not None
    pc: dict | None = None
    counters_valid = False
    admitted = settled = in_flight = succ = up_err = 0
    if not has_usage or usage_j is None:
        errors.append(u_err or "missing_usage_json")
        usage_j = {}
    else:
        inf = usage_j.get("inference")
        pc_raw = usage_j.get("param_checks")
        if not isinstance(inf, dict) or not isinstance(pc_raw, dict):
            errors.append("usage_missing_inference_or_param_checks")
        else:
            pc = pc_raw
            admitted = inf.get("admitted")
            settled = inf.get("settled")
            in_flight = inf.get("in_flight_at_close")
            succ = inf.get("successful_responses")
            up_err = inf.get("upstream_errors")
            aux = inf.get("auxiliary_requests", 0)
            if not all(_is_nonneg_int(x) for x in (admitted, settled, in_flight, succ, up_err, aux)):
                errors.append("usage_non_integer_counters")
                admitted = settled = in_flight = succ = up_err = 0
            else:
                counters_valid = True
                if not (0 <= up_err <= admitted and 0 <= succ <= admitted and admitted == settled + in_flight):
                    errors.append("usage_counter_inconsistency")
                if pc.get("checked") != admitted:
                    errors.append(f"param_checks_checked_mismatch:{pc.get('checked')}!={admitted}")

    verdict: str | None = None
    invalid_reason: str | None = None
    final_score: int | None = None
    if allow_recovered_score and recovered_verdict is not None:
        if allow_infra_rescore:
            if len(run_aborted_evs) > 1 or len(run_finished_evs) > 1 or len(baseline_evs) > 1:
                errors.append(
                    f"ledger_rescore_counts:ab={len(run_aborted_evs)},rf={len(run_finished_evs)},br={len(baseline_evs)}"
                )
            if baseline_evs and (baseline_evs[0].get("attempt") != 1 or baseline_evs[0].get("repeat") != 1):
                errors.append(f"baseline_run_attempt_mismatch:{baseline_evs[0]}")
        else:
            if len(run_aborted_evs) > 1 or len(run_finished_evs) != 0 or len(baseline_evs) != 0:
                errors.append(
                    f"ledger_dispatched_recovery_counts:ab={len(run_aborted_evs)},rf={len(run_finished_evs)},br={len(baseline_evs)}"
                )
        verdict, invalid_reason = recovered_verdict
        if verdict not in ("valid", "invalid"):
            errors.append(f"bad_recovered_verdict:{verdict!r}")
        final_score = metrics_score_int
    else:
        if run_aborted_evs:
            errors.append(f"ledger_run_aborted:{run_aborted_evs[0].get('error')}")
        if allow_recovered_record:
            if len(run_finished_evs) not in (0, 1) or len(baseline_evs) not in (0, 1):
                errors.append(f"ledger_recovered_record_counts:rf={len(run_finished_evs)},br={len(baseline_evs)}")
        elif len(run_finished_evs) != 1 or len(baseline_evs) != 1:
            errors.append(f"ledger_completion_counts:rf={len(run_finished_evs)},br={len(baseline_evs)}")
        rec_j, r_err = _read_regular_json(run_dir / "record.json")
        if r_err or rec_j is None:
            errors.append(r_err or "missing_record_json")
        else:
            if rec_j.get("task") != task or rec_j.get("harness_hash") != expected_64_hash:
                errors.append("record_task_or_harness_hash_mismatch")
            inv_obj = rec_j.get("invalid") or {}
            verdict = inv_obj.get("verdict") if isinstance(inv_obj, dict) else None
            invalid_reason = inv_obj.get("reason") if isinstance(inv_obj, dict) else None
            if verdict not in ("valid", "invalid"):
                errors.append(f"unexpected_verdict:{verdict!r}")
            if baseline_evs:
                br0 = baseline_evs[0]
                if br0.get("attempt") != 1 or br0.get("repeat") != 1 or br0.get("invalid") != verdict:
                    errors.append(f"baseline_run_event_mismatch:{br0}")
            if run_finished_evs:
                rf0 = run_finished_evs[0]
                if rf0.get("harness_hash") != expected_64_hash or ((rf0.get("invalid") or {}).get("verdict") != verdict):
                    errors.append("run_finished_event_mismatch")
            rsc = rec_j.get("score")
            if rsc is None:
                if verdict != "invalid":
                    errors.append("null_record_score_on_valid_run")
                final_score = None
            elif isinstance(rsc, bool) or rsc not in (0, 1, 0.0, 1.0):
                errors.append(f"bad_record_score:{rsc!r}")
            else:
                final_score = int(float(rsc))
                if metrics_score_int is not None and final_score != metrics_score_int:
                    errors.append(f"record_vs_metrics_score_mismatch:{final_score}!={metrics_score_int}")

    if verdict == "valid" and (succ <= 0 or in_flight != 0):
        errors.append(f"valid_verdict_with_bad_responses:succ={succ},in_flight={in_flight}")

    resp_models = usage_j.get("response_models")
    observed_model: str | None = None
    if not isinstance(resp_models, list) or not all(isinstance(m, str) for m in resp_models):
        errors.append(f"malformed_response_models:{resp_models!r}")
    elif resp_models == [LOCKED_RESPONSE_MODEL]:
        observed_model = LOCKED_RESPONSE_MODEL
    elif resp_models == [] and succ == 0 and verdict == "invalid":
        observed_model = None
    else:
        errors.append(f"model_drift_or_unexpected_response_models:{resp_models!r}")

    sandbox_model_refusals = 0
    non_aux_get_count = 0
    gw_log = slot_state / "model-requests.jsonl"
    if gw_log.is_symlink():
        errors.append("model_requests_jsonl_is_symlink")
    elif gw_log.is_file():
        try:
            inf_lines = []
            for ln in gw_log.read_text("utf-8").splitlines():
                if not ln.strip():
                    continue
                row = json.loads(ln)
                if not isinstance(row, dict):
                    raise ValueError("non-object row in model-requests.jsonl")
                for rm in (row.get("response_models") or []):
                    if rm != LOCKED_RESPONSE_MODEL:
                        errors.append(f"gateway_log_model_drift:{rm!r}")
                if row.get("owner") == "dev/runs/r0001":
                    ref_val = row.get("refused")
                    if ref_val is not None:
                        st_val = row.get("status")
                        if (
                            _is_nonneg_int(st_val)
                            and st_val == 403
                            and isinstance(ref_val, str)
                            and ref_val.startswith("model not allowed;")
                            and row.get("category") is None
                        ):
                            sandbox_model_refusals += 1
                        else:
                            errors.append(f"gateway_log_refused:{ref_val!r}")
                    if row.get("category") == "inference":
                        inf_lines.append(row)
                        if row.get("method") == "GET":
                            in_tok = row.get("input_tokens", 0)
                            out_tok = row.get("output_tokens", 0)
                            row_rms = row.get("response_models")
                            if (
                                _is_nonneg_int(in_tok)
                                and in_tok == 0
                                and _is_nonneg_int(out_tok)
                                and out_tok == 0
                                and row_rms in ([], None)
                            ):
                                non_aux_get_count += 1
                            else:
                                errors.append(
                                    f"gateway_log_unexpected_get_inference:in={in_tok!r},out={out_tok!r},models={row_rms!r}"
                                )
            sum_succ = sum(int(r.get("successful_responses") or 0) for r in inf_lines)
            sum_err = sum(int(r.get("upstream_errors") or 0) for r in inf_lines)
            if in_flight == 0:
                if len(inf_lines) != settled:
                    errors.append(f"gateway_log_settled_mismatch:{len(inf_lines)}!={settled}")
                if sum_succ != succ:
                    errors.append(f"gateway_log_succ_mismatch:{sum_succ}!={succ}")
                if sum_err != up_err:
                    errors.append(f"gateway_log_err_mismatch:{sum_err}!={up_err}")
            else:
                if not (settled <= len(inf_lines) <= admitted):
                    errors.append(
                        f"gateway_log_inflight_count_out_of_range:{len(inf_lines)}_not_in_[{settled},{admitted}]"
                    )
                else:
                    late = len(inf_lines) - settled
                    if not (succ <= sum_succ <= succ + late):
                        errors.append(f"gateway_log_inflight_succ_mismatch:{sum_succ}_not_in_[{succ},{succ + late}]")
                    if not (up_err <= sum_err <= up_err + late):
                        errors.append(f"gateway_log_inflight_err_mismatch:{sum_err}_not_in_[{up_err},{up_err + late}]")
                    if (sum_succ - succ) + (sum_err - up_err) > late:
                        errors.append("gateway_log_inflight_delta_exceeds_late_count")
        except (OSError, ValueError) as exc:
            errors.append(f"corrupt_model_requests_jsonl:{exc}")
    else:
        if settled != 0 or int(usage_j.get("requests") or 0) != 0 or bool(usage_j.get("refused")):
            errors.append("missing_model_requests_jsonl_for_settled_traffic")

    if has_usage:
        raw_refused = usage_j.get("refused")
        refused_map = {} if raw_refused is None else raw_refused
        refused_ok = (
            isinstance(refused_map, dict)
            and all(_is_nonneg_int(v) for v in refused_map.values())
            and int(refused_map.get("model", 0)) == sandbox_model_refusals
            and all(int(v) == 0 for k, v in refused_map.items() if k != "model")
        )
        if not refused_ok:
            errors.append(f"gateway_refused_requests:{raw_refused!r}")

    if counters_valid and pc is not None:
        rules = pc.get("rules")
        if pc.get("first_failure_path") is not None:
            get_only_missing_ok = (
                non_aux_get_count > 0
                and isinstance(rules, list)
                and len(rules) > 0
                and all(
                    isinstance(r, dict)
                    and _is_nonneg_int(r.get("mismatched"))
                    and int(r["mismatched"]) == 0
                    and _is_nonneg_int(r.get("missing"))
                    and int(r["missing"]) == non_aux_get_count
                    for r in rules
                )
            )
            if not get_only_missing_ok:
                errors.append(f"gateway_param_check_failed:{pc.get('first_failure_path')}")
            elif (
                metrics_score_int == 1
                and in_flight == 0
                and verdict == "invalid"
                and isinstance(invalid_reason, str)
                and invalid_reason.startswith("gateway did not observe the configured")
            ):
                errors.append("gateway_get_false_invalid_on_passing_run")
        elif not (
            isinstance(rules, list)
            and len(rules) > 0
            and all(
                isinstance(r, dict)
                and _is_nonneg_int(r.get("mismatched"))
                and int(r["mismatched"]) == 0
                and _is_nonneg_int(r.get("missing"))
                and int(r["missing"]) == 0
                for r in rules
            )
        ):
            bad_path = next(
                (
                    r.get("path")
                    for r in (rules if isinstance(rules, list) else [])
                    if isinstance(r, dict)
                    and (r.get("mismatched") != 0 or r.get("missing") != 0)
                    and isinstance(r.get("path"), str)
                ),
                "rules",
            )
            errors.append(f"gateway_param_check_failed:{bad_path}")

    sub_code = run_dir / "out/submission/code"
    if not sub_code.is_dir() or sub_code.is_symlink():
        errors.append(f"missing_submission_dir:{sub_code}")

    infra_ok = len(errors) == 0
    return {
        "pair_id": pair_id,
        "task": task,
        "arm": arm,
        "run_uid": run_uid,
        "attempt": 1,
        "harness_hash": expected_64_hash,
        "agent_seconds": LOCKED_AGENT_SECONDS,
        "effort": LOCKED_EFFORT,
        "plan_schema": plan_schema if isinstance(plan_schema, int) else LOCKED_PLAN_SCHEMA,
        "infra_ok": infra_ok,
        "infra_errors": errors,
        "started_unix": started_unix,
        "finished_unix": None,
        "model": observed_model,
        "admitted": int(admitted),
        "errors": int(up_err),
        "successful_responses": int(succ),
        "verdict": verdict,
        "score": final_score,
        "invalid_reason": invalid_reason,
        "recovered_score_only": bool(allow_recovered_score),
        "slot_state": str(slot_state),
        "run_dir": str(run_dir),
        "score_dir": str(score_base),
        "ledger_path": str(ledger_p),
        "gateway_log_path": str(gw_log),
        "submission_dir": str(sub_code),
    }


def archive_slot_artifacts(
    receipts_root: Path,
    slot_info: dict[str, object],
    *,
    extra_secrets: tuple[str, ...] = (),
) -> dict[str, str]:
    pair_id = str(slot_info["pair_id"])
    arm = str(slot_info["arm"])
    dest = receipts_root / pair_id / arm
    dest.mkdir(parents=True, exist_ok=True)

    slot_state = Path(str(slot_info["slot_state"]))
    run_dir = Path(str(slot_info["run_dir"]))
    score_dir = Path(str(slot_info["score_dir"]))
    ledger_src = Path(str(slot_info["ledger_path"]))
    gw_src = Path(str(slot_info["gateway_log_path"]))

    raw_gw = gw_src.read_text("utf-8", errors="replace") if (gw_src.is_file() and not gw_src.is_symlink()) else ""
    sanitized_gw = sanitize_gateway_log_text(raw_gw, extra_secrets=extra_secrets)
    san_gw_dest = dest / "model-requests.jsonl"
    atomic_write_bytes(san_gw_dest, sanitized_gw.encode("utf-8"), mode=0o600)

    copied: dict[str, str] = {"sanitized_model_requests": str(san_gw_dest)}
    copy_pairs = [
        ("meta.json", run_dir / "out/meta.json"),
        ("run.json", run_dir / "out/logs/agent/hb/run.json"),
        ("usage.json", run_dir / "usage.json"),
        ("record.json", run_dir / "record.json"),
        ("metrics.json", score_dir / "verify/metrics.json"),
        ("summary.log", score_dir / "verify/summary.log"),
        ("ledger.jsonl", ledger_src),
    ]
    for name, src_p in copy_pairs:
        if src_p.is_file() and not src_p.is_symlink():
            dst_p = dest / name
            atomic_write_bytes(dst_p, src_p.read_bytes(), mode=0o600 if name == "usage.json" else 0o644)
            copied[name] = str(dst_p)
    copied["submission_dir"] = str(slot_info["submission_dir"])
    copied["slot_state"] = str(slot_state)
    return copied


def finalize_pair_timestamps_and_persist(
    receipts_root: Path,
    first_info: dict[str, object],
    second_info: dict[str, object],
    *,
    extra_secrets: tuple[str, ...] = (),
    preserved_finished_unix: float | None = None,
) -> bool:
    for info in (first_info, second_info):
        if info.get("infra_ok") is True:
            archived = archive_slot_artifacts(receipts_root, info, extra_secrets=extra_secrets)
            info["archived_artifacts"] = archived

    if first_info.get("infra_ok") is not True or second_info.get("infra_ok") is not True:
        for info in (first_info, second_info):
            pair_id, arm = str(info["pair_id"]), str(info["arm"])
            atomic_write_json(receipts_root / pair_id / arm / "slot_receipt.json", info, mode=0o644)
        return False

    max_started = max(float(first_info["started_unix"]), float(second_info["started_unix"]))  # type: ignore[arg-type]
    if preserved_finished_unix is not None and math.isfinite(preserved_finished_unix) and preserved_finished_unix > 0:
        now_ts = time.time()
        fin_ts = max(float(preserved_finished_unix), max_started + 1e-3)
        if fin_ts > now_ts + 2.0:
            fin_ts = now_ts
    else:
        fin_ts = time.time()
        wait_deadline = time.monotonic() + 2.0
        while fin_ts <= max_started and time.monotonic() < wait_deadline:
            time.sleep(0.001)
            fin_ts = time.time()
    if fin_ts <= max_started:
        for info in (first_info, second_info):
            info["infra_ok"] = False
            errs = list(info.get("infra_errors") or [])  # type: ignore[arg-type]
            errs.append(f"host_clock_jump_backwards:finished={fin_ts}<=started={max_started}")
            info["infra_errors"] = errs
            pair_id, arm = str(info["pair_id"]), str(info["arm"])
            atomic_write_json(receipts_root / pair_id / arm / "slot_receipt.json", info, mode=0o644)
        return False

    first_info["finished_unix"] = fin_ts
    second_info["finished_unix"] = fin_ts
    for info in (first_info, second_info):
        pair_id, arm = str(info["pair_id"]), str(info["arm"])
        atomic_write_json(receipts_root / pair_id / arm / "slot_receipt.json", info, mode=0o644)
    return True


def _pid_is_alive(pid: object) -> bool:
    if not isinstance(pid, int) or isinstance(pid, bool) or pid <= 0:
        return False
    try:
        os.kill(pid, 0)
    except ProcessLookupError:
        return False
    except PermissionError:
        return True
    stat_p = Path(f"/proc/{pid}/stat")
    if stat_p.is_file():
        try:
            state_ch = stat_p.read_text("utf-8").rsplit(")", 1)[1].split()[0]
            if state_ch == "Z":
                return False
        except (OSError, IndexError, ValueError):
            pass
    return True


def _slot_never_started(slot_state: Path) -> bool:
    if not slot_state.exists():
        return True
    runs_dir = slot_state / "dev/runs"
    if runs_dir.is_dir() and any(runs_dir.iterdir()):
        return False
    if (slot_state / "model-requests.jsonl").exists():
        return False
    for rel in ("ledger/ledger.jsonl", "ledger_events.jsonl"):
        lp = slot_state / rel
        if lp.is_file():
            try:
                for ln in lp.read_text("utf-8").splitlines():
                    if not ln.strip():
                        continue
                    kind = json.loads(ln).get("kind")
                    if kind in ("run_started", "run_finished", "run_aborted", "run_refused", "baseline_run"):
                        return False
            except (OSError, ValueError):
                return False
    return True


def _clean_recovery_worker_env(extra_strip_env_keys: tuple[str, ...] = ()) -> dict[str, str]:
    strip_prefixes = ("HB_", "ANTHROPIC_", "CLAUDE_CODE_", "DSH_", "DEEPSEEK_", "SSAP_", "OPENAI_")
    strip_exact = {k for k in extra_strip_env_keys if k}
    env = {
        k: v for k, v in os.environ.items()
        if not k.startswith(strip_prefixes) and k not in strip_exact
    }
    env["PYTHONDONTWRITEBYTECODE"] = "1"
    return env


def _run_score_only_on_saved_submission(
    *,
    arm_scen: Path,
    task: str,
    run_dir: Path,
    dest_score_dir: Path,
    extra_strip_env_keys: tuple[str, ...] = (),
) -> tuple[bool, tuple[str, str | None], str | None]:
    py_bin = find_python312()
    try:
        if dest_score_dir.exists():
            shutil.rmtree(dest_score_dir)
        dest_score_dir.mkdir(parents=True, exist_ok=True)
        scen_resolved = str(arm_scen.resolve())
        with tempfile.TemporaryDirectory(prefix="hb-s15-privscore-") as tmp_priv:
            priv_dir = Path(tmp_priv) / "priv"
            priv_dir.mkdir(parents=True, mode=0o700)
            env = _clean_recovery_worker_env(extra_strip_env_keys)
            env.update(
                HB_SCENARIO=scen_resolved,
                HB_TASK=task,
                HB_PRODUCT=str((run_dir / "out").resolve()),
                HB_OUT=str(dest_score_dir.resolve()),
                HB_PRIVATE_SCORE=str(priv_dir.resolve()),
            )
            sc_proc = subprocess.Popen(
                [py_bin, "-B", str((arm_scen / "score.py").resolve())],
                cwd=scen_resolved,
                env=env,
                stdin=subprocess.DEVNULL,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                start_new_session=True,
            )
            try:
                _, sc_err = sc_proc.communicate(timeout=LOCKED_SCORE_SECONDS)
            except subprocess.TimeoutExpired:
                _terminate_process_group(sc_proc)
                return False, ("check_error", None), f"score_py_timeout_{LOCKED_SCORE_SECONDS}s"
            if sc_proc.returncode != 0:
                return False, ("check_error", None), f"score_py_rc:{sc_proc.returncode}:{(sc_err or '').strip()}"

        metrics_p = dest_score_dir / "verify/metrics.json"
        summary_p = dest_score_dir / "verify/summary.log"
        if not metrics_p.is_file() or not summary_p.is_file():
            return False, ("check_error", None), "score_py_missing_metrics_or_summary"

        with tempfile.TemporaryDirectory(prefix="hb-s15-invcheck-") as tmp_run_view:
            view = Path(tmp_run_view)
            (view / "out").mkdir(parents=True)
            (view / "score/verify").mkdir(parents=True)
            shutil.copyfile(run_dir / "out/meta.json", view / "out/meta.json")
            shutil.copyfile(run_dir / "usage.json", view / "usage.json")
            shutil.copyfile(metrics_p, view / "score/verify/metrics.json")
            env_inv = _clean_recovery_worker_env(extra_strip_env_keys)
            env_inv.update(
                HB_SCENARIO=scen_resolved,
                HB_TASK=task,
                HB_RUN=str(view.resolve()),
            )
            inv_proc = subprocess.Popen(
                [py_bin, "-B", str((arm_scen / "invalid.py").resolve())],
                cwd=scen_resolved,
                env=env_inv,
                stdin=subprocess.DEVNULL,
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                text=True,
                start_new_session=True,
            )
            try:
                inv_out, inv_err = inv_proc.communicate(timeout=LOCKED_SCORE_SECONDS)
            except subprocess.TimeoutExpired:
                _terminate_process_group(inv_proc)
                return False, ("check_error", None), f"invalid_py_timeout_{LOCKED_SCORE_SECONDS}s"
    except (OSError, subprocess.SubprocessError) as exc:
        return False, ("check_error", None), f"score_only_recovery_os_error:{exc}"

    if inv_proc.returncode == 0:
        return True, ("valid", None), None
    if inv_proc.returncode == 10:
        return True, ("invalid", (inv_out or "").strip() or "invalid"), None
    return False, ("check_error", None), f"invalid_py_rc:{inv_proc.returncode}:{(inv_err or '').strip()}"


class RealHbHostPairExecutor:
    """Executes one Stage 1.5 pair via asynchronous single-task Go hb-host baseline invocations."""

    def __init__(
        self,
        *,
        hb_host: Path,
        arm_scenarios: dict[str, Path],
        harness_hashes: dict[str, str],
        state_root: Path,
        receipts_root: Path,
        extra_secrets: tuple[str, ...] = (),
        strip_env_keys: tuple[str, ...] = (),
        launch_gap_seconds: float = LAUNCH_GAP_SECONDS,
    ) -> None:
        self.hb_host = hb_host
        self.arm_scenarios = arm_scenarios
        self.harness_hashes = harness_hashes
        self.state_root = state_root
        self.receipts_root = receipts_root
        self.extra_secrets = extra_secrets
        self.strip_env_keys = strip_env_keys
        self.launch_gap_seconds = launch_gap_seconds
        self._procs_lock = threading.Lock()
        self._active_procs: set[subprocess.Popen] = set()

    def terminate_active_processes(self) -> None:
        with self._procs_lock:
            active = list(self._active_procs)
        for proc in active:
            _terminate_process_group(proc, grace_seconds=1.5)

    def slot_state_dir(self, pair_id: str, arm: str) -> Path:
        return self.state_root / "slots" / pair_id / arm

    def pre_resolve_slot_plan(self, arm: str, task: str, slot_state: Path) -> str:
        if not _slot_never_started(slot_state):
            raise Stage15Error(f"Refusing to overwrite already-started slot state: {slot_state}")
        if slot_state.exists():
            subprocess.run(["chmod", "-R", "u+w", str(slot_state)], check=False)
            shutil.rmtree(slot_state)
        slot_state.parent.mkdir(parents=True, exist_ok=True)
        arm_scen = self.arm_scenarios[arm]
        expected_h = self.harness_hashes[arm]
        _, prev = run_hb_json(
            self.hb_host,
            "--scenario", str(arm_scen),
            "--state", str(slot_state),
            "plan", "--task", task,
            timeout=120,
        )
        if prev.get("ready") is not True or prev.get("launch_ready") is not True:
            raise Stage15Error(f"Slot plan not launch_ready for {arm}/{task}: {json.dumps(prev, indent=2)}")
        if prev.get("initial_harness") != expected_h:
            raise Stage15Error(
                f"Slot plan 64-char harness hash mismatch on {arm}/{task}: "
                f"got {prev.get('initial_harness')}, expected {expected_h}"
            )
        if (prev.get("scoring") or {}).get("invalid_reruns") != LOCKED_INVALID_RERUNS:
            raise Stage15Error(f"Slot plan invalid_reruns != 0 on {arm}/{task}: {prev.get('scoring')}")
        base_b = (prev.get("budget") or {}).get("baseline") or {}
        if base_b.get("runs") != 1 or base_b.get("max_runs") != 1:
            raise Stage15Error(f"Slot plan baseline budget must be 1 run / 1 max_runs, got {base_b}")
        pid = prev.get("plan_id")
        if not isinstance(pid, str) or not pid:
            raise Stage15Error(f"Missing plan_id from hb-host plan for {arm}/{task}")
        return pid

    def execute_pair(
        self,
        pair_row: dict[str, str],
        slot_uids: dict[str, str],
        on_plans_resolved=None,
        on_pids_launched=None,
        should_abort=None,
    ) -> dict[str, dict[str, object]]:
        pair_id = pair_row["pair_id"]
        task = pair_row["task"]
        first_arm = pair_row["first"]
        second_arm = pair_row["second"]
        arms = (first_arm, second_arm)

        slot_states = {a: self.slot_state_dir(pair_id, a) for a in arms}
        plans: dict[str, str] = {}
        try:
            for a in arms:
                plans[a] = self.pre_resolve_slot_plan(a, task, slot_states[a])
        except Exception as exc:
            err_msg = f"pre_resolve_plan_failed:{exc}"
            failed_out: dict[str, dict[str, object]] = {}
            for a in arms:
                failed_out[a] = {
                    "pair_id": pair_id, "task": task, "arm": a, "run_uid": slot_uids[a],
                    "attempt": 1, "harness_hash": self.harness_hashes[a],
                    "agent_seconds": LOCKED_AGENT_SECONDS, "effort": LOCKED_EFFORT,
                    "plan_schema": LOCKED_PLAN_SCHEMA, "infra_ok": False,
                    "infra_errors": [err_msg], "started_unix": 0.0, "finished_unix": None,
                    "model": None, "admitted": 0, "errors": 0, "successful_responses": 0,
                    "verdict": None, "score": None, "slot_state": str(slot_states[a]),
                }
                atomic_write_json(self.receipts_root / pair_id / a / "slot_receipt.json", failed_out[a], mode=0o644)
            return failed_out

        if should_abort is not None and should_abort():
            for sdir in slot_states.values():
                if _slot_never_started(sdir) and sdir.exists():
                    shutil.rmtree(sdir, ignore_errors=True)
            return {"_aborted_before_launch": {"aborted": True}}

        if on_plans_resolved is not None:
            on_plans_resolved(plans, {a: str(slot_states[a]) for a in arms})

        env = hb_env()
        log_dir = self.receipts_root / pair_id
        log_dir.mkdir(parents=True, exist_ok=True)
        procs: dict[str, subprocess.Popen[str]] = {}
        out_files: dict[str, tuple[Path, Path, object, object]] = {}
        try:
            for idx, a in enumerate(arms):
                if idx == 0 and should_abort is not None and should_abort():
                    for sdir in slot_states.values():
                        if _slot_never_started(sdir) and sdir.exists():
                            shutil.rmtree(sdir, ignore_errors=True)
                    return {"_aborted_before_launch": {"aborted": True}}
                arm_dir = log_dir / a
                arm_dir.mkdir(parents=True, exist_ok=True)
                out_p = arm_dir / "hb_baseline.stdout.json"
                err_p = arm_dir / "hb_baseline.stderr.log"
                fo = out_p.open("w", encoding="utf-8")
                fe = err_p.open("w", encoding="utf-8")
                out_files[a] = (out_p, err_p, fo, fe)
                cmd = [
                    str(self.hb_host), "--json",
                    "--scenario", str(self.arm_scenarios[a]),
                    "--state", str(slot_states[a]),
                    "baseline", "--task", task,
                    "--accept-plan", plans[a],
                ]
                proc = subprocess.Popen(
                    cmd, env=env, stdin=subprocess.DEVNULL,
                    stdout=fo, stderr=fe, text=True, start_new_session=True,
                )
                procs[a] = proc
                with self._procs_lock:
                    self._active_procs.add(proc)
                if on_pids_launched is not None:
                    on_pids_launched({k: p.pid for k, p in procs.items()})
                if idx == 0 and self.launch_gap_seconds > 0:
                    time.sleep(self.launch_gap_seconds)

            rcs = {a: procs[a].wait() for a in arms}
        except BaseException:
            for p in procs.values():
                _terminate_process_group(p, grace_seconds=1.5)
            raise
        finally:
            with self._procs_lock:
                for p in procs.values():
                    self._active_procs.discard(p)
            for _, _, fo, fe in out_files.values():
                try:
                    fo.close()
                except OSError:
                    pass
                try:
                    fe.close()
                except OSError:
                    pass

        results: dict[str, dict[str, object]] = {}
        for a in arms:
            out_p, err_p = out_files[a][0], out_files[a][1]
            stdout_txt = out_p.read_text("utf-8", errors="replace") if out_p.is_file() else ""
            if out_p.is_file():
                san_out = sanitize_gateway_log_text(stdout_txt, extra_secrets=self.extra_secrets)
                if san_out != stdout_txt:
                    atomic_write_bytes(out_p, san_out.encode("utf-8"), mode=0o600)
                stdout_txt = san_out
            if err_p.is_file():
                stderr_txt = err_p.read_text("utf-8", errors="replace")
                san_err = sanitize_gateway_log_text(stderr_txt, extra_secrets=self.extra_secrets)
                if san_err != stderr_txt:
                    atomic_write_bytes(err_p, san_err.encode("utf-8"), mode=0o600)
            results[a] = inspect_real_slot(
                pair_id=pair_id,
                arm=a,
                task=task,
                run_uid=slot_uids[a],
                slot_state=slot_states[a],
                arm_scen=self.arm_scenarios[a],
                expected_64_hash=self.harness_hashes[a],
                baseline_rc=rcs[a],
                baseline_stdout_text=stdout_txt,
            )

        finalize_pair_timestamps_and_persist(
            self.receipts_root,
            results[first_arm],
            results[second_arm],
            extra_secrets=self.extra_secrets,
        )
        return results

    def recover_dispatched_pair(
        self,
        pair_row: dict[str, str],
        pair_entry: dict[str, object],
        *,
        force_rescore: bool = False,
    ) -> tuple[str, dict[str, dict[str, object]] | None, str | None]:
        pair_id = pair_row["pair_id"]
        task = pair_row["task"]
        first_arm, second_arm = pair_row["first"], pair_row["second"]
        arms = (first_arm, second_arm)
        slots_meta = pair_entry.get("slots") if isinstance(pair_entry.get("slots"), dict) else {}
        for a in arms:
            a_meta = slots_meta.get(a) if isinstance(slots_meta, dict) else None
            rec_pid = a_meta.get("pid") if isinstance(a_meta, dict) else None
            if _pid_is_alive(rec_pid):
                return "incomplete_unrecoverable", None, f"dispatched_child_pid_still_running:{a}:pid={rec_pid}"

        slot_uids = {
            a: str(((slots_meta.get(a) if isinstance(slots_meta, dict) else None) or {}).get("run_uid") or f"{pair_id}-{a}-{uuid.uuid4().hex[:12]}")
            for a in arms
        }
        slot_states = {a: self.slot_state_dir(pair_id, a) for a in arms}
        never = {a: _slot_never_started(slot_states[a]) for a in arms}
        if never[first_arm] and never[second_arm]:
            for sdir in slot_states.values():
                if sdir.exists():
                    subprocess.run(["chmod", "-R", "u+w", str(sdir)], check=False)
                    shutil.rmtree(sdir)
            return "reset_pending", None, "neither_side_started"
        if never[first_arm] != never[second_arm]:
            started_arm = second_arm if never[first_arm] else first_arm
            return "incomplete_unrecoverable", None, f"single_side_started_only:{started_arm}"

        run_jsons: dict[str, dict] = {}
        for a in arms:
            rdir = slot_states[a] / "dev/runs/r0001"
            meta_j, m_err = _read_regular_json(rdir / "out/meta.json")
            rj, r_err = _read_regular_json(rdir / "out/logs/agent/hb/run.json")
            uj, u_err = _read_regular_json(rdir / "usage.json")
            if (
                m_err or meta_j is None
                or meta_j.get("isolation_passed") is not True
                or meta_j.get("agent_started") is not True
                or meta_j.get("status") != "finished"
                or meta_j.get("stopped_by_signal") is not None
                or r_err or rj is None
                or u_err or uj is None
                or not (rdir / "out/submission/code").is_dir()
            ):
                act = "infra_failed" if force_rescore else "incomplete_unrecoverable"
                return act, None, f"missing_saved_solver_evidence:{a}"
            st = rj.get("started_unix")
            if not isinstance(st, (int, float)) or isinstance(st, bool) or not math.isfinite(float(st)) or float(st) <= 0:
                act = "infra_failed" if force_rescore else "incomplete_unrecoverable"
                return act, None, f"invalid_saved_started_unix:{a}"
            run_jsons[a] = rj

        skew = abs(float(run_jsons[first_arm]["started_unix"]) - float(run_jsons[second_arm]["started_unix"]))
        if skew > SKEW_STOP_SECONDS:
            return "stopped_skew_limit", {"_meta": {"skew_seconds": round(skew, 6)}}, f"saved_dispatched_pair_skew_gt_30s:{skew:.3f}"

        recovered_slots: dict[str, dict[str, object]] = {}
        both_reused_existing_record = True
        existing_mtimes: list[float] = []
        for a in arms:
            rdir = slot_states[a] / "dev/runs/r0001"
            rec_p = rdir / "record.json"
            met_p = rdir / "score/verify/metrics.json"
            met_j, _ = _read_regular_json(met_p)
            has_clean_existing = (
                not force_rescore
                and rec_p.is_file()
                and met_j is not None
                and met_j.get("evaluation_error") is False
                and met_j.get("status") == "ok"
            )
            if has_clean_existing:
                for cand_ts_p in (rdir / "status.json", rec_p, met_p):
                    if cand_ts_p.is_file():
                        existing_mtimes.append(cand_ts_p.stat().st_mtime)
                recovered_slots[a] = inspect_real_slot(
                    pair_id=pair_id, arm=a, task=task, run_uid=slot_uids[a],
                    slot_state=slot_states[a], arm_scen=self.arm_scenarios[a],
                    expected_64_hash=self.harness_hashes[a],
                    allow_recovered_record=True,
                )
            else:
                both_reused_existing_record = False
                rec_score_dir = self.receipts_root / pair_id / a / "recovered_score"
                ok_sc, rec_verd, sc_err = _run_score_only_on_saved_submission(
                    arm_scen=self.arm_scenarios[a], task=task,
                    run_dir=rdir, dest_score_dir=rec_score_dir,
                    extra_strip_env_keys=self.strip_env_keys,
                )
                if not ok_sc:
                    return "infra_failed", None, f"score_only_recovery_failed:{a}:{sc_err}"
                recovered_slots[a] = inspect_real_slot(
                    pair_id=pair_id, arm=a, task=task, run_uid=slot_uids[a],
                    slot_state=slot_states[a], arm_scen=self.arm_scenarios[a],
                    expected_64_hash=self.harness_hashes[a],
                    allow_recovered_score=True,
                    allow_infra_rescore=force_rescore,
                    recovered_score_dir=rec_score_dir,
                    recovered_verdict=rec_verd,
                )

        preserved_fin = max(existing_mtimes) if (both_reused_existing_record and existing_mtimes) else None
        ok_fin = finalize_pair_timestamps_and_persist(
            self.receipts_root, recovered_slots[first_arm], recovered_slots[second_arm],
            extra_secrets=self.extra_secrets,
            preserved_finished_unix=preserved_fin,
        )
        if not ok_fin:
            return "infra_failed", recovered_slots, f"recovery_infra_check_failed:{pair_id}"
        return "recovered_completed", recovered_slots, None


_HALT_SEVERITY: dict[str, int] = {
    "PAUSED_OPERATOR_SIGNAL": 1,
    "PAUSED_SIMULATED_CRASH": 1,
    "PAUSED_SKEW_GT_5S": 2,
    "PAUSED_INCOMPLETE_UNRECOVERABLE": 3,
    "PAUSED_INFRA_FAILURE": 4,
    "STOPPED_PROTOCOL_SKEW_LIMIT": 5,
}

FIRST_JSONL_FIELDS: tuple[str, ...] = (
    "pair_id", "task", "arm", "run_uid", "attempt", "harness_hash",
    "agent_seconds", "effort", "plan_schema", "infra_ok",
    "started_unix", "finished_unix", "model",
    "admitted", "errors", "successful_responses", "verdict", "score",
)


def project_first_jsonl_row(slot_info: dict[str, object]) -> dict[str, object]:
    return {k: slot_info[k] for k in FIRST_JSONL_FIELDS}


class TwoPoolPairedScheduler:
    """Concurrent two-pool (DSH & Claude) paired scheduler with strict round barriers."""

    def __init__(
        self,
        *,
        schedule_rows: list[dict[str, str]],
        state_path: Path,
        executor,
        mode: str = "formal",
        stop_after_completed_pairs: int | None = None,
    ) -> None:
        self.schedule_rows = list(schedule_rows)
        self.rows_by_id = {r["pair_id"]: r for r in self.schedule_rows}
        self.state_path = state_path
        self.executor = executor
        self.mode = mode
        self.stop_after_completed_pairs = stop_after_completed_pairs
        self._lock = threading.Lock()
        self.halt_event = threading.Event()
        self._pending_signal: int | None = None
        self._forced_interrupt: bool = False
        self.state: dict[str, object] = {}

    def _save_locked(self) -> None:
        self.state["updated_at"] = utc_now_iso()
        atomic_write_json(self.state_path, self.state, mode=0o644)

    def _sync_pending_signal_locked(self) -> bool:
        sig = self._pending_signal
        if sig is None:
            return False
        self._pending_signal = None
        self._trigger_halt_locked(
            "PAUSED_OPERATOR_SIGNAL",
            f"Received signal {sig}; halting new dispatches after in-flight pair settles",
        )
        self._save_locked()
        return True

    def _trigger_halt_locked(self, status: str, reason: str, pair_id: str | None = None) -> None:
        cur = str(self.state.get("scheduler_status") or "RUNNING")
        cur_sev = _HALT_SEVERITY.get(cur, 0)
        new_sev = _HALT_SEVERITY.get(status, 1)
        if new_sev >= cur_sev:
            self.state["scheduler_status"] = status
            self.state["halt_reason"] = reason
            self.state["halt_pair_id"] = pair_id
        self.halt_event.set()

    def _completed_count_locked(self) -> int:
        pairs = self.state["pairs"]  # type: ignore[index]
        return sum(1 for p in pairs.values() if p.get("status") == "completed")  # type: ignore[union-attr]

    def _recompute_late_counts_locked(self) -> dict[str, int]:
        counts = {"DSH": 0, "Claude": 0}
        pairs: dict[str, dict] = self.state["pairs"]  # type: ignore[assignment]
        for pid, pentry in pairs.items():
            if pentry.get("status") in ("completed", "stopped_skew_limit"):
                skew = pentry.get("skew_seconds")
                if isinstance(skew, (int, float)) and float(skew) > SKEW_PAUSE_SECONDS:
                    pool = self.rows_by_id[pid]["pool"]
                    counts[pool] = counts.get(pool, 0) + 1
        self.state["late_counts"] = counts
        return counts

    def _apply_pair_results_locked(
        self,
        row: dict[str, str],
        results: dict[str, dict[str, object]],
    ) -> float | None:
        pair_id = row["pair_id"]
        pool = row["pool"]
        first_arm, second_arm = row["first"], row["second"]
        pairs: dict[str, dict] = self.state["pairs"]  # type: ignore[assignment]
        pentry = pairs[pair_id]
        r1, r2 = results[first_arm], results[second_arm]
        pentry["slots"] = {first_arm: r1, second_arm: r2}

        if r1.get("infra_ok") is not True or r2.get("infra_ok") is not True:
            pentry["status"] = "infra_failed"
            e1 = r1.get("infra_errors") or []
            e2 = r2.get("infra_errors") or []
            reason = f"infra_ok=False on {pair_id}: {first_arm}={e1}, {second_arm}={e2}"
            pentry["failure_reason"] = reason
            self._trigger_halt_locked("PAUSED_INFRA_FAILURE", reason, pair_id)
            self._save_locked()
            return None

        st1, st2 = float(r1["started_unix"]), float(r2["started_unix"])  # type: ignore[arg-type]
        fin_ts = max(float(r1["finished_unix"]), float(r2["finished_unix"]))  # type: ignore[arg-type]
        skew = abs(st1 - st2)
        pentry["started_unix_min"] = min(st1, st2)
        pentry["started_unix_max"] = max(st1, st2)
        pentry["finished_unix"] = fin_ts
        pentry["skew_seconds"] = round(skew, 6)
        pentry["skew_gt_5s"] = skew > SKEW_PAUSE_SECONDS

        if skew > SKEW_STOP_SECONDS:
            pentry["status"] = "stopped_skew_limit"
            late = self._recompute_late_counts_locked()
            reason = f"Protocol skew > 30s on {pair_id}: skew={skew:.3f}s (late_counts={late})"
            self._trigger_halt_locked("STOPPED_PROTOCOL_SKEW_LIMIT", reason, pair_id)
            self._save_locked()
            return None

        pentry["status"] = "completed"
        late = self._recompute_late_counts_locked()
        if late.get(pool, 0) > MAX_LATE_PAIRS_PER_POOL:
            pentry["protocol_late_limit_exceeded"] = True
            reason = (
                f"Pool {pool} exceeded {MAX_LATE_PAIRS_PER_POOL} pairs with start skew > 5s "
                f"at {pair_id} (count={late[pool]}, skew={skew:.3f}s)"
            )
            self._trigger_halt_locked("STOPPED_PROTOCOL_SKEW_LIMIT", reason, pair_id)
            self._save_locked()
            return fin_ts

        if skew > SKEW_PAUSE_SECONDS:
            reason = (
                f"Start skew {skew:.3f}s > 5.0s on {pair_id} (pool={pool} late={late[pool]}/{MAX_LATE_PAIRS_PER_POOL}); "
                "inspect and resume with --ack-skew-pause"
            )
            self._trigger_halt_locked("PAUSED_SKEW_GT_5S", reason, pair_id)
            self._save_locked()
            return fin_ts

        if (
            self.stop_after_completed_pairs is not None
            and self._completed_count_locked() >= self.stop_after_completed_pairs
        ):
            self._trigger_halt_locked(
                "PAUSED_SIMULATED_CRASH",
                f"Simulated interruption after {self._completed_count_locked()} completed pairs",
                pair_id,
            )
        self._save_locked()
        return fin_ts

    def initialize_or_resume(
        self,
        *,
        is_resume: bool,
        ack_skew_pause: bool = False,
        ack_infra_rescore: bool = False,
    ) -> None:
        if not is_resume:
            if self.state_path.exists():
                raise Stage15Error(
                    f"Scheduler state already exists at {self.state_path}; use `resume` instead of `run`"
                )
            pairs_init: dict[str, dict[str, object]] = {}
            for r in self.schedule_rows:
                pairs_init[r["pair_id"]] = {
                    "pair_id": r["pair_id"], "round": r["round"], "pool": r["pool"],
                    "position": int(r["position"]), "task": r["task"], "ip": r["ip"],
                    "first": r["first"], "second": r["second"], "status": "pending",
                    "slots": {},
                }
            self.state = {
                "schema": "stage15-scheduler-v1",
                "mode": self.mode,
                "created_at": utc_now_iso(),
                "updated_at": utc_now_iso(),
                "total_pairs": len(self.schedule_rows),
                "scheduler_status": "RUNNING",
                "halt_reason": None,
                "halt_pair_id": None,
                "late_counts": {"DSH": 0, "Claude": 0},
                "skew_pause_acks": [],
                "infra_rescore_acks": [],
                "round_barriers": {},
                "pairs": pairs_init,
            }
            with self._lock:
                self._save_locked()
            return

        if not self.state_path.is_file():
            raise Stage15Error(f"Missing scheduler state at {self.state_path} for `resume`")
        self.state = json.loads(self.state_path.read_text("utf-8"))
        cur_status = str(self.state.get("scheduler_status") or "")
        if cur_status == "STOPPED_PROTOCOL_SKEW_LIMIT":
            raise Stage15Error(
                f"Cannot resume STOPPED_PROTOCOL_SKEW_LIMIT experiment: {self.state.get('halt_reason')}"
            )
        if cur_status == "PAUSED_INCOMPLETE_UNRECOVERABLE":
            raise Stage15Error(
                f"Refusing automatic resume from {cur_status}: {self.state.get('halt_reason')}"
            )
        if cur_status == "PAUSED_INFRA_FAILURE" and not ack_infra_rescore:
            raise Stage15Error(
                f"Refusing automatic resume from {cur_status} ({self.state.get('halt_reason')}); "
                "if solver submissions/evidence are intact and only verifier infra failed, pass --ack-infra-rescore"
            )

        pairs: dict[str, dict] = self.state["pairs"]  # type: ignore[assignment]
        for pid, pentry in pairs.items():
            pst = pentry.get("status")
            if pst in ("incomplete_unrecoverable", "stopped_skew_limit"):
                raise Stage15Error(f"Refusing resume: pair {pid} is in terminal/unrecoverable status {pst!r}")
            if pst == "infra_failed" and not ack_infra_rescore:
                raise Stage15Error(
                    f"Refusing resume: pair {pid} is in status 'infra_failed' (pass --ack-infra-rescore to re-score intact saved submissions)"
                )

        with self._lock:
            late = self._recompute_late_counts_locked()
            for pool_name, cnt in late.items():
                if cnt > MAX_LATE_PAIRS_PER_POOL:
                    self._trigger_halt_locked(
                        "STOPPED_PROTOCOL_SKEW_LIMIT",
                        f"Pool {pool_name} has {cnt} > {MAX_LATE_PAIRS_PER_POOL} pairs with skew > 5s",
                    )
                    self._save_locked()
                    raise Stage15Error(str(self.state["halt_reason"]))

        if cur_status == "PAUSED_SKEW_GT_5S":
            if not ack_skew_pause:
                raise Stage15Error(
                    f"Scheduler is paused on PAUSED_SKEW_GT_5S ({self.state.get('halt_reason')}); "
                    "inspect logs and pass --ack-skew-pause to resume"
                )
            acks = list(self.state.get("skew_pause_acks") or [])  # type: ignore[arg-type]
            acks.append({"acked_at": utc_now_iso(), "halt_pair_id": self.state.get("halt_pair_id")})
            self.state["skew_pause_acks"] = acks

        if ack_infra_rescore:
            r_acks = list(self.state.get("infra_rescore_acks") or [])  # type: ignore[arg-type]
            r_acks.append({"acked_at": utc_now_iso(), "halt_pair_id": self.state.get("halt_pair_id")})
            self.state["infra_rescore_acks"] = r_acks

        self.halt_event.clear()
        self._pending_signal = None
        self._forced_interrupt = False
        self.state["scheduler_status"] = "RUNNING"
        self.state["halt_reason"] = None
        self.state["halt_pair_id"] = None

        for r in self.schedule_rows:
            pid = r["pair_id"]
            pentry = pairs[pid]
            pst = pentry.get("status")
            if pst not in ("dispatched", "infra_failed"):
                continue
            is_force_rescore = pst == "infra_failed"
            action, rec_slots, reason = self.executor.recover_dispatched_pair(
                r, pentry, force_rescore=is_force_rescore
            )
            with self._lock:
                if action == "reset_pending":
                    pentry["status"] = "pending"
                    pentry["slots"] = {}
                    pentry.pop("dispatched_unix", None)
                    self._save_locked()
                elif action == "recovered_completed" and rec_slots is not None:
                    self._apply_pair_results_locked(r, rec_slots)
                elif action == "stopped_skew_limit":
                    pentry["status"] = "stopped_skew_limit"
                    pentry["failure_reason"] = reason
                    meta_sk = ((rec_slots or {}).get("_meta") or {}).get("skew_seconds")
                    if isinstance(meta_sk, (int, float)):
                        pentry["skew_seconds"] = float(meta_sk)
                        pentry["skew_gt_5s"] = float(meta_sk) > SKEW_PAUSE_SECONDS
                    self._recompute_late_counts_locked()
                    self._trigger_halt_locked("STOPPED_PROTOCOL_SKEW_LIMIT", str(reason), pid)
                    self._save_locked()
                    raise Stage15Error(f"Saved pair {pid} exceeded 30s protocol start skew limit: {reason}")
                elif action == "infra_failed":
                    pentry["status"] = "infra_failed"
                    pentry["failure_reason"] = reason
                    if rec_slots is not None:
                        pentry["slots"] = rec_slots
                    self._trigger_halt_locked("PAUSED_INFRA_FAILURE", str(reason), pid)
                    self._save_locked()
                    raise Stage15Error(f"Pair {pid} failed recovery infra check: {reason}")
                else:
                    pentry["status"] = "incomplete_unrecoverable"
                    pentry["failure_reason"] = reason
                    self._trigger_halt_locked("PAUSED_INCOMPLETE_UNRECOVERABLE", str(reason), pid)
                    self._save_locked()
                    raise Stage15Error(
                        f"Pair {pid} cannot be safely recovered without protocol violation: {reason}"
                    )

        with self._lock:
            self._save_locked()


    def _wait_after_floor(self, floor_ts: float, clock_fn, sleep_fn) -> None:
        if floor_ts <= 0.0:
            return
        while not self.halt_event.is_set() and float(clock_fn()) <= floor_ts:
            sleep_fn(0.001)

    def _run_pool_in_round(
        self,
        round_str: str,
        pool: str,
        rows: list[dict[str, str]],
        round_barrier_unix: float,
        clock_fn,
        sleep_fn,
    ) -> None:
        last_finished = round_barrier_unix
        for row in rows:
            pair_id = row["pair_id"]
            with self._lock:
                pairs: dict[str, dict] = self.state["pairs"]  # type: ignore[assignment]
                pentry = pairs[pair_id]
                if pentry.get("status") == "completed":
                    fin_prev = float(pentry.get("finished_unix") or 0.0)
                    last_finished = max(last_finished, fin_prev)
                    continue
                if self.halt_event.is_set():
                    return
                if (
                    self.stop_after_completed_pairs is not None
                    and self._completed_count_locked() >= self.stop_after_completed_pairs
                ):
                    self._trigger_halt_locked(
                        "PAUSED_SIMULATED_CRASH",
                        f"Simulated interruption after {self._completed_count_locked()} completed pairs",
                        pair_id,
                    )
                    self._save_locked()
                    return

            self._wait_after_floor(max(round_barrier_unix, last_finished), clock_fn, sleep_fn)

            first_arm, second_arm = row["first"], row["second"]
            slot_uids = {
                first_arm: f"{pair_id}-{first_arm}-{uuid.uuid4().hex[:12]}",
                second_arm: f"{pair_id}-{second_arm}-{uuid.uuid4().hex[:12]}",
            }
            with self._lock:
                if self.halt_event.is_set():
                    return
                if (
                    self.stop_after_completed_pairs is not None
                    and self._completed_count_locked() >= self.stop_after_completed_pairs
                ):
                    self._trigger_halt_locked(
                        "PAUSED_SIMULATED_CRASH",
                        f"Simulated interruption after {self._completed_count_locked()} completed pairs",
                        pair_id,
                    )
                    self._save_locked()
                    return
                pairs = self.state["pairs"]  # type: ignore[assignment]
                pentry = pairs[pair_id]
                pentry["status"] = "dispatched"
                pentry["dispatched_unix"] = float(clock_fn())
                pentry["slots"] = {
                    a: {"run_uid": slot_uids[a]} for a in (first_arm, second_arm)
                }
                self._save_locked()

            def _on_plans(plans_map: dict[str, str], states_map: dict[str, str], pid: str = pair_id) -> None:
                with self._lock:
                    pe = self.state["pairs"][pid]  # type: ignore[index]
                    for arm_k, plan_v in plans_map.items():
                        pe["slots"].setdefault(arm_k, {})["plan_id"] = plan_v
                        pe["slots"][arm_k]["slot_state"] = states_map.get(arm_k)
                    self._save_locked()

            def _on_pids(pids_map: dict[str, int], pid: str = pair_id) -> None:
                with self._lock:
                    pe = self.state["pairs"][pid]  # type: ignore[index]
                    for arm_k, child_pid in pids_map.items():
                        pe["slots"].setdefault(arm_k, {})["pid"] = int(child_pid)
                    self._save_locked()

            results = self.executor.execute_pair(
                row,
                slot_uids,
                on_plans_resolved=_on_plans,
                on_pids_launched=_on_pids,
                should_abort=self.halt_event.is_set,
            )
            with self._lock:
                self._sync_pending_signal_locked()
                if self._forced_interrupt:
                    self._trigger_halt_locked(
                        "PAUSED_OPERATOR_SIGNAL",
                        "Forced operator interrupt; active child processes terminated",
                    )
                    self._save_locked()
                    return
                if "_aborted_before_launch" in results:
                    pentry_ab = self.state["pairs"][pair_id]  # type: ignore[index]
                    pentry_ab["status"] = "pending"
                    pentry_ab["slots"] = {}
                    pentry_ab.pop("dispatched_unix", None)
                    self._save_locked()
                    return
                fin_ts = self._apply_pair_results_locked(row, results)
                if fin_ts is not None:
                    last_finished = max(last_finished, fin_ts)
                if self.halt_event.is_set():
                    return

    def run(
        self,
        *,
        install_signal_handlers: bool = False,
        clock_fn=time.time,
        sleep_fn=time.sleep,
    ) -> str:
        if self.halt_event.is_set():
            return str(self.state.get("scheduler_status") or "PAUSED")

        prev_sigint = prev_sigterm = prev_sighup = None
        sig_count = 0

        def _on_sig(signum, _frame):
            nonlocal sig_count
            sig_count += 1
            self._pending_signal = signum
            self.halt_event.set()
            if sig_count >= 2:
                self._forced_interrupt = True
                if hasattr(self.executor, "terminate_active_processes"):
                    self.executor.terminate_active_processes()
                raise KeyboardInterrupt(f"Forced interrupt on repeated signal {signum}")

        if install_signal_handlers and threading.current_thread() is threading.main_thread():
            prev_sigint = signal.signal(signal.SIGINT, _on_sig)
            prev_sigterm = signal.signal(signal.SIGTERM, _on_sig)
            if hasattr(signal, "SIGHUP"):
                prev_sighup = signal.signal(signal.SIGHUP, signal.SIG_IGN)

        try:
            try:
                rounds_map: dict[str, dict[str, list[dict[str, str]]]] = defaultdict(lambda: defaultdict(list))
                round_order: list[str] = []
                for r in self.schedule_rows:
                    rnd = r["round"]
                    if rnd not in round_order:
                        round_order.append(rnd)
                    rounds_map[rnd][r["pool"]].append(r)
                for rnd in round_order:
                    for pool_k in rounds_map[rnd]:
                        rounds_map[rnd][pool_k].sort(key=lambda item: int(item["position"]))

                round_barrier_unix = 0.0
                for rnd in round_order:
                    if self.halt_event.is_set():
                        break
                    pool_names = [p for p in ("DSH", "Claude") if p in rounds_map[rnd]]
                    worker_errors: list[BaseException] = []
                    with ThreadPoolExecutor(max_workers=max(1, len(pool_names))) as pool_exec:
                        futs = [
                            pool_exec.submit(
                                self._run_pool_in_round,
                                rnd, p_name, rounds_map[rnd][p_name],
                                round_barrier_unix, clock_fn, sleep_fn,
                            )
                            for p_name in pool_names
                        ]
                        for fut in futs:
                            try:
                                fut.result()
                            except BaseException as exc:
                                worker_errors.append(exc)

                    with self._lock:
                        self._sync_pending_signal_locked()
                        if self._forced_interrupt:
                            self._trigger_halt_locked(
                                "PAUSED_OPERATOR_SIGNAL",
                                "Forced operator interrupt; active child processes terminated",
                            )
                            self._save_locked()
                            return str(self.state["scheduler_status"])

                    non_interrupt_errors = [e for e in worker_errors if not isinstance(e, KeyboardInterrupt)]
                    if worker_errors and not non_interrupt_errors:
                        if hasattr(self.executor, "terminate_active_processes"):
                            self.executor.terminate_active_processes()
                        with self._lock:
                            self._trigger_halt_locked(
                                "PAUSED_OPERATOR_SIGNAL",
                                "Operator interrupt received during pair execution",
                            )
                            self._save_locked()
                            return str(self.state["scheduler_status"])
                    if non_interrupt_errors:
                        with self._lock:
                            self._trigger_halt_locked(
                                "PAUSED_INFRA_FAILURE",
                                f"Unhandled scheduler worker exception: {non_interrupt_errors[0]}",
                            )
                            self._save_locked()
                        raise Stage15Error(f"Scheduler worker error: {non_interrupt_errors[0]}") from non_interrupt_errors[0]

                    with self._lock:
                        pairs: dict[str, dict] = self.state["pairs"]  # type: ignore[assignment]
                        rnd_rows = [row for p_name in pool_names for row in rounds_map[rnd][p_name]]
                        if not all(pairs[row["pair_id"]].get("status") == "completed" for row in rnd_rows):
                            break
                        round_barrier_unix = max(
                            float(pairs[row["pair_id"]]["finished_unix"]) for row in rnd_rows
                        )
                        barriers = dict(self.state.get("round_barriers") or {})  # type: ignore[arg-type]
                        barriers[rnd] = round_barrier_unix
                        self.state["round_barriers"] = barriers
                        self._save_locked()

                with self._lock:
                    self._sync_pending_signal_locked()
                    pairs = self.state["pairs"]  # type: ignore[assignment]
                    if not self.halt_event.is_set() and all(
                        pairs[r["pair_id"]].get("status") == "completed" for r in self.schedule_rows
                    ):
                        self.state["scheduler_status"] = "COMPLETED"
                        self.state["completed_at"] = utc_now_iso()
                        self._save_locked()
                    return str(self.state["scheduler_status"])
            except KeyboardInterrupt:
                self._forced_interrupt = True
                if hasattr(self.executor, "terminate_active_processes"):
                    self.executor.terminate_active_processes()
                with self._lock:
                    self._sync_pending_signal_locked()
                    self._trigger_halt_locked(
                        "PAUSED_OPERATOR_SIGNAL",
                        "Forced operator interrupt; active child processes terminated",
                    )
                    self._save_locked()
                    return str(self.state["scheduler_status"])
        finally:
            if prev_sigint is not None:
                signal.signal(signal.SIGINT, prev_sigint)
            if prev_sigterm is not None:
                signal.signal(signal.SIGTERM, prev_sigterm)
            if prev_sighup is not None and hasattr(signal, "SIGHUP"):
                signal.signal(signal.SIGHUP, prev_sighup)


class SimulatedPairExecutor:
    """Deterministic zero-cost mock pair executor for Gate 1 (`simulate`) and scheduler tests."""

    def __init__(
        self,
        *,
        receipts_root: Path,
        pair_overrides: dict[str, dict[str, object]] | None = None,
        launch_gap_seconds: float = 0.001,
        work_seconds: float = 0.0015,
        clock_fn=time.time,
        sleep_fn=time.sleep,
    ) -> None:
        self.receipts_root = receipts_root
        self.pair_overrides = dict(pair_overrides or {})
        self.launch_gap_seconds = launch_gap_seconds
        self.work_seconds = work_seconds
        self.clock_fn = clock_fn
        self.sleep_fn = sleep_fn
        self.harness_hashes = {
            arm: str(ARM_SPECS[arm]["prefix"]) + sha256_bytes(f"stage15-sim-{arm}".encode("utf-8"))[:49]
            for arm in ARM_ORDER
        }
        self._exec_lock = threading.Lock()
        self.execution_log: list[tuple[str, str]] = []
        self.recover_handler = None

    def _build_slot(
        self,
        pair_row: dict[str, str],
        arm: str,
        run_uid: str,
        started_unix: float,
        ov: dict[str, object],
    ) -> dict[str, object]:
        rng = random.Random(f"20261228/sim/{pair_row['pair_id']}/{arm}")
        admitted = int(ov.get("admitted", rng.randint(8, 28)))  # type: ignore[arg-type]
        errors = int(ov.get("errors", rng.randint(0, 2)))  # type: ignore[arg-type]
        default_succ = max(1, admitted - errors)
        succ = int(ov.get("successful_responses", default_succ))  # type: ignore[arg-type]
        verdict = str(ov.get("verdict", "valid"))
        base_rate = 0.63 if arm in ("2a", "3a") else 0.45
        default_score: int | None = 1 if rng.random() < base_rate else 0
        score = ov["score"] if "score" in ov else default_score
        model = ov["model"] if "model" in ov else LOCKED_RESPONSE_MODEL
        infra_ok = bool(ov.get("infra_ok", True))
        infra_errors = list(ov.get("infra_errors") or [])  # type: ignore[arg-type]
        return {
            "pair_id": pair_row["pair_id"],
            "task": pair_row["task"],
            "arm": arm,
            "run_uid": run_uid,
            "attempt": 1,
            "harness_hash": str(ov.get("harness_hash", self.harness_hashes[arm])),
            "agent_seconds": LOCKED_AGENT_SECONDS,
            "effort": LOCKED_EFFORT,
            "plan_schema": LOCKED_PLAN_SCHEMA,
            "infra_ok": infra_ok,
            "infra_errors": infra_errors,
            "started_unix": started_unix,
            "finished_unix": None,
            "model": model,
            "admitted": admitted,
            "errors": errors,
            "successful_responses": succ,
            "verdict": verdict,
            "score": score,
            "invalid_reason": ov.get("invalid_reason"),
            "simulation_only": True,
        }

    def execute_pair(
        self,
        pair_row: dict[str, str],
        slot_uids: dict[str, str],
        on_plans_resolved=None,
        on_pids_launched=None,
        should_abort=None,
    ) -> dict[str, dict[str, object]]:
        if should_abort is not None and should_abort():
            return {"_aborted_before_launch": {"aborted": True}}
        pair_id = pair_row["pair_id"]
        first_arm, second_arm = pair_row["first"], pair_row["second"]
        if on_plans_resolved is not None:
            on_plans_resolved(
                {first_arm: f"sim-plan-{pair_id}-{first_arm}", second_arm: f"sim-plan-{pair_id}-{second_arm}"},
                {first_arm: f"sim-state/{pair_id}/{first_arm}", second_arm: f"sim-state/{pair_id}/{second_arm}"},
            )
        if on_pids_launched is not None:
            on_pids_launched({first_arm: 0, second_arm: 0})
        pair_ov = self.pair_overrides.get(pair_id) or {}
        slots_ov: dict[str, dict[str, object]] = pair_ov.get("slots") or {}  # type: ignore[assignment]

        st_first = float(self.clock_fn())
        if "skew_seconds" in pair_ov:
            skew_target = float(pair_ov["skew_seconds"])  # type: ignore[arg-type]
            self.sleep_fn(skew_target)
        elif self.launch_gap_seconds > 0:
            self.sleep_fn(self.launch_gap_seconds)
        st_second = float(self.clock_fn())
        if self.work_seconds > 0:
            self.sleep_fn(self.work_seconds)

        with self._exec_lock:
            self.execution_log.append((pair_id, first_arm))
            self.execution_log.append((pair_id, second_arm))

        r_first = self._build_slot(pair_row, first_arm, slot_uids[first_arm], st_first, slots_ov.get(first_arm) or {})
        r_second = self._build_slot(pair_row, second_arm, slot_uids[second_arm], st_second, slots_ov.get(second_arm) or {})

        max_st = max(st_first, st_second)
        fin_ts = float(self.clock_fn())
        while fin_ts <= max_st:
            self.sleep_fn(0.001)
            fin_ts = float(self.clock_fn())
        if r_first["infra_ok"] is True and r_second["infra_ok"] is True:
            r_first["finished_unix"] = fin_ts
            r_second["finished_unix"] = fin_ts
        for info in (r_first, r_second):
            p_dir = self.receipts_root / pair_id / str(info["arm"])
            atomic_write_json(p_dir / "slot_receipt.json", info, mode=0o644)
        return {first_arm: r_first, second_arm: r_second}

    def recover_dispatched_pair(
        self,
        pair_row: dict[str, str],
        pair_entry: dict[str, object],
        *,
        force_rescore: bool = False,
    ) -> tuple[str, dict[str, dict[str, object]] | None, str | None]:
        if self.recover_handler is not None:
            return self.recover_handler(pair_row, pair_entry, force_rescore=force_rescore)
        return "reset_pending", None, "sim_unstarted_dispatched"


def export_schedule_jsonl(
    state_obj: dict[str, object],
    schedule_rows: list[dict[str, str]],
    out_path: Path,
    *,
    allow_simulation: bool,
) -> int:
    mode = state_obj.get("mode")
    if mode == "simulation" and not allow_simulation:
        raise Stage15Error("Refusing to export simulation state as formal FIRST.jsonl")
    if not allow_simulation and out_path.name == "SIM_FIRST.jsonl":
        raise Stage15Error("Formal export should target FIRST.jsonl, not SIM_FIRST.jsonl")
    if allow_simulation and out_path.name == "FIRST.jsonl":
        raise Stage15Error("Refusing to name simulation output FIRST.jsonl; must use SIM_FIRST.jsonl")

    pairs: dict[str, dict] = state_obj.get("pairs") or {}  # type: ignore[assignment]
    lines: list[str] = []
    seen_uids: set[str] = set()
    for r in schedule_rows:
        pid = r["pair_id"]
        pentry = pairs.get(pid)
        if not pentry or pentry.get("status") != "completed":
            raise Stage15Error(f"Cannot export incomplete pair {pid} (status={pentry.get('status') if pentry else None!r})")
        slots = pentry.get("slots") or {}
        for arm in (r["first"], r["second"]):
            s_info = slots.get(arm)
            if not isinstance(s_info, dict) or s_info.get("infra_ok") is not True:
                raise Stage15Error(f"Missing or infra_ok!=True slot receipt for {pid}/{arm}")
            row_proj = project_first_jsonl_row(s_info)
            uid = str(row_proj["run_uid"])
            if uid in seen_uids:
                raise Stage15Error(f"Duplicate run_uid {uid!r} detected during export")
            seen_uids.add(uid)
            lines.append(json.dumps(row_proj, sort_keys=False))
    expected_slots = len(schedule_rows) * 2
    if len(lines) != expected_slots:
        raise Stage15Error(f"Expected {expected_slots} JSONL lines, got {len(lines)}")
    atomic_write_bytes(out_path, ("\n".join(lines) + "\n").encode("utf-8"), mode=0o644)
    return len(lines)


def default_unilateral_invalid_overrides() -> dict[str, dict[str, object]]:
    return {
        "R1-DSH-17": {
            "slots": {
                "1a": {
                    "verdict": "invalid", "score": None, "model": None,
                    "admitted": 5, "errors": 5, "successful_responses": 0,
                    "invalid_reason": "upstream errors and no successful model response",
                },
                "2a": {
                    "verdict": "valid", "score": 1, "model": LOCKED_RESPONSE_MODEL,
                    "admitted": 16, "errors": 1, "successful_responses": 15,
                },
            }
        },
        "R1-Claude-22": {
            "slots": {
                "3a": {
                    "verdict": "invalid", "score": 0, "model": LOCKED_RESPONSE_MODEL,
                    "admitted": 18, "errors": 2, "successful_responses": 15,
                    "invalid_reason": "in-flight model requests remained unclosed",
                },
                "1c": {
                    "verdict": "valid", "score": 0, "model": LOCKED_RESPONSE_MODEL,
                    "admitted": 14, "errors": 0, "successful_responses": 14,
                },
            }
        },
        "R2-Claude-19": {
            "slots": {
                "1c": {
                    "verdict": "invalid", "score": None, "model": None,
                    "admitted": 3, "errors": 3, "successful_responses": 0,
                    "invalid_reason": "upstream errors and no successful model response",
                },
                "3a": {
                    "verdict": "valid", "score": 1, "model": LOCKED_RESPONSE_MODEL,
                    "admitted": 19, "errors": 1, "successful_responses": 18,
                },
            }
        },
        "R3-DSH-29": {
            "slots": {
                "2a": {
                    "verdict": "invalid", "score": 0, "model": LOCKED_RESPONSE_MODEL,
                    "admitted": 21, "errors": 4, "successful_responses": 16,
                    "invalid_reason": "in-flight model requests remained unclosed",
                },
                "1a": {
                    "verdict": "valid", "score": 1, "model": LOCKED_RESPONSE_MODEL,
                    "admitted": 12, "errors": 0, "successful_responses": 12,
                },
            }
        },
    }


def cmd_simulate(args: argparse.Namespace) -> int:
    sim_out_raw = (
        Path(args.sim_out).expanduser()
        if getattr(args, "sim_out", None)
        else Path(tempfile.gettempdir()) / f"hb_stage15_sim_{int(time.time())}_{os.getpid()}"
    )
    dirs = validate_isolated_directories(
        {
            "sim_out": sim_out_raw,
            "exp_root": getattr(args, "exp_root", None),
            "state_root": getattr(args, "state_root", None),
            "cvdp_data_root": getattr(args, "cvdp_data_root", None),
        },
        s1_exp_root=getattr(args, "s1_exp_root", None),
        s1_state_root=getattr(args, "s1_state_root", None),
    )
    sim_out = dirs["sim_out"]
    for formal_marker in (
        "FIRST.jsonl",
        "STAGE15_PREFLIGHT.json",
        "PRELAUNCH_ACCEPTANCE.json",
        "PRELAUNCH_ACCEPTANCE.md",
    ):
        if (sim_out / formal_marker).exists():
            raise Stage15Error(f"Refusing simulation into directory containing formal {formal_marker}: {sim_out}")
    if getattr(args, "clean_sim", False) and sim_out.exists():
        _assert_safe_clean_target(sim_out, forbid_formal_markers=True)
        shutil.rmtree(sim_out)
    if (sim_out / "scheduler_state.json").exists():
        raise Stage15Error(f"Simulation state already exists at {sim_out}; pass --clean-sim or a fresh --sim-out")

    sim_out.mkdir(parents=True, exist_ok=True)
    print("=== [Gate 1: 1/4] Verifying Frozen Bundle & Running stage15.py check ===")
    chk = run_stage15_py("check", repo_root=REPO_ROOT)
    print(f"  [ok] {chk.stdout.strip()}")
    rows = load_frozen_schedule()

    atomic_write_json(
        sim_out / "SIMULATION_ONLY.json",
        {
            "simulation_only": True,
            "not_formal_evidence": True,
            "created_at": utc_now_iso(),
            "schedule_sha256": LOCKED_SCHEDULE_SHA256,
        },
    )

    executor = SimulatedPairExecutor(
        receipts_root=sim_out / "sim_receipts",
        pair_overrides=default_unilateral_invalid_overrides(),
    )
    state_p = sim_out / "scheduler_state.json"

    print("=== [Gate 1: 2/4] Phase 1: Two-Pool Concurrent Simulation with Mid-Run Interruption (~90 pairs) ===")
    sched1 = TwoPoolPairedScheduler(
        schedule_rows=rows,
        state_path=state_p,
        executor=executor,
        mode="simulation",
        stop_after_completed_pairs=90,
    )
    sched1.initialize_or_resume(is_resume=False)
    st1 = sched1.run()
    comp1 = sum(1 for p in sched1.state["pairs"].values() if p.get("status") == "completed")  # type: ignore[index,union-attr]
    if st1 != "PAUSED_SIMULATED_CRASH" or not (90 <= comp1 < 408):
        raise Stage15Error(f"Expected mid-run simulated crash around 90 pairs, got status={st1}, completed={comp1}")
    print(f"  [ok] interrupted cleanly at {comp1}/408 completed pairs ({len(executor.execution_log)} slots executed)")

    print("=== [Gate 1: 3/4] Phase 2: Resuming From Persistent Journal to 408 Pairs (Unilateral Invalids Active) ===")
    sched2 = TwoPoolPairedScheduler(
        schedule_rows=rows,
        state_path=state_p,
        executor=executor,
        mode="simulation",
        stop_after_completed_pairs=None,
    )
    sched2.initialize_or_resume(is_resume=True)
    st2 = sched2.run()
    if st2 != "COMPLETED":
        raise Stage15Error(f"Simulation resume did not complete cleanly: status={st2}, reason={sched2.state.get('halt_reason')}")
    if len(executor.execution_log) != 816 or len(set(executor.execution_log)) != 816:
        raise Stage15Error(
            f"Expected exact 816 unique slot executions with 0 duplicates/retries, "
            f"got total={len(executor.execution_log)}, unique={len(set(executor.execution_log))}"
        )
    print("  [ok] resumed to 408/408 pairs (816/816 unique slot executions, 0 duplicates, 0 retries)")

    sim_first_p = sim_out / "SIM_FIRST.jsonl"
    n_lines = export_schedule_jsonl(sched2.state, rows, sim_first_p, allow_simulation=True)
    print(f"=== [Gate 1: 4/4] Auditing {sim_first_p} ({n_lines} lines) with stage15.py analyze ===")
    an = run_stage15_py("analyze", str(sim_first_p), repo_root=REPO_ROOT)
    print(an.stdout.rstrip())
    print(f"SIMULATION_ONLY output directory: {sim_out}")
    print("GATE1_SIMULATION_PASSED: YES")
    return 0


def _build_prelaunch_markdown(doc: dict[str, object]) -> str:
    ready_str = str(doc["ready_for_formal_run"])
    pf = doc["preflight_provenance"]  # type: ignore[index]
    hashes: dict[str, str] = pf["harness_hashes"]  # type: ignore[index]
    imgs: dict[str, str] = pf["docker_images"]  # type: ignore[index]
    hb: dict[str, object] = pf["hb_host"]  # type: ignore[index]
    lines = [
        "# Stage 1.5 Pre-Launch Acceptance Report (Gate 2 Smoke)",
        "",
        f"- **Timestamp**: `{doc['created_at']}`",
        f"- **Bound `STAGE15_PREFLIGHT.json` SHA-256**: `{doc.get('preflight_sha256')}`",
        f"- **Schedule SHA-256**: `{pf['schedule_sha256']}`",
        f"- **Split SHA-256**: `{pf['split_sha256']}`",
        f"- **Git HEAD**: `{pf['git'].get('git_head')}` (locked base `{LOCKED_BASE_COMMIT}`)",
        f"- **hb-host**: `{hb.get('path')}` (version `{hb.get('version')}`, sha256 `{hb.get('sha256')}`)",
        f"- **Docker Images**: `sim={imgs.get('sim')}`, `dsh={imgs.get('dsh')}`, `claude={imgs.get('claude')}`",
        "",
        "## Verified 64-Char Stage 1 Frozen Harness Hashes",
    ]
    for arm in ARM_ORDER:
        lines.append(f"- **{arm.upper()}**: `{hashes[arm]}`")
    lines.extend(["", "## 4-Run Concurrent Practice Smoke Results"])
    for prow in doc["smoke_pairs"]:  # type: ignore[index]
        lines.append(
            f"- **{prow['pair_id']}** (`{prow['pool']}`, task `{prow['task']}`): "
            f"status=`{prow['status']}`, start_skew=`{prow['skew_seconds']}s` (<= 5.0s: `{prow['skew_ok']}`)"
        )
        for arm_k, srow in prow["arms"].items():
            lines.append(
                f"  - `{arm_k}` (`{srow['run_uid']}`): model=`{srow['model']}`, effort=`{srow['effort']}`, "
                f"admitted=`{srow['admitted']}`, succ=`{srow['successful_responses']}`, errors=`{srow['errors']}`, "
                f"verdict=`{srow['verdict']}`, score=`{srow['score']}`, artifacts_ok=`{srow['artifacts_retrievable']}`"
            )
    if doc["failures"]:  # type: ignore[index]
        lines.extend(["", "## Gate 2 Failures"])
        for fail_msg in doc["failures"]:  # type: ignore[index]
            lines.append(f"- {fail_msg}")
    cmds: dict[str, str] = doc["commands"]  # type: ignore[index]
    paths: dict[str, str] = doc["paths"]  # type: ignore[index]
    lines.extend([
        "",
        "## Isolated Paths & Exact Commands",
        f"- **Formal `--exp-root`**: `{paths['exp_root']}`",
        f"- **Formal `--state-root`**: `{paths['state_root']}`",
        f"- **Formal `--cvdp-data-root`**: `{paths['cvdp_data_root']}`",
        f"- **Isolated `--smoke-root`**: `{paths['smoke_root']}`",
        f"- **Isolated `--smoke-state-root`**: `{paths['smoke_state_root']}`",
        f"- **Exact Formal Launch Command**: `{cmds['formal_run']}`",
        f"- **Exact Formal Resume Command**: `{cmds['formal_resume']}`",
        "",
        f"READY_FOR_FORMAL_RUN: {ready_str}",
        "",
    ])
    return "\n".join(lines)


def _load_and_verify_preflight(exp_root_raw: str | Path, args: argparse.Namespace) -> tuple[dict, Path, Path, Path]:
    exp_p = Path(exp_root_raw).expanduser().resolve()
    pf_path = exp_p / "STAGE15_PREFLIGHT.json"
    if not pf_path.is_file():
        raise Stage15Error(f"Missing STAGE15_PREFLIGHT.json under {exp_p}; run `preflight` first")
    pf = json.loads(pf_path.read_text("utf-8"))
    if pf.get("schedule_sha256") != LOCKED_SCHEDULE_SHA256 or pf.get("split_sha256") != LOCKED_SPLIT_SHA256:
        raise Stage15Error("STAGE15_PREFLIGHT.json has mismatched schedule or split SHA-256")
    pf_paths = pf.get("paths") or {}
    state_raw = getattr(args, "state_root", None) or pf_paths.get("state_root")
    data_raw = getattr(args, "cvdp_data_root", None) or pf_paths.get("cvdp_data_root")
    s1_exp_raw = getattr(args, "s1_exp_root", None) or pf_paths.get("s1_exp_root")
    s1_state_raw = getattr(args, "s1_state_root", None) or pf_paths.get("s1_state_root")
    if not state_raw or not data_raw:
        raise Stage15Error("Missing state_root or cvdp_data_root in arguments and STAGE15_PREFLIGHT.json")

    dirs = validate_isolated_directories(
        {"exp_root": exp_p, "state_root": state_raw, "cvdp_data_root": data_raw},
        s1_exp_root=s1_exp_raw,
        s1_state_root=s1_state_raw,
    )
    if str(dirs["state_root"]) != str(Path(pf_paths["state_root"]).resolve(strict=False)):
        raise Stage15Error(
            f"--state-root {dirs['state_root']} does not match STAGE15_PREFLIGHT.json ({pf_paths['state_root']})"
        )
    if str(dirs["cvdp_data_root"]) != str(Path(pf_paths["cvdp_data_root"]).resolve(strict=False)):
        raise Stage15Error(
            f"--cvdp-data-root {dirs['cvdp_data_root']} does not match STAGE15_PREFLIGHT.json ({pf_paths['cvdp_data_root']})"
        )
    locked = pf.get("locked_parameters") or {}
    req_url_env = getattr(args, "url_env", None)
    req_key_env = getattr(args, "key_env", None)
    if req_url_env and req_url_env != locked.get("url_env"):
        raise Stage15Error(
            f"--url-env {req_url_env!r} differs from STAGE15_PREFLIGHT.json ({locked.get('url_env')!r}); re-run preflight"
        )
    if req_key_env and req_key_env != locked.get("key_env"):
        raise Stage15Error(
            f"--key-env {req_key_env!r} differs from STAGE15_PREFLIGHT.json ({locked.get('key_env')!r}); re-run preflight"
        )
    hb_info = pf.get("hb_host") or {}
    hb_host = (
        Path(args.hb_host).expanduser().resolve()
        if getattr(args, "hb_host", None)
        else Path(str(hb_info.get("path", ""))).resolve()
    )
    if not hb_host.is_file() or not os.access(hb_host, os.X_OK):
        raise Stage15Error(f"Missing executable hb-host binary at {hb_host}")
    if sha256_file(hb_host) != hb_info.get("sha256"):
        raise Stage15Error(
            f"hb-host binary SHA-256 changed since preflight: got {sha256_file(hb_host)}, expected {hb_info.get('sha256')}"
        )
    hashes = pf.get("harness_hashes") or {}
    arms_pf = pf.get("arms") or {}
    for arm in ARM_ORDER:
        h = hashes.get(arm)
        if not isinstance(h, str) or not HEX64_RE.fullmatch(h) or not h.startswith(str(ARM_SPECS[arm]["prefix"])):
            raise Stage15Error(f"Invalid 64-char harness hash for {arm} in STAGE15_PREFLIGHT.json: {h!r}")
        arm_entry = arms_pf.get(arm) or {}
        sdir = Path(str(arm_entry.get("scenario_dir", "")))
        exp_scripts: dict[str, str] = arm_entry.get("script_sha256") or {}
        if not sdir.is_dir() or not exp_scripts:
            raise Stage15Error(f"Missing formal scenario directory or script hashes for arm {arm}: {sdir}")
        for rel_f, want_f_sha in exp_scripts.items():
            fp = sdir / rel_f
            if not fp.is_file() or sha256_file(fp) != want_f_sha:
                raise Stage15Error(
                    f"Formal scenario file tampered/mismatch after preflight on arm {arm}: {fp}"
                )
    return pf, dirs["exp_root"], dirs["state_root"], dirs["cvdp_data_root"]


def cmd_smoke(args: argparse.Namespace) -> int:
    if not args.exp_root:
        raise Stage15Error("smoke requires --exp-root (pointing to preflighted Stage 1.5 exp_root)")
    pf, exp_root, state_root, cvdp_data_root = _load_and_verify_preflight(args.exp_root, args)
    pf_paths = pf["paths"]
    smoke_root_raw = (
        Path(args.smoke_root).expanduser()
        if getattr(args, "smoke_root", None)
        else exp_root.parent / f"{exp_root.name}_smoke"
    )
    smoke_state_raw = (
        Path(args.smoke_state_root).expanduser()
        if getattr(args, "smoke_state_root", None)
        else state_root.parent / f"{state_root.name}_smoke"
    )
    dirs = validate_isolated_directories(
        {
            "exp_root": exp_root,
            "state_root": state_root,
            "cvdp_data_root": cvdp_data_root,
            "smoke_root": smoke_root_raw,
            "smoke_state_root": smoke_state_raw,
        },
        s1_exp_root=pf_paths.get("s1_exp_root"),
        s1_state_root=pf_paths.get("s1_state_root"),
    )
    smoke_root, smoke_state_root = dirs["smoke_root"], dirs["smoke_state_root"]

    if getattr(args, "clean_smoke", False):
        for s_p in (smoke_root, smoke_state_root):
            if s_p.exists():
                _assert_safe_clean_target(s_p, forbid_formal_markers=True)
                subprocess.run(["chmod", "-R", "u+w", str(s_p)], check=False)
                shutil.rmtree(s_p)
    elif (smoke_root / "scheduler_state.json").exists() or (smoke_state_root / "slots").exists():
        raise Stage15Error(
            f"Smoke directories already populated ({smoke_root} / {smoke_state_root}); "
            "pass --clean-smoke or fresh --smoke-root / --smoke-state-root"
        )

    locked = pf["locked_parameters"]
    url_env, key_env = detect_model_env(
        locked.get("url_env"),
        locked.get("key_env"),
        require_set=True,
    )
    extra_secrets = tuple(
        v for v in (os.environ.get(key_env, ""), os.environ.get("ANTHROPIC_AUTH_TOKEN", ""), os.environ.get("SSAP_UPSTREAM_KEY", ""))
        if v
    )
    hb_host = Path(args.hb_host).expanduser().resolve() if args.hb_host else Path(pf["hb_host"]["path"]).resolve()

    if str(REPO_ROOT / "tools") not in sys.path:
        sys.path.insert(0, str(REPO_ROOT / "tools"))
    from cvdp_matrix.builder import load_cvdp_split
    practice_24, _, groups = load_cvdp_split(REPO_ROOT, LOCKED_TASKSET)
    smoke_practice = list(SMOKE_TASKS)
    smoke_placeholder_side = [t for t in practice_24 if t not in SMOKE_TASKS]

    print("=== [Gate 2 Smoke: 1/3] Assembling & Qualifying 4 Isolated Practice Smoke Scenarios ===")
    smoke_root.mkdir(parents=True, exist_ok=True)
    smoke_state_root.mkdir(parents=True, exist_ok=True)
    smoke_scenarios: dict[str, Path] = {}
    harness_hashes: dict[str, str] = dict(pf["harness_hashes"])
    smoke_script_hashes: dict[str, dict[str, str]] = {}
    for arm in ARM_ORDER:
        h_src = Path(pf["arms"][arm]["frozen_harness_source"])
        scen_dir = smoke_root / "arms" / arm / "scenario"
        qual_dir = smoke_state_root / "smoke_qual" / arm
        smoke_script_hashes[arm] = assemble_and_lock_arm_scenario(
            scen_dir,
            arm=arm,
            practice_ids=smoke_practice,
            exam_ids=smoke_placeholder_side,
            groups=groups,
            cvdp_data_root=cvdp_data_root,
            hb_host=hb_host,
            harness_src=h_src,
            url_env=url_env,
            key_env=key_env,
            repo_root=REPO_ROOT,
        )
        qualify_arm_scenario_and_verify_hash(
            hb_host, scen_dir, qual_dir, arm=arm, expected_64_hash=harness_hashes[arm]
        )
        smoke_scenarios[arm] = scen_dir
        print(f"  [ok] smoke arm {arm}: 64-char frozen hash verified ({harness_hashes[arm][:16]}...)")

    print("=== [Gate 2 Smoke: 2/3] Launching 2 Concurrent Pairs (4 Real Runs on dual_port_memory_0001 & _0004) ===")
    executor = RealHbHostPairExecutor(
        hb_host=hb_host,
        arm_scenarios=smoke_scenarios,
        harness_hashes=harness_hashes,
        state_root=smoke_state_root,
        receipts_root=smoke_root / "receipts",
        extra_secrets=extra_secrets,
        strip_env_keys=(url_env, key_env),
    )
    sched = TwoPoolPairedScheduler(
        schedule_rows=list(SMOKE_PAIR_ROWS),
        state_path=smoke_root / "scheduler_state.json",
        executor=executor,
        mode="smoke",
    )
    sched.initialize_or_resume(is_resume=False)
    sched_status = sched.run(install_signal_handlers=True)

    print("=== [Gate 2 Smoke: 3/3] Auditing Gate 2 Acceptance Invariants ===")
    failures: list[str] = []
    if sched_status != "COMPLETED":
        failures.append(f"smoke_scheduler_status={sched_status} ({sched.state.get('halt_reason')})")

    pairs_map: dict[str, dict] = sched.state.get("pairs") or {}  # type: ignore[assignment]
    smoke_pairs_report: list[dict[str, object]] = []
    for s_row in SMOKE_PAIR_ROWS:
        pid = s_row["pair_id"]
        pe = pairs_map.get(pid) or {}
        skew_val = pe.get("skew_seconds")
        skew_ok = isinstance(skew_val, (int, float)) and float(skew_val) <= SKEW_PAUSE_SECONDS
        if not skew_ok:
            failures.append(f"{pid}: start skew {skew_val!r} > {SKEW_PAUSE_SECONDS}s (or missing)")
        arms_rep: dict[str, dict[str, object]] = {}
        slots_obj = pe.get("slots") or {}
        for arm_k in (s_row["first"], s_row["second"]):
            si = slots_obj.get(arm_k) or {}
            arch = si.get("archived_artifacts") or {}
            req_keys = ("sanitized_model_requests", "meta.json", "run.json", "usage.json", "record.json", "metrics.json", "summary.log", "ledger.jsonl")
            files_ok = (
                isinstance(arch, dict)
                and all(isinstance(arch.get(k), str) and Path(arch[k]).is_file() for k in req_keys)
                and isinstance(arch.get("submission_dir"), str)
                and Path(arch["submission_dir"]).is_dir()
            )
            if si.get("infra_ok") is not True:
                failures.append(f"{pid}/{arm_k}: infra_ok={si.get('infra_ok')} errors={si.get('infra_errors')}")
            if si.get("model") != LOCKED_RESPONSE_MODEL:
                failures.append(f"{pid}/{arm_k}: response model {si.get('model')!r} != {LOCKED_RESPONSE_MODEL!r}")
            if si.get("effort") != LOCKED_EFFORT:
                failures.append(f"{pid}/{arm_k}: effort {si.get('effort')!r} != {LOCKED_EFFORT!r}")
            if int(si.get("successful_responses") or 0) < 1:
                failures.append(f"{pid}/{arm_k}: successful_responses={si.get('successful_responses')} < 1")
            if si.get("verdict") not in ("valid", "invalid"):
                failures.append(f"{pid}/{arm_k}: missing verdict {si.get('verdict')!r}")
            if not files_ok:
                failures.append(f"{pid}/{arm_k}: one or more archived/raw artifacts missing on disk")
            arms_rep[arm_k] = {
                "run_uid": si.get("run_uid"),
                "infra_ok": si.get("infra_ok"),
                "model": si.get("model"),
                "effort": si.get("effort"),
                "admitted": si.get("admitted"),
                "successful_responses": si.get("successful_responses"),
                "errors": si.get("errors"),
                "verdict": si.get("verdict"),
                "score": si.get("score"),
                "started_unix": si.get("started_unix"),
                "finished_unix": si.get("finished_unix"),
                "artifacts_retrievable": files_ok,
            }
        smoke_pairs_report.append({
            "pair_id": pid,
            "pool": s_row["pool"],
            "task": s_row["task"],
            "status": pe.get("status"),
            "skew_seconds": skew_val,
            "skew_ok": skew_ok,
            "arms": arms_rep,
        })

    gate_passed = len(failures) == 0
    py_cmd = find_python312()
    runner_p = Path(__file__).resolve()
    base_cli = (
        f'"{py_cmd}" -B "{runner_p}" '
        f'--exp-root "{exp_root}" --state-root "{state_root}" --cvdp-data-root "{cvdp_data_root}"'
    )
    preflight_sha256 = sha256_file(exp_root / "STAGE15_PREFLIGHT.json")
    acceptance_doc: dict[str, object] = {
        "schema": "stage15-prelaunch-acceptance-v1",
        "created_at": utc_now_iso(),
        "preflight_sha256": preflight_sha256,
        "gate_passed": gate_passed,
        "ready_for_formal_run": "YES" if gate_passed else "NO",
        "failures": failures,
        "paths": {
            "exp_root": str(exp_root),
            "state_root": str(state_root),
            "cvdp_data_root": str(cvdp_data_root),
            "smoke_root": str(smoke_root),
            "smoke_state_root": str(smoke_state_root),
        },
        "commands": {
            "formal_run": f"{base_cli} run",
            "formal_resume": f"{base_cli} resume",
        },
        "preflight_provenance": {
            "schedule_sha256": pf["schedule_sha256"],
            "split_sha256": pf["split_sha256"],
            "git": pf["git"],
            "hb_host": pf["hb_host"],
            "docker_images": pf["docker_images"],
            "harness_hashes": harness_hashes,
            "formal_arm_script_sha256": {a: pf["arms"][a]["script_sha256"] for a in ARM_ORDER},
            "smoke_arm_script_sha256": smoke_script_hashes,
        },
        "smoke_pairs": smoke_pairs_report,
    }
    acc_json_p = exp_root / "PRELAUNCH_ACCEPTANCE.json"
    acc_md_p = exp_root / "PRELAUNCH_ACCEPTANCE.md"
    md_text = _build_prelaunch_markdown(acceptance_doc)
    atomic_write_json(acc_json_p, acceptance_doc, mode=0o644)
    atomic_write_bytes(acc_md_p, md_text.encode("utf-8"), mode=0o644)
    print("\n" + md_text)
    return 0 if gate_passed else 2


def _execute_formal_run_or_resume(args: argparse.Namespace, *, is_resume: bool) -> int:
    if not args.exp_root:
        raise Stage15Error(f"{'resume' if is_resume else 'run'} requires --exp-root")
    pf, exp_root, state_root, _ = _load_and_verify_preflight(args.exp_root, args)
    acc_p = exp_root / "PRELAUNCH_ACCEPTANCE.json"
    if not acc_p.is_file():
        raise Stage15Error(f"Missing {acc_p}; Gate 2 `smoke` must pass before formal execution")
    acc = json.loads(acc_p.read_text("utf-8"))
    pf_sha_now = sha256_file(exp_root / "STAGE15_PREFLIGHT.json")
    if acc.get("preflight_sha256") != pf_sha_now:
        raise Stage15Error(
            f"PRELAUNCH_ACCEPTANCE.json preflight_sha256 ({acc.get('preflight_sha256')!r}) does not match "
            f"current STAGE15_PREFLIGHT.json ({pf_sha_now}); re-run Gate 2 `smoke`"
        )
    if acc.get("gate_passed") is not True or acc.get("ready_for_formal_run") != "YES":
        raise Stage15Error(f"Gate 2 smoke did not pass in {acc_p} (READY_FOR_FORMAL_RUN={acc.get('ready_for_formal_run')!r})")

    locked = pf["locked_parameters"]
    url_env, key_env = detect_model_env(
        locked.get("url_env"),
        locked.get("key_env"),
        require_set=True,
    )
    extra_secrets = tuple(
        v for v in (os.environ.get(key_env, ""), os.environ.get("ANTHROPIC_AUTH_TOKEN", ""), os.environ.get("SSAP_UPSTREAM_KEY", ""))
        if v
    )
    hb_host = Path(args.hb_host).expanduser().resolve() if args.hb_host else Path(pf["hb_host"]["path"]).resolve()
    arm_scenarios: dict[str, Path] = {}
    for arm in ARM_ORDER:
        sdir = Path(pf["arms"][arm]["scenario_dir"])
        if not (sdir / "scenario.json").is_file():
            raise Stage15Error(f"Missing formal scenario directory for arm {arm}: {sdir}")
        arm_scenarios[arm] = sdir
    harness_hashes: dict[str, str] = dict(pf["harness_hashes"])

    run_stage15_py("check", repo_root=REPO_ROOT)
    rows = load_frozen_schedule()
    executor = RealHbHostPairExecutor(
        hb_host=hb_host,
        arm_scenarios=arm_scenarios,
        harness_hashes=harness_hashes,
        state_root=state_root,
        receipts_root=exp_root / "receipts",
        extra_secrets=extra_secrets,
        strip_env_keys=(url_env, key_env),
    )
    sched = TwoPoolPairedScheduler(
        schedule_rows=rows,
        state_path=exp_root / "scheduler_state.json",
        executor=executor,
        mode="formal",
    )
    sched.initialize_or_resume(
        is_resume=is_resume,
        ack_skew_pause=bool(getattr(args, "ack_skew_pause", False)),
        ack_infra_rescore=bool(getattr(args, "ack_infra_rescore", False)),
    )
    final_status = sched.run(install_signal_handlers=True)
    if final_status != "COMPLETED":
        sys.stderr.write(
            f"Stage 1.5 scheduler exited in state {final_status}: {sched.state.get('halt_reason')}\n"
        )
        return 2

    first_p = exp_root / "FIRST.jsonl"
    n_lines = export_schedule_jsonl(sched.state, rows, first_p, allow_simulation=False)
    print(f"Exported {n_lines} formal slots to {first_p}. Running stage15.py analyze...")
    an = run_stage15_py("analyze", str(first_p), repo_root=REPO_ROOT)
    print(an.stdout.rstrip())
    return 0


def cmd_run(args: argparse.Namespace) -> int:
    return _execute_formal_run_or_resume(args, is_resume=False)


def cmd_resume(args: argparse.Namespace) -> int:
    return _execute_formal_run_or_resume(args, is_resume=True)


def cmd_export_first(args: argparse.Namespace) -> int:
    if not args.exp_root:
        raise Stage15Error("export-first requires --exp-root")
    exp_raw = Path(args.exp_root).expanduser()
    pf_p = exp_raw.resolve(strict=False) / "STAGE15_PREFLIGHT.json"
    s1_exp_raw = getattr(args, "s1_exp_root", None)
    s1_state_raw = getattr(args, "s1_state_root", None)
    if pf_p.is_file():
        pf_paths = (json.loads(pf_p.read_text("utf-8")).get("paths") or {})
        s1_exp_raw = s1_exp_raw or pf_paths.get("s1_exp_root")
        s1_state_raw = s1_state_raw or pf_paths.get("s1_state_root")

    dirs_to_check: dict[str, str | Path | None] = {"exp_root": exp_raw}
    out_raw = Path(args.out).expanduser() if getattr(args, "out", None) else None
    if out_raw is not None:
        exp_lex, exp_res = _norm_variants(exp_raw)
        out_lex, out_res = _norm_variants(out_raw)
        if not (out_lex.is_relative_to(exp_lex) and out_res.is_relative_to(exp_res)):
            dirs_to_check["export_out"] = out_raw
    checked = validate_isolated_directories(
        dirs_to_check,
        s1_exp_root=s1_exp_raw,
        s1_state_root=s1_state_raw,
    )
    exp_root = checked["exp_root"]
    state_p = exp_root / "scheduler_state.json"
    if not state_p.is_file():
        raise Stage15Error(f"Missing formal scheduler_state.json at {state_p}")
    state_obj = json.loads(state_p.read_text("utf-8"))
    rows = load_frozen_schedule()
    out_p = checked["export_out"] if "export_out" in checked else (
        out_raw.resolve(strict=False) if out_raw is not None else (exp_root / "FIRST.jsonl")
    )
    n_lines = export_schedule_jsonl(state_obj, rows, out_p, allow_simulation=False)
    an = run_stage15_py("analyze", str(out_p), repo_root=REPO_ROOT)
    print(f"Exported {n_lines} formal rows to {out_p}")
    print(an.stdout.rstrip())
    return 0


def cmd_status(args: argparse.Namespace) -> int:
    if not args.exp_root:
        raise Stage15Error("status requires --exp-root")
    exp_root = Path(args.exp_root).expanduser().resolve()
    pf_ok = (exp_root / "STAGE15_PREFLIGHT.json").is_file()
    acc_p = exp_root / "PRELAUNCH_ACCEPTANCE.json"
    acc_ready = json.loads(acc_p.read_text("utf-8")).get("ready_for_formal_run") if acc_p.is_file() else "NOT_RUN"
    state_p = exp_root / "scheduler_state.json"

    round_pool_done: dict[str, dict[str, int]] = {r: {"DSH": 0, "Claude": 0} for r in ("1", "2", "3")}
    arm_done: dict[str, int] = {a: 0 for a in ARM_ORDER}
    arm_invalid: dict[str, int] = {a: 0 for a in ARM_ORDER}
    arm_errors: dict[str, int] = {a: 0 for a in ARM_ORDER}
    arm_admitted: dict[str, int] = {a: 0 for a in ARM_ORDER}
    pool_max_skew: dict[str, float] = {"DSH": 0.0, "Claude": 0.0}
    pool_late: dict[str, int] = {"DSH": 0, "Claude": 0}
    pool_gt30: dict[str, int] = {"DSH": 0, "Claude": 0}
    active_pairs: list[str] = []
    failed_pairs: list[str] = []
    sched_health = "NOT_STARTED"
    halt_reason = None

    if state_p.is_file():
        st = json.loads(state_p.read_text("utf-8"))
        sched_health = str(st.get("scheduler_status") or "UNKNOWN")
        halt_reason = st.get("halt_reason")
        pairs: dict[str, dict] = st.get("pairs") or {}
        for pid, pe in pairs.items():
            pst = pe.get("status")
            rnd = str(pe.get("round") or "")
            pool = str(pe.get("pool") or "")
            if pst == "dispatched":
                active_pairs.append(pid)
            elif pst in ("infra_failed", "incomplete_unrecoverable", "stopped_skew_limit"):
                failed_pairs.append(f"{pid}:{pst}")
            if pst in ("completed", "stopped_skew_limit"):
                sk = float(pe.get("skew_seconds") or 0.0)
                if pool in pool_max_skew:
                    pool_max_skew[pool] = max(pool_max_skew[pool], sk)
                    if sk > SKEW_PAUSE_SECONDS:
                        pool_late[pool] += 1
                    if sk > SKEW_STOP_SECONDS:
                        pool_gt30[pool] += 1
            if pst == "completed":
                if rnd in round_pool_done and pool in round_pool_done[rnd]:
                    round_pool_done[rnd][pool] += 1
                slots = pe.get("slots") or {}
                for arm_k, si in slots.items():
                    if arm_k in arm_done and isinstance(si, dict):
                        arm_done[arm_k] += 1
                        arm_invalid[arm_k] += int(si.get("verdict") == "invalid")
                        arm_errors[arm_k] += int(si.get("errors") or 0)
                        arm_admitted[arm_k] += int(si.get("admitted") or 0)

    total_done = sum(v for rp in round_pool_done.values() for v in rp.values())
    summary = {
        "exp_root": str(exp_root),
        "preflight_present": pf_ok,
        "ready_for_formal_run": acc_ready,
        "scheduler_health": sched_health,
        "halt_reason": halt_reason,
        "completed_pairs": f"{total_done}/408",
        "rounds": {r: {p: f"{round_pool_done[r][p]}/68" for p in ("DSH", "Claude")} for r in ("1", "2", "3")},
        "arms": {
            a: {
                "completed": f"{arm_done[a]}/204",
                "invalid": arm_invalid[a],
                "upstream_errors": arm_errors[a],
                "admitted_requests": arm_admitted[a],
            }
            for a in ARM_ORDER
        },
        "skew_diagnostics": {
            p: {
                "max_skew_seconds": round(pool_max_skew[p], 3),
                "late_gt_5s": f"{pool_late[p]}/{MAX_LATE_PAIRS_PER_POOL}",
                "exceeded_30s": pool_gt30[p],
            }
            for p in ("DSH", "Claude")
        },
        "active_dispatched_pairs": active_pairs,
        "failed_or_stopped_pairs": failed_pairs,
    }
    if getattr(args, "json", False):
        print(json.dumps(summary, indent=2))
        return 0

    print(f"Stage 1.5 Status ({exp_root})")
    print(f"  Preflight / Smoke Gate : preflight={pf_ok}, READY_FOR_FORMAL_RUN={acc_ready}")
    print(f"  Scheduler Health       : {sched_health}" + (f" ({halt_reason})" if halt_reason else ""))
    print(f"  Total Completed Pairs  : {total_done}/408")
    for r in ("1", "2", "3"):
        print(f"  Round {r}                : DSH {round_pool_done[r]['DSH']}/68 | Claude {round_pool_done[r]['Claude']}/68")
    for p in ("DSH", "Claude"):
        print(
            f"  Pool {p:<6} Skew       : max={pool_max_skew[p]:.3f}s | "
            f"late(>5s)={pool_late[p]}/{MAX_LATE_PAIRS_PER_POOL} | gt_30s={pool_gt30[p]}"
        )
    for a in ARM_ORDER:
        print(
            f"  Arm {a}                 : completed={arm_done[a]}/204 | "
            f"invalid={arm_invalid[a]} | upstream_errors={arm_errors[a]}/{arm_admitted[a]}"
        )
    print(f"  Active Pair IDs        : {active_pairs or 'none'}")
    if failed_pairs:
        print(f"  Halted Pair IDs        : {failed_pairs}")
    return 0


def _add_shared_args(parser: argparse.ArgumentParser, *, suppress_defaults: bool) -> None:
    dflt = argparse.SUPPRESS if suppress_defaults else None
    parser.add_argument("--exp-root", default=dflt, help="Dedicated Stage 1.5 formal experiment root")
    parser.add_argument("--state-root", default=dflt, help="Dedicated Stage 1.5 formal state root")
    parser.add_argument("--cvdp-data-root", default=dflt, help="Dedicated Stage 1.5 offline materialized CVDP data root")
    parser.add_argument("--s1-exp-root", default=dflt, help="Read-only Stage 1 exp-root (default: $HOME/hb_cvdp_s1)")
    parser.add_argument("--s1-state-root", default=dflt, help="Read-only Stage 1 state-root (default: /localdata/$USER/cvdp/hb_cvdp_s1_state)")
    parser.add_argument("--hb-host", default=dflt, help="Path to static Go hb-host binary")
    parser.add_argument("--url-env", default=dflt, help="Model gateway URL env var name")
    parser.add_argument("--key-env", default=dflt, help="Model gateway key env var name")


def build_arg_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(description="Stage 1.5 frozen paired scheduler & pre-launch gates")
    _add_shared_args(p, suppress_defaults=False)
    sub = p.add_subparsers(dest="subcommand", required=True)

    p_pf = sub.add_parser("preflight", help="Gate 0: 0-model check, offline materialization & 64-char harness parity")
    _add_shared_args(p_pf, suppress_defaults=True)
    p_pf.set_defaults(func=cmd_preflight)

    p_sim = sub.add_parser("simulate", help="Gate 1: 0-model 408-pair two-pool simulation + crash/resume + analyze")
    _add_shared_args(p_sim, suppress_defaults=True)
    p_sim.add_argument("--sim-out", default=None, help="Isolated scratch output directory for simulation")
    p_sim.add_argument("--clean-sim", action="store_true", help="Remove existing --sim-out before simulating")
    p_sim.set_defaults(func=cmd_simulate)

    p_sm = sub.add_parser("smoke", help="Gate 2: 4-run concurrent practice smoke on dual_port_memory_0001 & _0004")
    _add_shared_args(p_sm, suppress_defaults=True)
    p_sm.add_argument("--smoke-root", default=None, help="Isolated smoke experiment root")
    p_sm.add_argument("--smoke-state-root", default=None, help="Isolated smoke state root")
    p_sm.add_argument("--clean-smoke", action="store_true", help="Clean existing isolated smoke directories")
    p_sm.set_defaults(func=cmd_smoke)

    p_run = sub.add_parser("run", help="Launch formal 408-pair two-pool Stage 1.5 experiment (requires Gate 2 PASS)")
    _add_shared_args(p_run, suppress_defaults=True)
    p_run.set_defaults(func=cmd_run)

    p_res = sub.add_parser("resume", help="Resume interrupted or >5s-skew-paused formal Stage 1.5 experiment")
    _add_shared_args(p_res, suppress_defaults=True)
    p_res.add_argument("--ack-skew-pause", action="store_true", help="Acknowledge inspected 5s < skew <= 30s pause")
    p_res.add_argument(
        "--ack-infra-rescore",
        action="store_true",
        help="Re-score saved intact submissions of verifier-infra-failed pairs without re-running solver",
    )
    p_res.set_defaults(func=cmd_resume)

    p_st = sub.add_parser("status", help="Read-only operational & integrity progress report (no win/loss triggers)")
    _add_shared_args(p_st, suppress_defaults=True)
    p_st.add_argument("--json", action="store_true", help="Emit JSON status summary")
    p_st.set_defaults(func=cmd_status)

    p_ex = sub.add_parser("export-first", help="Export completed 816-row FIRST.jsonl and run stage15.py analyze")
    _add_shared_args(p_ex, suppress_defaults=True)
    p_ex.add_argument("--out", default=None, help="Output path (defaults to <exp_root>/FIRST.jsonl)")
    p_ex.set_defaults(func=cmd_export_first)

    return p


def main(argv: list[str] | None = None) -> int:
    parser = build_arg_parser()
    args = parser.parse_args(argv)
    try:
        return int(args.func(args))
    except Stage15Error as exc:
        sys.stderr.write(f"STAGE15_STOP: {exc}\n")
        return 1


if __name__ == "__main__":
    sys.exit(main())
