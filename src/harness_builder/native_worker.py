"""Staged command adapter for trusted file programs. No container or host secrets."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
from tempfile import TemporaryDirectory
import traceback

from job import HERE, dump, task_config
from simple_grader import grade
from submission import copy_path, opened, snapshot


def child_env(root):
    home = root / 'home'
    home.mkdir(mode=0o700)
    return dict(HOME=str(home), TMPDIR=str(root), PATH=os.environ['PATH'],
                PYTHONNOUSERSITE='1', PYTHONUTF8='1', PYTHONDONTWRITEBYTECODE='1')


def score(task, spec, product):
    with TemporaryDirectory() as tmp:
        inputs = Path(tmp) / 'inputs'
        snapshot(product, inputs, spec['artifacts'])
        return grade(task / 'tests', inputs / 'work', python=sys.executable)


def qualify(site, task, spec, out):
    result = {'passed': False, 'backend': 'trusted-native', 'isolation': False}
    step = 'reference'
    try:
        with TemporaryDirectory() as tmp:
            root = Path(tmp)
            ref = Path(os.environ['HB_REFERENCE_PRODUCT'])
            for step, product in [('reference', ref), ('nop', root), ('replay', ref),
                                  ('wrong', Path(os.environ['HB_WRONG_PRODUCT']))]:
                result[step] = score(task, spec, product)
            step = 'product'
            argv = json.loads((HERE / 'product.json').read_bytes())['version_command']
            program = Path(site['product_runtime']) / Path(argv[0]).relative_to('/opt/hb/product')
            subprocess.run([program, *argv[1:]], cwd=root, env=child_env(root), check=True,
                           stdin=subprocess.DEVNULL, timeout=60)
            result.update(passed=True, product='ok')
    except Exception:
        traceback.print_exc()
        result.update(step=step, error='native verification failed', log=str(out / 'qualify.stderr'))
    dump(out / 'result.json', result)


def run(site, task, spec, out):
    harness = Path(os.environ['HB_HARNESS'])
    with TemporaryDirectory() as tmp:
        root = Path(tmp)
        env = child_env(root)
        env.update({k: os.environ[k] for k in ('HB_MODEL_URL', 'HB_MODEL_KEY', 'HB_MODEL', 'HB_HARNESS')})
        env.update(HB_PYTHON=sys.executable, HB_LAUNCHER=str(HERE / 'launch.py'),
                   HB_PRODUCT_RUNTIME=site['product_runtime'], HB_LOGS=str(out),
                   HB_ARTIFACT=Path(spec['artifacts'][0]).name)
        work = out / 'workdir'
        shutil.copytree(task / 'environment', work)
        work.chmod(0o700)
        with (task / 'instruction.md').open('rb') as prompt:
            proc = subprocess.run(site.get('native_solver') or [harness / 'start'], cwd=work, env=env, stdin=prompt)
        name = Path(spec['artifacts'][0]).name
        with opened(work, os.O_RDONLY | os.O_DIRECTORY) as fd:
            present = copy_path(fd, (name,), out / 'artifacts/work' / name)
        dump(out / 'meta.json', dict(backend='trusted-native', isolation_passed=False,
             agent_started=True, model=env['HB_MODEL'], exit_code=proc.returncode, submitted=present))
        return proc.returncode


def invalid():
    folder = Path(os.environ['HB_RUN'])
    try:
        meta = json.loads((folder / 'out/meta.json').read_bytes())
        usage = json.loads((folder / 'usage.json').read_bytes())
    except FileNotFoundError:
        print('Missing native execution or gateway receipt')
        return 10
    groups = usage.get('request_params', [])
    if (not usage.get('successful_responses') or
            sum(group['requests'] for group in groups) != usage['requests'] or
            any(group['params'].get('model') != meta['model'] for group in groups)):
        print('No successful response or inconsistent model accounting')
        return 10
    return 0


def main(action):
    site, task, spec = task_config()
    if site.get('backend') != 'trusted-native' or spec['environment'].get('hb_native') is not True:
        raise ValueError('not a trusted native task')
    if action == 'invalid':
        return invalid()
    if action == 'enter':
        with TemporaryDirectory() as tmp:
            root = Path(tmp)
            work = root / 'work'
            shutil.copytree(task / 'environment', work)
            work.chmod(0o700)
            env = child_env(root)
            env['HB_WORK'] = os.environ['HB_WORK']
            return subprocess.run(sys.argv[2:], cwd=work, env=env, stdin=subprocess.DEVNULL).returncode
    out = Path(os.environ['HB_OUT'])
    if action == 'run':
        return run(site, task, spec, out)
    if action == 'qualify':
        return qualify(site, task, spec, out)
    if action == 'score':
        private = Path(os.environ['HB_PRIVATE_SCORE'])
        with (private / 'grader.log').open('xb') as log:
            os.dup2(log.fileno(), 2)
            os.dup2(log.fileno(), 1)
            value = score(task, spec, Path(os.environ['HB_PRODUCT']))
            dump(out / 'score.json', {'score': value})
        return 0
    raise ValueError('unknown native operation')


if __name__ == '__main__':
    sys.exit(main(sys.argv[1]))
