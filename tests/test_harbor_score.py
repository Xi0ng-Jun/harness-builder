import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

import pytest

from harness_builder.harbor.files import job


# Execute the actual host-side agent against a local stand-in for a Harbor environment.
HARBOR = '''
import asyncio, json, os, shlex, shutil, sys
from pathlib import Path
from types import SimpleNamespace
sys.modules['harbor.agents.base'] = SimpleNamespace(BaseAgent=object)
from score_agent import SubmissionAgent
cfg = json.loads(Path(sys.argv[3]).read_bytes())
assert cfg['verifier'] == {'disable': False}
assert cfg['agents'][0]['import_path'] == 'score_agent:SubmissionAgent'
assert not any(k.startswith('HB_') for k in os.environ)
print('PRIVATE_HARBOR_LOG')
trial = Path(cfg['jobs_dir']) / cfg['job_name'] / 'trial'
agent = SubmissionAgent(); agent.logs_dir = trial / 'agent'; agent.logs_dir.mkdir(parents=True)
work = trial / 'container'
# The image already holds something at the declared location: it must not be scored.
(work / 'task/answer/nested').mkdir(parents=True)
(work / 'task/answer/nested/value').write_text('correct')
(work / 'task/answer/starter').write_text('from the image')
class Env:
    async def exec(self, cmd, user=None, cwd=None):
        assert user == 'root'
        # Docker enters the workdir before starting a shell, even for mkdir.
        if not (work / (cwd or '/task/answer').lstrip('/')).is_dir():
            return SimpleNamespace(return_code=126, stderr='missing workdir')
        verb, flag, stop, dst = shlex.split(cmd)
        path = work / dst.lstrip('/')
        if (verb, flag, stop) == ('rm', '-rf', '--'):
            shutil.rmtree(path) if path.is_dir() else path.unlink(missing_ok=True)
        else:
            assert (verb, flag, stop) == ('mkdir', '-p', '--')
            path.mkdir(parents=True, exist_ok=True)
        return SimpleNamespace(return_code=0)
    async def upload_file(self, source_path, target_path):
        shutil.copyfile(source_path, work / target_path.lstrip('/'))
    async def upload_dir(self, source_dir, target_dir):
        shutil.copytree(source_dir, work / target_dir.lstrip('/'), dirs_exist_ok=True)
import isolation
case = Path(cfg['tasks'][0]['path']).name
assert cfg.get('artifacts') == (['/task/answer'] if case == 'fallback' else None)
def docker(argv, **kwargs):
    if argv[:2] == ['docker','ps']:
        return 'test'
    assert argv == ['docker','inspect','test']
    return json.dumps([{'Mounts': [], 'HostConfig': {'NetworkMode':'bridge' if case == 'unsafe' else 'none','Privileged':False}}])
isolation.subprocess.check_output = docker
env = Env(); asyncio.run(agent.setup(env)); asyncio.run(agent.run('not a solver', env, SimpleNamespace()))
a = work / 'task/answer'
value = 1 if [p.name for p in a.rglob('*')] == ['nested', 'value'] and (a / 'nested/value').read_text() == 'correct' else 0
error = {'message':'PRIVATE_TRIAL_ERROR'} if Path(cfg['tasks'][0]['path']).name == 'broken' else None
(trial/'result.json').write_text(json.dumps({'exception_info': error, 'verifier_result': {'rewards': {'reward': value}}}))
'''


@pytest.mark.parametrize('case', ['answer', 'fallback', 'empty', 'broken', 'unsafe'])
def test_score_command(tmp_path, case):
    stage = tmp_path / 'stage'
    shutil.copytree(job.HERE, stage, ignore=shutil.ignore_patterns('__pycache__'))
    task = stage / 'tasks' / case; task.mkdir(parents=True)
    (task / 'task.toml').write_text('' if case == 'fallback' else
                                   'artifacts=[{source="/task/answer", destination="answer"}]\n')
    fake = tmp_path / 'harbor'; fake.write_text(f'#!{sys.executable}\n' + HARBOR); fake.chmod(0o755)
    (stage / 'site.json').write_text(json.dumps(dict(harbor=str(fake), tasks_dir='tasks', artifacts=['/task/answer'])))
    product, public, private = [tmp_path / name for name in ('product', 'public', 'private')]
    for folder in (product, public, private):
        folder.mkdir()
    if case in ('answer', 'fallback'):
        content = product / 'artifacts/task/answer/nested/value'; content.parent.mkdir(parents=True)
        content.write_text('correct')
    proc = subprocess.run([sys.executable, '-B', str(stage / 'score.py')], env=dict(PATH=os.environ['PATH'],
        HB_PRODUCT=str(product), HB_TASK=case, HB_OUT=str(public), HB_PRIVATE_SCORE=str(private)),
        cwd=stage, capture_output=True, timeout=5)
    assert b'PRIVATE' not in proc.stdout + proc.stderr
    assert b'PRIVATE_HARBOR_LOG' in (private / 'harbor.log').read_bytes()
    if case in ('broken', 'unsafe'):
        assert proc.returncode != 0 and not list(public.iterdir())
    else:
        assert proc.returncode == 0, proc.stderr
        assert list(public.iterdir()) == [public / 'score.json']
        assert json.loads((public / 'score.json').read_bytes()) == {'score': int(case != 'empty')}


def test_failure_leaves_the_traceback_only_in_the_private_folder(tmp_path):
    stage = tmp_path / 'stage'
    shutil.copytree(job.HERE, stage, ignore=shutil.ignore_patterns('__pycache__'))
    (stage / 'site.json').write_text(json.dumps({'harbor': 'unused'}))  # no tasks_dir: fails
    product, public, private = [tmp_path / name for name in ('product', 'public', 'private')]
    for folder in (product, public, private):
        folder.mkdir()
    proc = subprocess.run([sys.executable, '-B', str(stage / 'score.py')], env=dict(PATH=os.environ['PATH'],
        HB_PRODUCT=str(product), HB_TASK='t1', HB_OUT=str(public), HB_PRIVATE_SCORE=str(private)),
        cwd=stage, capture_output=True, timeout=5)
    assert proc.returncode == 1 and not list(public.iterdir())
    assert proc.stderr == b'scoring did not complete; inspect the private scoring directory\n'
    error = (private / 'error.txt').read_text()
    assert error.startswith('Traceback') and "KeyError: 'tasks_dir'" in error
