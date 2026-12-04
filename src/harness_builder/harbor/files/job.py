"""Host-side primitives shared by the staged run, score and enter commands."""
import json
import os
from pathlib import Path
import re
import subprocess
import tomllib


HERE = Path(__file__).resolve().parent
HOST_ENV = ('PATH', 'HOME', 'USER', 'LANG', 'LC_ALL', 'TMPDIR', 'DOCKER_HOST', 'DOCKER_CONFIG', 'VIRTUAL_ENV')


def dump(path, value):
    path.write_text(json.dumps(value, indent=2) + '\n')


def task_config():
    site = json.loads((HERE / 'site.json').read_bytes())
    task_id = os.environ['HB_TASK']
    if not re.fullmatch(r'[A-Za-z0-9][A-Za-z0-9._-]*', task_id):
        raise ValueError('invalid task id')
    root = (HERE / site['tasks_dir']).resolve(strict=True)
    task = root / task_id
    if task.resolve() != task:
        raise ValueError('unexpected task directory')
    with (task / 'task.toml').open('rb') as stream:
        return site, task, tomllib.load(stream)


def outputs(site, spec):
    """(the task's declared outputs, those Harbor is not told about by the task itself).

    A task set may name the outputs of tasks that do not declare any; Harbor then has
    to be given them with the job, or it neither downloads nor verifies them.
    """
    own = spec.get('artifacts')
    return (own, []) if own else (site.get('artifacts'), site.get('artifacts') or [])


def configure_job(site, task, out, name, agent, task_env, mounts, *, verify, artifacts=()):
    hb = out / 'hb'
    volumes = []
    for path, dest, mode in mounts:
        src = str(path.resolve(strict=True))
        if ':' in src or '$' in src or mode not in ('ro', 'rw'):
            raise ValueError('unsupported compose mount')
        volumes.append(f'{src}:{dest}:{mode}')
    service = {'network_mode': 'none', 'labels': {'hb.run': name}, 'volumes': volumes}
    if 'cpus' in task_env:
        service['cpus'] = task_env['cpus']
    if 'memory_mb' in task_env:
        service['mem_limit'] = f"{int(task_env['memory_mb'])}m"
    if site.get('build_args'):
        service['build'] = {'args': site['build_args']}
    overlay = hb / 'compose.yaml'
    dump(overlay, {'services': {'main': service}})
    job = {'job_name': name, 'jobs_dir': str(out / 'harbor'), 'n_attempts': 1,
           'n_concurrent_trials': 1, 'retry': {'max_retries': 0}, 'verifier': {'disable': not verify},
           'environment': {'type': 'docker', 'delete': True, 'extra_docker_compose': [str(overlay)]},
           'agents': [agent], 'tasks': [{'path': str(task)}]}
    if artifacts:
        job['artifacts'] = list(artifacts)
    cfg = hb / 'harbor_job.json'
    dump(cfg, job)
    return cfg


def invoke(site, cfg, *, stdout=None, stderr=None):
    env = {k: os.environ[k] for k in HOST_ENV if k in os.environ}
    env.update(HARBOR_TELEMETRY='0', PYTHONPATH=str(HERE), PYTHONDONTWRITEBYTECODE='1')
    return subprocess.run([site['harbor'], 'run', '--config', str(cfg)], env=env,
                          stdin=subprocess.DEVNULL, stdout=stdout, stderr=stderr)
