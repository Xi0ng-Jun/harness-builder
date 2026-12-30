"""Offline stdlib unittest suite for adapters/harbor (no Docker daemon required).

Covers:
1. Static provenance & permission invariants (`source = "adapted"`, `official` AST isolation, zero 0755/0777/0666).
2. Capability refusal gates, strict JSON parsing, and Harbor reward file validation.
3. Fail-closed `HARBOR_OFFICIAL_UNAVAILABLE` when `harbor==0.24.0` is absent or wrong version.
4. All 4 real upstream Apache-2.0 Harbor tasks (`hello-workdir`, `hello-user`,
   `environment-env-single`, `secure-python-worker`) end-to-end through `prepare`,
   `score`, and genuine `harbor==0.24.0` `official` oracle, with mid-grading `0700`/`0600`
   (`mode & 0o077 == 0`) scratch assertions via `testdata/fake_docker.py`.
5. Deliberate `workdir`, `entrypoint`, and `env` mutation detection between `score` and `official`.
"""
from __future__ import annotations

import sys

sys.dont_write_bytecode = True

import ast
import hashlib
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import stat
import subprocess
import tarfile
import tempfile
import tomllib
import unittest
from unittest.mock import patch

ADAPTER_DIR = Path(__file__).resolve().parent
TESTDATA_DIR = ADAPTER_DIR / "testdata"
UPSTREAM_DIR = TESTDATA_DIR / "upstream"
SYNTHETIC_FIXTURE_DIR = TESTDATA_DIR / "hello-container"
FAKE_DOCKER_PY = TESTDATA_DIR / "fake_docker.py"
def _find_harbor024_python() -> str | None:
    """Resolve an explicit or discoverable harbor==0.24.0 interpreter.

    Ordinary tests never assume a private /tmp virtualenv. They use an explicit
    HB_HARBOR_PYTHON / HARBOR_PYTHON when set, otherwise probe the current and
    PATH interpreters; harbor-dependent tests skip when none provides 0.24.0.
    """
    explicit = os.environ.get("HB_HARBOR_PYTHON") or os.environ.get("HARBOR_PYTHON")
    candidates: list[str] = []
    if explicit:
        candidates.append(explicit)
    else:
        candidates.extend([sys.executable, shutil.which("python3") or "python3"])
    for cand in candidates:
        if not cand or not Path(cand).is_file():
            continue
        proc = subprocess.run(
            [cand, "-c", "import harbor; print(harbor.__version__)"],
            capture_output=True,
            text=True,
            check=False,
        )
        if proc.returncode == 0 and proc.stdout.strip() == "0.24.0":
            return cand
    return None


HARBOR024_PYTHON = _find_harbor024_python()

if str(ADAPTER_DIR) not in sys.path:
    sys.path.insert(0, str(ADAPTER_DIR))

import harbor_spec  # noqa: E402
import verifier_policy as policy  # noqa: E402
from docker_upload import upload_private  # noqa: E402
from harbor_spec import HarborRefusalError  # noqa: E402


def _copy_synthetic_fixture(dst: Path) -> Path:
    task_dst = dst / "hello-container"
    shutil.copytree(SYNTHETIC_FIXTURE_DIR, task_dst, symlinks=False)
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


def _install_fake_docker_bin(bin_dir: Path) -> None:
    bin_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    wrapper = bin_dir / "docker"
    wrapper.write_text(
        f"#!/bin/sh\nexec {sys.executable} -B {str(FAKE_DOCKER_PY)!r} \"$@\"\n",
        encoding="utf-8",
    )
    wrapper.chmod(0o700)


def _normalize_execution(exec_doc: dict[str, object]) -> dict[str, object]:
    norm = json.loads(json.dumps(exec_doc))
    for svc in norm.get("services", []):
        cname = str(svc.get("container", ""))
        if cname.startswith("hb-harbor-"):
            svc["container"] = "hb-harbor-<random>"
    return norm


def _compare_score_vs_oracle(score_resp: dict[str, object], oracle_resp: dict[str, object]) -> list[str]:
    diffs: list[str] = []
    if abs(float(score_resp["score"]) - float(oracle_resp["score"])) > 1e-6:  # type: ignore[arg-type]
        diffs.append(f"score: {score_resp['score']} != {oracle_resp['score']}")
    if score_resp.get("failure_class") != oracle_resp.get("failure_class"):
        diffs.append(f"failure_class: {score_resp.get('failure_class')} != {oracle_resp.get('failure_class')}")
    se = _normalize_execution(score_resp["execution"])  # type: ignore[arg-type]
    oe = _normalize_execution(oracle_resp["execution"])  # type: ignore[arg-type]
    for field in ("cwd", "entrypoint", "env", "mounts", "image_id", "services"):
        if se.get(field) != oe.get(field):
            diffs.append(f"execution.{field}: {se.get(field)!r} != {oe.get(field)!r}")
    return diffs


class TestPrivateUpload(unittest.TestCase):
    def test_transport_normalizes_only_archive_and_preserves_workdir(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            source = root / "stage"
            source.mkdir(mode=0o700)
            script = source / "test.sh"
            script.write_bytes(b"exit 0\n")
            script.chmod(0o600)
            original = script.stat()
            uploads = []

            def capture(cmd, *, stdin, **kwargs):
                self.assertEqual(cmd, ["docker", "cp", "-a", "-", "cid:/"])
                self.assertEqual(os.fstat(stdin.fileno()).st_mode & 0o077, 0)
                with tarfile.open(fileobj=stdin) as archive:
                    uploads.append(archive.getnames())
                    for entry in archive:
                        self.assertEqual((entry.uid, entry.gid, entry.uname, entry.gname), (0, 0, "", ""))
                        self.assertEqual(entry.mode, 0o700 if entry.isdir() else 0o600)
                        if entry.isfile():
                            self.assertEqual(archive.extractfile(entry).read(), b"exit 0\n")
                return subprocess.CompletedProcess(cmd, 0)

            with patch("docker_upload.subprocess.run", side_effect=capture):
                upload_private("docker", "cid", source, "/tests")
                upload_private("docker", "cid", source, "/", contents_only=True)
                upload_private("docker", "cid", source, "/work", contents_only=True)
                upload_private("docker", "cid", script, "/app/renamed.sh")
            self.assertEqual(uploads, [["tests", "tests/test.sh"], ["test.sh"], ["work/test.sh"], ["app/renamed.sh"]])
            after = script.stat()
            self.assertEqual((after.st_uid, after.st_gid, after.st_mode), (original.st_uid, original.st_gid, original.st_mode))

    def test_invalid_upload_rejected_before_copy(self):
        with tempfile.TemporaryDirectory() as tmp, patch("docker_upload.subprocess.run") as run:
            source = Path(tmp) / "stage"
            source.mkdir(mode=0o700)
            for target in ("/", "relative", "/app/../other", "//host"):
                with self.assertRaises(ValueError):
                    upload_private("docker", "cid", source, target)
            (source / "link").symlink_to("missing")
            with self.assertRaises(ValueError):
                upload_private("docker", "cid", source, "/tests")
            run.assert_not_called()


class TestWorkerPolicy(unittest.TestCase):
    def test_worker_requires_separate_approved_image_and_exact_inputs(self):
        worker = UPSTREAM_DIR / "secure-python-worker"
        image = "sha256:" + "1" * 64
        with tempfile.TemporaryDirectory() as tmp, patch.object(policy, "APPROVAL", Path(tmp) / "approval"):
            def enabled():
                return policy.worker_profile(worker / "task.toml", separate=True, image=image)

            with self.assertRaisesRegex(RuntimeError, "APPROVAL_REQUIRED"):
                enabled()
            policy.APPROVAL.write_text("sha256:" + "2" * 64)
            with self.assertRaisesRegex(RuntimeError, "APPROVAL_REQUIRED"):
                enabled()
            policy.APPROVAL.write_text(image)
            self.assertTrue(enabled())
            with self.assertRaisesRegex(RuntimeError, "APPROVAL_REQUIRED"):
                policy.worker_profile(worker / "task.toml", separate=False, image=image)
            other = UPSTREAM_DIR / "hello-user/task.toml"
            with self.assertRaisesRegex(RuntimeError, "task definition"):
                policy.worker_profile(other, separate=True, image=image)
            self.assertFalse(policy.worker_profile(other, separate=False, image="sha256:" + "2" * 64))
            staged = Path(tmp) / "tests"
            shutil.copytree(worker / "tests", staged, ignore=shutil.ignore_patterns("Dockerfile"))
            with self.assertRaisesRegex(RuntimeError, "unexpected artifact"):
                policy.worker_options(staged, [(worker / "task.toml", "/tests/test.sh")])
            (staged / "check.py").write_text("changed")
            with self.assertRaisesRegex(RuntimeError, "unapproved verifier"):
                policy.worker_options(staged, [])

    def test_inspect_rejects_capability_or_isolation_drift(self):
        host = dict(NetworkMode="none", Privileged=False, CapDrop=["ALL"], SecurityOpt=["no-new-privileges"],
                    CapAdd=["CAP_CHOWN", "CAP_SETUID", "CAP_SETGID", "CAP_DAC_OVERRIDE"])
        doc = dict(Id="cid", Image="img", State=dict(Status="created"), Config=dict(User="", Entrypoint=None), Mounts=[])
        with patch("verifier_policy.subprocess.run") as run:
            def verify(**overrides):
                run.return_value.stdout = json.dumps([dict(doc, HostConfig=dict(host, **overrides))])
                policy.verify_worker_container("docker", "cid", "img")

            verify()
            for drift in (dict(CapAdd=[]), dict(CapAdd=host["CapAdd"] + ["SYS_ADMIN"]), dict(Privileged=True),
                          dict(NetworkMode="bridge"), dict(CapDrop=[]), dict(SecurityOpt=[])):
                with self.assertRaisesRegex(RuntimeError, "WORKER_POLICY"):
                    verify(**drift)


class TestHarborStaticProvenanceAndPermissions(unittest.TestCase):
    def test_adapter_toml_declares_adapted_source(self) -> None:
        doc = tomllib.loads((ADAPTER_DIR / "adapter.toml").read_text(encoding="utf-8"))
        self.assertEqual(doc.get("source"), "adapted", "adapters/harbor must declare source = 'adapted', never 'official'")

    def test_official_oracle_isolation_from_harbor_spec_and_resolved_task(self) -> None:
        src = (ADAPTER_DIR / "official").read_text(encoding="utf-8")
        tree = ast.parse(src, filename="official")
        imported_modules: set[str] = set()
        for node in ast.walk(tree):
            if isinstance(node, ast.Import):
                for alias in node.names:
                    imported_modules.add(alias.name.split(".")[0])
            elif isinstance(node, ast.ImportFrom) and node.module:
                imported_modules.add(node.module.split(".")[0])
        self.assertNotIn("harbor_spec", imported_modules)
        self.assertNotIn("harbor_spec", src)
        self.assertNotIn("resolved_task.json", src)
        self.assertIn("harbor", imported_modules)
        self.assertIn("0.24.0", src)
        self.assertIn("HARBOR_OFFICIAL_UNAVAILABLE", src)

    def test_zero_group_or_world_chmod_literals_in_adapter_runners(self) -> None:
        forbidden_octal = {0o755, 0o777, 0o666, 0o644}
        bad_text_re = re.compile(r"\b0o?(?:755|777|666|644)\b")
        for rel in ("prepare", "score", "official", "harbor_spec.py", "docker_upload.py"):
            path = ADAPTER_DIR / rel
            src = path.read_text(encoding="utf-8")
            self.assertIsNone(
                bad_text_re.search(src),
                f"{rel} contains forbidden group/world permission literal: {bad_text_re.search(src)}",
            )
            tree = ast.parse(src, filename=rel)
            for node in ast.walk(tree):
                if isinstance(node, ast.Call):
                    fn_name = ""
                    if isinstance(node.func, ast.Attribute):
                        fn_name = node.func.attr
                    elif isinstance(node.func, ast.Name):
                        fn_name = node.func.id
                    if fn_name in ("chmod", "mkdir", "makedirs"):
                        for arg in [*node.args, *(kw.value for kw in node.keywords)]:
                            if isinstance(arg, ast.Constant) and isinstance(arg.value, int):
                                self.assertNotIn(arg.value, forbidden_octal, f"{rel} uses forbidden mode {oct(arg.value)}")

    def test_upstream_fixtures_present_with_provenance_and_synthetic_demoted(self) -> None:
        self.assertTrue((UPSTREAM_DIR / "UPSTREAM.md").is_file())
        self.assertTrue((UPSTREAM_DIR / "images.lock.json").is_file())
        expected_files = [
            "hello-workdir/task.toml",
            "hello-workdir/environment/Dockerfile",
            "hello-workdir/solution/solve.sh",
            "hello-workdir/tests/test.sh",
            "hello-user/task.toml",
            "hello-user/environment/Dockerfile",
            "hello-user/solution/solve.sh",
            "hello-user/tests/test.sh",
            "environment-env-single/task.toml",
            "environment-env-single/environment/Dockerfile",
            "environment-env-single/environment/entrypoint.sh",
            "environment-env-single/tests/test.sh",
            "secure-python-worker/task.toml",
            "secure-python-worker/environment/Dockerfile",
            "secure-python-worker/environment/solution.py",
            "secure-python-worker/solution/solve.sh",
            "secure-python-worker/tests/Dockerfile",
            "secure-python-worker/tests/check.py",
            "secure-python-worker/tests/test.sh",
        ]
        for rel in expected_files:
            self.assertTrue((UPSTREAM_DIR / rel).is_file(), f"missing upstream task file {rel}")
        self.assertTrue((SYNTHETIC_FIXTURE_DIR / "SYNTHETIC_NON_ACCEPTANCE.md").is_file())
        synth_toml = tomllib.loads((SYNTHETIC_FIXTURE_DIR / "task.toml").read_text(encoding="utf-8"))
        self.assertIs(synth_toml["metadata"].get("acceptance"), False)


class TestOfficialHarborOracleFailClosed(unittest.TestCase):
    def test_official_fails_closed_when_harbor_024_missing_or_wrong_version(self) -> None:
        with tempfile.TemporaryDirectory() as td_raw:
            td = Path(td_raw)
            os.chmod(td, 0o700)
            req_payload = json.dumps({
                "schema": 1,
                "op": "oracle",
                "task_id": "hello-workdir",
                "base": str(td),
                "submission": str(td),
                "private": str(td),
                "output": str(td / "out"),
            })

            # Case A: interpreter lacking `harbor` package
            no_harbor_py = td / "no_harbor_py.sh"
            no_harbor_py.write_text(f"#!/bin/sh\nexec {sys.executable} -B -S \"$@\"\n", encoding="utf-8")
            no_harbor_py.chmod(0o700)
            env_missing = dict(os.environ, HARBOR_PYTHON=str(no_harbor_py), HB_GRADER_SCRATCH=str(td / "scratch_a"))
            env_missing.pop("HB_HARBOR_PYTHON", None)
            env_missing.pop("_HB_HARBOR_REEXEC", None)
            proc_missing = subprocess.run(
                [sys.executable, "-B", str(ADAPTER_DIR / "official")],
                input=req_payload,
                env=env_missing,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc_missing.returncode, 0)
            err_missing = harbor_spec.strict_json_loads(proc_missing.stderr.strip())
            self.assertEqual(err_missing["error"]["code"], "HARBOR_OFFICIAL_UNAVAILABLE")

            # Case B: wrong harbor.__version__ (e.g. 0.23.0)
            fake_pkg = td / "fake_site" / "harbor"
            fake_pkg.mkdir(mode=0o700, parents=True)
            (fake_pkg / "__init__.py").write_text('__version__ = "0.23.0"\n', encoding="utf-8")
            wrong_ver_py = td / "wrong_ver_py.sh"
            wrong_ver_py.write_text(
                f"#!/bin/sh\nPYTHONPATH={str(td / 'fake_site')!r} exec {sys.executable} -B \"$@\"\n",
                encoding="utf-8",
            )
            wrong_ver_py.chmod(0o700)
            env_wrong = dict(os.environ, HARBOR_PYTHON=str(wrong_ver_py), HB_GRADER_SCRATCH=str(td / "scratch_b"))
            env_wrong.pop("HB_HARBOR_PYTHON", None)
            env_wrong.pop("_HB_HARBOR_REEXEC", None)
            proc_wrong = subprocess.run(
                [sys.executable, "-B", str(ADAPTER_DIR / "official")],
                input=req_payload,
                env=env_wrong,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc_wrong.returncode, 0)
            err_wrong = harbor_spec.strict_json_loads(proc_wrong.stderr.strip())
            self.assertEqual(err_wrong["error"]["code"], "HARBOR_OFFICIAL_UNAVAILABLE")


class TestUpstreamTasksConformanceAnd0700Isolation(unittest.TestCase):
    adapter = ADAPTER_DIR

    def test_prepare_nonroot_creates_private_logs_and_runs_as_agent(self) -> None:
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            _install_fake_docker_bin(root / "bin")
            dest = root / "data"
            dest.mkdir(mode=0o700)
            env = dict(os.environ, PATH=f"{root / 'bin'}:{os.environ['PATH']}",
                       FAKE_DOCKER_STATE_DIR=str(root / "docker"), HB_GRADER_SCRATCH=str(root / "scratch"))
            self._run_adapter_op("prepare", {"schema": 1, "op": "prepare",
                "source": str(UPSTREAM_DIR / "hello-user"), "dest": str(dest)}, env)
            ref = dest / "checks/hello-user/reference"
            self.assertEqual((ref / "whoami.txt").read_text().strip(), "agent")
            self.assertEqual((ref / "hello.txt").read_text().strip(), "Hello, world!")
            self.assertFalse((ref / "oracle-other-logs.log").exists())
            self.assertFalse(any((root / "docker/containers").iterdir()))

    def _run_adapter_op(
        self,
        prog: str,
        payload: dict[str, object],
        env: dict[str, str],
    ) -> tuple[subprocess.CompletedProcess[str], dict[str, object]]:
        proc = subprocess.run(
            [sys.executable, "-B", str(self.adapter / prog)],
            input=json.dumps(payload),
            env=env,
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertEqual(proc.returncode, 0, f"{prog} failed (rc={proc.returncode}): stderr={proc.stderr}")
        return proc, harbor_spec.strict_json_loads(proc.stdout)

    @unittest.skipUnless(HARBOR024_PYTHON, "harbor==0.24.0 python unavailable (set HARBOR_PYTHON)")
    def test_all_four_upstream_tasks_agree_and_enforce_0700_mid_grading(self) -> None:
        assert HARBOR024_PYTHON is not None
        with tempfile.TemporaryDirectory() as td_raw:
            td = Path(td_raw)
            os.chmod(td, 0o700)
            fake_bin = td / "bin"
            _install_fake_docker_bin(fake_bin)
            state_dir = td / "docker_state"
            state_dir.mkdir(mode=0o700)
            scratch_dir = td / "grader_scratch"
            audit_log = td / "perm_audit.jsonl"
            dest_data = td / "prepared_upstream"
            dest_data.mkdir(mode=0o700)

            env = dict(
                os.environ,
                PATH=f"{fake_bin}:{os.environ.get('PATH', '')}",
                FAKE_DOCKER_STATE_DIR=str(state_dir),
                FAKE_DOCKER_AUDIT_LOG=str(audit_log),
                HB_GRADER_SCRATCH=str(scratch_dir),
                HARBOR_PYTHON=HARBOR024_PYTHON,
            )
            env.pop("_HB_HARBOR_REEXEC", None)

            _, prep_out = self._run_adapter_op(
                "prepare",
                {"schema": 1, "op": "prepare", "source": str(UPSTREAM_DIR), "dest": str(dest_data)},
                env,
            )
            self.assertEqual(prep_out, {"schema": 1, "catalog": "catalog.json"})

            catalog = harbor_spec.strict_json_loads((dest_data / "catalog.json").read_text(encoding="utf-8"))
            task_ids = [str(t["id"]) for t in catalog["tasks"]]  # type: ignore[index]
            self.assertEqual(
                task_ids,
                ["environment-env-single", "hello-user", "hello-workdir", "secure-python-worker"],
            )
            upstream_locks = harbor_spec.strict_json_loads((UPSTREAM_DIR / "images.lock.json").read_text(encoding="utf-8"))["images"]  # type: ignore[index]
            self.adapter = td / "adapter"
            shutil.copytree(ADAPTER_DIR, self.adapter)
            (self.adapter / policy.APPROVAL.name).write_text(upstream_locks["secure-python-worker"]["verifier_image_id"])

            for tid in task_ids:
                priv = dest_data / "private" / tid
                self.assertTrue((priv / "raw_task" / "task.toml").is_file(), f"{tid} missing untouched raw_task/task.toml")
                self.assertEqual(
                    (priv / "raw_task" / "task.toml").read_bytes(),
                    (UPSTREAM_DIR / tid / "task.toml").read_bytes(),
                )
                self.assertTrue((priv / "image_pin.json").is_file(), f"{tid} missing image_pin.json")
                pin_doc = harbor_spec.strict_json_loads((priv / "image_pin.json").read_text(encoding="utf-8"))
                self.assertNotIn("workdir", pin_doc)
                self.assertNotIn("verifier_argv", pin_doc)

                ws_base = dest_data / "tasks" / tid / "workspace"
                ws_ref = dest_data / "checks" / tid / "reference"
                ws_wrong = dest_data / "checks" / tid / "wrong"

                # Reference sample must score 1.0 on BOTH score and official, with identical docker inspect execution!
                _, s_ref = self._run_adapter_op(
                    "score",
                    {"schema": 1, "op": "score", "task_id": tid, "base": str(ws_base), "submission": str(ws_ref), "private": str(priv), "output": str(td / f"out_{tid}_s_ref")},
                    env,
                )
                _, o_ref = self._run_adapter_op(
                    "official",
                    {"schema": 1, "op": "oracle", "task_id": tid, "base": str(ws_base), "submission": str(ws_ref), "private": str(priv), "output": str(td / f"out_{tid}_o_ref")},
                    env,
                )
                self.assertEqual(s_ref["score"], 1.0, f"{tid} score reference != 1.0: {s_ref}")
                self.assertEqual(o_ref["score"], 1.0, f"{tid} official reference != 1.0: {o_ref}")
                self.assertEqual(_compare_score_vs_oracle(s_ref, o_ref), [], f"{tid} conformance diff on reference")

                exec_doc = s_ref["execution"]  # type: ignore[assignment]
                if tid == "hello-workdir":
                    self.assertEqual(exec_doc["cwd"], "/custom-workdir")  # type: ignore[index]
                elif tid == "hello-user":
                    self.assertEqual(exec_doc["cwd"], "/app")  # type: ignore[index]
                    self.assertEqual((ws_ref / "whoami.txt").read_text(encoding="utf-8").strip(), "agent")
                elif tid == "environment-env-single":
                    self.assertEqual(exec_doc["entrypoint"], "/usr/local/bin/harbor-env-test-entrypoint")  # type: ignore[index]
                    self.assertEqual(exec_doc["env"]["HARBOR_STARTUP_ENV_TEST"], "single-container-injected")  # type: ignore[index]
                elif tid == "secure-python-worker":
                    self.assertEqual(exec_doc["image_id"], upstream_locks[tid]["verifier_image_id"])  # type: ignore[index]
                    self.assertEqual(exec_doc["env"]["LITELLM_LOCAL_MODEL_COST_MAP"], "True")  # type: ignore[index]

                # Wrong sample must also match between score and official (and score 0.0 on tasks with solutions)
                _, s_w = self._run_adapter_op(
                    "score",
                    {"schema": 1, "op": "score", "task_id": tid, "base": str(ws_base), "submission": str(ws_wrong), "private": str(priv), "output": str(td / f"out_{tid}_s_w")},
                    env,
                )
                _, o_w = self._run_adapter_op(
                    "official",
                    {"schema": 1, "op": "oracle", "task_id": tid, "base": str(ws_base), "submission": str(ws_wrong), "private": str(priv), "output": str(td / f"out_{tid}_o_w")},
                    env,
                )
                self.assertEqual(_compare_score_vs_oracle(s_w, o_w), [], f"{tid} conformance diff on wrong")
                if tid in ("hello-workdir", "hello-user", "secure-python-worker"):
                    self.assertEqual(s_w["score"], 0.0, f"{tid} wrong sample should fail")

            # Verify mid-grading host permission audit log!
            self.assertTrue(audit_log.is_file())
            records = [json.loads(ln) for ln in audit_log.read_text(encoding="utf-8").splitlines() if ln.strip()]
            self.assertGreater(len(records), 20)
            ops_seen = {str(r["op"]) for r in records}
            self.assertTrue({"cp_in", "start", "cp_out_post"}.issubset(ops_seen), f"missing mid-grading ops: {ops_seen}")
            for rec in records:
                self.assertEqual(rec["group_other_bits"], 0, f"insecure mid-grading file mode: {rec}")
                if rec["is_dir"]:
                    self.assertEqual(rec["mode"], "0o700", f"scratch subdir must be 0o700: {rec}")
                else:
                    self.assertEqual(rec["mode"], "0o600", f"staged file must be 0o600: {rec}")
            self.assertEqual(stat.S_IMODE(os.lstat(scratch_dir).st_mode), 0o700)
            self.assertEqual(os.lstat(scratch_dir).st_uid, os.getuid())

    @unittest.skipUnless(HARBOR024_PYTHON, "harbor==0.24.0 python unavailable (set HARBOR_PYTHON)")
    def test_default_uid_scratch_and_synthetic_executable_preservation(self) -> None:
        assert HARBOR024_PYTHON is not None
        with tempfile.TemporaryDirectory() as td_raw:
            td = Path(td_raw)
            os.chmod(td, 0o700)
            fake_bin = td / "bin"
            _install_fake_docker_bin(fake_bin)
            state_dir = td / "docker_state"
            state_dir.mkdir(mode=0o700)
            audit_log = td / "default_uid_audit.jsonl"
            dest_data = td / "prepared_synth"
            dest_data.mkdir(mode=0o700)

            env = dict(
                os.environ,
                PATH=f"{fake_bin}:{os.environ.get('PATH', '')}",
                FAKE_DOCKER_STATE_DIR=str(state_dir),
                FAKE_DOCKER_AUDIT_LOG=str(audit_log),
                HARBOR_PYTHON=HARBOR024_PYTHON,
            )
            env.pop("HB_GRADER_SCRATCH", None)
            env["TMPDIR"] = str(td)
            env.pop("_HB_HARBOR_REEXEC", None)

            self._run_adapter_op(
                "prepare",
                {"schema": 1, "op": "prepare", "source": str(SYNTHETIC_FIXTURE_DIR), "dest": str(dest_data)},
                env,
            )
            ws_base = dest_data / "tasks" / "hello-container" / "workspace"
            ws_ref = dest_data / "checks" / "hello-container" / "reference"
            ws_wrong = dest_data / "checks" / "hello-container" / "wrong"
            priv = dest_data / "private" / "hello-container"

            _, s_w = self._run_adapter_op(
                "score",
                {"schema": 1, "op": "score", "task_id": "hello-container", "base": str(ws_base), "submission": str(ws_wrong), "private": str(priv), "output": str(td / "sw")},
                env,
            )
            _, o_w = self._run_adapter_op(
                "official",
                {"schema": 1, "op": "oracle", "task_id": "hello-container", "base": str(ws_base), "submission": str(ws_wrong), "private": str(priv), "output": str(td / "ow")},
                env,
            )
            self.assertEqual([s_w["score"], o_w["score"]], [0.5, 0.5])
            self.assertEqual(_compare_score_vs_oracle(s_w, o_w), [])

            _, s_r = self._run_adapter_op(
                "score",
                {"schema": 1, "op": "score", "task_id": "hello-container", "base": str(ws_base), "submission": str(ws_ref), "private": str(priv), "output": str(td / "sr")},
                env,
            )
            _, o_r = self._run_adapter_op(
                "official",
                {"schema": 1, "op": "oracle", "task_id": "hello-container", "base": str(ws_base), "submission": str(ws_ref), "private": str(priv), "output": str(td / "or")},
                env,
            )
            self.assertEqual([s_r["score"], o_r["score"]], [1.0, 1.0])
            self.assertEqual(_compare_score_vs_oracle(s_r, o_r), [])

            default_root = td / f"hbharbor-uid{os.getuid()}"
            self.assertTrue(default_root.is_dir())
            self.assertEqual(stat.S_IMODE(os.lstat(default_root).st_mode), 0o700)
            self.assertEqual(os.lstat(default_root).st_uid, os.getuid())


class TestDeliberateExecutionAndRewardMismatchCaught(unittest.TestCase):
    @unittest.skipUnless(HARBOR024_PYTHON, "harbor==0.24.0 python unavailable (set HARBOR_PYTHON)")
    def test_deliberate_workdir_entrypoint_and_env_mismatches_caught(self) -> None:
        assert HARBOR024_PYTHON is not None
        with tempfile.TemporaryDirectory() as td_raw:
            td = Path(td_raw)
            os.chmod(td, 0o700)
            fake_bin = td / "bin"
            _install_fake_docker_bin(fake_bin)
            state_dir = td / "docker_state"
            state_dir.mkdir(mode=0o700)
            scratch_dir = td / "grader_scratch"
            dest_data = td / "prepared"
            dest_data.mkdir(mode=0o700)

            env = dict(
                os.environ,
                PATH=f"{fake_bin}:{os.environ.get('PATH', '')}",
                FAKE_DOCKER_STATE_DIR=str(state_dir),
                HB_GRADER_SCRATCH=str(scratch_dir),
                HARBOR_PYTHON=HARBOR024_PYTHON,
            )
            env.pop("_HB_HARBOR_REEXEC", None)

            prep = subprocess.run(
                [sys.executable, "-B", str(ADAPTER_DIR / "prepare")],
                input=json.dumps({"schema": 1, "op": "prepare", "source": str(UPSTREAM_DIR), "dest": str(dest_data)}),
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(prep.returncode, 0, prep.stderr)

            def _grade_both(tid: str, label: str) -> tuple[dict[str, object], dict[str, object]]:
                ws_base = dest_data / "tasks" / tid / "workspace"
                ws_ref = dest_data / "checks" / tid / "reference"
                priv = dest_data / "private" / tid
                ps = subprocess.run(
                    [sys.executable, "-B", str(ADAPTER_DIR / "score")],
                    input=json.dumps({"schema": 1, "op": "score", "task_id": tid, "base": str(ws_base), "submission": str(ws_ref), "private": str(priv), "output": str(td / f"m_{label}_s")}),
                    env=env,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(ps.returncode, 0, ps.stderr)
                po = subprocess.run(
                    [sys.executable, "-B", str(ADAPTER_DIR / "official")],
                    input=json.dumps({"schema": 1, "op": "oracle", "task_id": tid, "base": str(ws_base), "submission": str(ws_ref), "private": str(priv), "output": str(td / f"m_{label}_o")}),
                    env=env,
                    capture_output=True,
                    text=True,
                    check=False,
                )
                self.assertEqual(po.returncode, 0, po.stderr)
                return harbor_spec.strict_json_loads(ps.stdout), harbor_spec.strict_json_loads(po.stdout)

            # 1) Mutate workdir in hello-workdir resolved_task.json (official reads ONLY raw_task, so official stays /custom-workdir!)
            hw_res_file = dest_data / "private" / "hello-workdir" / "resolved_task.json"
            hw_orig = hw_res_file.read_text(encoding="utf-8")
            hw_mut = json.loads(hw_orig)
            hw_mut["workdir"] = "/tmp"
            hw_res_file.write_text(json.dumps(hw_mut, indent=2) + "\n", encoding="utf-8")
            s_hw, o_hw = _grade_both("hello-workdir", "workdir")
            hw_res_file.write_text(hw_orig, encoding="utf-8")
            hw_diffs = _compare_score_vs_oracle(s_hw, o_hw)
            self.assertTrue(any("execution.cwd" in d for d in hw_diffs), f"expected cwd mismatch, got {hw_diffs}")

            # 2) Mutate entrypoint in environment-env-single resolved_task.json -> both execution.entrypoint AND score mismatch!
            ees_res_file = dest_data / "private" / "environment-env-single" / "resolved_task.json"
            ees_orig = ees_res_file.read_text(encoding="utf-8")
            ees_ep_mut = json.loads(ees_orig)
            ees_ep_mut["entrypoint"] = []
            ees_res_file.write_text(json.dumps(ees_ep_mut, indent=2) + "\n", encoding="utf-8")
            s_ep, o_ep = _grade_both("environment-env-single", "entrypoint")
            ees_res_file.write_text(ees_orig, encoding="utf-8")
            ep_diffs = _compare_score_vs_oracle(s_ep, o_ep)
            self.assertEqual(s_ep["score"], 0.0)
            self.assertEqual(o_ep["score"], 1.0)
            self.assertTrue(any("execution.entrypoint" in d for d in ep_diffs), f"expected entrypoint diff, got {ep_diffs}")
            self.assertTrue(any("score:" in d for d in ep_diffs), f"expected reward diff, got {ep_diffs}")

            # 3) Mutate env in environment-env-single resolved_task.json -> both execution.env AND score mismatch!
            ees_env_mut = json.loads(ees_orig)
            ees_env_mut["env"] = {"HARBOR_STARTUP_ENV_TEST": "tampered-env-value"}
            ees_res_file.write_text(json.dumps(ees_env_mut, indent=2) + "\n", encoding="utf-8")
            s_env, o_env = _grade_both("environment-env-single", "env")
            ees_res_file.write_text(ees_orig, encoding="utf-8")
            env_diffs = _compare_score_vs_oracle(s_env, o_env)
            self.assertEqual(s_env["score"], 0.0)
            self.assertEqual(o_env["score"], 1.0)
            self.assertTrue(any("execution.env" in d for d in env_diffs), f"expected env diff, got {env_diffs}")
            self.assertTrue(any("score:" in d for d in env_diffs), f"expected reward diff, got {env_diffs}")


class TestHarborSpecAndRefusals(unittest.TestCase):
    def test_valid_synthetic_hello_container_fixture_parses(self) -> None:
        locks = harbor_spec.load_image_locks(SYNTHETIC_FIXTURE_DIR)
        resolved = harbor_spec.parse_and_validate_task(SYNTHETIC_FIXTURE_DIR, locks)
        self.assertEqual(resolved.task_id, "hello-container")
        self.assertEqual(resolved.workdir, "/app")
        self.assertEqual(resolved.user, "1000:1000")
        self.assertEqual(resolved.docker_image, "local/harbor-hello-container:1.0")
        self.assertTrue(resolved.image_id.startswith("sha256:"))
        self.assertEqual(resolved.artifacts, ["app.py"])
        self.assertEqual(resolved.env, {"APP_ENV": "offline-test"})

    def test_refuse_live_internet_and_allowed_hosts(self) -> None:
        cases = [
            ("env_internet", ('[agent]\n', '[agent]\nallow_internet = true\n'), "HARBOR_REFUSED_INTERNET"),
            ("allowed_hosts", ('[verifier]\n', '[verifier]\nallowed_hosts = ["pypi.org"]\n'), "HARBOR_REFUSED_INTERNET"),
            ("mcp_servers", ('[agent]\n', '[agent]\nmcp_servers = ["https://mcp.example"]\n'), "HARBOR_REFUSED_INTERNET"),
            ("public_net", ('network_mode = "no-network"', 'network_mode = "public"'), "HARBOR_REFUSED_INTERNET"),
        ]
        for label, (old_s, new_s), want_code in cases:
            with self.subTest(label=label), tempfile.TemporaryDirectory() as td:
                tdir = _copy_synthetic_fixture(Path(td))
                toml_file = tdir / "task.toml"
                txt = toml_file.read_text(encoding="utf-8")
                self.assertIn(old_s, txt)
                toml_file.write_text(txt.replace(old_s, new_s, 1), encoding="utf-8")
                with self.assertRaises(HarborRefusalError) as ctx:
                    harbor_spec.parse_and_validate_task(tdir)
                self.assertEqual(ctx.exception.code, want_code)

    def test_refuse_compose_services_and_privileged(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            tdir = _copy_synthetic_fixture(Path(td))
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
                tdir = _copy_synthetic_fixture(Path(td))
                raw = (tdir / "task.toml").read_text(encoding="utf-8")
                if "[environment]" in snippet:
                    raw = raw.replace('[environment]\n', snippet)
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
                tdir = _copy_synthetic_fixture(Path(td))
                (tdir / "task.toml").write_text(snippet + (tdir / "task.toml").read_text(encoding="utf-8"), encoding="utf-8")
                with self.assertRaises(HarborRefusalError) as ctx:
                    harbor_spec.parse_and_validate_task(tdir)
                self.assertEqual(ctx.exception.code, "HARBOR_REFUSED_NON_REPLAYABLE")

        with tempfile.TemporaryDirectory() as td:
            tdir = _copy_synthetic_fixture(Path(td))
            os.symlink("app.py", tdir / "environment" / "link.py")
            with self.assertRaises(HarborRefusalError) as ctx:
                harbor_spec.parse_and_validate_task(tdir)
            self.assertEqual(ctx.exception.code, "HARBOR_REFUSED_NON_REPLAYABLE")

        with tempfile.TemporaryDirectory() as td:
            tdir = _copy_synthetic_fixture(Path(td))
            (tdir / "images.lock.json").unlink()
            with self.assertRaises(HarborRefusalError) as ctx:
                harbor_spec.parse_and_validate_task(tdir, {})
            self.assertEqual(ctx.exception.code, "HARBOR_REFUSED_IMAGE_UNLOCKED")

        with tempfile.TemporaryDirectory() as td:
            tdir = _copy_synthetic_fixture(Path(td))
            (tdir / "environment" / "Dockerfile").write_text("FROM alpine:3.20\n", encoding="utf-8")
            with self.assertRaises(HarborRefusalError) as ctx:
                harbor_spec.parse_and_validate_task(tdir)
            self.assertEqual(ctx.exception.code, "HARBOR_REFUSED_IMAGE_UNLOCKED")


class TestRewardMappingAndJSONProtocol(unittest.TestCase):
    def test_reward_mapping_valid_missing_out_of_bounds_and_conflict(self) -> None:
        with tempfile.TemporaryDirectory() as td:
            logs = Path(td) / "logs"
            logs.mkdir(mode=0o700)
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

    def _prepare_missing_env_case(self, *, with_fake_docker_failing_image_inspect: bool):
        """Prepare a task with solution/solve.sh in an environment lacking Docker or the locked image.

        The old fallback ran solve.sh on the host. These tests assert fail-closed
        behavior and that the host marker written by solve.sh never appears.
        """
        with tempfile.TemporaryDirectory() as td_raw:
            td = Path(td_raw)
            os.chmod(td, 0o700)
            dataset = td / "dataset"
            task_dst = dataset / "hello-container"
            shutil.copytree(SYNTHETIC_FIXTURE_DIR, task_dst, symlinks=False)
            marker = td / "HOST_SOLVE_FALLBACK_RAN"
            solve = task_dst / "solution" / "solve.sh"
            solve.write_text(
                "#!/bin/sh\necho ran > " + shlex.quote(str(marker)) + "\necho ran > host_fallback_ran.txt\n",
                encoding="utf-8",
            )
            solve.chmod(0o700)
            # Keep the Dockerfile hash consistent with images.lock.json.
            _refresh_lock(task_dst)
            shutil.move(str(task_dst / "images.lock.json"), str(dataset / "images.lock.json"))
            dest = td / "dest"
            dest.mkdir(mode=0o700)
            empty_bin = td / "empty_bin"
            empty_bin.mkdir(mode=0o700)
            path_parts = []
            if with_fake_docker_failing_image_inspect:
                failing_docker = empty_bin / "docker"
                failing_docker.write_text("#!/bin/sh\nif [ \"$1\" = \"image\" ] && [ \"$2\" = \"inspect\" ]; then echo 'No such image' >&2; exit 1; fi\necho unexpected-docker-call >&2; exit 97\n", encoding="utf-8")
                failing_docker.chmod(0o700)
            path_parts.append(str(empty_bin))
            env = dict(os.environ, PATH=":".join(path_parts), TMPDIR=str(td))
            env.pop("HB_GRADER_SCRATCH", None)
            for key in ("HARBOR_PYTHON", "HB_HARBOR_PYTHON", "_HB_HARBOR_REEXEC"):
                env.pop(key, None)
            proc = subprocess.run(
                [sys.executable, "-B", str(ADAPTER_DIR / "prepare")],
                input=json.dumps({"schema": 1, "op": "prepare", "source": str(dataset), "dest": str(dest)}),
                env=env,
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertNotEqual(proc.returncode, 0, f"prepare must fail closed without a usable container environment: stdout={proc.stdout}")
            scratch = td / f"hbharbor-uid{os.getuid()}"
            self.assertTrue(scratch.is_dir(), proc.stderr)
            self.assertEqual(stat.S_IMODE(scratch.stat().st_mode), 0o700)
            self.assertFalse(marker.exists(), "host fallback executed solution/solve.sh outside Docker")
            self.assertFalse((dest / "checks" / "hello-container" / "reference").exists(), "reference checks materialized despite missing container environment")
            return proc, dest

    def test_prepare_fails_closed_when_docker_missing_no_host_fallback(self) -> None:
        proc, _ = self._prepare_missing_env_case(with_fake_docker_failing_image_inspect=False)
        err_doc = harbor_spec.strict_json_loads(proc.stderr.strip())
        self.assertEqual(err_doc["error"]["code"], "HARBOR_DOCKER_REQUIRED")

    def test_prepare_fails_closed_when_locked_image_missing_no_host_fallback(self) -> None:
        proc, _ = self._prepare_missing_env_case(with_fake_docker_failing_image_inspect=True)
        err_doc = harbor_spec.strict_json_loads(proc.stderr.strip())
        self.assertEqual(err_doc["error"]["code"], "HARBOR_IMAGE_MISSING")

    def test_prepare_subprocess_emits_structured_json_error_on_refusal(self) -> None:
        with tempfile.TemporaryDirectory() as td_raw:
            td = Path(td_raw)
            tdir = _copy_synthetic_fixture(td)
            _refresh_lock(tdir)
            (tdir / "task.toml").write_text(
                (tdir / "task.toml").read_text(encoding="utf-8").replace("[agent]\n", "[agent]\nallow_internet = true\n", 1),
                encoding="utf-8",
            )
            dest = td / "out"
            dest.mkdir(mode=0o700)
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
