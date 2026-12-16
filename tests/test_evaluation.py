"""Exercise real qualification and replay with the existing local Harbor stand-in."""
import json
from pathlib import Path
import sys

import pytest

from harness_builder import bank, cli, tasks_check
from harness_builder.harness_repo import tree_hash
from test_plan import read_plan
from test_tasks_check_run import HARBOR


@pytest.fixture
def qualifying(plannable, tmp_path):
    root, site = plannable
    harbor = tmp_path / 'harbor'
    harbor.write_text(f'#!{sys.executable}\n{HARBOR}')
    harbor.chmod(0o755)
    site.write_text(site.read_text().replace('/usr/bin/true', str(harbor)))
    for folder in (root / 'tasks').iterdir():
        (folder / 'task.toml').write_text('artifacts=["/work/answer"]\n[agent]\nuser="worker"\n')
        (folder / 'tests/canary').write_text('same verifier')
    (root / 'wrong/artifacts/work').mkdir(parents=True)
    (root / 'wrong/artifacts/work/answer').write_text('incorrect')
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text() + '''
[evaluation]
new_verifier = true
[evaluation.checks.example-practice]
score = 0.75
wrong = "wrong"
wrong_score = 0.25
empty_score = 0
''')
    return root, site


def test_qualification_is_private_and_reusable(qualifying, capsys, monkeypatch):
    root, site = qualifying
    def forbidden(*args, **kwargs):
        pytest.fail('used the formal execution path')
    for obj, key in ((cli, '_gateway'), (cli, '_open'), (bank, 'record_use')):
        monkeypatch.setattr(obj, key, forbidden)
    before = read_plan(site, capsys)
    assert before['check_samples']['example-practice']['expected']['wrong'] == 0.25
    assert before['not_selected'] == ['example-exam']
    assert before['scoring']['field'] == 'score.json:score'
    result = read_plan(site, capsys, '--test')
    assert result['ready'] and result['next_action'] == 'confirm_plan'
    assert result['plan_id'] == before['plan_id']
    record = result['validation']
    assert record['covered'] == ['example-practice'] and record['untested'] == ['example-exam']
    row, = record['tasks']
    assert row['reference'] == row['replay'] == .75 and row['wrong'] == .25 and row['nop'] == 0
    assert row['product'] == 'ok' and row['expected']['wrong'] == .25
    assert not (root / 'scenario').exists() and not (root / 'state').exists()
    snapshot = tree_hash(root)
    assert read_plan(site, capsys) == result
    assert read_plan(site, capsys, '--exam')['ready']
    assert tree_hash(root) == snapshot
    (root / 'wrong/artifacts/work/answer').write_text('different')
    assert not read_plan(site, capsys)['ready']
    (root / 'wrong/artifacts/work/answer').write_text('incorrect')
    (root / 'tasks/example-exam/tests/test.sh').write_text('new verifier')
    assert not read_plan(site, capsys)['ready']


def test_wrong_product_tying_reference_cannot_pass(qualifying, capsys):
    root, site = qualifying
    wrong = root / 'wrong/artifacts/work/answer'
    wrong.write_text('correct')
    result = read_plan(site, capsys, '--test', code=1)
    assert not result['ready'] and result['issues'][0]['code'] == 'VALIDATION_FAILED'
    row, = result['validation']['tasks']
    assert row['step'] == 'wrong' and row['wrong'] == .75 and row['expected']['wrong'] == .25
    assert Path(row['log']).exists()
    assert read_plan(site, capsys, code=1) == result
    wrong.unlink()
    assert not read_plan(site, capsys, code=1)['ready']
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text().split('wrong =')[0])
    assert read_plan(site, capsys, code=1)['plan_id'] is None


def test_reference_must_match_user_expectation(qualifying, capsys):
    root, site = qualifying
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text().replace('score = 0.75', 'score = 1'))
    result = read_plan(site, capsys, '--test', code=1)
    row, = result['validation']['tasks']
    assert row['step'] == 'reference' and row['expected']['reference'] == 1
    assert row['reference'] == .75 and not result['ready']


def test_different_verifier_needs_own_sample(qualifying, capsys):
    root, site = qualifying
    (root / 'tasks/example-exam/tests/test.sh').write_text('different')
    result = read_plan(site, capsys, '--test', code=1)
    assert not result['ready'] and result['issues'][0]['code'] == 'VALIDATION_COVERAGE'


def test_interruption_and_damaged_evidence_fail_closed(qualifying, capsys, monkeypatch):
    root, site = qualifying
    result = read_plan(site, capsys, '--test')
    assert result['ready']
    evidence = Path(result['validation']['directory']) / 'example-practice/result.json'
    evidence.write_text(json.dumps({'passed': True}))
    assert not read_plan(site, capsys, code=1)['ready']
    assert read_plan(site, capsys, '--test')['ready']
    def interrupt(*args, **kwargs):
        raise KeyboardInterrupt
    monkeypatch.setattr(tasks_check, '_run', interrupt)
    assert cli.main(['--site', str(site), 'plan', '--test']) == 130
    output = capsys.readouterr()
    assert '1/1 example-practice' in output.err
    assert 'interrupted' in output.out and 'Traceback' not in output.err
    pending = read_plan(site, capsys, code=1)
    assert not pending['ready'] and not pending['launch_ready']
    assert pending['issues'][0]['code'] == 'VALIDATION_INCOMPLETE'
    assert 'validation' not in pending


def test_interrupted_plan_reports_progress_without_disclosing_private_logs(qualifying, capsys, monkeypatch):
    root, site = qualifying

    def interrupt(config, dest, row, *args):
        folder = dest / row['id'] / 'replay'
        folder.mkdir(parents=True)
        (folder / 'score.log').write_text('private log data')
        raise KeyboardInterrupt

    monkeypatch.setattr(tasks_check, '_run', interrupt)
    result = read_plan(site, capsys, '--test', code=130)
    assert not result['ready'] and not result['launch_ready']
    assert result['issues'][0]['code'] == 'VALIDATION_INTERRUPTED'
    assert 'private log data' not in json.dumps(result)
    assert 'validation' not in result
    progress = result['validation_progress']
    assert progress['last_task'] == 'example-practice' and progress['last_step'] == 'replay'
    assert progress['reported'] == 0 and progress['total'] == 1
    assert Path(progress['directory']).parent == root / 'task-check'
    before = tree_hash(root)
    pending = read_plan(site, capsys, code=1)
    assert pending['validation_progress'] == progress
    assert tree_hash(root) == before
