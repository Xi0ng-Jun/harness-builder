"""Preview projects without opening the formal experiment."""
import json
import shutil
import socket
import subprocess

import pytest

from harness_builder import bank, cli, setup, simple
from harness_builder.harness_repo import tree_hash
from project_support import call
from test_simple import signoff


def test_project_starts_without_formal_state(signoff, tmp_path, monkeypatch):
    stage = simple.stage(signoff, tmp_path / 'staged')
    monkeypatch.chdir(stage)
    site = stage / 'site.toml'
    assert not (stage / 'state').exists()
    assert not (stage / 'scenario').exists()
    assert cli.main(['--site', str(site), 'setup']) == 0
    assert (stage / 'scenario/scenario.json').is_file()


def read_plan(site, capsys, *args, code=0):
    assert call(site, '--json', 'plan', *args) == code
    output = capsys.readouterr()
    assert not output.err
    return json.loads(output.out)


@pytest.mark.parametrize('existing', [False, True])
def test_preview_is_read_only(signoff, monkeypatch, capsys, existing):
    root, site = signoff, signoff / 'site.toml'
    monkeypatch.chdir(root)
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'must-not-print')
    if existing:
        (root / 'state/ledger').mkdir(parents=True)
        (root / 'state/ledger/ledger.jsonl').write_text('preserve this\n')
    before = tree_hash(root.parent)

    def forbidden(*args, **kwargs):
        pytest.fail('preview attempted to run code, start the state or register use')

    for obj, name in [(cli, '_open'), (setup, 'setup'), (bank, 'record_use'),
                      (subprocess, 'Popen'), (socket, 'create_connection')]:
        monkeypatch.setattr(obj, name, forbidden)
    plan = read_plan(site, capsys)
    assert plan == read_plan(site, capsys)
    assert not plan['ready'] and plan['next_action'] == 'test_evaluation'
    assert plan['method'] == 'default' and plan['method_id']
    assert len(plan['evaluation_id']) == len(plan['plan_id']) == 64
    assert 'must-not-print' not in json.dumps(plan)
    assert plan['budget']['developer']['requests'] == 200
    assert plan['budget']['baseline'] == {'runs': 1, 'max_runs': 2}
    assert plan['target'] == 'deliver'
    assert plan['isolation'] is False and plan['scope']['sandbox'] == 'trusted-native'
    assert 'TRUSTED NATIVE' in plan['warning']
    assert call(site, 'plan') == 0
    text = capsys.readouterr().out
    assert plan['plan_id'] in text and 'default' in text and '200' in text
    assert tree_hash(root.parent) == before


def test_effective_inputs_and_authorization(signoff, capsys, tmp_path, monkeypatch):
    root, site = signoff, signoff / 'site.toml'
    monkeypatch.chdir(root)
    cfg = root / 'project.toml'
    first = read_plan(site, capsys)
    develop = read_plan(site, capsys, '--until', 'develop')
    assert first['plan_id'] != develop['plan_id']
    assert first['evaluation_id'] == develop['evaluation_id']
    assert develop['target'] == 'develop'
    cfg.write_text(cfg.read_text().replace('requests = 200', 'requests = 100'))
    limited = read_plan(site, capsys)
    assert limited['plan_id'] != first['plan_id']
    assert limited['evaluation_id'] == first['evaluation_id']
    assert limited['budget']['developer']['requests'] == 100
    for path, content in [('grading/grade.py', 'print(0)\n'),
                          ('cases/b/private/limit', '9'),
                          ('cases/b/instruction.md', 'Check b changed')]:
        (root / path).write_text(content)
        changed = read_plan(site, capsys)
        assert changed['evaluation_id'] != limited['evaluation_id']
        assert changed['plan_id'] != limited['plan_id']
        limited = changed
    notes = tmp_path / 'reviewed-material'
    notes.mkdir()
    (notes / 'note.md').write_text('reviewed material')
    changed = read_plan(site, capsys, '--materials', str(notes))
    assert changed['plan_id'] != limited['plan_id']
    assert changed['evaluation_id'] == limited['evaluation_id']


def test_unresolved_inputs_have_no_approvable_id(signoff, capsys, monkeypatch):
    root, site = signoff, signoff / 'site.toml'
    monkeypatch.chdir(root)
    instruction = root / 'cases/b/instruction.md'
    instruction_text = instruction.read_text()
    instruction.unlink()
    plan = read_plan(site, capsys, code=1)
    assert plan['plan_id'] is None and plan['evaluation_id'] is None
    assert any('instruction.md' in issue['message'] for issue in plan['issues'])
    instruction.write_text(instruction_text)
    artifact = root / 'private/good/signoff.json'
    artifact_text = artifact.read_text()
    artifact.unlink()
    plan = read_plan(site, capsys, code=1)
    assert plan['plan_id'] is None and plan['evaluation_id'] is None
    assert any('signoff.json' in issue['message'] for issue in plan['issues'])
    artifact.write_text(artifact_text)
    assert not (root / 'state').exists()


def test_invalid_config_is_structured_and_does_not_print_credentials(signoff, capsys, monkeypatch):
    root, site = signoff, signoff / 'site.toml'
    monkeypatch.chdir(root)
    site.write_text(site.read_text().replace('HB_UPSTREAM_KEY', 'not-an-env-name'))
    plan = read_plan(site, capsys, code=1)
    assert not plan['ready'] and plan['issues'][0]['code'] == 'CONFIG_INVALID'
    assert 'not-an-env-name' not in json.dumps(plan)


def test_explicit_rules_and_validation_samples(signoff, capsys, monkeypatch):
    root, site = signoff, signoff / 'site.toml'
    monkeypatch.chdir(root)
    rule = root / 'grading/rules.md'
    rule_text = rule.read_text()
    rule.unlink()
    missing = read_plan(site, capsys, code=1)
    assert missing['plan_id'] is None
    rule.write_text(rule_text)
    first = read_plan(site, capsys)
    assert first['check_samples']['a']['expected'] == {'reference': 1, 'nop': 0, 'wrong': 0}
    wrong = root / 'private/bad/signoff.json'
    wrong.write_text(wrong.read_text() + '\n')
    second = read_plan(site, capsys)
    assert first['plan_id'] != second['plan_id']
    assert first['evaluation_id'] == second['evaluation_id']
    rule.write_text('Exact match with a signed receipt')
    assert read_plan(site, capsys)['evaluation_id'] != first['evaluation_id']


def test_trusted_native_refuses_blind_exam(signoff, capsys, monkeypatch):
    root, site = signoff, signoff / 'site.toml'
    monkeypatch.chdir(root)
    plan = read_plan(site, capsys, '--exam', code=1)
    assert plan['plan_id'] is None and plan['evaluation_id'] is None
    assert plan['issues'][0]['code'] == 'CONFIG_INVALID'
    assert 'Blind exams' in plan['issues'][0]['message']
    assert not (root / 'state').exists() and not (root / 'scenario').exists()
