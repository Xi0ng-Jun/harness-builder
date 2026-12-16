"""Synthetic local bank, never installed content, a model, Docker, or Harbor."""
from datetime import datetime, timezone
import json
import shutil

import pytest

from harness_builder import bank, cli, project, runtime, scenario, setup, task_catalog, tasks_check
from harness_builder.project_paths import ConfigError

GROUP = 'alw/reserve'


def task(root, prompt, *, oracle=False):
    files = {'instruction.md': prompt, 'task.toml': '[environment]\ndocker_image="example"\n',
             'tests/test.sh': '# never run'}
    if oracle:
        files.update({'solution/solve.sh': '# never run', 'task.toml': 'artifacts=["/out"]\n' + files['task.toml']})
    for name, text in files.items():
        dest = root / name
        dest.parent.mkdir(exist_ok=True, parents=True)
        dest.write_text(text)


@pytest.fixture
def study(tmp_path, monkeypatch):
    monkeypatch.setenv('HOME', str(tmp_path / 'home'))
    monkeypatch.delenv('HB_SITE', raising=False)
    monkeypatch.chdir(tmp_path)
    root, _, _ = project.new('study')
    monkeypatch.chdir(root)
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text().replace('practice = []', 'practice = ["example-practice"]')
                   .replace('exam = []', f'exam_group = "{GROUP}"')
                   .replace('<做题模型名>', 'solver-model')
                   .replace('<开发模型名>', 'developer-model'))
    for name in runtime.BUILT_IN:
        entry = tmp_path / 'runtimes' / name / runtime.executable(runtime.built_in(name))
        entry.parent.mkdir(parents=True)
        entry.write_text('#!/bin/sh\n')
        entry.chmod(0o755)
    path = tmp_path / 'standalone.toml'
    site = (root / 'site.toml').read_text()
    for name in runtime.BUILT_IN:
        site = site.replace(f'[products.{name}]\npath = ', f'[products.{name}]\npath = "runtimes/{name}" #')
    path.write_text('task_bank="local-bank"\n' + site)
    site = project.load_site(path)
    task(root / 'tasks/example-practice', 'my synthetic practice question', oracle=True)
    for index, tid in enumerate(task_catalog.bank_group(GROUP)[1]):
        task(site.task_bank / 'alw' / tid, f'synthetic held-out question {index}')
    return project.load_project(site_path=path), site


def uses(site):
    return bank.list_groups(site)['groups'][0]['uses']


def test_plan_does_not_register_bank_use(study, capsys):
    config, site = study
    assert cli.main(['--site', str(site.path), '--json', 'plan']) == 1
    result = json.loads(capsys.readouterr().out)
    assert not result['ready'] and result['tasks']['exam'] == 14
    assert not (site.task_bank / bank.RECORD).exists()
    assert not config.state.exists() and not config.scenario.exists()


def test_setup_custom_practice_and_bank_exam(study, tmp_path):
    config, site = study
    assert len(set(config.split['exam'])) == 14
    rows = tasks_check.read(config)
    assert len(rows) == 15 and not any(row['problems'] for row in rows)
    assert [config.reference_kind(row['side']) for row in rows] == ['oracle'] + ['saved_artifact'] * 14
    assert uses(site) == 0 and not (site.task_bank / bank.RECORD).exists()
    built, replaced = setup.setup(config, site)
    assert (len(built.practice), len(built.exam), replaced) == (1, 14, False)
    s = scenario.load(config.scenario)
    assert list(s.exam) == config.split['exam']
    assert all(s.tasks[t].files is None and s.tasks[t].group == config.groups[t] for t in s.exam)
    public = config.scenario / 'practice'
    assert sorted(p.relative_to(public).as_posix() for p in public.rglob('*') if p.is_file()) == [
        'example-practice/instruction.md', 'example-practice/task.toml']
    assert 'public_verifier_files' not in setup.site_data(config.scenario)
    assert bank.list_groups(site) == {'groups': [{'id': GROUP, 'tasks': 14, 'uses': 1}]}
    record, = [json.loads(line) for line in (site.task_bank / bank.RECORD).read_text().splitlines()]
    assert record['project'] == 'study' and record['project_path'] == str(config.path) and record['group'] == GROUP
    assert datetime.fromisoformat(record['time']).tzinfo == timezone.utc
    # A second setup of the same project rebuilds the scenario and does not count again.
    assert setup.setup(config, site)[1] is True
    assert uses(site) == 1
    other = tmp_path / 'other'
    shutil.copytree(config.root, other, ignore=shutil.ignore_patterns('scenario'))
    setup.setup(project.load_project(other / 'project.toml', site_path=site.path), site)
    assert uses(site) == 2


def test_tasks_list_counts_through_the_cli(study, capsys):
    config, site = study
    assert cli.main(['--site', str(site.path), 'setup']) == 0
    assert cli.main(['--site', str(site.path), 'setup']) == 0
    capsys.readouterr()
    assert cli.main(['--site', str(site.path), 'tasks', 'list']) == 0
    assert capsys.readouterr().out == f'{GROUP}  14 tasks, used by 1 project(s)\n'


@pytest.mark.parametrize('bad', ['group', 'same-id', 'content', 'practice-artifacts', 'materials-overlap'])
def test_mixed_split_fails_before_publication(study, bad):
    config, site = study
    first = config.split['exam'][0]
    own = config.task_source('practice', 'example-practice')
    src = config.task_source('exam', first)
    text = config.path.read_text()
    if bad == 'group':
        text += f'\n[tasks.groups]\nexample-practice="{config.groups[first]}"\n'
    elif bad == 'same-id':
        text = text.replace('"example-practice"', f'"{first}"')
    elif bad == 'content':
        shutil.copyfile(src / 'instruction.md', own / 'instruction.md')
    elif bad == 'practice-artifacts':
        (own / 'task.toml').write_text('[environment]\ndocker_image="example"')
    elif bad == 'materials-overlap':
        text = text.replace('paths = ["materials"]', f'paths = ["{site.task_bank}/alw"]')
    config.path.write_text(text)
    try:
        rows = tasks_check.read(project.load_project(site_path=site.path))
    except ConfigError:
        pass
    else:
        assert any(row['problems'] for row in rows)
    with pytest.raises(ConfigError):
        setup.setup(project.load_project(site_path=site.path), site)
    assert not config.scenario.exists() and uses(site) == 0


def test_list_reads_no_task_trees(study, tmp_path):
    _, site = study
    (site.task_bank / 'alw').rename(tmp_path / 'moved')
    assert bank.list_groups(site) == {'groups': [{'id': GROUP, 'tasks': 14, 'uses': 0}]}
    assert not (site.task_bank / bank.RECORD).exists()
