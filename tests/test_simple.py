"""Offline contract for the file-program adapter and generated Harbor tasks."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tomllib

import pytest

from harness_builder import simple, project, planning, setup, task_toml
from harness_builder.harness_repo import tree_hash
from harness_builder.project_paths import ConfigError
from project_support import SITE, make_runtime


@pytest.fixture
def signoff(tmp_path, monkeypatch):
    monkeypatch.setenv('HB_TRUSTED_NATIVE', '1')
    root = tmp_path / 'signoff'
    for folder in ('runtime/bin', 'grading', 'plugins', 'private/good', 'private/bad'):
        (root / folder).mkdir(parents=True)
    for tid in ['a', 'b']:
        case = root / 'cases' / tid
        (case / 'input').mkdir(parents=True)
        (case / 'private').mkdir()
        (case / 'private/limit').write_text('10')
        (case / 'input/value').write_text('11')
        (case / 'instruction.md').write_text(f'Check {tid}')
    make_runtime(root / 'dev', 'claude-code')
    from harness_builder.portable import ADAPTER
    site = tomllib.loads(SITE)
    site['products']['claude-code']['path'] = 'dev'
    site['products']['portable'] = dict(path=str(ADAPTER / 'harness'), adapter=str(ADAPTER))
    (root / 'site.toml').write_text(task_toml.dump_toml(site))
    (root / 'grading/rules.md').write_text('Report only values strictly above the limit.')
    (root / 'grading/grade.py').write_text('''import os, json
from pathlib import Path
assert 'HOST_PRIVATE_TOKEN' not in os.environ
limit = int((Path(os.environ['HB_CASE_DIR']) / 'limit').read_text())
report = Path(os.environ['HB_SUBMISSION_DIR']) / 'signoff.json'
score = 0
if report.exists():
    row = json.loads(report.read_text())
    score = int(row['over'] == (row['value'] > limit))
print(json.dumps({'score': score}))
''')
    (root / 'private/good/signoff.json').write_text('{"value":11,"over":true}')
    (root / 'private/bad/signoff.json').write_text('{"value":11,"over":false}')
    bot = root / 'runtime/bin/signoff-bot'
    bot.write_text('''#!/usr/bin/env python3
import json, sys, pathlib
if '--version' in sys.argv:
    print('1.0')
else:
    assert sys.stdin.read() == 'Check a'
    assert (pathlib.Path(sys.argv[1]) / 'config.json').exists()
    pathlib.Path('signoff.json').write_text(json.dumps({'value': int(pathlib.Path('value').read_text()), 'over': True}))
''')
    bot.chmod(0o755)
    (root / 'config.json').write_text('{}')
    (root / 'project.toml').write_text(task_toml.dump_toml({
        'format': 2, 'name': 'signoff',
        'agent': {'runtime': 'runtime', 'model': 'solver', 'command': ['bin/signoff-bot', '{harness}'],
                  'editable': ['config.json', 'plugins/']},
        'tasks': {'path': 'cases', 'practice': ['a'], 'exam': ['b']},
        'evaluation': {'rule': 'grading/rules.md', 'command': ['python3', 'grade.py'],
                       'artifact': 'signoff.json', 'checks': {'a': {'reference': 'private/good',
                          'wrong': 'private/bad', 'score': 1, 'wrong_score': 0, 'empty_score': 0}}},
        'developer': {'product': 'claude-code', 'model': 'dev', 'hours': .75, 'requests': 200}}))
    return root


def test_stage_and_execute(signoff, tmp_path, monkeypatch):
    before = tree_hash(signoff)
    staged = simple.stage(signoff, tmp_path / 'stage')
    config = project.load_project(staged / 'project.toml')
    site = project.load_site(staged / 'site.toml')
    task = staged / 'tasks/a'
    assert tomllib.loads((task / 'task.toml').read_text())['environment'] == {
        'hb_native': True, 'workdir': '/work'}
    assert [p.name for p in (task / 'environment').iterdir()] == ['value']
    scene, _ = setup.setup(config, site, qualification=True)
    assert tree_hash(signoff) == before
    for folder in [scene.initial_harness, scene.root / 'practice', staged / 'runtime']:
        assert not any(p.name in ('grade.py', 'limit', 'rules.md', 'signoff.json') for p in folder.rglob('*'))
    work = tmp_path / 'work space'
    work.mkdir()
    (work / 'value').write_text('11')
    launch = tmp_path / 'launch.py'
    launch.write_text((scene.root / 'launch.py').read_text().replace('/opt/hb/product', str(staged / 'runtime')))
    subprocess.run([sys.executable, '-I', '-B', str(launch)], input='Check a', text=True, cwd=work,
                   env={**os.environ, 'HB_PRODUCT_RUNTIME': str(staged / 'runtime'), 'HB_HARNESS': str(scene.initial_harness)}, check=True)
    assert json.loads((work / 'signoff.json').read_text())['over'] is True
    monkeypatch.setenv('HOST_PRIVATE_TOKEN', 'secret')
    for value, over, expected in [(11, True, 1), (11, False, 0), (9, True, 0), (10, False, 1)]:
        (work / 'signoff.json').write_text(json.dumps({'value': value, 'over': over}))
        assert simple.grade(scene.root / 'tasks/a/tests', work) == expected
    (work / 'signoff.json').unlink()
    assert simple.grade(scene.root / 'tasks/a/tests', work) == 0
    simple.validate_candidate(scene, scene.initial_harness)
    (scene.initial_harness / 'plugins/ok.py').write_text('pass')
    simple.validate_candidate(scene, scene.initial_harness)
    (scene.initial_harness / 'start').write_text('exit 0')
    with pytest.raises(ConfigError):
        simple.validate_candidate(scene, scene.initial_harness)


@pytest.mark.parametrize('payload', ['not-json', '{"score":false}', '{"score":NaN}',
                                      '{"score":Infinity}', '{"score":0,"other":1}', '{"score":1,"score":0}'])
def test_bad_grade_rejected(signoff, tmp_path, payload):
    (signoff / 'grading/grade.py').write_text(f'print({payload!r})')
    stage = simple.stage(signoff, tmp_path / 'stage')
    with pytest.raises(ValueError):
        simple.grade(stage / 'tasks/a/tests', tmp_path)


@pytest.mark.parametrize('command', [['./judge'], ['judge'], ['/bin/true'], ['./../runtime/bin/signoff-bot'],
                                     ['./rules.md'], ['python3', '-c', 'pass']])
def test_executable_grader(signoff, tmp_path, command):
    judge = signoff / 'grading/judge'
    judge.write_text('''#!/bin/sh
test -f "$HB_CASE_DIR/limit" || exit 1
test -d "$HB_SUBMISSION_DIR" || exit 1
printf '{"score":-2}\\n'
''')
    judge.chmod(0o755)
    cfg = signoff / 'project.toml'
    data = tomllib.loads(cfg.read_text())
    data['evaluation']['command'] = command
    cfg.write_text(task_toml.dump_toml(data))
    if command != ['./judge']:
        with pytest.raises(ConfigError):
            simple.stage(signoff, tmp_path / 'stage')
        return
    stage = simple.stage(signoff, tmp_path / 'stage')
    assert simple.grade(stage / 'tasks/a/tests', tmp_path, python='/no-interpreter') == -2


@pytest.mark.parametrize('bad', ['../grading', 'grading', 'cases/a/private', 'runtime/bin', 'private/good', 'start'])
def test_bad_editable_paths(signoff, tmp_path, bad):
    cfg = signoff / 'project.toml'
    data = tomllib.loads(cfg.read_text())
    data['agent']['editable'] = [bad]
    cfg.write_text(task_toml.dump_toml(data))
    with pytest.raises(ConfigError):
        simple.stage(signoff, tmp_path / 'stage')


def test_link_to_private_file(signoff, tmp_path):
    (signoff / 'runtime/leak').symlink_to(signoff / 'grading/grade.py')
    with pytest.raises(ConfigError):
        simple.stage(signoff, tmp_path / 'stage')


@pytest.mark.parametrize('name', ['Dockerfile', 'docker-compose.yaml'])
def test_input_cannot_turn_into_build_instructions(signoff, name):
    (signoff / 'cases/a/input' / name).write_text('FROM scratch')
    with pytest.raises(ConfigError, match='reserved Harbor'):
        simple.layout_for(signoff)


def test_staging_does_not_change_identity(signoff, tmp_path):
    before = tree_hash(tmp_path)
    direct = planning.preview(signoff, None)
    assert tree_hash(tmp_path) == before
    assert direct['plan_id'], direct['issues']
    ids = [(direct['evaluation_id'], direct['plan_id'])]
    for name in ('first', 'second'):
        staged = simple.stage(signoff, tmp_path / name)
        plan = planning.preview(staged, None)
        assert plan['plan_id'], plan['issues']
        ids.append((plan['evaluation_id'], plan['plan_id']))
    assert ids[0] == ids[1] == ids[2]
    (signoff / 'grading/grade.py').write_text('print(0)')
    assert planning.preview(signoff, None)['evaluation_id'] != direct['evaluation_id']


def test_original_project_qualifies_with_private_evidence(signoff, tmp_path):
    first = planning.preview(signoff, None)
    tested = planning.preview(signoff, None, test=True)
    assert tested['ready'], tested
    assert first['plan_id'] == tested['plan_id']
    assert tested['validation']['covered'] == ['a']
    assert planning.preview(signoff, None) == tested
    assert not (signoff / 'state').exists() and not (signoff / 'scenario').exists()


def test_interrupted_file_program_keeps_progress_but_cannot_launch(signoff, monkeypatch, capsys):
    from harness_builder import cli, tasks_check

    def interrupt(config, dest, row, *args):
        folder = dest / row['id']
        (folder / 'version').mkdir(parents=True)
        (folder / 'result.json').write_text('{"passed": true}')
        raise KeyboardInterrupt

    monkeypatch.chdir(signoff)
    monkeypatch.setattr(tasks_check, '_run', interrupt)
    for args, code in [(['--test'], 130), ([], 1)]:
        assert cli.main(['--json', 'plan', *args]) == code
        output = capsys.readouterr()
        assert not output.err
        result = json.loads(output.out)
        progress = result['validation_progress']
        assert Path(progress['directory']).parent == signoff / 'task-check'
        assert progress['reported'] == progress['total'] == 1
        assert progress['last_step'] == 'version'
        assert not result['launch_ready'] and not result['ready'] and 'validation' not in result
    assert not (signoff / 'state').exists()


def test_original_project_go_uses_generated_snapshot(signoff, tmp_path, monkeypatch, capsys):
    from contextlib import nullcontext
    from harness_builder import cli
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'test-only')
    monkeypatch.chdir(signoff)
    assert cli.main(['--json', 'plan']) == 0
    plan = json.loads(capsys.readouterr().out)
    monkeypatch.setattr(cli, '_gateway', lambda s: nullcontext())
    def run(state, *args, **kwargs):
        state.revalidate()
        assert (state.scenario.root / 'tasks/a/tests/verify.py').exists()
        assert (state.root / 'frozen/runtimes/solver/bin/signoff-bot').exists()
        return 0, {'reached': True}
    monkeypatch.setattr(cli.go, 'run', run)
    args = ['--json', 'go', '--accept-plan', plan['plan_id']]
    assert cli.main(args) == 0
    assert cli.main(args) == 0
    assert cli.main(['--json', 'status']) == 0
    (signoff / 'grading/grade.py').write_text('raise ValueError()')
    assert cli.main(args) == 1


@pytest.mark.parametrize('name', ['grading', 'private', 'cases/a/private'])
def test_private_inputs_cannot_be_materials(signoff, name):
    from harness_builder import cli
    options = cli._parser().parse_args(['plan', '--materials', str(signoff / name)])
    assert not planning.preview(signoff, None, options=options)['plan_id']
    cfg = signoff / 'project.toml'
    data = tomllib.loads(cfg.read_text())
    data['materials'] = {'paths': [name]}
    cfg.write_text(task_toml.dump_toml(data))
    assert not planning.preview(signoff, None)['plan_id']
