import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time
import tomllib
from contextlib import nullcontext

import pytest

from harness_builder import cli, go, scenario, simple, tasks_check, window
from harness_builder.harness_repo import tree_hash
from test_operator_flow import operator
from test_simple import signoff
from test_tasks_check_run import HARBOR


@pytest.fixture
def tickets(operator, signoff, tmp_path, monkeypatch):
    root = tmp_path / 'support project'
    shutil.copytree(Path(simple.__file__).parent / 'examples/tickets', root)
    monkeypatch.chdir(root)
    monkeypatch.setenv('HB_SITE', str(signoff / 'site.toml'))
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'test-only')
    return root


def create(operator, monkeypatch, edit=lambda d: None, code=0, options=()):
    draft = operator('connect')['draft']
    draft['agent']['model'] = draft['developer']['model'] = 'example'
    draft['evaluation']['scores'] = [1, 0, 0]
    edit(draft)
    monkeypatch.setattr(sys, 'stdin', io.StringIO(json.dumps(draft)))
    return operator('connect', '--apply', *options, code=code)


def test_manual(tickets, monkeypatch, capsys):
    before = tree_hash(tickets)
    answers = iter(['example', '', '1 0 0', 'no', '', 'example', '', 'invalid', '1 1 0', '1 0 0', 'yes'])
    monkeypatch.setattr('builtins.input', lambda *_: next(answers))
    monkeypatch.setattr(sys.stdin, 'isatty', lambda: True)
    assert cli.main(['connect', '--apply']) == 0
    assert tree_hash(tickets) == before
    assert cli.main(['connect', '--apply']) == 0
    assert 'hb-host plan --test' in capsys.readouterr().out
    data = tomllib.loads((tickets / 'project.toml').read_text())
    assert data['agent']['env'] == dict(url='SUPPORT_BASE_URL', key='SUPPORT_KEY', model='SUPPORT_MODEL')
    assert data['materials']['paths'] == ['notes']
    assert data['tasks']['exam'] == ['H01', 'H02']


def test_discovery_uses_actual_env_reads_and_requires_scorer(tickets, operator):
    Path('route.py').write_text('''import os
unrelated = ['OLD_MODEL', 'OTHER_KEY', 'UNUSED_BASE_URL']
endpoint = os.getenv('APP_BASE_URL')
key = os.environ.get('APP_TOKEN')
model = os.environ['APP_MODEL']
raise RuntimeError('must not run on discovery')
''')
    assert operator('connect')['draft']['agent']['env'] == dict(url='APP_BASE_URL', key='APP_TOKEN', model='APP_MODEL')
    Path('score.py').write_text(' ')
    result = operator('connect', code=1)
    assert result['issues'][0]['code'] == 'SCORING_RULE_REQUIRED' and result['issues'][0]['requires_user']


def test_apply_rejects_embedded_deadline(tickets, operator, monkeypatch):
    create(operator, monkeypatch, lambda d: d.update(deadline=2000000000), code=1)
    assert not Path('project.toml').exists()


def test_approval_requires_validated_plan(tickets, operator, monkeypatch):
    create(operator, monkeypatch)
    preview = operator('plan')
    result = operator('go', '--accept-plan', preview['plan_id'], code=1)
    assert result['issues'][0]['code'] == 'VALIDATION_REQUIRED'
    assert not Path('task-check').exists() and not Path('state').exists()


def test_agent_paired(tickets, operator, monkeypatch, tmp_path):
    before = tree_hash(tickets)
    result = operator('connect')
    assert result['draft']['evaluation']['scores'] == []
    assert tree_hash(tickets) == before
    assert create(operator, monkeypatch)['created']
    preview = operator('plan')
    assert preview['program']['entry'] == 'route.py' and len(preview['checks']) == 4
    assert preview['materials'][0]['hash'] == tree_hash(tickets / 'notes')
    stage = simple.stage(tickets, tmp_path / 'stage')
    work = tmp_path / 'work'
    work.mkdir()
    for tid in preview['checks']:
        task = stage / 'tasks' / tid
        assert [p.name for p in (task / 'environment').iterdir()] == ['input.txt']
        assert simple.grade(task / 'tests', work) == 0
        for kind, expected in [('reference', 1), ('wrong', 0)]:
            target = work / 'result.json'
            shutil.copyfile(stage / f'private/{tid}/{kind}/artifacts/work/result.json', target)
            assert simple.grade(task / 'tests', work) == expected
            target.unlink()
    assert {p.name for p in (stage / 'runtime').iterdir()} == {'run', 'program.py'}
    subprocess.run([stage / 'runtime/run', '--version'], check=True)
    (tickets / 'score.py').write_text('print(0)')
    assert operator('plan')['plan_id'] != preview['plan_id']
    assert operator('go', '--accept-plan', preview['plan_id'], code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
    assert not (tickets / 'state').exists()


@pytest.mark.parametrize('case', ['missing', 'overlap', 'extra', 'link', 'duplicate', 'expose', 'tie'])
def test_paired_refuses_bad_inputs(tickets, operator, monkeypatch, case):
    def edit(d):
        label = tickets / 'answers/holdout/H01.json'
        if case == 'missing':
            label.unlink()
        if case == 'overlap':
            d['materials']['paths'] = ['answers']
        if case == 'extra':
            label.with_suffix('.txt').write_text('x')
        if case == 'link':
            (tickets / 'tickets/dev/other').symlink_to(label)
        if case == 'duplicate':
            shutil.copyfile('tickets/dev/D01.txt', 'tickets/holdout/H01.txt')
        if case == 'expose':
            d['agent']['editable'] = ['answers/holdout/H01.json']
        if case == 'tie':
            d['evaluation']['scores'] = [1, 1, 0]
    assert create(operator, monkeypatch, edit, code=1)['issues']
    assert not (tickets / 'project.toml').exists()


def install_stub(tmp_path, entry='/run'):
    harbor = tmp_path / 'harbor'
    stub = (HARBOR.replace('inputs/work/answer', 'inputs/work/result.json')
            .replace("answer == 'correct'", "json.loads(answer).get('queue') in ('PAY','ORD','LOG','INV')")
            .replace('else 0.75', 'else 1').replace('score = 0.25', 'score = 0')
            .replace("default_user = 'worker'", 'default_user = None')
            .replace("args[-1] == 'worker'", "args[-1] == ''")
            .replace('/bin/dsh', entry))
    harbor.write_text(f'#!{sys.executable}\nimport sys\nif sys.argv[1:] == ["--version"]: print("0.24.0"); sys.exit()\n{stub}')
    harbor.chmod(0o755)
    site = Path(os.environ['HB_SITE'])
    site.write_text(site.read_text().replace('/usr/bin/true', str(harbor)))


@pytest.mark.parametrize('direct', [False, True])
def test_server_acceptance_is_isolated(tickets, tmp_path, direct):
    from project_support import make_runtime
    install_stub(tmp_path, '/bin/claude' if direct else '/run')
    docker = tmp_path / 'docker'
    docker.write_text('#!/bin/sh\ncase "$1" in info|compose|image|ps) exit 0;; *) exit 9;; esac\n')
    docker.chmod(0o755)
    make_runtime(tmp_path / 'existing/claude-code', 'claude-code')
    site = Path(os.environ['HB_SITE'])
    before = site.read_bytes()
    env = dict(os.environ, HOME=str(tmp_path), PATH=f'{tmp_path}:{os.environ["PATH"]}',
               ANTHROPIC_AUTH_TOKEN='test-only', ANTHROPIC_BASE_URL='https://example.invalid')
    script = Path(__file__).resolve().parents[1] / 'tools/verify_program.py'
    result = subprocess.run([sys.executable, script, '--runtime-dir', tmp_path / 'existing',
                             *(['--no-program'] if direct else [])],
                            env=env, capture_output=True, text=True, timeout=60)
    assert result.returncode == 0, (result.stdout, result.stderr)
    assert 'PASS: 4/4' in result.stdout and site.read_bytes() == before
    assert not (tickets / 'project.toml').exists()


def test_verify_all(tickets, operator, monkeypatch, tmp_path):
    install_stub(tmp_path)
    create(operator, monkeypatch)
    plan = operator('plan', '--test')
    assert plan['launch_ready'] and plan['validation']['covered'] == ['D01', 'D02', 'H01', 'H02']
    assert operator('go', code=1)['next_action'] == 'confirm_plan'
    assert not (tickets / 'state').exists()


@pytest.mark.parametrize('damage', [False, True])
def test_resume_only_verified_cases(tickets, operator, monkeypatch, tmp_path, damage):
    install_stub(tmp_path)
    create(operator, monkeypatch)
    run = tasks_check._run
    calls = []

    def interrupt(config, dest, row, *args):
        calls.append(row['id'])
        if len(calls) == 2:
            raise KeyboardInterrupt
        run(config, dest, row, *args)

    monkeypatch.setattr(tasks_check, '_run', interrupt)
    progress = operator('plan', '--test', code=130)['validation_progress']
    assert progress['reported'] == 1
    if damage:
        (Path(progress['directory']) / 'D01/result.json').write_text('{}')
    assert not operator('plan', code=1)['ready']
    result = operator('plan', '--test')
    assert result['ready'] and calls.count('D01') == (2 if damage else 1)
    assert result['validation'].get('resumed', []) == ([] if damage else ['D01'])


def test_expired_deadline_never_resets(tickets, operator, monkeypatch):
    create(operator, monkeypatch, options=['--time-limit', '30m'])
    plan = operator('plan')
    until = tomllib.loads(Path('project.toml').read_text())['deadline']
    assert 1790 < until - time.time() <= 1800
    monkeypatch.setattr(time, 'time', lambda: until + 1)
    for args in [('plan', '--test'), ('go', '--accept-plan', plan['plan_id'])]:
        assert operator(*args, code=124)['issues'][0]['code'] == 'TIME_LIMIT'
    assert operator('plan', code=1)['issues'][0]['code'] == 'TIME_LIMIT'
    assert not Path('task-check').exists() and not Path('state').exists()


def test_timer_interrupts_and_cleans_up():
    with pytest.raises(window.Expired), window.enforce(int(time.time()) + 1):
        time.sleep(2)
    assert window.signal.getitimer(window.signal.ITIMER_REAL)[0] == 0
    assert window.remaining_seconds() is None


def test_running_worker_bounded_by_project_window(tmp_path, monkeypatch):
    monkeypatch.setattr(window, 'remaining_seconds', lambda: 0.15)
    options = dict(cwd=tmp_path, env={}, logs=tmp_path, name='worker', timeout=60)
    result = scenario.call([sys.executable, '-c', 'import time; time.sleep(10)'], **options)
    assert result.timed_out and result.seconds < 3
    monkeypatch.setattr(window, 'remaining_seconds', lambda: 0)
    with pytest.raises(scenario.ScenarioError, match='TIME_LIMIT'):
        scenario.call(['not-executed'], **options)


@pytest.mark.parametrize('individual,numbered', [(True, False), (False, False), (True, True)])
def test_end_to_end(tickets, operator, monkeypatch, tmp_path, individual, numbered):
    install_stub(tmp_path)
    monkeypatch.setattr(cli, '_gateway', lambda _: nullcontext())
    monkeypatch.setattr(go.check, 'sandbox_probe', lambda *_: (True, {}))
    monkeypatch.setattr(go.DevSession, 'exhausted', lambda self: None)
    # Exercise the generated launcher and the original CLI scorer without network access.
    (tickets / 'route.py').write_text('''import os, pathlib, sys
assert os.environ['SUPPORT_KEY'] == 'local-gateway'
assert os.environ['SUPPORT_BASE_URL'] == 'http://localhost' and os.environ['SUPPORT_MODEL'] == 'example'
assert pathlib.Path(sys.argv[2]).read_text()
pathlib.Path(sys.argv[3]).write_text('{}')
''')

    def call(self, name, args, logs, timeout, env):
        tid = env.get('HB_TASK', 'D01')
        assert tid in ('D01', 'D02')
        task = self.root / 'tasks' / tid
        if name == 'run':
            work = Path(env['HB_OUT'])
            shutil.copyfile(task / 'environment/input.txt', work / 'input.txt')
            subprocess.run([self.root.parent / 'runtimes/solver/run', Path(env['HB_HARNESS']) / 'prompt.txt'],
                           cwd=work, check=True, env=dict(PATH=os.environ['PATH'], HB_MODEL_KEY='local-gateway',
                                                        HB_MODEL='example', HB_MODEL_URL='http://localhost'))
        elif name == 'score':
            score = simple.grade(task / 'tests', Path(env['HB_PRODUCT']))
            (Path(env['HB_OUT']) / 'score.json').write_text(json.dumps({'score': score}))
        return scenario.CommandResult((name,), 0, False, '2026-12-15', .01, logs / 'out', logs / 'err')

    def develop(self):
        lay = self.prepare()
        assert not (lay.tasks / 'H01').exists() and not (lay.tasks / 'D01/tests').exists()
        folder = lay.workspace / 'harness'
        (folder / 'prompt.txt').write_text('candidate')
        meta = self.state.repo.save(folder)
        self.state.ledger.append('delivery_designated', version=meta['version'], hash=meta['hash'])
        return {'session': 's1', 'agent_result': {'timed_out': False}, 'usage': {'requests': 1}}

    monkeypatch.setattr(scenario.Scenario, '_call', call)
    monkeypatch.setattr(go.DevSession, 'run', develop)
    def material(draft):
        if individual:
            draft['materials']['paths'] = [str(next(Path('notes').iterdir()))]
    create(operator, monkeypatch, material, options=['--time-limit', '30m'])
    plan = operator('optimize' if numbered else 'plan', '--test')
    launch = ['optimize', '--foreground'] if numbered else ['go']
    operator(*launch, '--accept-plan', plan['plan_id'])
    result = operator('results')
    assert result['stage'] == 'delivered' and not result['exams']
    if numbered:
        assert operator('results', '--list')['experiments'][0]['stage'] == 'delivered'
        assert operator('optimize', '--resume', '000001', code=1)['issues'][0]['code'] == 'ALREADY_DELIVERED'
        assert cli.main(['export', 'copy', '--experiment', '000001']) == 0
        assert (Path('copy') / 'harness/prompt.txt').read_text() == 'candidate'
    assert (Path(result['output']) / 'harness/prompt.txt').read_text() == 'candidate'
    assert Path('prompt.txt').read_text() != 'candidate'
