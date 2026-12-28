"""Offline stdlib unittest suite for adapters/harbor (no Docker daemon required)."""
from __future__ import annotations

import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

ADAPTER_DIR = Path(__file__).resolve().parent
FIXTURE_DIR = ADAPTER_DIR / "testdata" / "hello-container"
if str(ADAPTER_DIR) not in sys.path:
    sys.path.insert(0, str(ADAPTER_DIR))

import harbor_spec  # noqa: E402
from harbor_spec import HarborRefusalError  # noqa: E402


def _copy_fixture(dst: Path) -> Path:
    task_dst = dst / "hello-container"
    shutil.copytree(FIXTURE_DIR, task_dst, symlinks=False)
    return task_dst


def _refresh_lock(task_dir: Path) -> None:
    df = task_dir / "environment" / "Dockerfile"
    sha = hashlib.sha256(df.read_bytes()).hexdigest()
    lock = {
        "schema": 1,
        "images": {
            task_dir.name: {
                "docker_image": "local/harbor-hello-container:1.0",
                "image_id": "sha256:" + ("a1b2c3d4" * 8),
                "platform": "linux/amd64",
                "dockerfile_sha256": sha,
            }
        },
    }
    (task_dir / "images.lock.json").write_text(json.dumps(lock, indent=2) + "\n", encoding="utf-8")


class TestHarborSpecAndRefusals(unittest.TestCase):
    def test_valid_hello_container_fixture_parses(self) -> None:
        locks = harbor_spec.load_image_locks(FIXTURE_DIR)
        resolved = harbor_spec.parse_and_validate_task(FIXTURE_DIR, locks)
        self.assertEqual(resolved.task_id, "hello-container")
        self.assertEqual(resolved.workdir, "/app")
        self.assertEqual(resolved.user, "1000:1000")
        self.assertEqual(resolved.docker_image, "local/harbor-hello-container:1.0")
        self.assertTrue(resolved.image_id.startswith("sha256:"))
        self.assertEqual(resolved.artifacts, ["app.py"])
        self.assertEqual(resolved.verifier_argv, ["/bin/sh", "/tests/test.sh"])
        self.assertEqual(resolved.env, {"APP_ENV": "offline-test"})

    def test_refuse_live_internet_and_allowed_hosts(self) -> None:
        cases = [
            ("env_internet", ('[verifier]\n', '[agent]\nallow_internet = true\n[verifier]\n'), "HARBOR_REFUSED_INTERNET"),
            ("allowed_hosts", ('[verifier]\n', '[verifier]\nallowed_hosts = ["pypi.org"]\n'), "HARBOR_REFUSED_INTERNET"),
            ("mcp_servers", ('[verifier]\n', '[agent]\nmcp_servers = ["https://mcp.example"]\n[verifier]\n'), "HARBOR_REFUSED_INTERNET"),
            ("bridge_net", ('network_mode = "none"', 'network_mode = "bridge"'), "HARBOR_REFUSED_INTERNET"),
        ]
        for label, (old_s, new_s), want_code in cases:
            with self.subTest(label=label), tempfile.TemporaryDirectory() as td:
                tdir = _copy_fixture(Path(td))
                toml_file = tdir / "task.toml"
                txt = toml_file.read_text(encoding="utf-8")
                self.assertIn(old_s, txt)
                toml_file.write_text(txt.replace(old_s, new_s, 1), encoding="utf-8")
                with self.assertRaises(HarborRefusalError) as ctx:
                    harbor_spec.parse_and_validate_task(tdir)
                self.assertEqual(ctx.exception.code, want_code)

    def test_refuse_compose_services_and_privileged(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tdir = _copy_fixture(Path(td))
            (tdir / "environment" / "docker-compose.yaml").write_text("services:\n  db:\n    image: redis\n", encoding="utf-8")
            with self.assertRaises(HarborRefusalError) as ctx:
                harbor_spec.parse_and_validate_task(tdir)
            self.assertEqual(ctx.exception.code, "HARBOR_REFUSED_COMPOSE")

        for snippet, want_code in [
            ('\n[environment]\nservices = ["postgres"]\n', "HARBOR_REFUSED_COMPOSE"),
            ('\n[environment]\nprivileged = true\n', "HARBOR_REFUSED_PRIVILEGED"),
            ('\n[verifier.environment]\ndocker_socket = true\n', "HARBOR_REFUSED_PRIVILEGED"),
        ]:
            with tempfile.TemporaryDirectory() as td:
                tdir = _copy_fixture(Path(td))
                raw = (tdir / "task.toml").read_text(encoding="utf-8")
                if "[environment]" in snippet:
                    raw = raw.replace('[environment]\n', snippet + '')
                else:
                    raw += snippet
                (tdir / "task.toml").write_text(raw, encoding="utf-8")
                with self.assertRaises(HarborRefusalError) as ctx:
                    harbor_spec.parse_and_validate_task(tdir)
                self.assertEqual(ctx.exception.code, want_code)

    def test_refuse_non_replayable_and_unlocked_images(self) -> None:
        for snippet in [
            '\n[[steps]]\ninstruction = "step 2"\n',
            '\nreplayable = false\n',
            '\nlive_judge = "https://judge.example"\n',
        ]:
            with tempfile.TemporaryDirectory() as td:
                tdir = _copy_fixture(Path(td))
                (tdir / "task.toml").write_text(snippet + (tdir / "task.toml").read_text(encoding="utf-8"), encoding="utf-8")
                with self.assertRaises(HarborRefusalError) as ctx:
                    harbor_spec.parse_and_validate_task(tdir)
                self.assertEqual(ctx.exception.code, "HARBOR_REFUSED_NON_REPLAYABLE")

        with tempfile.TemporaryDirectory() as td:
            tdir = _copy_fixture(Path(td))
            os.symlink("app.py", tdir / "environment" / "link.py")
            with self.assertRaises(HarborRefusalError) as ctx:
                harbor_spec.parse_and_validate_task(tdir)
            self.assertEqual(ctx.exception.code, "HARBOR_REFUSED_NON_REPLAYABLE")

        with tempfile.TemporaryDirectory() as td:
            tdir = _copy_fixture(Path(td))
            (tdir / "images.lock.json").unlink()
            with self.assertRaises(HarborRefusalError) as ctx:
                harbor_spec.parse_and_validate_task(tdir, {})
            self.assertEqual(ctx.exception.code, "HARBOR_REFUSED_IMAGE_UNLOCKED")

        with tempfile.TemporaryDirectory() as td:
            tdir = _copy_fixture(Path(td))
            (tdir / "environment" / "Dockerfile").write_text("FROM alpine:3.20\n", encoding="utf-8")
            with self.assertRaises(HarborRefusalError) as ctx:
                harbor_spec.parse_and_validate_task(tdir)
            self.assertEqual(ctx.exception.code, "HARBOR_REFUSED_IMAGE_UNLOCKED")


class TestRewardMappingAndJSONProtocol(unittest.TestCase):
    def test_reward_mapping_valid_missing_out_of_bounds_and_conflict(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            logs = Path(td) / "logs"
            logs.mkdir()
            with self.assertRaises(RuntimeError) as ctx:
                harbor_spec.parse_verifier_reward(logs)
            self.assertIn("HARBOR_REWARD_MISSING", str(ctx.exception))

            (logs / "reward.txt").write_text("0.75\n", encoding="utf-8")
            reward, metrics = harbor_spec.parse_verifier_reward(logs)
            self.assertEqual(reward, 0.75)
            self.assertEqual(metrics, {})

            (logs / "reward.json").write_text('{"reward": 0.75, "passed": 3, "total": 4}\n', encoding="utf-8")
            reward, metrics = harbor_spec.parse_verifier_reward(logs)
            self.assertEqual(reward, 0.75)
            self.assertEqual(metrics, {"passed": 3, "total": 4})

            (logs / "reward.txt").write_text("0.25\n", encoding="utf-8")
            with self.assertRaises(RuntimeError) as ctx:
                harbor_spec.parse_verifier_reward(logs)
            self.assertIn("HARBOR_REWARD_CONFLICT", str(ctx.exception))

            (logs / "reward.json").unlink()
            for bad in ("1.25", "-0.1", "NaN", "Infinity", "not-a-number"):
                (logs / "reward.txt").write_text(bad + "\n", encoding="utf-8")
                with self.assertRaises(RuntimeError) as ctx:
                    harbor_spec.parse_verifier_reward(logs)
                self.assertIn("HARBOR_REWARD_INVALID", str(ctx.exception))

    def test_strict_json_rejects_duplicate_keys_and_non_finite(self) -> None:
        with self.assertRaises(ValueError):
            harbor_spec.strict_json_loads('{"schema": 1, "schema": 2}')
        with self.assertRaises(ValueError):
            harbor_spec.strict_json_loads('{"schema": 1, "score": NaN}')
        with self.assertRaises(ValueError):
            harbor_spec.strict_json_loads('{"schema": 1, "score": Infinity}')


class TestHarborSubprocessProtocolEndToEnd(unittest.TestCase):
    def _write_fake_docker(self, bin_dir: Path, record_file: Path) -> None:
        fake_docker = bin_dir / "docker"
        script = f"""#!/usr/bin/env python3
import json, os, subprocess, sys
args = sys.argv[1:]
if args[:2] == ["image", "inspect"]:
    raise SystemExit(1)
assert args[:2] == ["run", "--rm"], args
assert "--pull=never" in args, args
net_idx = args.index("--network")
assert args[net_idx + 1] == "none", args
w_idx = args.index("--workdir")
workdir = args[w_idx + 1]
u_idx = args.index("--user")
user = args[u_idx + 1]
mounts = {{}}
for i, token in enumerate(args):
    if token == "--mount":
        parts = args[i + 1].split(",")
        kv = dict(p.split("=", 1) for p in parts if "=" in p)
        mounts[kv["dst"]] = {{"src": kv["src"], "ro": "readonly" in parts}}
ws_stat = os.stat(mounts[workdir]["src"]).st_mode & 0o777
logs_stat = os.stat(mounts["/logs/verifier"]["src"]).st_mode & 0o777
parent_stat = os.stat(os.path.dirname(mounts[workdir]["src"])).st_mode & 0o777
with open({str(record_file)!r}, "w", encoding="utf-8") as fh:
    json.dump({{"workdir": workdir, "user": user, "mounts": mounts, "args": args, "modes": {{"parent": parent_stat, "ws": ws_stat, "logs": logs_stat}}}}, fh)
env = dict(os.environ)
env["HARBOR_WORKDIR"] = mounts[workdir]["src"]
env["HARBOR_VERIFIER_LOGS"] = mounts["/logs/verifier"]["src"]
test_py = os.path.join(mounts["/tests"]["src"], "test_outputs.py")
proc = subprocess.run([sys.executable, "-B", test_py], env=env)
raise SystemExit(proc.returncode)
"""
        fake_docker.write_text(script, encoding="utf-8")
        fake_docker.chmod(0o755)

    def test_prepare_score_and_official_oracle_roundtrip_without_docker_daemon(self) -> None:
        with tempfile.TemporaryDirectory() as td_raw:
            td = Path(td_raw)
            dest_data = td / "prepared_data"
            dest_data.mkdir()

            fake_bin = td / "fake_bin"
            fake_bin.mkdir()
            rec_file = td / "docker_call.json"
            self._write_fake_docker(fake_bin, rec_file)
            env = dict(os.environ, PATH=f"{fake_bin}:{os.environ.get('PATH', '')}")

            prep = subprocess.run(
                [sys.executable, "-B", str(ADAPTER_DIR / "prepare")],
                input=json.dumps({"schema": 1, "op": "prepare", "source": str(FIXTURE_DIR), "dest": str(dest_data)}),
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(prep.returncode, 0, prep.stderr)
            prep_out = harbor_spec.strict_json_loads(prep.stdout)
            self.assertEqual(prep_out, {"schema": 1, "catalog": "catalog.json"})

            cat = harbor_spec.strict_json_loads((dest_data / "catalog.json").read_text(encoding="utf-8"))
            self.assertEqual(len(cat["tasks"]), 1)
            task_entry = cat["tasks"][0]
            self.assertEqual(task_entry["id"], "hello-container")
            self.assertEqual(
                task_entry.get("checks"),
                {
                    "reference": "checks/hello-container/reference",
                    "wrong": "checks/hello-container/wrong",
                },
            )

            ws_buggy = dest_data / "tasks" / "hello-container" / "workspace"
            ws_ref = dest_data / "checks" / "hello-container" / "reference"
            ws_wrong = dest_data / "checks" / "hello-container" / "wrong"
            priv = dest_data / "private" / "hello-container"
            self.assertTrue((ws_ref / "app.py").is_file())
            self.assertTrue((ws_wrong / "app.py").is_file())

            # 1) Prepared checks/wrong sample scores identically (< 1.0) on BOTH score and official
            wrong_scores = []
            for op, prog in [("score", "score"), ("oracle", "official")]:
                out_w = td / f"out_wrong_{op}"
                out_w.mkdir()
                proc_w = subprocess.run(
                    [sys.executable, "-B", str(ADAPTER_DIR / prog)],
                    input=json.dumps({
                        "schema": 1,
                        "op": op,
                        "task_id": "hello-container",
                        "base": str(ws_buggy),
                        "submission": str(ws_wrong),
                        "private": str(priv),
                        "output": str(out_w),
                    }),
                    env=env,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(proc_w.returncode, 0, proc_w.stderr)
                w_resp = harbor_spec.strict_json_loads(proc_w.stdout)
                self.assertEqual(w_resp["status"], "scored")
                self.assertLess(w_resp["score"], 1.0)
                self.assertEqual(w_resp["failure_class"], "verifier_below_pass")
                wrong_scores.append(w_resp["score"])
            self.assertEqual(wrong_scores, [0.5, 0.5])

            docker_cap = json.loads(rec_file.read_text(encoding="utf-8"))
            self.assertEqual(docker_cap["workdir"], "/app")
            self.assertEqual(docker_cap["user"], "1000:1000")
            self.assertTrue(docker_cap["mounts"]["/tests"]["ro"])
            self.assertEqual(docker_cap["modes"]["parent"], 0o755)
            self.assertEqual(docker_cap["modes"]["ws"], 0o777)
            self.assertEqual(docker_cap["modes"]["logs"], 0o777)

            # 2) Prepared checks/reference sample scores 1.0 identically on BOTH score and official
            for op, prog in [("score", "score"), ("oracle", "official")]:
                op_out = td / f"out_ref_{op}"
                op_out.mkdir()
                proc = subprocess.run(
                    [sys.executable, "-B", str(ADAPTER_DIR / prog)],
                    input=json.dumps({
                        "schema": 1,
                        "op": op,
                        "task_id": "hello-container",
                        "base": str(ws_buggy),
                        "submission": str(ws_ref),
                        "private": str(priv),
                        "output": str(op_out),
                    }),
                    env=env,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(proc.returncode, 0, proc.stderr)
                resp = harbor_spec.strict_json_loads(proc.stdout)
                self.assertEqual(resp["score"], 1.0)
                self.assertNotIn("failure_class", resp)
                self.assertEqual(resp["execution"]["cwd"], "/app")
                for ev in resp["evidence"]:
                    self.assertTrue((op_out / ev).is_file())

    def test_prepare_subprocess_emits_structured_json_error_on_refusal(self) -> None:
        with tempfile.TemporaryDirectory() as td_raw:
            td = Path(td_raw)
            tdir = _copy_fixture(td)
            _refresh_lock(tdir)
            (tdir / "task.toml").write_text(
                (tdir / "task.toml").read_text(encoding="utf-8") + "\n[agent]\nallow_internet = true\n",
                encoding="utf-8",
            )
            dest = td / "out"
            dest.mkdir()
            proc = subprocess.run(
                [sys.executable, "-B", str(ADAPTER_DIR / "prepare")],
                input=json.dumps({"schema": 1, "op": "prepare", "source": str(tdir), "dest": str(dest)}),
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc.returncode, 0)
            err_doc = harbor_spec.strict_json_loads(proc.stderr.strip())
            self.assertEqual(err_doc["error"]["code"], "HARBOR_REFUSED_INTERNET")


if __name__ == "__main__":
    unittest.main()
