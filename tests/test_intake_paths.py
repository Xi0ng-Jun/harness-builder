"""Delegated intake stops at plan; no real model or Docker is required."""
import io
import json
import os
from pathlib import Path
import subprocess
import sys

import pytest

from harness_builder import evaluation, planning, project, qualification, simple, setup
from project_support import make_runtime
from test_operator_flow import operator
from test_paired import tickets, install_stub
from test_simple import signoff


def send(operator, monkeypatch, draft, *flags, code=0):
    monkeypatch.setattr(sys, 'stdin', io.StringIO(json.dumps(draft)))
    return operator('connect', *flags, code=code)


def complete(draft):
    draft['agent']['model'] = draft['developer']['model'] = 'example'
    draft['evaluation']['scores'] = [1, 0, 0]
    return draft


def test_no_program_same_inputs(tickets, operator, monkeypatch, tmp_path):
    Path('route.py').unlink()
    missing = operator('connect', code=1)
    assert 'claude-code' in missing['available_agents']
    draft = complete(operator('connect', '--agent', 'claude-code')['draft'])
    assert draft['agent']['runtime'] == '@claude-code'
    assert not send(operator, monkeypatch, draft, '--check')['issues']
    assert send(operator, monkeypatch, draft, '--apply')['created']
    plan = operator('plan')
    assert plan['program']['product'] == 'claude-code'
    stage = simple.stage(tickets, tmp_path / 'stage')
    site = project.load_site(stage / 'site.toml')
    config = project.load_project(stage / 'project.toml', site_path=site.path)
    staged = planning.resolve(config, site, target='deliver')
    assert staged.inputs and staged.summary['evaluation_id'] == plan['evaluation_id']
    original = simple.resolve_plan(tickets, None, exam=False, test=False, options=None)
    assert qualification.identity(original.inputs) == qualification.identity(staged.inputs)
    assert stage.joinpath('tasks/D01/environment/input.txt').read_bytes() == Path('tickets/dev/D01.txt').read_bytes()
    assert stage.joinpath('tasks/D01/tests/grading/score.py').read_bytes() == Path('score.py').read_bytes()
    assert not (stage / 'runtime').exists()
    assert site.products['hb-file-program'] == site.products['claude-code']
    assert not Path('state').exists() and not Path('.hb').exists()


def test_nested_arbitrary_names_and_retired_files(tickets, operator, monkeypatch):
    Path('src/current').mkdir(parents=True)
    Path('src/archive').mkdir()
    Path('src/archive/old.py').write_text('raise SystemExit(99)')
    Path('route.py').rename('src/current/x17.py')
    Path('score.py').rename('src/current/measure.py')
    Path('prompt.txt').rename('src/current/spec.md')
    Path('sets').mkdir()
    Path('tickets').rename('sets/queries')
    Path('answers').rename('sets/labels')
    Path('sets/labels/holdout/canary.py').write_text('PRIVATE')
    inv = operator('start', '--discover')
    assert 'src/current/x17.py' in inv['discovery']['scripts']
    assert 'canary' not in json.dumps(inv) and 'old.py' not in json.dumps(inv)
    Path('sets/labels/holdout/canary.py').unlink()
    result = operator('connect', code=1)
    assert result['draft']['tasks']['path'] == 'sets/queries'
    assert not result['draft']['agent']['runtime']
    draft = complete(result['draft'])
    draft['agent'].update(runtime='src/current/x17.py', editable=['src/current/spec.md'])
    draft['evaluation']['rule'] = 'src/current/measure.py'
    assert send(operator, monkeypatch, draft, '--apply')['created']
    assert operator('plan')['split']['exam'] == ['H01', 'H02']


@pytest.mark.parametrize('product,entry', [('dsh', 'dsh'), ('claude-code', 'claude')])
def test_reused_binary_and_generated_prompt(tickets, operator, monkeypatch, tmp_path, product, entry):
    Path('route.py').unlink()
    Path('prompt.txt').unlink()
    if product == 'dsh':
        make_runtime(tmp_path / 'signoff/study/runtimes/dsh', product)
    site = project.load_site(Path(os.environ['HB_SITE']))
    binary = site.products[product] / 'bin' / entry
    binary.write_text('#!/bin/sh\ncat\n')
    draft = complete(operator('connect', '--agent', product)['draft'])
    assert draft['agent']['editable'] == ['@task']
    assert send(operator, monkeypatch, draft, '--apply')['created']
    before = operator('plan')
    assert before['program']['editable'] == ['task.md'] and not Path('task.md').exists()
    stage = simple.stage(tickets, tmp_path / 'stage')
    config = project.load_project(stage / 'project.toml', site_path=stage / 'site.toml')
    scene, _ = setup.setup(config, project.load_site(stage / 'site.toml'), qualification=True)
    simple.validate_candidate(scene, scene.initial_harness)
    fixed = tmp_path / 'fixed.json'
    fixed.write_text(json.dumps(dict(model='example', settings={})))
    launch = tmp_path / 'launch.py'
    launch.write_text((scene.root / 'launch.py').read_text().replace('/opt/hb/product', str(site.products[product]))
                      .replace('/opt/hb/fixed.json', str(fixed)))
    env = dict(PATH=os.defpath, HB_HARNESS=str(scene.initial_harness), HB_LOGS=str(tmp_path),
               HB_MODEL_URL='http://localhost', HB_MODEL_KEY='test-only')
    task = (stage / 'tasks/D01/instruction.md').read_text()
    proc = subprocess.run([sys.executable, '-I', '-B', launch], input=task, text=True, env=env,
                          check=True, capture_output=True, timeout=5)
    assert proc.stdout == (scene.initial_harness / 'task.md').read_text() + '\n\n' + task
    binary.write_text('#!/bin/sh\nexit 1\n')
    assert operator('plan')['plan_id'] != before['plan_id']


def test_public_handoff(tickets, operator, tmp_path):
    dest = tmp_path / 'handoff'
    Path('rules.md').write_text('Fixed: exact match only.')
    Path('answers/dev/D01.json').write_text('private-canary')
    Path('tickets/holdout/H01.txt').write_text('reserved-canary')
    Path('.env').write_text('secret-canary')
    row = operator('connect', '--handoff', '../handoff', '--include', 'rules.md')
    assert row['included'] == ['rules.md'] and not Path('project.toml').exists()
    assert sorted(str(p.relative_to(dest)) for p in dest.rglob('*') if p.is_file()) == [
        'context.json', 'draft.json', 'public/rules.md']
    assert all('canary' not in p.read_text() for p in dest.rglob('*') if p.is_file())
    assert json.loads((dest / 'draft.json').read_text()) == operator('connect')['draft']
    operator('connect', '--handoff', str(dest), code=1)
    operator('connect', '--handoff', 'inside', code=1)


@pytest.mark.parametrize('name', ['answers/dev/D01.json', 'tickets/holdout/H01.txt', '../signoff/site.toml',
                                  'labels.py', 'hardlink.txt', '.env', 'state/notes.md'])
def test_refuse_private_export(tickets, operator, tmp_path, name):
    Path('labels.py').symlink_to('answers/dev/D01.json')
    Path('hardlink.txt').hardlink_to('tickets/holdout/H01.txt')
    Path('.env').touch()
    Path('state').mkdir()
    Path('state/notes.md').touch()
    dest = tmp_path / 'export'
    operator('connect', '--handoff', str(dest), '--include', name, code=1)
    assert not dest.exists()


def test_reject_linked_material(tickets, operator, monkeypatch):
    (tickets / 'notes/guide.md').hardlink_to('answers/dev/D01.json')
    send(operator, monkeypatch, complete(operator('connect')['draft']), '--apply', code=1)
    assert not Path('project.toml').exists()


def test_inspect_interface_and_custom_split(tickets, operator, monkeypatch):
    Path('route.py').write_text('''import argparse, os
p = argparse.ArgumentParser()
p.add_argument('--input', required=True)
p.add_argument('--config', default='secret-canary')
print(os.getenv('BUSINESS_MODEL'))
raise SystemExit('do not execute')
''')
    for tree, new in [('answers', 'expected-files'), ('tickets', 'raw')]:
        Path(tree, 'dev').rename(Path(tree, 'tune'))
        Path(tree, 'holdout').rename(Path(tree, 'sealed'))
        Path(tree).rename(new)
    row = operator('start', '--inspect-script', 'route.py')
    assert 'secret-canary' not in json.dumps(row)
    assert row['interfaces']['route.py'] == dict(arguments=['--input', '--config'], env=dict(model='BUSINESS_MODEL'))
    draft = complete(operator('connect', '--inputs', 'raw', '--labels', 'expected-files',
                              '--practice-value', 'tune', '--exam-value', 'sealed')['draft'])
    draft['agent']['args'] = ['--config', '{prompt}', '--input', '{input}', '{stdout}']
    assert send(operator, monkeypatch, draft, '--apply')['created']
    assert operator('plan')['split']['exam'] == ['H01', 'H02']


@pytest.mark.parametrize('shared', [False, True])
def test_validation_handoff_is_not_authorization(tickets, operator, tmp_path, monkeypatch, shared):
    install_stub(tmp_path)
    options = ['--time-limit', '15m'] if shared else []
    draft = complete(operator('connect')['draft'])
    assert send(operator, monkeypatch, draft, '--apply', *options)['created']
    plan = operator('plan', '--test')
    assert plan['ready'] and plan['launch_ready']
    description = planning.describe(plan)
    assert ('Optimization: default 30 min after separate approval' in description) == (not shared)
    assert 'Delivery: static' not in description
    if shared:
        assert plan['next_command'] == ['hb-host', 'go', '--detach'] and 'deadline' in plan
    else:
        assert plan['next_command'] == ['hb-host', '--json', 'optimize']
        preview = operator('optimize')
        assert preview['plan_id'] != plan['plan_id'] and preview['experiment']['seconds'] == 1800
    assert not Path('.hb').exists() and not Path('state').exists()


def test_build_identity_is_closed(tmp_path):
    folder = tmp_path / 'tests'
    folder.mkdir()
    compose = folder / 'docker-compose.yaml'
    compose.write_text(evaluation.VERIFIER_BUILD)
    spec = {'verifier': {'environment_mode': 'separate'}}
    dockerfile = folder / 'Dockerfile'
    good = 'ARG BASE=example@sha256:' + '1' * 64 + '\nFROM ${BASE}\n'
    dockerfile.write_text(good)
    evaluation._check_images(tmp_path, spec)
    with pytest.raises(evaluation.UnpinnedImage):
        evaluation._check_images(tmp_path, spec, build_args={'BASE': 'other:latest'})
    for text in ('FROM ${BASE}', 'ARG BASE=python:latest\nFROM ${BASE}', 'ARG BASE\n' + good,
                 good + 'FROM extra:latest', good.replace('example', '${NAME}')):
        dockerfile.write_text(text)
        with pytest.raises(evaluation.UnpinnedImage):
            evaluation._check_images(tmp_path, spec)
    dockerfile.write_text(good)
    compose.write_text(evaluation.VERIFIER_BUILD + '    image: mutable\n')
    with pytest.raises(evaluation.UnpinnedImage):
        evaluation._check_images(tmp_path, spec)


def test_only_show_table_columns(tickets, operator):
    Path('data.csv').write_text('key,input,label\nS,secret1,secret2\n')
    Path('data.jsonl').write_text('{"input":"secret1","answer":"secret2"}\n')
    result = operator('start', '--inspect-table', 'data.csv', '--inspect-table', 'data.jsonl')
    assert result['columns'] == {'data.csv': ['key', 'input', 'label'], 'data.jsonl': ['input', 'answer']}
    assert 'secret' not in json.dumps(result)
    operator('connect', '--table', 'data.csv', '--per-case', '--input-field', 'label', '--label-field', 'input', code=1)


@pytest.mark.parametrize('pair', [('path', 'labels'), ('practice_dir', 'exam_dir')])
def test_refuse_inverted_roots(tickets, operator, monkeypatch, pair):
    draft = complete(operator('connect')['draft'])
    tasks = draft['tasks']
    a, b = pair
    tasks[a], tasks[b] = tasks[b], tasks[a]
    if a == 'practice_dir':
        tasks['practice'], tasks['exam'] = tasks['exam'], tasks['practice']
    result = send(operator, monkeypatch, draft, '--apply', code=1)
    assert result['issues'][0]['code'] == 'SPLIT_REQUIRED' and not Path('project.toml').exists()
