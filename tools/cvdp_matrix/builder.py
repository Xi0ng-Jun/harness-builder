"""Assemble and verify Go hb-host CVDP experiments, paired transfer runs, and smoke scenarios."""
from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tomllib

from . import (
    CLAUDE_IMAGE, CLAUDE_MAX_OUTPUT_TOKENS, CVDP_BENCH_COMMIT, DSH_IMAGE,
    EFFORT, GATEWAY_WAIT_SHARE_MAX, SIM_IMAGE, STOP_GRACE_SECONDS, TASKSETS,
)
from .bootstrap import PLAN_SCHEMA_VERSION
from .templates_common import COMMON_PY, ENTER_PY, FORWARD_PY, ISOLATION_PY, SCORE_PY
from .templates_developers import DEV_CONTAINER_PY
from .templates_invalid import INVALID_PY
from .templates_solvers import (
    CLAUDE_ENTRY_PY, CLAUDE_GUARD_PY, CLAUDE_V0_MANIFEST, CLAUDE_V0_START,
    DSH_ENTRY_PY, DSH_LAUNCH_PY, SOLVER_RUN_PY,
)

PERM_FIX_ARGS = [
    "(", "-type", "d", "!", "-perm", "-055",
    "-o", "-type", "f", "!", "-perm", "-044",
    "-o", "-type", "f", "-perm", "/111", "!", "-perm", "-011", ")",
    "-exec", "chmod", "a+rX", "{}", "+",
]


def _out(*args: str, timeout: int = 120) -> str:
    return subprocess.check_output(list(args), text=True, timeout=timeout).strip()


def _write(path: Path, text: str, mode: int = 0o644) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(text, encoding="utf-8")
    path.chmod(mode)


def copy_clean_tree(src: Path, dst: Path) -> None:
    shutil.copytree(
        src, dst, symlinks=False,
        ignore=shutil.ignore_patterns("__pycache__", "*.pyc", "*.pyo", ".git"),
    )


def load_cvdp_split(repo_root: Path, taskset_name: str) -> tuple[list[str], list[str], dict[str, str]]:
    path = repo_root / "src/harness_builder/tasksets" / f"{taskset_name}.toml"
    data = tomllib.loads(path.read_text("utf-8"))
    practice = list(data["sets"]["practice"])
    exam = list(data["sets"]["exam"])
    groups = dict(data["groups"])
    if not practice or not exam or len(set(practice) & set(exam)) != 0:
        raise RuntimeError(f"Invalid split in {path}")
    return practice, exam, groups


def ensure_dev_image(base_image: str, opt_dir: str, tag: str, probe_sh: str, extra_mounts=()) -> str:
    if os.getuid() == 0:
        raise RuntimeError("Run CVDP experiments as a non-root user")
    user = f"{os.getuid()}:{os.getgid()}"
    base_id = _out("docker", "image", "inspect", "--format", "{{.Id}}", base_image)
    existing = subprocess.run(["docker", "image", "inspect", "--format", "{{.Id}}", tag],
                              capture_output=True, text=True)
    if existing.returncode != 0:
        cid = _out("docker", "create", "--pull=never", "--network", "none", "--no-healthcheck",
                   "--user", "0:0", "--entrypoint", "find", base_id, opt_dir, *PERM_FIX_ARGS, timeout=300)
        if not re.fullmatch(r"[0-9a-f]{64}", cid):
            raise RuntimeError(f"Unexpected container ID: {cid}")
        try:
            _out("docker", "start", "-a", cid, timeout=300)
            if _out("docker", "inspect", "--format", "{{.State.Status}} {{.State.ExitCode}}", cid) != "exited 0":
                raise RuntimeError(f"Permission fix failed for {opt_dir}")
            image_id = _out("docker", "commit", "--change", f"USER {user}",
                            "--change", 'ENTRYPOINT ["/bin/sh"]', "--change", 'CMD ["-i"]', cid, tag, timeout=300)
        finally:
            subprocess.run(["docker", "rm", "-fv", cid], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    else:
        image_id = existing.stdout.strip()
    cmd = ["docker", "run", "--rm", "--pull=never", "--network", "none", "--user", user,
           *extra_mounts, "-e", "HOME=/tmp", "-e", "PATH=/venv/bin:/usr/local/bin:/usr/bin:/bin",
           "-w", "/tmp", "--entrypoint", "sh", image_id, "-ec", probe_sh]
    probe_out = _out(*cmd, timeout=120)
    print(f"  [ok] developer image {tag} ({image_id[:19]}...) as {user}: {probe_out.splitlines()[0]}")
    return image_id


def check_host_assets(hb_host: Path, cvdp_data_root: Path, taskset_name: str, *, require_docker: bool = True) -> dict:
    if not (hb_host.is_file() and os.access(hb_host, os.X_OK)):
        raise RuntimeError(f"Missing executable hb-host at {hb_host}")
    sys_info = json.loads(_out(str(hb_host), "--json", "system"))
    if sys_info.get("backend") != "trusted-native":
        raise RuntimeError(f"Unexpected hb-host binary: {sys_info}")
    spec = TASKSETS[taskset_name]
    tasks_root = cvdp_data_root / "tasks" / taskset_name
    ref_root = cvdp_data_root / "references" / taskset_name
    marker_path = tasks_root / ".materialized.json"
    if not marker_path.is_file() or not (ref_root / "ref/submission/code").is_dir():
        raise RuntimeError(f"Missing materialized tasks/references under {cvdp_data_root}; run `bootstrap` first")
    try:
        marker_meta = json.loads(marker_path.read_text("utf-8"))
    except (OSError, ValueError) as exc:
        raise RuntimeError(f"Unreadable .materialized.json under {tasks_root}") from exc
    if marker_meta.get("plan_schema") != PLAN_SCHEMA_VERSION:
        raise RuntimeError(
            f"Stale materialized tasks at {tasks_root} (plan_schema={marker_meta.get('plan_schema')!r}, "
            f"expected {PLAN_SCHEMA_VERSION}); re-run `bootstrap` into a fresh cvdp-data-root"
        )
    facts = {
        "hb_host_sha256": hashlib.sha256(hb_host.read_bytes()).hexdigest(),
        "hb_host_version": sys_info.get("version"),
        "taskset": taskset_name,
        "dataset_sha256": spec["sha256"],
        "cvdp_bench_commit": CVDP_BENCH_COMMIT,
        "plan_schema": PLAN_SCHEMA_VERSION,
    }
    if require_docker:
        for label, img in (("sim_image_id", SIM_IMAGE), ("claude_image_id", CLAUDE_IMAGE), ("dsh_image_id", DSH_IMAGE)):
            facts[label] = _out("docker", "image", "inspect", "--format", "{{.Id}}", img)
    return facts


def assemble_scenario(
    dest: Path,
    *,
    taskset_name: str,
    solver: str,
    developer: str | None,
    practice_ids: list[str],
    exam_ids: list[str],
    groups: dict[str, str],
    cvdp_data_root: Path,
    hb_host: Path,
    dsh_stock_shared: Path,
    dev_images: dict[str, str],
    model: str,
    url_env: str,
    key_env: str,
    run_seconds: int | None = None,
    dev_seconds: int | None = None,
    parallel_runs: int | None = None,
    exam_repeats: int | None = None,
    copy_practice_files: bool = True,
    harness_src: Path | None = None,
) -> None:
    spec = TASKSETS[taskset_name]
    run_sec = int(run_seconds if run_seconds is not None else spec["run_seconds"])
    dev_sec = int(dev_seconds if dev_seconds is not None else spec["dev_seconds"])
    par_runs = int(parallel_runs if parallel_runs is not None else spec["parallel_runs"])
    repeats = int(exam_repeats if exam_repeats is not None else spec["exam_repeats"])
    reserve_sec = int(spec["reserve_seconds"])
    task_agent_sec = max(60, run_sec - reserve_sec)

    if dest.exists():
        shutil.rmtree(dest)
    qual_dir = dest.parent / f".{dest.name}-qualification"
    if qual_dir.exists():
        shutil.rmtree(qual_dir)
    dest.mkdir(parents=True, mode=0o755)

    _write(dest / "common.py", COMMON_PY, 0o644)
    _write(dest / "score.py", SCORE_PY, 0o755)
    _write(dest / "enter.py", ENTER_PY, 0o755)
    _write(dest / "isolation.py", ISOLATION_PY, 0o644)
    _write(dest / "invalid.py", INVALID_PY, 0o755)
    _write(dest / "run.py", SOLVER_RUN_PY, 0o755)
    _write(dest / "container/forward.py", FORWARD_PY, 0o644)

    if solver == "dsh":
        _write(dest / "container/entry.py", DSH_ENTRY_PY, 0o755)
        _write(dest / "container/launch.py", DSH_LAUNCH_PY, 0o755)
        copy_clean_tree(harness_src or dsh_stock_shared, dest / "harness")
        agent_image = DSH_IMAGE
        expected_rules = ["model", "output_config.effort"]
        solver_settings = {"reasoning_effort": EFFORT}
    elif solver == "claude-code":
        _write(dest / "container/entry.py", CLAUDE_ENTRY_PY, 0o755)
        _write(dest / "container/claude", CLAUDE_GUARD_PY, 0o755)
        if harness_src is not None:
            copy_clean_tree(harness_src, dest / "harness")
        else:
            _write(dest / "harness/MANIFEST.md", CLAUDE_V0_MANIFEST, 0o644)
            _write(dest / "harness/CLAUDE.md", "", 0o644)
            _write(dest / "harness/settings.json", "", 0o644)
            _write(dest / "harness/start", CLAUDE_V0_START, 0o755)
            _write(dest / "harness/bin/.gitkeep", "", 0o644)
        agent_image = CLAUDE_IMAGE
        if CLAUDE_MAX_OUTPUT_TOKENS:
            expected_rules = ["max_tokens", "model", "output_config.effort"]
            solver_settings = {"reasoning_effort": EFFORT, "max_output_tokens": str(CLAUDE_MAX_OUTPUT_TOKENS)}
        else:
            expected_rules = ["model", "output_config.effort"]
            solver_settings = {"reasoning_effort": EFFORT}
    else:
        raise ValueError(f"Unsupported solver: {solver}")

    tasks_root = (cvdp_data_root / "tasks" / taskset_name).resolve(strict=True)
    tasks_cfg = []
    for tid in practice_ids:
        row: dict[str, str] = {"id": tid, "group": groups[tid]}
        if copy_practice_files:
            src_pub = tasks_root / tid / "public"
            dst_task = dest / "tasks" / tid
            copy_clean_tree(src_pub, dst_task)
            row["files"] = f"tasks/{tid}"
        tasks_cfg.append(row)
    for tid in exam_ids:
        tasks_cfg.append({"id": tid, "group": groups[tid]})

    ref_root = (cvdp_data_root / "references" / taskset_name).resolve(strict=True)
    copy_clean_tree(ref_root / "ref", dest / "private/cvdp_ref")
    copy_clean_tree(ref_root / "wrong", dest / "private/cvdp_wrong")
    ref_tid = spec["ref_task"]
    key_hdr = f'"{ref_tid}"' if "." in ref_tid else ref_tid
    _write(
        dest / "evaluation.toml",
        f'solver_product = "{solver}"\n'
        f'rule = "{spec["rule"]}"\n'
        f'[checks.{key_hdr}]\n'
        f'reference = "private/cvdp_ref"\n'
        f'score = 1.0\n'
        f'wrong = "private/cvdp_wrong"\n'
        f'wrong_score = 0.0\n'
        f'empty_score = 0.0\n',
        0o644,
    )

    site_data: dict = {
        "taskset": taskset_name,
        "solver_product": solver,
        "sim_image": SIM_IMAGE,
        "agent_image": agent_image,
        "tasks_root": str(tasks_root),
        "hb_host": str(hb_host.resolve()),
        "task_agent_seconds": task_agent_sec,
        "reserve_seconds": reserve_sec,
        "stop_grace_seconds": STOP_GRACE_SECONDS,
        "score_seconds": int(spec["score_seconds"]),
        "solver_cpus": str(spec["solver_cpus"]),
        "solver_memory": str(spec["solver_memory"]),
        "verify_cpus": str(spec["verify_cpus"]),
        "verify_memory": str(spec["verify_memory"]),
        "gateway_wait_share_max": GATEWAY_WAIT_SHARE_MAX,
        "expected_rule_paths": expected_rules,
    }
    if developer is not None:
        _write(dest / "dev_container.py", DEV_CONTAINER_PY, 0o755)
        dev_box = {
            "product": developer,
            "image": dev_images[developer],
            "python": "/venv/bin/python",
            "cpus": int(spec["dev_cpus"]),
            "memory": str(spec["dev_memory"]),
            "effort": EFFORT,
            "dsh_stock": str(dsh_stock_shared.resolve()),
        }
        if CLAUDE_MAX_OUTPUT_TOKENS:
            dev_box["max_output_tokens"] = str(CLAUDE_MAX_OUTPUT_TOKENS)
        site_data["developer_container"] = dev_box
        dev_cfg = {
            "command": ["python3", "-B", str((dest / "dev_container.py").resolve())],
            "product": developer,
            "method": "research-v2",
            "delivery_check": "static",
        }
    else:
        dev_cfg = {
            "command": ["/bin/true"],
            "method": "default",
            "delivery_check": "static",
        }

    _write(dest / "site.json", json.dumps(site_data, indent=2) + "\n", 0o644)
    scenario_cfg = {
        "tasks": tasks_cfg,
        "split": {"practice": practice_ids, "exam": exam_ids},
        "commands": {
            "run": ["python3", "-B", "run.py"],
            "score": ["python3", "-B", "score.py"],
            "enter": ["python3", "-B", "enter.py"],
            "invalid": ["python3", "-B", "invalid.py"],
        },
        "score": {"file": "verify/metrics.json", "key": "score"},
        "initial_harness": "harness",
        "limits": {
            "run_seconds": run_sec,
            "score_seconds": int(spec["score_seconds"]),
            "enter_seconds": int(spec["enter_seconds"]),
            "run_budget": None,
            "dev_budget": None,
            "dev_seconds": dev_sec,
            "parallel_runs": par_runs,
        },
        "models": {
            "solver": model,
            "developer": model,
            "upstream_url": f"${{{url_env}}}",
            "upstream_key_env": key_env,
        },
        "developer": dev_cfg,
        "solver_settings": solver_settings,
        "exam": {
            "compare": {},
            "repeats": repeats,
            "aggregate": "mean",
            "failure_score": 0,
            "invalid_reruns": 1,
            "uses": 1,
            "without_model": False,
        },
    }
    _write(dest / "scenario.json", json.dumps(scenario_cfg, indent=2) + "\n", 0o644)
