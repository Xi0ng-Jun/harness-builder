import contextlib
import io
import json
import shutil
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from tools import prepare_harbor_images as images


class HarborImageInspection(unittest.TestCase):
    image = {"Id": "sha256:" + "a" * 64, "Os": "linux", "Architecture": "amd64"}

    def test_private_extraction_does_not_change_upstream_build_modes(self):
        src = Path(__file__).resolve().parents[1] / "adapters/harbor/testdata/upstream/environment-env-single/environment"
        with tempfile.TemporaryDirectory() as tmp:
            context = shutil.copytree(src, Path(tmp) / "environment")
            script = context / "entrypoint.sh"
            script.chmod(0o700)

            def build(cmd, **kwargs):
                staged = Path(cmd[-1]) / "entrypoint.sh"
                self.assertEqual(staged.stat().st_mode & 0o777, 0o755)
                self.assertEqual(staged.read_bytes(), script.read_bytes())
                self.assertEqual(script.stat().st_mode & 0o777, 0o700)
                return subprocess.CompletedProcess(cmd, 0)

            with patch.object(subprocess, "run", side_effect=build) as run:
                images.build_image("docker", "example", context / "Dockerfile", False)
                script.write_text("changed")
                with self.assertRaises(SystemExit), contextlib.redirect_stderr(io.StringIO()):
                    images.build_image("docker", "example", context / "Dockerfile", False)
                run.assert_called_once()

    def test_optional_variant(self):
        for fields, platform in [
            ({}, "linux/amd64"),
            ({"Variant": ""}, "linux/amd64"),
            ({"Variant": None}, "linux/amd64"),
            ({"Architecture": "arm", "Variant": "v7"}, "linux/arm/v7"),
        ]:
            with self.subTest(fields=fields), patch.object(
                images, "run_docker", return_value=json.dumps([self.image | fields])
            ) as inspect:
                self.assertEqual(images.inspect_image("docker", "fixture"), (self.image["Id"], platform))
                inspect.assert_called_once_with("docker", "image", "inspect", "fixture")

    def test_invalid_verifier_inspect_preserves_input_lock(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "task.toml").touch()
            for folder in ("environment", "tests"):
                (root / folder).mkdir()
                (root / folder / "Dockerfile").touch()
            lock = root / "images.lock.json"
            original = b'{"schema":1,"images":{}}'
            lock.write_bytes(original)
            args = ["prepare", "--source", tmp, "--no-build", "--apply"]
            for bad in ["not JSON", "[]", json.dumps([self.image, self.image]),
                        json.dumps([self.image | {"Id": "tag"}]),
                        json.dumps([self.image | {"Architecture": ""}]),
                        json.dumps([self.image | {"Variant": 7}])]:
                with self.subTest(bad=bad), patch.object(sys, "argv", args), \
                        patch.object(images, "docker_bin", return_value="docker"), \
                        patch.object(images, "run_docker", side_effect=[json.dumps([self.image]), bad]) as inspect, \
                        contextlib.redirect_stderr(io.StringIO()):
                    with self.assertRaises(SystemExit) as exc:
                        images.main()
                    self.assertEqual(exc.exception.code, 1)
                    self.assertEqual(inspect.call_count, 2)
                    self.assertEqual(lock.read_bytes(), original)


class OfflineHarborVerifier(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.source = Path(tmp.name) / "tasks"
        task = Path(__file__).resolve().parents[1] / "adapters/harbor/testdata/upstream/secure-python-worker"
        self.task = shutil.copytree(task, self.source / task.name)
        self.df = self.task / "tests/Dockerfile"
        self.lock = self.source / "images.lock.json"
        self.lock.write_text('{"schema":1,"images":{}}')
        self.original = self.lock.read_bytes()
        self.wheels = Path(tmp.name) / "wheels"
        self.wheels.mkdir()
        self.whl = self.wheels / "harbor_rewardkit-0.2.4-py3-none-any.whl"
        self.whl.write_bytes(b"fixture")
        self.args = ["prepare", "--source", str(self.source), "--namespace", "hb-test",
                     "--verifier-wheelhouse", str(self.wheels)]

    def invoke(self, *flags):
        out = io.StringIO()
        with patch.object(sys, "argv", self.args + list(flags)), contextlib.redirect_stdout(out), \
                contextlib.redirect_stderr(io.StringIO()), patch.object(images, "docker_bin", return_value="docker"), \
                patch.object(images, "inspect_image", return_value=("sha256:" + "b" * 64, "linux/amd64")):
            self.assertEqual(images.main(), 0)
        return out.getvalue()

    def test_preview_and_build_keep_source_and_record_inputs(self):
        before = images.sha256_file(self.df)
        built = []

        def build(cmd, **kwargs):
            self.assertEqual(cmd[:2], ["docker", "build"])
            df = Path(cmd[cmd.index("-f") + 1])
            if df != self.task / "environment/Dockerfile":
                self.assertIn("--network=none", cmd)
                self.assertNotEqual(df, self.df)
                self.assertIn("--mount=type=bind,source=wheelhouse,target=/wheels,readonly", df.read_text())
                self.assertIn("--no-index --find-links=/wheels", df.read_text())
                self.assertIn("'harbor-rewardkit>=0.2.4' && mkdir -p /app", df.read_text())
                for name in ("test.sh", "check.py"):
                    self.assertEqual((df.parent / name).read_bytes(), (self.df.parent / name).read_bytes())
                self.assertEqual((Path(cmd[-1]) / "wheelhouse" / self.whl.name).read_bytes(), b"fixture")
                built.append(images.sha256_file(df))
            return subprocess.CompletedProcess(cmd, 0)

        with patch.object(subprocess, "run", side_effect=build) as run:
            preview = json.loads(self.invoke())["actions"][-1]
            run.assert_not_called()
            self.assertEqual(self.lock.read_bytes(), self.original)
            self.invoke("--apply")
            self.assertEqual(run.call_count, 2)
        entry = json.loads(self.lock.read_text())["images"][self.task.name]
        self.assertEqual(before, images.sha256_file(self.df))
        self.assertEqual(entry["verifier_dockerfile_sha256"], before)
        self.assertEqual(entry["verifier_offline_build"], preview["verifier_offline_build"])
        self.assertEqual(built, [entry["verifier_offline_build"]["dockerfile_sha256"]])
        self.assertEqual(entry["verifier_offline_build"]["wheels"], {self.whl.name: images.sha256_file(self.whl)})

    def test_invalid_inputs_fail_before_docker(self):
        with patch.object(subprocess, "run") as run:
            with self.assertRaises(SystemExit):
                self.invoke("--apply", "--no-build")
            self.whl.unlink()
            with self.assertRaises(SystemExit):
                self.invoke("--apply")
            self.whl.symlink_to(self.df)
            with self.assertRaises(SystemExit):
                self.invoke("--apply")
            self.whl.unlink()
            self.whl.write_bytes(b"fixture")
            self.df.write_text("FROM scratch\n")
            with self.assertRaises(SystemExit):
                self.invoke("--apply")
            run.assert_not_called()
            self.assertEqual(self.lock.read_bytes(), self.original)

    def test_changed_wheel_stops_before_verifier_build(self):
        def build_agent(cmd, **kwargs):
            self.whl.write_bytes(b"changed during agent build")
            return subprocess.CompletedProcess(cmd, 0)

        with patch.object(subprocess, "run", side_effect=build_agent) as run:
            with self.assertRaises(SystemExit) as exc:
                self.invoke("--apply")
            self.assertEqual(exc.exception.code, 1)
            run.assert_called_once()
            self.assertEqual(self.lock.read_bytes(), self.original)

    def test_build_failure_does_not_retry_online_or_replace_lock(self):
        with patch.object(subprocess, "run", side_effect=[subprocess.CompletedProcess([], 0),
                                                          subprocess.CompletedProcess([], 1, stderr="missing wheel")]) as run:
            with self.assertRaises(SystemExit) as exc:
                self.invoke("--apply")
            self.assertEqual(exc.exception.code, 1)
            self.assertEqual(run.call_count, 2)
            self.assertIn("--network=none", run.call_args.args[0])
            self.assertEqual(self.lock.read_bytes(), self.original)
