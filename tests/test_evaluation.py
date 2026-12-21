"""Exercise real native qualification and replay on the trusted local file program."""
import json
from pathlib import Path

import pytest

from harness_builder import bank, cli, simple, tasks_check
from harness_builder.harness_repo import tree_hash
from test_simple import signoff


@pytest.fixture
def qualifying(signoff, monkeypatch):
    monkeypatch.chdir(signoff)
    return signoff, signoff / 'site.toml'


def read_plan(site, capsys, *args, code=0):
    assert cli.main(['--site', str(site), '--json', 'plan', *args]) == code
    output = capsys.readouterr()
    assert not output.err
    return json.loads(output.out)


def test_qualification_is_private_and_reusable(qualifying, capsys, monkeypatch):
    root, site = qualifying
    def forbidden(*args, **kwargs):
        pytest.fail('used the formal execution path')
    for obj, key in ((cli, '_gateway'), (cli, '_open'), (bank, 'record_use')):
        monkeypatch.setattr(obj, key, forbidden)
    before = read_plan(site, capsys)
    assert before['check_samples']['a']['expected']['wrong'] == 0
    assert before['not_selected'] == ['b']
    assert before['scoring']['field'] == 'score.json:score'
    result = read_plan(site, capsys, '--test')
    assert result['ready'] and result['next_action'] == 'confirm_plan'
    assert result['plan_id'] == before['plan_id']
    record = result['validation']
    assert record['covered'] == ['a'] and record['untested'] == ['b']
    row, = record['tasks']
    assert row['reference'] == row['replay'] == 1 and row['wrong'] == 0 and row['nop'] == 0
    assert row['product'] == 'ok' and row['expected']['wrong'] == 0
    assert not (root / 'scenario').exists() and not (root / 'state').exists()
    snapshot = tree_hash(root)
    assert read_plan(site, capsys) == result
    exam = read_plan(site, capsys, '--exam', code=1)
    assert not exam['ready'] and exam['issues'][0]['code'] == 'CONFIG_INVALID'
    assert tree_hash(root) == snapshot
    (root / 'private/bad/signoff.json').write_text('{"value":11,"over":true}')
    assert not read_plan(site, capsys)['ready']
    (root / 'private/bad/signoff.json').write_text('{"value":11,"over":false}')
    (root / 'cases/b/private/limit').write_text('new verifier')
    assert not read_plan(site, capsys)['ready']


def test_wrong_product_tying_reference_cannot_pass(qualifying, capsys):
    root, site = qualifying
    wrong = root / 'private/bad/signoff.json'
    wrong.write_text('{"value":11,"over":true}')
    result = read_plan(site, capsys, '--test', code=1)
    assert not result['ready'] and result['issues'][0]['code'] == 'VALIDATION_FAILED'
    row, = result['validation']['tasks']
    assert row['step'] == 'wrong' and row['wrong'] == 1 and row['expected']['wrong'] == 0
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
    cfg.write_text(cfg.read_text().replace('score = 1\nwrong_score', 'score = 0.75\nwrong_score'))
    result = read_plan(site, capsys, '--test', code=1)
    row, = result['validation']['tasks']
    assert row['step'] == 'reference' and row['expected']['reference'] == .75
    assert row['reference'] == 1 and not result['ready']


def test_different_verifier_needs_own_sample(qualifying, capsys, monkeypatch, tmp_path):
    root, site = qualifying
    (root / 'cases/b/private/limit').write_text('different verifier')
    stage = simple.stage(root, tmp_path / 'stage', site=site)
    monkeypatch.chdir(stage)
    result = read_plan(stage / 'site.toml', capsys, '--test', code=1)
    assert not result['ready'] and result['issues'][0]['code'] == 'REFERENCE_REQUIRED'


def test_interruption_and_damaged_evidence_fail_closed(qualifying, capsys, monkeypatch):
    root, site = qualifying
    result = read_plan(site, capsys, '--test')
    assert result['ready']
    evidence = Path(result['validation']['directory']) / 'a/result.json'
    evidence.write_text(json.dumps({'passed': True}))
    assert not read_plan(site, capsys, code=1)['ready']
    assert read_plan(site, capsys, '--test')['ready']
    def interrupt(*args, **kwargs):
        raise KeyboardInterrupt
    monkeypatch.setattr(tasks_check, '_run', interrupt)
    assert cli.main(['--site', str(site), 'plan', '--test']) == 130
    output = capsys.readouterr()
    assert '1/1 a' in output.err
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
    assert progress['last_task'] == 'a' and progress['last_step'] == 'replay'
    assert progress['reported'] == 0 and progress['total'] == 1
    assert Path(progress['directory']).parent == root / 'task-check'
    before = tree_hash(root)
    pending = read_plan(site, capsys, code=1)
    assert pending['validation_progress'] == progress
    assert tree_hash(root) == before
