"""Host-side primitives shared by the staged run, score and enter commands."""
import json
import os
from pathlib import Path
import re
import tomllib


HERE = Path(__file__).resolve().parent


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
