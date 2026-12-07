"""hb-host tasks check --run through the CLI, with a fake Harbor; never calls Docker."""
import json
from pathlib import Path
import shutil
import sys
import tomllib

import pytest

from test_project_setup import call, configured  # noqa: F401  (fixture)
from test_tasks_check import stub_taskset, write_task

# Stands in for the Harbor CLI; qualify.py, score.py and version_agent.py are the real
# ones. The task id says what goes wrong.
HARBOR = r'''
import asyncio, json, os, shlex, sys
from pathlib import Path
from types import SimpleNamespace
cfg = Path(sys.argv[3]); job = json.loads(cfg.read_bytes())
assert sys.argv[1:3] == ['run', '--config']
assert not any(k.startswith('HB_') for k in os.environ)
assert job['n_attempts'] == 1 and job['retry']['max_retries'] == 0
task = Path(job['tasks'][0]['path']); case = task.name
jobdir = Path(job['jobs_dir']) / job['job_name']; trial = jobdir / 'trial'
logs = trial / 'agent'; logs.mkdir(parents=True)
phase = job['job_name'].split('-')[1]
service = json.loads((cfg.parent / 'compose.yaml').read_bytes())['services']['main']
assert service['network_mode'] == 'none'
assert job['verifier']['disable'] == (phase == 'version')
agent, = job['agents']; meta = {}; score = 0.75; failed = None
if phase == 'oracle' and case == 'no-image':
    print('failed to build the image', file=sys.stderr); sys.exit(3)
if phase in ('oracle', 'nop'):
    assert agent == {'name': phase} and not service['volumes']; name = phase
    if phase == 'oracle':
        (trial / 'artifacts').mkdir(); (trial / 'artifacts/answer').write_text('correct')
        row = dict(source='/work/answer', destination='artifacts/answer', status='ok')
        (trial / 'artifacts/manifest.json').write_text(json.dumps([row]))
    elif case != 'tie':
        score = 0
elif phase == 'score':
    assert agent['import_path'] == 'score_agent:SubmissionAgent'; name = 'hb-submission'
    sub = json.loads((cfg.parent / 'submission.json').read_bytes())
    restored = sum(1 for rel in sub.values() if rel is not None and (cfg.parent / 'inputs' / rel).exists())
    meta = {'restored': restored}
    answer = (cfg.parent / 'inputs/work/answer').read_text()
    if answer == 'correct':
        score = 0.5 if case == 'drift' else 0.75
    else:
        score = 0.25
    checks = ('network_none', 'not_privileged', 'required_mounts_readonly', 'only_expected_mounts')
    (cfg.parent / 'isolation.json').write_text(json.dumps(dict.fromkeys(checks, True)))
else:
    assert phase == 'version' and agent['import_path'] == 'version_agent:VersionAgent'
    name = 'hb-version'; vol, = service['volumes']; src, dst, mode = vol.rsplit(':', 2)
    assert dst == '/opt/hb/product' and mode == 'ro'
    sys.modules['harbor.agents.base'] = SimpleNamespace(BaseAgent=object)
    import isolation, version_agent
    def docker(args, **kwargs):
        if args[:2] == ['docker', 'ps']: return 'stub'
        mounts = [dict(Source=src, Destination=dst, Type='bind', RW=False),
                  dict(Source=str(trial / 'artifacts/logs/artifacts'), Destination='/logs/artifacts',
                       Type='bind', RW=True)]
        return json.dumps([dict(Mounts=mounts, HostConfig=dict(NetworkMode='none', Privileged=False))])
    isolation.subprocess.check_output = docker
    class Env:
        default_user = 'worker'
        async def exec(self, command, timeout_sec):
            args = shlex.split(command)
            if args[1] == 'python3':
                assert args[-1] == 'worker'
                return SimpleNamespace(return_code=0, stdout='hb-python-ok', stderr='')
            assert args[1:] == ['/opt/hb/product/bin/dsh', '--version']
            if case == 'broken':
                return SimpleNamespace(return_code=127, stdout='', stderr='dsh: libfoo.so not found')
            return SimpleNamespace(return_code=0, stdout='dsh 1.0', stderr='')
    ctx = SimpleNamespace(); a = version_agent.VersionAgent(); a.logs_dir = logs; env = Env()
    try:
        asyncio.run(a.setup(env)); asyncio.run(a.run('', env, ctx)); meta = ctx.metadata
    except Exception as e:
        failed = {'exception_type': type(e).__name__, 'exception_message': str(e)}
stats = dict(n_completed_trials=1, n_errored_trials=int(failed is not None), n_cancelled_trials=0,
             n_retries=0, n_running_trials=0, n_pending_trials=0)
(jobdir / 'result.json').write_text(json.dumps(dict(finished_at='now', n_total_trials=1, stats=stats)))
(trial / 'result.json').write_text(json.dumps(dict(
    task_id={'path': str(task)}, agent_info={'name': name}, finished_at='now', trial_name='trial',
    exception_info=failed, agent_execution={'finished_at': 'now'}, verifier={'finished_at': 'now'},
    verifier_result={'rewards': {'reward': score}}, agent_result={'metadata': meta})))
'''

PRACTICE, EXAM = ['good', 'tie', 'drift'], ['broken', 'no-image']


@pytest.fixture
def built(configured, tmp_path, capsys):  # noqa: F811
    root, site = configured
    shutil.rmtree(root / 'tasks')
    for tid in PRACTICE + EXAM:
        write_task(root / 'tasks', tid)
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text().replace('["example-practice"]', json.dumps(PRACTICE))
                   .replace('["example-exam"]', json.dumps(EXAM)))
    harbor = tmp_path / 'harbor'
    harbor.write_text(f'#!{sys.executable}\n{HARBOR}')
    harbor.chmod(0o755)
    site.write_text(site.read_text().replace('"/usr/bin/true"', f'"{harbor}"'))
    assert call(site, 'setup') == 0
    capsys.readouterr()
    return root, site


def run(site, capsys, *args, code):
    assert call(site, 'tasks', 'check', '--run', *args) == code
    captured = capsys.readouterr()
    return captured.out.splitlines(), captured.err


def test_every_task_runs_and_each_failure_says_where(built, capsys):
    root, site = built
    lines, err = run(site, capsys, code=1)
    assert not err
    out = Path(lines[0].removeprefix('results: '))
    assert out.parent == root / 'task-check' and out.name.endswith('Z')
    rows = {x.split()[2]: x for x in lines[1:-1]}
    assert list(rows) == PRACTICE + EXAM
    assert rows['good'] == 'ok       practice  good      reference 0.75  nop 0  replay 0.75  product ok'
    expected = {
        'tie': ('nop', 'the reference score 0.75 is not above the nop score 0.75', 'tie/nop/harbor.log'),
        'drift': ('replay', 'score.py gave 0.5 for the reference outputs, not 0.75', 'drift/replay/score.log'),
        'broken': ('product', '/opt/hb/product/bin/dsh --version exited with status 127: dsh: libfoo.so not found',
                   'broken/version/harbor.log'),
        'no-image': ('reference', 'Harbor exited with status 3', 'no-image/oracle/harbor.log'),
    }
    for tid, (step, reason, log) in expected.items():
        assert rows[tid].startswith('PROBLEM') and f'failed at {step}: ' in rows[tid]
        assert reason in rows[tid] and f'(see {log})' in rows[tid]
    assert lines[-1] == f'5 tasks, 4 with problems; details in {out}'
    summary = json.loads((out / 'summary.json').read_text())
    assert summary['project'] == str(root / 'project.toml')
    tasks = {t['id']: t for t in summary['tasks']}
    assert tasks['good']['ok'] and tasks['good']['passed'] and tasks['good']['product'] == 'ok'
    assert (tasks['good']['reference'], tasks['good']['nop'], tasks['good']['replay']) == (0.75, 0, 0.75)
    for tid, (step, reason, log) in expected.items():
        t = tasks[tid]
        assert not t['ok'] and not t['passed'] and t['step'] == step and reason in t['error']
        assert t['log'] == str(out / log) and Path(t['log']).is_file()
        assert t['traceback'] == str(out / tid / 'traceback.txt')
        assert 'Traceback' in Path(t['traceback']).read_text()
    assert 'failed to build the image' in (out / 'no-image/oracle/harbor.log').read_text()
    assert not (root / 'state').exists()


def test_named_task_out_and_materials(built, capsys, tmp_path):
    root, site = built
    lines, _ = run(site, capsys, 'good', '--out', str(tmp_path / 'mine'), code=0)
    assert lines == [f'results: {tmp_path / "mine"}',
                     'ok       practice  good  reference 0.75  nop 0  replay 0.75  product ok',
                     f'1 tasks, 0 with problems; details in {tmp_path / "mine"}']
    assert [t['id'] for t in json.loads((tmp_path / 'mine/summary.json').read_text())['tasks']] == ['good']
    _, err = run(site, capsys, 'good', '--out', str(tmp_path / 'mine'), code=1)
    assert 'is not empty' in err
    # The results hold exam tasks' reference outputs: not inside the materials ...
    _, err = run(site, capsys, 'good', '--out', str(root / 'materials/check'), code=1)
    assert 'materials' in err and 'the task check results' in err
    assert not (root / 'materials/check').exists()
    # ... and the materials not inside the default results folder.
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text().replace('paths = ["materials"]', 'paths = ["task-check/old"]'))
    assert call(site, 'tasks', 'check') == 1
    assert 'the task check results' in capsys.readouterr().err


def test_changed_project_asks_for_setup(built, capsys):
    root, site = built
    with (root / 'project.toml').open('a') as f:
        f.write('\n# edited\n')
    _, err = run(site, capsys, 'good', code=1)
    assert 'changed since the last setup; run hb-host setup again' in err
    assert call(site, 'setup') == 0
    capsys.readouterr()
    (root / 'tasks/good/instruction.md').write_text('revised')
    _, err = run(site, capsys, 'good', code=1)
    assert 'task good' in err and 'run hb-host setup again' in err
    assert not (root / 'task-check').exists()


def test_without_setup(configured, capsys):  # noqa: F811
    root, site = configured
    _, err = run(site, capsys, code=1)
    assert 'run hb-host setup first' in err


@pytest.fixture
def saved(built, monkeypatch, capsys, tmp_path):
    root, site = built
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text().replace(json.dumps(PRACTICE), json.dumps(PRACTICE[:2]))
                   .replace(json.dumps(EXAM), json.dumps(PRACTICE[2:])))
    stub_taskset(monkeypatch, reference='saved_artifact', status='proposed',
                 practice=PRACTICE[:2], exam=PRACTICE[2:])
    assert call(site, 'setup') == 0
    assert '\nnote: the split of task set stub is a proposal' in capsys.readouterr().out
    product = tmp_path / 'saved-product'
    (product / 'artifacts/work').mkdir(parents=True)
    (product / 'artifacts/work/answer').write_text('correct')
    return root, site, product


def test_saved_reference(saved, capsys):
    root, site, product = saved
    lines, _ = run(site, capsys, 'good', '--reference', str(product), '--score', '0.75', code=0)
    assert lines[0].startswith('note: the split of task set stub is a proposal')
    assert lines[2] == 'ok       practice  good  reference 0.75  nop 0  replay 0.75  product ok'
    out = Path(lines[1].removeprefix('results: '))
    assert not (out / 'good/oracle').exists()
    task, = json.loads((out / 'summary.json').read_text())['tasks']
    assert task['saved_reference'] == str(product) and task['passed']
    lines, _ = run(site, capsys, code=1)  # without --reference nothing can run
    assert all('not run: this task set has no reference solutions' in x for x in lines[2:-1])


def test_saved_reference_misuse(saved, capsys):
    root, site, product = saved
    _, err = run(site, capsys, 'good', 'tie', '--reference', str(product), '--score', '0.75', code=1)
    assert 'name exactly one TASK' in err
    _, err = run(site, capsys, 'good', '--reference', str(product), code=1)
    assert 'give --reference DIR and --score N together' in err
    _, err = run(site, capsys, 'good', '--reference', str(root), '--score', '1', code=1)
    assert 'no artifacts/ folder' in err


def test_reference_for_a_set_with_solutions(built, capsys, tmp_path):
    root, site = built
    _, err = run(site, capsys, 'good', '--reference', str(tmp_path), '--score', '1', code=1)
    assert 'task good has its own reference solution' in err


def test_defaults_toml_end_to_end_check_setup_and_run(configured, tmp_path, capsys):  # noqa: F811
    root, site = configured
    shutil.rmtree(root / 'tasks')
    (root / 'tasks').mkdir()
    (root / 'tasks/defaults.toml').write_text(
        'schema_version = 1\n'
        '[verifier]\n'
        'environment_mode = "separate"\n'
        '[environment]\n'
        'network_mode = "no-network"\n'
        'build_timeout_sec = 1800.0\n'
        'cpus = 8\n'
        'memory_mb = 4096\n'
        'storage_mb = 10240\n'
        '[verifier.environment]\n'
        'network_mode = "no-network"\n'
        'build_timeout_sec = 1800.0\n'
        'cpus = 8\n'
        'memory_mb = 4096\n'
        'storage_mb = 10240\n'
        'docker_image = "verifier:1"\n'
        '[agent]\n'
        'user = "worker"\n',
        encoding='utf-8',
    )
    good = write_task(
        root / 'tasks',
        'good',
        toml='schema_version = "1.3"\nartifacts = ["/work/answer"]\n[environment]\ncpus = 4\n',
    )
    (good / 'tests/test.sh').unlink()
    write_task(root / 'tasks', 'other')
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text().replace('["example-practice"]', '["good"]')
                   .replace('["example-exam"]', '["other"]'))
    harbor = tmp_path / 'harbor'
    harbor.write_text(f'#!{sys.executable}\n{HARBOR}')
    harbor.chmod(0o755)
    site.write_text(site.read_text().replace('"/usr/bin/true"', f'"{harbor}"'))

    assert call(site, 'tasks', 'check') == 0, capsys.readouterr().out
    capsys.readouterr()
    assert call(site, 'setup') == 0, capsys.readouterr().err
    capsys.readouterr()

    for staged_toml in (root / 'scenario/tasks/good/task.toml',
                        root / 'scenario/practice/good/task.toml'):
        parsed = tomllib.loads(staged_toml.read_text(encoding='utf-8'))
        assert parsed['schema_version'] == '1.3'
        assert parsed['verifier']['environment_mode'] == 'separate'
        assert parsed['environment']['cpus'] == 4
        assert parsed['environment']['memory_mb'] == 4096
        assert parsed['environment']['network_mode'] == 'no-network'
        assert parsed['verifier']['environment']['cpus'] == 8

    lines, err = run(site, capsys, 'good', '--out', str(tmp_path / 'out1'), code=0)
    assert not err
    assert lines[1] == 'ok       practice  good  reference 0.75  nop 0  replay 0.75  product ok'

    # Modifying defaults.toml after setup causes tasks check --run to refuse.
    (root / 'tasks/defaults.toml').write_text(
        (root / 'tasks/defaults.toml').read_text(encoding='utf-8').replace('memory_mb = 4096', 'memory_mb = 8192'),
        encoding='utf-8',
    )
    _, err = run(site, capsys, 'good', '--out', str(tmp_path / 'out2'), code=1)
    assert 'changed since the last setup; run hb-host setup again' in err

    # Deleting defaults.toml after setup causes tasks check --run to refuse.
    (root / 'tasks/defaults.toml').unlink()
    _, err = run(site, capsys, 'other', '--out', str(tmp_path / 'out3'), code=1)
    assert 'changed since the last setup; run hb-host setup again' in err


def test_adding_defaults_toml_after_setup_asks_for_setup(built, capsys):
    root, site = built
    (root / 'tasks/defaults.toml').write_text('[environment]\nmemory_mb = 2048\n', encoding='utf-8')
    _, err = run(site, capsys, 'good', code=1)
    assert 'changed since the last setup; run hb-host setup again' in err


def test_wrong_sample_passes_and_fails(built, capsys, tmp_path):
    root, site = built
    wrong = tmp_path / 'samples/wrong'
    (wrong / 'artifacts/work').mkdir(parents=True)
    (wrong / 'artifacts/work/answer').write_text('wrong')
    out_ok = tmp_path / 'out-ok'
    lines, err = run(site, capsys, 'good', '--wrong', str(wrong), '--out', str(out_ok), code=0)
    assert not err
    assert lines == [
        f'results: {out_ok}',
        'ok       practice  good  reference 0.75  nop 0  replay 0.75  wrong 0.25  product ok',
        f'1 tasks, 0 with problems; details in {out_ok}',
    ]
    summary = json.loads((out_ok / 'summary.json').read_text())
    assert summary['wrong'] == str(wrong)
    task, = summary['tasks']
    assert task['ok'] and task['passed'] and task['wrong'] == 0.25
    assert task['wrong_product'] == str(wrong)
    assert (out_ok / 'good/wrong/score.log').is_file()

    # If the wrong sample achieves >= reference, check fails at step 'wrong'.
    (wrong / 'artifacts/work/answer').write_text('correct')
    out_fail = tmp_path / 'out-fail'
    lines, _ = run(site, capsys, 'good', '--wrong', str(wrong), '--out', str(out_fail), code=1)
    assert 'failed at wrong: ' in lines[1]
    assert 'not below the reference score 0.75' in lines[1]
    assert '(see good/wrong/score.log)' in lines[1]
    task, = json.loads((out_fail / 'summary.json').read_text())['tasks']
    assert not task['ok'] and not task['passed'] and task['step'] == 'wrong' and task['wrong'] == 0.75


def test_wrong_combined_with_saved_reference(saved, capsys, tmp_path):
    _, site, product = saved
    wrong = tmp_path / 'samples/wrong'
    (wrong / 'artifacts/work').mkdir(parents=True)
    (wrong / 'artifacts/work/answer').write_text('wrong')
    lines, err = run(site, capsys, 'good', '--reference', str(product), '--score', '0.75',
                     '--wrong', str(wrong), code=0)
    assert not err
    assert lines[2] == 'ok       practice  good  reference 0.75  nop 0  replay 0.75  wrong 0.25  product ok'


def test_wrong_misuse_and_upfront_checks(built, capsys, tmp_path):
    root, site = built
    _, err = run(site, capsys, 'good', 'tie', '--wrong', str(tmp_path), code=1)
    assert '--wrong is for one task; name exactly one TASK' in err

    no_art = tmp_path / 'no-art'
    no_art.mkdir()
    _, err = run(site, capsys, 'good', '--wrong', str(no_art), '--out', str(tmp_path / 'o1'), code=1)
    assert 'no artifacts/ folder' in err
    assert not (tmp_path / 'o1').exists()

    missing_out = tmp_path / 'missing-out'
    (missing_out / 'artifacts').mkdir(parents=True)
    (missing_out / 'artifacts/answer').write_text('wrong')  # typo: missing work/
    _, err = run(site, capsys, 'good', '--wrong', str(missing_out), '--out', str(tmp_path / 'o2'), code=1)
    assert 'missing declared output /work/answer at artifacts/work/answer' in err
    assert not (tmp_path / 'o2').exists()

    wrong = tmp_path / 'samples/wrong'
    (wrong / 'artifacts/work').mkdir(parents=True)
    (wrong / 'artifacts/work/answer').write_text('wrong')
    _, err = run(site, capsys, 'good', '--wrong', str(wrong), '--out', str(wrong / 'sub'), code=1)
    assert 'overlap' in err
    assert not (wrong / 'sub').exists()

    in_tasks = root / 'tasks/wrong-in-tasks'
    (in_tasks / 'artifacts/work').mkdir(parents=True)
    (in_tasks / 'artifacts/work/answer').write_text('wrong')
    _, err = run(site, capsys, 'good', '--wrong', str(in_tasks), '--out', str(tmp_path / 'o3'), code=1)
    assert 'overlaps task folder' in err
    assert not (tmp_path / 'o3').exists()

    in_materials = root / 'materials/wrong-in-mat'
    (in_materials / 'artifacts/work').mkdir(parents=True)
    (in_materials / 'artifacts/work/answer').write_text('wrong')
    _, err = run(site, capsys, 'good', '--wrong', str(in_materials), '--out', str(tmp_path / 'o4'), code=1)
    assert 'materials' in err and 'the wrong sample' in err
    assert not (tmp_path / 'o4').exists()
