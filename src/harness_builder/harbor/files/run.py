"""Staged HB run command: one local Harbor task, one attempt, no verifier."""
import json
import math
import os
from pathlib import Path
import sys
from uuid import uuid4

if __package__:
    from .artifacts import collect, declared
    from .bridge import bridge_for
    from .job import HERE, cleanup_job, configure_job, dump, invoke, outputs, task_config
else:
    from artifacts import collect, declared
    from bridge import bridge_for
    from job import HERE, cleanup_job, configure_job, dump, invoke, outputs, task_config

CHECKS = ('network_none', 'not_privileged', 'required_mounts_readonly', 'only_expected_mounts')


def positive(value):
    n = float(value)
    if not math.isfinite(n) or n <= 0:
        raise ValueError('expected a finite positive time limit')
    return n


def agent_seconds(task_limit, run_limit, reserve):
    """What the solver gets: the task's own limit, cut to what the run leaves after the reserve."""
    limits = [] if task_limit is None else [positive(task_limit)]
    if run_limit is not None:
        left = positive(run_limit) - positive(reserve)
        if left <= 0:
            sys.exit(f'run: a run limit of {run_limit} s leaves no time after the {reserve} s reserve')
        limits.append(left)
    if not limits:
        sys.exit('run: no time limit: the task sets no agent timeout and the run has none')
    return min(limits)


def read_record(path):
    if path.resolve() != path or not path.is_file() or path.stat().st_size > 65536:
        return {}
    value = json.loads(path.read_bytes())
    return value if isinstance(value, dict) else {}


def configure(site, task, out, harness, bridge, name, fixed, task_env, extra):
    hb = out / 'hb'
    hb.mkdir()
    dump(hb / 'fixed.json', fixed)
    mounts = [(HERE / 'container', '/opt/hb/bin'), (HERE / 'launch.py', '/opt/hb/launch.py'),
              (Path(site['product_runtime']), '/opt/hb/product'), (harness, '/opt/hb-harness'),
              (hb / 'fixed.json', '/opt/hb/fixed.json'), (bridge, '/opt/hb-bridge')]
    agent = {'import_path': 'hb_agents:SolverAgent', 'model_name': fixed['model'],
             'override_timeout_sec': fixed['agent_seconds'] + positive(site['stop_grace_seconds'])}
    return configure_job(site, task, out, name, agent, task_env,
                         [(path, dest, 'ro') for path, dest in mounts], verify=False, artifacts=extra)


def main():
    site, task, spec = task_config()
    entries, extra = outputs(site, spec)
    declared(entries)  # refuse a task without scoreable outputs before spending a run on it
    task_env = spec.get('environment', {})
    seconds = agent_seconds(spec.get('agent', {}).get('timeout_sec'), os.environ.get('HB_SECONDS'),
                            site['reserve_seconds'])
    fixed = {'agent_seconds': seconds, 'model': os.environ['HB_MODEL'], 'workdir': task_env.get('workdir'),
             'settings': {k.removeprefix('HB_SETTING_'): v for k, v in os.environ.items() if k.startswith('HB_SETTING_')}}
    out = Path(os.environ['HB_OUT']).resolve(strict=True)
    harness = Path(os.environ['HB_HARNESS']).resolve(strict=True)
    name = 'hb-run-' + uuid4().hex
    meta = {'task': task.name, 'job': name, **fixed, 'agent_started': False, 'isolation_passed': False}
    dump(out / 'meta.json', meta)
    with bridge_for(os.environ['HB_MODEL_URL'], os.environ['HB_MODEL_KEY'],
                    watch=lambda root: cleanup_job(name, root)) as bridge:
        cfg = configure(site, task, out, harness, bridge, name, fixed, task_env, extra)
        result = invoke(site, cfg)
    meta['harbor_exit_code'] = result.returncode
    checks = read_record(out / 'hb/isolation.json')
    meta['isolation_passed'] = all(checks.get(k) is True for k in CHECKS)
    job = out / 'harbor' / name
    if meta['isolation_passed'] and job.resolve() == job and job.is_dir():
        trials = [d for d in job.iterdir() if d.is_dir() and not d.is_symlink()]
        if len(trials) == 1:
            trial = trials[0]
            record = read_record(trial / 'agent/hb/run.json')
            meta.update(agent_started=record.get('started') is True, timed_out=record.get('timed_out'),
                        solver_exit_code=record.get('returncode'), elapsed_seconds=record.get('seconds'),
                        artifacts=collect(trial, out, entries))
    dump(out / 'meta.json', meta)
    return 0 if meta['agent_started'] and result.returncode == 0 else 1


if __name__ == '__main__':
    sys.exit(main())
