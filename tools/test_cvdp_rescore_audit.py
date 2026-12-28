#!/usr/bin/env python3
"""Offline unit tests for CVDP v2 plan/orchestration fixes and tools/cvdp_rescore_audit.py."""
from __future__ import annotations

import argparse
import gzip
import importlib.util
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import symtable
import sys
import tempfile
import tomllib
import unittest
from unittest import mock

REPO_ROOT = Path(__file__).resolve().parents[1]
TOOLS_DIR = REPO_ROOT / "tools"
if str(TOOLS_DIR) not in sys.path:
    sys.path.insert(0, str(TOOLS_DIR))

from cvdp_matrix import (  # noqa: E402
    TASKSETS,
    bootstrap,
    builder,
    templates_common as tc,
    templates_developers as td,
    templates_invalid as ti,
    templates_solvers as ts,
)
import cvdp_rescore_audit as cra  # noqa: E402


def _load_cvdp_matrix_cli():
    cli_path = TOOLS_DIR / "cvdp_matrix.py"
    spec = importlib.util.spec_from_file_location("cvdp_matrix_cli_mod", cli_path)
    assert spec and spec.loader
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


cvdp_cli = _load_cvdp_matrix_cli()


class TestVerifierPlansAndTemplates(unittest.TestCase):
    def test_embedded_python_templates_compile_and_symtable(self):
        templates = [
            (tc, "COMMON_PY"), (tc, "SCORE_PY"), (tc, "ENTER_PY"),
            (tc, "ISOLATION_PY"), (tc, "FORWARD_PY"),
            (ts, "SOLVER_RUN_PY"), (ts, "CLAUDE_ENTRY_PY"), (ts, "CLAUDE_GUARD_PY"),
            (ts, "DSH_ENTRY_PY"), (ts, "DSH_LAUNCH_PY"),
            (ti, "INVALID_PY"), (td, "DEV_CONTAINER_PY"),
        ]
        for mod, attr in templates:
            src = getattr(mod, attr)
            compile(src, attr, "exec")
            symtable.symtable(src, attr, "exec")

    def test_verifier_plans_v2_invariants_and_yaml_order(self):
        plans_path = TOOLS_DIR / "cvdp_matrix/assets/verifier_plans.json.gz"
        plans = json.load(gzip.open(plans_path, "rt", encoding="utf-8"))
        self.assertEqual(len(plans), 167)

        heavy_services = 0
        s1_services = 0
        try:
            import yaml
        except ImportError:
            yaml = None

        for key, spec in TASKSETS.items():
            heavy = bool(spec["heavy"])
            split = tomllib.loads((REPO_ROOT / "src/harness_builder/tasksets" / f"{key}.toml").read_text("utf-8"))
            wanted = set(split["sets"]["practice"]) | set(split["sets"]["exam"])
            gz_jsonl = TOOLS_DIR / "cvdp_matrix/assets" / (spec["jsonl"] + ".gz")
            rows = [json.loads(ln) for ln in gzip.open(gz_jsonl, "rt", encoding="utf-8") if ln.strip()]
            self.assertEqual({r["id"] for r in rows}, wanted)
            expected_wdir = "/rundir" if heavy else "/code/rundir"

            for r in rows:
                tid = r["id"]
                ps = plans[tid]
                self.assertTrue(len(ps) >= 1)
                for svc in ps:
                    self.assertEqual(svc["workdir"], expected_wdir, f"{tid}/{svc['name']} wrong workdir")
                    self.assertTrue(svc["argv"], f"{tid}/{svc['name']} empty argv")
                    if heavy:
                        heavy_services += 1
                    else:
                        s1_services += 1
                if yaml is not None:
                    dc = yaml.safe_load(r["harness"]["docker-compose.yml"])
                    self.assertEqual(
                        list(dc["services"].keys()),
                        [s["name"] for s in ps],
                        f"Service declaration order mismatch on {tid}",
                    )

        self.assertEqual(heavy_services, 81)
        self.assertEqual(s1_services, 97)
        self.assertEqual(bootstrap.PLAN_SCHEMA_VERSION, 2)

    def test_build_and_validate_service_plans_reject_contradictions(self):
        compose = (
            "services:\n"
            "  z_first:\n"
            "    image: __OSS_SIM_IMAGE__\n"
            "    command: pytest -q /src/test_z.py\n"
            "  a_second:\n"
            "    image: __OSS_SIM_IMAGE__\n"
            "    working_dir: /code/rundir\n"
            "    command: sh -c 'iverilog /code/rtl/a.v && vvp a.out'\n"
        )
        try:
            import yaml  # noqa: F401
        except ImportError:
            self.skipTest("PyYAML not installed in host Python")
        heavy_svcs = bootstrap.build_service_plans("t_heavy", {"docker-compose.yml": compose}, heavy=True)
        self.assertEqual([s["name"] for s in heavy_svcs], ["z_first", "a_second"])
        self.assertTrue(all(s["workdir"] == "/rundir" for s in heavy_svcs))

        s1_svcs = bootstrap.build_service_plans("t_s1", {"docker-compose.yml": compose}, heavy=False)
        self.assertEqual([s["name"] for s in s1_svcs], ["z_first", "a_second"])
        self.assertTrue(all(s["workdir"] == "/code/rundir" for s in s1_svcs))

        bad_heavy = [dict(heavy_svcs[0], workdir="/code/rundir")]
        with self.assertRaises(RuntimeError):
            bootstrap.validate_service_plans("t_heavy", bad_heavy, heavy=True)

    def test_score_py_heavy_rundir_isolation_and_false_zero_banner(self):
        with tempfile.TemporaryDirectory() as td_str:
            root = Path(td_str)
            scen = root / "scen"
            scen.mkdir()
            (scen / "common.py").write_text(tc.COMMON_PY, encoding="utf-8")
            (scen / "score.py").write_text(tc.SCORE_PY, encoding="utf-8")
            troot = root / "tasks/t_i2c"
            (troot / "public").mkdir(parents=True)
            (troot / "public/instruction.md").write_text("inst\n", encoding="utf-8")
            (troot / "verifier/src").mkdir(parents=True)
            (troot / "verifier/rundir").mkdir(parents=True)
            (troot / "verifier/rundir/harness_seed.txt").write_text("clean\n", encoding="utf-8")
            # Intentionally write a stale v1 workdir="/code/rundir" with heavy=True to verify SCORE_PY overrides to /rundir!
            (troot / "verifier/plan.json").write_text(json.dumps({
                "task_id": "t_i2c",
                "heavy": True,
                "services": [{"name": "xrun", "argv": ["sh", "-c", "vvp a.out"], "environment": {}, "workdir": "/code/rundir"}],
            }), encoding="utf-8")
            (scen / "site.json").write_text(json.dumps({
                "tasks_root": str(root / "tasks"),
                "sim_image": "nvidia/cvdp-sim:v1.0.0",
                "verify_cpus": "2",
                "verify_memory": "6g",
                "score_seconds": 120,
            }), encoding="utf-8")

            prod = root / "product"
            (prod / "submission/code/rtl").mkdir(parents=True)
            (prod / "submission/code/rtl/dut.v").write_text("module dut; endmodule\n", encoding="utf-8")
            (prod / "submission/code/rundir").mkdir(parents=True)
            (prod / "submission/code/rundir/stale_solver_clutter.out").write_text("bad\n", encoding="utf-8")
            out_dir = root / "score_out"
            out_dir.mkdir()

            fake_bin = root / "fake_bin"
            fake_bin.mkdir()
            captured_args = root / "docker_args.json"
            fake_docker = fake_bin / "docker"
            fake_docker.write_text(
                "#!/usr/bin/env python3\n"
                "import json, os, pathlib, sys\n"
                "args = sys.argv[1:]\n"
                "if 'chown -R' in ' '.join(args):\n"
                "    sys.exit(0)\n"
                "mounts = {}\n"
                "for i, a in enumerate(args):\n"
                "    if a == '--mount':\n"
                "        kv = dict(p.split('=', 1) for p in args[i+1].split(',') if '=' in p)\n"
                "        mounts[kv['dst']] = kv['src']\n"
                "code_rundir_files = sorted(os.listdir(os.path.join(mounts['/code'], 'rundir')))\n"
                "rundir_files = sorted(os.listdir(mounts['/rundir']))\n"
                f"pathlib.Path({str(captured_args)!r}).write_text(json.dumps({{'args': args, 'code_rundir': code_rundir_files, 'rundir': rundir_files}}))\n"
                "print('Compiling...\\nExecuting...\\nERROR: /src/async_fifo_tb.sv:88: 1200 mismatch\\n*** TEST FAILED – 387 errors detected ***')\n"
                "sys.exit(0)\n",
                encoding="utf-8",
            )
            fake_docker.chmod(0o755)

            env = dict(
                os.environ,
                PATH=f"{fake_bin}:{os.environ.get('PATH', '')}",
                HB_TASK="t_i2c",
                HB_PRODUCT=str(prod),
                HB_OUT=str(out_dir),
            )
            proc = subprocess.run([sys.executable, "-B", str(scen / "score.py")], env=env, capture_output=True, text=True)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            cap = json.loads(captured_args.read_text("utf-8"))
            d_args = cap["args"]
            w_idx = d_args.index("-w")
            self.assertEqual(d_args[w_idx + 1], "/rundir")
            self.assertIn("HOME=/rundir", d_args)
            self.assertIn("XDG_CACHE_HOME=/rundir/.cache", d_args)
            self.assertNotIn("stale_solver_clutter.out", cap["rundir"])
            self.assertNotIn("stale_solver_clutter.out", cap["code_rundir"])

            metrics = json.loads((out_dir / "verify/metrics.json").read_text("utf-8"))
            self.assertEqual(metrics["score"], 1.0)  # official exit-code score preserved
            self.assertEqual(metrics["strict_functional_score"], 0.0)
            self.assertIn("TEST FAILED", metrics["log_failure_banner"])


class TestMatrixOrchestrationFixes(unittest.TestCase):
    def test_stale_v1_materialized_marker_is_not_treated_as_up_to_date(self):
        with tempfile.TemporaryDirectory() as td_str:
            cvdp_data = Path(td_str) / "cvdp"
            taskset_name = "cvdp-agentic-oss"
            spec = TASKSETS[taskset_name]
            split = tomllib.loads((REPO_ROOT / f"src/harness_builder/tasksets/{taskset_name}.toml").read_text("utf-8"))
            count = len(split["sets"]["practice"]) + len(split["sets"]["exam"])
            out_root = cvdp_data / "tasks" / taskset_name
            out_root.mkdir(parents=True)
            # v1 marker had sha256 + count, but NO plan_schema == 2
            (out_root / ".materialized.json").write_text(
                json.dumps({"sha256": spec["sha256"], "count": count}) + "\n", encoding="utf-8"
            )
            (out_root / "stale_v1_sentinel.txt").write_text("v1\n", encoding="utf-8")
            with mock.patch.object(bootstrap, "_download", return_value=None):
                res = bootstrap.materialize_taskset(cvdp_data, REPO_ROOT, taskset_name, sim_image=None)
            self.assertEqual(res, out_root)
            self.assertFalse((out_root / "stale_v1_sentinel.txt").exists())
            new_meta = json.loads((out_root / ".materialized.json").read_text("utf-8"))
            self.assertEqual(new_meta.get("plan_schema"), 2)

    def test_prepare_transfer_clobber_protection_and_clean_state_export_wipe(self):
        with tempfile.TemporaryDirectory() as td_str:
            root = Path(td_str)
            exp_root = root / "exp"
            state_root = root / "state"
            cvdp_data = root / "cvdp"
            exp_dir = root / "experience"
            hb_host = root / "hb-host"
            for d in (exp_root, state_root, cvdp_data, exp_dir):
                d.mkdir(parents=True)
            hb_host.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
            hb_host.chmod(0o755)

            sdir = state_root / "transfer-pair1-control/dev-state"
            (sdir / "dev/runs/r0001").mkdir(parents=True)
            sentinel = sdir / "dev/runs/r0001/record.json"
            sentinel.write_text('{"run":"r0001","score":1.0}\n', encoding="utf-8")
            stale_export = exp_root / "runs/transfer-pair1-control/exported/harness"
            stale_export.mkdir(parents=True)
            (stale_export / "STALE.md").write_text("stale\n", encoding="utf-8")

            ns = argparse.Namespace(
                exp_root=str(exp_root), cvdp_data_root=str(cvdp_data), state_root=str(state_root),
                hb_host=str(hb_host), experience=str(exp_dir), pairs=1,
                developer="dsh", solver="dsh", model="m", url_env="U", key_env="K",
                taskset="cvdp-heavy-oss", dev_seconds=None, run_seconds=None,
                parallel_runs=None, exam_repeats=3, clean_state=False,
            )
            with mock.patch.dict(os.environ, {"U": "http://127.0.0.1:9", "K": "tok"}):
                with self.assertRaises(RuntimeError) as ctx:
                    cvdp_cli.cmd_prepare_transfer(ns)
            self.assertIn("--clean-state", str(ctx.exception))
            self.assertTrue(sentinel.is_file(), "Populated state must never be deleted without --clean-state")
            self.assertTrue((stale_export / "STALE.md").is_file())

            # Now test with --clean-state=True: both sdir AND rdir/exported must be wiped!
            ns.clean_state = True
            with (
                mock.patch.dict(os.environ, {"U": "http://127.0.0.1:9", "K": "tok"}),
                mock.patch.object(cvdp_cli, "check_host_assets", return_value={"ok": True}),
                mock.patch.object(cvdp_cli, "_prepare_dev_images", return_value=({"dsh": "img"}, root / "stock")),
                mock.patch.object(cvdp_cli, "assemble_scenario", return_value=None),
                mock.patch.object(cvdp_cli, "hb_json", return_value={"ready": True}),
                mock.patch.object(cvdp_cli, "qualify_and_plan_id", return_value="plan1234567890"),
            ):
                cvdp_cli.cmd_prepare_transfer(ns)
            self.assertFalse(sentinel.exists())
            self.assertFalse(stale_export.exists())

    def test_fresh_export_harness_replaces_stale_exported_tree(self):
        with tempfile.TemporaryDirectory() as td_str:
            root = Path(td_str)
            export_dir = root / "runs/2a/exported"
            (export_dir / "harness").mkdir(parents=True)
            (export_dir / "harness/OLD.txt").write_text("old\n", encoding="utf-8")

            def fake_hb_json(_hb, *argv):
                self.assertIn("export", argv)
                dst = Path(argv[-1])
                self.assertFalse((dst / "harness/OLD.txt").exists())
                (dst / "harness").mkdir(parents=True, exist_ok=True)
                (dst / "harness/NEW.txt").write_text("new\n", encoding="utf-8")
                return {"ready": True}

            with mock.patch.object(cvdp_cli, "hb_json", side_effect=fake_hb_json):
                hdir = cvdp_cli._fresh_export_harness(Path("/bin/true"), root / "dev-state", export_dir)
            self.assertFalse((hdir / "OLD.txt").exists())
            self.assertTrue((hdir / "NEW.txt").is_file())

    def test_spawn_detached_exit_marker_and_weekend_queue_failure_detection(self):
        with tempfile.TemporaryDirectory() as td_str:
            exp_root = Path(td_str) / "exp"
            logs_dir = exp_root / "logs"
            logs_dir.mkdir(parents=True)

            # 1) Non-zero detached process writes exit_code != 0 to .exit.json
            import warnings
            fail_marker = cvdp_cli._exit_marker_path(logs_dir, "1a-dsh-v0")
            with warnings.catch_warnings():
                warnings.simplefilter("ignore", ResourceWarning)
                pid = cvdp_cli._spawn_detached("echo 'access check c0001 failed'; exit 17", logs_dir / "1a-dsh-v0.log", fail_marker)
            for _ in range(40):
                if fail_marker.is_file():
                    break
                import time
                time.sleep(0.05)
            try:
                os.waitpid(pid, 0)
            except ChildProcessError:
                pass
            self.assertTrue(fail_marker.is_file())
            self.assertEqual(json.loads(fail_marker.read_text("utf-8"))["exit_code"], 17)

            # 2) _verify_wave_targets detects failed c0001 wave vs partial wave vs completed wave
            st_empty = exp_root / "s_empty"
            st_empty.mkdir()
            w_st, det = cvdp_cli._verify_wave_targets(
                exp_root, [{"slug": "1a-dsh-v0", "states": [{"label": "exam", "path": st_empty, "expected_slots": 6}]}]
            )
            self.assertEqual(w_st, "failed")
            self.assertEqual(det["targets"]["1a-dsh-v0"]["exit_code"], 17)

            st_partial = exp_root / "s_partial"
            st_partial.mkdir()
            (st_partial / "ledger_events.jsonl").write_text(
                '\n'.join([
                    json.dumps({"kind": "baseline_run", "data": {"task": "t1", "repeat": 1, "run": "r0001"}}),
                    json.dumps({"kind": "baseline_run", "data": {"task": "t1", "repeat": 2, "run": "r0002"}}),
                ]) + "\n",
                encoding="utf-8",
            )
            ok_marker = cvdp_cli._exit_marker_path(logs_dir, "slug-partial")
            ok_marker.write_text('{"exit_code": 0}\n', encoding="utf-8")
            w_st2, _ = cvdp_cli._verify_wave_targets(
                exp_root, [{"slug": "slug-partial", "states": [{"label": "exam", "path": st_partial, "expected_slots": 6}]}]
            )
            self.assertEqual(w_st2, "partial")

            w_st3, _ = cvdp_cli._verify_wave_targets(
                exp_root, [{"slug": "slug-partial", "states": [{"label": "exam", "path": st_partial, "expected_slots": 2}]}]
            )
            self.assertEqual(w_st3, "completed")

            # 3) Verify actual archived 1a-dsh-v0 / 1c-claude-v0 c0001 failure logs are flagged as failed!
            arch_s2 = REPO_ROOT / "docs/experiment_archive/server_analysis_bundle/hb_cvdp_s2"
            if (arch_s2 / "logs/1a-dsh-v0.log").is_file():
                w_arch, arch_det = cvdp_cli._verify_wave_targets(
                    arch_s2,
                    [{
                        "slug": "1a-dsh-v0",
                        "states": [{"label": "practice", "path": arch_s2 / "experiments/1a/practice-state", "expected_slots": 20}],
                    }],
                )
                self.assertEqual(w_arch, "failed")
                self.assertTrue(arch_det["targets"]["1a-dsh-v0"]["log_error"])

            # 4) Verify .exit.json=0 overrides older appended log error text from a prior attempt
            (logs_dir / "slug-partial.log").write_text('{"code": "RUN_STOPPED", "reason": "access check c0001 failed"}\n', encoding="utf-8")
            w_st4, _ = cvdp_cli._verify_wave_targets(
                exp_root, [{"slug": "slug-partial", "states": [{"label": "exam", "path": st_partial, "expected_slots": 2}]}]
            )
            self.assertEqual(w_st4, "completed")

    def test_check_host_assets_enforces_plan_schema_v2_and_atomic_export(self):
        with tempfile.TemporaryDirectory() as td_str:
            root = Path(td_str)
            hb = root / "hb-host"
            hb.write_text('#!/bin/sh\necho \'{"backend":"trusted-native","version":"0.6.0"}\'\n', encoding="utf-8")
            hb.chmod(0o755)
            cv = root / "cvdp"
            t_dir = cv / "tasks/cvdp-heavy-oss"
            r_dir = cv / "references/cvdp-heavy-oss/ref/submission/code"
            t_dir.mkdir(parents=True)
            r_dir.mkdir(parents=True)
            # v1 marker without plan_schema == 2 must be rejected
            (t_dir / ".materialized.json").write_text('{"sha256":"abc","count":75}\n', encoding="utf-8")
            with self.assertRaises(RuntimeError) as ctx:
                builder.check_host_assets(hb, cv, "cvdp-heavy-oss", require_docker=False)
            self.assertIn("plan_schema", str(ctx.exception))

            (t_dir / ".materialized.json").write_text('{"sha256":"abc","count":75,"plan_schema":2}\n', encoding="utf-8")
            facts = builder.check_host_assets(hb, cv, "cvdp-heavy-oss", require_docker=False)
            self.assertEqual(facts["plan_schema"], 2)

            # Atomic _fresh_export_harness preserves existing exported/harness if hb-host export fails
            export_dir = root / "runs/pair1/exported"
            (export_dir / "harness").mkdir(parents=True)
            (export_dir / "harness/KEEP.txt").write_text("keep\n", encoding="utf-8")
            with mock.patch.object(cvdp_cli, "hb_json", side_effect=RuntimeError("export boom")):
                with self.assertRaises(RuntimeError):
                    cvdp_cli._fresh_export_harness(hb, root / "dev-state", export_dir)
            self.assertTrue((export_dir / "harness/KEEP.txt").is_file())


def _snapshot_tree(root: Path) -> dict[str, tuple[int, str]]:
    import hashlib
    snap: dict[str, tuple[int, str]] = {}
    for p in sorted(root.rglob("*")):
        rel = p.relative_to(root).as_posix()
        if p.is_file() and not p.is_symlink():
            snap[rel] = (p.stat().st_mode, hashlib.sha256(p.read_bytes()).hexdigest())
        elif p.is_dir() and not p.is_symlink():
            snap[rel + "/"] = (p.stat().st_mode, "DIR")
    return snap


class TestRescoreAuditTool(unittest.TestCase):
    def test_readonly_boundary_rejects_overlapping_audit_out(self):
        with tempfile.TemporaryDirectory() as td_str:
            root = Path(td_str)
            exp = root / "hb_cvdp_s2"
            st = root / "hb_cvdp_s2_state"
            cv = root / "cvdp_data"
            for d in (exp, st, cv):
                d.mkdir()
            protected = [("exp_root", exp), ("state_root", st), ("cvdp_data_root", cv)]
            for bad in (exp, exp / "audit", st / "sub/out", cv / "tasks/out", root):
                with self.assertRaises(ValueError):
                    cra.validate_readonly_boundaries(bad, protected)
            ok = cra.validate_readonly_boundaries(root / "separate_audit_out", protected)
            self.assertEqual(ok, (root / "separate_audit_out").resolve())

    def test_log_failure_banner_precision_and_no_false_positives(self):
        # 1) i2c_0007 false-zero-exit log
        i2c_log = (
            "=== service: xrun (rc=0) ===\n"
            "Compiling...\nExecuting...\n"
            "ERROR: /src/async_fifo_tb.sv:88: 1200 mismatch\n"
            "*** TEST FAILED – 387 errors detected ***\n"
        )
        b1 = cra.detect_log_failure_banner(i2c_log)
        self.assertIsNotNone(b1)
        self.assertIn("TEST FAILED – 387 errors detected", b1)

        # 2) Unhalted iverilog syntax/elaboration error preceding stale vvp a.out (rc=0)
        iv_log = (
            "=== service: tb_test (rc=0) ===\n"
            "Compiling...\n"
            "/code/rtl/dut.v:42: syntax error\n"
            "I give up.\n"
            "Executing...\n"
            "*** TEST PASSED ***\n"
        )
        b2 = cra.detect_log_failure_banner(iv_log)
        self.assertIsNotNone(b2)
        self.assertIn("syntax error", b2)

        # 2b) Unhalted iverilog `error:` diagnostic (`dut.v:12: error: Unable to bind wire x`)
        iv_bind_log = (
            "=== service: tb_test (rc=0) ===\n"
            "Compiling...\n"
            "/code/rtl/dut.v:12: error: Unable to bind wire/reg/memory `x'\n"
            "Executing...\n"
        )
        b2b = cra.detect_log_failure_banner(iv_bind_log)
        self.assertIsNotNone(b2b)
        self.assertIn("error: Unable to bind", b2b)

        # 3) Benign passing logs that MUST NOT false-positive (including "0 tests failed" & cocotb negative stimulus)
        benign_logs = (
            "=== service: xrun (rc=0) ===\n--- Test 5: Parity error detection ---\n[100] PASS: ok\n",
            "=== service: pytest (rc=0) ===\nINFO cocotb: TESTS FAILED : 0\n=== 4 passed in 1.2s ===\n",
            "=== service: pytest (rc=0) ===\nSummary: 12 tests passed, 0 tests failed\nno tests failed\n",
            "=== service: sanity (rc=0) ===\nERROR: illegal opcode injected (expected negative test)\nTESTS=4 PASS=4 FAIL=0 SKIP=0\n",
            "=== service: xrun (rc=0) ===\nUART Receiver: Data: 0x12, Parity Error: 0\n*** TEST PASSED – no mismatches detected ***\n",
            "=== service: xrun (rc=0) ===\nERROR: 0\nstatus:12: Error: 0\n",
        )
        for clean_log in benign_logs:
            self.assertIsNone(cra.detect_log_failure_banner(clean_log), f"False positive on: {clean_log}")

    def _build_synthetic_s2_fixture(self, root: Path) -> tuple[Path, Path, Path]:
        exp_root = root / "s2_exp"
        state_root = root / "s2_state"
        cvdp_root = root / "cvdp_data"
        exp_root.mkdir()
        state_root.mkdir()
        tasks_dir = cvdp_root / "tasks/cvdp-heavy-oss"
        tasks_dir.mkdir(parents=True)

        _, _, v2_plans = cra.load_heavy_split_and_v2_plans(REPO_ROOT)
        t_cwd_flip = "cvdp_agentic_heavy_SoomRV_0002"       # exam CWD-diff task
        t_i2c = "cvdp_agentic_heavy_i2c_0007"               # exam CWD-diff + count-anomaly task
        t_same = "cvdp_agentic_heavy_2dconv-FPGA_0009"      # exam same-CWD task
        t_prac = "cvdp_agentic_heavy_edma_0001"             # practice CWD-diff task

        for tid, v1_wdir in (
            (t_cwd_flip, "/code/rundir"),
            (t_i2c, "/code/rundir"),
            (t_same, "/rundir"),
            (t_prac, "/code/rundir"),
        ):
            td = tasks_dir / tid
            (td / "verifier/src").mkdir(parents=True)
            (td / "verifier/src/test_stub.py").write_text("# ro verifier\n", encoding="utf-8")
            (td / "verifier/rundir").mkdir(parents=True)
            (td / "public/code/rtl").mkdir(parents=True)
            (td / "public/code/rtl/orig.v").write_text("module orig; endmodule\n", encoding="utf-8")
            svcs_v1 = [dict(s, workdir=v1_wdir) for s in v2_plans[tid]]
            (td / "verifier/plan.json").write_text(
                json.dumps({"task_id": tid, "heavy": True, "services": svcs_v1}) + "\n", encoding="utf-8"
            )

        pairs_cfg = {}
        for p_idx in (1, 2):
            pkey = f"pair{p_idx}"
            pairs_cfg[pkey] = {}
            for arm in ("control", "treatment"):
                slug = f"transfer-{pkey}-{arm}"
                dev_st = state_root / slug / "dev-state"
                ex_st = state_root / slug / "exam-state"
                pr_st = state_root / slug / "practice-eval-state"
                dev_st.mkdir(parents=True)
                ex_st.mkdir(parents=True)
                # Intentionally omit pair2/control/practice-eval-state to verify graceful handling!
                if not (pkey == "pair2" and arm == "control"):
                    pr_st.mkdir(parents=True)

                pairs_cfg[pkey][arm] = {
                    "slug": slug,
                    "scenario": str(exp_root / "runs" / slug / "dev-scenario"),
                    "state": str(dev_st),
                    "plan_id": "p123",
                    "exam_dir": str(exp_root / "runs" / slug / "exam-scenario"),
                    "exam_state": str(ex_st),
                    "practice_eval_dir": str(exp_root / "runs" / slug / "practice-eval-scenario"),
                    "practice_eval_state": str(pr_st),
                }

                # Populate exam-state with 3 runs:
                # r0001: t_cwd_flip (orig=0.0 in /code/rundir; flips 0->1 in /rundir on treatment)
                # r0002: t_i2c (orig=1.0, pt=0, tt=387 count-anomaly + solver leftover a.out)
                # r0003: t_same (orig=1.0, same-CWD, not rescored unless --all-exam)
                ex_events = []
                for rid, tid, orig_sc, pt, tt, slog in (
                    ("r0001", t_cwd_flip, 0.0, 0, 1, "=== service: 01-new-tb (rc=1) ===\nFileNotFoundError in /code/rundir\n"),
                    ("r0002", t_i2c, 1.0, 0, 387, "=== service: xrun (rc=0) ===\nERROR: /src/async_fifo_tb.sv:88: err\n*** TEST FAILED – 387 errors detected ***\n"),
                    ("r0003", t_same, 1.0, 1, 1, "=== service: direct (rc=0) ===\n1 passed\n"),
                ):
                    rdir = ex_st / "dev/runs" / rid
                    (rdir / "out/submission/code/rtl").mkdir(parents=True)
                    (rdir / "out/submission/code/rtl/sol.v").write_text(f"// {arm}\n", encoding="utf-8")
                    (rdir / "out/submission/code/rundir").mkdir(parents=True)
                    (rdir / "out/submission/code/rundir/solver_junk.tmp").write_text("junk\n", encoding="utf-8")
                    (rdir / "out/submission/code/a.out").write_text("stale_binary\n", encoding="utf-8")
                    (rdir / "out/submission/code/sim_build").mkdir(parents=True)
                    (rdir / "out/submission/code/sim_build/stale.o").write_text("obj\n", encoding="utf-8")
                    (rdir / "score/verify").mkdir(parents=True)
                    (rdir / "score/verify/metrics.json").write_text(json.dumps({
                        "task_id": tid, "score": orig_sc, "passed_tests": pt, "total_tests": tt,
                        "compile_ok": 1, "failure_kind": "none" if orig_sc == 1.0 else "assertion_or_sim_failure",
                    }), encoding="utf-8")
                    (rdir / "score/verify/summary.log").write_text(slog, encoding="utf-8")
                    ex_events.append({"kind": "run_finished", "data": {"run": rid, "task": tid, "score": orig_sc, "invalid": {"verdict": "valid"}}})
                    ex_events.append({"kind": "baseline_run", "data": {"run": rid, "task": tid, "repeat": 1, "attempt": 1, "invalid": "valid"}})
                (ex_st / "ledger").mkdir(parents=True)
                (ex_st / "ledger/ledger.jsonl").write_text("\n".join(json.dumps(e) for e in ex_events) + "\n", encoding="utf-8")

                # Populate practice-eval-state if it exists
                if pr_st.is_dir():
                    rdir = pr_st / "dev/runs/r0001"
                    (rdir / "out/submission/code/rtl").mkdir(parents=True)
                    (rdir / "out/submission/code/rtl/prac.v").write_text(f"// {arm}\n", encoding="utf-8")
                    (rdir / "score/verify").mkdir(parents=True)
                    (rdir / "score/verify/metrics.json").write_text(json.dumps({
                        "task_id": t_prac, "score": 1.0, "passed_tests": 1, "total_tests": 1, "compile_ok": 1, "failure_kind": "none",
                    }), encoding="utf-8")
                    (rdir / "score/verify/summary.log").write_text("=== service: 01-new-tb (rc=0) ===\n1 passed\n", encoding="utf-8")
                    pr_ev = [
                        {"kind": "run_finished", "data": {"run": "r0001", "task": t_prac, "score": 1.0, "invalid": {"verdict": "valid"}}},
                        {"kind": "baseline_run", "data": {"run": "r0001", "task": t_prac, "repeat": 1, "attempt": 1, "invalid": "valid"}},
                    ]
                    (pr_st / "ledger").mkdir(parents=True)
                    (pr_st / "ledger/ledger.jsonl").write_text("\n".join(json.dumps(e) for e in pr_ev) + "\n", encoding="utf-8")

                # Populate dev-state with BOTH a dev run r0001 AND a standalone probe dev/scores/s0001
                dr = dev_st / "dev/runs/r0001"
                (dr / "out/submission/code/rtl").mkdir(parents=True)
                (dr / "out/submission/code/rtl/dev.v").write_text(f"// {arm}\n", encoding="utf-8")
                ds = dev_st / "dev/scores/s0001"
                (ds / "product/rtl").mkdir(parents=True)
                (ds / "product/rtl/probe.v").write_text(f"// {arm}\n", encoding="utf-8")
                dev_ev = [
                    {"kind": "run_finished", "data": {"run": "r0001", "task": t_prac, "score": 1.0, "invalid": {"verdict": "valid"}}},
                    {"kind": "score_finished", "data": {"score": "s0001", "task": t_prac, "score_value": 0.0, "source": str(ds / "product")}},
                ]
                (dev_st / "ledger").mkdir(parents=True)
                (dev_st / "ledger/ledger.jsonl").write_text("\n".join(json.dumps(e) for e in dev_ev) + "\n", encoding="utf-8")

        (exp_root / "TRANSFER_PREFLIGHT.json").write_text(json.dumps({
            "taskset": "cvdp-heavy-oss",
            "developer": "dsh",
            "solver": "dsh",
            "model": "test-model",
            "exam_repeats": 1,
            "cvdp_data_root": str(cvdp_root),
            "pairs": pairs_cfg,
        }, indent=2) + "\n", encoding="utf-8")
        return exp_root, state_root, cvdp_root

    def test_full_rescore_modes_readonly_resume_and_chunk_roundtrip(self):
        with tempfile.TemporaryDirectory() as td_str:
            root = Path(td_str)
            exp_root, state_root, cvdp_root = self._build_synthetic_s2_fixture(root)
            audit_out = root / "audit_out"

            snap_exp_before = _snapshot_tree(exp_root)
            snap_state_before = _snapshot_tree(state_root)
            snap_cvdp_before = _snapshot_tree(cvdp_root)

            docker_calls: list[list[str]] = []

            def fake_docker_run(argv, **kwargs):
                self.assertEqual(argv[0], "docker")
                self.assertIn("--network", argv)
                self.assertEqual(argv[argv.index("--network") + 1], "none")
                docker_calls.append(list(argv))

                wdir = argv[argv.index("-w") + 1]
                expected_home = "/rundir" if wdir == "/rundir" else "/code/rundir"
                self.assertIn(f"HOME={expected_home}", argv)
                self.assertIn(f"XDG_CACHE_HOME={expected_home}/.cache", argv)

                mounts = {}
                mount_specs = {}
                for i, tok in enumerate(argv):
                    if tok == "--mount":
                        spec_s = argv[i + 1]
                        kv = dict(p.split("=", 1) for p in spec_s.split(",") if "=" in p)
                        mounts[kv["dst"]] = Path(kv["src"])
                        mount_specs[kv["dst"]] = spec_s
                self.assertIn(",readonly", mount_specs["/src"])
                # Mounted /code and /rundir must ALWAYS be inside audit_out/tmp, NEVER inside state_root or cvdp_root!
                self.assertTrue(mounts["/code"].is_relative_to(audit_out.resolve()))
                self.assertTrue(mounts["/rundir"].is_relative_to(audit_out.resolve()))

                code_dir = mounts["/code"]
                sol_files = list((code_dir / "rtl").glob("*.v"))
                sol_txt = "\n".join(p.read_text("utf-8") for p in sol_files)
                has_stale_aout = (code_dir / "a.out").exists()
                has_stale_sim = (code_dir / "sim_build").exists()
                has_stale_rundir = any((code_dir / "rundir").iterdir()) if (code_dir / "rundir").is_dir() else False

                cmd_joined = " ".join(argv)
                if "async_fifo_tb.sv" in cmd_joined:
                    # i2c_0007: exits rc=0 with TEST FAILED – 387 errors detected!
                    # Verify clean_v2 scrubbed a.out, sim_build, and rundir/solver_junk.tmp!
                    marker = f"stale={int(has_stale_aout or has_stale_sim or has_stale_rundir)}"
                    out = (
                        f"Compiling... ({marker})\nExecuting...\n"
                        "ERROR: /src/async_fifo_tb.sv:88: 1200 mismatch\n"
                        "*** TEST FAILED – 387 errors detected ***\n"
                    )
                    return subprocess.CompletedProcess(argv, 0, stdout=out, stderr="")

                is_probe = (code_dir / "rtl/probe.v").is_file()
                is_prac = (code_dir / "rtl/prac.v").is_file() or (code_dir / "rtl/dev.v").is_file()
                is_soomrv = (code_dir / "rtl/sol.v").is_file()
                if is_probe:
                    # dev/scores/s0001: 0 in /code/rundir, flips to 1 in /rundir on treatment!
                    ok = (wdir == "/rundir" and "treatment" in sol_txt)
                    return subprocess.CompletedProcess(argv, 0 if ok else 1, stdout="1 passed\n" if ok else "1 failed\n", stderr="")
                if is_prac:
                    return subprocess.CompletedProcess(argv, 0, stdout="1 passed\n", stderr="")
                if is_soomrv:
                    # SoomRV exam r0001: failed originally (0.0) in /code/rundir; treatment flips 0->1 in /rundir!
                    if wdir == "/code/rundir":
                        return subprocess.CompletedProcess(argv, 1, stdout="1 failed\n", stderr="")
                    ok = ("treatment" in sol_txt)
                    return subprocess.CompletedProcess(argv, 0 if ok else 1, stdout="1 passed\n" if ok else "1 failed\n", stderr="")

                return subprocess.CompletedProcess(argv, 0, stdout="1 passed\n", stderr="")

            summary = cra.run_audit_pipeline(
                exp_root=exp_root,
                state_root=state_root,
                cvdp_data_root=cvdp_root,
                audit_out=audit_out,
                jobs=4,
                subprocess_runner=fake_docker_run,
            )

            # 1) Verify 100% read-only preservation of exp_root, state_root, cvdp_root!
            self.assertEqual(snap_exp_before, _snapshot_tree(exp_root))
            self.assertEqual(snap_state_before, _snapshot_tree(state_root))
            self.assertEqual(snap_cvdp_before, _snapshot_tree(cvdp_root))
            self.assertFalse((audit_out / "tmp").exists(), "Temp dir must be cleaned up")

            # 2) Verify missing pair2/control/practice-eval-state handled gracefully
            self.assertIn("pair2/control/practice-eval-state", summary["missing_states"])

            # 3) Verify 100% repro_v1 fidelity (repro_v1 == original_score on every rescored item)
            ov_repro = summary["repro_v1_fidelity"]["by_state"]["overall"]
            self.assertEqual(ov_repro["matched"], ov_repro["rescored"])
            self.assertGreater(ov_repro["rescored"], 0)

            # 4) Verify individual mode outcomes in rescore_results.jsonl
            rescored = cra.load_rescore_results_jsonl(audit_out / "rescore_results.jsonl")
            t_flip = rescored["pair1/treatment|exam-state|run|r0001"]
            self.assertEqual(t_flip["original_score"], 0.0)
            self.assertEqual(t_flip["repro_v1_score"], 0.0)
            self.assertEqual(t_flip["official_v2_score"], 1.0)
            self.assertEqual(t_flip["clean_v2_score"], 1.0)
            self.assertEqual(t_flip["strict_functional_v2_score"], 1.0)

            i2c_res = rescored["pair1/treatment|exam-state|run|r0002"]
            self.assertEqual(i2c_res["original_score"], 1.0)
            self.assertEqual(i2c_res["clean_v2_score"], 1.0)
            self.assertEqual(i2c_res["strict_functional_v2_score"], 0.0)
            self.assertIn("TEST FAILED – 387 errors detected", i2c_res["mode_clean_v2"]["log_failure_banner"])
            self.assertIn("a.out", i2c_res["mode_clean_v2"]["cleaned_artifacts"])
            self.assertIn("sim_build", i2c_res["mode_clean_v2"]["cleaned_artifacts"])
            self.assertIn("rundir/solver_junk.tmp", i2c_res["mode_clean_v2"]["cleaned_artifacts"])
            self.assertIn("stale=0", i2c_res["mode_clean_v2"]["log_tail"])
            self.assertIn("stale=1", i2c_res["mode_official_v2"]["log_tail"])

            # 5) Verify dev/scores/s0001 probe was rescored and dev feedback change detected
            probe_res = rescored["pair1/treatment|dev-state|score|s0001"]
            self.assertEqual(probe_res["original_score"], 0.0)
            self.assertEqual(probe_res["clean_v2_score"], 1.0)
            self.assertTrue(summary["dev_feedback_impact_4_practice_tasks"]["any_dev_feedback_changed"])

            # 6) Verify resume skips all already-completed items (0 new Docker calls!)
            calls_before_resume = len(docker_calls)
            cra.run_audit_pipeline(
                exp_root=exp_root, state_root=state_root, cvdp_data_root=cvdp_root,
                audit_out=audit_out, jobs=2, subprocess_runner=fake_docker_run,
            )
            self.assertEqual(len(docker_calls), calls_before_resume)

            # 7) Verify chunk size limits (<= 12 KB, <= 220 lines) and unpack roundtrip + corruption check
            # Add incompressible payload to force multiple chunks and verify multi-chunk split!
            (audit_out / "rescore_results.jsonl").write_text(
                (audit_out / "rescore_results.jsonl").read_text("utf-8")
                + json.dumps({"item_id": "synthetic_blob", "blob": os.urandom(18000).hex()}) + "\n",
                encoding="utf-8",
            )
            cmeta = cra.pack_audit_chunks(audit_out, max_lines=220, max_kb=12.0)
            self.assertGreaterEqual(cmeta["num_chunks"], 2)
            for cf in cmeta["files"]:
                cp = Path(cf)
                self.assertLessEqual(cp.stat().st_size, 12 * 1024)
                self.assertLessEqual(len(cp.read_text("utf-8").splitlines()), 220)

            unpacked_dir = root / "unpacked"
            umeta = cra.unpack_audit_chunks([audit_out / "export_chunks"], unpacked_dir)
            self.assertEqual(umeta["chunks_verified"], cmeta["num_chunks"])
            for fn in ("audit_summary.json", "audit_report.md", "flipped_runs.json", "suspicious_7_logs.json", "rescore_results.jsonl"):
                self.assertEqual((unpacked_dir / fn).read_bytes(), (audit_out / fn).read_bytes())

            # Duplicate chunk index must be rejected
            dup_file = audit_out / "export_chunks/part_dup.txt"
            dup_file.write_bytes(Path(cmeta["files"][0]).read_bytes())
            with self.assertRaises(RuntimeError):
                cra.unpack_audit_chunks([audit_out / "export_chunks"], root / "unpacked_dup")
            dup_file.unlink()

            # Corrupt 1 byte in chunk 1 and verify SHA-256 rejection
            c1 = Path(cmeta["files"][0])
            lines = c1.read_text("utf-8").splitlines()
            lines[1] = ("A" if lines[1][0] != "A" else "B") + lines[1][1:]
            c1.write_text("\n".join(lines) + "\n", encoding="utf-8")
            with self.assertRaises(RuntimeError):
                cra.unpack_audit_chunks([audit_out / "export_chunks"], root / "unpacked_bad")

    def test_check_area_filtering_symlinks_obj_dir_and_server_already_v2(self):
        # 1) Real archived hb_cvdp_s2 bundle has check/c0001 r0001 events in practice-eval-state:
        #    verify 0 duplicate item_ids and exact 20 practice-eval-state candidates (5 arms * 4 tasks)!
        arch_s2 = REPO_ROOT / "docs/experiment_archive/server_analysis_bundle/hb_cvdp_s2"
        if (arch_s2 / "TRANSFER_PREFLIGHT.json").is_file():
            inv = cra.inspect_stage2_workspace(arch_s2, None, None)
            ids = [it["item_id"] for it in inv["items"]]
            self.assertEqual(len(ids), len(set(ids)))
            cands = cra.select_rescore_candidates(inv)
            prac_cands = [c for c in cands if c["state"] == "practice-eval-state"]
            self.assertEqual(len(prac_cands), 20)

        # 2) clean_solver_leftovers removes obj_dir + unlinks symlinked artifact dirs without touching target
        with tempfile.TemporaryDirectory() as td_str:
            root = Path(td_str)
            outside = root / "outside_protected"
            outside.mkdir()
            secret = outside / "keep.txt"
            secret.write_text("do_not_delete\n", encoding="utf-8")
            os.chmod(secret, 0o444)

            pub = root / "public_code"
            (pub / "rundir").mkdir(parents=True)
            (pub / "rundir/pub_seed.tcl").write_text("# seed\n", encoding="utf-8")
            work = root / "work_code"
            (work / "rundir").mkdir(parents=True)
            (work / "rundir/pub_seed.tcl").write_text("# seed\n", encoding="utf-8")
            (work / "rundir/solver_clutter.log").write_text("junk\n", encoding="utf-8")
            (work / "obj_dir").mkdir()
            (work / "obj_dir/Vtop.mk").write_text("mk\n", encoding="utf-8")
            (work / "sim_build").symlink_to(outside)

            cleaned = cra.clean_solver_leftovers(work, pub)
            self.assertIn("obj_dir", cleaned)
            self.assertIn("sim_build", cleaned)
            self.assertIn("rundir/solver_clutter.log", cleaned)
            self.assertTrue((work / "rundir/pub_seed.tcl").is_file())
            self.assertTrue(secret.is_file(), "Symlink target outside work_code must stay untouched")
            self.assertEqual(secret.stat().st_mode & 0o777, 0o444)

            # _cleanup_temp_dir must never chmod a symlink target
            tmp_d = root / "tmp_clean"
            tmp_d.mkdir()
            (tmp_d / "sym_secret").symlink_to(secret)
            cra._cleanup_temp_dir(tmp_d, "nvidia/cvdp-sim:v1.0.0")
            self.assertFalse(tmp_d.exists())
            self.assertEqual(secret.stat().st_mode & 0o777, 0o444)

            # 3) server_already_v2=True reconstructs /code/rundir for mode_repro_v1
            _, _, v2_plans = cra.load_heavy_split_and_v2_plans(REPO_ROOT)
            tid = "cvdp_agentic_heavy_SoomRV_0002"
            troot = root / "tasks" / tid
            (troot / "verifier/src").mkdir(parents=True)
            (troot / "public/code").mkdir(parents=True)
            sub_c = root / "sub/submission/code"
            sub_c.mkdir(parents=True)
            (sub_c / "top.v").write_text("module top; endmodule\n", encoding="utf-8")
            seen_wdirs: list[str] = []

            def rec_runner(argv, **kwargs):
                seen_wdirs.append(argv[argv.index("-w") + 1])
                return subprocess.CompletedProcess(argv, 0, stdout="1 passed\n", stderr="")

            item = {
                "item_id": "pair1/control|exam-state|run|r0001",
                "cell": "pair1/control", "pair": "pair1", "arm": "control",
                "state": "exam-state", "kind": "run", "id": "r0001", "task": tid,
                "repeat": 1, "attempt": 1, "verdict": "valid", "original_score": 1.0,
                "record_dir_exists": True, "submission_dir": str(sub_c), "missing_submission": False,
                "site": {"sim_image": "img", "verify_cpus": "2", "verify_memory": "6g", "score_seconds": 60},
            }
            cra.rescore_one_item(
                item, tasks_root_ro=root / "tasks",
                server_plans={tid: {"services": v2_plans[tid]}},
                v2_plans=v2_plans, tmp_parent=root / "tmp_p",
                server_already_v2=True, subprocess_runner=rec_runner,
            )
            self.assertEqual(seen_wdirs, ["/code/rundir", "/rundir", "/rundir"])


if __name__ == "__main__":
    unittest.main()
