import json
import tomllib
from pathlib import Path

import pytest

from harness_builder import cli
from test_simple import signoff, install_harbor_stub


@pytest.fixture
def operator(monkeypatch, capsys, tmp_path):
    monkeypatch.chdir(tmp_path)
    monkeypatch.setattr('builtins.input', lambda *_: pytest.fail('unexpected confirmation'))
    def run(*args, code=0):
        assert cli.main(['--json', *args]) == code
        row = json.loads(capsys.readouterr().out)
        assert row['schema_version'] == 1 and row['stage'] and row['next_action']
        assert type(row['ready']) is bool and isinstance(row['issues'], list)
        return row
    return run


def test_no_rule_no_execution(operator, tmp_path):
    result = operator('init', code=1)
    assert result['issues'][0]['code'] == 'SCORING_RULE_REQUIRED'
    assert not (tmp_path / 'project.toml').exists()
    for command in ('go', 'results', 'status'):
        assert not operator(command, code=1)['ready']


def test_delegate_can_follow_json(operator, signoff, tmp_path, monkeypatch):
    install_harbor_stub(signoff, tmp_path)
    monkeypatch.chdir(signoff)
    assert operator('init')['next_action'] == 'plan'
    assert operator('status')['stage'] == operator('results')['stage'] == 'not_started'
    assert operator('try','a', code=1)['next_action'] == 'confirm_trial'
    assert operator('try','b', code=1)['issues']
    assert operator('plan')['next_action'] == 'test_evaluation'
    plan = operator('plan','--test')
    assert plan['ready'] and plan['next_action'] == 'confirm_plan'
    assert operator('go', code=1)['issues'][0]['code'] == 'PLAN_CONFIRMATION_REQUIRED'
    (signoff / 'grading/rules.md').write_text('Changed rule')
    changed = operator('go', '--accept-plan', plan['plan_id'], code=1)
    assert changed['issues'][0]['code'] == 'PLAN_CHANGED'
    assert not (signoff / 'state').exists()


def test_skill_is_host_only(signoff, monkeypatch, operator):
    text = (Path(__file__).parents[1] / 'skills/hb-operator/SKILL.md').read_text()
    assert 'SCORING_RULE_REQUIRED' in text and 'hb-host --json' in text
    assert 'hb deliver' not in text
    snippet = text.split('```toml\n')[1].split('```')[0]
    assert tomllib.loads(snippet)['format'] == 2
    (signoff / 'project.toml').write_text(snippet)
    monkeypatch.chdir(signoff)
    result = operator('plan')
    assert result['plan_id'], result['issues']
