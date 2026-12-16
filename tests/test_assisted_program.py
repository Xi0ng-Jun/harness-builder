import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import time
import tomllib

import pytest

from harness_builder import cli, simple, task_toml, tasks_check, trial
from test_operator_flow import operator
from test_paired import tickets, create, install_stub
from test_simple import signoff


def test_bounded_paired_trial_and_exposure(tickets, monkeypatch, operator):
    end = int(time.time()) + 600
    monkeypatch.setenv('HB_INTAKE_DEADLINE', str(end))
    create(operator, monkeypatch, options=['--time-limit', '2h'])
    monkeypatch.delenv('HB_INTAKE_DEADLINE')
    path = Path('project.toml')
    draft = tomllib.loads(path.read_text())
    assert draft['deadline'] == end
    window = operator('plan')['window']
    assert 0 < window['remaining_seconds'] <= 600 and window['validation_cases'] == 4
    assert window['estimated_duration_seconds'] is None
    assert operator('try', 'H01', code=1)['issues'][0]['code'] == 'REQUEST_REFUSED'
    proposal = operator('try', 'D01', code=1)
    assert proposal['next_action'] == 'confirm_trial'
    assert proposal['budget']['requests'] == 3 and proposal['budget']['seconds'] <= 180
    assert not trial.read(tickets)

    def execute(state, tid):
        assert list(state.scenario.tasks) == ['D01'] and state.scenario.exam == ()
        assert trial.read(tickets) and state.scenario.limits['run_budget']['requests'] == 3
        return dict(score=1, usage={'requests': 1}, invalid={'verdict': 'valid'})

    monkeypatch.setattr(trial, '_execute', execute)
    approved = ['try', 'D01', '--accept-plan', proposal['plan_id']]
    assert operator(*approved)['score'] == 1
    assert operator(*approved, code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
    assert operator('plan')['plan_id']
    for folder, ext in [('tickets', '.txt'), ('answers', '.json')]:
        Path(folder, 'dev', 'D01' + ext).rename(Path(folder, 'holdout', 'Other' + ext))
    draft['tasks']['practice'].remove('D01')
    draft['tasks']['exam'].append('Other')
    path.write_text(task_toml.dump_toml(draft))
    assert operator('plan', code=1)['issues'][0]['code'] == 'EXAM_EXPOSED'


def test_one_validation_is_not_launch_authority(tickets, operator, monkeypatch, tmp_path):
    install_stub(tmp_path)
    create(operator, monkeypatch)
    run, calls = tasks_check._run, []

    def track(config, dest, row, *args):
        calls.append(row['id'])
        run(config, dest, row, *args)

    monkeypatch.setattr(tasks_check, '_run', track)
    for args in [('H01',), ('D02', '--exam'), ('unknown',)]:
        assert operator('plan', '--test-one', *args, code=1)['issues']
    assert not calls and not Path('task-check').exists()
    result = operator('plan', '--test-one', 'D02')
    assert not result['ready'] and not result['launch_ready']
    assert result['next_command'] == ['hb-host', 'plan', '--test']
    assert result['sample']['reference'] == 1 and result['sample']['wrong'] == 0
    assert result['sample']['expected']['nop'] == 0 and result['sample']['passed']
    assert not Path('state').exists() and not trial.read(tickets)
    assert operator('plan', code=1)['validation_progress']['reported'] == 1
    assert operator('go', '--accept-plan', result['plan_id'], code=1)['issues']
    assert calls == ['D02']
    plan = operator('plan', '--test')
    assert plan['ready'] and plan['validation']['resumed'] == ['D02']
    assert operator('plan', '--test-one', 'D02')['sample']['passed']
    assert operator('plan')['ready'] and calls == ['D02', 'D01', 'H01', 'H02']
    Path('prompt.txt').write_text('different content')
    assert not operator('plan', '--test-one', 'D02')['ready']
    assert calls.count('D02') == 2


def test_just_one(tickets, operator, monkeypatch, tmp_path):
    install_stub(tmp_path)
    for tree in ['tickets', 'answers']:
        shutil.rmtree(Path(tree, 'holdout'))
        next(Path(tree, 'dev').glob('D02.*')).unlink()
    assert create(operator, monkeypatch, options=['--time-limit', '10m'])['next_action'] == 'confirm_trial'
    sample = operator('plan', '--test-one', 'D01')
    assert sample['sample']['passed'] and not sample['ready']
    assert sample['next_command'] == ['hb-host', 'try', 'D01']
    assert operator('try', 'D01', code=1)['next_action'] == 'confirm_trial'
    assert not operator('plan', code=1)['ready']


@pytest.mark.parametrize('value', ['', '{}', '{"queue":"PAY"}', '{"queue":"PAY","priority":"P1"}'])
def test_wrong_must_test_contents(tickets, operator, monkeypatch, value):
    Path('bad.json').write_text(value)
    result = create(operator, monkeypatch, lambda d: d['evaluation'].update(wrong='bad.json'), code=1)
    assert result['issues'][0]['code'] == 'WRONG_SAMPLE_REQUIRED'


def test_explicit_invocation_and_dependencies(tickets, operator, monkeypatch, tmp_path):
    Path('route.py').write_text('''import argparse, os
from pathlib import Path
from helper import text
p = argparse.ArgumentParser()
p.add_argument('--settings')
p.add_argument('-s', '--source', required=True)
p.add_argument('--target')
a = p.parse_args()
assert Path(a.settings, 'prompt.txt').is_file() and Path(a.settings, 'extra.cfg').is_file()
assert os.environ['APP_MODEL'] and Path(a.source).read_text()
Path(a.target).write_text(text)
''')
    Path('helper.py').write_text('text = \'{"queue":"PAY","priority":"P1"}\'')
    Path('extra.cfg').write_text('french')
    Path('metric.py').write_text('''import json,sys
from pathlib import Path
gold, output = map(Path, sys.argv[2:])
print(json.dumps({'exact':int(output.exists() and json.loads(gold.read_text()) == json.loads(output.read_text())), 'notes':'detail'}))
''')
    Path('score.py').unlink()
    Path('notes/guide.txt').write_text('material')
    row = operator('connect', code=1)
    assert row['next_action'] == 'complete_inputs'
    draft = row['draft']
    draft['agent'].update(runtime='route.py', model='solve', files=['helper.py'],
                          editable=['prompt.txt','extra.cfg'],
                          args=['--settings','{harness}','--source','{input}','--target','{output}'])
    draft['developer'].update(model='dev')
    draft['limits'] = {'run_budget': {'requests': 2}}
    draft['evaluation'].update(rule='metric.py', field='exact', args=['--metric','{label}','{submission}'], scores=[1,0,0])
    draft['materials']['paths'] = ['notes/guide.txt']
    monkeypatch.setattr(sys, 'stdin', io.StringIO(json.dumps(draft)))
    assert operator('connect', '--apply')['created']
    plan = operator('plan')
    assert plan['budget']['per_run']['requests'] == 2 and plan['materials']
    dest = simple.stage(tickets, tmp_path / 'staged')
    work = dest / 'tasks/D01/environment'
    subprocess.run([dest / 'runtime/run', dest / 'adapter/harness'], cwd=work,
                   env=dict(PATH=os.defpath, HB_MODEL='stub'), check=True)
    assert simple.grade(work.parent / 'tests', work) == 1
    assert operator('try', 'D01', code=1)['budget']['requests'] == 2
    Path('helper.py').write_text('text = "changed"')
    assert operator('plan')['plan_id'] != plan['plan_id']


def test_unselected_split_and_local_import(tickets, operator, monkeypatch):
    Path('tickets/validation').mkdir()
    Path('helper.py').write_text('text = 0')
    Path('route.py').write_text('import helper')
    row = operator('connect', code=1)
    assert row['unselected'] == ['tickets/validation']
    d = row['draft']
    d['agent'].update(model='s', runtime='route.py')
    d['developer']['model'] = 'd'
    d['evaluation']['scores'] = [1, 0, 0]
    monkeypatch.setattr(sys, 'stdin', io.StringIO(json.dumps(d)))
    assert operator('connect', '--apply', code=1)['issues'][0]['code'] == 'DEPENDENCY_REQUIRED'


def test_select_ambiguous_scripts(tickets, monkeypatch, capsys):
    Path('score.py').rename('business_metric.py')
    Path('chart.py').write_text('raise RuntimeError')
    responses = iter(['route.py', 'business_metric.py', 'model', '', '1 0 0', 'yes'])
    monkeypatch.setattr('builtins.input', lambda _: next(responses))
    monkeypatch.setattr(sys.stdin, 'isatty', lambda: True)
    assert cli.main(['connect', '--apply']) == 0
    data = tomllib.loads(Path('project.toml').read_text())
    assert data['agent']['runtime'] == 'route.py' and data['agent']['env']['key'] == 'SUPPORT_KEY'
    assert data['evaluation']['rule'] == 'business_metric.py'


def test_stdio_number_metric(tickets, operator, tmp_path, monkeypatch):
    Path('route.py').write_text('''import sys
from pathlib import Path
assert Path(sys.argv[1]).read_text() and sys.stdin.read()
print('{"queue":"PAY","priority":"P1"}')
''')
    Path('score.py').write_text('''import json,sys
from pathlib import Path
gold,pred=map(Path,sys.argv[1:])
print(int(pred.exists() and json.loads(gold.read_text()) == json.loads(pred.read_text())))
''')
    def edit(data):
        data['agent']['args'] = ['{prompt}', '{stdin}', '{stdout}']
        data['evaluation']['field'] = '$'
    create(operator, monkeypatch, edit)
    dest = simple.stage(tickets, tmp_path / 'stdio')
    work = dest / 'tasks/D01/environment'
    subprocess.run([dest / 'runtime/run', dest / 'adapter/harness/prompt.txt'], cwd=work,
                   env=dict(PATH=os.defpath), check=True, timeout=5)
    assert simple.grade(work.parent / 'tests', work) == 1


def test_check_repair_without_overwrite(tickets, operator, monkeypatch):
    create(operator, monkeypatch)
    path = Path('project.toml')
    data = tomllib.loads(path.read_text())
    data['agent']['args'] = ['--source', '{input}']
    monkeypatch.setattr(sys, 'stdin', io.StringIO(json.dumps(data)))
    assert operator('connect', '--check', code=1)['issues'][0]['code'] == 'ARGUMENTS_REQUIRED'
    assert 'args' not in tomllib.loads(path.read_text())['agent']


def test_business_model_calls_are_not_intake(monkeypatch, tickets, operator):
    monkeypatch.setenv('HB_INTAKE_DEADLINE', str(int(time.time()) + 300))
    monkeypatch.setattr(trial, 'run', lambda _: pytest.fail('interactive trial in intake'))
    assert cli.main(['try', 'D01']) == 1
    assert operator('doctor', '--model', 'stub', code=1)['issues'][0]['code'] == 'INTAKE_ONLY'
    assert operator('plan', '--exam', code=1)['issues'][0]['code'] == 'INTAKE_ONLY'
