"""Private, content-bound preflight evidence; never open a formal experiment here."""
from __future__ import annotations

from dataclasses import replace
import json
import math
import os
from pathlib import Path
from tempfile import TemporaryDirectory
from uuid import uuid4

from . import evaluation, project, setup, tasks_check
from .project_paths import ConfigError, disjoint, resolve
from .state import exclusive


def identity(inputs: dict) -> str:
    return evaluation.digest({'evaluation': inputs['evaluation_id'], 'checks': inputs['checks'],
                              'new_verifier': inputs['new_verifier'],
                              'solver': inputs['products']['solver'], 'harness': inputs['harness'],
                              'run_seconds': inputs['limits']['run_seconds']})


def _write(path: Path, data: dict) -> None:
    tmp = path.with_name(f'.{uuid4().hex}.tmp')
    tmp.write_text(json.dumps(data, allow_nan=False, indent=2) + '\n', encoding='utf-8')
    os.replace(tmp, path)


def _expected(sample: dict) -> dict:
    names = {'score': 'reference', 'empty_score': 'nop', 'wrong_score': 'wrong'}
    return {step: sample[k] for k, step in names.items() if k in sample}


def _assess(row: dict, sample: dict, folder: Path) -> None:
    row['expected'] = _expected(sample)
    if row.get('passed') is not True:
        return
    scores = ['reference', 'nop', 'replay'] + (['wrong'] if 'wrong' in sample else [])
    for step in scores:
        actual = row.get(step)
        expected = row['expected'].get(step, actual)
        if (type(actual) not in (int, float) or not math.isfinite(actual) or actual != expected
                or (step in ('nop', 'wrong') and actual >= row['reference'])
                or (step == 'replay' and actual != row['reference'])):
            row.update(passed=False, step=step, error=f'{step}: expected {expected}, got {actual}',
                       log=str(folder / 'result.json'))
            return
    if row.get('product') != 'ok':
        row.update(passed=False, step='product', error='Product start was not verified',
                   log=str(folder / 'result.json'))


def _folder(config: project.Project) -> Path:
    root = config.task_check
    if root.is_symlink():
        raise ConfigError(f'{root}: use a private directory, not a symbolic link')
    for other in (config.task_root, config.scenario, config.state, config.task_bank,
                  config.solver_harness):
        if other is not None:
            disjoint(root, other, 'private qualification files')
    return root


def run(config: project.Project, site: project.Site, inputs: dict, *, evidence_for=None) -> None:
    root = _folder(evidence_for or config)
    root.mkdir(mode=0o700, exist_ok=True)
    key = identity(inputs)
    with exclusive(root, 'plan --test', 'qualification.lock'):
        dest = root / f'validation-{uuid4().hex}'
        dest.mkdir(mode=0o700)
        marker = root / f'{key}.json'
        _write(marker, {'directory': dest.name, 'complete': False})
        rows = tasks_check.read(config, inputs['checks'])
        with TemporaryDirectory(dir=dest) as scratch:
            # Only the staging location changes. The resolved source paths stay absolute.
            private = replace(config, path=Path(scratch) / project.PROJECT_NAME,
                              state=Path(scratch) / 'unused-state')
            setup.setup(private, site, qualification=True)
            for row in rows:
                tid = row['id']
                sample = config.evaluation.get('checks', {}).get(tid, {})
                reference = resolve(config.root, sample['reference']) if 'reference' in sample else None
                wrong = resolve(config.root, sample['wrong']) if 'wrong' in sample else None
                if row['problems']:
                    raise ConfigError(f'{tid}: task changed during qualification')
                tasks_check._run(private, dest, row, reference, sample.get('score'), wrong)
                _assess(row, sample, dest / tid)
        current = project.load_project(config.path, site_path=site.path)
        current_site = project.load_site(site.path)
        grading = evaluation.manifest(current, current_site)
        if (current.sha256 != config.sha256 or current_site.sha256 != site.sha256
                or evaluation.digest(grading) != inputs['evaluation_id']
                or evaluation.checks(current, grading) != inputs['checks']):
            raise ConfigError('Inputs changed during qualification; preview and test again.')
        record = {'identity': key, 'evaluation_id': inputs['evaluation_id'], 'tasks': rows}
        _write(dest / 'summary.json', record)
        _write(marker, {'directory': dest.name, 'complete': True, 'digest': evaluation.digest(record)})


def read(config: project.Project, grading: dict, inputs: dict) -> tuple[dict | None, str | None]:
    """Read back both the host summary and each original result, including failed steps."""
    root = _folder(config)
    key = identity(inputs)
    marker = root / f'{key}.json'
    if not marker.exists():
        return None, 'VALIDATION_REQUIRED'
    try:
        pointer = json.loads(marker.read_bytes())
        if not isinstance(pointer, dict) or pointer.get('complete') is not True:
            return None, 'VALIDATION_INCOMPLETE'
        dest = root / pointer['directory']
        if dest.parent != root or dest.is_symlink() or not dest.name.startswith('validation-'):
            raise ValueError
        record = json.loads((dest / 'summary.json').read_bytes())
        if (not isinstance(record, dict) or evaluation.digest(record) != pointer['digest']
                or record['identity'] != key or record['evaluation_id'] != inputs['evaluation_id']):
            raise ValueError
        rows = record['tasks']
        if not isinstance(rows, list) or [r['id'] for r in rows] != list(inputs['checks']):
            raise ValueError
        for row in rows:
            folder = dest / row['id']
            actual = json.loads((folder / 'result.json').read_bytes())
            checked = {'id': row['id'], 'side': row['side'], 'problems': [], **actual}
            _assess(checked, inputs['checks'][row['id']], folder)
            if checked != row:
                raise ValueError
    except (OSError, KeyError, TypeError, ValueError):
        return None, 'VALIDATION_DAMAGED'
    covered = [row['id'] for row in rows if row.get('passed') is True]
    tasks = grading['tasks']
    report = {**record, 'directory': str(dest), 'covered': covered,
              'untested': [t for t in tasks if t not in inputs['checks']]}
    if len(covered) != len(rows):
        return report, 'VALIDATION_FAILED'
    if {tasks[t]['verifier'] for t in covered} != {t['verifier'] for t in tasks.values()}:
        return report, 'VALIDATION_COVERAGE'
    return report, None
