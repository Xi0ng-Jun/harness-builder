"""Unit tests for Stage 1.5 frozen protocol bundle and tools/stage15_runner.py."""
from __future__ import annotations

import json
import os
from pathlib import Path
import shutil
import signal
import stat
import tempfile
import threading
import time
import unittest
from unittest import mock

import sys

REPO_ROOT = Path(__file__).resolve().parents[1]
if str(REPO_ROOT / "tools") not in sys.path:
    sys.path.insert(0, str(REPO_ROOT / "tools"))

import stage15_runner as s15  # noqa: E402


class VirtualClock:
    """Thread-safe monotonic virtual clock for fast skew (>5s / >30s / 11th >5s) unit tests."""

    def __init__(self, start: float = 1_798_500_000.0) -> None:
        self._lock = threading.Lock()
        self._now = start

    def time(self) -> float:
        with self._lock:
            self._now += 0.0001
            return self._now

    def sleep(self, seconds: float) -> None:
        with self._lock:
            self._now += max(0.0, float(seconds))


def _make_64_hash(arm: str, tag: str = "official") -> str:
    prefix = str(s15.ARM_SPECS[arm]["prefix"])
    suffix = s15.sha256_bytes(f"{arm}:{tag}".encode("utf-8"))[: 64 - len(prefix)]
    h = prefix + suffix
    assert len(h) == 64 and s15.HEX64_RE.fullmatch(h)
    return h


def _populate_slot_run_files(
    slot_state: Path,
    *,
    task: str,
    harness_hash: str,
    started_unix: float,
    verdict: str = "valid",
    score: float | None = 1.0,
    response_models: list[str] | None = None,
    admitted: int = 10,
    settled: int | None = None,
    in_flight: int = 0,
    succ: int = 9,
    up_err: int = 1,
    evaluation_error: bool = False,
    verifier_status: str = "ok",
    include_score_and_record: bool = True,
    secret_to_test_scrub: str = "",
) -> Path:
    if response_models is None:
        response_models = [s15.LOCKED_RESPONSE_MODEL]
    if settled is None:
        settled = admitted - in_flight
    run_dir = slot_state / "dev/runs/r0001"
    (run_dir / "out/submission/code/rtl").mkdir(parents=True, exist_ok=True)
    (run_dir / "out/submission/code/rtl/design.sv").write_text("module top; endmodule\n", encoding="utf-8")
    (run_dir / "out/logs/agent/hb").mkdir(parents=True, exist_ok=True)

    meta = {
        "task": task,
        "status": "finished",
        "stopped_by_signal": None,
        "isolation_passed": True,
        "agent_started": True,
        "agent_seconds": 600.0,
        "settings": {"reasoning_effort": "max"},
    }
    (run_dir / "out/meta.json").write_text(json.dumps(meta) + "\n", encoding="utf-8")
    run_json = {
        "started": True,
        "started_unix": started_unix,
        "agent_seconds": 600.0,
        "seconds": 12.5,
        "timed_out": False,
        "returncode": 0,
    }
    (run_dir / "out/logs/agent/hb/run.json").write_text(json.dumps(run_json) + "\n", encoding="utf-8")

    usage = {
        "owner": "dev/runs/r0001",
        "pool": "baseline",
        "model": s15.LOCKED_MODEL_ROUTE,
        "requests": settled,
        "in_flight_at_close": in_flight,
        "successful_responses": succ,
        "upstream_errors": up_err,
        "response_models": response_models,
        "wait_wall_seconds": 2.0,
        "inference": {
            "admitted": admitted,
            "settled": settled,
            "in_flight_at_close": in_flight,
            "successful_responses": succ,
            "upstream_errors": up_err,
            "auxiliary_requests": 0,
        },
        "param_checks": {
            "checked": admitted,
            "first_failure_path": None,
            "first_failure_rule": None,
            "rules": [
                {"name": "model", "path": "model", "expected": s15.LOCKED_MODEL_ROUTE, "missing": 0, "mismatched": 0},
                {"name": "reasoning_effort", "path": "output_config.effort", "expected": "max", "missing": 0, "mismatched": 0},
            ],
        },
    }
    (run_dir / "usage.json").write_text(json.dumps(usage) + "\n", encoding="utf-8")

    gw_lines: list[str] = []
    for idx in range(settled):
        is_ok = idx < succ
        is_err = not is_ok and (idx - succ) < up_err
        row = {
            "time": "2026-12-28T09:00:00+00:00",
            "owner": "dev/runs/r0001",
            "pool": "baseline",
            "category": "inference",
            "requests": 1,
            "successful_responses": 1 if is_ok else 0,
            "upstream_errors": 1 if is_err else 0,
            "response_models": list(response_models) if is_ok else [],
        }
        if secret_to_test_scrub and idx == 0:
            row["note"] = f"Bearer {secret_to_test_scrub}"
        gw_lines.append(json.dumps(row))
    if gw_lines:
        (slot_state / "model-requests.jsonl").write_text("\n".join(gw_lines) + "\n", encoding="utf-8")

    ledger_dir = slot_state / "ledger"
    ledger_dir.mkdir(parents=True, exist_ok=True)
    ledger_evs = [
        {
            "seq": 0,
            "kind": "run_started",
            "data": {
                "area": "dev", "pool": "baseline", "run": "r0001", "task": task,
                "version": "v0", "harness_hash": harness_hash, "run_seconds": 660.0,
                "solver_settings": {"reasoning_effort": "max"},
            },
        }
    ]
    if include_score_and_record:
        (run_dir / "score/verify").mkdir(parents=True, exist_ok=True)
        metrics = {
            "task_id": task,
            "score": float(score if score is not None else 0.0),
            "status": verifier_status,
            "evaluation_error": evaluation_error,
        }
        (run_dir / "score/verify/metrics.json").write_text(json.dumps(metrics) + "\n", encoding="utf-8")
        (run_dir / "score/verify/summary.log").write_text("ok\n", encoding="utf-8")
        inv_obj = {"verdict": verdict}
        if verdict == "invalid":
            inv_obj["reason"] = "simulated invalid"
        record = {
            "run": "r0001",
            "task": task,
            "harness_hash": harness_hash,
            "score": score,
            "invalid": inv_obj,
            "usage": usage,
            "solver_settings": {"reasoning_effort": "max"},
        }
        (run_dir / "record.json").write_text(json.dumps(record) + "\n", encoding="utf-8")
        ledger_evs.append({"seq": 1, "kind": "run_finished", "data": record})
        ledger_evs.append({
            "seq": 2, "kind": "baseline_run",
            "data": {
                "area": "dev", "attempt": 1, "repeat": 1, "run": "r0001",
                "task": task, "version": "v0", "invalid": verdict,
            },
        })
    (ledger_dir / "ledger.jsonl").write_text(
        "\n".join(json.dumps(e) for e in ledger_evs) + "\n", encoding="utf-8"
    )
    return run_dir


def _make_minimal_arm_scenario(base_dir: Path, tasks: list[str], *, score_val: float = 1.0, invalid_exit: int = 0) -> Path:
    scen = base_dir / "scenario"
    tasks_root = base_dir / "tasks_root"
    scen.mkdir(parents=True, exist_ok=True)
    for t in tasks:
        vp = tasks_root / t / "verifier"
        vp.mkdir(parents=True, exist_ok=True)
        (vp / "plan.json").write_text(
            json.dumps({
                "task_id": t,
                "heavy": False,
                "plan_schema": 2,
                "services": [{"name": "direct", "argv": ["pytest"], "environment": {}, "workdir": "/code/rundir"}],
            }) + "\n",
            encoding="utf-8",
        )
    (scen / "site.json").write_text(
        json.dumps({"tasks_root": str(tasks_root), "task_agent_seconds": 600, "reserve_seconds": 60}) + "\n",
        encoding="utf-8",
    )
    score_py = scen / "score.py"
    score_py.write_text(
        "#!/usr/bin/env python3\n"
        "import json, os\n"
        "from pathlib import Path\n"
        "task = os.environ['HB_TASK']\n"
        "prod = Path(os.environ['HB_PRODUCT'])\n"
        "assert (prod / 'submission/code').is_dir(), 'missing saved submission'\n"
        "out = Path(os.environ['HB_OUT']) / 'verify'\n"
        "out.mkdir(parents=True, exist_ok=True)\n"
        f"m = {{'task_id': task, 'score': {score_val}, 'status': 'ok', 'evaluation_error': False}}\n"
        "(out / 'metrics.json').write_text(json.dumps(m) + '\\n', encoding='utf-8')\n"
        "(out / 'summary.log').write_text('recovered score ok\\n', encoding='utf-8')\n",
        encoding="utf-8",
    )
    score_py.chmod(0o755)
    invalid_py = scen / "invalid.py"
    invalid_py.write_text(
        "#!/usr/bin/env python3\n"
        "import json, os, sys\n"
        "from pathlib import Path\n"
        "run = Path(os.environ['HB_RUN'])\n"
        "assert (run / 'out/meta.json').is_file()\n"
        "assert (run / 'usage.json').is_file()\n"
        "assert (run / 'score/verify/metrics.json').is_file()\n"
        f"if {invalid_exit} == 10:\n"
        "    print('recovered invalid reason')\n"
        f"sys.exit({invalid_exit})\n",
        encoding="utf-8",
    )
    invalid_py.chmod(0o755)
    return scen


class TestStage15FrozenProtocolAndIsolation(unittest.TestCase):
    def test_frozen_bundle_hashes_and_byte_identity(self) -> None:
        observed = s15.verify_frozen_bundle_hashes(REPO_ROOT)
        self.assertEqual(observed["stage15-pairs.csv"], s15.LOCKED_SCHEDULE_SHA256)
        self.assertEqual(observed["Stage15-FINAL.md"], s15.LOCKED_FINAL_MD_SHA256)
        self.assertEqual(observed["stage15.py"], s15.LOCKED_STAGE15_PY_SHA256)
        self.assertEqual(observed["cvdp-agentic-oss.toml"], s15.LOCKED_SPLIT_SHA256)

        orig_dir = Path("/mnt/c/Users/79229/.codex/visualizations/2026/12/28/01a2babd-dec4-79d0-b0ab-c4947b8c9eff")
        if orig_dir.is_dir():
            for fname in ("Stage15-FINAL.md", "stage15-pairs.csv", "stage15.py"):
                self.assertEqual(
                    (REPO_ROOT / "tools/stage15" / fname).read_bytes(),
                    (orig_dir / fname).read_bytes(),
                    f"Byte-for-byte mismatch on {fname}",
                )
        chk = s15.run_stage15_py("check", repo_root=REPO_ROOT)
        self.assertIn(s15.LOCKED_SCHEDULE_SHA256, chk.stdout)

    def test_directory_isolation_rejects_all_historical_and_overlapping_paths(self) -> None:
        user = s15.current_username()
        with tempfile.TemporaryDirectory(prefix="hb-s15-iso-") as tmp:
            root = Path(tmp)
            s1_exp = root / "s1_exp"
            s1_state = root / "s1_state"
            s1_exp.mkdir()
            s1_state.mkdir()

            ok = s15.validate_isolated_directories(
                {
                    "exp_root": root / "s15_exp",
                    "state_root": root / "s15_state",
                    "cvdp_data_root": root / "s15_data",
                    "smoke_root": root / "s15_smoke",
                    "smoke_state_root": root / "s15_smoke_state",
                },
                s1_exp_root=s1_exp,
                s1_state_root=s1_state,
            )
            self.assertEqual(len(ok), 5)

            sibling_ok = s15.validate_isolated_directories(
                {
                    "state_root": f"/localdata/{user}/cvdp_s15_state",
                    "cvdp_data_root": f"/localdata/{user}/cvdp_s15_data",
                },
                s1_exp_root=s1_exp,
                s1_state_root=s1_state,
            )
            self.assertEqual(len(sibling_ok), 2)

            bad_cases = [
                {"exp_root": Path.home() / "hb_cvdp_s1"},
                {"exp_root": Path.home() / "hb_cvdp_s1" / "sub"},
                {"exp_root": Path.home() / "hb_cvdp_s2"},
                {"exp_root": Path.home() / "hb_cvdp_s2" / "runs"},
                {"state_root": f"/localdata/{user}/cvdp"},
                {"state_root": f"/localdata/{user}/cvdp/hb_cvdp_s1_state"},
                {"state_root": "/localdata/otheruser/cvdp/any"},
                {"state_root": "/localdata"},
                {"exp_root": s1_exp / "nested"},
                {"state_root": s1_state},
                {"exp_root": root / "foo_FROZEN_SNAPSHOT_20261226" / "bar"},
                {"exp_root": REPO_ROOT / "out_s15"},
                {"exp_root": root / "shared", "state_root": root / "shared" / "state"},
                {"exp_root": root / "same", "smoke_root": root / "same"},
            ]
            for bad in bad_cases:
                with self.assertRaises(s15.Stage15Error, msg=f"Failed to reject {bad}"):
                    s15.validate_isolated_directories(bad, s1_exp_root=s1_exp, s1_state_root=s1_state)

            frozen_target = root / "_FROZEN_SNAPSHOT_archive"
            frozen_target.mkdir()
            sneaky_link = root / "innocent_symlink"
            sneaky_link.symlink_to(frozen_target)
            with self.assertRaises(s15.Stage15Error):
                s15.validate_isolated_directories(
                    {"exp_root": sneaky_link / "work"}, s1_exp_root=s1_exp, s1_state_root=s1_state
                )

    def test_64_char_harness_hash_extraction_and_frozen_harness_loader(self) -> None:
        with tempfile.TemporaryDirectory(prefix="hb-s15-h64-") as tmp:
            root = Path(tmp)
            s1_state = root / "s1_state"
            s1_exp = root / "s1_exp"

            short_dir = s1_state / "1a-dsh-v0/exam-state"
            short_dir.mkdir(parents=True)
            (short_dir / "ledger_events.jsonl").write_text(
                json.dumps({"kind": "harness_saved", "data": {"version": "v0", "hash": "dabd6037dc1fcbe"}}) + "\n",
                encoding="utf-8",
            )
            with self.assertRaises(s15.Stage15Error):
                s15.extract_stage1_harness_hash(s1_state, "1a")

            h1a = _make_64_hash("1a")
            (short_dir / "ledger").mkdir(parents=True)
            (short_dir / "ledger/ledger.jsonl").write_text(
                json.dumps({"kind": "harness_saved", "data": {"version": "v0", "hash": h1a}}) + "\n"
                + json.dumps({"kind": "run_finished", "data": {"harness_hash": h1a}}) + "\n",
                encoding="utf-8",
            )
            got_h, _ = s15.extract_stage1_harness_hash(s1_state, "1a")
            self.assertEqual(got_h, h1a)

            wrong_p = s1_state / "1c-claude-v0/exam-state"
            wrong_p.mkdir(parents=True)
            (wrong_p / "ledger_events.jsonl").write_text(
                json.dumps({"kind": "harness_saved", "data": {"version": "v0", "hash": "0" * 64}}) + "\n",
                encoding="utf-8",
            )
            with self.assertRaises(s15.Stage15Error):
                s15.extract_stage1_harness_hash(s1_state, "1c")

            exp_only_1a = s1_exp / "runs/1a-dsh-v0/exported/harness"
            exp_only_1a.mkdir(parents=True)
            (exp_only_1a / "start").write_text("#!/bin/sh\n", encoding="utf-8")
            with self.assertRaises(s15.Stage15Error):
                s15.locate_stage1_frozen_harness(s1_exp, "1a")

            exp_2a = s1_exp / "runs/2a-dsh-dev-dsh/exported/harness"
            exp_2a.mkdir(parents=True)
            (exp_2a / "start").write_text("#!/bin/sh\n", encoding="utf-8")
            self.assertEqual(s15.locate_stage1_frozen_harness(s1_exp, "2a"), exp_2a.resolve())


    def test_offline_cvdp_materialization_and_preflight_64char_parity(self) -> None:
        with tempfile.TemporaryDirectory(prefix="hb-s15-pf-") as tmp:
            root = Path(tmp)
            s1_exp = root / "s1_exp"
            s1_state = root / "s1_state"
            exp_root = root / "s15_exp"
            state_root = root / "s15_state"
            data_root = root / "s15_data"

            hashes = {arm: _make_64_hash(arm) for arm in s15.ARM_ORDER}
            for arm in s15.ARM_ORDER:
                slug = str(s15.ARM_SPECS[arm]["slug"])
                ldir = s1_state / slug / "exam-state"
                ldir.mkdir(parents=True)
                (ldir / "ledger_events.jsonl").write_text(
                    json.dumps({"kind": "harness_saved", "data": {"version": "v0", "hash": hashes[arm]}}) + "\n"
                    + json.dumps({"kind": "run_finished", "data": {"harness_hash": hashes[arm]}}) + "\n",
                    encoding="utf-8",
                )
                hdir = s1_exp / "runs" / slug / "exam-scenario/harness"
                hdir.mkdir(parents=True)
                start_f = hdir / "start"
                start_f.write_text(f"#!/bin/sh\n# frozen {arm} {hashes[arm]}\n", encoding="utf-8")
                start_f.chmod(0o755)
                (hdir / "ARM_ID.txt").write_text(hashes[arm], encoding="utf-8")

            fake_hb = root / "fake-hb-host"
            fake_hb.write_text(
                "#!/usr/bin/env python3\n"
                "import json, os, sys\n"
                "from pathlib import Path\n"
                "args = sys.argv[1:]\n"
                "if args == ['--json', 'system']:\n"
                "    print(json.dumps({'backend': 'trusted-native', 'version': '0.6.0-test'}))\n"
                "    sys.exit(0)\n"
                "scen = Path(args[args.index('--scenario') + 1])\n"
                "arm_h = (scen / 'harness/ARM_ID.txt').read_text().strip()\n"
                "if os.environ.get('FAKE_TAMPER_HASH') == '1':\n"
                "    arm_h = arm_h[:-1] + ('0' if arm_h[-1] != '0' else '1')\n"
                "sc_cfg = json.loads((scen / 'scenario.json').read_text())\n"
                "out = {\n"
                "    'ready': True, 'launch_ready': True,\n"
                "    'plan_id': 'plan-12345', 'evaluation_id': 'eval-12345', 'experiment_plan': 'exp-12345',\n"
                "    'initial_harness': arm_h,\n"
                "    'scoring': {'invalid_reruns': sc_cfg['exam']['invalid_reruns']},\n"
                "    'budget': {'baseline': {'runs': 1, 'max_runs': 1}},\n"
                "    'validation': {'tasks': [{\n"
                "        'id': 'cvdp_agentic_dual_port_memory_0001', 'passed': True,\n"
                "        'reference': 1.0, 'wrong': 0.0, 'nop': 0.0, 'replay': 1.0,\n"
                "    }]},\n"
                "}\n"
                "print(json.dumps(out))\n",
                encoding="utf-8",
            )
            fake_hb.chmod(0o755)

            fake_facts = {
                "hb_host_sha256": s15.sha256_file(fake_hb),
                "hb_host_version": "0.6.0-test",
                "sim_image_id": "sha256:" + "a" * 64,
                "dsh_image_id": "sha256:" + "b" * 64,
                "claude_image_id": "sha256:" + "c" * 64,
            }
            parser = s15.build_arg_parser()
            pf_args = parser.parse_args([
                "preflight",
                "--exp-root", str(exp_root),
                "--state-root", str(state_root),
                "--cvdp-data-root", str(data_root),
                "--s1-exp-root", str(s1_exp),
                "--s1-state-root", str(s1_state),
                "--hb-host", str(fake_hb),
            ])
            with mock.patch("cvdp_matrix.builder.check_host_assets", return_value=fake_facts):
                with mock.patch.dict(os.environ, {"FAKE_TAMPER_HASH": "1"}):
                    with self.assertRaises(s15.Stage15Error):
                        s15.cmd_preflight(pf_args)

                rc = s15.cmd_preflight(pf_args)
                self.assertEqual(rc, 0)

            pf_doc = json.loads((exp_root / "STAGE15_PREFLIGHT.json").read_text("utf-8"))
            self.assertEqual(pf_doc["harness_hashes"], hashes)
            self.assertEqual(pf_doc["locked_parameters"]["invalid_reruns"], 0)
            self.assertEqual(pf_doc["locked_parameters"]["parallel_runs"], 1)
            self.assertEqual(pf_doc["locked_parameters"]["verified_exam_tasks"], 68)
            self.assertEqual(pf_doc["locked_parameters"]["verified_practice_tasks"], 24)
            for arm in s15.ARM_ORDER:
                sc = json.loads((exp_root / "arms" / arm / "scenario/scenario.json").read_text("utf-8"))
                self.assertEqual(sc["exam"]["invalid_reruns"], 0)
                self.assertEqual(sc["limits"]["parallel_runs"], 1)
                self.assertEqual(sc["limits"]["run_seconds"], 660)


class TestStage15SchedulerSimulationAndSkew(unittest.TestCase):
    def test_gate1_full_408_pair_simulation_crash_resume_unilateral_invalid_and_analyze(self) -> None:
        with tempfile.TemporaryDirectory(prefix="hb-s15-ut-sim-") as tmp:
            sim_dir = Path(tmp) / "sim_out"
            rc = s15.main(["simulate", "--sim-out", str(sim_dir)])
            self.assertEqual(rc, 0)
            self.assertTrue((sim_dir / "SIMULATION_ONLY.json").is_file())
            self.assertFalse((sim_dir / "FIRST.jsonl").exists())
            sim_jsonl = sim_dir / "SIM_FIRST.jsonl"
            lines = [json.loads(ln) for ln in sim_jsonl.read_text("utf-8").splitlines() if ln.strip()]
            self.assertEqual(len(lines), 816)
            null_model_invalids = [r for r in lines if r["verdict"] == "invalid" and r["model"] is None]
            inflight_invalids = [r for r in lines if r["verdict"] == "invalid" and r["model"] == s15.LOCKED_RESPONSE_MODEL]
            self.assertGreaterEqual(len(null_model_invalids), 2)
            self.assertGreaterEqual(len(inflight_invalids), 2)
            self.assertTrue(all(r["attempt"] == 1 for r in lines))

    def test_skew_gt_5s_pauses_and_requires_ack_flag_to_resume(self) -> None:
        rows = [r for r in s15.load_frozen_schedule() if r["round"] == "1" and int(r["position"]) <= 4]
        vclock = VirtualClock()
        with tempfile.TemporaryDirectory(prefix="hb-s15-skew5-") as tmp:
            root = Path(tmp)
            state_p = root / "scheduler_state.json"
            exec1 = s15.SimulatedPairExecutor(
                receipts_root=root / "receipts",
                pair_overrides={"R1-DSH-02": {"skew_seconds": 6.5}},
                clock_fn=vclock.time,
                sleep_fn=vclock.sleep,
            )
            sched1 = s15.TwoPoolPairedScheduler(schedule_rows=rows, state_path=state_p, executor=exec1)
            sched1.initialize_or_resume(is_resume=False)
            st1 = sched1.run(clock_fn=vclock.time, sleep_fn=vclock.sleep)
            self.assertEqual(st1, "PAUSED_SKEW_GT_5S")
            self.assertEqual(sched1.state["pairs"]["R1-DSH-02"]["status"], "completed")  # type: ignore[index]
            self.assertEqual(sched1.state["pairs"]["R1-DSH-03"]["status"], "pending")  # type: ignore[index]

            sched_no_ack = s15.TwoPoolPairedScheduler(schedule_rows=rows, state_path=state_p, executor=exec1)
            with self.assertRaises(s15.Stage15Error):
                sched_no_ack.initialize_or_resume(is_resume=True, ack_skew_pause=False)

            sched_ack = s15.TwoPoolPairedScheduler(schedule_rows=rows, state_path=state_p, executor=exec1)
            sched_ack.initialize_or_resume(is_resume=True, ack_skew_pause=True)
            st2 = sched_ack.run(clock_fn=vclock.time, sleep_fn=vclock.sleep)
            self.assertEqual(st2, "COMPLETED")
            self.assertEqual(len(exec1.execution_log), len(rows) * 2)
            self.assertEqual(len(set(exec1.execution_log)), len(rows) * 2)

    def test_skew_gt_30s_stops_permanently(self) -> None:
        rows = [r for r in s15.load_frozen_schedule() if r["round"] == "1" and int(r["position"]) <= 3]
        vclock = VirtualClock()
        with tempfile.TemporaryDirectory(prefix="hb-s15-skew30-") as tmp:
            root = Path(tmp)
            state_p = root / "scheduler_state.json"
            exec1 = s15.SimulatedPairExecutor(
                receipts_root=root / "receipts",
                pair_overrides={"R1-Claude-01": {"skew_seconds": 31.25}},
                clock_fn=vclock.time,
                sleep_fn=vclock.sleep,
            )
            sched1 = s15.TwoPoolPairedScheduler(schedule_rows=rows, state_path=state_p, executor=exec1)
            sched1.initialize_or_resume(is_resume=False)
            st1 = sched1.run(clock_fn=vclock.time, sleep_fn=vclock.sleep)
            self.assertEqual(st1, "STOPPED_PROTOCOL_SKEW_LIMIT")
            self.assertEqual(sched1.state["pairs"]["R1-Claude-01"]["status"], "stopped_skew_limit")  # type: ignore[index]
            self.assertEqual(sched1.state["pairs"]["R1-Claude-02"]["status"], "pending")  # type: ignore[index]

            sched_retry = s15.TwoPoolPairedScheduler(schedule_rows=rows, state_path=state_p, executor=exec1)
            with self.assertRaises(s15.Stage15Error):
                sched_retry.initialize_or_resume(is_resume=True, ack_skew_pause=True)

    def test_11th_skew_gt_5s_in_same_pool_stops_permanently(self) -> None:
        rows = [r for r in s15.load_frozen_schedule() if r["round"] == "1" and int(r["position"]) <= 12]
        vclock = VirtualClock()
        overrides = {f"R1-DSH-{i:02d}": {"skew_seconds": 6.0} for i in range(1, 12)}
        with tempfile.TemporaryDirectory(prefix="hb-s15-skew11-") as tmp:
            root = Path(tmp)
            state_p = root / "scheduler_state.json"
            exec1 = s15.SimulatedPairExecutor(
                receipts_root=root / "receipts",
                pair_overrides=overrides,
                clock_fn=vclock.time,
                sleep_fn=vclock.sleep,
            )
            sched = s15.TwoPoolPairedScheduler(schedule_rows=rows, state_path=state_p, executor=exec1)
            sched.initialize_or_resume(is_resume=False)
            st = sched.run(clock_fn=vclock.time, sleep_fn=vclock.sleep)
            for idx in range(1, 11):
                self.assertEqual(st, "PAUSED_SKEW_GT_5S", f"Expected pause on #{idx}")
                sched = s15.TwoPoolPairedScheduler(schedule_rows=rows, state_path=state_p, executor=exec1)
                sched.initialize_or_resume(is_resume=True, ack_skew_pause=True)
                st = sched.run(clock_fn=vclock.time, sleep_fn=vclock.sleep)
            self.assertEqual(st, "STOPPED_PROTOCOL_SKEW_LIMIT")
            self.assertEqual(sched.state["late_counts"]["DSH"], 11)  # type: ignore[index]
            self.assertEqual(sched.state["pairs"]["R1-DSH-12"]["status"], "pending")  # type: ignore[index]
            with self.assertRaises(s15.Stage15Error):
                s2 = s15.TwoPoolPairedScheduler(schedule_rows=rows, state_path=state_p, executor=exec1)
                s2.initialize_or_resume(is_resume=True, ack_skew_pause=True)



class TestStage15RealSlotAuditRecoveryAndSmoke(unittest.TestCase):
    def test_inspect_real_slot_distinguishes_completed_invalid_from_model_drift_and_verifier_error(self) -> None:
        task = "cvdp_agentic_axis_to_uart_0004"
        h1a = _make_64_hash("1a")
        h2a = _make_64_hash("2a")
        with tempfile.TemporaryDirectory(prefix="hb-s15-insp-") as tmp:
            root = Path(tmp)
            scen = _make_minimal_arm_scenario(root / "arm_1a", [task])

            s_inv = root / "state_inv"
            _populate_slot_run_files(
                s_inv, task=task, harness_hash=h1a, started_unix=1_798_500_010.0,
                verdict="invalid", score=0.0, response_models=[],
                admitted=4, settled=4, in_flight=0, succ=0, up_err=4,
            )
            b_rc1_out = json.dumps({
                "stage": "baseline", "ready": False, "issues": [],
                "runs": [{"task": task, "repeat": 1, "attempt": 1, "invalid": "invalid"}],
                "without_valid_run": [{"task": task, "repeat": 1}],
            })
            res_inv = s15.inspect_real_slot(
                pair_id="R1-DSH-01", arm="1a", task=task, run_uid="uid-inv-1",
                slot_state=s_inv, arm_scen=scen, expected_64_hash=h1a,
                baseline_rc=1, baseline_stdout_text=b_rc1_out,
            )
            self.assertTrue(res_inv["infra_ok"], res_inv["infra_errors"])
            self.assertEqual(res_inv["verdict"], "invalid")
            self.assertIsNone(res_inv["model"])

            s_drift = root / "state_drift"
            _populate_slot_run_files(
                s_drift, task=task, harness_hash=h1a, started_unix=1_798_500_020.0,
                verdict="valid", score=1.0, response_models=["unexpected-model-999"],
                secret_to_test_scrub="supersecretkey12345",
            )
            b_rc0_out = json.dumps({
                "stage": "baseline", "ready": True, "issues": [],
                "runs": [{"task": task, "repeat": 1, "attempt": 1, "invalid": "valid"}],
                "without_valid_run": [],
            })
            res_drift = s15.inspect_real_slot(
                pair_id="R1-DSH-01", arm="1a", task=task, run_uid="uid-drift-1",
                slot_state=s_drift, arm_scen=scen, expected_64_hash=h1a,
                baseline_rc=0, baseline_stdout_text=b_rc0_out,
            )
            self.assertFalse(res_drift["infra_ok"])
            self.assertTrue(any("model_drift" in e for e in res_drift["infra_errors"]))  # type: ignore[union-attr]

            s_verr = root / "state_verr"
            _populate_slot_run_files(
                s_verr, task=task, harness_hash=h2a, started_unix=1_798_500_030.0,
                verdict="invalid", score=0.0, evaluation_error=True, verifier_status="tool_error",
            )
            res_verr = s15.inspect_real_slot(
                pair_id="R1-DSH-01", arm="2a", task=task, run_uid="uid-verr-1",
                slot_state=s_verr, arm_scen=scen, expected_64_hash=h2a,
                baseline_rc=1, baseline_stdout_text=b_rc1_out,
            )
            self.assertFalse(res_verr["infra_ok"])
            self.assertTrue(any("verifier_infra_error" in e for e in res_verr["infra_errors"]))  # type: ignore[union-attr]

            rows = [s15.load_frozen_schedule()[0]]
            vclock = VirtualClock()
            exec_fail = s15.SimulatedPairExecutor(
                receipts_root=root / "sim_rec",
                pair_overrides={rows[0]["pair_id"]: {"slots": {"1a": {"infra_ok": False, "infra_errors": ["model_drift"]}}}},
                clock_fn=vclock.time, sleep_fn=vclock.sleep,
            )
            sched = s15.TwoPoolPairedScheduler(schedule_rows=rows, state_path=root / "st.json", executor=exec_fail)
            sched.initialize_or_resume(is_resume=False)
            self.assertEqual(sched.run(clock_fn=vclock.time, sleep_fn=vclock.sleep), "PAUSED_INFRA_FAILURE")
            self.assertEqual(sched.state["pairs"][rows[0]["pair_id"]]["status"], "infra_failed")  # type: ignore[index]

    def test_score_only_recovery_on_saved_submissions_preserves_original_evidence(self) -> None:
        row = s15.load_frozen_schedule()[0]
        pid, task = row["pair_id"], row["task"]
        hashes = {arm: _make_64_hash(arm) for arm in s15.ARM_ORDER}
        with tempfile.TemporaryDirectory(prefix="hb-s15-rec-") as tmp:
            root = Path(tmp)
            scens = {
                "1a": _make_minimal_arm_scenario(root / "arm_1a", [task], score_val=0.0, invalid_exit=0),
                "2a": _make_minimal_arm_scenario(root / "arm_2a", [task], score_val=1.0, invalid_exit=0),
                "1c": _make_minimal_arm_scenario(root / "arm_1c", [task]),
                "3a": _make_minimal_arm_scenario(root / "arm_3a", [task]),
            }
            state_root = root / "state_root"
            receipts_root = root / "receipts_root"
            s1a = state_root / "slots" / pid / "1a"
            s2a = state_root / "slots" / pid / "2a"
            base_started = time.time() - 15.0
            _populate_slot_run_files(
                s1a, task=task, harness_hash=hashes["1a"], started_unix=base_started,
                include_score_and_record=False, secret_to_test_scrub="tok_secret_value_abc",
            )
            _populate_slot_run_files(
                s2a, task=task, harness_hash=hashes["2a"], started_unix=base_started + 0.4,
                include_score_and_record=False,
            )

            executor = s15.RealHbHostPairExecutor(
                hb_host=Path("/bin/false"),
                arm_scenarios=scens,
                harness_hashes=hashes,
                state_root=state_root,
                receipts_root=receipts_root,
                extra_secrets=("tok_secret_value_abc",),
            )
            state_p = root / "scheduler_state.json"
            sched = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
            sched.initialize_or_resume(is_resume=False)
            sched.state["pairs"][pid]["status"] = "dispatched"  # type: ignore[index]
            sched.state["pairs"][pid]["slots"] = {  # type: ignore[index]
                "1a": {"run_uid": f"{pid}-1a-saved111111"},
                "2a": {"run_uid": f"{pid}-2a-saved222222"},
            }
            s15.atomic_write_json(state_p, sched.state)

            sched_resume = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
            sched_resume.initialize_or_resume(is_resume=True)
            final_st = sched_resume.run()
            self.assertEqual(final_st, "COMPLETED")
            pe = sched_resume.state["pairs"][pid]  # type: ignore[index]
            self.assertEqual(pe["status"], "completed")
            self.assertTrue(pe["slots"]["1a"]["recovered_score_only"])
            self.assertTrue(pe["slots"]["2a"]["recovered_score_only"])
            self.assertEqual(pe["slots"]["1a"]["score"], 0)
            self.assertEqual(pe["slots"]["2a"]["score"], 1)
            self.assertFalse((s1a / "dev/runs/r0001/record.json").exists())
            san_gw = (receipts_root / pid / "1a/model-requests.jsonl").read_text("utf-8")
            self.assertNotIn("tok_secret_value_abc", san_gw)

    def test_single_side_started_dispatched_pair_refuses_replacement_and_deletion(self) -> None:
        row = s15.load_frozen_schedule()[0]
        pid, task = row["pair_id"], row["task"]
        hashes = {arm: _make_64_hash(arm) for arm in s15.ARM_ORDER}
        with tempfile.TemporaryDirectory(prefix="hb-s15-oneside-") as tmp:
            root = Path(tmp)
            scens = {a: _make_minimal_arm_scenario(root / f"arm_{a}", [task]) for a in s15.ARM_ORDER}
            state_root = root / "state_root"
            s1a = state_root / "slots" / pid / "1a"
            _populate_slot_run_files(
                s1a, task=task, harness_hash=hashes["1a"], started_unix=time.time() - 15.0,
                include_score_and_record=True,
            )
            executor = s15.RealHbHostPairExecutor(
                hb_host=Path("/bin/false"),
                arm_scenarios=scens,
                harness_hashes=hashes,
                state_root=state_root,
                receipts_root=root / "receipts",
            )
            state_p = root / "scheduler_state.json"
            sched = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
            sched.initialize_or_resume(is_resume=False)
            sched.state["pairs"][pid]["status"] = "dispatched"  # type: ignore[index]
            s15.atomic_write_json(state_p, sched.state)

            sched_resume = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
            with self.assertRaises(s15.Stage15Error):
                sched_resume.initialize_or_resume(is_resume=True)
            saved = json.loads(state_p.read_text("utf-8"))
            self.assertEqual(saved["scheduler_status"], "PAUSED_INCOMPLETE_UNRECOVERABLE")
            self.assertEqual(saved["pairs"][pid]["status"], "incomplete_unrecoverable")
            self.assertTrue((s1a / "dev/runs/r0001/record.json").is_file())

    def test_smoke_gate2_does_not_gate_on_score_eq_1_and_formal_run_enforces_gate2(self) -> None:
        with tempfile.TemporaryDirectory(prefix="hb-s15-smoke-") as tmp:
            root = Path(tmp)
            s1_exp, s1_state = root / "s1_exp", root / "s1_state"
            exp_root, state_root, data_root = root / "s15_exp", root / "s15_state", root / "s15_data"
            smoke_root, smoke_state = root / "s15_smoke", root / "s15_smoke_state"
            hashes = {arm: _make_64_hash(arm) for arm in s15.ARM_ORDER}
            for arm in s15.ARM_ORDER:
                slug = str(s15.ARM_SPECS[arm]["slug"])
                (s1_state / slug / "exam-state").mkdir(parents=True)
                (s1_state / slug / "exam-state/ledger_events.jsonl").write_text(
                    json.dumps({"kind": "harness_saved", "data": {"version": "v0", "hash": hashes[arm]}}) + "\n",
                    encoding="utf-8",
                )
                hdir = s1_exp / "runs" / slug / "exam-scenario/harness"
                hdir.mkdir(parents=True)
                sf = hdir / "start"
                sf.write_text("#!/bin/sh\n", encoding="utf-8")
                sf.chmod(0o755)
                (hdir / "ARM_ID.txt").write_text(hashes[arm], encoding="utf-8")

            fake_hb = root / "fake-hb-host"
            helper_mod = Path(__file__).resolve()
            fake_hb.write_text(
                "#!/usr/bin/env python3\n"
                "import importlib.util, json, sys, time\n"
                "from pathlib import Path\n"
                f"spec = importlib.util.spec_from_file_location('tmod', {str(helper_mod)!r})\n"
                "tmod = importlib.util.module_from_spec(spec); spec.loader.exec_module(tmod)\n"
                "args = sys.argv[1:]\n"
                "if args == ['--json', 'system']:\n"
                "    print(json.dumps({'backend': 'trusted-native', 'version': '0.6.0-test'})); sys.exit(0)\n"
                "scen = Path(args[args.index('--scenario') + 1])\n"
                "state = Path(args[args.index('--state') + 1])\n"
                "arm_h = (scen / 'harness/ARM_ID.txt').read_text().strip()\n"
                "sc_cfg = json.loads((scen / 'scenario.json').read_text())\n"
                "if 'plan' in args:\n"
                "    task_l = [args[args.index('--task') + 1]] if '--task' in args else None\n"
                "    print(json.dumps({\n"
                "        'ready': True, 'launch_ready': True, 'plan_id': 'pid-ok',\n"
                "        'evaluation_id': 'eid-ok', 'experiment_plan': 'exp-ok', 'initial_harness': arm_h,\n"
                "        'scoring': {'invalid_reruns': sc_cfg['exam']['invalid_reruns']},\n"
                "        'budget': {'baseline': {'runs': 1, 'max_runs': 1}},\n"
                "        'scope': {'tasks': task_l, 'repeats': 1},\n"
                "        'validation': {'tasks': [{'id': 'cvdp_agentic_dual_port_memory_0001', 'passed': True,\n"
                "            'reference': 1.0, 'wrong': 0.0, 'nop': 0.0, 'replay': 1.0}]},\n"
                "    }))\n"
                "    sys.exit(0)\n"
                "if 'baseline' in args:\n"
                "    task = args[args.index('--task') + 1]\n"
                "    tmod._populate_slot_run_files(state, task=task, harness_hash=arm_h, started_unix=time.time(), score=0.0)\n"
                "    print(json.dumps({'stage': 'baseline', 'ready': True, 'issues': [],\n"
                "        'runs': [{'task': task, 'repeat': 1, 'attempt': 1, 'invalid': 'valid'}], 'without_valid_run': []}))\n"
                "    sys.exit(0)\n",
                encoding="utf-8",
            )
            fake_hb.chmod(0o755)

            fake_facts = {
                "hb_host_sha256": s15.sha256_file(fake_hb),
                "hb_host_version": "0.6.0-test",
                "sim_image_id": "sha256:" + "1" * 64,
                "dsh_image_id": "sha256:" + "2" * 64,
                "claude_image_id": "sha256:" + "3" * 64,
            }
            with mock.patch("cvdp_matrix.builder.check_host_assets", return_value=fake_facts), mock.patch.dict(
                os.environ, {"ANTHROPIC_BASE_URL": "http://127.0.0.1:9999", "ANTHROPIC_AUTH_TOKEN": "test_secret_token"}
            ):
                self.assertEqual(
                    s15.main([
                        "preflight", "--exp-root", str(exp_root), "--state-root", str(state_root),
                        "--cvdp-data-root", str(data_root), "--s1-exp-root", str(s1_exp),
                        "--s1-state-root", str(s1_state), "--hb-host", str(fake_hb),
                    ]),
                    0,
                )
                self.assertEqual(
                    s15.main(["run", "--exp-root", str(exp_root)]),
                    1,
                )
                self.assertEqual(
                    s15.main([
                        "smoke", "--exp-root", str(exp_root),
                        "--smoke-root", str(smoke_root), "--smoke-state-root", str(smoke_state),
                    ]),
                    0,
                )
                acc = json.loads((exp_root / "PRELAUNCH_ACCEPTANCE.json").read_text("utf-8"))
                self.assertTrue(acc["gate_passed"])
                self.assertEqual(acc["ready_for_formal_run"], "YES")
                self.assertEqual(acc["preflight_sha256"], s15.sha256_file(exp_root / "STAGE15_PREFLIGHT.json"))
                self.assertTrue((exp_root / "PRELAUNCH_ACCEPTANCE.md").is_file())
                self.assertEqual(s15.main(["status", "--exp-root", str(exp_root)]), 0)

                # Cryptographic binding & url_env/key_env/cvdp_data_root/script tamper checks:
                self.assertEqual(
                    s15.main(["smoke", "--exp-root", str(exp_root), "--url-env", "SSAP_GATEWAY", "--clean-smoke"]),
                    1,
                )
                self.assertEqual(
                    s15.main(["run", "--exp-root", str(exp_root), "--cvdp-data-root", str(root / "other_data")]),
                    1,
                )
                # Tampering STAGE15_PREFLIGHT.json invalidates PRELAUNCH_ACCEPTANCE.json preflight_sha256:
                pf_p = exp_root / "STAGE15_PREFLIGHT.json"
                orig_pf_bytes = pf_p.read_bytes()
                pf_obj = json.loads(orig_pf_bytes.decode("utf-8"))
                pf_obj["created_at"] = "2026-12-28T23:59:59Z"
                pf_p.write_text(json.dumps(pf_obj, indent=2) + "\n", encoding="utf-8")
                self.assertEqual(s15.main(["run", "--exp-root", str(exp_root)]), 1)
                pf_p.write_bytes(orig_pf_bytes)

                # Tampering a formal arm scenario script after preflight is rejected:
                run_py_1a = exp_root / "arms/1a/scenario/run.py"
                orig_run_py = run_py_1a.read_bytes()
                run_py_1a.write_bytes(orig_run_py + b"\n# tampered\n")
                self.assertEqual(s15.main(["run", "--exp-root", str(exp_root)]), 1)
                run_py_1a.write_bytes(orig_run_py)

    def test_run_aborted_score_only_recovery_and_raw_gateway_log_immutability(self) -> None:
        row = s15.load_frozen_schedule()[0]
        pid, task = row["pair_id"], row["task"]
        hashes = {arm: _make_64_hash(arm) for arm in s15.ARM_ORDER}
        with tempfile.TemporaryDirectory(prefix="hb-s15-rabort-") as tmp:
            root = Path(tmp)
            scens = {
                "1a": _make_minimal_arm_scenario(root / "arm_1a", [task], score_val=1.0, invalid_exit=0),
                "2a": _make_minimal_arm_scenario(root / "arm_2a", [task], score_val=0.0, invalid_exit=0),
                "1c": _make_minimal_arm_scenario(root / "arm_1c", [task]),
                "3a": _make_minimal_arm_scenario(root / "arm_3a", [task]),
            }
            # Enforce that HB_NO_MODEL is NOT leaked into recovery invalid.py:
            inv_1a = scens["1a"] / "invalid.py"
            inv_1a.write_text(
                "#!/usr/bin/env python3\n"
                "import os, sys\n"
                "if os.environ.get('HB_NO_MODEL') == '1' or os.environ.get('ANTHROPIC_AUTH_TOKEN'):\n"
                "    sys.stderr.write('leaked env var!\\n'); sys.exit(2)\n"
                "sys.exit(0)\n",
                encoding="utf-8",
            )
            inv_1a.chmod(0o755)

            state_root = root / "state_root"
            receipts_root = root / "receipts_root"
            s1a = state_root / "slots" / pid / "1a"
            s2a = state_root / "slots" / pid / "2a"
            base_st = time.time() - 20.0
            _populate_slot_run_files(
                s1a, task=task, harness_hash=hashes["1a"], started_unix=base_st,
                include_score_and_record=False, secret_to_test_scrub="raw_secret_preserve_check",
            )
            _populate_slot_run_files(
                s2a, task=task, harness_hash=hashes["2a"], started_unix=base_st + 0.3,
                include_score_and_record=False,
            )
            # Simulate Go hb-host runs.go:314 appending run_aborted when interrupted during score.py:
            for sdir, h_val in ((s1a, hashes["1a"]), (s2a, hashes["2a"])):
                lp = sdir / "ledger/ledger.jsonl"
                with lp.open("a", encoding="utf-8") as lf:
                    lf.write(json.dumps({
                        "seq": 1, "kind": "run_aborted",
                        "data": {"run": "r0001", "task": task, "harness_hash": h_val, "error": "signal: terminated"},
                    }) + "\n")
            raw_gw_before = (s1a / "model-requests.jsonl").read_bytes()

            executor = s15.RealHbHostPairExecutor(
                hb_host=Path("/bin/false"),
                arm_scenarios=scens,
                harness_hashes=hashes,
                state_root=state_root,
                receipts_root=receipts_root,
                extra_secrets=("raw_secret_preserve_check",),
            )
            state_p = root / "scheduler_state.json"
            sched = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
            sched.initialize_or_resume(is_resume=False)
            sched.state["pairs"][pid]["status"] = "dispatched"  # type: ignore[index]
            s15.atomic_write_json(state_p, sched.state)

            with mock.patch.dict(os.environ, {"HB_NO_MODEL": "1", "ANTHROPIC_AUTH_TOKEN": "raw_secret_preserve_check"}):
                sched_res = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
                sched_res.initialize_or_resume(is_resume=True)
                self.assertEqual(sched_res.run(), "COMPLETED")

            # Raw slot_state/model-requests.jsonl is 100% immutable; archived copy is sanitized:
            self.assertEqual((s1a / "model-requests.jsonl").read_bytes(), raw_gw_before)
            self.assertNotIn("raw_secret_preserve_check", (receipts_root / pid / "1a/model-requests.jsonl").read_text("utf-8"))



    def test_inflight_at_close_late_gateway_settlements_and_refusals(self) -> None:
        task = "cvdp_agentic_axis_to_uart_0004"
        h1a = _make_64_hash("1a")
        b_rc1_out = json.dumps({
            "stage": "baseline", "ready": False, "issues": [],
            "runs": [{"task": task, "repeat": 1, "attempt": 1, "invalid": "invalid"}],
            "without_valid_run": [{"task": task, "repeat": 1}],
        })
        with tempfile.TemporaryDirectory(prefix="hb-s15-inflight-") as tmp:
            root = Path(tmp)
            scen = _make_minimal_arm_scenario(root / "arm_1a", [task])
            s_late = root / "state_late"
            _populate_slot_run_files(
                s_late, task=task, harness_hash=h1a, started_unix=time.time() - 30.0,
                verdict="invalid", score=0.0,
                admitted=12, settled=10, in_flight=2, succ=9, up_err=1,
            )
            # Simulate Go gateway settling 2 in-flight requests AFTER CloseKey() during score.py:
            gw_p = s_late / "model-requests.jsonl"
            with gw_p.open("a", encoding="utf-8") as gf:
                gf.write(json.dumps({
                    "owner": "dev/runs/r0001", "pool": "baseline", "category": "inference",
                    "requests": 1, "successful_responses": 1, "upstream_errors": 0,
                    "response_models": [s15.LOCKED_RESPONSE_MODEL],
                }) + "\n")
                gf.write(json.dumps({
                    "owner": "dev/runs/r0001", "pool": "baseline", "category": "inference",
                    "requests": 1, "successful_responses": 0, "upstream_errors": 1,
                    "response_models": [],
                }) + "\n")

            res_ok = s15.inspect_real_slot(
                pair_id="R1-DSH-01", arm="1a", task=task, run_uid="uid-late-ok",
                slot_state=s_late, arm_scen=scen, expected_64_hash=h1a,
                baseline_rc=1, baseline_stdout_text=b_rc1_out,
            )
            self.assertTrue(res_ok["infra_ok"], res_ok["infra_errors"])
            self.assertEqual(res_ok["verdict"], "invalid")

            # Exceeding admitted count OR non-zero usage.refused must flag infra_ok=False:
            u_path = s_late / "dev/runs/r0001/usage.json"
            u_obj = json.loads(u_path.read_text("utf-8"))
            u_obj["refused"] = {"model": 1}
            u_path.write_text(json.dumps(u_obj) + "\n", encoding="utf-8")
            res_refused = s15.inspect_real_slot(
                pair_id="R1-DSH-01", arm="1a", task=task, run_uid="uid-refused",
                slot_state=s_late, arm_scen=scen, expected_64_hash=h1a,
                baseline_rc=1, baseline_stdout_text=b_rc1_out,
            )
            self.assertFalse(res_refused["infra_ok"])
            self.assertTrue(any("gateway_refused_requests" in e for e in res_refused["infra_errors"]))  # type: ignore[union-attr]

    def test_ack_infra_rescore_recovers_verifier_error_but_rejects_model_drift_and_gt30s_skew(self) -> None:
        row = s15.load_frozen_schedule()[0]
        pid, task = row["pair_id"], row["task"]
        hashes = {arm: _make_64_hash(arm) for arm in s15.ARM_ORDER}
        with tempfile.TemporaryDirectory(prefix="hb-s15-ackrescore-") as tmp:
            root = Path(tmp)
            scens = {
                "1a": _make_minimal_arm_scenario(root / "arm_1a", [task], score_val=1.0),
                "2a": _make_minimal_arm_scenario(root / "arm_2a", [task], score_val=1.0),
                "1c": _make_minimal_arm_scenario(root / "arm_1c", [task]),
                "3a": _make_minimal_arm_scenario(root / "arm_3a", [task]),
            }
            state_root = root / "state_root"
            s1a = state_root / "slots" / pid / "1a"
            s2a = state_root / "slots" / pid / "2a"
            base_st = time.time() - 25.0
            # Initially verifier failed with tool_error / evaluation_error=True while solver finished cleanly:
            _populate_slot_run_files(
                s1a, task=task, harness_hash=hashes["1a"], started_unix=base_st,
                verdict="invalid", score=None, evaluation_error=True, verifier_status="tool_error",
            )
            _populate_slot_run_files(
                s2a, task=task, harness_hash=hashes["2a"], started_unix=base_st + 0.5,
                verdict="valid", score=1.0,
            )
            executor = s15.RealHbHostPairExecutor(
                hb_host=Path("/bin/false"),
                arm_scenarios=scens,
                harness_hashes=hashes,
                state_root=state_root,
                receipts_root=root / "receipts",
            )
            state_p = root / "scheduler_state.json"
            sched = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
            sched.initialize_or_resume(is_resume=False)
            sched.state["scheduler_status"] = "PAUSED_INFRA_FAILURE"  # type: ignore[index]
            sched.state["pairs"][pid]["status"] = "infra_failed"  # type: ignore[index]
            s15.atomic_write_json(state_p, sched.state)

            # Without --ack-infra-rescore, resume refuses:
            with self.assertRaises(s15.Stage15Error):
                s_no = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
                s_no.initialize_or_resume(is_resume=True, ack_infra_rescore=False)

            # With --ack-infra-rescore, saved submissions are re-scored cleanly:
            s_yes = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
            s_yes.initialize_or_resume(is_resume=True, ack_infra_rescore=True)
            self.assertEqual(s_yes.run(), "COMPLETED")
            self.assertEqual(s_yes.state["pairs"][pid]["slots"]["1a"]["score"], 1)  # type: ignore[index]

            # Unstarted infra_failed pair (e.g. pre_resolve_slot_plan failed before launch) resets to pending & completes:
            unstarted_state_root = root / "unstarted_state_root"
            fake_hb_recover = root / "fake-hb-recover"
            helper_mod = Path(__file__).resolve()
            fake_hb_recover.write_text(
                "#!/usr/bin/env python3\n"
                "import importlib.util, json, sys, time\n"
                "from pathlib import Path\n"
                f"spec = importlib.util.spec_from_file_location('tmod', {str(helper_mod)!r})\n"
                "tmod = importlib.util.module_from_spec(spec); spec.loader.exec_module(tmod)\n"
                "args = sys.argv[1:]\n"
                "scen = Path(args[args.index('--scenario') + 1])\n"
                "state = Path(args[args.index('--state') + 1])\n"
                "arm_name = scen.parent.name.split('_')[1]\n"
                f"hashes_map = {hashes!r}\n"
                "arm_h = hashes_map[arm_name]\n"
                "if 'plan' in args:\n"
                "    t = args[args.index('--task') + 1]\n"
                "    print(json.dumps({'ready': True, 'launch_ready': True, 'plan_id': 'pid-1',\n"
                "        'initial_harness': arm_h, 'scoring': {'invalid_reruns': 0},\n"
                "        'budget': {'baseline': {'runs': 1, 'max_runs': 1}}}))\n"
                "    sys.exit(0)\n"
                "t = args[args.index('--task') + 1]\n"
                "tmod._populate_slot_run_files(state, task=t, harness_hash=arm_h, started_unix=time.time(), score=1.0)\n"
                "print(json.dumps({'stage': 'baseline', 'ready': True, 'issues': [],\n"
                "    'runs': [{'task': t, 'repeat': 1, 'attempt': 1, 'invalid': 'valid'}], 'without_valid_run': []}))\n",
                encoding="utf-8",
            )
            fake_hb_recover.chmod(0o755)
            exec_unstarted = s15.RealHbHostPairExecutor(
                hb_host=fake_hb_recover, arm_scenarios=scens, harness_hashes=hashes,
                state_root=unstarted_state_root, receipts_root=root / "unstarted_receipts",
            )
            st_unstarted_p = root / "unstarted_scheduler_state.json"
            s_un = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=st_unstarted_p, executor=exec_unstarted)
            s_un.initialize_or_resume(is_resume=False)
            s_un.state["scheduler_status"] = "PAUSED_INFRA_FAILURE"  # type: ignore[index]
            s_un.state["pairs"][pid]["status"] = "infra_failed"  # type: ignore[index]
            s15.atomic_write_json(st_unstarted_p, s_un.state)
            s_un_res = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=st_unstarted_p, executor=exec_unstarted)
            s_un_res.initialize_or_resume(is_resume=True, ack_infra_rescore=True)
            self.assertEqual(s_un_res.state["pairs"][pid]["status"], "pending")  # type: ignore[index]
            self.assertEqual(s_un_res.run(), "COMPLETED")
            self.assertEqual(s_un_res.state["pairs"][pid]["status"], "completed")  # type: ignore[index]

            # If model drift occurred, --ack-infra-rescore STILL hard-refuses:
            u_1a = s1a / "dev/runs/r0001/usage.json"
            uj = json.loads(u_1a.read_text("utf-8"))
            uj["response_models"] = ["drifted-model"]
            u_1a.write_text(json.dumps(uj) + "\n", encoding="utf-8")
            s_yes.state["scheduler_status"] = "PAUSED_INFRA_FAILURE"  # type: ignore[index]
            s_yes.state["pairs"][pid]["status"] = "infra_failed"  # type: ignore[index]
            s15.atomic_write_json(state_p, s_yes.state)
            with self.assertRaises(s15.Stage15Error):
                s_drift = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
                s_drift.initialize_or_resume(is_resume=True, ack_infra_rescore=True)

            # Saved dispatched pair with skew > 30s classifies as STOPPED_PROTOCOL_SKEW_LIMIT:
            rj_2a_p = s2a / "dev/runs/r0001/out/logs/agent/hb/run.json"
            rj_2a = json.loads(rj_2a_p.read_text("utf-8"))
            rj_2a["started_unix"] = base_st + 35.0
            rj_2a_p.write_text(json.dumps(rj_2a) + "\n", encoding="utf-8")
            st_skew = json.loads(state_p.read_text("utf-8"))
            st_skew["scheduler_status"] = "RUNNING"
            st_skew["pairs"][pid]["status"] = "dispatched"
            s15.atomic_write_json(state_p, st_skew)
            with self.assertRaises(s15.Stage15Error):
                s_sk = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
                s_sk.initialize_or_resume(is_resume=True)
            self.assertEqual(json.loads(state_p.read_text("utf-8"))["scheduler_status"], "STOPPED_PROTOCOL_SKEW_LIMIT")

    def test_recovered_record_before_ledger_commit_preserves_mtime_and_export_first_isolation(self) -> None:
        row = s15.load_frozen_schedule()[0]
        pid, task = row["pair_id"], row["task"]
        hashes = {arm: _make_64_hash(arm) for arm in s15.ARM_ORDER}
        with tempfile.TemporaryDirectory(prefix="hb-s15-recrec-") as tmp:
            root = Path(tmp)
            scens = {a: _make_minimal_arm_scenario(root / f"arm_{a}", [task]) for a in s15.ARM_ORDER}
            state_root = root / "state_root"
            s1a = state_root / "slots" / pid / "1a"
            s2a = state_root / "slots" / pid / "2a"
            base_st = time.time() - 60.0
            hist_fin = base_st + 8.0
            for sdir, h_val, offset in ((s1a, hashes["1a"], 0.0), (s2a, hashes["2a"], 0.2)):
                rdir = _populate_slot_run_files(
                    sdir, task=task, harness_hash=h_val, started_unix=base_st + offset,
                    include_score_and_record=True,
                )
                # Strip run_finished & baseline_run from ledger (crash right before r.append(batch...)):
                lp = sdir / "ledger/ledger.jsonl"
                first_ln = lp.read_text("utf-8").splitlines()[0] + "\n"
                lp.write_text(first_ln, encoding="utf-8")
                os.utime(rdir / "record.json", (hist_fin, hist_fin))
                os.utime(rdir / "score/verify/metrics.json", (hist_fin, hist_fin))

            executor = s15.RealHbHostPairExecutor(
                hb_host=Path("/bin/false"), arm_scenarios=scens, harness_hashes=hashes,
                state_root=state_root, receipts_root=root / "receipts",
            )
            state_p = root / "exp/scheduler_state.json"
            sched = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
            sched.initialize_or_resume(is_resume=False)
            sched.state["pairs"][pid]["status"] = "dispatched"  # type: ignore[index]
            s15.atomic_write_json(state_p, sched.state)

            sched2 = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
            sched2.initialize_or_resume(is_resume=True)
            self.assertEqual(sched2.run(), "COMPLETED")
            self.assertAlmostEqual(float(sched2.state["pairs"][pid]["finished_unix"]), hist_fin, places=2)  # type: ignore[index]

            # Directory & export-first --out isolation checks:
            with self.assertRaises(s15.Stage15Error):
                s15.validate_isolated_directories({"state_root": "/localdata/someuser"})
            self.assertEqual(
                s15.main(["export-first", "--exp-root", str(root / "exp"), "--out", str(REPO_ROOT / "FIRST.jsonl")]),
                1,
            )
            self.assertEqual(
                s15.main(["export-first", "--exp-root", str(root / "exp"), "--out", "/localdata/someuser/FIRST.jsonl"]),
                1,
            )
            (root / "exp/STAGE15_PREFLIGHT.json").write_text("{}\n", encoding="utf-8")
            self.assertEqual(
                s15.main(["simulate", "--sim-out", str(root / "exp"), "--clean-sim"]),
                1,
            )

    def test_r1_dsh_36_exact_get_probes_and_403_sandbox_refusals_recover_via_ack_infra_rescore(self) -> None:
        from cvdp_matrix.templates_common import COMMON_PY
        from cvdp_matrix.templates_invalid import INVALID_PY

        row = next(r for r in s15.load_frozen_schedule() if r["pair_id"] == "R1-DSH-36")
        pid, task = row["pair_id"], row["task"]
        self.assertEqual(task, "cvdp_agentic_dynamic_equalizer_0004")
        hashes = {arm: _make_64_hash(arm) for arm in s15.ARM_ORDER}
        st_1a, st_2a = 1798525100.8990662, 1798525100.9583976

        with tempfile.TemporaryDirectory(prefix="hb-s15-r1dsh36-") as tmp:
            root = Path(tmp)
            scens = {
                "1a": _make_minimal_arm_scenario(root / "arm_1a", [task], score_val=0.0),
                "2a": _make_minimal_arm_scenario(root / "arm_2a", [task], score_val=1.0),
                "1c": _make_minimal_arm_scenario(root / "arm_1c", [task]),
                "3a": _make_minimal_arm_scenario(root / "arm_3a", [task]),
            }
            for a in ("1a", "2a"):
                (scens[a] / "common.py").write_text(COMMON_PY, encoding="utf-8")
                inv_p = scens[a] / "invalid.py"
                inv_p.write_text(INVALID_PY, encoding="utf-8")
                inv_p.chmod(0o755)

            state_root = root / "state_root"
            s1a = state_root / "slots" / pid / "1a"
            s2a = state_root / "slots" / pid / "2a"
            rdir_1a = _populate_slot_run_files(
                s1a, task=task, harness_hash=hashes["1a"], started_unix=st_1a,
                verdict="invalid", score=0.0, admitted=60, settled=59, in_flight=1, succ=55, up_err=0,
            )
            _populate_slot_run_files(
                s2a, task=task, harness_hash=hashes["2a"], started_unix=st_2a,
                verdict="valid", score=1.0, admitted=41, settled=41, in_flight=0, succ=41, up_err=0,
            )

            # Rewrite 1a usage.json, record.json, and model-requests.jsonl to match R1-DSH-36 / 1a exactly:
            u1a = json.loads((rdir_1a / "usage.json").read_text("utf-8"))
            u1a["requests"] = 60  # 55 settled POST + 4 settled GET + 1 settled aux GET /v1/models
            u1a["in_flight_at_close"] = 1
            u1a["refused"] = {"model": 3}
            u1a["inference"]["auxiliary_requests"] = 1
            u1a["param_checks"] = {
                "checked": 60,
                "first_failure_path": "model",
                "first_failure_rule": "model",
                "rules": [
                    {"name": "model", "path": "model", "expected": s15.LOCKED_MODEL_ROUTE, "missing": 4, "mismatched": 0},
                    {"name": "reasoning_effort", "path": "output_config.effort", "expected": "max", "missing": 4, "mismatched": 0},
                ],
            }
            (rdir_1a / "usage.json").write_text(json.dumps(u1a) + "\n", encoding="utf-8")
            rec_1a = json.loads((rdir_1a / "record.json").read_text("utf-8"))
            rec_1a["invalid"] = {"verdict": "invalid", "reason": "in-flight model requests remained unclosed"}
            rec_1a["usage"] = u1a
            (rdir_1a / "record.json").write_text(json.dumps(rec_1a) + "\n", encoding="utf-8")

            gw_rows: list[dict[str, object]] = []
            for _ in range(3):
                gw_rows.append({
                    "owner": "dev/runs/r0001", "pool": "baseline", "method": "POST", "path": "/v1/tools/search",
                    "status": 403, "refused": f"model not allowed; this key may use {s15.LOCKED_MODEL_ROUTE}",
                })
            gw_rows.append({
                "owner": "dev/runs/r0001", "pool": "baseline", "category": "auxiliary",
                "method": "GET", "path": "/v1/models", "status": 200,
                "requests": 1, "successful_responses": 1, "upstream_errors": 0,
                "input_tokens": 0, "output_tokens": 0, "response_models": [],
            })
            for gpath in ("/", "/docs", "/openapi.json", "/health"):
                gw_rows.append({
                    "owner": "dev/runs/r0001", "pool": "baseline", "category": "inference",
                    "method": "GET", "path": gpath, "status": 404,
                    "requests": 1, "successful_responses": 0, "upstream_errors": 0,
                    "input_tokens": 0, "output_tokens": 0, "response_models": [],
                })
            for _ in range(55):
                gw_rows.append({
                    "owner": "dev/runs/r0001", "pool": "baseline", "category": "inference",
                    "method": "POST", "path": "/v1/messages", "status": 200,
                    "requests": 1, "successful_responses": 1, "upstream_errors": 0,
                    "input_tokens": 1200, "output_tokens": 300,
                    "response_models": [s15.LOCKED_RESPONSE_MODEL],
                })
            (s1a / "model-requests.jsonl").write_text(
                "\n".join(json.dumps(r) for r in gw_rows) + "\n", encoding="utf-8"
            )

            insp_1a = s15.inspect_real_slot(
                pair_id=pid, arm="1a", task=task, run_uid="R1-DSH-36-1a-test",
                slot_state=s1a, arm_scen=scens["1a"], expected_64_hash=hashes["1a"],
            )
            self.assertTrue(insp_1a["infra_ok"], insp_1a["infra_errors"])
            self.assertEqual(insp_1a["verdict"], "invalid")
            self.assertEqual(insp_1a["invalid_reason"], "in-flight model requests remained unclosed")
            self.assertEqual(insp_1a["score"], 0)
            self.assertEqual(insp_1a["model"], s15.LOCKED_RESPONSE_MODEL)

            executor = s15.RealHbHostPairExecutor(
                hb_host=Path("/bin/false"),
                arm_scenarios=scens,
                harness_hashes=hashes,
                state_root=state_root,
                receipts_root=root / "receipts",
            )
            state_p = root / "scheduler_state.json"
            sched = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
            sched.initialize_or_resume(is_resume=False)
            sched.state["scheduler_status"] = "PAUSED_INFRA_FAILURE"  # type: ignore[index]
            sched.state["pairs"][pid]["status"] = "infra_failed"  # type: ignore[index]
            sched.state["pairs"][pid]["slots"] = {  # type: ignore[index]
                "1a": {"run_uid": "R1-DSH-36-1a-orig"},
                "2a": {"run_uid": "R1-DSH-36-2a-orig"},
            }
            s15.atomic_write_json(state_p, sched.state)

            custom_hup_called = False

            def _custom_hup(_signum, _frame):
                nonlocal custom_hup_called
                custom_hup_called = True

            old_hup = signal.signal(signal.SIGHUP, _custom_hup) if hasattr(signal, "SIGHUP") else None
            try:
                sched_res = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
                sched_res.initialize_or_resume(is_resume=True, ack_infra_rescore=True)

                def _clock_sending_hup() -> float:
                    if hasattr(signal, "SIGHUP"):
                        os.kill(os.getpid(), signal.SIGHUP)
                    return time.time()

                self.assertEqual(
                    sched_res.run(install_signal_handlers=True, clock_fn=_clock_sending_hup),
                    "COMPLETED",
                )
                self.assertFalse(custom_hup_called)
                if hasattr(signal, "SIGHUP"):
                    self.assertIs(signal.getsignal(signal.SIGHUP), _custom_hup)
            finally:
                if old_hup is not None and hasattr(signal, "SIGHUP"):
                    signal.signal(signal.SIGHUP, old_hup)

            pe = sched_res.state["pairs"][pid]  # type: ignore[index]
            self.assertEqual(pe["status"], "completed")
            self.assertAlmostEqual(float(pe["skew_seconds"]), round(abs(st_2a - st_1a), 6), places=6)
            self.assertEqual(pe["slots"]["1a"]["started_unix"], st_1a)
            self.assertEqual(pe["slots"]["2a"]["started_unix"], st_2a)
            self.assertEqual(pe["slots"]["1a"]["verdict"], "invalid")
            self.assertEqual(pe["slots"]["1a"]["invalid_reason"], "in-flight model requests remained unclosed")
            self.assertEqual(pe["slots"]["1a"]["score"], 0)
            self.assertEqual(pe["slots"]["2a"]["verdict"], "valid")
            self.assertEqual(pe["slots"]["2a"]["score"], 1)

    def test_passing_run_invalidated_solely_by_get_probe_fails_fairness_guard(self) -> None:
        from cvdp_matrix.templates_common import COMMON_PY
        from cvdp_matrix.templates_invalid import INVALID_PY

        row = next(r for r in s15.load_frozen_schedule() if r["pair_id"] == "R1-DSH-36")
        pid, task = row["pair_id"], row["task"]
        hashes = {arm: _make_64_hash(arm) for arm in s15.ARM_ORDER}
        with tempfile.TemporaryDirectory(prefix="hb-s15-getfair-") as tmp:
            root = Path(tmp)
            scens = {a: _make_minimal_arm_scenario(root / f"arm_{a}", [task], score_val=1.0) for a in s15.ARM_ORDER}
            for a in ("1a", "2a"):
                (scens[a] / "common.py").write_text(COMMON_PY, encoding="utf-8")
                inv_p = scens[a] / "invalid.py"
                inv_p.write_text(INVALID_PY, encoding="utf-8")
                inv_p.chmod(0o755)

            state_root = root / "state_root"
            s1a = state_root / "slots" / pid / "1a"
            s2a = state_root / "slots" / pid / "2a"
            base_st = time.time() - 20.0
            rdir_1a = _populate_slot_run_files(
                s1a, task=task, harness_hash=hashes["1a"], started_unix=base_st,
                verdict="invalid", score=1.0, admitted=21, settled=21, in_flight=0, succ=20, up_err=0,
            )
            _populate_slot_run_files(
                s2a, task=task, harness_hash=hashes["2a"], started_unix=base_st + 0.05,
                verdict="valid", score=1.0, admitted=20, settled=20, in_flight=0, succ=20, up_err=0,
            )

            u1a = json.loads((rdir_1a / "usage.json").read_text("utf-8"))
            u1a["param_checks"] = {
                "checked": 21,
                "first_failure_path": "model",
                "first_failure_rule": "model",
                "rules": [
                    {"name": "model", "path": "model", "expected": s15.LOCKED_MODEL_ROUTE, "missing": 1, "mismatched": 0},
                    {"name": "reasoning_effort", "path": "output_config.effort", "expected": "max", "missing": 1, "mismatched": 0},
                ],
            }
            (rdir_1a / "usage.json").write_text(json.dumps(u1a) + "\n", encoding="utf-8")
            rec_1a = json.loads((rdir_1a / "record.json").read_text("utf-8"))
            rec_1a["invalid"] = {"verdict": "invalid", "reason": "gateway did not observe the configured model"}
            rec_1a["usage"] = u1a
            (rdir_1a / "record.json").write_text(json.dumps(rec_1a) + "\n", encoding="utf-8")

            gw_rows = [{
                "owner": "dev/runs/r0001", "pool": "baseline", "category": "inference",
                "method": "GET", "path": "/health", "status": 404,
                "requests": 1, "successful_responses": 0, "upstream_errors": 0,
                "input_tokens": 0, "output_tokens": 0, "response_models": [],
            }]
            for _ in range(20):
                gw_rows.append({
                    "owner": "dev/runs/r0001", "pool": "baseline", "category": "inference",
                    "method": "POST", "path": "/v1/messages", "status": 200,
                    "requests": 1, "successful_responses": 1, "upstream_errors": 0,
                    "input_tokens": 800, "output_tokens": 200,
                    "response_models": [s15.LOCKED_RESPONSE_MODEL],
                })
            (s1a / "model-requests.jsonl").write_text(
                "\n".join(json.dumps(r) for r in gw_rows) + "\n", encoding="utf-8"
            )

            res = s15.inspect_real_slot(
                pair_id=pid, arm="1a", task=task, run_uid="uid-get-fairness",
                slot_state=s1a, arm_scen=scens["1a"], expected_64_hash=hashes["1a"],
            )
            self.assertFalse(res["infra_ok"])
            self.assertIn("gateway_get_false_invalid_on_passing_run", res["infra_errors"])  # type: ignore[arg-type]

            # Also verify --ack-infra-rescore refuses to silently convert a passing score=1 run into 0:
            executor = s15.RealHbHostPairExecutor(
                hb_host=Path("/bin/false"), arm_scenarios=scens, harness_hashes=hashes,
                state_root=state_root, receipts_root=root / "receipts",
            )
            state_p = root / "scheduler_state.json"
            sched = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
            sched.initialize_or_resume(is_resume=False)
            sched.state["scheduler_status"] = "PAUSED_INFRA_FAILURE"  # type: ignore[index]
            sched.state["pairs"][pid]["status"] = "infra_failed"  # type: ignore[index]
            s15.atomic_write_json(state_p, sched.state)
            with self.assertRaises(s15.Stage15Error):
                sched_res = s15.TwoPoolPairedScheduler(schedule_rows=[row], state_path=state_p, executor=executor)
                sched_res.initialize_or_resume(is_resume=True, ack_infra_rescore=True)

    def test_genuine_param_check_mismatch_missing_post_and_budget_refusal_fail_infra_ok(self) -> None:
        task = "cvdp_agentic_dynamic_equalizer_0004"
        h1a = _make_64_hash("1a")
        with tempfile.TemporaryDirectory(prefix="hb-s15-mismatch-") as tmp:
            root = Path(tmp)
            scen = _make_minimal_arm_scenario(root / "arm_1a", [task], score_val=0.0)
            s_mis = root / "state_mis"
            rdir = _populate_slot_run_files(
                s_mis, task=task, harness_hash=h1a, started_unix=time.time() - 10.0,
                verdict="invalid", score=0.0, admitted=10, settled=10, in_flight=0, succ=9, up_err=0,
            )

            # 1) Real mismatched: 1 on POST /v1/messages (even alongside 1 GET /health probe):
            gw_rows = [{
                "owner": "dev/runs/r0001", "pool": "baseline", "category": "inference",
                "method": "GET", "path": "/health", "status": 404,
                "requests": 1, "successful_responses": 0, "upstream_errors": 0,
                "input_tokens": 0, "output_tokens": 0, "response_models": [],
            }] + [{
                "owner": "dev/runs/r0001", "pool": "baseline", "category": "inference",
                "method": "POST", "path": "/v1/messages", "status": 200,
                "requests": 1, "successful_responses": 1, "upstream_errors": 0,
                "input_tokens": 500, "output_tokens": 100,
                "response_models": [s15.LOCKED_RESPONSE_MODEL],
            } for _ in range(9)]
            (s_mis / "model-requests.jsonl").write_text(
                "\n".join(json.dumps(r) for r in gw_rows) + "\n", encoding="utf-8"
            )
            uj = json.loads((rdir / "usage.json").read_text("utf-8"))
            uj["param_checks"] = {
                "checked": 10,
                "first_failure_path": "model",
                "first_failure_rule": "model",
                "rules": [
                    {"name": "model", "path": "model", "expected": s15.LOCKED_MODEL_ROUTE, "missing": 1, "mismatched": 1},
                    {"name": "reasoning_effort", "path": "output_config.effort", "expected": "max", "missing": 1, "mismatched": 0},
                ],
            }
            (rdir / "usage.json").write_text(json.dumps(uj) + "\n", encoding="utf-8")
            res_mis = s15.inspect_real_slot(
                pair_id="R1-DSH-36", arm="1a", task=task, run_uid="uid-mis",
                slot_state=s_mis, arm_scen=scen, expected_64_hash=h1a,
            )
            self.assertFalse(res_mis["infra_ok"])
            self.assertIn("gateway_param_check_failed:model", res_mis["infra_errors"])  # type: ignore[arg-type]

            # 2) POST missing model (missing=2 while non_aux_get_count=1):
            uj["param_checks"]["rules"][0] = {
                "name": "model", "path": "model", "expected": s15.LOCKED_MODEL_ROUTE, "missing": 2, "mismatched": 0,
            }
            (rdir / "usage.json").write_text(json.dumps(uj) + "\n", encoding="utf-8")
            res_missing_post = s15.inspect_real_slot(
                pair_id="R1-DSH-36", arm="1a", task=task, run_uid="uid-missing-post",
                slot_state=s_mis, arm_scen=scen, expected_64_hash=h1a,
            )
            self.assertFalse(res_missing_post["infra_ok"])
            self.assertIn("gateway_param_check_failed:model", res_missing_post["infra_errors"])  # type: ignore[arg-type]

            # 3) Budget refusal (must never be treated as local sandbox model refusal):
            uj["param_checks"]["rules"][0]["missing"] = 1
            uj["refused"] = {"budget": 1}
            (rdir / "usage.json").write_text(json.dumps(uj) + "\n", encoding="utf-8")
            with (s_mis / "model-requests.jsonl").open("a", encoding="utf-8") as gf:
                gf.write(json.dumps({
                    "owner": "dev/runs/r0001", "pool": "baseline", "method": "POST", "path": "/v1/messages",
                    "status": 403, "refused": "budget reached: requests 10 >= 10",
                }) + "\n")
            res_budget = s15.inspect_real_slot(
                pair_id="R1-DSH-36", arm="1a", task=task, run_uid="uid-budget",
                slot_state=s_mis, arm_scen=scen, expected_64_hash=h1a,
            )
            self.assertFalse(res_budget["infra_ok"])
            self.assertTrue(any("gateway_refused_requests" in e for e in res_budget["infra_errors"]))  # type: ignore[union-attr]
            self.assertTrue(any("gateway_log_refused" in e for e in res_budget["infra_errors"]))  # type: ignore[union-attr]


if __name__ == "__main__":
    unittest.main()
