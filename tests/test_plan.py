"""Preview projects without opening the formal experiment."""
import json
import shutil
import socket
import subprocess

import pytest

from harness_builder import bank, cli, setup
from harness_builder.harness_repo import tree_hash
from project_support import call


def test_project_starts_without_formal_state(configured):
    root, site = configured
    assert not (root / 'state').exists()
    assert not (root / 'scenario').exists()
    assert cli.main(['--site', str(site), 'setup']) == 0
    assert (root / 'scenario/scenario.json').is_file()


def read_plan(site, capsys, *args, code=0):
    assert call(site, '--json', 'plan', *args) == code
    output = capsys.readouterr()
    assert not output.err
    return json.loads(output.out)


@pytest.mark.parametrize('existing', [False, True])
def test_preview_is_read_only(plannable, monkeypatch, capsys, existing):
    root, site = plannable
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
    assert plan['budget']['developer']['requests'] == 6000
    assert plan['budget']['baseline'] == {'runs': 1, 'max_runs': 2}
    assert plan['target'] == 'deliver'
    assert call(site, 'plan') == 0
    text = capsys.readouterr().out
    assert plan['plan_id'] in text and 'default' in text and '6000' in text
    assert tree_hash(root.parent) == before


def test_effective_inputs_and_authorization(plannable, capsys):
    root, site = plannable
    cfg = root / 'project.toml'
    second = root / 'tasks/exam-2'
    shutil.copytree(root / 'tasks/example-exam', second)
    (second / 'instruction.md').write_text('second exam')
    cfg.write_text(cfg.read_text().replace('["example-exam"]', '["example-exam", "exam-2"]'))
    first = read_plan(site, capsys)
    exam = read_plan(site, capsys, '--exam')
    assert first['plan_id'] != exam['plan_id'] and first['evaluation_id'] == exam['evaluation_id']
    assert exam['budget']['exam'] == {'runs': 4, 'max_runs': 8}
    cfg.write_text(cfg.read_text().replace('requests = 6000', 'requests = 100'))
    limited = read_plan(site, capsys)
    assert limited['plan_id'] != first['plan_id']
    assert limited['evaluation_id'] == first['evaluation_id']
    for path, content in [('tasks/defaults.toml', '[verifier]\ntimeout_sec = 123\n'),
                          ('tasks/example-exam/tests/test.sh', 'exit 54\n'),
                          ('tasks/exam-2/tests/canary', 'new private data')]:
        (root / path).write_text(content)
        changed = read_plan(site, capsys)
        assert changed['evaluation_id'] != limited['evaluation_id']
        assert changed['plan_id'] != limited['plan_id']
        limited = changed
    (root / 'materials/note.md').write_text('reviewed material')
    changed = read_plan(site, capsys)
    assert changed['plan_id'] != limited['plan_id']
    assert changed['evaluation_id'] == limited['evaluation_id']


def test_unresolved_inputs_have_no_approvable_id(plannable, capsys):
    root, site = plannable
    (root / 'tasks/example-exam/environment/Dockerfile').write_text('FROM image:latest\n')
    plan = read_plan(site, capsys, code=1)
    assert plan['plan_id'] is None and plan['evaluation_id'] is None
    assert 'IMAGE_NOT_PINNED' in {i['code'] for i in plan['issues']}
    (root / 'tasks/example-exam/tests/test.sh').unlink()
    plan = read_plan(site, capsys, code=1)
    assert any('tests/test.sh' in i['message'] for i in plan['issues'])
    assert not (root / 'state').exists()


def test_invalid_config_is_structured_and_does_not_print_credentials(plannable, capsys):
    root, site = plannable
    site.write_text(site.read_text().replace('HB_UPSTREAM_KEY', 'not-an-env-name'))
    plan = read_plan(site, capsys, code=1)
    assert not plan['ready'] and plan['issues'][0]['code'] == 'CONFIG_INVALID'
    assert 'not-an-env-name' not in json.dumps(plan)


def test_explicit_rules_and_validation_samples(plannable, capsys):
    root, site = plannable
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text() + '\n[evaluation]\nrule = "rules.md"\n'
                   '[evaluation.checks.example-practice]\nwrong = "wrong"\nscore = 1\n')
    missing = read_plan(site, capsys, code=1)
    assert missing['plan_id'] is None
    (root / 'rules.md').write_text('Exact match only')
    (root / 'wrong/artifacts/out').mkdir(parents=True)
    wrong = root / 'wrong/artifacts/out/report'
    wrong.write_text('A')
    first = read_plan(site, capsys)
    wrong.write_text('B')
    second = read_plan(site, capsys)
    assert first['plan_id'] != second['plan_id']
    assert first['evaluation_id'] == second['evaluation_id']
    (root / 'rules.md').write_text('Exact match with a signed receipt')
    assert read_plan(site, capsys)['evaluation_id'] != first['evaluation_id']
