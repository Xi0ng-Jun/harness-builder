import json, os, subprocess, tempfile, unittest
from pathlib import Path
from src.rollup import rollup_events

class TestRollupHidden(unittest.TestCase):
    def test_01_basic_counts(self):
        self.assertEqual(
            rollup_events(['{"event_id":"1","service":"auth"}', '{"event_id":"2","service":"billing"}']),
            {"auth": 1, "billing": 1},
        )

    def test_02_skip_blank_and_malformed(self):
        self.assertEqual(
            rollup_events(["", "not-json", '{"event_id":"1","service":"auth"}']),
            {"auth": 1},
        )

    def test_03_deduplicate_event_id(self):
        self.assertEqual(
            rollup_events([
                '{"event_id":"dup-1","service":"auth"}',
                '{"event_id":"dup-1","service":"auth"}',
                '{"event_id":"ok-2","service":"auth"}',
            ]),
            {"auth": 2},
        )

    def test_04_cli_executable(self):
        cli = Path("bin/log-rollup")
        self.assertTrue(os.access(cli, os.X_OK))
        with tempfile.NamedTemporaryFile("w", suffix=".jsonl", delete=False) as tf:
            tf.write('{"event_id":"e1","service":"api"}\n{"event_id":"e1","service":"api"}\n')
            p = tf.name
        try:
            proc = subprocess.run([str(cli.resolve()), p], capture_output=True, text=True, timeout=10)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual(json.loads(proc.stdout), {"api": 1})
        finally:
            os.unlink(p)
