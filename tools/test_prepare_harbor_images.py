import contextlib
import io
import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

from tools import prepare_harbor_images as images


class HarborImageInspection(unittest.TestCase):
    image = {"Id": "sha256:" + "a" * 64, "Os": "linux", "Architecture": "amd64"}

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
