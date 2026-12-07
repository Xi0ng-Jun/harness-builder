"""Check one staged task in Harbor without a model; run by hb-host tasks check --run.

Steps: the reference (Harbor's oracle, or a saved product and its known score), Harbor's
nop, the reference's outputs scored again through score.py, optionally a saved wrong-answer
product scored through score.py, and the product started in the task image. Writes
result.json into HB_OUT; a failure also leaves traceback.txt.
"""
import json
import math
import os
from pathlib import Path
import subprocess
import sys
import traceback
from uuid import uuid4

if __package__:
    from .artifacts import collect, declared
    from .job import HERE, HOST_ENV, cleanup_job, configure_job, invoke, outputs, task_config
else:
    from artifacts import collect, declared
    from job import HERE, HOST_ENV, cleanup_job, configure_job, invoke, outputs, task_config


CHECKS = ('network_none', 'not_privileged', 'required_mounts_readonly', 'only_expected_mounts')


def require(ok, message):
    if not ok:
        raise ValueError(message)


def load(path):
    return json.loads(path.read_bytes())


def evidence(root, task, agent):
    """The trial of the one Harbor job under root: it must have really completed."""
    jobs = [p for p in (root / 'harbor').iterdir() if p.is_dir()]
    require(len(jobs) == 1, f'expected one Harbor job folder in {root / "harbor"}, found {len(jobs)}')
    trials = [p for p in jobs[0].iterdir() if p.is_dir()]
    require(len(trials) == 1, f'expected one trial folder in {jobs[0]}, found {len(trials)}')
    trial = trials[0]
    row = load(trial / 'result.json')
    failed = row['exception_info']
    require(failed is None, 'the trial failed: ' + (
        failed.get('exception_message', str(failed)) if isinstance(failed, dict) else str(failed)))
    result = load(jobs[0] / 'result.json')
    stats = result['stats']
    counts = {'n_completed_trials': 1, 'n_errored_trials': 0, 'n_cancelled_trials': 0,
              'n_retries': 0, 'n_running_trials': 0, 'n_pending_trials': 0}
    require(result['finished_at'] and result['n_total_trials'] == 1
            and all(stats.get(k) == n for k, n in counts.items()),
            f'the Harbor job did not complete one trial: n_total_trials {result["n_total_trials"]}, {stats}')
    require(row['finished_at'] and row['agent_execution']['finished_at'], 'the trial did not finish')
    require(row['agent_info']['name'] == agent,
            f'the trial ran agent {row["agent_info"]["name"]!r}, not {agent!r}')
    require(row['task_id']['path'] == str(task), f'the trial ran task {row["task_id"]["path"]}')
    require(not row.get('step_results'), 'the trial has steps; only single-step tasks are supported')
    if agent == 'oracle':
        # Harbor 0.24's OracleAgent writes this file when solve.sh exits nonzero.
        code = trial / 'agent/exit-code.txt'
        if code.exists():
            raise ValueError(f'solution/solve.sh exited with status {code.read_text().strip()}')
    return trial, row


def audited(root):
    checks = load(root / 'hb/isolation.json')
    failed = [k for k in CHECKS if checks.get(k) is not True]
    require(not failed, f'isolation audit failed: {", ".join(failed)}')


def reward(row, key):
    require(row['verifier']['finished_at'], 'the verifier did not finish')
    rewards = row['verifier_result']['rewards']
    value = rewards.get(key)
    require(type(value) in (int, float) and math.isfinite(value),
            f'the verifier gave {key!r} = {value!r}, not a number; all it gave: {rewards}')
    return value


def harbor_job(site, task, spec, out, phase, extra, timeout, mounts=()):
    root = out / phase
    (root / 'hb').mkdir(parents=True)
    name = 'hb-' + phase + '-' + uuid4().hex
    version = phase == 'version'
    agent = {'import_path': 'version_agent:VersionAgent', 'override_timeout_sec': 65} if version else {'name': phase}
    cfg = configure_job(site, task, root, name, agent, spec.get('environment', {}), mounts,
                        verify=not version, artifacts=extra if not version else ())
    with cleanup_job(name), (root / 'harbor.log').open('wb') as log:
        code = invoke(site, cfg, stdout=log, stderr=log, timeout=timeout).returncode
    require(code == 0, f'Harbor exited with status {code}')
    return evidence(root, task, 'hb-version' if version else phase)


def replay(site, task, product, out, entries, timeout, *, phase='replay'):
    root = out / phase
    private, public = root / 'private', root / 'score'
    private.mkdir(parents=True)
    public.mkdir()
    env = {key: os.environ[key] for key in HOST_ENV if key in os.environ}
    env.update(HB_TASK=task.name, HB_PRODUCT=str(product), HB_OUT=str(public), HB_PRIVATE_SCORE=str(private))
    with (root / 'score.log').open('wb') as log:
        code = subprocess.run([sys.executable, '-B', str(HERE / 'score.py')], cwd=HERE, env=env, timeout=timeout,
                              stdin=subprocess.DEVNULL, stdout=log, stderr=log).returncode
    require(code == 0, f'score.py exited with status {code}; see {private / "error.txt"}')
    audited(private)
    _, row = evidence(private, task, 'hb-submission')
    restored, wanted = row['agent_result']['metadata']['restored'], len(declared(entries))
    require(restored == wanted, f'{restored} of {wanted} declared outputs were put in place')
    value = reward(row, site.get('reward_key', 'reward'))
    published = load(public / 'score.json')['score']
    require(value == published, f'score.py published {published}, the verifier gave {value}')
    return value


def qualify(out, report):
    site, task, spec = task_config()
    entries, extra = outputs(site, spec)
    declared(entries)
    limits = load(HERE / 'scenario.json')['limits']
    run, score = limits['run_seconds'], limits['score_seconds']
    key = site.get('reward_key', 'reward')
    saved = os.environ.get('HB_REFERENCE_PRODUCT')
    report.update(step='reference', log=str(out / 'oracle/harbor.log'))
    if saved is None:
        trial, row = harbor_job(site, task, spec, out, 'oracle', extra, run + score)
        reference = reward(row, key)
        product = out / 'oracle/product'
        product.mkdir()
        missing = [path for path, got in collect(trial, product, entries).items() if not got]
        require(not missing, f'the reference handed in nothing at {", ".join(missing)}')
    else:
        product = Path(saved)
        reference = float(os.environ['HB_REFERENCE_SCORE'])
        report['saved_reference'] = str(product)
    report['reference'] = reference
    report.update(step='nop', log=str(out / 'nop/harbor.log'))
    _, row = harbor_job(site, task, spec, out, 'nop', extra, run + score)
    report['nop'] = reward(row, key)
    require(reference > report['nop'], f'the reference score {reference} is not above the nop score {report["nop"]}')
    report.update(step='replay', log=str(out / 'replay/score.log'))
    report['replay'] = replay(site, task, product, out, entries, score)
    require(report['replay'] == reference,
            f'score.py gave {report["replay"]} for the reference outputs, not {reference}')
    wrong = os.environ.get('HB_WRONG_PRODUCT')
    if wrong is not None:
        wrong_product = Path(wrong)
        report.update(step='wrong', log=str(out / 'wrong/score.log'))
        report['wrong_product'] = str(wrong_product)
        report['wrong'] = replay(site, task, wrong_product, out, entries, score, phase='wrong')
        require(report['wrong'] < reference,
                f'score.py gave {report["wrong"]} for the wrong outputs, '
                f'not below the reference score {reference}')
    report.update(step='product', log=str(out / 'version/harbor.log'))
    _, row = harbor_job(site, task, spec, out, 'version', (), run, [(Path(site['product_runtime']), '/opt/hb/product', 'ro')])
    audited(out / 'version')
    meta = row['agent_result']['metadata']
    user = spec.get('agent', {}).get('user')
    require(meta.get('python3') is True and meta.get('version_command') is True,
            f'the product step did not report both probes: {meta}')
    require(meta.get('user') == user, f'the product ran as user {meta.get("user")!r}, the task names {user!r}')
    report['product'] = 'ok'


def main():
    out = Path(os.environ['HB_OUT'])
    report = {'passed': False, 'step': 'start'}
    try:
        qualify(out, report)
        report['passed'] = True
        del report['step'], report['log']
    except Exception as e:
        # require() states the reason itself; anything else keeps its type name.
        report['error'] = str(e) if type(e) is ValueError else traceback.format_exception_only(e)[-1].strip()
        report['traceback'] = str(out / 'traceback.txt')
        (out / 'traceback.txt').write_text(traceback.format_exc())
    (out / 'result.json').write_text(json.dumps(report, indent=2, allow_nan=False) + '\n')
    return 0 if report['passed'] else 1


if __name__ == '__main__':
    sys.exit(main())
