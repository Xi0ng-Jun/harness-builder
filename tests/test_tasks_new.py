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
    assert 'solution/solve.sh' in out

    task_dir = root / 'tasks/opamp-01'
    assert (task_dir / 'instruction.md').read_text(encoding='utf-8') == ''
    raw_toml = (task_dir / 'task.toml').read_text(encoding='utf-8')
    assert '# timeout_sec =' in raw_toml
    parsed = tomllib.loads(raw_toml)
    assert parsed['schema_version'] == '1.4'
    assert parsed['artifacts'] == ['/work/answer']
    assert parsed['environment']['workdir'] == '/work'
    assert 'agent' not in parsed

    dockerfile = (task_dir / 'environment/Dockerfile').read_text(encoding='utf-8')
    assert f'FROM {project.PYTHON_IMAGE}' in dockerfile
    assert 'WORKDIR /work' in dockerfile

    solve = task_dir / 'solution/solve.sh'
    test = task_dir / 'tests/test.sh'
    assert stat.S_IMODE(solve.stat().st_mode) == 0o755
    assert stat.S_IMODE(test.stat().st_mode) == 0o755
    assert 'exit 1' in solve.read_text(encoding='utf-8')
    assert '/logs/verifier/reward.txt' in test.read_text(encoding='utf-8')

    # Wire opamp-01 + an exam skeleton into project.toml: unedited skeleton fails tasks check.
    assert cli.main(['tasks', 'new', 'opamp-02']) == 0
    capsys.readouterr()
    (task_dir / 'instruction.md').write_text('', encoding='utf-8')
    (root / 'tasks/opamp-02/instruction.md').write_text('Exam task prompt.\n', encoding='utf-8')
    cfg = root / 'project.toml'
    cfg.write_text(
        cfg.read_text(encoding='utf-8')
        .replace('practice = []', 'practice = ["opamp-01"]')
        .replace('exam = []', 'exam = ["opamp-02"]'),
        encoding='utf-8',
    )
    assert cli.main(['tasks', 'check']) == 1
    check_out = capsys.readouterr().out
    assert 'PROBLEM  practice  opamp-01  instruction.md is empty' in check_out
    assert 'ok       exam      opamp-02' in check_out

    # Once instruction.md is filled, static tasks check passes immediately.
    (task_dir / 'instruction.md').write_text('Write 25 to /work/answer.\n', encoding='utf-8')
    assert cli.main(['tasks', 'check']) == 0
    assert '2 tasks, 0 with problems' in capsys.readouterr().out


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
            'task.toml',
            'environment/Dockerfile',
            'solution/solve.sh',
            'tests/test.sh',
        ],
        'defaults': None,
    }
    assert (custom / 't1/task.toml').is_file()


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
    assert (tmp_path / 'local-tasks/t1/task.toml').is_file()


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
