#!/usr/bin/env python3
"""CLI for bootstrapping, preparing, smoke-testing, launching, and inspecting Go hb-host CVDP experiments."""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time
from datetime import datetime, timezone

from urllib.parse import urlsplit

REPO_ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(REPO_ROOT / "tools"))

from cvdp_matrix import (  # noqa: E402
    CLAUDE_IMAGE, CLAUDE_MAX_OUTPUT_TOKENS, DEFAULT_MODEL, DSH_IMAGE,
    EFFORT, EXPERIMENTS, GATEWAY_WAIT_SHARE_MAX, SMOKE_AGENT_SECONDS, TASKSETS,
)
from cvdp_matrix.bootstrap import (  # noqa: E402
    compile_all_verifier_plans, ensure_cvdp_images, ensure_hb_host_binary, materialize_taskset,
)
from cvdp_matrix.builder import (  # noqa: E402
    assemble_scenario, check_host_assets, copy_clean_tree, ensure_dev_image, load_cvdp_split,
)
from cvdp_matrix.export_bundle import export_experiment_chunks, import_experiment_chunks  # noqa: E402
from cvdp_matrix.report import print_cvdp_report, print_transfer_report  # noqa: E402


def resolve_paths(args, *, require_existing_exp: bool = True):
    exp_p = Path(args.exp_root)
    if not require_existing_exp:
        exp_p.mkdir(parents=True, exist_ok=True)
    exp_root = exp_p.resolve(strict=True)
    default_data = os.environ.get("HB_CVDP_ROOT") or (
        f"/localdata/{os.environ.get('USER', '')}/cvdp"
        if Path("/localdata").is_dir()
        else str(exp_root / "cvdp_data")
    )
    cvdp_data = Path(args.cvdp_data_root or default_data)
    cvdp_data.mkdir(parents=True, exist_ok=True)
    cvdp_data = cvdp_data.resolve(strict=True)
    state_root = Path(args.state_root or (cvdp_data / f"{exp_root.name}_state")).resolve()
    state_root.mkdir(parents=True, exist_ok=True)
    hb_cands = [args.hb_host] if args.hb_host else [
        exp_root / "bin/hb-host",
        REPO_ROOT / "dist-release/bin/hb-host",
        shutil.which("hb-host"),
    ]
    hb_host = next((Path(p).resolve() for p in hb_cands if p and Path(p).is_file()), Path(exp_root / "bin/hb-host"))
    return exp_root, cvdp_data, state_root, hb_host


def detect_model_env(args) -> tuple[str, str]:
    url_env, key_env = args.url_env, args.key_env
    if not url_env:
        url_env = "ANTHROPIC_BASE_URL" if os.environ.get("ANTHROPIC_BASE_URL") else "SSAP_GATEWAY"
    if not key_env:
        key_env = "ANTHROPIC_AUTH_TOKEN" if os.environ.get("ANTHROPIC_AUTH_TOKEN") else "SSAP_UPSTREAM_KEY"
    if not os.environ.get(url_env) or not os.environ.get(key_env):
        sys.exit(f"ERROR: model env vars {url_env} and/or {key_env} are not set in this shell.")
    return url_env, key_env


def _hb_env() -> dict[str, str]:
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


def hb_json(hb_host: Path, *argv: str) -> dict:
    env = _hb_env()
    p = subprocess.run([str(hb_host), "--json", *argv], env=env, text=True, capture_output=True)
    try:
        data = json.loads(p.stdout)
    except ValueError as exc:
        raise RuntimeError(f"hb-host {' '.join(argv)} failed (rc={p.returncode}): {p.stderr or p.stdout}") from exc
    if p.returncode != 0 and not data.get("ready"):
        raise RuntimeError(f"hb-host {' '.join(argv)} returned rc={p.returncode}: {json.dumps(data, indent=2)}")
    return data


def preview_plan_id(hb_host: Path, scen: Path, state: Path, *, baseline_only: bool, repeats: int = 1) -> str:
    extra: tuple[str, ...] = ()
    if repeats > 1:
        extra = ("--repeats", str(repeats))
    elif baseline_only:
        extra = ("--until", "baseline")
    prev = hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "plan", *extra)
    pid = prev.get("plan_id")
    if not pid or not prev.get("launch_ready"):
        raise RuntimeError(f"Scenario {scen} not launch_ready: {json.dumps(prev, indent=2)}")
    if not baseline_only and repeats == 1 and prev.get("budget", {}).get("baseline", {}).get("max_runs") != 0:
        raise RuntimeError(f"{scen}: expected zero practice pre-run; check hb-host binary")
    return pid


def qualify_and_plan_id(hb_host: Path, scen: Path, state: Path, *, baseline_only: bool = False, repeats: int = 1) -> str:
    extra: tuple[str, ...] = ()
    if repeats > 1:
        extra = ("--repeats", str(repeats))
    elif baseline_only:
        extra = ("--until", "baseline")
    hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "plan", "--test", *extra)
    return preview_plan_id(hb_host, scen, state, baseline_only=baseline_only, repeats=repeats)


def cmd_bootstrap(args):
    if getattr(args, "plan_only_out", None):
        out_p = Path(args.plan_only_out).expanduser().resolve()
        plans = compile_all_verifier_plans(REPO_ROOT, out_p)
        n_svc = sum(len(v) for v in plans.values())
        print(f"  [ok] compiled {len(plans)} task plans ({n_svc} services) -> {out_p}")
        return
    exp_root, cvdp_data, _, hb_host = resolve_paths(args, require_existing_exp=False)
    print("=== 0. Ensuring Static hb-host Binary ===")
    hb_built = ensure_hb_host_binary(REPO_ROOT, hb_host, force=args.rebuild_hb_host)
    print(f"  [ok] hb-host ready at {hb_built}")
    tsets = list(TASKSETS.keys()) if args.all_tasksets else [args.taskset]
    img_ids = {}
    if not args.skip_images:
        print("=== 1. Building / Verifying CVDP v1.2.2 Simulator & Agent Images ===")
        dsh_v0 = Path(args.dsh_v0_dir).resolve(strict=True) if args.dsh_v0_dir else None
        img_ids = ensure_cvdp_images(
            cvdp_data, REPO_ROOT, claude_donor=args.claude_donor,
            dsh_donor=args.dsh_donor, dsh_v0_src=dsh_v0,
        )
        for k, v in img_ids.items():
            print(f"  [ok] {k} = {v}")
    for ts in tsets:
        print(f"=== 2. Downloading & Materializing {ts} (Public Workspaces + Isolated Verifier Plans) ===")
        out = materialize_taskset(cvdp_data, REPO_ROOT, ts, sim_image=None if args.skip_images else "nvidia/cvdp-sim:v1.0.0")
        print(f"  [ok] materialized {ts} at {out}")
    print(f"\nBootstrap complete under {cvdp_data} (exp_root={exp_root}). Next: run `prepare`.")


def _prepare_dev_images(cvdp_data: Path, exp_root: Path) -> tuple[dict[str, str], Path]:
    dsh_stock_src = cvdp_data / "shared/dsh-v0-stock"
    if not (dsh_stock_src / "product").is_dir():
        raise RuntimeError(f"Missing stock DSH v0 tree at {dsh_stock_src}; run `bootstrap` first")
    dsh_stock_shared = exp_root / "shared/dsh-v0-stock"
    if not (dsh_stock_shared / "product").is_dir():
        if dsh_stock_shared.exists():
            shutil.rmtree(dsh_stock_shared)
        copy_clean_tree(dsh_stock_src, dsh_stock_shared)
    uid = os.getuid()
    cc_dev = ensure_dev_image(
        CLAUDE_IMAGE, "/opt/claude-code", f"hb-cvdp-dev-claude:uid{uid}",
        "/venv/bin/python -B -V && /opt/claude-code/bin/claude --version && iverilog -V >/dev/null",
    )
    dsh_dev = ensure_dev_image(
        DSH_IMAGE, "/opt/hb-dsh", f"hb-cvdp-dev-dsh:uid{uid}",
        "HB_HARNESS=/stock /opt/hb-dsh/bin/dsh-from-snapshot --version && verilator --version",
        extra_mounts=("--mount", f"type=bind,src={dsh_stock_shared},dst=/stock,readonly"),
    )
    return {"claude-code": cc_dev, "dsh": dsh_dev}, dsh_stock_shared


def cmd_prepare(args):
    exp_root, cvdp_data, state_root, hb_host = resolve_paths(args, require_existing_exp=False)
    url_env, key_env = detect_model_env(args)
    taskset_name = args.taskset
    spec_ts = TASKSETS[taskset_name]
    exam_repeats = int(args.exam_repeats if args.exam_repeats is not None else spec_ts["exam_repeats"])

    print(f"=== 1. Verifying Host & CVDP Benchmark Assets ({taskset_name}) ===")
    facts = check_host_assets(hb_host, cvdp_data, taskset_name, require_docker=True)
    practice_ids, exam_ids, groups = load_cvdp_split(REPO_ROOT, taskset_name)

    print("=== 2. Preparing & Probing Non-Root Offline Developer Images ===")
    dev_images, dsh_stock_shared = _prepare_dev_images(cvdp_data, exp_root)

    print("=== 3. Assembling Scenarios & Qualifying Official CVDP Scorer (0 Model Calls) ===")
    common_kw = dict(
        taskset_name=taskset_name, groups=groups, cvdp_data_root=cvdp_data,
        hb_host=hb_host, dsh_stock_shared=dsh_stock_shared, dev_images=dev_images,
        model=args.model, url_env=url_env, key_env=key_env,
        dev_seconds=args.dev_seconds, run_seconds=args.run_seconds,
        parallel_runs=args.parallel_runs, exam_repeats=exam_repeats,
    )
    manifest_path = exp_root / "PREFLIGHT.json"
    manifest = json.loads(manifest_path.read_text("utf-8")) if (manifest_path.is_file() and not args.clean_state) else {}
    manifest.update({
        "facts": facts, "taskset": taskset_name, "state_root": str(state_root),
        "cvdp_data_root": str(cvdp_data), "model": args.model,
        "url_env": url_env, "key_env": key_env, "exam_repeats": exam_repeats,
    })
    manifest.setdefault("experiments", {})
    selected = tuple(args.only) if args.only else ("1a", "1c", "2a", "2b", "3a", "3b")

    for key in selected:
        spec = EXPERIMENTS[key]
        rdir = exp_root / "runs" / spec["slug"]
        sdir = state_root / spec["slug"]
        if args.clean_state:
            if sdir.exists():
                subprocess.run(["chmod", "-R", "u+w", str(sdir)], check=False)
                shutil.rmtree(sdir)
            if (rdir / "exported").exists():
                subprocess.run(["chmod", "-R", "u+w", str(rdir / "exported")], check=False)
                shutil.rmtree(rdir / "exported")
        if spec["kind"] == "baseline":
            assemble_scenario(rdir / "practice-scenario", solver=spec["solver"], developer=None,
                              practice_ids=practice_ids, exam_ids=exam_ids, copy_practice_files=False, **common_kw)
            assemble_scenario(rdir / "exam-scenario", solver=spec["solver"], developer=None,
                              practice_ids=exam_ids, exam_ids=practice_ids, copy_practice_files=False, **common_kw)
            p_id = qualify_and_plan_id(hb_host, rdir / "practice-scenario", sdir / "practice-state", baseline_only=True, repeats=1)
            e_id = qualify_and_plan_id(hb_host, rdir / "exam-scenario", sdir / "exam-state", baseline_only=True, repeats=exam_repeats)
            manifest["experiments"][key] = {
                "kind": "baseline",
                "solver": spec["solver"],
                "practice": {"scenario": str(rdir / "practice-scenario"), "state": str(sdir / "practice-state"), "plan_id": p_id, "repeats": 1},
                "exam": {"scenario": str(rdir / "exam-scenario"), "state": str(sdir / "exam-state"), "plan_id": e_id, "repeats": exam_repeats},
            }
            print(f"  [ok] {key} ({spec['slug']}) qualified: practice={p_id[:12]}..., exam(x{exam_repeats})={e_id[:12]}...")
        else:
            assemble_scenario(rdir / "dev-scenario", solver=spec["solver"], developer=spec["developer"],
                              practice_ids=practice_ids, exam_ids=exam_ids, copy_practice_files=True, **common_kw)
            pid = qualify_and_plan_id(hb_host, rdir / "dev-scenario", sdir / "dev-state", baseline_only=False)
            manifest["experiments"][key] = {
                "kind": "research-v2",
                "solver": spec["solver"],
                "developer": spec["developer"],
                "cold_start_no_baseline": True,
                "dev": {"scenario": str(rdir / "dev-scenario"), "state": str(sdir / "dev-state"), "plan_id": pid},
                "exam_dir": str(rdir / "exam-scenario"),
                "exam_state": str(sdir / "exam-state"),
                "practice_eval_dir": str(rdir / "practice-eval-scenario"),
                "practice_eval_state": str(sdir / "practice-eval-state"),
                "exam_repeats": exam_repeats,
            }
            print(f"  [ok] {key} ({spec['slug']}) qualified: plan_id={pid[:12]}...")

    manifest_path.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")
    max_out_desc = f"{CLAUDE_MAX_OUTPUT_TOKENS}" if CLAUDE_MAX_OUTPUT_TOKENS else "stock product defaults (Claude=32000, DSH=256000)"
    dev_s = args.dev_seconds or spec_ts["dev_seconds"]
    run_s = args.run_seconds or spec_ts["run_seconds"]
    par_s = args.parallel_runs or spec_ts["parallel_runs"]
    print("\n=== 4. Locked CVDP Pre-Flight Charter Summary ===")
    print(f"  1. Taskset & split            : {taskset_name} ({len(practice_ids)} practice / {len(exam_ids)} unseen exam, exam_repeats={exam_repeats})")
    print(f"  2. Dual-side effort           : developer={EFFORT}, solver={EFFORT}")
    print(f"  3. Max output tokens          : {max_out_desc}")
    print(f"  4. Time-only budgets          : dev_seconds={dev_s}s, run_seconds={run_s}s, parallel={par_s}")
    print(f"  5. Gateway wait share rule    : {GATEWAY_WAIT_SHARE_MAX} (checked ONLY on timed_out==True)")
    print(f"  6. Saved manifest             : {manifest_path} (prepared={list(selected)}; run `smoke` next before `launch`)")


def cmd_smoke(args):
    exp_root, cvdp_data, state_root, hb_host = resolve_paths(args)
    url_env, key_env = detect_model_env(args)
    manifest = json.loads((exp_root / "PREFLIGHT.json").read_text("utf-8"))
    taskset_name = manifest.get("taskset", args.taskset)
    spec_ts = TASKSETS[taskset_name]
    ref_task = spec_ts["ref_task"]
    reserve_sec = int(spec_ts["reserve_seconds"])
    practice_ids, exam_ids, groups = load_cvdp_split(REPO_ROOT, taskset_name)
    dsh_stock_shared = exp_root / "shared/dsh-v0-stock"
    targets = [] if args.dev_only else (["claude-code", "dsh"] if args.solver == "both" else [args.solver])
    smoke_run_sec = reserve_sec + max(60, int(args.agent_seconds))

    for solver in targets:
        print(f"\n=== Smoke Testing {solver} on 1 Task ({ref_task}, {smoke_run_sec - reserve_sec}s agent cap) ===")
        scen = exp_root / "runs" / f"_smoke-{solver}-scenario"
        state = state_root / f"_smoke-{solver}-state"
        if state.exists():
            subprocess.run(["chmod", "-R", "u+w", str(state)], check=False)
            shutil.rmtree(state)
        assemble_scenario(
            scen, taskset_name=taskset_name, solver=solver, developer=None,
            practice_ids=practice_ids, exam_ids=exam_ids, groups=groups,
            cvdp_data_root=cvdp_data, hb_host=hb_host, dsh_stock_shared=dsh_stock_shared,
            dev_images={}, model=args.model, url_env=url_env, key_env=key_env,
            run_seconds=smoke_run_sec, copy_practice_files=False,
        )
        hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "plan", "--test", "--task", ref_task)
        prev = hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "plan", "--task", ref_task)
        pid = prev["plan_id"]
        chk = hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "check", "--task", ref_task, "--seconds", str(smoke_run_sec))
        if not chk.get("ok"):
            raise RuntimeError(f"Offline access check failed for {solver}: {json.dumps(chk, indent=2)}")
        print("  [ok] offline access check (score_empty + no-model isolation run + enter hb-host --version)")
        hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "baseline", "--task", ref_task, "--accept-plan", pid)
        rec = json.loads((state / "dev/runs/r0001/record.json").read_text("utf-8"))
        usage = json.loads((state / "dev/runs/r0001/usage.json").read_text("utf-8"))
        inv = rec.get("invalid") or {}
        pc = usage.get("param_checks") or {}
        print(f"  [ok] real-model verdict       : {inv.get('verdict')} (score={rec.get('score')}, wait={usage.get('wait_wall_seconds')}s)")
        if inv.get("verdict") != "valid" or pc.get("first_failure_path") is not None:
            raise RuntimeError(f"Smoke test did not produce a clean valid run for {solver}!")

    prepared_devs = [k for k, v in (manifest.get("experiments") or {}).items() if v.get("kind") == "research-v2"]
    for exp_key in prepared_devs[:1] if not args.all_devs else prepared_devs:
        entry = manifest["experiments"][exp_key]
        dev_scen = Path(entry["dev"]["scenario"])
        site_cfg = json.loads((dev_scen / "site.json").read_text("utf-8"))
        dev_prod = entry["developer"]
        dev_img = site_cfg["developer_container"]["image"]
        print(f"\n=== Smoke Testing {exp_key.upper()} Real Go `hb-host develop` + Offline {dev_prod} Container (120s cap) ===")
        scen = exp_root / f"runs/_smoke-{exp_key}-dev-scenario"
        state = state_root / f"_smoke-{exp_key}-dev-state"
        if state.exists():
            subprocess.run(["chmod", "-R", "u+w", str(state)], check=False)
            shutil.rmtree(state)
        assemble_scenario(
            scen, taskset_name=taskset_name, solver=entry["solver"], developer=dev_prod,
            practice_ids=[ref_task], exam_ids=[exam_ids[0]], groups=groups,
            cvdp_data_root=cvdp_data, hb_host=hb_host, dsh_stock_shared=dsh_stock_shared,
            dev_images={dev_prod: dev_img}, model=args.model, url_env=url_env, key_env=key_env,
            dev_seconds=120, copy_practice_files=True,
        )
        pid = qualify_and_plan_id(hb_host, scen, state, baseline_only=False)
        hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "develop", "--accept-plan", pid)
        rec = json.loads((state / "sessions/s0001/record.json").read_text("utf-8"))
        usage = rec.get("usage") or {}
        inf = usage.get("inference") or {}
        reqs = inf.get("admitted", usage.get("requests", 0))
        succ = inf.get("successful_responses", usage.get("successful_responses", 0))
        print(f"  [ok] s0001 finished           : requests={reqs}, successful_responses={succ}, seconds={rec.get('seconds')}")
        if int(reqs or 0) <= 0 or int(succ or 0) <= 0:
            raise RuntimeError(f"{exp_key.upper()} developer smoke made no successful model request!")
    print("\nALL SMOKE CHECKS PASSED. Safe to run `launch`.")


def _is_populated_state_dir(sdir: Path) -> bool:
    if not sdir.exists():
        return False
    candidates = [sdir]
    if sdir.is_dir():
        candidates.extend(p for p in sdir.iterdir() if p.is_dir())
    for cand in candidates:
        if (
            (cand / "ledger_events.jsonl").is_file()
            or (cand / "ledger/ledger.jsonl").is_file()
            or (cand / "dev/runs").is_dir()
            or (cand / "dev/scores").is_dir()
            or (cand / "sessions").is_dir()
        ):
            return True
    return False


def _fresh_export_harness(hb_host: Path, dev_state: str | Path, export_dir: Path) -> Path:
    export_dir.parent.mkdir(parents=True, exist_ok=True)
    tmp_export = export_dir.parent / f".{export_dir.name}.tmp.{os.getpid()}"
    if tmp_export.exists():
        subprocess.run(["chmod", "-R", "u+w", str(tmp_export)], check=False)
        shutil.rmtree(tmp_export)
    try:
        hb_json(hb_host, "--state", str(dev_state), "export", str(tmp_export))
        if not (tmp_export / "harness").is_dir():
            raise RuntimeError(f"hb-host export into {tmp_export} did not produce harness/")
        if export_dir.exists():
            subprocess.run(["chmod", "-R", "u+w", str(export_dir)], check=False)
            shutil.rmtree(export_dir)
        tmp_export.replace(export_dir)
    finally:
        if tmp_export.exists():
            subprocess.run(["chmod", "-R", "u+w", str(tmp_export)], check=False)
            shutil.rmtree(tmp_export, ignore_errors=True)
    return export_dir / "harness"


def _exit_marker_path(logs_dir: Path, slug: str) -> Path:
    return logs_dir / f"{slug}.exit.json"


def _spawn_detached(script_body: str, log_file: Path, exit_status_file: Path | None = None) -> int:
    log_file.parent.mkdir(parents=True, exist_ok=True)
    if exit_status_file is not None:
        exit_status_file.parent.mkdir(parents=True, exist_ok=True)
        exit_status_file.unlink(missing_ok=True)
        st_quoted = str(exit_status_file.resolve()).replace("'", "'\"'\"'")
        wrapped_body = (
            f"_hb_status_file='{st_quoted}'\n"
            '_hb_on_exit() {\n'
            '  local rc=$?\n'
            '  printf \'{"exit_code": %d, "finished_at": "%s"}\\n\' "$rc" "$(date -u +%FT%TZ)" > "${_hb_status_file}.tmp" '
            '&& mv -f "${_hb_status_file}.tmp" "${_hb_status_file}"\n'
            '}\n'
            'trap _hb_on_exit EXIT\n'
            + script_body
        )
    else:
        wrapped_body = script_body
    env = _hb_env()
    with log_file.open("ab") as out:
        p = subprocess.Popen(
            ["bash", "-euo", "pipefail", "-c", wrapped_body],
            env=env, stdin=subprocess.DEVNULL, stdout=out, stderr=subprocess.STDOUT,
            start_new_session=True,
        )
    return p.pid


def cmd_launch(args):
    exp_root, _, _, hb_host = resolve_paths(args)
    detect_model_env(args)
    manifest = json.loads((exp_root / "PREFLIGHT.json").read_text("utf-8"))
    taskset_name = manifest["taskset"]
    ref_task = TASKSETS[taskset_name]["ref_task"]
    check_sec = int(TASKSETS[taskset_name]["reserve_seconds"]) + 120
    entry = manifest["experiments"][args.exp]
    slug = EXPERIMENTS[args.exp]["slug"]
    logs_dir = exp_root / "logs"

    if entry["kind"] == "baseline":
        pr, ex = entry["practice"], entry["exam"]
        ex_rep = int(ex.get("repeats", 1))
        ex_cmd = (
            f'baseline --repeats {ex_rep} --accept-plan "{ex["plan_id"]}"'
            if ex_rep > 1
            else f'go --until baseline --accept-plan "{ex["plan_id"]}"'
        )
        script = (
            f'"{hb_host}" --json --scenario "{pr["scenario"]}" --state "{pr["state"]}" '
            f'go --until baseline --accept-plan "{pr["plan_id"]}"\n'
            f'"{hb_host}" --json --scenario "{ex["scenario"]}" --state "{ex["state"]}" {ex_cmd}\n'
        )
        log_path = logs_dir / f"{slug}.log"
        pid = _spawn_detached(script, log_path, exit_status_file=_exit_marker_path(logs_dir, slug))
        print(f"Started {args.exp} ({slug}, exam_repeats={ex_rep}) in background: PID={pid}, log={log_path}")
        return

    dev = entry["dev"]
    current = preview_plan_id(hb_host, Path(dev["scenario"]), Path(dev["state"]), baseline_only=False)
    if not entry.get("cold_start_no_baseline") or current != dev["plan_id"]:
        sys.exit("Development plan changed; re-run `prepare` and `smoke` before `launch`.")

    label = args.exp.upper()
    exam_cmd = ""
    if args.auto_exam:
        self_py = f'"{sys.executable}" -B "{Path(__file__).resolve()}" --exp-root "{exp_root}" --cvdp-data-root "{manifest["cvdp_data_root"]}"'
        pr_flag = " --with-practice" if args.with_practice else ""
        exam_cmd = (
            f'\necho "=== [$(date -u +%FT%TZ)] Starting {label} Export + Unseen Exam{pr_flag} ==="\n'
            f'{self_py} launch-exam {args.exp} --foreground{pr_flag}\n'
            f'echo "=== [$(date -u +%FT%TZ)] {label} Full Pipeline Completed ==="\n'
        )
    script = (
        f'echo "=== [$(date -u +%FT%TZ)] {label} Stage 1: Offline Access Check ==="\n'
        f'"{hb_host}" --json --scenario "{dev["scenario"]}" --state "{dev["state"]}" check --task "{ref_task}" --seconds {check_sec}\n'
        f'echo "=== [$(date -u +%FT%TZ)] {label} Stage 2: Cold-Start Developer Session s0001 ==="\n'
        f'"{hb_host}" --json --scenario "{dev["scenario"]}" --state "{dev["state"]}" develop --accept-plan "{dev["plan_id"]}"\n'
        f'echo "=== [$(date -u +%FT%TZ)] {label} Stage 3: Finalize Delivery / Fallback ==="\n'
        f'"{hb_host}" --json --scenario "{dev["scenario"]}" --state "{dev["state"]}" go --accept-plan "{dev["plan_id"]}"'
        f'{exam_cmd}\n'
    )
    log_path = logs_dir / f"{slug}-dev.log"
    pid = _spawn_detached(script, log_path, exit_status_file=_exit_marker_path(logs_dir, slug))
    print(f"Started {args.exp} ({slug}) in COLD-START mode (auto_exam={args.auto_exam}, with_practice={args.with_practice}): PID={pid}, log={log_path}")


def cmd_launch_exam(args):
    exp_root, cvdp_data, state_root, hb_host = resolve_paths(args)
    url_env, key_env = detect_model_env(args)
    manifest = json.loads((exp_root / "PREFLIGHT.json").read_text("utf-8"))
    taskset_name = manifest["taskset"]
    entry = manifest["experiments"][args.exp]
    if entry["kind"] != "research-v2":
        sys.exit("launch-exam applies to development experiments (2a, 2b, 3a, 3b).")
    spec = EXPERIMENTS[args.exp]
    repeats = int(args.repeats if args.repeats is not None else entry.get("exam_repeats", 3))
    rdir = exp_root / "runs" / spec["slug"]
    export_dir = rdir / "exported"
    harness_dir = _fresh_export_harness(hb_host, entry["dev"]["state"], export_dir)

    practice_ids, exam_ids, groups = load_cvdp_split(REPO_ROOT, taskset_name)
    dsh_stock_shared = exp_root / "shared/dsh-v0-stock"
    exam_scen = Path(entry["exam_dir"])
    exam_state = Path(entry["exam_state"])
    assemble_scenario(
        exam_scen, taskset_name=taskset_name, solver=entry["solver"], developer=None,
        practice_ids=exam_ids, exam_ids=practice_ids, groups=groups,
        cvdp_data_root=cvdp_data, hb_host=hb_host, dsh_stock_shared=dsh_stock_shared,
        dev_images={}, model=manifest["model"], url_env=url_env, key_env=key_env,
        exam_repeats=repeats, copy_practice_files=False, harness_src=harness_dir,
    )
    eid = qualify_and_plan_id(hb_host, exam_scen, exam_state, baseline_only=True, repeats=repeats)
    run_argv = ("baseline", "--repeats", str(repeats), "--accept-plan", eid) if repeats > 1 else ("go", "--until", "baseline", "--accept-plan", eid)
    if args.foreground:
        hb_json(hb_host, "--scenario", str(exam_scen), "--state", str(exam_state), *run_argv)
        print(f"Finished {len(exam_ids)}-task unseen exam (x{repeats}) for {args.exp} ({spec['slug']}).")
    else:
        log_p = exp_root / "logs" / f"{spec['slug']}-exam.log"
        pid = _spawn_detached(
            f'"{hb_host}" --json --scenario "{exam_scen}" --state "{exam_state}" ' + " ".join(f'"{a}"' for a in run_argv),
            log_p, exit_status_file=_exit_marker_path(exp_root / "logs", f"{spec['slug']}-exam"),
        )
        print(f"Started {len(exam_ids)}-task unseen exam (x{repeats}) for {args.exp}: PID={pid}, log={log_p}")

    if args.with_practice:
        p_scen = Path(entry.get("practice_eval_dir") or (rdir / "practice-eval-scenario"))
        p_state = Path(entry.get("practice_eval_state") or (state_root / spec["slug"] / "practice-eval-state"))
        assemble_scenario(
            p_scen, taskset_name=taskset_name, solver=entry["solver"], developer=None,
            practice_ids=practice_ids, exam_ids=exam_ids, groups=groups,
            cvdp_data_root=cvdp_data, hb_host=hb_host, dsh_stock_shared=dsh_stock_shared,
            dev_images={}, model=manifest["model"], url_env=url_env, key_env=key_env,
            copy_practice_files=False, harness_src=harness_dir,
        )
        pid_p = qualify_and_plan_id(hb_host, p_scen, p_state, baseline_only=True, repeats=1)
        if args.foreground:
            hb_json(hb_host, "--scenario", str(p_scen), "--state", str(p_state), "go", "--until", "baseline", "--accept-plan", pid_p)
            print(f"Finished {len(practice_ids)}-task practice re-eval for {args.exp}.")
        else:
            log_p2 = exp_root / "logs" / f"{spec['slug']}-practice-eval.log"
            pid2 = _spawn_detached(
                f'"{hb_host}" --json --scenario "{p_scen}" --state "{p_state}" go --until baseline --accept-plan "{pid_p}"',
                log_p2, exit_status_file=_exit_marker_path(exp_root / "logs", f"{spec['slug']}-practice-eval"),
            )
            print(f"Started {len(practice_ids)}-task practice re-eval for {args.exp}: PID={pid2}, log={log_p2}")


def cmd_prepare_transfer(args):
    exp_root, cvdp_data, state_root, hb_host = resolve_paths(args, require_existing_exp=False)
    url_env, key_env = detect_model_env(args)
    exp_dir = Path(args.experience).resolve(strict=True)
    if not exp_dir.is_dir() or exp_dir.is_symlink():
        sys.exit(f"Audited experience path must be an ordinary directory: {exp_dir}")
    clean_state = bool(getattr(args, "clean_state", False))
    populated_existing: list[Path] = []
    for idx in range(1, args.pairs + 1):
        for arm in ("control", "treatment"):
            sdir_chk = state_root / f"transfer-pair{idx}-{arm}"
            if _is_populated_state_dir(sdir_chk):
                populated_existing.append(sdir_chk)
    if populated_existing and not clean_state:
        joined = ", ".join(str(p) for p in populated_existing)
        raise RuntimeError(
            f"Refusing to clobber existing populated transfer state directory without --clean-state: {joined}"
        )

    taskset_name = args.taskset
    spec_ts = TASKSETS[taskset_name]
    repeats = int(args.exam_repeats if args.exam_repeats is not None else spec_ts["exam_repeats"])
    facts = check_host_assets(hb_host, cvdp_data, taskset_name, require_docker=True)
    practice_ids, exam_ids, groups = load_cvdp_split(REPO_ROOT, taskset_name)
    dev_images, dsh_stock_shared = _prepare_dev_images(cvdp_data, exp_root)

    pairs_manifest = {
        "facts": facts, "taskset": taskset_name, "experience_dir": str(exp_dir),
        "developer": args.developer, "solver": args.solver, "model": args.model,
        "url_env": url_env, "key_env": key_env, "exam_repeats": repeats,
        "cvdp_data_root": str(cvdp_data), "pairs": {},
    }
    for idx in range(1, args.pairs + 1):
        pair_key = f"pair{idx}"
        pairs_manifest["pairs"][pair_key] = {}
        for arm in ("control", "treatment"):
            slug = f"transfer-{pair_key}-{arm}"
            rdir = exp_root / "runs" / slug
            sdir = state_root / slug
            if clean_state:
                if sdir.exists():
                    subprocess.run(["chmod", "-R", "u+w", str(sdir)], check=False)
                    shutil.rmtree(sdir)
                if (rdir / "exported").exists():
                    subprocess.run(["chmod", "-R", "u+w", str(rdir / "exported")], check=False)
                    shutil.rmtree(rdir / "exported")
            elif sdir.exists() and not _is_populated_state_dir(sdir):
                shutil.rmtree(sdir)
            assemble_scenario(
                rdir / "dev-scenario", taskset_name=taskset_name,
                solver=args.solver, developer=args.developer,
                practice_ids=practice_ids, exam_ids=exam_ids, groups=groups,
                cvdp_data_root=cvdp_data, hb_host=hb_host, dsh_stock_shared=dsh_stock_shared,
                dev_images=dev_images, model=args.model, url_env=url_env, key_env=key_env,
                dev_seconds=args.dev_seconds, run_seconds=args.run_seconds,
                parallel_runs=args.parallel_runs, exam_repeats=repeats, copy_practice_files=True,
            )
            if arm == "treatment":
                hb_json(hb_host, "--scenario", str(rdir / "dev-scenario"), "--state", str(sdir / "dev-state"),
                        "add-material", str(exp_dir), "--note", "audited-stage1-experience")
            pid = qualify_and_plan_id(hb_host, rdir / "dev-scenario", sdir / "dev-state", baseline_only=False)
            pairs_manifest["pairs"][pair_key][arm] = {
                "slug": slug, "scenario": str(rdir / "dev-scenario"),
                "state": str(sdir / "dev-state"), "plan_id": pid,
                "exam_dir": str(rdir / "exam-scenario"), "exam_state": str(sdir / "exam-state"),
                "practice_eval_dir": str(rdir / "practice-eval-scenario"),
                "practice_eval_state": str(sdir / "practice-eval-state"),
            }
            print(f"  [ok] {pair_key}/{arm} qualified: plan_id={pid[:12]}...")
    out_p = exp_root / "TRANSFER_PREFLIGHT.json"
    out_p.write_text(json.dumps(pairs_manifest, indent=2) + "\n", encoding="utf-8")
    print(f"\nSaved {args.pairs}-pair transfer preflight to {out_p}.")


def cmd_launch_transfer(args):
    exp_root, _, _, hb_host = resolve_paths(args)
    tm = json.loads((exp_root / "TRANSFER_PREFLIGHT.json").read_text("utf-8"))
    taskset_name = tm["taskset"]
    ref_task = TASKSETS[taskset_name]["ref_task"]
    check_sec = int(TASKSETS[taskset_name]["reserve_seconds"]) + 120
    selected_pairs = [f"pair{i}" for i in args.pair] if args.pair else sorted(tm["pairs"])

    for pkey in selected_pairs:
        for arm in ("control", "treatment"):
            cell = tm["pairs"][pkey][arm]
            slug = cell["slug"]
            run_exam_snippet = ""
            if args.auto_exam:
                self_py = (
                    f'"{sys.executable}" -B "{Path(__file__).resolve()}" '
                    f'--exp-root "{exp_root}" --cvdp-data-root "{tm["cvdp_data_root"]}" --hb-host "{hb_host}"'
                )
                pr_flag = " --with-practice" if args.with_practice else ""
                run_exam_snippet = (
                    f'\necho "=== [$(date -u +%FT%TZ)] Starting {pkey}/{arm} Export + Unseen Exam{pr_flag} ==="\n'
                    f'{self_py} launch-transfer-exam {pkey} {arm} --foreground{pr_flag}\n'
                    f'echo "=== [$(date -u +%FT%TZ)] {pkey}/{arm} Full Pipeline Completed ==="\n'
                )
            script = (
                f'echo "=== [$(date -u +%FT%TZ)] {pkey}/{arm} Stage 1: Offline Access Check ==="\n'
                f'"{hb_host}" --json --scenario "{cell["scenario"]}" --state "{cell["state"]}" check --task "{ref_task}" --seconds {check_sec}\n'
                f'echo "=== [$(date -u +%FT%TZ)] {pkey}/{arm} Stage 2: Cold-Start Developer Session s0001 ==="\n'
                f'"{hb_host}" --json --scenario "{cell["scenario"]}" --state "{cell["state"]}" develop --accept-plan "{cell["plan_id"]}"\n'
                f'echo "=== [$(date -u +%FT%TZ)] {pkey}/{arm} Stage 3: Finalize Delivery / Fallback ==="\n'
                f'"{hb_host}" --json --scenario "{cell["scenario"]}" --state "{cell["state"]}" go --accept-plan "{cell["plan_id"]}"'
                f'{run_exam_snippet}\n'
            )
            log_p = exp_root / "logs" / f"{slug}.log"
            pid = _spawn_detached(script, log_p, exit_status_file=_exit_marker_path(exp_root / "logs", slug))
            print(f"Started {pkey}/{arm} ({slug}, auto_exam={args.auto_exam}, with_practice={args.with_practice}): PID={pid}, log={log_p}")


def cmd_launch_transfer_exam(args):
    exp_root, cvdp_data, state_root, hb_host = resolve_paths(args)
    url_env, key_env = detect_model_env(args)
    tm = json.loads((exp_root / "TRANSFER_PREFLIGHT.json").read_text("utf-8"))
    taskset_name = tm["taskset"]
    pkey = args.pair_key if args.pair_key.startswith("pair") else f"pair{args.pair_key}"
    cell = tm["pairs"][pkey][args.arm]
    slug = cell["slug"]
    repeats = int(args.repeats if args.repeats is not None else tm.get("exam_repeats", 3))
    rdir = exp_root / "runs" / slug
    export_dir = rdir / "exported"
    harness_dir = _fresh_export_harness(hb_host, cell["state"], export_dir)

    practice_ids, exam_ids, groups = load_cvdp_split(REPO_ROOT, taskset_name)
    dsh_stock_shared = exp_root / "shared/dsh-v0-stock"
    exam_scen = Path(cell["exam_dir"])
    exam_state = Path(cell["exam_state"])
    assemble_scenario(
        exam_scen, taskset_name=taskset_name, solver=tm["solver"], developer=None,
        practice_ids=exam_ids, exam_ids=practice_ids, groups=groups,
        cvdp_data_root=cvdp_data, hb_host=hb_host, dsh_stock_shared=dsh_stock_shared,
        dev_images={}, model=tm["model"], url_env=url_env, key_env=key_env,
        exam_repeats=repeats, copy_practice_files=False, harness_src=harness_dir,
    )
    eid = qualify_and_plan_id(hb_host, exam_scen, exam_state, baseline_only=True, repeats=repeats)
    run_argv = ("baseline", "--repeats", str(repeats), "--accept-plan", eid) if repeats > 1 else ("go", "--until", "baseline", "--accept-plan", eid)
    if args.foreground:
        hb_json(hb_host, "--scenario", str(exam_scen), "--state", str(exam_state), *run_argv)
        print(f"Finished {len(exam_ids)}-task unseen exam (x{repeats}) for {pkey}/{args.arm} ({slug}).")
    else:
        log_p = exp_root / "logs" / f"{slug}-exam.log"
        pid = _spawn_detached(
            f'"{hb_host}" --json --scenario "{exam_scen}" --state "{exam_state}" ' + " ".join(f'"{a}"' for a in run_argv),
            log_p, exit_status_file=_exit_marker_path(exp_root / "logs", f"{slug}-exam"),
        )
        print(f"Started {len(exam_ids)}-task unseen exam (x{repeats}) for {pkey}/{args.arm}: PID={pid}, log={log_p}")

    if args.with_practice:
        p_scen = Path(cell.get("practice_eval_dir") or (rdir / "practice-eval-scenario"))
        p_state = Path(cell.get("practice_eval_state") or (state_root / slug / "practice-eval-state"))
        assemble_scenario(
            p_scen, taskset_name=taskset_name, solver=tm["solver"], developer=None,
            practice_ids=practice_ids, exam_ids=exam_ids, groups=groups,
            cvdp_data_root=cvdp_data, hb_host=hb_host, dsh_stock_shared=dsh_stock_shared,
            dev_images={}, model=tm["model"], url_env=url_env, key_env=key_env,
            copy_practice_files=False, harness_src=harness_dir,
        )
        pid_p = qualify_and_plan_id(hb_host, p_scen, p_state, baseline_only=True, repeats=1)
        if args.foreground:
            hb_json(hb_host, "--scenario", str(p_scen), "--state", str(p_state), "go", "--until", "baseline", "--accept-plan", pid_p)
            print(f"Finished {len(practice_ids)}-task practice re-eval for {pkey}/{args.arm} ({slug}).")
        else:
            log_p2 = exp_root / "logs" / f"{slug}-practice-eval.log"
            pid2 = _spawn_detached(
                f'"{hb_host}" --json --scenario "{p_scen}" --state "{p_state}" go --until baseline --accept-plan "{pid_p}"',
                log_p2, exit_status_file=_exit_marker_path(exp_root / "logs", f"{slug}-practice-eval"),
            )
            print(f"Started {len(practice_ids)}-task practice re-eval for {pkey}/{args.arm}: PID={pid2}, log={log_p2}")


def cmd_status(args):
    exp_root, _, _, hb_host = resolve_paths(args)
    pf = exp_root / "PREFLIGHT.json"
    if pf.is_file():
        manifest = json.loads(pf.read_text("utf-8"))
        for key, entry in manifest.get("experiments", {}).items():
            if entry["kind"] == "baseline":
                for part in ("practice", "exam"):
                    st = hb_json(hb_host, "--state", entry[part]["state"], "status")
                    print(f"[{key}/{part}] stage={st.get('stage')} active={bool(st.get('in_use') or st.get('go'))}")
            else:
                st = hb_json(hb_host, "--state", entry["dev"]["state"], "status")
                deliv = (st.get("delivery") or {}).get("delivered")
                print(f"[{key}/dev] stage={st.get('stage')} delivered={deliv} active={bool(st.get('in_use') or st.get('go'))}")
                if Path(entry["exam_state"]).is_dir():
                    est = hb_json(hb_host, "--state", entry["exam_state"], "status")
                    print(f"[{key}/exam] stage={est.get('stage')} active={bool(est.get('in_use') or est.get('go'))}")
    tf = exp_root / "TRANSFER_PREFLIGHT.json"
    if tf.is_file():
        tm = json.loads(tf.read_text("utf-8"))
        for pkey, arms in tm.get("pairs", {}).items():
            for arm, cell in arms.items():
                st = hb_json(hb_host, "--state", cell["state"], "status")
                deliv = (st.get("delivery") or {}).get("delivered")
                print(f"[transfer/{pkey}/{arm}] stage={st.get('stage')} delivered={deliv} active={bool(st.get('in_use') or st.get('go'))}")


def _count_baseline_slots(state_dir: str | Path) -> int:
    sd = Path(state_dir)
    ledger_p = sd / "ledger/ledger.jsonl"
    if not ledger_p.is_file():
        ledger_p = sd / "ledger_events.jsonl"
    if not ledger_p.is_file():
        return 0
    slots: set[tuple[str, int]] = set()
    try:
        for line in ledger_p.read_text("utf-8", errors="replace").splitlines():
            s = line.strip()
            if not s:
                continue
            try:
                ev = json.loads(s)
            except ValueError:
                continue
            if ev.get("kind") != "baseline_run":
                continue
            data = ev.get("data") or {}
            if isinstance(data, str):
                try:
                    data = json.loads(data)
                except ValueError:
                    continue
            task = data.get("task")
            rep = int(data.get("repeat") or 1)
            if isinstance(task, str) and task:
                slots.add((task, rep))
    except OSError:
        return 0
    return len(slots)


def _read_slug_exit_status(exp_root: Path, slug: str) -> dict:
    logs_dir = exp_root / "logs"
    marker = _exit_marker_path(logs_dir, slug)
    exit_code: int | None = None
    has_marker = False
    if marker.is_file():
        try:
            obj = json.loads(marker.read_text("utf-8"))
            if isinstance(obj.get("exit_code"), int):
                exit_code = int(obj["exit_code"])
                has_marker = True
        except (OSError, ValueError):
            pass
    log_error = False
    log_reason = None
    for cand in (logs_dir / f"{slug}.log", logs_dir / f"{slug}-dev.log"):
        if not cand.is_file():
            continue
        try:
            txt = cand.read_text("utf-8", errors="replace")
        except OSError:
            continue
        if '"code": "RUN_STOPPED"' in txt or '"ready": false' in txt or "access check " in txt and " failed" in txt:
            log_error = True
            for ln in txt.splitlines():
                if "reason" in ln or "failed" in ln or "ERROR" in ln:
                    log_reason = ln.strip()[:200]
                    break
    return {
        "has_marker": has_marker,
        "exit_code": exit_code,
        "log_error": log_error,
        "log_reason": log_reason,
    }


def _verify_wave_targets(exp_root: Path, targets: list[dict]) -> tuple[str, dict]:
    per_slug: dict[str, dict] = {}
    statuses: list[str] = []
    for tgt in targets:
        slug = tgt["slug"]
        ex_info = _read_slug_exit_status(exp_root, slug)
        exit_code = ex_info["exit_code"]
        rc_ok = (exit_code == 0) if ex_info["has_marker"] else (not ex_info["log_error"])
        st_rows = []
        tot_obs = 0
        tot_exp = 0
        all_states_ok = True
        for st in tgt["states"]:
            obs = _count_baseline_slots(st["path"])
            exp = int(st["expected_slots"])
            ok = obs >= exp and exp > 0
            if not ok:
                all_states_ok = False
            tot_obs += obs
            tot_exp += exp
            st_rows.append({
                "label": st["label"],
                "state": str(st["path"]),
                "observed_slots": obs,
                "expected_slots": exp,
                "ok": ok,
            })
        if rc_ok and all_states_ok:
            t_status = "completed"
        elif tot_obs == 0:
            t_status = "failed"
        else:
            t_status = "partial"
        statuses.append(t_status)
        per_slug[slug] = {
            "status": t_status,
            "exit_code": exit_code,
            "has_exit_marker": ex_info["has_marker"],
            "log_error": ex_info["log_error"],
            "log_reason": ex_info["log_reason"],
            "observed_slots": tot_obs,
            "expected_slots": tot_exp,
            "states": st_rows,
        }
    if statuses and all(s == "completed" for s in statuses):
        wave_status = "completed"
    elif statuses and all(s == "failed" for s in statuses):
        wave_status = "failed"
    else:
        wave_status = "partial"
    return wave_status, {"status": wave_status, "targets": per_slug}


def _has_recorded_runs(state_dir: str | Path) -> bool:
    runs_d = Path(state_dir) / "dev/runs"
    return runs_d.is_dir() and any(runs_d.glob("r*/record.json"))


def _active_slug_pids(exp_root: Path, state_root: Path, slug: str) -> list[int]:
    me = os.getpid()
    needles = (str(exp_root / "runs" / slug), str(state_root / slug))
    pids: list[int] = []
    proc_root = Path("/proc")
    if not proc_root.is_dir():
        return pids
    for entry in proc_root.iterdir():
        if not entry.name.isdigit():
            continue
        pid = int(entry.name)
        if pid == me:
            continue
        try:
            raw = (entry / "cmdline").read_bytes()
        except OSError:
            continue
        if not raw:
            continue
        cmd = raw.replace(b"\x00", b" ").decode("utf-8", "replace")
        if any(n in cmd for n in needles):
            pids.append(pid)
    return sorted(pids)


def _pid_alive(pid: int | None) -> bool:
    if not pid or pid <= 0:
        return False
    try:
        os.kill(int(pid), 0)
        return True
    except OSError:
        return False


def _wait_for_slugs(
    exp_root: Path, state_root: Path, slugs: list[str],
    write_state_fn, wave_name: str, poll_seconds: int = 30,
) -> None:
    while True:
        active = {s: _active_slug_pids(exp_root, state_root, s) for s in slugs}
        active = {s: p for s, p in active.items() if p}
        if not active:
            time.sleep(5)
            recheck = {s: _active_slug_pids(exp_root, state_root, s) for s in slugs}
            recheck = {s: p for s, p in recheck.items() if p}
            if not recheck:
                return
            active = recheck
        write_state_fn("running", wave_name, active)
        time.sleep(poll_seconds)


def cmd_queue_weekend(args):
    exp_root, cvdp_data, state_root, hb_host = resolve_paths(args)
    url_env, key_env = detect_model_env(args)
    tf_path = exp_root / "TRANSFER_PREFLIGHT.json"
    if not tf_path.is_file():
        sys.exit(f"Missing {tf_path}; run `prepare-transfer` first.")
    tm = json.loads(tf_path.read_text("utf-8"))
    q_path = exp_root / "WEEKEND_QUEUE.json"

    if not args.foreground:
        if q_path.is_file():
            old_q = json.loads(q_path.read_text("utf-8"))
            if old_q.get("status") == "running" and _pid_alive(old_q.get("pid")):
                print(f"Weekend queue is ALREADY running (PID={old_q['pid']}, wave={old_q.get('current_wave')}).")
                return
        if not args.skip_baselines:
            pf_path = exp_root / "PREFLIGHT.json"
            existing_exps = json.loads(pf_path.read_text("utf-8")).get("experiments", {}) if pf_path.is_file() else {}
            need_b = [k for k in ("1a", "1c") if k not in existing_exps]
            if need_b:
                print(f"=== Pre-qualifying Stage 2 Stock Baselines ({need_b}) on {tm['taskset']} (0 Model Calls) ===")
                prep_ns = argparse.Namespace(
                    exp_root=str(exp_root), cvdp_data_root=str(cvdp_data), state_root=str(state_root),
                    hb_host=str(hb_host), taskset=tm["taskset"], model=tm["model"],
                    url_env=url_env, key_env=key_env, only=need_b, clean_state=False,
                    dev_seconds=None, run_seconds=None, parallel_runs=None,
                    exam_repeats=int(tm.get("exam_repeats", 3)),
                )
                cmd_prepare(prep_ns)

        log_p = exp_root / "logs" / "weekend-queue.log"
        log_p.parent.mkdir(parents=True, exist_ok=True)
        cmd_argv = [
            sys.executable, "-B", str(Path(__file__).resolve()),
            "--exp-root", str(exp_root), "--cvdp-data-root", str(cvdp_data),
            "--state-root", str(state_root), "--hb-host", str(hb_host),
            "--taskset", tm["taskset"], "--model", tm["model"],
            "queue-weekend", "--foreground",
        ]
        if args.skip_baselines:
            cmd_argv.append("--skip-baselines")
        if args.s1_exp_root:
            cmd_argv += ["--s1-exp-root", str(Path(args.s1_exp_root).expanduser().resolve())]
        with log_p.open("ab") as out:
            proc = subprocess.Popen(
                cmd_argv, env=_hb_env(), stdin=subprocess.DEVNULL,
                stdout=out, stderr=subprocess.STDOUT, start_new_session=True,
            )
        print(f"\n=== Weekend Autopilot Queue Armed (PID={proc.pid}) ===")
        print(f"  Queue log  : {log_p}")
        print(f"  State file : {q_path}")
        print("  Schedule   : Wave 1 (wait Pair 1) -> Wave 2 (Pair 2) -> Wave 3 (Pair 3)"
              + ("" if args.skip_baselines else " -> Wave 4 (Stage 2 Stock v0 Baselines 1A+1C)")
              + (" -> Wave 5 (Stage 1 3A Practice fill-in + Memory feedback)" if args.s1_exp_root else ""))
        return

    completed_waves: list[str] = []
    partial_waves: list[str] = []
    failed_waves: list[str] = []
    wave_results: dict[str, dict] = {}

    def write_q(status: str, wave: str, active: dict | None = None) -> None:
        now = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        payload = {
            "pid": os.getpid(), "status": status, "current_wave": wave,
            "completed_waves": completed_waves,
            "partial_waves": partial_waves,
            "failed_waves": failed_waves,
            "wave_results": wave_results,
            "active_slugs": active or {},
            "updated_at": now,
        }
        tmp = q_path.with_suffix(".json.tmp")
        tmp.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
        tmp.replace(q_path)

    def log_msg(msg: str) -> None:
        now = datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")
        print(f"[{now}] {msg}", flush=True)

    def record_wave(wave_lbl: str, w_status: str, details: dict) -> None:
        wave_results[wave_lbl] = details
        if w_status == "completed":
            completed_waves.append(wave_lbl)
            log_msg(f"Completed {wave_lbl}.")
        elif w_status == "partial":
            partial_waves.append(wave_lbl)
            log_msg(f"PARTIAL {wave_lbl}: {json.dumps(details, sort_keys=True)}")
        else:
            failed_waves.append(wave_lbl)
            log_msg(f"FAILED {wave_lbl}: {json.dumps(details, sort_keys=True)}")

    log_msg("Weekend autopilot queue daemon started.")
    tm_prac_ids, tm_exam_ids, _ = load_cvdp_split(REPO_ROOT, tm["taskset"])
    tm_repeats = int(tm.get("exam_repeats", TASKSETS[tm["taskset"]]["exam_repeats"]))
    exp_exam_slots = len(tm_exam_ids) * tm_repeats
    exp_prac_slots = len(tm_prac_ids)

    pairs = sorted((tm.get("pairs") or {}).keys())
    for idx, pkey in enumerate(pairs, 1):
        pnum = int(pkey.removeprefix("pair"))
        slugs = [tm["pairs"][pkey]["control"]["slug"], tm["pairs"][pkey]["treatment"]["slug"]]
        active_now = [s for s in slugs if _active_slug_pids(exp_root, state_root, s)]
        done_now = [
            arm for arm in ("control", "treatment")
            if _count_baseline_slots(tm["pairs"][pkey][arm]["exam_state"]) >= exp_exam_slots
        ]
        wave_lbl = f"Wave {idx}: Stage 2 {pkey} (control + treatment)"
        if not active_now and len(done_now) < 2:
            log_msg(f"Launching {wave_lbl} ...")
            lt_ns = argparse.Namespace(
                exp_root=str(exp_root), cvdp_data_root=str(cvdp_data), state_root=str(state_root),
                hb_host=str(hb_host), taskset=tm["taskset"], model=tm["model"],
                url_env=url_env, key_env=key_env, pair=[pnum], auto_exam=True, with_practice=True,
            )
            cmd_launch_transfer(lt_ns)
            time.sleep(3)
        else:
            log_msg(f"Attaching to {wave_lbl} (active={active_now}, done={done_now}) ...")
        _wait_for_slugs(exp_root, state_root, slugs, write_q, wave_lbl)
        wave_targets = []
        for arm in ("control", "treatment"):
            cell = tm["pairs"][pkey][arm]
            req_states = [{"label": "exam", "path": cell["exam_state"], "expected_slots": exp_exam_slots}]
            if cell.get("practice_eval_state"):
                req_states.append({"label": "practice_eval", "path": cell["practice_eval_state"], "expected_slots": exp_prac_slots})
            wave_targets.append({"slug": cell["slug"], "states": req_states})
        w_st, w_det = _verify_wave_targets(exp_root, wave_targets)
        record_wave(wave_lbl, w_st, w_det)

    if not args.skip_baselines and (exp_root / "PREFLIGHT.json").is_file():
        pf = json.loads((exp_root / "PREFLIGHT.json").read_text("utf-8"))
        pf_prac_ids, pf_exam_ids, _ = load_cvdp_split(REPO_ROOT, pf["taskset"])
        b_keys = [k for k in ("1a", "1c") if k in pf.get("experiments", {})]
        if b_keys:
            wave_b = f"Wave {len(pairs) + 1}: Stage 2 Stock v0 Baselines ({', '.join(k.upper() for k in b_keys)})"
            b_slugs = [EXPERIMENTS[k]["slug"] for k in b_keys]
            b_targets = []
            for k in b_keys:
                bslug = EXPERIMENTS[k]["slug"]
                b_entry = pf["experiments"][k]
                b_rep = int(b_entry["exam"].get("repeats", pf.get("exam_repeats", 3)))
                b_exp_exam = len(pf_exam_ids) * b_rep
                b_exp_prac = len(pf_prac_ids) * int(b_entry["practice"].get("repeats", 1))
                ex_done = (
                    _count_baseline_slots(b_entry["exam"]["state"]) >= b_exp_exam
                    and _count_baseline_slots(b_entry["practice"]["state"]) >= b_exp_prac
                )
                if not _active_slug_pids(exp_root, state_root, bslug) and not ex_done:
                    log_msg(f"Launching Stage 2 stock baseline {k.upper()} ({bslug}) ...")
                    l_ns = argparse.Namespace(
                        exp_root=str(exp_root), cvdp_data_root=str(cvdp_data), state_root=str(state_root),
                        hb_host=str(hb_host), taskset=pf["taskset"], model=pf["model"],
                        url_env=url_env, key_env=key_env, exp=k, auto_exam=False, with_practice=False,
                    )
                    cmd_launch(l_ns)
                    time.sleep(2)
                b_targets.append({
                    "slug": bslug,
                    "states": [
                        {"label": "practice", "path": b_entry["practice"]["state"], "expected_slots": b_exp_prac},
                        {"label": "exam", "path": b_entry["exam"]["state"], "expected_slots": b_exp_exam},
                    ],
                })
            _wait_for_slugs(exp_root, state_root, b_slugs, write_q, wave_b)
            wb_st, wb_det = _verify_wave_targets(exp_root, b_targets)
            record_wave(wave_b, wb_st, wb_det)

    if args.s1_exp_root:
        s1_root = Path(args.s1_exp_root).expanduser().resolve()
        s1_pf = s1_root / "PREFLIGHT.json"
        if s1_pf.is_file():
            s1_m = json.loads(s1_pf.read_text("utf-8"))
            e3a = (s1_m.get("experiments") or {}).get("3a")
            if e3a:
                p_state = Path(e3a.get("practice_eval_state") or (Path(s1_m["state_root"]) / "3a-dsh-dev-claude/practice-eval-state"))
                p_scen = Path(e3a.get("practice_eval_dir") or (s1_root / "runs/3a-dsh-dev-claude/practice-eval-scenario"))
                exp_h = s1_root / "runs/3a-dsh-dev-claude/exported/harness"
                p_ids, x_ids, grps = load_cvdp_split(REPO_ROOT, s1_m["taskset"])
                if exp_h.is_dir() and _count_baseline_slots(p_state) < len(p_ids):
                    wave_s1 = "Wave Final: Stage 1 3A Practice(24) Fill-in"
                    write_q("running", wave_s1, {"3a-practice-eval": [os.getpid()]})
                    log_msg(f"Running {wave_s1} ...")
                    s1_err = None
                    try:
                        assemble_scenario(
                            p_scen, taskset_name=s1_m["taskset"], solver=e3a["solver"], developer=None,
                            practice_ids=p_ids, exam_ids=x_ids, groups=grps,
                            cvdp_data_root=Path(s1_m["cvdp_data_root"]), hb_host=hb_host,
                            dsh_stock_shared=s1_root / "shared/dsh-v0-stock", dev_images={},
                            model=s1_m["model"], url_env=url_env, key_env=key_env,
                            copy_practice_files=False, harness_src=exp_h,
                        )
                        pid_p = qualify_and_plan_id(hb_host, p_scen, p_state, baseline_only=True, repeats=1)
                        hb_json(hb_host, "--scenario", str(p_scen), "--state", str(p_state), "go", "--until", "baseline", "--accept-plan", pid_p)
                    except Exception as exc:
                        s1_err = str(exc)
                    obs_s1 = _count_baseline_slots(p_state)
                    s1_ok = (s1_err is None) and (obs_s1 >= len(p_ids))
                    s1_st = "completed" if s1_ok else ("failed" if obs_s1 == 0 else "partial")
                    record_wave(wave_s1, s1_st, {
                        "status": s1_st, "observed_slots": obs_s1,
                        "expected_slots": len(p_ids), "error": s1_err,
                    })

    if os.environ.get("EXPERIENCE_MEMORY_TOKEN"):
        conn_py = REPO_ROOT / "tools/connectors/experience_memory_http.py"
        if conn_py.is_file():
            for pkey in pairs:
                t_state = tm["pairs"][pkey]["treatment"]["state"]
                if Path(t_state).is_dir():
                    subprocess.run([sys.executable, "-B", str(conn_py), "feedback", "--state", t_state],
                                   env=_hb_env(), check=False)

    if not failed_waves and not partial_waves:
        write_q("completed", "all_waves_done", {})
        log_msg("ALL WEEKEND AUTOPILOT WAVES COMPLETED SUCCESSFULLY.")
    elif not completed_waves and not partial_waves:
        write_q("failed", "all_waves_done", {})
        log_msg(f"WEEKEND AUTOPILOT FINISHED WITH FAILURES: status=failed, failed_waves={failed_waves}")
    else:
        write_q("partial", "all_waves_done", {})
        log_msg(
            f"WEEKEND AUTOPILOT FINISHED INCOMPLETE: status=partial, "
            f"completed={completed_waves}, partial={partial_waves}, failed={failed_waves}"
        )


def cmd_report(args):
    exp_root, _, _, hb_host = resolve_paths(args)
    q_path = exp_root / "WEEKEND_QUEUE.json"
    if q_path.is_file():
        q = json.loads(q_path.read_text("utf-8"))
        alive = _pid_alive(q.get("pid"))
        q_st = q.get("status")
        if q_st == "running" and not alive:
            q_st = "stopped"
        print(f"=== Weekend Autopilot Queue: status={q_st} (PID={q.get('pid')}) | current={q.get('current_wave')} | done={len(q.get('completed_waves') or [])} ===")
    status_fn = lambda state_dir: hb_json(hb_host, "--state", str(state_dir), "status")
    if (exp_root / "PREFLIGHT.json").is_file():
        print_cvdp_report(REPO_ROOT, exp_root, status_fn)
    if (exp_root / "TRANSFER_PREFLIGHT.json").is_file():
        print_transfer_report(REPO_ROOT, exp_root, status_fn)
    if not (exp_root / "PREFLIGHT.json").is_file() and not (exp_root / "TRANSFER_PREFLIGHT.json").is_file():
        raise RuntimeError(f"Neither PREFLIGHT.json nor TRANSFER_PREFLIGHT.json found under {exp_root}")


def cmd_export_bundle(args):
    exp_root, _, _, _ = resolve_paths(args)
    out_dir = Path(args.out_dir or (exp_root / "export_chunks")).resolve()
    extras = [Path(p).expanduser().resolve() for p in (args.extra_exp_root or [])]
    res = export_experiment_chunks(
        exp_root, out_dir,
        extra_exp_roots=extras,
        only=args.only, max_lines=args.max_lines,
        line_width=args.line_width, max_kb=args.max_kb,
        with_rtl=args.with_rtl, compact=(not args.full),
    )
    print(f"=== Exported CVDP Fine-Grained Analysis Bundle ({res['num_chunks']} chunk file(s), <= {res['max_lines_per_chunk']} lines, max {res['max_chunk_bytes']:,} bytes each) ===")
    print(f"  Experiments packed : {res['experiments']} ({res['runs_packed']} runs)")
    print(f"  Compression        : {res['raw_tar_bytes']:,} bytes -> {res['xz_bytes']:,} bytes (.tar.xz)")
    print(f"  Archive SHA-256    : {res['archive_sha256']}")
    print(f"  Chunk directory    : {out_dir}")
    for fp in res["files"]:
        p = Path(fp)
        n_ln = sum(1 for _ in p.open("r", encoding="utf-8"))
        print(f"    - {fp}  ({n_ln} lines, {p.stat().st_size:,} bytes)")


def cmd_import_bundle(args):
    sources = [Path(p) for p in args.sources]
    out_dir = Path(args.out).resolve()
    res = import_experiment_chunks(sources, out_dir)
    print(f"=== Verified & Extracted {res['chunks_verified']} Chunk(s) -> {res['out_dir']} ({res['extracted_bytes']:,} bytes) ===")


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--exp-root", default=".", help="Experiment workspace root (e.g. ~/hb_cvdp_run)")
    ap.add_argument("--cvdp-data-root", default=None, help="CVDP dataset & materialized tasks root (default: /localdata/$USER/cvdp)")
    ap.add_argument("--state-root", default=None, help="State directory (default: <cvdp-data-root>/<exp>_state)")
    ap.add_argument("--hb-host", default=None, help="Path to static hb-host binary")
    ap.add_argument("--taskset", choices=tuple(TASKSETS.keys()), default="cvdp-agentic-oss")
    ap.add_argument("--model", default=DEFAULT_MODEL)
    ap.add_argument("--url-env", default=None)
    ap.add_argument("--key-env", default=None)
    sub = ap.add_subparsers(dest="cmd", required=True)

    p_boot = sub.add_parser("bootstrap", help="Clone CVDP v1.2.2, download v1.1.0 datasets, build offline images & materialize tasks")
    p_boot.add_argument("--all-tasksets", action="store_true", help="Materialize both Stage 1 (92) and Stage 2 Heavy (75) tasksets")
    p_boot.add_argument("--skip-images", action="store_true", help="Only download and materialize tasks without building Docker images")
    p_boot.add_argument("--claude-donor", default=None, help="Optional existing image containing /opt/claude-code")
    p_boot.add_argument("--dsh-donor", default=None, help="Optional existing image containing /opt/hb-dsh")
    p_boot.add_argument("--dsh-v0-dir", default=None, help="Optional existing stock DSH v0 harness directory")
    p_boot.add_argument("--rebuild-hb-host", action="store_true", help="Force rebuilding hb-host even if the binary already exists")
    p_boot.add_argument("--plan-only-out", default=None, help="Compile canonical v2 verifier_plans.json(.gz) to this path without touching cvdp-data-root")

    p_prep = sub.add_parser("prepare", help="Verify assets, build non-root dev images, assemble & qualify CVDP experiments (0 model calls)")
    p_prep.add_argument("--only", nargs="+", choices=tuple(EXPERIMENTS.keys()), default=["1a", "1c", "2a", "2b", "3a", "3b"])
    p_prep.add_argument("--clean-state", action="store_true")
    p_prep.add_argument("--dev-seconds", type=int, default=None)
    p_prep.add_argument("--run-seconds", type=int, default=None)
    p_prep.add_argument("--parallel-runs", type=int, default=None)
    p_prep.add_argument("--exam-repeats", type=int, default=None)

    p_smoke = sub.add_parser("smoke", help="Run offline check + 1-task real-model solver & developer container smoke check")
    p_smoke.add_argument("--solver", choices=("both", "claude-code", "dsh"), default="both")
    p_smoke.add_argument("--dev-only", action="store_true")
    p_smoke.add_argument("--all-devs", action="store_true")
    p_smoke.add_argument("--agent-seconds", type=int, default=SMOKE_AGENT_SECONDS)

    p_launch = sub.add_parser("launch", help="Launch a prepared Stage 1 experiment (1a, 1c, 2a, 2b, 3a, 3b)")
    p_launch.add_argument("exp", choices=tuple(EXPERIMENTS.keys()))
    p_launch.add_argument("--auto-exam", action="store_true", help="Automatically chain 3-repeat unseen exam after dev finishes")
    p_launch.add_argument("--with-practice", action="store_true", help="With --auto-exam, also re-evaluate practice set for full 92-task table")

    p_exam = sub.add_parser("launch-exam", help="Export delivered harness and launch multi-repeat unseen exam")
    p_exam.add_argument("exp", choices=("2a", "2b", "3a", "3b"))
    p_exam.add_argument("--repeats", type=int, default=None)
    p_exam.add_argument("--foreground", action="store_true")
    p_exam.add_argument("--with-practice", action="store_true")

    p_pt = sub.add_parser("prepare-transfer", help="Prepare Stage 2 paired experience-transfer experiments (Control vs Treatment)")
    p_pt.add_argument("--experience", required=True, help="Path to audited Stage 1 experience directory")
    p_pt.add_argument("--pairs", type=int, default=3)
    p_pt.add_argument("--developer", choices=("claude-code", "dsh"), default="claude-code")
    p_pt.add_argument("--solver", choices=("claude-code", "dsh"), default="claude-code")
    p_pt.add_argument("--dev-seconds", type=int, default=None)
    p_pt.add_argument("--run-seconds", type=int, default=None)
    p_pt.add_argument("--parallel-runs", type=int, default=None)
    p_pt.add_argument("--exam-repeats", type=int, default=None)
    p_pt.add_argument("--clean-state", action="store_true", help="Explicitly delete existing populated transfer state and exported harness directories")

    p_lt = sub.add_parser("launch-transfer", help="Launch prepared Stage 2 paired experience-transfer runs")
    p_lt.add_argument("--pair", type=int, nargs="*", default=None, help="Specific pair indices (e.g. 1 2 3); default: all")
    p_lt.add_argument("--auto-exam", action="store_true")
    p_lt.add_argument("--with-practice", action="store_true", help="With --auto-exam, also evaluate delivered harness on practice set")

    p_lte = sub.add_parser("launch-transfer-exam", help="Export delivered transfer harness and run unseen exam")
    p_lte.add_argument("pair_key", help="Pair key or number (e.g. pair1 or 1)")
    p_lte.add_argument("arm", choices=("control", "treatment"))
    p_lte.add_argument("--repeats", type=int, default=None)
    p_lte.add_argument("--foreground", action="store_true")
    p_lte.add_argument("--with-practice", action="store_true")

    p_qw = sub.add_parser("queue-weekend", help="Arm detached autopilot queue for Pair 1->2->3 + Stage 2 Stock Baselines + S1 3A fill-in")
    p_qw.add_argument("--skip-baselines", action="store_true", help="Skip Stage 2 Stock v0 baselines (1A + 1C)")
    p_qw.add_argument("--s1-exp-root", default=None, help="Optional Stage 1 exp-root (e.g. ~/hb_cvdp_s1) to fill 3A Practice(24)")
    p_qw.add_argument("--foreground", action="store_true", help=argparse.SUPPRESS)

    sub.add_parser("status", help="Inspect live status across all prepared experiments and transfer pairs")
    sub.add_parser("report", help="Print full Practice Pass@1, Exam Mean±Std, Exam Pass@3, versions, and invalid breakdown")

    p_exp = sub.add_parser("export-bundle", help="Compress & split fine-grained experiment details into small <=250-line text chunks")
    p_exp.add_argument("--extra-exp-root", action="append", default=[], help="Additional exp-root(s) to pack together (e.g. ~/hb_cvdp_s1)")
    p_exp.add_argument("--out-dir", default=None, help="Output folder for chunk files (default: <exp-root>/export_chunks)")
    p_exp.add_argument("--only", nargs="+", choices=tuple(EXPERIMENTS.keys()), default=None, help="Optional subset of experiments")
    p_exp.add_argument("--max-lines", type=int, default=220, help="Maximum lines per text chunk (default: 220, max: 250)")
    p_exp.add_argument("--line-width", type=int, default=64, help="Base64 characters per payload line (default: 64)")
    p_exp.add_argument("--max-kb", type=float, default=12.0, help="Maximum KB per chunk file (default: 12.0 KB)")
    p_exp.add_argument("--full", action="store_true", help="Disable compact SHA-stripping & intermediate version summarization")
    p_exp.add_argument("--with-rtl", action="store_true", help="Also pack every run's submitted .v/.sv RTL files")

    p_imp = sub.add_parser("import-bundle", help="Verify, reassemble, and extract chunked text files back into a local folder")
    p_imp.add_argument("sources", nargs="+", help="Directory containing part_*.txt or one/more chunk text files")
    p_imp.add_argument("--out", default="server_analysis_bundle", help="Destination directory for extracted bundle")

    args = ap.parse_args()
    {
        "bootstrap": cmd_bootstrap, "prepare": cmd_prepare, "smoke": cmd_smoke,
        "launch": cmd_launch, "launch-exam": cmd_launch_exam,
        "prepare-transfer": cmd_prepare_transfer, "launch-transfer": cmd_launch_transfer,
        "launch-transfer-exam": cmd_launch_transfer_exam, "queue-weekend": cmd_queue_weekend,
        "status": cmd_status, "report": cmd_report,
        "export-bundle": cmd_export_bundle, "import-bundle": cmd_import_bundle,
    }[args.cmd](args)


if __name__ == "__main__":
    main()
