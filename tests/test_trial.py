import json
import shutil
import tomllib

import pytest

from harness_builder import cli, planning, project, task_toml, trial
from harness_builder.harness_repo import tree_hash
from test_simple import signoff


def test_conflict_sources_and_groups():
    seen = [{'source': 'a', 'digest': 'd1', 'group': 'g1'}]
    assert trial.conflicts(seen, {'source': 'b', 'digest': 'd1', 'group': None})
    assert trial.conflicts(seen, {'source': 'b', 'digest': 'd2', 'group': 'g1'})
    assert trial.conflicts(seen, {'source': 'a', 'digest': 'd2', 'group': None})
    assert not trial.conflicts(seen, {'source': 'c', 'digest': 'd2', 'group': None})


@pytest.fixture
def single(signoff, monkeypatch):
    monkeypatch.chdir(signoff)
    path = signoff / 'project.toml'
    data = tomllib.loads(path.read_text())
    data['tasks']['exam'] = []
    path.write_text(task_toml.dump_toml(data))
    (signoff / 'cases/b').rename(signoff / 'unused')
    return signoff


def test_single_trial_is_explicit_and_never_formal(single, monkeypatch, capsys):
    before = tree_hash(single)
    assert cli.main(['--json', 'try', 'a']) == 1
    proposal = json.loads(capsys.readouterr().out)
    assert proposal['runs'] == 1 and proposal['budget']['requests'] > 0
    assert before == tree_hash(single)
    with pytest.raises(project.ConfigError):
        project.load_project()
    seen = []
    def execute(state, tid):
        assert state.scenario.exam == () and state.scenario.practice == ('a',)
        assert trial.read(single)[0]['source'] == 'cases/a'
        seen.append(tid)
        return {'score': 1, 'usage': {'requests': 1}, 'invalid': {'verdict': 'valid'}}
    monkeypatch.setattr(trial, '_execute', execute)
    assert cli.main(['--json', 'try', 'a', '--accept-plan', proposal['plan_id']]) == 0
    result = json.loads(capsys.readouterr().out)
    assert result['next_action'] == 'add_independent_cases' and result['score'] == 1
    assert seen == ['a'] and not (single / 'state').exists()
    assert cli.main(['--json', 'try', 'a', '--accept-plan', proposal['plan_id']]) == 1
    assert seen == ['a']


def test_abort_persists_before_exposure_and_excludes_copies(single, monkeypatch, capsys):
    assert cli.main(['--json', 'try', 'a']) == 1
    pid = json.loads(capsys.readouterr().out)['plan_id']
    def interrupt(state, tid):
        assert trial.read(single)
        raise KeyboardInterrupt
    monkeypatch.setattr(trial, '_execute', interrupt)
    assert cli.main(['--json', 'try', 'a', '--accept-plan', pid]) == 1
    assert len(trial.read(single)) == 1
    shutil.copytree(single / 'cases/a', single / 'cases/c')
    path = single / 'project.toml'
    data = tomllib.loads(path.read_text())
    data['tasks']['exam'] = ['c']
    path.write_text(task_toml.dump_toml(data))
    assert planning.preview(single, None)['issues'][0]['code'] == 'EXAM_EXPOSED'
    (single / 'cases/c/instruction.md').write_text('Different question')
    data['tasks']['groups'] = {'a': 'g', 'c': 'g'}
    path.write_text(task_toml.dump_toml(data))
    assert planning.preview(single, None)['issues'][0]['code'] == 'EXAM_EXPOSED'


def test_protected_exam_and_siblings_never_start(signoff, monkeypatch, capsys):
    monkeypatch.chdir(signoff)
    assert cli.main(['--json', 'try', 'b']) == 1
    assert 'reserved' in capsys.readouterr().err
    path = signoff / 'project.toml'
    data = tomllib.loads(path.read_text())
    data['tasks']['groups'] = {'a': 'g', 'b': 'g'}
    path.write_text(task_toml.dump_toml(data))
    assert cli.main(['--json', 'try', 'a']) == 1
    assert 'reserved' in capsys.readouterr().err
    assert not (signoff / '.hb').exists()


def test_registration_failure_blocks_execution(single, monkeypatch, capsys):
    assert cli.main(['--json', 'try', 'a']) == 1
    pid = json.loads(capsys.readouterr().out)['plan_id']
    monkeypatch.setattr(trial, '_execute', lambda *_: pytest.fail('disclosed before durable log'))
    def fail(*args):
        raise OSError('disk full')
    monkeypatch.setattr(trial, '_register', fail)
    assert cli.main(['--json', 'try', 'a', '--accept-plan', pid]) == 1
    assert 'disk full' in capsys.readouterr().err


def test_locked_exam_stays_reserved_after_edit(single):
    from harness_builder.split_lock import split_hash
    split = {'exam': ['a'], 'practice': ['b'], 'groups': {'a':'a', 'b':'b'}}
    (single / 'state').mkdir()
    (single / 'state/split.lock.json').write_text(json.dumps({'split':split, 'hash':split_hash(split)}))
    with pytest.raises(project.ConfigError, match='reserved'):
        trial._proposal(single, None, 'a')


def test_native_trial_uses_only_the_selected_task(signoff, capsys, monkeypatch):
    root = signoff
    monkeypatch.chdir(root)
    site = root / 'site.toml'
    capsys.readouterr()
    args = ['--site', str(site), '--json', 'try', 'a']
    assert cli.main(args) == 1
    proposal = json.loads(capsys.readouterr().out)
    def execute(state, tid):
        assert list(state.scenario.tasks) == [tid] and state.scenario.exam == ()
        return {'score': 0, 'usage': {}, 'invalid': {'verdict': 'valid'}}
    monkeypatch.setattr(trial, '_execute', execute)
    assert cli.main([*args, '--accept-plan', proposal['plan_id']]) == 0
    assert json.loads(capsys.readouterr().out)['next_action'] == 'plan'
    assert not (root / 'state').exists()
