"""Researcher-only task qualification; never opens experiment state or issues model keys."""
from decimal import Decimal
from hashlib import file_digest
import json
import math
import os
from pathlib import Path
import stat
import sys

from . import project, scenario, setup, tasks_check
from .alw_parity import _digest, _expected
from .harbor.files.job import HOST_ENV
from .project_paths import ConfigError, disjoint


def _file_hash(path):
    with path.open('rb') as f:
        return file_digest(f, 'sha256').hexdigest()


def _passed(path, expected):
    """Do not trust exit zero alone, or copy private verifier output into public logs."""
    try:
        st = path.lstat()
        if not stat.S_ISREG(st.st_mode) or st.st_nlink != 1 or st.st_size > 65536:
            return False
        data = json.loads(path.read_bytes(), parse_int=Decimal, parse_float=Decimal)
        ref = data['oracle'] if expected is None else expected
        replay, nop = data['native_score_replay'], data['nop']
        return (data['qualified'] is True and data['product_launch'] == 'passed'
                and (expected is None or data['oracle'] == 'saved_artifact')
                and all(isinstance(v, Decimal) and v.is_finite() for v in (ref, replay, nop))
                and replay == ref and ref > nop)
    except (OSError, ValueError, ArithmeticError, KeyError, TypeError, RecursionError):
        return False


def run(ns):
    if ns.scenario or ns.state:
        raise ConfigError('dynamic qualification uses the current project; omit --state and --scenario')
    if not ns.audit or not ns.timeout or not math.isfinite(ns.timeout) or ns.timeout <= 0:
        raise ConfigError('--dynamic requires a fresh --audit directory and positive --timeout (seconds per task)')
    if sum(map(bool, (ns.task, ns.all_practice, ns.all_selected))) != 1:
        raise ConfigError('select --task ID (repeatable), --all-practice, or --all-selected explicitly')
    config = project.load_project(site_path=ns.site)
    site = project.load_site(project.find_site(ns.site, config.root))
    static = tasks_check.run(site_path=ns.site)
    if not static['static_ok']:
        raise ConfigError('static preflight failed; inspect hb-host tasks check before running Harbor')
    scene = config.scenario
    if not setup.is_generated(scene) or not (scene / 'qualify.py').is_file():
        raise ConfigError('run hb-host setup first')
    generated = setup.site_data(scene)
    if (generated.get('project_sha256') != _file_hash(config.path)
            or generated.get('site_sha256') != _file_hash(site.path)):
        raise ConfigError('project or site changed since setup; run hb-host setup again')
    solver = scenario.load(scene).models
    by_id = {row['id']: row for row in static['tasks']}
    ids = ns.task or (list(by_id) if ns.all_selected else config.split['practice'])
    if len(set(ids)) != len(ids) or not set(ids) <= by_id.keys():
        raise ConfigError('select distinct tasks from this project')
    if any(by_id[t]['split'] == 'exam' for t in ids) and not (ns.include_exam or ns.all_selected):
        raise ConfigError('a held-out task requires --include-exam; keep the audit private')
    audit = Path(ns.audit).expanduser().resolve()
    for path in (config.root, config.state, site.path, config.task_root, *config.materials,
                 *([config.task_bank] if config.task_bank else [])):
        disjoint(path, audit, 'private audit and project inputs/outputs')
    ref = expected = None
    archives = [t for t in ids if by_id[t]['reference']['kind'] == 'saved_artifact']
    if archives:
        if len(ids) != 1 or not ns.reference_product or ns.expected_score is None:
            raise ConfigError('saved artifacts require one --task, --reference-product DIR and --expected-score NUMBER')
        ref = Path(ns.reference_product).expanduser().resolve()
        if not (ref / 'artifacts').is_dir():
            raise ConfigError(f'--reference-product: {ref / "artifacts"} not found')
        disjoint(ref, audit, 'reference product and audit')
        expected = _expected(ns.expected_score)
    elif ns.reference_product or ns.expected_score is not None:
        raise ConfigError('oracle tasks use their packaged reference; omit archived-product options')
    product_name = json.loads((scene / 'product.json').read_bytes())['name']
    if str(site.products.get(product_name)) != generated['product_runtime']:
        raise ConfigError('the product runtime in the site file changed since setup; '
                          'run hb-host setup again')
    # Validate all selections before launching the first job. Task tree hashes include dotfiles.
    for tid in ids:
        original = config.task_source(by_id[tid]['split'], tid)
        if _digest(original) != _digest(scene / generated['tasks_dir'] / tid):
            raise ConfigError('task files changed since setup; run hb-host setup again')
    audit.mkdir(mode=0o700)
    report = {'mode': 'dynamic', 'qualified': False, 'tasks': [], 'audit': str(audit)}
    for idx, tid in enumerate(ids):
        row = audit / f'task-{idx + 1:04d}'
        out = row / 'out'
        out.mkdir(mode=0o700, parents=True)
        env = {k: os.environ[k] for k in HOST_ENV if k in os.environ and k != solver['upstream_key_env']}
        env.update(HB_TASK=tid, HB_OUT=str(out), PYTHONDONTWRITEBYTECODE='1')
        if ref is not None:
            env.update(HB_REFERENCE_PRODUCT=str(ref), HB_EXPECTED_SCORE=str(expected))
        result = scenario.call([sys.executable, '-B', 'qualify.py'], cwd=scene, env=env,
                               logs=row / 'logs', name='qualification', timeout=ns.timeout)
        ok = result.exit_code == 0 and not result.timed_out and _passed(out / 'qualification.json', expected)
        report['tasks'].append({'id': tid, 'qualified': ok, 'timed_out': result.timed_out,
                                'exit_code': result.exit_code, 'directory': row.name})
        (audit / 'summary.json').write_text(json.dumps(report, indent=2) + '\n')
        if not ok:
            break  # Fail fast; do not start more potentially expensive jobs.
    report['qualified'] = len(report['tasks']) == len(ids) and all(row['qualified'] for row in report['tasks'])
    (audit / 'summary.json').write_text(json.dumps(report, indent=2) + '\n')
    return report
