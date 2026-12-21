"""Tests for hb-host tasks new."""
import json
from pathlib import Path
import stat
import tomllib

import pytest

from harness_builder import cli, project


def test_tasks_new_inside_fresh_project_and_static_check(tmp_path, monkeypatch, capsys):
    monkeypatch.chdir(tmp_path)
    root, _, _ = project.new('fresh')
    monkeypatch.chdir(root)
    assert not (root / 'tasks').exists()

    assert cli.main(['tasks', 'new', 'opamp-01']) == 0
    out = capsys.readouterr().out
    assert 'task opamp-01:' in out
    assert 'instruction.md' in out
    assert 'private/label' in out
    task = root / 'tasks/opamp-01'
    assert (task / 'input/input.txt').is_file()
    assert (task / 'private/label').stat().st_mode & 0o777 == 0o600
    assert not (task / 'environment').exists()



def test_tasks_new_with_tasks_dir_and_json_outside_project(tmp_path, monkeypatch, capsys):
    monkeypatch.chdir(tmp_path)
    custom = tmp_path / 'my-tasks'
    assert cli.main(['--json', 'tasks', 'new', 't1', '--tasks', str(custom)]) == 0
    payload = json.loads(capsys.readouterr().out)
    assert payload == {
        'task': 't1',
        'folder': str((custom / 't1').resolve()),
        'files': [
            'instruction.md',
            'input/input.txt',
            'private/label',
        ],
        'defaults': None,
    }
    assert (custom / 't1/input/input.txt').is_file()


def test_tasks_new_requires_project_or_tasks_flag(tmp_path, monkeypatch, capsys):
    monkeypatch.chdir(tmp_path)
    assert cli.main(['tasks', 'new', 't1']) == 1
    assert 'no project.toml here' in capsys.readouterr().err


def test_tasks_new_defaults_toml_noted_and_validated(tmp_path, monkeypatch, capsys):
    monkeypatch.chdir(tmp_path)
    tasks_dir = tmp_path / 'bank'
    tasks_dir.mkdir()
    defaults = tasks_dir / 'defaults.toml'
    defaults.write_text('schema_version = "1.4"\n[environment]\ncpus = 4\n', encoding='utf-8')

    assert cli.main(['--json', 'tasks', 'new', 't1', '--tasks', str(tasks_dir)]) == 0
    payload = json.loads(capsys.readouterr().out)
    assert payload['defaults'] == str(defaults.resolve())

    defaults.write_text('bad = = toml\n', encoding='utf-8')
    assert cli.main(['tasks', 'new', 't2', '--tasks', str(tasks_dir)]) == 1
    assert 'TOML syntax error' in capsys.readouterr().err
    assert not (tasks_dir / 't2').exists()


def test_tasks_new_refuses_taskset_and_allows_exam_group(tmp_path, monkeypatch, capsys):
    monkeypatch.chdir(tmp_path)
    Path('project.toml').write_text(
        '[tasks]\ntaskset = "alw"\npath = "tasks"\npractice = "practice"\nexam = "exam"\n',
        encoding='utf-8',
    )
    assert cli.main(['tasks', 'new', 't1']) == 1
    err = capsys.readouterr().err
    assert 'taskset' in err and '--tasks DIR' in err

    Path('project.toml').write_text(
        '[tasks]\npath = "local-tasks"\npractice = []\nexam_group = "shared-exam"\n',
        encoding='utf-8',
    )
    assert cli.main(['tasks', 'new', 't1']) == 0
    capsys.readouterr()
    assert (tmp_path / 'local-tasks/t1/input/input.txt').is_file()


@pytest.mark.parametrize('bad_id', ['../escape', 'sub/task', '.hidden', 'defaults.toml', ''])
def test_tasks_new_rejects_invalid_and_reserved_ids(tmp_path, monkeypatch, capsys, bad_id):
    monkeypatch.chdir(tmp_path)
    assert cli.main(['tasks', 'new', bad_id, '--tasks', str(tmp_path / 'tasks')]) == 1
    assert capsys.readouterr().err


def test_tasks_new_refuses_existing_targets_and_non_dir_root(tmp_path, monkeypatch, capsys):
    monkeypatch.chdir(tmp_path)
    tasks_dir = tmp_path / 'tasks'
    tasks_dir.mkdir()

    # Existing directory, file, valid symlink, and dangling symlink are all refused.
    (tasks_dir / 'existing-dir').mkdir()
    (tasks_dir / 'existing-file').write_text('keep', encoding='utf-8')
    (tasks_dir / 'valid-link').symlink_to(tasks_dir / 'existing-dir')
    (tasks_dir / 'dangling-link').symlink_to(tmp_path / 'missing-target')

    for name in ('existing-dir', 'existing-file', 'valid-link', 'dangling-link'):
        assert cli.main(['tasks', 'new', name, '--tasks', str(tasks_dir)]) == 1
        assert 'already exists' in capsys.readouterr().err
    assert (tasks_dir / 'existing-file').read_text(encoding='utf-8') == 'keep'

    root_file = tmp_path / 'not-a-dir'
    root_file.write_text('x', encoding='utf-8')
    assert cli.main(['tasks', 'new', 't1', '--tasks', str(root_file)]) == 1
    assert 'not a directory' in capsys.readouterr().err
