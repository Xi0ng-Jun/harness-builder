"""Run the authored case exactly as documented; no Docker, model or Harbor."""
from contextlib import chdir
import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest

from harness_builder import project, tasks_check


class AuthorCaseTest(unittest.TestCase):
    def test_documented_stock_case(self):
        doc = Path(__file__).resolve().parents[1] / 'docs/author-a-task.md'
        blocks = re.findall(r'<!-- author:(\w+) -->\n```sh\n(.*?)\n```',
                            doc.read_text(encoding='utf-8'), re.S)
        self.assertEqual([name for name, _ in blocks], ['package', 'replay'])
        with tempfile.TemporaryDirectory() as tmp, chdir(tmp):
            demo, _, _ = project.new('stock-demo', example='tiny')
            for _, script in blocks:
                output = subprocess.run(['sh', '-eu'], input=script, cwd=demo, text=True,
                                        capture_output=True, timeout=10,
                                        env={'PATH': os.defpath, 'TMPDIR': tmp})
                self.assertEqual(output.returncode, 0, output.stderr)
            self.assertEqual(output.stdout.splitlines()[:2], ['good: 1', 'bad: 0'])
            with chdir(demo):
                report = tasks_check.run()
                self.assertTrue(report['static_ok'], report)
                self.assertEqual(report['oracle'], 'not_run')


if __name__ == '__main__':
    unittest.main()
