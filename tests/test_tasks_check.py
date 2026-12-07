"""hb-host tasks check without --run: reads the tasks, runs nothing."""
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess

import pytest

from harness_builder import cli, project, task_catalog

VALID = '''artifacts = ["/work/answer"]
[environment]
cpus = 2
[agent]
user = "worker"
'''


def write_task(root, tid, prompt=None, toml=VALID):
    for name, content in {'task.toml': toml, 'instruction.md': prompt or f'question of {tid}',
                          'environment/Dockerfile': 'FROM debian:stable-slim\n',
                          'tests/test.sh': 'exit 55\n', 'solution/solve.sh': 'exit 55\n'}.items():
        dest = root / tid / name
        dest.parent.mkdir(exist_ok=True, parents=True)
        dest.write_text(content)
    return root / tid


@pytest.fixture
def study(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    Path('project.toml').write_text(project.PROJECT_EXAMPLE.format(
        name='preflight', practice='["p1", "p2"]', exam='["e1"]'))
    return {tid: write_task(Path('tasks'), tid) for tid in ('p1', 'p2', 'e1')}


def check(capsys, *args, code):
    assert cli.main(['tasks', 'check', *args]) == code
    captured = capsys.readouterr()
    return captured.out.splitlines(), captured.err


def line(lines, tid):
    found, = [x for x in lines if x.split()[2:3] == [tid]]
    return found


def test_all_tasks_of_both_sides_and_nothing_runs(study, monkeypatch, capsys):
    def forbidden(*args, **kwargs):
        pytest.fail('reading the tasks tried to run something')

    for target, name in [(subprocess, 'Popen'), (shutil, 'which'), (os, 'system'),
                         (socket, 'socket'), (project, 'load_site')]:
        monkeypatch.setattr(target, name, forbidden)
    lines, err = check(capsys, code=0)
    assert not err
    assert lines == ['ok       practice  p1', 'ok       practice  p2', 'ok       exam      e1',
                     '3 tasks, 0 with problems']
    assert not Path('state').exists() and not Path('scenario').exists()
    assert not Path('task-check').exists()


def test_naming_tasks_narrows_and_unknown_ids_are_named(study, capsys):
    lines, _ = check(capsys, 'e1', 'p2', code=0)
    assert [x.split()[:3] for x in lines[:-1]] == [['ok', 'exam', 'e1'], ['ok', 'practice', 'p2']]
    assert lines[-1] == '2 tasks, 0 with problems'
    _, err = check(capsys, 'p1', 'nope', 'other', code=1)
    assert 'nope, other: not a task of this project' in err and 'project.toml [tasks]' in err


def without(text, start):
    return '\n'.join(x for x in text.splitlines() if not x.startswith(start)) + '\n'


@pytest.mark.parametrize(('change', 'reason'), [
    (lambda t: shutil.rmtree(t), 'folder'),
    (lambda t: (t / 'instruction.md').write_text(' \n'), 'instruction.md is empty'),
    (lambda t: (t / 'instruction.md').unlink(), 'instruction.md: No such file or directory'),
    (lambda t: (t / 'task.toml').unlink(), 'task.toml: No such file or directory'),
    (lambda t: (t / 'task.toml').write_text('a = 1\nb = = 2\n'), 'task.toml: Invalid value (at line 2, column 5)'),
    (lambda t: (t / 'task.toml').write_text(VALID + '[[steps]]\nname = "a"\n'), 'task.toml has steps'),
    (lambda t: (t / 'task.toml').write_text(VALID.replace('cpus = 2', 'os = "windows"')),
     'task.toml [environment] os = "windows": only Linux tasks are supported'),
    (lambda t: (t / 'task.toml').write_text(without(VALID, 'artifacts')), 'task.toml: no artifacts declared; add artifacts'),
    (lambda t: (t / 'task.toml').write_text(VALID.replace('"/work/answer"', '"/work", "/work/answer"')),
     "task.toml artifacts: artifact paths overlap: '/work/answer' and '/work'"),
    (lambda t: (t / 'environment/Dockerfile').unlink(), 'no environment/Dockerfile, environment/docker-compose.yaml'),
    (lambda t: (t / 'tests/test.sh').unlink(), 'tests/test.sh not found'),
    (lambda t: (t / 'solution/solve.sh').unlink(), 'solution/solve.sh not found'),
    (lambda t: (t / 'task.toml').write_text(VALID + 'allow_internet = true\n'),
     'task.toml [agent] allow_internet = true: task containers run without network'),
    (lambda t: (t / 'task.toml').write_text(VALID.replace('cpus = 2', 'network_mode = "bridge"')),
     'task.toml [environment] network_mode = "bridge": task containers run without network'),
])
def test_each_reading_check_names_task_and_reason(study, capsys, change, reason):
    change(study['p2'])
    lines, _ = check(capsys, code=1)
    assert line(lines, 'p2').startswith('PROBLEM  practice  p2  ') and reason in line(lines, 'p2')
    assert line(lines, 'p1').startswith('ok') and lines[-1] == '3 tasks, 1 with problems'


def test_harbor_layouts_that_are_fine_pass(study, capsys):
    p1, p2, e1 = study.values()
    # A separate verifier environment brings its own test script.
    (p1 / 'tests/test.sh').unlink()
    (p1 / 'task.toml').write_text(VALID + '[verifier.environment]\ndocker_image = "verifier:1"\n')
    # A prebuilt image instead of a Dockerfile.
    (p2 / 'environment/Dockerfile').unlink()
    (p2 / 'task.toml').write_text(VALID.replace('cpus = 2', 'docker_image = "debian:stable"'))
    # Symbolic links inside the task, to a file and to a folder elsewhere.
    elsewhere = Path('shared').absolute()
    (elsewhere / 'data').mkdir(parents=True)
    (elsewhere / 'test.sh').write_text('exit 0\n')
    (e1 / 'tests/test.sh').unlink()
    (e1 / 'tests/test.sh').symlink_to(elsewhere / 'test.sh')
    (e1 / 'environment/data').symlink_to(elsewhere / 'data', target_is_directory=True)
    lines, _ = check(capsys, code=0)
    assert lines[-1] == '3 tasks, 0 with problems'


def test_identical_instruction_on_both_sides(study, capsys):
    shutil.copyfile(study['p1'] / 'instruction.md', study['e1'] / 'instruction.md')
    lines, _ = check(capsys, 'e1', code=1)
    assert lines[0].startswith('PROBLEM  exam      e1  instruction.md is the same as that of '
                               'practice task p1; a task cannot be on both sides')


def test_unusable_project_toml_is_the_configuration_error(tmp_path, monkeypatch, capsys):
    monkeypatch.chdir(tmp_path)
    Path('project.toml').write_text('name = "x"\n[tasks\n')
    lines, err = check(capsys, code=1)
    assert not lines and 'project.toml: TOML syntax error' in err and 'line 2' in err


def stub_taskset(monkeypatch, *, reference, status, practice=('p1', 'p2'), exam=('e1',)):
    """A packaged task set 'stub' in the current folder, used by ./project.toml."""
    monkeypatch.setattr(task_catalog, '__file__', str(Path('task_catalog.py').absolute()))
    Path('tasksets').mkdir()
    Path('tasksets/stub.toml').write_text(
        f'reference = "{reference}"\nstatus = "{status}"\n[options]\nartifacts = ["/work/answer"]\n'
        f'[sets]\npractice = {json.dumps(list(practice))}\nexam = {json.dumps(list(exam))}\n[groups]\n'
        + ''.join(f'{tid} = "group-{tid}"\n' for tid in (*practice, *exam)))
    cfg = Path('project.toml')
    cfg.write_text(cfg.read_text().replace('[tasks]', '[tasks]\ntaskset = "stub"')
                   .replace(json.dumps(list(practice)), '"practice"').replace(json.dumps(list(exam)), '"exam"'))


def test_saved_artifact_set_needs_no_solution_but_artifacts_fall_back(study, capsys, monkeypatch):
    stub_taskset(monkeypatch, reference='saved_artifact', status='established')
    for task in study.values():
        (task / 'solution/solve.sh').unlink()
        (task / 'task.toml').write_text(without(VALID, 'artifacts'))
    lines, _ = check(capsys, code=0)
    assert lines[-1] == '3 tasks, 0 with problems' and not lines[0].startswith('note')


def test_proposed_set_is_usable_and_says_so(study, capsys, monkeypatch):
    stub_taskset(monkeypatch, reference='oracle', status='proposed')
    lines, _ = check(capsys, code=0)
    assert lines[0] == ('note: the split of task set stub is a proposal that has not been '
                        'confirmed (status = "proposed" in tasksets/stub.toml)')
    assert lines[-1] == '3 tasks, 0 with problems'


def test_legacy_scenario_check_still_bypasses_project(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)

    def legacy_check(ns):
        assert ns.scenario == tmp_path.resolve() / 'manual' and ns.state == tmp_path.resolve() / 'scratch'
        assert ns.task == 'demo' and ns.seconds == 3 and ns.sandbox == 'none'
        return 17

    monkeypatch.setattr(cli, '_check', legacy_check)
    assert cli.main(['--scenario', 'manual', '--state', 'scratch', 'check', '--task', 'demo',
                     '--seconds', '3', '--sandbox', 'none']) == 17


def test_run_options_need_run(study, capsys):
    _, err = check(capsys, '--out', 'x', code=1)
    assert '--out, --reference, --score and --wrong are used with --run' in err
    _, err = check(capsys, '--wrong', 'x', code=1)
    assert '--out, --reference, --score and --wrong are used with --run' in err
    with pytest.raises(SystemExit) as exc:
        cli.main(['tasks', 'check', '--dynamic'])
    assert exc.value.code == 2


def test_defaults_toml_merged_for_static_checks_and_errors(study, capsys):
    defaults = Path('tasks/defaults.toml')
    defaults.write_text(
        'schema_version = 1\n'
        '[verifier]\n'
        'environment_mode = "separate"\n'
        '[verifier.environment]\n'
        'docker_image = "verifier:1"\n'
        'network_mode = "no-network"\n',
        encoding='utf-8',
    )
    (study['p1'] / 'tests/test.sh').unlink()
    lines, _ = check(capsys, 'p1', code=0)
    assert lines[0] == 'ok       practice  p1'

    defaults.write_text('[environment]\nnetwork_mode = "public"\n', encoding='utf-8')
    lines, _ = check(capsys, 'p2', code=1)
    assert line(lines, 'p2').startswith('PROBLEM  practice  p2  ')
    assert 'task.toml [environment] network_mode = "public": task containers run without network' in line(
        lines, 'p2')

    defaults.write_text('a = 1\nb = = 2\n', encoding='utf-8')
    lines, _ = check(capsys, 'p2', code=1)
    assert str(defaults.resolve()) in line(lines, 'p2')
    assert 'line 2, column 5' in line(lines, 'p2')
