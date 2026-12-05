"""Private, offline-model Harbor qualification of one staged single-step task."""
from decimal import Decimal
import json
import math
import os
from pathlib import Path
import re
import subprocess
import sys
from uuid import uuid4

if __package__:
    from .artifacts import collect, declared
    from .job import HERE, HOST_ENV, cleanup_job, configure_job, invoke, outputs, task_config
    from .outcome import regular
else:
    from artifacts import collect, declared
    from job import HERE, HOST_ENV, cleanup_job, configure_job, invoke, outputs, task_config
    from outcome import regular


CHECKS = ('network_none', 'not_privileged', 'required_mounts_readonly', 'only_expected_mounts')


def require(ok, message):
    if not ok:
        raise ValueError(message)


def directory(path):
    path = Path(path)
    require(path.is_absolute() and path == path.resolve(strict=True) and path.is_dir(), 'unsafe directory')
    return path


def distinct(left, right):
    require(not left.is_relative_to(right) and not right.is_relative_to(left), 'overlapping inputs or outputs')


def record(path):
    require(regular(path).stat().st_size <= 4 * 1024 * 1024, 'oversized evidence')
    return json.loads(path.read_bytes(), parse_float=Decimal)


def numeric(value):
    require(type(value) in (int, Decimal) and math.isfinite(value), 'invalid numeric evidence')
    # qualification.json is consumed as ordinary JSON. Never silently round an
    # archived decimal to the same float as a different observed reward.
    converted = value if type(value) is int else float(value)
    require(Decimal(str(converted)) == value, 'score does not round-trip as a JSON number')
    return converted


def guard_compose(task, spec):
    # Built-in oracle/nop execute before a custom agent could audit them. Only
    # accept a narrow literal local-build compose subset, in either environment.
    # In particular: no interpolation, includes, sidecars, host inputs, extra
    # privileges or build context outside the staged task. Do not try to parse
    # arbitrary YAML; a different valid compose file can still be unsupported.
    verifier = spec.get('verifier', {})
    for section in (spec.get('environment', {}), spec.get('agent', {}), verifier, verifier.get('environment', {})):
        require(section.get('network_mode') in (None, 'no-network') and not section.get('allowed_hosts')
                and not section.get('allow_internet') and not section.get('mcp_servers'), 'external services not supported')
    for sub in ('environment', 'tests'):
        folder = task / sub
        require(not os.path.lexists(folder / '.env'), 'compose env files not supported')
        path = folder / 'docker-compose.yaml'
        if not os.path.lexists(path):
            continue
        require(regular(path).stat().st_size <= 65536, 'oversized compose file')
        text = path.read_bytes().decode('ascii').replace('\r\n', '\n')
        require(re.fullmatch(r'[\x20-\x7e\n]*', text), 'unsupported compose characters')
        lines = [line.rstrip(' ') for line in text.split('\n')]
        lines = [line for line in lines if line and not line.lstrip(' ').startswith('#')]
        allowed = (r'    build:|      context: \.\.?|      dockerfile: (?:[a-zA-Z0-9_-]+/)*Dockerfile'
                   r'|    network_mode: none|    cap_drop:|      - [A-Z_]+|    security_opt:'
                   r'|      - no-new-privileges:true')
        require(lines[:2] == ['services:', '  main:'] and
                all(re.fullmatch(allowed, line) for line in lines[2:]), 'unsupported compose definition')


def evidence(root, task, agent):
    job, = directory(root / 'harbor').iterdir()
    directory(job)
    result = record(job / 'result.json')
    stats = result['stats']
    counts = {'n_completed_trials': 1, 'n_errored_trials': 0, 'n_cancelled_trials': 0,
              'n_retries': 0, 'n_running_trials': 0, 'n_pending_trials': 0}
    require(result['finished_at'] and type(result['n_total_trials']) is int and result['n_total_trials'] == 1
            and all(type(stats[k]) is int and stats[k] == n for k, n in counts.items()), 'incomplete Harbor job')
    trial, = (entry for entry in job.iterdir() if entry.is_dir())
    directory(trial)
    row = record(trial / 'result.json')
    require(row['exception_info'] is None and row['finished_at'] and row['agent_execution']['finished_at']
            and row['agent_info']['name'] == agent and row['task_id']['path'] == str(task)
            and row['trial_name'] == trial.name and not row.get('step_results'), 'failed or unexpected trial')
    if agent == 'oracle':
        # 0.24's OracleAgent.run writes this marker on nonzero exit.
        require(not os.path.lexists(trial / 'agent/exit-code.txt'), 'oracle exited unsuccessfully')
    return trial, row


def audited(root):
    checks = record(root / 'hb/isolation.json')
    require(all(checks[k] is True for k in CHECKS), 'incomplete isolation audit')


def reward(row, key):
    require(row['verifier']['finished_at'], 'verifier did not finish')
    return numeric(row['verifier_result']['rewards'][key])


def harbor_job(site, task, spec, out, phase, extra, timeout, mounts=()):
    root = out / phase
    (root / 'hb').mkdir(mode=0o700, parents=True)
    name = 'hb-' + phase + '-' + uuid4().hex
    version = phase == 'version'
    agent = {'import_path': 'version_agent:VersionAgent', 'override_timeout_sec': 65} if version else {'name': phase}
    cfg = configure_job(site, task, root, name, agent, spec.get('environment', {}), mounts,
                        verify=not version, artifacts=extra if not version else ())
    with cleanup_job(name), (root / 'harbor.log').open('xb') as log:
        require(invoke(site, cfg, stdout=log, stderr=log, timeout=timeout).returncode == 0, 'Harbor CLI failed')
    directory(root / 'harbor' / name)
    return evidence(root, task, 'hb-version' if version else phase)


def replay(site, task, product, out, entries, timeout):
    private, public = out / 'replay-private', out / 'replay-score'
    for folder in (private, public):
        folder.mkdir(mode=0o700)
    env = {key: os.environ[key] for key in HOST_ENV if key in os.environ}
    env.update(HB_TASK=task.name, HB_PRODUCT=str(product), HB_OUT=str(public), HB_PRIVATE_SCORE=str(private))
    with (out / 'score.log').open('xb') as log:
        subprocess.run([sys.executable, '-B', str(HERE / 'score.py')], cwd=HERE, env=env, timeout=timeout,
                       stdin=subprocess.DEVNULL, stdout=log, stderr=log, check=True)
    audited(private)
    _, row = evidence(private, task, 'hb-submission')
    restored = row['agent_result']['metadata']['restored']
    require(type(restored) is int and restored == len(declared(entries)), 'incomplete restored submission')
    value = reward(row, site.get('reward_key', 'reward'))
    require(value == numeric(record(public / 'score.json')['score']), 'published and native scores differ')
    return value


def qualify(out, report):
    site, task, spec = task_config()
    entries, extra = outputs(site, spec)
    declared(entries)
    require(not spec.get('steps'), 'multi-step qualification is not supported')
    guard_compose(task, spec)
    runtime = directory(site['product_runtime'])
    distinct(HERE, runtime)
    distinct(out, runtime)
    distinct(out, HERE)
    # Setup validated a pinned runtime. Never bind a parent/linked directory in
    # its place. In particular the caller's reference product is never mounted.
    digest = site['product_runtime_sha256']
    require(re.fullmatch('[a-f0-9]{64}', digest) and runtime.name == digest, 'runtime is not the pinned install')
    limits = record(HERE / 'scenario.json')['limits']
    run, score = float(limits['run_seconds']), float(limits['score_seconds'])
    require(all(math.isfinite(t) and t > 0 for t in (run, score, run + score)), 'invalid operation limits')
    ref, archived = os.environ.get('HB_REFERENCE_PRODUCT'), os.environ.get('HB_EXPECTED_SCORE')
    require((ref is None) == (archived is None), 'reference product and recorded score must be paired')
    key = site.get('reward_key', 'reward')
    if ref is None:
        report['failed_at'] = 'oracle'
        trial, row = harbor_job(site, task, spec, out, 'oracle', extra, run + score)
        reference = reward(row, key)
        product = out / 'oracle-product'
        product.mkdir()
        require(all(collect(trial, product, entries).values()), 'missing oracle artifacts')
        report['oracle'] = reference
    else:
        product = directory(ref)
        distinct(product, out)
        reference = numeric(json.loads(archived, parse_float=Decimal))
        report.update(oracle='saved_artifact', expected_score=reference)
    report['failed_at'] = 'nop'
    _, row = harbor_job(site, task, spec, out, 'nop', extra, run + score)
    report['nop'] = reward(row, key)
    require(reference > report['nop'], 'reference must beat nop')
    report['failed_at'] = 'native_score_replay'
    report['native_score_replay'] = replay(site, task, product, out, entries, score)
    require(report['native_score_replay'] == reference, 'reference score did not replay')
    report['failed_at'] = 'product_launch'
    _, row = harbor_job(site, task, spec, out, 'version', (), run, [(runtime, '/opt/hb/product', 'ro')])
    audited(out / 'version')
    meta = row['agent_result']['metadata']
    require(meta['python3'] is True and meta['version_command'] is True and
            meta['user'] == spec.get('agent', {}).get('user'), 'missing product probe evidence')
    report.update(qualified=True, product_launch='passed')
    del report['failed_at']


def main():
    os.umask(0o077)
    out = directory(os.environ['HB_OUT'])
    require(not any(out.iterdir()) and out.stat().st_uid == os.geteuid() and not out.stat().st_mode & 0o077,
            'qualification output must be fresh and private')
    report = dict.fromkeys(('oracle', 'nop', 'native_score_replay', 'product_launch'), 'not_run')
    report.update(qualified=False, failed_at='inputs')
    try:
        qualify(out, report)
    except Exception:
        # Never put arbitrary verifier, product output, or private paths in the summary.
        pass
    with (out / 'qualification.json').open('x') as target:
        json.dump(report, target, allow_nan=False)
        target.write('\n')
    return 0 if report['qualified'] else 1


if __name__ == '__main__':
    try:
        sys.exit(main())
    except Exception:
        sys.exit('invalid qualification output directory or unavailable evidence')
