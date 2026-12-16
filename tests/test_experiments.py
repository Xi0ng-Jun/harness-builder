from contextlib import nullcontext
from pathlib import Path
import sys
import time

import pytest

from harness_builder import cli, experiments, window
from harness_builder.ledger import Ledger
from test_operator_flow import operator
from test_simple import install_harbor_stub, signoff


@pytest.fixture
def expired(operator, signoff, tmp_path, monkeypatch):
    monkeypatch.chdir(signoff)
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'test-only')
    install_harbor_stub(signoff, tmp_path)
    project = Path('project.toml')
    project.write_text('deadline = 1\n' + project.read_text())
    return project


def test_new_and_resume_do_not_reset_old_window(expired, operator, monkeypatch):
    before = expired.read_bytes()
    assert operator('plan', code=1)['next_action'] == 'review_budget'
    before_test = operator('optimize', code=1)
    assert not before_test['ready'] and 'optimize --test' in before_test['issues'][0]['message']
    preview = operator('optimize', '--test')
    assert preview['launch_ready'] and preview['budget']['developer']['seconds'] == 1800
    assert not Path('.hb').exists()
    assert operator('optimize', '--time-limit', '1h')['plan_id'] != preview['plan_id']
    assert operator('optimize', '--accept-plan', 'wrong', code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
    runs = []
    monkeypatch.setattr(cli, '_gateway', lambda s: nullcontext())

    def run(state, *args, **kwargs):
        state.revalidate()
        assert state.scenario.limits['dev_seconds'] == 1800
        assert window.remaining_seconds() <= 1800
        runs.append(state.root)
        return 0, {'reached': True}

    monkeypatch.setattr(cli.go, 'run', run)
    def launch(plan, *args):
        return operator('optimize', *args, '--foreground', '--accept-plan', plan['plan_id'])
    launch(preview)
    saved = experiments._saved(runs[0])
    assert operator('optimize', '--accept-plan', preview['plan_id'], code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
    assert time.time() < saved['deadline'] <= time.time() + 1800
    assert not Path('state').exists() and expired.read_bytes() == before
    launch(preview, '--resume', '000001')
    assert experiments._saved(runs[1]) == saved
    assert operator('results')['stage'] == 'not_nominated'
    assert operator('status', '000001')['stage'] == 'not_nominated'
    assert operator('optimize', '--resume', '000001', '--time-limit', '2h', code=1)['issues']
    second = operator('optimize')
    assert second['plan_id'] != preview['plan_id'] and second['validation'] == preview['validation']
    launch(second)
    assert runs[0] == runs[1] != runs[2]
    assert [r['id'] for r in operator('results', '--list')['experiments']] == ['000002', '000001']
    Path('config.json').write_text('{"changed":true}')
    changed = operator('optimize', '--resume', '000001', code=1)
    assert changed['issues'][0]['code'] == 'PLAN_CHANGED'
    assert operator('plan', code=1)['next_action'] == 'review_budget'


def test_detached_child_is_a_resume_with_the_same_approval(expired, operator, monkeypatch):
    plan = operator('optimize', '--test', '--time-limit', '10m', '--development-time', '2m')
    assert plan['budget']['developer']['seconds'] == 120
    def detach(state, args, target):
        assert args[-5:] == ['--resume', '000001', '--foreground', '--accept-plan', plan['plan_id']]
        assert experiments._saved(state)['experiment']['seconds'] == 600
        return 0, {'detached': True, 'target': target}
    monkeypatch.setattr(cli.go, 'detach', detach)
    result = operator('optimize', '--time-limit', '10m', '--development-time', '2m',
                      '--accept-plan', plan['plan_id'])
    assert result['detached'] and result['experiment']['id'] == '000001'
    monkeypatch.setattr(time, 'time', lambda: 20000000000)
    assert operator('optimize', '--resume', '000001', code=1)['issues'][0]['code'] == 'TIME_LIMIT'


def test_decline_after_validation_creates_no_run(expired, capsys, monkeypatch):
    answers = iter(['y', 'n'])
    monkeypatch.setattr(sys.stdin, 'isatty', lambda: True)
    monkeypatch.setattr('builtins.input', lambda *_: next(answers))
    assert cli.main(['optimize']) == 0
    assert 'Not started' in capsys.readouterr().out
    assert not Path('.hb').exists()
    assert Path('task-check').exists()


def test_aborted_setup_has_a_readable_status(expired, operator, monkeypatch):
    preview = operator('optimize', '--test')
    def stop(ns):
        raise OSError('preparation stopped')
    monkeypatch.setattr(cli, '_go', stop)
    operator('optimize', '--accept-plan', preview['plan_id'], code=1)
    assert operator('status')['stage'] == 'preparation_incomplete'
    assert operator('results', '000001')['next_action'] == 'resume'
    assert operator('results', '--list', '000001', code=1)['issues']


def test_real_detached_cli_preserves_approval_and_reports_stop(expired, operator, tmp_path, monkeypatch):
    # Run real argparse, freeze, detached child and locks. Stop at the container boundary.
    hooks = tmp_path / 'hooks'
    hooks.mkdir()
    (hooks / 'sitecustomize.py').write_text('''from harness_builder import go, cli
from contextlib import nullcontext
import time
cli._gateway = lambda _: nullcontext()
def offline(state, *args, **kwargs):
    time.sleep(.3)
    return {"ok": False, "check": "c0001"}
go.check.run = offline
''')
    monkeypatch.setenv('PYTHONPATH', str(hooks))
    preview = operator('optimize', '--test')
    launched = operator('optimize', '--accept-plan', preview['plan_id'])
    state = experiments.location('000001')
    assert launched['detached'] and Path(launched['log']) == state / 'go.log'
    until = time.monotonic() + 10
    while time.monotonic() < until and experiments.holder(state, experiments.GO_NAME):
        time.sleep(.05)
    result = operator('results', '000001')
    assert result['outcome']['reason'] and result['outcome']['deadline'] == launched['deadline'], Path(launched['log']).read_text()
    ledger = Ledger(state / 'ledger')
    assert len(ledger.entries('experiment_started')) == 1
    assert ledger.last('plan_accepted')['data']['plan_id'] == preview['plan_id']
    assert not result['exams'] and result['next_action'] == 'resume'


def test_reject_conflicting_or_unsafe_experiment(expired, operator, monkeypatch):
    assert operator('optimize', '--development-time', '2h', code=1)['issues']
    assert operator('results', '../state', code=1)['issues']
    Path('.hb').symlink_to(Path.cwd().parent)
    assert operator('optimize', code=1)['issues']
    monkeypatch.setenv('HB_INTAKE_DEADLINE', str(int(time.time()) + 90))
    assert operator('optimize', code=1)['issues'][0]['code'] == 'INTAKE_ONLY'
