#!/usr/bin/env python3
"""CLI for preparing, smoke-testing, launching, and inspecting the 4 Go hb-host ALW experiments."""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

REPO_ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(REPO_ROOT / "tools"))

from alw_matrix import (  # noqa: E402
    CLAUDE_IMAGE_ID, CLAUDE_MAX_OUTPUT_TOKENS, DEFAULT_MODEL, DEV_SECONDS,
    DSH_IMAGE_ID, EFFORT, EXPERIMENTS, GATEWAY_WAIT_SHARE_MAX, OTA_REF_TASK,
    PARALLEL_RUNS, RESERVE_SECONDS, RUN_SECONDS, SMOKE_RUN_SECONDS,
)
from alw_matrix.builder import (  # noqa: E402
    assemble_scenario, check_host_assets, copy_clean_tree, ensure_dev_image,
    load_alw_split, locate_dsh_v0_and_ota_ref,
)


def resolve_paths(args):
    exp_root = Path(args.exp_root).resolve(strict=True)
    alw_data = Path(args.alw_data_root or os.environ.get("HB_ALW_ROOT") or f"/localdata/{os.environ.get('USER', '')}").resolve(strict=True)
    state_root = Path(args.state_root or (alw_data / f"{exp_root.name}_state")).resolve()
    state_root.mkdir(parents=True, exist_ok=True)
    hb_host = Path(args.hb_host or (exp_root / "bin/hb-host")).resolve()
    harbor_bin = Path(shutil.which("harbor") or (Path.home() / ".local/bin/harbor")).resolve()
    alw_bin = Path(shutil.which("alw") or (Path.home() / ".local/bin/alw")).resolve()
    alw_repo = (alw_data / "AnalogLayoutWorld").resolve(strict=True)
    return exp_root, alw_data, state_root, hb_host, harbor_bin, alw_bin, alw_repo


def detect_model_env(args) -> tuple[str, str]:
    url_env, key_env = args.url_env, args.key_env
    if not url_env:
        url_env = "ANTHROPIC_BASE_URL" if os.environ.get("ANTHROPIC_BASE_URL") else "SSAP_GATEWAY"
    if not key_env:
        key_env = "ANTHROPIC_AUTH_TOKEN" if os.environ.get("ANTHROPIC_AUTH_TOKEN") else "SSAP_UPSTREAM_KEY"
    if not os.environ.get(url_env) or not os.environ.get(key_env):
        sys.exit(f"ERROR: model env vars {url_env} and/or {key_env} are not set in this shell.")
    return url_env, key_env


def hb_json(hb_host: Path, *argv: str) -> dict:
    env = dict(os.environ, HB_TRUSTED_NATIVE="1")
    p = subprocess.run([str(hb_host), "--json", *argv], env=env, text=True, capture_output=True)
    try:
        data = json.loads(p.stdout)
    except ValueError as exc:
        raise RuntimeError(f"hb-host {' '.join(argv)} failed (rc={p.returncode}): {p.stderr or p.stdout}") from exc
    if p.returncode != 0 and not data.get("ready"):
        raise RuntimeError(f"hb-host {' '.join(argv)} returned rc={p.returncode}: {json.dumps(data, indent=2)}")
    return data


def preview_plan_id(hb_host: Path, scen: Path, state: Path, *, baseline_only: bool) -> str:
    extra = ("--until", "baseline") if baseline_only else ()
    prev = hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "plan", *extra)
    pid = prev.get("plan_id")
    if not pid or not prev.get("launch_ready"):
        raise RuntimeError(f"Scenario {scen} not launch_ready: {json.dumps(prev, indent=2)}")
    if not baseline_only and prev.get("budget", {}).get("baseline", {}).get("max_runs") != 0:
        raise RuntimeError(f"{scen}: expected no practice pre-run; check the hb-host binary before launch")
    return pid


def qualify_and_plan_id(hb_host: Path, scen: Path, state: Path, *, baseline_only: bool = False) -> str:
    extra = ("--until", "baseline") if baseline_only else ()
    hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "plan", "--test", *extra)
    return preview_plan_id(hb_host, scen, state, baseline_only=baseline_only)


def cmd_prepare(args):
    exp_root, alw_data, state_root, hb_host, harbor_bin, alw_bin, alw_repo = resolve_paths(args)
    url_env, key_env = detect_model_env(args)
    print("=== 1. Verifying Host & Benchmark Assets ===")
    facts = check_host_assets(hb_host, alw_repo, harbor_bin, alw_bin)
    practice_ids, exam_ids, groups = load_alw_split(REPO_ROOT)
    dsh_v0_src, ota_gds = locate_dsh_v0_and_ota_ref(alw_data)
    dsh_stock_shared = exp_root / "shared/dsh-v0-stock"
    if not dsh_stock_shared.exists():
        copy_clean_tree(dsh_v0_src, dsh_stock_shared)

    print("=== 2. Preparing & Probing Non-Root Offline Developer Images ===")
    uid = os.getuid()
    cc_dev_img = ensure_dev_image(
        CLAUDE_IMAGE_ID, "/opt/claude-code", f"hb-alw-dev-claude:uid{uid}",
        "/opt/analog-layout/python/bin/python3.12 -B -V && /opt/claude-code/bin/claude --version",
    )
    dsh_dev_img = ensure_dev_image(
        DSH_IMAGE_ID, "/opt/hb-dsh", f"hb-alw-dev-dsh:uid{uid}",
        "HB_HARNESS=/stock /opt/hb-dsh/bin/dsh-from-snapshot --version",
        extra_mounts=("--mount", f"type=bind,src={dsh_stock_shared},dst=/stock,readonly"),
    )
    dev_images = {"claude-code": cc_dev_img, "dsh": dsh_dev_img}

    print("=== 3. Assembling Scenarios & Qualifying Official ALW Scorer (0 Model Calls) ===")
    common_kw = dict(
        groups=groups, alw_repo=alw_repo, harbor_bin=harbor_bin, alw_bin=alw_bin,
        hb_host=hb_host, dsh_v0_src=dsh_v0_src, dsh_stock_shared=dsh_stock_shared,
        ota_gds=ota_gds, dev_images=dev_images, model=args.model, url_env=url_env, key_env=key_env,
    )
    manifest = {"facts": facts, "state_root": str(state_root), "model": args.model,
                "url_env": url_env, "key_env": key_env, "experiments": {}}

    selected = tuple(args.only) if args.only else ("2b",)
    if "1c" in selected:
        r1c = exp_root / "runs" / EXPERIMENTS["1c"]["slug"]
        s1c = state_root / EXPERIMENTS["1c"]["slug"]
        assemble_scenario(r1c / "practice12-scenario", solver="claude-code", developer=None,
                          practice_ids=practice_ids, exam_ids=exam_ids, copy_practice_files=False, **common_kw)
        assemble_scenario(r1c / "exam28-scenario", solver="claude-code", developer=None,
                          practice_ids=exam_ids, exam_ids=practice_ids, copy_practice_files=False, **common_kw)
        p12_id = qualify_and_plan_id(hb_host, r1c / "practice12-scenario", s1c / "practice12-state", baseline_only=True)
        e28_id = qualify_and_plan_id(hb_host, r1c / "exam28-scenario", s1c / "exam28-state", baseline_only=True)
        manifest["experiments"]["1c"] = {
            "practice12": {"scenario": str(r1c / "practice12-scenario"), "state": str(s1c / "practice12-state"), "plan_id": p12_id},
            "exam28": {"scenario": str(r1c / "exam28-scenario"), "state": str(s1c / "exam28-state"), "plan_id": e28_id},
        }
        print(f"  [ok] 1c qualified: practice12={p12_id[:12]}..., exam28={e28_id[:12]}...")

    for key in [k for k in ("2b", "3a", "3b") if k in selected]:
        spec = EXPERIMENTS[key]
        rdir = exp_root / "runs" / spec["slug"]
        sdir = state_root / spec["slug"]
        if (sdir / "dev-state").exists() and args.clean_state:
            subprocess.run(["chmod", "-R", "u+w", str(sdir)], check=False)
            shutil.rmtree(sdir)
        assemble_scenario(rdir / "dev-scenario", solver=spec["solver"], developer=spec["developer"],
                          practice_ids=practice_ids, exam_ids=exam_ids, copy_practice_files=True, **common_kw)
        pid = qualify_and_plan_id(hb_host, rdir / "dev-scenario", sdir / "dev-state", baseline_only=False)
        manifest["experiments"][key] = {
            "cold_start_no_baseline": True,
            "dev": {"scenario": str(rdir / "dev-scenario"), "state": str(sdir / "dev-state"), "plan_id": pid},
            "exam28_dir": str(rdir / "exam28-scenario"),
            "exam28_state": str(sdir / "exam28-state"),
            "practice12_eval_dir": str(rdir / "practice12-eval-scenario"),
            "practice12_eval_state": str(sdir / "practice12-eval-state"),
        }
        print(f"  [ok] {key} ({spec['slug']}) qualified: plan_id={pid[:12]}...")

    out_file = exp_root / "PREFLIGHT.json"
    out_file.write_text(json.dumps(manifest, indent=2) + "\n")
    max_out_desc = f"{CLAUDE_MAX_OUTPUT_TOKENS}" if CLAUDE_MAX_OUTPUT_TOKENS else "stock product defaults (Claude=32000, DSH=256000)"
    print("\n=== 4. Locked Pre-Flight Charter Summary ===")
    print(f"  1. Dual-side effort           : developer={EFFORT}, solver={EFFORT}")
    print(f"  2. Max output tokens          : {max_out_desc}")
    print(f"  3. Time-only budgets          : dev_seconds={DEV_SECONDS}s (20h), run_seconds={RUN_SECONDS}s (3h+900s), dev_budget=None, run_budget=None, parallel={PARALLEL_RUNS}")
    print(f"  4. Gateway wait share rule    : {GATEWAY_WAIT_SHARE_MAX} (checked ONLY on timed_out==True against wait_wall_seconds union)")
    print("  5. Stock agent behavior       : unmodified stock Claude Code 2.1.302 & DSH 0.2.2-rc.3 compaction/tools; offline network_mode=none")
    print("  6. Development practice       : no pre-run; v0 on demand within the development budget")
    print(f"  7. Saved manifest             : {out_file} (prepared={list(selected)}; run `smoke` next before `launch`)")


def cmd_smoke(args):
    exp_root, alw_data, state_root, hb_host, harbor_bin, alw_bin, alw_repo = resolve_paths(args)
    url_env, key_env = detect_model_env(args)
    practice_ids, exam_ids, groups = load_alw_split(REPO_ROOT)
    dsh_v0_src, ota_gds = locate_dsh_v0_and_ota_ref(alw_data)
    dsh_stock_shared = exp_root / "shared/dsh-v0-stock"
    targets = [] if args.dev_only else (["claude-code", "dsh"] if args.solver == "both" else [args.solver])
    smoke_run_sec = RESERVE_SECONDS + max(60, int(args.agent_seconds))

    for solver in targets:
        print(f"\n=== Smoke Testing {solver} on 1 Task ({OTA_REF_TASK}, {smoke_run_sec - RESERVE_SECONDS}s agent cap) ===")
        scen = exp_root / "runs" / f"_smoke-{solver}-scenario"
        state = state_root / f"_smoke-{solver}-state"
        if state.exists():
            subprocess.run(["chmod", "-R", "u+w", str(state)], check=False)
            shutil.rmtree(state)
        assemble_scenario(
            scen, solver=solver, developer=None,
            practice_ids=practice_ids, exam_ids=exam_ids, groups=groups,
            alw_repo=alw_repo, harbor_bin=harbor_bin, alw_bin=alw_bin,
            hb_host=hb_host, dsh_v0_src=dsh_v0_src, dsh_stock_shared=dsh_stock_shared,
            ota_gds=ota_gds, dev_images={}, model=args.model, url_env=url_env, key_env=key_env,
            run_seconds=smoke_run_sec, copy_practice_files=False,
        )
        hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "plan", "--test", "--task", OTA_REF_TASK)
        prev = hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "plan", "--task", OTA_REF_TASK)
        pid = prev["plan_id"]
        # 1. Offline enter/no-model access check
        chk = hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "check", "--task", OTA_REF_TASK, "--seconds", "1020")
        if not chk.get("ok"):
            raise RuntimeError(f"Offline access check failed for {solver}: {json.dumps(chk, indent=2)}")
        print(f"  [ok] offline access check (score_empty + no-model run + enter hb-host --version)")
        # 2. One real-model 6-minute solver attempt
        hb_json(hb_host, "--scenario", str(scen), "--state", str(state),
                "baseline", "--task", OTA_REF_TASK, "--accept-plan", pid)
        rec = json.loads((state / "dev/runs/r0001/record.json").read_text())
        usage = json.loads((state / "dev/runs/r0001/usage.json").read_text())
        inv = rec.get("invalid") or {}
        pc = usage.get("param_checks") or {}
        inf = usage.get("inference") or {}
        rules_summary = {r["path"]: r["expected"] for r in (pc.get("rules") or [])}
        print(f"  [ok] real-model verdict       : {inv.get('verdict')} (reason={inv.get('reason')})")
        print(f"  [ok] inference / aux requests : admitted={inf.get('admitted')}, settled={inf.get('settled')}, aux={inf.get('auxiliary_requests')}")
        print(f"  [ok] verified gateway rules   : {rules_summary}, first_failure_path={pc.get('first_failure_path')}")
        print(f"  [ok] wait_wall_seconds / score: {usage.get('wait_wall_seconds')}s / score={rec.get('score')}")
        if inv.get("verdict") != "valid" or pc.get("first_failure_path") is not None:
            raise RuntimeError(f"Smoke test did not produce a clean valid run for {solver}!")

    manifest_path = exp_root / "PREFLIGHT.json"
    prepared_exps = []
    if manifest_path.is_file():
        prepared_exps = [k for k in ("2b", "3a", "3b")
                         if k in (json.loads(manifest_path.read_text()).get("experiments") or {})]
    for exp_key in prepared_exps:
        _smoke_dev_container(
            exp_key=exp_key, exp_root=exp_root, state_root=state_root, hb_host=hb_host,
            practice_ids=practice_ids, exam_ids=exam_ids, groups=groups,
            alw_repo=alw_repo, harbor_bin=harbor_bin, alw_bin=alw_bin,
            dsh_v0_src=dsh_v0_src, dsh_stock_shared=dsh_stock_shared, ota_gds=ota_gds,
            url_env=url_env, key_env=key_env, model=args.model,
        )
    ready_msg = ", ".join(prepared_exps) if prepared_exps else "experiments"
    print(f"\nALL SMOKE CHECKS PASSED. Safe to launch {ready_msg}.")


def _smoke_dev_container(
    *, exp_key: str, exp_root: Path, state_root: Path, hb_host: Path,
    practice_ids: list[str], exam_ids: list[str], groups: dict[str, str],
    alw_repo: Path, harbor_bin: Path, alw_bin: Path,
    dsh_v0_src: Path, dsh_stock_shared: Path, ota_gds: Path,
    url_env: str, key_env: str, model: str,
) -> None:
    spec = EXPERIMENTS[exp_key]
    dev_scen = exp_root / "runs" / spec["slug"] / "dev-scenario"
    if not (dev_scen / "site.json").is_file():
        return
    site_cfg = json.loads((dev_scen / "site.json").read_text())
    dev_prod = spec["developer"]
    dev_img = site_cfg["developer_container"]["image"]
    print(f"\n=== Smoke Testing {exp_key.upper()} Real Go `hb-host develop` + Offline {dev_prod} Container (120s cap) ===")
    scen = exp_root / f"runs/_smoke-{exp_key}-dev-scenario"
    state = state_root / f"_smoke-{exp_key}-dev-state"
    if state.exists():
        subprocess.run(["chmod", "-R", "u+w", str(state)], check=False)
        shutil.rmtree(state)
    assemble_scenario(
        scen, solver=spec["solver"], developer=dev_prod,
        practice_ids=[OTA_REF_TASK], exam_ids=[exam_ids[0]], groups=groups,
        alw_repo=alw_repo, harbor_bin=harbor_bin, alw_bin=alw_bin,
        hb_host=hb_host, dsh_v0_src=dsh_v0_src, dsh_stock_shared=dsh_stock_shared,
        ota_gds=ota_gds, dev_images={dev_prod: dev_img}, model=model,
        url_env=url_env, key_env=key_env, dev_seconds=120, copy_practice_files=True,
    )
    pid = qualify_and_plan_id(hb_host, scen, state, baseline_only=False)
    res = hb_json(hb_host, "--scenario", str(scen), "--state", str(state), "develop", "--accept-plan", pid)
    rec = json.loads((state / "sessions/s0001/record.json").read_text())
    usage = rec.get("usage") or {}
    ag = rec.get("agent_result") or {}
    inf = usage.get("inference") or {}
    reqs = inf.get("admitted", usage.get("requests", 0))
    succ = inf.get("successful_responses", usage.get("successful_responses", 0))
    op_events = 0
    ledger_p = state / "ledger/ledger.jsonl"
    if not ledger_p.is_file():
        ledger_p = state / "ledger"
    if ledger_p.is_file():
        op_events = sum(1 for ln in ledger_p.read_text().splitlines() if '"op_request"' in ln)
    print(f"  [ok] s0001 finished           : exit_code={ag.get('exit_code')}, timed_out={ag.get('timed_out')}, seconds={rec.get('seconds')}")
    print(f"  [ok] developer gateway usage  : requests={reqs}, successful_responses={succ}, hb_op_calls={op_events}")
    if int(reqs or 0) <= 0 or int(succ or 0) <= 0:
        raise RuntimeError(f"{exp_key.upper()} developer smoke made no successful model request: {json.dumps(res, indent=2)}")


def _spawn_detached(script_body: str, log_file: Path) -> int:
    log_file.parent.mkdir(parents=True, exist_ok=True)
    env = dict(os.environ, HB_TRUSTED_NATIVE="1")
    with log_file.open("ab") as out:
        p = subprocess.Popen(["bash", "-euo", "pipefail", "-c", script_body],
                             env=env, stdin=subprocess.DEVNULL, stdout=out, stderr=subprocess.STDOUT,
                             start_new_session=True)
    return p.pid


def cmd_launch(args):
    exp_root = Path(args.exp_root).resolve(strict=True)
    hb_host = Path(args.hb_host or (exp_root / "bin/hb-host")).resolve(strict=True)
    detect_model_env(args)
    manifest = json.loads((exp_root / "PREFLIGHT.json").read_text())
    entry = manifest["experiments"][args.exp]
    logs_dir = exp_root / "logs"

    if args.exp == "1c":
        p12, e28 = entry["practice12"], entry["exam28"]
        script = (
            f'{hb_host} --json --scenario "{p12["scenario"]}" --state "{p12["state"]}" '
            f'go --until baseline --accept-plan "{p12["plan_id"]}"\n'
            f'{hb_host} --json --scenario "{e28["scenario"]}" --state "{e28["state"]}" '
            f'go --until baseline --accept-plan "{e28["plan_id"]}"\n'
        )
        log_path = logs_dir / "1c-claude-v0-64k.log"
        pid = _spawn_detached(script, log_path)
        print(f"Started 1C (12 practice + 28 exam) in background: PID={pid}, log={log_path}")
        return

    dev = entry["dev"]
    slug = EXPERIMENTS[args.exp]["slug"]
    log_path = logs_dir / f"{slug}-dev.log"
    current = preview_plan_id(hb_host, Path(dev["scenario"]), Path(dev["state"]), baseline_only=False)
    if not entry.get("cold_start_no_baseline") or current != dev["plan_id"]:
        sys.exit("Development plan changed; review a new preflight and run smoke before launch.")
    if args.exp in ("2b", "3a", "3b"):
        label = args.exp.upper()
        # True cold-start R1 pipeline: run offline access check, then start session s0001 via `develop`
        # (zero pre-run baseline records in state/dev/runs/), then `go` to finish remaining 20h window
        # + fallback + delivery, and optionally auto-chain exam28 (+ practice12-eval).
        exam_cmd = ""
        if args.auto_exam:
            self_py = f'"{sys.executable}" -B "{Path(__file__).resolve()}" --exp-root "{exp_root}"'
            p12_flag = " --with-practice12" if args.with_practice12 else ""
            exam_cmd = (
                f'\necho "=== [$(date -u +%FT%TZ)] Starting {label} Export + Exam28{p12_flag} ==="\n'
                f'{self_py} launch-exam {args.exp} --foreground{p12_flag}\n'
                f'echo "=== [$(date -u +%FT%TZ)] {label} Full Pipeline Completed ==="\n'
            )
        script = (
            f'echo "=== [$(date -u +%FT%TZ)] {label} Stage 1: Offline Access Check ==="\n'
            f'{hb_host} --json --scenario "{dev["scenario"]}" --state "{dev["state"]}" check --task "{OTA_REF_TASK}" --seconds 1020\n'
            f'echo "=== [$(date -u +%FT%TZ)] {label} Stage 2: Cold-Start 20h Developer Session s0001 ==="\n'
            f'{hb_host} --json --scenario "{dev["scenario"]}" --state "{dev["state"]}" '
            f'develop --accept-plan "{dev["plan_id"]}"\n'
            f'echo "=== [$(date -u +%FT%TZ)] {label} Stage 3: Finalize Delivery / Fallback ==="\n'
            f'{hb_host} --json --scenario "{dev["scenario"]}" --state "{dev["state"]}" '
            f'go --accept-plan "{dev["plan_id"]}"'
            f'{exam_cmd}\n'
        )
        pid = _spawn_detached(script, log_path)
        print(f"Started {args.exp} ({slug}) in TRUE COLD-START mode (zero baseline, auto_exam={args.auto_exam}, with_practice12={args.with_practice12}): PID={pid}, log={log_path}")
    else:
        res = hb_json(hb_host, "--scenario", dev["scenario"], "--state", dev["state"],
                      "go", "--detach", "--accept-plan", dev["plan_id"])
        print(f"Started {args.exp} ({slug}) detached: PID={res.get('pid')}, log={res.get('log')}")


def cmd_launch_exam(args):
    if args.exp not in ("2b", "3a", "3b"):
        sys.exit("launch-exam applies to 2b, 3a, or 3b after development delivery finishes.")
    exp_root, alw_data, state_root, hb_host, harbor_bin, alw_bin, alw_repo = resolve_paths(args)
    url_env, key_env = detect_model_env(args)
    manifest = json.loads((exp_root / "PREFLIGHT.json").read_text())
    entry = manifest["experiments"][args.exp]
    spec = EXPERIMENTS[args.exp]
    rdir = exp_root / "runs" / spec["slug"]
    export_dir = rdir / "exported"
    if not (export_dir / "harness").is_dir():
        hb_json(hb_host, "--state", entry["dev"]["state"], "export", str(export_dir))
    practice_ids, exam_ids, groups = load_alw_split(REPO_ROOT)
    dsh_v0_src, ota_gds = locate_dsh_v0_and_ota_ref(alw_data)
    exam_scen = Path(entry["exam28_dir"])
    exam_state = Path(entry["exam28_state"])
    assemble_scenario(
        exam_scen, solver=spec["solver"], developer=None,
        practice_ids=exam_ids, exam_ids=practice_ids, groups=groups,
        alw_repo=alw_repo, harbor_bin=harbor_bin, alw_bin=alw_bin,
        hb_host=hb_host, dsh_v0_src=dsh_v0_src, dsh_stock_shared=exp_root / "shared/dsh-v0-stock",
        ota_gds=ota_gds, dev_images={}, model=manifest["model"],
        url_env=url_env, key_env=key_env, copy_practice_files=False,
        harness_src=export_dir / "harness",
    )
    eid = qualify_and_plan_id(hb_host, exam_scen, exam_state, baseline_only=True)
    if args.foreground:
        hb_json(hb_host, "--scenario", str(exam_scen), "--state", str(exam_state),
                "go", "--until", "baseline", "--accept-plan", eid)
        print(f"Finished 28-task unseen exam for {args.exp} ({spec['slug']}).")
    else:
        res = hb_json(hb_host, "--scenario", str(exam_scen), "--state", str(exam_state),
                      "go", "--until", "baseline", "--detach", "--accept-plan", eid)
        print(f"Started 28-task unseen exam for {args.exp} ({spec['slug']}): PID={res.get('pid')}, log={res.get('log')}")

    if args.with_practice12:
        p12_scen = Path(entry.get("practice12_eval_dir") or (rdir / "practice12-eval-scenario"))
        p12_state = Path(entry.get("practice12_eval_state") or (state_root / spec["slug"] / "practice12-eval-state"))
        assemble_scenario(
            p12_scen, solver=spec["solver"], developer=None,
            practice_ids=practice_ids, exam_ids=exam_ids, groups=groups,
            alw_repo=alw_repo, harbor_bin=harbor_bin, alw_bin=alw_bin,
            hb_host=hb_host, dsh_v0_src=dsh_v0_src, dsh_stock_shared=exp_root / "shared/dsh-v0-stock",
            ota_gds=ota_gds, dev_images={}, model=manifest["model"],
            url_env=url_env, key_env=key_env, copy_practice_files=False,
            harness_src=export_dir / "harness",
        )
        p12_id = qualify_and_plan_id(hb_host, p12_scen, p12_state, baseline_only=True)
        if args.foreground:
            hb_json(hb_host, "--scenario", str(p12_scen), "--state", str(p12_state),
                    "go", "--until", "baseline", "--accept-plan", p12_id)
            print(f"Finished 12-task practice re-evaluation for {args.exp} ({spec['slug']}).")
        else:
            res2 = hb_json(hb_host, "--scenario", str(p12_scen), "--state", str(p12_state),
                           "go", "--until", "baseline", "--detach", "--accept-plan", p12_id)
            print(f"Started 12-task practice re-evaluation for {args.exp}: PID={res2.get('pid')}, log={res2.get('log')}")


def cmd_status(args):
    exp_root = Path(args.exp_root).resolve(strict=True)
    hb_host = Path(args.hb_host or (exp_root / "bin/hb-host")).resolve(strict=True)
    manifest = json.loads((exp_root / "PREFLIGHT.json").read_text())
    for key, entry in manifest["experiments"].items():
        if key == "1c":
            for part in ("practice12", "exam28"):
                st = hb_json(hb_host, "--state", entry[part]["state"], "status")
                print(f"[1c/{part}] stage={st.get('stage')} active={bool(st.get('in_use') or st.get('go'))}")
        else:
            st = hb_json(hb_host, "--state", entry["dev"]["state"], "status")
            deliv = (st.get("delivery") or {}).get("delivered")
            print(f"[{key}/dev] stage={st.get('stage')} delivered={deliv} active={bool(st.get('in_use') or st.get('go'))}")
            if Path(entry["exam28_state"]).is_dir():
                est = hb_json(hb_host, "--state", entry["exam28_state"], "status")
                print(f"[{key}/exam28] stage={est.get('stage')} active={bool(est.get('in_use') or est.get('go'))}")
            p12s = entry.get("practice12_eval_state")
            if p12s and Path(p12s).is_dir():
                pst = hb_json(hb_host, "--state", p12s, "status")
                print(f"[{key}/practice12-eval] stage={pst.get('stage')} active={bool(pst.get('in_use') or pst.get('go'))}")


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--exp-root", default=".", help="Server experiment root (e.g. /home/<user>/hb_alw_12_22)")
    ap.add_argument("--alw-data-root", default=None, help="ALW data root (default: /localdata/$USER)")
    ap.add_argument("--state-root", default=None, help="Heavy state directory on /localdata")
    ap.add_argument("--hb-host", default=None, help="Path to static hb-host binary")
    ap.add_argument("--model", default=DEFAULT_MODEL)
    ap.add_argument("--url-env", default=None)
    ap.add_argument("--key-env", default=None)
    sub = ap.add_subparsers(dest="cmd", required=True)
    p_prep = sub.add_parser("prepare", help="Verify server assets, prepare dev images, assemble & qualify experiments")
    p_prep.add_argument("--only", nargs="+", choices=("1c", "2b", "3a", "3b"), default=["2b"],
                        help="Experiments to prepare (default: 2b)")
    p_prep.add_argument("--clean-state", action="store_true", help="Reset state dir of selected experiments before qualifying")
    p_smoke = sub.add_parser("smoke", help="Run 1-task real-model smoke check before 20h runs")
    p_smoke.add_argument("--solver", choices=("both", "claude-code", "dsh"), default="dsh")
    p_smoke.add_argument("--dev-only", action="store_true", help="Skip solver smoke and only smoke-test prepared hb-host develop container(s)")
    p_smoke.add_argument("--agent-seconds", type=int, default=SMOKE_RUN_SECONDS - RESERVE_SECONDS,
                         help="Real-model agent execution cap in seconds per solver (default: 180)")
    p_launch = sub.add_parser("launch", help="Launch an experiment (1c, 2b, 3a, 3b)")
    p_launch.add_argument("exp", choices=("1c", "2b", "3a", "3b"))
    p_launch.add_argument("--auto-exam", action="store_true", help="Automatically chain 28-task unseen exam right after 20h dev completes")
    p_launch.add_argument("--with-practice12", action="store_true", help="With --auto-exam, also run 12-task practice re-eval after exam28 for full 40-task table")
    p_exam = sub.add_parser("launch-exam", help="Export delivered harness and launch 28-task unseen exam")
    p_exam.add_argument("exp", choices=("2b", "3a", "3b"))
    p_exam.add_argument("--foreground", action="store_true", help="Run exam synchronously (used by --auto-exam pipeline)")
    p_exam.add_argument("--with-practice12", action="store_true", help="Also run 12-task practice re-evaluation after exam28")
    sub.add_parser("status", help="Inspect live status across all prepared experiments")
    args = ap.parse_args()
    {"prepare": cmd_prepare, "smoke": cmd_smoke, "launch": cmd_launch,
     "launch-exam": cmd_launch_exam, "status": cmd_status}[args.cmd](args)


if __name__ == "__main__":
    main()
