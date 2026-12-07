"""Run the authored case as documented; no Docker, model or Harbor."""
from contextlib import chdir
import os
from pathlib import Path
import re
import shlex
import shutil
import stat
import subprocess
import sys
import tempfile
import tomllib
import unittest

import harness_builder
from harness_builder import cli, project, tasks_check
from harness_builder.harbor.files.artifacts import declared


class AuthorCaseTest(unittest.TestCase):
    def test_documented_stock_case(self):
        doc = Path(__file__).resolve().parents[1] / 'docs/author-a-task.md'
        blocks = re.findall(r'<!-- author:(\w+) -->\n```sh\n(.*?)\n```',
                            doc.read_text(encoding='utf-8'), re.S)
        self.assertEqual([name for name, _ in blocks], ['new', 'fill', 'wrong', 'check', 'run'])
        by_name = dict(blocks)
        src_dir = str(Path(harness_builder.__file__).resolve().parent.parent)

        with tempfile.TemporaryDirectory() as tmp, chdir(tmp):
            bin_dir = Path(tmp) / 'bin'
            bin_dir.mkdir()
            shim = bin_dir / 'hb-host'
            shim.write_text(
                f'#!/bin/sh\nPYTHONPATH={shlex.quote(src_dir)} '
                f'exec {shlex.quote(sys.executable)} -m harness_builder "$@"\n',
                encoding='utf-8',
            )
            shim.chmod(0o755)
            env = {
                'PATH': f'{bin_dir}:{os.defpath}:/usr/bin:/bin',
                'HOME': tmp,
                'TMPDIR': tmp,
            }

            demo, _, _ = project.new('stock-demo', example='tiny')

            proc = subprocess.run(['sh', '-eu'], input=by_name['new'], cwd=demo, text=True,
                                  capture_output=True, timeout=15, env=env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            with chdir(demo):
                rows = {r['id']: r['problems'] for r in tasks_check.read(project.load_project())}
                self.assertEqual(rows['stock-count'], ['instruction.md is empty'])
                self.assertEqual(rows['example-exam'], [])

            for step in ('fill', 'wrong', 'check'):
                proc = subprocess.run(['sh', '-eu'], input=by_name[step], cwd=demo, text=True,
                                      capture_output=True, timeout=15, env=env)
                self.assertEqual(proc.returncode, 0, f'{step}: {proc.stderr}')
            self.assertIn('2 tasks, 0 with problems', proc.stdout)

            task_dir = demo / 'tasks/stock-count'
            for script in ('solution/solve.sh', 'tests/test.sh'):
                self.assertEqual(stat.S_IMODE((task_dir / script).stat().st_mode), 0o755)

            with chdir(demo):
                rows = tasks_check.read(project.load_project())
                self.assertEqual([r['problems'] for r in rows], [[], []])

            run_lines = [line.strip() for line in by_name['run'].splitlines()
                         if line.strip().startswith('hb-host tasks check')]
            self.assertEqual(len(run_lines), 1)
            tokens = shlex.split(run_lines[0])
            ns = cli._parser().parse_args(tokens[1:])
            self.assertEqual(ns.cmd, 'tasks')
            self.assertEqual(ns.tasks_cmd, 'check')
            self.assertTrue(ns.run)
            self.assertEqual(ns.task, ['stock-count'])
            self.assertEqual(ns.wrong, 'samples/stock-wrong')

            spec = tomllib.loads((task_dir / 'task.toml').read_text(encoding='utf-8'))
            wanted = declared(spec['artifacts'])
            wrong_dir = demo / ns.wrong
            for rel in wanted.values():
                self.assertTrue((wrong_dir / 'artifacts' / rel).is_file())

            # Local path-rewriting grading check on the authored solve.sh & test.sh.
            scratch = Path(tmp) / 'local-grade'
            (scratch / 'work').mkdir(parents=True)
            (scratch / 'logs/verifier').mkdir(parents=True)
            shutil.copyfile(task_dir / 'environment/counts.txt', scratch / 'work/counts.txt')
            solve_local = scratch / 'solve-local.sh'
            solve_local.write_text(
                (task_dir / 'solution/solve.sh').read_text(encoding='utf-8').replace('/work/', './work/'),
                encoding='utf-8',
            )
            verify_local = scratch / 'verify-local.sh'
            verify_local.write_text(
                (task_dir / 'tests/test.sh').read_text(encoding='utf-8')
                .replace('/work/', './work/')
                .replace('/logs/verifier', './logs/verifier'),
                encoding='utf-8',
            )
            proc = subprocess.run(['sh', '-eu', str(solve_local)], cwd=scratch, text=True,
                                  capture_output=True, timeout=10, env=env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            proc = subprocess.run(['sh', '-eu', str(verify_local)], cwd=scratch, text=True,
                                  capture_output=True, timeout=10, env=env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual((scratch / 'logs/verifier/reward.txt').read_text(encoding='utf-8').strip(), '1')

            shutil.copyfile(wrong_dir / 'artifacts/work/answer', scratch / 'work/answer')
            (scratch / 'logs/verifier/reward.txt').write_text('', encoding='utf-8')
            proc = subprocess.run(['sh', '-eu', str(verify_local)], cwd=scratch, text=True,
                                  capture_output=True, timeout=10, env=env)
            self.assertEqual(proc.returncode, 0, proc.stderr)
            self.assertEqual((scratch / 'logs/verifier/reward.txt').read_text(encoding='utf-8').strip(), '0')


if __name__ == '__main__':
    unittest.main()
