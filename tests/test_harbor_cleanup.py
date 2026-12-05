"""Exercise the staged commands and detached cleanup without a Docker daemon."""
from contextlib import suppress
import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import time

import pytest

from harness_builder.harbor.files import job, run


HARBOR = '''
import json, signal, sys
from pathlib import Path
base = Path(__file__).parent
cfg = json.loads(Path(sys.argv[3]).read_bytes())
overlay = Path(cfg['environment']['extra_docker_compose'][0])
service = json.loads(overlay.read_bytes())['services']['main']
job = service['labels']['hb.run']
assert job == cfg['job_name']
bridge = next((v.rsplit(':', 2)[0] for v in service['volumes']
               if v.endswith(':/opt/hb-bridge:ro')), None)
if bridge:
    assert (Path(bridge) / 'credential').read_text() == 'fake-secret'
    assert (Path(bridge) / 'gateway.sock').is_socket()
if (base / 'block').exists():
    (base / 'ready.tmp').write_text(json.dumps([job, bridge]))
    (base / 'ready.tmp').rename(base / 'ready')
    while True:
        signal.pause()
trial = Path(cfg['jobs_dir']) / job / 'trial/agent/hb'
trial.mkdir(parents=True)
(trial / 'run.json').write_text('{"started": true, "returncode": 0}')
(overlay.parent / 'isolation.json').write_text((base / 'checks').read_text())
(base / 'ready').write_text(json.dumps([job, bridge]))
'''

DOCKER = '''
import json, os, sys
from pathlib import Path
assert 'HB_MODEL_KEY' not in os.environ and 'OPENAI_API_KEY' not in os.environ
base = Path(__file__).parent
args = sys.argv[1:]
(base / (args[0] + '.tmp')).write_text(json.dumps(args))
(base / (args[0] + '.tmp')).rename(base / args[0])
if args[0] == 'ps':
    print('a' * 64)
    print('b' * 64)
    print('--not-a-container-id')
'''


def wait_for(predicate):
    deadline = time.monotonic() + 5
    while not predicate():
        assert time.monotonic() < deadline, 'timed out waiting for fake Harbor or cleanup'
        time.sleep(.02)


@pytest.mark.parametrize(('command', 'stop', 'docker'), [
    ('run', None, True), ('run', signal.SIGTERM, True), ('run', signal.SIGKILL, True),
    ('enter', signal.SIGKILL, True), ('run', signal.SIGKILL, False),
])
def test_staged_cleanup(tmp_path, command, stop, docker):
    stage = tmp_path / 'stage'
    shutil.copytree(job.HERE, stage, ignore=shutil.ignore_patterns('__pycache__'))
    task = stage / 'tasks/sample'; task.mkdir(parents=True)
    (task / 'task.toml').write_text('artifacts=["/work/answer"]\n[agent]\ntimeout_sec=60\n')
    (stage / 'launch.py').touch()
    for path in ('out', 'work', 'runtime', 'harness', 'scratch', 'unrelated'):
        (tmp_path / path).mkdir()
    (tmp_path / 'unrelated/credential').write_text('unrelated')
    (tmp_path / 'checks').write_text(json.dumps(dict.fromkeys(run.CHECKS, True)))
    if stop:
        (tmp_path / 'block').touch()
    for name, source in [('harbor', HARBOR), *([('docker', DOCKER)] if docker else [])]:
        path = tmp_path / name
        path.write_text(f'#!{sys.executable}\n' + source)
        path.chmod(0o755)
    (stage / 'site.json').write_text(json.dumps(dict(
        harbor=str(tmp_path / 'harbor'), tasks_dir='tasks', product_runtime=str(tmp_path / 'runtime'),
        reserve_seconds=10, stop_grace_seconds=3,
    )))
    env = dict(PATH=str(tmp_path), TMPDIR=str(tmp_path / 'scratch'), HB_TASK='sample',
               HB_WORK=str(tmp_path / 'work'), HB_OUT=str(tmp_path / 'out'), HB_HARNESS=str(tmp_path / 'harness'),
               HB_MODEL='unit', HB_MODEL_URL='http://host.docker.internal:12345', HB_MODEL_KEY='fake-secret',
               OPENAI_API_KEY='fake-provider-secret')
    bridge = None
    args = [sys.executable, '-B', str(stage / f'{command}.py')]
    if command == 'enter':
        args.append('unused')
    with subprocess.Popen(args, cwd=stage, env=env, start_new_session=True,
                          stdout=subprocess.PIPE, stderr=subprocess.PIPE) as proc:
        try:
            ready = tmp_path / 'ready'
            if stop:
                wait_for(ready.exists)
                assert proc.poll() is None
                name, bridge = json.loads(ready.read_bytes())
                os.killpg(proc.pid, stop)
            _, stderr = proc.communicate(timeout=5)
            assert proc.returncode == (-stop if stop else 0), stderr
            name, bridge = json.loads(ready.read_bytes())
            if bridge:
                bridge = Path(bridge)
            removed = tmp_path / 'rm'
            if stop:
                wait_for(lambda: (not docker or removed.exists()) and (not bridge or not bridge.exists()))
            if docker:
                assert json.loads((tmp_path / 'ps').read_bytes()) == [
                    'ps', '-aq', '--filter', f'label=hb.run={name}', '--no-trunc']
                assert json.loads(removed.read_bytes()) == ['rm', '-f', 'a' * 64, 'b' * 64]
            if command == 'run':
                assert bridge is not None and not bridge.exists()
            assert (tmp_path / 'unrelated/credential').read_text() == 'unrelated'
            for path in (tmp_path / 'out').rglob('*'):
                if path.is_file():
                    data = path.read_bytes()
                    assert b'fake-secret' not in data and b'gateway.sock' not in data
        finally:
            with suppress(ProcessLookupError):
                os.killpg(proc.pid, signal.SIGKILL)
            if bridge and Path(bridge).parent == Path('/tmp') and Path(bridge).name.startswith('hb-bridge-'):
                shutil.rmtree(bridge, ignore_errors=True)
