"""New projects can be incomplete. Formal evaluation cannot."""
import json
import tomllib

import pytest

from harness_builder import cli, project
from harness_builder.harness_repo import tree_hash
from project_support import make_task


@pytest.fixture
def workspace(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    monkeypatch.setenv('HOME', str(tmp_path / 'home'))
    monkeypatch.delenv('HB_SITE', raising=False)
    return tmp_path


def run(capsys, *args, code=0):
    assert cli.main(['--json', *args]) == code
    return json.loads(capsys.readouterr().out)


def test_rule_is_the_first_question(workspace, capsys):
    result = run(capsys, 'init', code=1)
    assert result['issues'][0]['code'] == 'SCORING_RULE_REQUIRED'
    assert result['next_action'] == 'request_scoring_rule'
    assert not (workspace / 'project.toml').exists()


def test_rule_alone_is_a_reopenable_draft(workspace, capsys):
    (workspace / 'rubric.md').write_text('Exact match = 1, otherwise 0')
    result = run(capsys, 'init', '--rule', 'rubric.md')
    assert result['created'] and not result['ready']
    path = workspace / 'project.toml'
    raw = tomllib.loads(path.read_text())
    assert raw['format'] == 2 and raw['evaluation']['rule'] == 'rubric.md'
    before = tree_hash(workspace)
    again = run(capsys, 'init', '--agent', 'dsh')
    assert not again['created'] and 'agent.product' in again['differences']
    result = run(capsys, 'plan', code=1)
    assert result['plan_id'] is None and not result['ready']
    assert 'tasks.path' in {i['path'] for i in result['issues']}
    assert cli.main(['go']) == 1
    assert tree_hash(workspace) == before


def test_harbor_reference_and_no_implicit_split(workspace, capsys):
    for tid in ['a', 'b']:
        folder = make_task(workspace / 'tasks', tid, tid)
        (folder / 'tests/test.sh').write_text('touch marker')
    result = run(capsys, 'init', '--agent', 'dsh', '--tasks', './tasks')
    assert result['created'] and result['cases'] == ['a', 'b']
    raw = tomllib.loads((workspace / 'project.toml').read_text())
    assert raw['agent']['product'] == 'dsh' and raw['tasks']['path'] == './tasks'
    assert not raw['tasks']['practice'] and not raw['tasks']['exam']
    assert not (workspace / 'marker').exists()
    assert 'SPLIT_REQUIRED' in {i['code'] for i in run(capsys, 'plan', code=1)['issues']}
    with pytest.raises(project.ConfigError):
        project.load_project()


def test_local_program_is_only_inspected(workspace, capsys):
    for folder in ['runtime/bin', 'cases/a/input', 'grading']:
        (workspace / folder).mkdir(parents=True)
    (workspace / 'cases/a/instruction.md').write_text('Check the report')
    (workspace / 'grading/rules.md').write_text('Compare the report to the limit')
    for name in ['runtime/bin/bot', 'grading/grade.py']:
        script = workspace / name
        script.write_text('#!/bin/sh\ntouch marker\n')
        script.chmod(0o755)
    result = run(capsys, 'init', '--rule', 'grading/rules.md')
    assert result['cases'] == ['a'] and not (workspace / 'marker').exists()
    raw = tomllib.loads((workspace / 'project.toml').read_text())
    assert raw['agent']['runtime'] == 'runtime' and raw['tasks']['path'] == 'cases'
    assert 'agent.editable' in {i['path'] for i in run(capsys, 'plan', code=1)['issues']}
    assert not (workspace / 'marker').exists()


def test_legacy_init_never_migrates_in_place(configured, capsys):
    root, site = configured
    capsys.readouterr()
    before = tree_hash(root)
    result = run(capsys, '--site', str(site), 'init', '--agent', 'codex')
    assert result['format'] == 1 and not result['created']
    assert 'agent.product' in result['differences'] and before == tree_hash(root)


def test_complete_v2_harbor_uses_existing_parser(plannable, capsys):
    from harness_builder.task_toml import dump_toml
    root, site = plannable
    old = project.load_project(site_path=site)
    path = root / 'project.toml'
    raw = tomllib.loads(path.read_text())
    raw['format'] = 2
    raw['agent'] = raw.pop('solver')
    path.write_text(dump_toml(raw))
    new = project.load_project(site_path=site)
    assert new.split == old.split and new.limits == old.limits and new.models == old.models
    capsys.readouterr()
    assert not run(capsys, '--site', str(site), 'plan', code=1)['plan_id']


def test_missing_product_points_to_the_configured_runtime(configured, capsys):
    root, site = configured
    capsys.readouterr()
    from harness_builder import intake
    raw = tomllib.loads((root / 'project.toml').read_text())
    raw['agent'] = raw.pop('solver')
    (root / 'rules.md').write_text('score by field')
    raw['evaluation'] = {'rule': 'rules.md'}
    site.write_text(site.read_text().replace('study/runtimes/dsh', 'study/missing/dsh'))
    result = intake.assess(root, raw, site)
    assert any(i['path'] == 'site.products.dsh.path' and 'missing/dsh' in i['message']
               for i in result['issues'])
