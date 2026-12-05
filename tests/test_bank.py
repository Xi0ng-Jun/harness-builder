"""Synthetic local bank, never installed content, a model, Docker, or Harbor."""
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timezone
from hashlib import sha256
import json
from pathlib import Path
import shutil
from threading import Barrier

import pytest

from harness_builder import bank, project, scenario, setup, task_catalog, tasks_check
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
    monkeypatch.chdir(tmp_path)
    root = project.new('study')
    monkeypatch.chdir(root)
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text().replace('exam = ["example-exam"]', f'exam_group = "{GROUP}"'))
    path = tmp_path / 'standalone.toml'
    path.write_text('task_bank="local-bank"\n' + (root / 'site.toml').read_text())
    site = project.load_site(path)
    task(root / 'tasks/example-practice', 'my synthetic practice question', oracle=True)
    for index, tid in enumerate(task_catalog.bank_group(GROUP)[1]):
        task(site.task_bank / 'alw' / tid, f'synthetic held-out question {index}')
    monkeypatch.setattr(setup.runtime, 'require_installed', lambda store, products, name: store / name)
    return project.load_project(site_path=path), site


def uses(site):
    return bank.list_groups(site)['groups'][0]['uses']


def test_setup_custom_practice_and_bank_exam(study, tmp_path):
    config, site = study
    assert len(set(config.split['exam'])) == 14
    preflight = tasks_check.run(site_path=site.path)
    assert preflight['static_ok'] and len(preflight['tasks']) == 15
    assert [row['reference']['kind'] for row in preflight['tasks']] == ['oracle'] + ['saved_artifact'] * 14
    assert uses(site) == 0 and not (site.task_bank / bank.LEDGER).exists()
    result = setup.setup(config, site)
    assert (result['practice_tasks'], result['exam_tasks']) == (1, 14)
    s = scenario.load(config.scenario)
    assert list(s.exam) == config.split['exam']
    assert all(s.tasks[t].files is None and s.tasks[t].group == config.groups[t] for t in s.exam)
    public = config.scenario / 'practice'
    assert [p.relative_to(public).as_posix() for p in public.rglob('*') if p.is_file()] == ['example-practice/instruction.md']
    generated = setup._site_data(config.scenario)
    assert generated['project_sha256'] == sha256(config.path.read_bytes()).hexdigest()
    assert generated['site_sha256'] == sha256(site.path.read_bytes()).hexdigest()
    assert str(site.task_bank) in generated[setup.PROTECTED]
    assert 'public_verifier_files' not in generated
    with pytest.raises(ConfigError, match='overlap'):
        setup.check_materials([site.task_bank / 'alw'], None, config.scenario, config.state)
    with pytest.raises(ConfigError, match='overlap'):
        setup.check_active_paths(None, config.scenario, site.task_bank / 'new-state')
    assert bank.list_groups(site) == {'groups': [{'id': GROUP, 'tasks': 14, 'uses': 1}]}
    ledger = site.task_bank / bank.LEDGER
    record, = json.loads(ledger.read_bytes())
    assert record['project'] == 'study' and record['project_path'] == str(config.path) and record['group'] == GROUP
    assert datetime.fromisoformat(record['time']).tzinfo == timezone.utc
    with pytest.raises(ConfigError, match='already exists'):
        setup.setup(config, site)
    config.scenario.rename(tmp_path / 'archived-scenario')
    setup.setup(config, site)
    assert json.loads(ledger.read_bytes()) == [record]


@pytest.mark.parametrize('bad', ['group', 'same-id', 'content', 'unsafe-link', 'practice-artifacts', 'bank-overlap', 'materials-overlap'])
def test_mixed_split_fails_before_publication(study, bad):
    config, site = study
    first = config.split['exam'][0]
    own = config.task_source('practice', 'example-practice')
    src = config.task_source('exam', first)
    text = config.path.read_text()
    if bad == 'group':
        text += f'\n[tasks.groups]\nexample-practice="{config.groups[first]}"\n'
    elif bad == 'same-id':
        text = text.replace('example-practice', first)
    elif bad == 'content':
        shutil.copyfile(src / 'instruction.md', own / 'instruction.md')
    elif bad == 'unsafe-link':
        (src / 'file').symlink_to(own / 'instruction.md')
    elif bad == 'practice-artifacts':
        (own / 'task.toml').write_text('[environment]\ndocker_image="example"')
    elif bad == 'bank-overlap':
        text = text.replace('state = "state"', f'state = "{site.task_bank}/state"')
    elif bad == 'materials-overlap':
        text = text.replace('paths = ["materials"]', f'paths = ["{site.task_bank}/alw"]')
    config.path.write_text(text)
    report = tasks_check.run(site_path=site.path)
    assert not report['static_ok'] and 'synthetic held-out question' not in json.dumps(report)
    with pytest.raises(ConfigError):
        setup.setup(project.load_project(site_path=site.path), site)
    assert not config.scenario.exists() and uses(site) == 0


def test_list_reads_no_task_trees(study, tmp_path):
    _, site = study
    # An inaccessible (symlink) taskset root doesn't affect a metadata-only listing.
    (site.task_bank / 'alw').rename(tmp_path / 'moved')
    (site.task_bank / 'alw').symlink_to(tmp_path / 'moved')
    assert bank.list_groups(site) == {'groups': [{'id': GROUP, 'tasks': 14, 'uses': 0}]}
    assert not (site.task_bank / bank.LEDGER).exists()


def test_concurrent_publications_no_duplicates_or_lost_updates(study, tmp_path):
    config, site = study
    other = tmp_path / 'other'
    shutil.copytree(config.root, other)
    second = project.load_project(other / 'project.toml', site_path=site.path)
    start = Barrier(3)

    def worker(p):
        start.wait(timeout=10)
        try:
            setup.setup(p, site)
        except ConfigError as exc:
            assert 'already exists' in str(exc)
            return False
        return True

    with ThreadPoolExecutor(max_workers=3) as pool:
        assert sorted(pool.map(worker, [config, second, config])) == [False, True, True]
    assert uses(site) == 2
    assert {row['project_path'] for row in json.loads((site.task_bank / bank.LEDGER).read_bytes())} == {str(config.path), str(second.path)}


@pytest.mark.parametrize('point', ['before', 'after'])
def test_use_recovery_at_publish_boundary(study, monkeypatch, point):
    config, site = study
    original = bank.publish

    def interrupted(*args):
        if point == 'after':
            original(*args)
        raise KeyboardInterrupt  # simulate interruption without cleanup of the durable intent

    monkeypatch.setattr(bank, 'publish', interrupted)
    with pytest.raises(KeyboardInterrupt):
        setup.setup(config, site)
    assert uses(site) == int(point == 'after')
    if point == 'before':
        monkeypatch.setattr(bank, 'publish', original)
        setup.setup(config, site)
        assert uses(site) == 1


def test_failed_ledger_checkpoint_preserves_success(study, monkeypatch):
    config, site = study
    original = bank._save

    def fail_checkpoint(root, fd, rows):
        if 'receipt' not in rows[-1]:
            raise OSError('out of space')
        original(root, fd, rows)

    monkeypatch.setattr(bank, '_save', fail_checkpoint)
    assert 'bank_warning' in setup.setup(config, site)
    assert config.scenario.exists() and uses(site) == 1


def test_winner_outside_bank_lock_and_bad_ledger(study, monkeypatch):
    config, site = study
    original = bank.publish

    def lose(stage, dest, label):
        dest.mkdir()  # a non-cooperating process won the publication race
        original(stage, dest, label)

    monkeypatch.setattr(bank, 'publish', lose)
    with pytest.raises(ConfigError, match='already exists'):
        setup.setup(config, site)
    assert uses(site) == 0
    (site.task_bank / bank.LEDGER).write_text('garbled ledger')
    with pytest.raises(ConfigError, match='invalid usage ledger'):
        bank.list_groups(site)
