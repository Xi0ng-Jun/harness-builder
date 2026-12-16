import io
import json
import tomllib

import pytest

from harness_builder import cli, project
from harness_builder.harness_repo import tree_hash
from test_simple import install_harbor_stub, signoff
from test_operator_flow import operator
from test_product_flow import _install_products


@pytest.fixture
def app(signoff, monkeypatch, operator):
    monkeypatch.chdir(signoff)
    path = signoff / 'project.toml'
    data = tomllib.loads(path.read_text())
    path.unlink()
    return signoff, data


def test_discovery_is_read_only_and_does_not_decide(app, operator):
    root, _ = app
    (root / 'grading/other.md').write_text('private text')
    (root / 'grading/other.py').write_text('raise SystemExit(1)')
    (root / 'runtime/bin/linked').symlink_to(root / 'runtime/bin/signoff-bot')
    before = tree_hash(root)
    row = operator('connect')
    assert row['next_action'] == 'confirm_inputs' and not row['ready']
    assert row['cases'] == ['a', 'b']
    found = row['candidates']
    assert found['programs'] == ['bin/signoff-bot']
    assert found['rules'] == ['grading/other.md', 'grading/rules.md']
    assert found['graders'] == ['grade.py', 'other.py']
    assert found['samples'] == ['private/bad/signoff.json', 'private/good/signoff.json']
    assert 'private text' not in json.dumps(row)
    assert not row['draft']['evaluation']['rule'] and not row['draft']['agent']['editable']
    assert not row['draft']['tasks']['exam'] and not row['draft']['evaluation']['checks']
    assert row['sample_fields']['wrong_score'] is None
    assert tree_hash(root) == before


def test_rule_first_and_no_linked_inputs(app, operator):
    root, _ = app
    (root / 'grading').rename(root / 'elsewhere')
    (root / 'grading').symlink_to(root / 'elsewhere')
    row = operator('connect', code=1)
    assert row['next_action'] == 'request_scoring_rule'
    assert row['issues'][0]['requires_user'] and not row['candidates']['rules']


def test_mismatched_artifact_names_are_reported_before_questions(app, operator):
    root, _ = app
    (root / 'private/bad/signoff.json').rename(root / 'private/bad/other.json')
    row = operator('connect', code=1)
    assert not row['candidates']['artifacts']
    assert row['issues'][0]['path'] == 'evaluation.checks'


@pytest.mark.parametrize('problem', ['json', 'score', 'tie', 'wrong', 'split', 'editable', 'command', 'rule'])
def test_incomplete_never_publishes(app, operator, monkeypatch, problem):
    root, data = app
    if problem == 'score':
        del data['evaluation']['checks']['a']['wrong_score']
    elif problem == 'tie':
        data['evaluation']['checks']['a']['wrong_score'] = 1
    elif problem == 'wrong':
        (root / 'private/bad/signoff.json').unlink()
    elif problem == 'split':
        data['tasks']['exam'] = ['a']
    elif problem == 'editable':
        data['agent']['editable'] = ['private/']
    elif problem == 'command':
        data['agent']['command'] = ['bin/signoff-bot']
    elif problem == 'rule':
        (root / 'grading/rules.md').write_text(' ')
    before = tree_hash(root)
    monkeypatch.setattr(cli.sys, 'stdin', io.StringIO('{' if problem == 'json' else json.dumps(data)))
    row = operator('connect', '--apply', code=1)
    assert row['issues'] and not row['ready']
    if problem == 'tie':
        assert row['issues'][0]['code'] == 'SAMPLE_SCORES_INVALID'
        assert row['issues'][0]['requires_user']
    assert tree_hash(root) == before


def test_one_public_case_only_offers_trial(app, operator, monkeypatch):
    root, data = app
    data['tasks']['exam'] = []
    monkeypatch.setattr(cli.sys, 'stdin', io.StringIO(json.dumps(data)))
    row = operator('connect', '--apply')
    assert row['next_command'] == ['hb-host', 'try', 'a']
    assert operator('try', 'a', code=1)['next_action'] == 'confirm_trial'
    assert operator('plan', code=1)['issues'][0]['code'] == 'SPLIT_REQUIRED'
    assert not (root / '.hb').exists()


def test_existing_project_is_untouched(signoff, operator, monkeypatch):
    monkeypatch.chdir(signoff)
    before = tree_hash(signoff)
    assert operator('connect')['next_action'] == 'plan'
    assert operator('connect', '--apply', code=1)['issues'][0]['code'] == 'PROJECT_EXISTS'
    assert tree_hash(signoff) == before


def test_doctor_uses_file_adapter(signoff):
    rows = dict(project.doctor(project.load_site(signoff / 'site.toml'), project_dir=signoff))
    assert rows['project.toml'] is None


@pytest.mark.parametrize('confirm', ['no', 'yes'])
def test_guided_creation(app, monkeypatch, capsys, confirm):
    root, data = app
    answers = iter(['', '', '', 'bin/signoff-bot {harness}', 'config.json plugins/', 'a', 'a', 'b',
                    'a', 'private/typo', 'private/good', 'private/bad', '1 0', '1 0 0', 'solver', '', 'dev', '', '', confirm])
    monkeypatch.setattr('builtins.input', lambda prompt: next(answers))
    monkeypatch.setattr(cli.sys.stdin, 'isatty', lambda: True)
    assert cli.main(['connect', '--apply']) == 0
    assert '[evaluation.checks.a]' in capsys.readouterr().out
    path = root / 'project.toml'
    if confirm == 'yes':
        data['developer']['method'] = 'default'
        assert tomllib.loads(path.read_text()) == data
        assert cli.main(['plan']) == 0
        text = capsys.readouterr().out
        assert 'Editable: config.json, plugins/' in text and 'Reserved exam: b' in text
    else:
        assert not path.exists()


def test_operator_from_files_to_rollback(app, operator, monkeypatch, tmp_path):
    root, _ = app
    install_harbor_stub(root, tmp_path)
    run_bot = _install_products(root, monkeypatch)
    sources = [root / p for p in ('runtime', 'grading', 'cases', 'private')]
    before = [tree_hash(p) for p in sources]
    row = operator('connect')
    draft, found = row['draft'], row['candidates']
    draft['agent'].update(command=[found['programs'][0], '{harness}'], model='solver',
                          editable=['config.json', 'plugins/'])
    draft['tasks'].update(practice=['a'], exam=['b'])
    check = dict(row['sample_fields'], reference='private/good', wrong='private/bad',
                 score=1, wrong_score=0, empty_score=0)
    draft['evaluation'].update(rule=found['rules'][0], command=['python3', 'grade.py'],
                               artifact='signoff.json', checks={'a': check})
    draft['developer'].update(model='dev', hours=.75, requests=200)
    monkeypatch.setattr(cli.sys, 'stdin', io.StringIO(json.dumps(draft)))
    created = operator(*row['next_command'][1:])
    assert created['created'] and not (root / 'task-check').exists()
    plan = operator(*created['next_command'][1:])
    assert plan['launch_ready'] and plan['scoring']['rule'] == 'grading/rules.md'
    assert plan['validation']['covered'] == ['a'] and plan['validation']['untested'] == ['b']
    assert plan['check_samples']['a']['expected'] == {'reference': 1, 'wrong': 0, 'nop': 0}
    assert operator('go', code=1)['next_action'] == 'confirm_plan'
    assert not (root / 'state').exists()
    operator('go', '--accept-plan', plan['plan_id'])
    result = operator('results')
    assert result['stage'] == 'delivered' and result['exams'] == []
    usage = result['program']
    assert usage['harness_args'] == [1] and usage['rollback'] == 'restore_original_arguments'
    assert usage['entry'] == 'runtime/bin/signoff-bot'
    readme = (root / result['output'] / 'README.md').read_text()
    assert 'signoff-bot' in readme and '回退' in readme and '[solver]' not in readme
    assert 'private/good' not in readme and 'test-only' not in readme
    for folder in [usage['harness'], root]:
        run_bot(root / 'runtime', folder, tmp_path / 'consume')
    assert before == [tree_hash(p) for p in sources]
    assert (root / 'config.json').read_text() == '{}'
    path = root / 'project.toml'
    path.write_text(path.read_text().replace('signoff-bot', 'other'))
    assert operator('results')['program'] == usage
