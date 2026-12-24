"""Assemble and verify the 4 Go hb-host ALW experiments and smoke scenarios."""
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
    ALW_COMMIT, CLAUDE_IMAGE, CLAUDE_IMAGE_ID, CLAUDE_MAX_OUTPUT_TOKENS,
    DEFAULT_MODEL, DEV_SECONDS, DSH_IMAGE, DSH_IMAGE_ID, DSH_V0_TREE_HASH,
    EFFORT, ENTER_SECONDS, EXPERIMENTS, GATEWAY_WAIT_SHARE_MAX, OTA_EMPTY_SCORE,
    OTA_REF_SCORE, OTA_REF_TASK, PARALLEL_RUNS, RESERVE_SECONDS, RUN_SECONDS,
    SCORE_SECONDS, SMOKE_RUN_SECONDS, STOP_GRACE_SECONDS,
)
from .templates_claude_solver import (
    CLAUDE_AGENT_PY, CLAUDE_ENTRY_PY, CLAUDE_GUARD_PY, CLAUDE_RUN_PY,
    CLAUDE_V0_MANIFEST, CLAUDE_V0_START,
)
from .templates_common import COMMON_PY, ENTER_PY, FORWARD_PY, ISOLATION_PY, SCORE_PY
from .templates_developers import DEV_CONTAINER_PY
from .templates_dsh_solver import DSH_AGENT_PY, DSH_ENTRY_PY, DSH_LAUNCH_PY, DSH_RUN_PY
from .templates_invalid import INVALID_PY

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


def load_alw_split(repo_root: Path) -> tuple[list[str], list[str], dict[str, str]]:
    data = tomllib.loads((repo_root / "src/harness_builder/tasksets/alw.toml").read_text("utf-8"))
    practice = list(data["sets"]["practice"])
    exam_all = list(data["sets"]["exam"]) + list(data["sets"]["reserve"])
    groups = dict(data["groups"])
    if len(practice) != 12 or len(exam_all) != 28 or len(set(practice + exam_all)) != 40:
        raise RuntimeError("Unexpected ALW task split counts in alw.toml")
    return practice, exam_all, groups


def locate_dsh_v0_and_ota_ref(alw_data_root: Path) -> tuple[Path, Path]:
    dsh_v0 = None
    for cand in (
        alw_data_root / "hb-alw-dsh-formal-01/scenario/harness",
        alw_data_root / "hb-alw-research-f12d614e99/scenario/harness",
    ):
        if (cand / "product/packages").is_dir() and (cand / "start").is_file():
            dsh_v0 = cand.resolve(strict=True)
            break
    if dsh_v0 is None:
        raise RuntimeError(f"Could not find audited DSH v0 harness under {alw_data_root}")

    ota_gds = None
    for gds in sorted(alw_data_root.glob("hb-alw-research-*/scenario/private/baseline/*/out/submission/layout.gds")):
        metrics = gds.parents[2] / "score/verify/verifier/evaluation/metrics.json"
        if metrics.is_file():
            m = json.loads(metrics.read_text())
            if m.get("task_id") == OTA_REF_TASK or abs(float(m.get("score", -1)) - OTA_REF_SCORE) < 1e-6:
                ota_gds = gds.resolve(strict=True)
                break
    if ota_gds is None:
        for rec in sorted(alw_data_root.glob("hb-alw-dsh-formal-01/state/dev/runs/*/record.json")):
            row = json.loads(rec.read_text())
            if row.get("task") == OTA_REF_TASK and (row.get("invalid") or {}).get("verdict") == "valid":
                cand = rec.parent / "out/submission/layout.gds"
                if cand.is_file() and abs(float(row.get("score", -1)) - OTA_REF_SCORE) < 1e-6:
                    ota_gds = cand.resolve(strict=True)
                    break
    if ota_gds is None:
        raise RuntimeError(f"Could not locate 0.3 reference layout.gds for {OTA_REF_TASK}")
    return dsh_v0, ota_gds


def ensure_dev_image(base_image_id: str, opt_dir: str, tag: str, probe_sh: str, extra_mounts=()) -> str:
    if os.getuid() == 0:
        raise RuntimeError("Run ALW experiments as a non-root user")
    user = f"{os.getuid()}:{os.getgid()}"
    existing = subprocess.run(["docker", "image", "inspect", "--format", "{{.Id}}", tag],
                              capture_output=True, text=True)
    if existing.returncode != 0:
        cid = _out("docker", "create", "--pull=never", "--network", "none", "--no-healthcheck",
                   "--user", "0:0", "--entrypoint", "find", base_image_id, opt_dir, *PERM_FIX_ARGS, timeout=300)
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
           *extra_mounts, "-e", "HOME=/tmp", "-w", "/tmp", "--entrypoint", "sh", image_id, "-ec", probe_sh]
    probe_out = _out(*cmd, timeout=120)
    print(f"  [ok] developer image {tag} ({image_id[:19]}...) as {user}: {probe_out.splitlines()[0]}")
    return image_id


def check_host_assets(hb_host: Path, alw_repo: Path, harbor_bin: Path, alw_bin: Path) -> dict:
    if not (hb_host.is_file() and os.access(hb_host, os.X_OK)):
        raise RuntimeError(f"Missing executable hb-host at {hb_host}")
    sys_info = json.loads(_out(str(hb_host), "--json", "system"))
    if sys_info.get("backend") != "trusted-native":
        raise RuntimeError(f"Unexpected hb-host binary: {sys_info}")
    for name, exe in (("harbor", harbor_bin), ("alw", alw_bin)):
        if not (exe.is_file() and os.access(exe, os.X_OK)):
            raise RuntimeError(f"Missing executable {name} at {exe}")
    rev = _out("git", "-C", str(alw_repo), "rev-parse", "HEAD")
    dirty = _out("git", "--no-optional-locks", "-C", str(alw_repo), "status",
                 "--porcelain", "--untracked-files=normal", "--", "tasks")
    if rev != ALW_COMMIT or dirty:
        raise RuntimeError(f"ALW repo mismatch or dirty tasks: rev={rev}, dirty={bool(dirty)}")
    cc_id = _out("docker", "image", "inspect", "--format", "{{.Id}}", CLAUDE_IMAGE)
    dsh_id = _out("docker", "image", "inspect", "--format", "{{.Id}}", DSH_IMAGE)
    if cc_id != CLAUDE_IMAGE_ID:
        raise RuntimeError(f"Claude image ID mismatch: got {cc_id}, want {CLAUDE_IMAGE_ID}")
    if dsh_id != DSH_IMAGE_ID:
        raise RuntimeError(f"DSH image ID mismatch: got {dsh_id}, want {DSH_IMAGE_ID}")
    return {
        "hb_host_sha256": hashlib.sha256(hb_host.read_bytes()).hexdigest(),
        "hb_host_version": sys_info.get("version"),
        "alw_commit": rev,
        "claude_image_id": cc_id,
        "dsh_image_id": dsh_id,
    }


def copy_clean_tree(src: Path, dst: Path) -> None:
    shutil.copytree(
        src, dst, symlinks=False,
        ignore=shutil.ignore_patterns("__pycache__", "*.pyc", "*.pyo", ".git"),
    )


def assemble_scenario(
    dest: Path,
    *,
    solver: str,
    developer: str | None,
    practice_ids: list[str],
    exam_ids: list[str],
    groups: dict[str, str],
    alw_repo: Path,
    harbor_bin: Path,
    alw_bin: Path,
    hb_host: Path,
    dsh_v0_src: Path,
    dsh_stock_shared: Path,
    ota_gds: Path,
    dev_images: dict[str, str],
    model: str,
    url_env: str,
    key_env: str,
    run_seconds: int = RUN_SECONDS,
    dev_seconds: int = DEV_SECONDS,
    copy_practice_files: bool = True,
    harness_src: Path | None = None,
) -> None:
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
    _write(dest / "container/forward.py", FORWARD_PY, 0o644)

    if solver == "dsh":
        _write(dest / "run.py", DSH_RUN_PY, 0o755)
        _write(dest / "dsh_agent.py", DSH_AGENT_PY, 0o644)
        _write(dest / "container/entry.py", DSH_ENTRY_PY, 0o755)
        _write(dest / "container/launch.py", DSH_LAUNCH_PY, 0o755)
        copy_clean_tree(harness_src or dsh_v0_src, dest / "harness")
        agent_image = DSH_IMAGE
        enter_prefix = "hb-alw-go-dsh-env:"
        expected_rules = ["model", "output_config.effort"]
        solver_settings = {"reasoning_effort": EFFORT}
    elif solver == "claude-code":
        _write(dest / "run.py", CLAUDE_RUN_PY, 0o755)
        _write(dest / "claude_agent.py", CLAUDE_AGENT_PY, 0o644)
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
        enter_prefix = "hb-alw-go-cc-env:"
        if CLAUDE_MAX_OUTPUT_TOKENS:
            expected_rules = ["max_tokens", "model", "output_config.effort"]
            solver_settings = {"reasoning_effort": EFFORT, "max_output_tokens": str(CLAUDE_MAX_OUTPUT_TOKENS)}
        else:
            expected_rules = ["model", "output_config.effort"]
            solver_settings = {"reasoning_effort": EFFORT}
    else:
        raise ValueError(f"Unsupported solver: {solver}")

    tasks_cfg = []
    for tid in practice_ids:
        row = {"id": tid, "group": groups[tid]}
        if copy_practice_files:
            src_task = alw_repo / "tasks" / tid
            dst_task = dest / "tasks" / tid
            dst_task.mkdir(parents=True, exist_ok=True)
            for fname in ("instruction.md", "instruction.zh-CN.md", "task.toml"):
                if (src_task / fname).is_file():
                    shutil.copy2(src_task / fname, dst_task / fname)
            if (src_task / "environment").is_dir():
                copy_clean_tree(src_task / "environment", dst_task / "environment")
            row["files"] = f"tasks/{tid}"
        tasks_cfg.append(row)
    for tid in exam_ids:
        tasks_cfg.append({"id": tid, "group": groups[tid]})

    ota_dst = dest / "private/ota_ref/submission/layout.gds"
    ota_dst.parent.mkdir(parents=True, exist_ok=True)
    shutil.copyfile(ota_gds, ota_dst)
    _write(
        dest / "evaluation.toml",
        f'solver_product = "{solver}"\n'
        f'rule = "analoglayoutworld-paper-v1"\n'
        f'[checks.{OTA_REF_TASK}]\n'
        f'reference = "private/ota_ref"\n'
        f'score = {OTA_REF_SCORE}\n'
        f'empty_score = {OTA_EMPTY_SCORE}\n',
        0o644,
    )

    site_data = {
        "agent_image": agent_image,
        "enter_image_prefix": enter_prefix,
        "harbor": str(harbor_bin),
        "alw": str(alw_bin),
        "hb_host": str(hb_host),
        "alw_repo": str(alw_repo),
        "reserve_seconds": RESERVE_SECONDS,
        "stop_grace_seconds": STOP_GRACE_SECONDS,
        "verify_cpus": "4",
        "verify_memory": "16g",
        "gateway_wait_share_max": GATEWAY_WAIT_SHARE_MAX,
        "expected_rule_paths": expected_rules,
    }
    if developer is not None:
        _write(dest / "dev_container.py", DEV_CONTAINER_PY, 0o755)
        dev_box = {
            "product": developer,
            "image": dev_images[developer],
            "python": "/opt/analog-layout/python/bin/python3.12",
            "cpus": 4,
            "memory": "16g",
            "effort": EFFORT,
            "dsh_stock": str(dsh_stock_shared),
        }
        if CLAUDE_MAX_OUTPUT_TOKENS:
            dev_box["max_output_tokens"] = str(CLAUDE_MAX_OUTPUT_TOKENS)
        site_data["developer_container"] = dev_box
        dev_cfg = {
            "command": ["python3", "-B", str(dest / "dev_container.py")],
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
        "score": {"file": "verify/verifier/evaluation/metrics.json", "key": "score"},
        "initial_harness": "harness",
        "limits": {
            "run_seconds": run_seconds,
            "score_seconds": SCORE_SECONDS,
            "enter_seconds": ENTER_SECONDS,
            "run_budget": None,
            "dev_budget": None,
            "dev_seconds": dev_seconds,
            "parallel_runs": PARALLEL_RUNS,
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
            "repeats": 1,
            "aggregate": "mean",
            "failure_score": 0,
            "invalid_reruns": 1,
            "uses": 1,
            "without_model": False,
        },
    }
    _write(dest / "scenario.json", json.dumps(scenario_cfg, indent=2) + "\n", 0o644)
