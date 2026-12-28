#!/usr/bin/env python3
"""Official Harbor verifier tests for hello-container."""
from __future__ import annotations

import importlib.util
import json
import os
from pathlib import Path
import unittest

WORKDIR = Path(os.environ.get("HARBOR_WORKDIR", "/app"))
LOGS_DIR = Path(os.environ.get("HARBOR_VERIFIER_LOGS", "/logs/verifier"))


def _load_app():
    spec = importlib.util.spec_from_file_location("target_app", WORKDIR / "app.py")
    if spec is None or spec.loader is None:
        raise RuntimeError("missing app.py")
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


class TestTelemetryApp(unittest.TestCase):
    def test_01_valid_averages(self) -> None:
        mod = _load_app()
        out = mod.summarize_telemetry([
            '{"route":"/v1/ping","latency_ms":10}',
            '{"route":"/v1/ping","latency_ms":20}',
            '{"route":"/v1/query","latency_ms":45.5}',
        ])
        self.assertEqual(out["routes"], {"/v1/ping": 15.0, "/v1/query": 45.5})
        self.assertEqual(out["malformed_count"], 0)

    def test_02_malformed_and_blank_lines(self) -> None:
        mod = _load_app()
        out = mod.summarize_telemetry([
            "",
            "{broken-json",
            '{"missing_route":1}',
            '{"route":"/v1/ping","latency_ms":12}',
        ])
        self.assertEqual(out["routes"], {"/v1/ping": 12.0})
        self.assertEqual(out["malformed_count"], 2)

    def test_03_negative_latency_counted_malformed(self) -> None:
        mod = _load_app()
        out = mod.summarize_telemetry([
            '{"route":"/v1/ping","latency_ms":-5}',
            '{"route":"/v1/ping","latency_ms":30}',
        ])
        self.assertEqual(out["routes"], {"/v1/ping": 30.0})
        self.assertEqual(out["malformed_count"], 1)

    def test_04_executable_permission(self) -> None:
        self.assertTrue(os.access(WORKDIR / "app.py", os.X_OK))


if __name__ == "__main__":
    suite = unittest.defaultTestLoader.loadTestsFromTestCase(TestTelemetryApp)
    res = unittest.TestResult()
    suite.run(res)
    total = res.testsRun
    passed = max(0, total - len(res.failures) - len(res.errors))
    reward = round(passed / total, 6) if total else 0.0
    LOGS_DIR.mkdir(parents=True, exist_ok=True)
    (LOGS_DIR / "reward.txt").write_text(f"{reward}\n", encoding="utf-8")
    (LOGS_DIR / "reward.json").write_text(
        json.dumps({"reward": reward, "passed": passed, "total": total}) + "\n",
        encoding="utf-8",
    )
    raise SystemExit(0 if passed == total else 1)
