"""Exercise the staged scenario command as two real processes, without Docker."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys

import pytest

from harness_builder.harbor.files import run


@pytest.mark.parametrize(('audited', 'artifacts'), [(True, '["/work/answer"]'), (False, '["/work/answer"]'),
                                                   (True, '[{source="/work/answer", destination="answer"}]')])
def test_staged_run(tmp_path, audited, artifacts):
    stage = tmp_path / 'stage'
    shutil.copytree(run.HERE, stage, ignore=shutil.ignore_patterns('__pycache__'))
    task = stage / 'tasks/design'
    task.mkdir(parents=True)
    (task / 'task.toml').write_text(f'artifacts={artifacts}\n[agent]\ntimeout_sec=60\n'
                                   '[environment]\nworkdir="/work"\ncpus=2\nmemory_mb=128\n')
    (stage / 'launch.py').touch()
    runtime = tmp_path / 'runtime'
    runtime.mkdir()
    harness = tmp_path / 'harness'
    harness.mkdir()
    out = tmp_path / 'out'
    out.mkdir()
    fake = tmp_path / 'harbor'
    fake.write_text(f'#!{sys.executable}\n' + '''
import json, os, sys
from pathlib import Path
assert sys.argv[1:3] == ['run', '--config']
assert not any(k.startswith('HB_') for k in os.environ)
cfg = Path(sys.argv[3]); job = json.loads(cfg.read_bytes())
assert job['verifier'] == {'disable': True} and job['n_attempts'] == 1
assert job['agents'][0]['import_path'] == 'hb_agents:SolverAgent'
service = json.loads((cfg.parent / 'compose.yaml').read_bytes())['services']['main']
assert service['network_mode'] == 'none' and service['cpus'] == 2 and service['mem_limit'] == '128m'
assert all(v.endswith(':ro') for v in service['volumes'])
bridge, = [v.rsplit(':', 2)[0] for v in service['volumes'] if v.endswith(':/opt/hb-bridge:ro')]
assert (Path(bridge) / 'gateway.sock').is_socket()
trial = Path(job['jobs_dir']) / job['job_name'] / 'trial'
logs = trial / 'agent/hb'; logs.mkdir(parents=True)
(logs / 'run.json').write_text('{"started":true,"returncode":7,"timed_out":false}')
a = trial / 'artifacts'; a.mkdir()
# Harbor keeps a download at its `destination`, or at the mirrored container path.
import tomllib
entry, = tomllib.loads((Path(job['tasks'][0]['path']) / 'task.toml').read_text())['artifacts']
where = 'artifacts/' + (entry['destination'] if isinstance(entry, dict) else entry.lstrip('/'))
(a / 'manifest.json').write_text(json.dumps([
    {'source': '/logs/artifacts', 'destination': 'artifacts', 'type': 'directory', 'status': 'empty'},
    {'source': '/work/answer', 'destination': where, 'type': 'file', 'status': 'ok'}]))
(trial / where).parent.mkdir(parents=True, exist_ok=True)
(trial / where).write_text('scoreable despite product exit 7')
''' + (f"(cfg.parent / 'isolation.json').write_text({json.dumps(dict.fromkeys(run.CHECKS, True))!r})\n" if audited else ''))
    fake.chmod(0o755)
    site = dict(tasks_dir='tasks', product_runtime=str(runtime), harbor=str(fake),
                reserve_seconds=10, stop_grace_seconds=3)
    (stage / 'site.json').write_text(json.dumps(site))
    env = dict(PATH=os.environ['PATH'], HB_TASK='design', HB_MODEL='unit',
               HB_SETTING_effort='high', HB_HARNESS=str(harness), HB_OUT=str(out), HB_SECONDS='30',
               HB_MODEL_URL='http://host.docker.internal:12345', HB_MODEL_KEY='fake-secret')
    result = subprocess.run([sys.executable, '-B', str(stage / 'run.py')], env=env,
                            cwd=stage, timeout=10, capture_output=True)
    assert result.returncode == (0 if audited else 1), result.stderr
    meta = json.loads((out / 'meta.json').read_bytes())
    assert meta['isolation_passed'] is audited and meta['agent_started'] is audited
    assert meta['agent_seconds'] == 20 and meta['settings'] == {'effort': 'high'}
    if audited:
        assert meta['artifacts'] == {'/work/answer': 'artifacts/work/answer'}
        assert meta['solver_exit_code'] == 7 and (out / 'artifacts/work/answer').is_file()
    else:
        assert not (out / 'artifacts').exists()
    assert all(b'fake-secret' not in f.read_bytes() for f in out.rglob('*') if f.is_file())
    services = json.loads((out / 'hb/compose.yaml').read_bytes())['services']
    assert not any(Path(v.rsplit(':', 2)[0]).exists() for v in services['main']['volumes']
                   if v.endswith(':/opt/hb-bridge:ro'))


@pytest.mark.parametrize(('toml', 'seconds', 'message'), [
    ('artifacts=["/work/answer"]\n', None, 'no time limit'),
    ('artifacts=["/work/answer"]\n[agent]\ntimeout_sec=60\n', '10', 'leaves no time after the 10 s reserve'),
    ('[agent]\ntimeout_sec=60\n', '30', 'declares no artifacts')])
def test_run_refuses_before_starting_harbor(tmp_path, toml, seconds, message):
    stage = tmp_path / 'stage'
    shutil.copytree(run.HERE, stage, ignore=shutil.ignore_patterns('__pycache__'))
    task = stage / 'tasks/design'
    task.mkdir(parents=True)
    (task / 'task.toml').write_text(toml)
    (stage / 'site.json').write_text(json.dumps(dict(tasks_dir='tasks', harbor='/nonexistent', reserve_seconds=10)))
    env = dict(PATH=os.environ['PATH'], HB_TASK='design', HB_MODEL='unit', HB_HARNESS=str(tmp_path),
               HB_OUT=str(tmp_path), HB_MODEL_URL='http://host.docker.internal:1', HB_MODEL_KEY='k')
    if seconds:
        env['HB_SECONDS'] = seconds
    result = subprocess.run([sys.executable, '-B', str(stage / 'run.py')], env=env, cwd=stage,
                            timeout=10, capture_output=True)
    assert result.returncode != 0 and message in result.stderr.decode()
    assert not (tmp_path / 'meta.json').exists()
