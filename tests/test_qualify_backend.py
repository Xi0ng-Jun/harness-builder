"""Exercise the staged command with Harbor 0.24-shaped evidence; never call Docker."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

import pytest

from harness_builder.harbor.files import qualify


# Stub the Harbor CLI, not qualify.py/score.py. The version agent runs against an
# inspected, simulated environment, with only the expected exec calls supported.
HARBOR = '''
import asyncio, json, os, shlex, sys
from pathlib import Path
from types import SimpleNamespace
cfg = Path(sys.argv[3]); job = json.loads(cfg.read_bytes())
assert sys.argv[1:3] == ['run','--config']
assert not any(k.startswith(('HB_', 'DEEPSEEK_', 'ANTHROPIC_')) for k in os.environ)
assert job['n_attempts'] == 1 and job['retry']['max_retries'] == 0
task = Path(job['tasks'][0]['path']); case = task.name
jobdir = Path(job['jobs_dir']) / job['job_name']; trial = jobdir / 'trial'
logs = trial / 'agent'; logs.mkdir(parents=True)
phase = job['job_name'].split('-')[1]
service = json.loads((cfg.parent/'compose.yaml').read_bytes())['services']['main']
assert service['network_mode'] == 'none'
assert job['verifier']['disable'] == (phase == 'version')
assert not service['volumes'] or phase == 'version'
agent, = job['agents']; meta = {}; score = 0.75; failed = None
checks = dict.fromkeys(('network_none','not_privileged','required_mounts_readonly','only_expected_mounts'), True)
if phase in ('oracle','nop'):
    assert agent == {'name': phase}; name = phase
    if phase == 'oracle':
        artifacts = trial/'artifacts'; artifacts.mkdir()
        (artifacts/'answer').write_text('correct')
        row = dict(source='/work/answer', destination='artifacts/answer', status='ok')
        (artifacts/'manifest.json').write_text(json.dumps([] if case == 'missing' else [row]))
        if case == 'exit': (logs/'exit-code.txt').write_text('7')
    else:
        score = 0.75 if case == 'tie' else float('nan') if case == 'nan' else 0
        failed = {'exception_message': 'PRIVATE'} if case == 'trial-error' else None
elif phase == 'score':
    assert agent['import_path'] == 'score_agent:SubmissionAgent'; name = 'hb-submission'
    assert (cfg.parent/'inputs/work/answer').read_text() == 'correct'
    meta = {'restored': 1 if case != 'not-restored' else 0}
    score = 0.5 if case == 'drift' else 0.75
    (cfg.parent/'isolation.json').write_text(json.dumps(checks))
else:
    assert phase == 'version' and agent['import_path'] == 'version_agent:VersionAgent'
    name = 'hb-version'; vol, = service['volumes']; src,dst,mode = vol.rsplit(':',2)
    assert Path(src).name == 'a'*64 and dst == '/opt/hb/product' and mode == 'ro'
    sys.modules['harbor.agents.base'] = SimpleNamespace(BaseAgent=object)
    import isolation, version_agent
    def docker(args, **kwargs):
        if args[:2] == ['docker','ps']: return 'stub'
        assert args == ['docker','inspect','stub']
        mounts = [dict(Source=src, Destination=dst, Type='bind', RW=case=='writable'),
                  dict(Source=str(trial/'artifacts/logs/artifacts'),Destination='/logs/artifacts',Type='bind',RW=True)]
        return json.dumps([dict(Mounts=mounts,HostConfig=dict(NetworkMode='none',Privileged=False))])
    isolation.subprocess.check_output = docker
    class Env:
        default_user = 'wrong' if case == 'user' else 'worker'
        async def exec(self, command, timeout_sec):
            args = shlex.split(command); assert args[0]=='exec' and timeout_sec > 0
            if args[1] == 'python3':
                assert args[2:5] == ['-I','-B','-c'] and args[-1] == self.default_user
                return SimpleNamespace(return_code=0,stdout='hb-python-ok')
            assert args[1:] == ['/opt/hb/product/bin/testing','--version']
            return SimpleNamespace(return_code=int(case=='broken'), stdout='private version' if case!='silent' else '', stderr='')
    ctx = SimpleNamespace(); a = version_agent.VersionAgent(); a.logs_dir = logs; env = Env()
    asyncio.run(a.setup(env)); asyncio.run(a.run('unused', env, ctx)); meta = ctx.metadata
stats = dict(n_completed_trials=1,n_errored_trials=int(case=='job-error'),n_cancelled_trials=0,
             n_retries=0,n_running_trials=0,n_pending_trials=0)
(jobdir/'result.json').write_text(json.dumps(dict(finished_at='now',n_total_trials=1,stats=stats)))
(trial/'result.json').write_text(json.dumps(dict(task_id={'path':str(task)},agent_info={'name':name},
    finished_at='now',trial_name='trial',exception_info=failed,agent_execution={'finished_at':'now'},
    verifier={'finished_at':'now'},verifier_result={'rewards':{'native':score}},agent_result={'metadata':meta})))
'''


def run_case(tmp, case, *, archive=None, compose=None):
    stage = shutil.copytree(qualify.HERE, tmp / 'stage', ignore=shutil.ignore_patterns('__pycache__'))
    task = stage / 'tasks' / case; task.mkdir(parents=True)
    (task / 'task.toml').write_text('artifacts=["/work/answer"]\n[agent]\nuser="worker"\n')
    if compose:
        (task / 'tests').mkdir(); (task / 'tests/docker-compose.yaml').write_text(compose)
    tools = tmp / 'bin'; tools.mkdir()
    for tool, body in [('harbor', HARBOR), ('docker', 'import sys; assert sys.argv[1] == "ps"')]:
        cmd = tools / tool; cmd.write_text(f'#!{sys.executable}\n' + body); cmd.chmod(0o755)
    runtime = tmp / ('a' * 64); runtime.mkdir()
    site = dict(harbor=str(tools / 'harbor'), tasks_dir='tasks', product_runtime=str(runtime),
                product_runtime_sha256=runtime.name, reward_key='native')
    (stage / 'site.json').write_text(json.dumps(site))
    (stage / 'scenario.json').write_text(json.dumps({'limits': {'run_seconds':10, 'score_seconds':10}}))
    (stage / 'product.json').write_text(json.dumps({'version_command':['/opt/hb/product/bin/testing','--version']}))
    out = tmp / 'private'; out.mkdir(mode=0o700)
    env = dict(PATH=str(tools), HB_TASK=case, HB_OUT=str(out), ANTHROPIC_API_KEY='secret')
    if archive is not None:
        product = tmp / 'saved'; answer = product / 'artifacts/work/answer'; answer.parent.mkdir(parents=True)
        answer.write_text('correct'); env.update(HB_REFERENCE_PRODUCT=str(product), HB_EXPECTED_SCORE=archive)
    proc = subprocess.run([sys.executable,'-B','qualify.py'], cwd=stage, env=env, timeout=20,
                          capture_output=True, text=True)
    summary = (out / 'qualification.json').read_text()
    assert all(s not in summary + proc.stderr + proc.stdout for s in ('private version','PRIVATE','secret',str(tmp)))
    return proc.returncode, json.loads(summary)


@pytest.mark.parametrize('archive', [None, '0.7500'])
def test_staged_qualification_roundtrip(tmp_path, archive):
    compose = ('services:\n  main:\n    build:\n      context: ..\n      dockerfile: tests/Dockerfile\n'
               '    network_mode: none\n    cap_drop:\n      - NET_RAW\n    security_opt:\n      - no-new-privileges:true\n')
    rc, result = run_case(tmp_path, 'normal', archive=archive, compose=compose)
    assert rc == 0 and result == dict(qualified=True, native_score_replay=0.75, product_launch='passed',
        oracle=0.75 if archive is None else 'saved_artifact', nop=0, **({'expected_score':0.75} if archive else {}))
    assert (tmp_path / 'private/oracle').exists() == (archive is None)


@pytest.mark.parametrize(('case','failed'), [
    ('missing','oracle'), ('exit','oracle'), ('job-error','oracle'), ('trial-error','nop'), ('nan','nop'),
    ('tie','nop'), ('drift','native_score_replay'), ('not-restored','native_score_replay'),
    ('broken','product_launch'), ('user','product_launch'), ('writable','product_launch'), ('silent','product_launch'),
])
def test_bad_or_incomplete_evidence_never_qualifies(tmp_path, case, failed):
    rc, result = run_case(tmp_path, case)
    assert rc and result['qualified'] is False and result['failed_at'] == failed


def test_rejects_rounded_archive(tmp_path):
    rc, result = run_case(tmp_path, 'saved', archive='0.75000000000000000001')
    assert rc and not result['qualified'] and result['failed_at'] == 'inputs'


def test_rejects_unapproved_mount_before_harbor(tmp_path):
    rc, result = run_case(tmp_path, 'compose', compose='services:\n  main:\n    volumes:\n      - /tmp:/inputs:ro\n')
    assert rc and not result['qualified'] and result['failed_at'] == 'inputs'
    assert not (tmp_path / 'private/oracle').exists()
