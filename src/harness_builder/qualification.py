"""Private, content-bound preflight evidence; never open a formal experiment here."""
from __future__ import annotations

from contextlib import ExitStack
from dataclasses import replace
import json
import math
import os
import subprocess
from pathlib import Path
from tempfile import TemporaryDirectory
from uuid import uuid4

from . import evaluation, project, setup, tasks_check
from .project_paths import ConfigError, disjoint, resolve
from .state import Busy, exclusive
from .portable import NATIVE_BINARY as EVIDENCE_BINARY


def _binding(inputs: dict) -> dict:
    return {'evaluation': inputs['evaluation_id'], 'checks': inputs['checks'],
            'new_verifier': inputs['new_verifier'], 'solver': inputs['products']['solver'],
            'harness': inputs['harness'], 'run_seconds': inputs['limits']['run_seconds']}


def identity(inputs: dict) -> str:
    return evaluation.digest(_binding(inputs))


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


def progress(dest: Path, checks: dict) -> dict:
    """Inspect only filenames. A reported result is not proof that a task passed."""
    steps = ('version', 'wrong', 'replay', 'nop', 'oracle')
    reported = 0
    last_task = last_step = None
    for tid in checks:
        folder = dest / tid
        if folder.is_symlink() or not folder.is_dir():
            continue
        last_task = tid
        last_step = next((s for s in steps if (folder / s).is_dir()), None)
        if not (folder / 'result.json').is_file():
            break
        reported += 1
    return {'directory': str(dest), 'reported': reported, 'total': len(checks),
            'last_task': last_task, 'last_step': last_step}


def _result(folder, row, sample):
    path = folder / 'result.json'
    if folder.is_symlink() or path.is_symlink() or not path.is_file():
        raise ValueError
    actual = json.loads(path.read_bytes())
    if not isinstance(actual, dict) or actual.keys() & {'id', 'side', 'problems'}:
        raise ValueError
    checked = {'id': row['id'], 'side': row['side'], 'problems': [], **actual}
    _assess(checked, sample, folder)
    return checked, actual


def _resume(marker, key, rows, inputs):
    """Only a host checkpoint for these exact staged inputs can attest to a completed task."""
    try:
        if marker.is_symlink():
            return {}
        saved = json.loads(marker.read_bytes())
        if not isinstance(saved, dict) or saved.get('complete') is not False or saved.get('identity') != key:
            return {}
        folder = marker.parent / saved['directory']
        if (folder.is_symlink() or folder.parent != marker.parent or not folder.name.startswith('validation-')
                or not isinstance(saved['passed'], dict)):
            return {}
        recovered = {}
        for row in rows:
            tid = row['id']
            if tid not in saved['passed']:
                continue
            checked, actual = _result(folder / tid, row, inputs['checks'][tid])
            if checked.get('passed') is not True or evaluation.digest(checked) != saved['passed'][tid]:
                return {}
            recovered[tid] = actual
        return recovered
    except (OSError, ValueError, TypeError, KeyError):
        return {}


def _request(config, root, grading, inputs):
    tasks = grading['tasks']
    return dict(root=str(root.absolute()), binding=_binding(inputs), order=list(inputs['checks']),
                tasks=list(tasks), verifiers={k: v['verifier'] for k, v in tasks.items()},
                sides={tid: side for side, ids in config.split.items() for tid in ids})


def _recheck(config, site, inputs, trial_id):
    current = project.load_project(config.path, site_path=site.path, trial_id=trial_id)
    current_site = project.load_site(site.path)
    grading = evaluation.manifest(current, current_site)
    if (current.sha256 != config.sha256 or current_site.sha256 != site.sha256
            or evaluation.digest(grading) != inputs['evaluation_id']
            or evaluation.checks(current, grading) != inputs['checks']):
        raise ConfigError('Inputs changed during qualification; preview and test again.')


def _native_run(config, site, inputs, root, resume, on_task, only, trial_id):
    from .portable import require_consent
    require_consent()
    grading = evaluation.manifest(config, site)
    if evaluation.digest(grading) != inputs['evaluation_id']:
        raise ConfigError('Inputs changed before qualification; preview and test again.')
    request = _request(config, root, grading, inputs)
    request.update(only=only or '', resume=resume)
    rows = tasks_check.read(config, inputs['checks'])
    if any(r['problems'] for r in rows):
        raise ConfigError('Task changed during qualification')
    with ExitStack() as stack, subprocess.Popen([EVIDENCE_BINARY, '_qualify-session'], env={},
            stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True) as proc:
        reply = json.dumps(request, allow_nan=False)
        dest = private = None
        while True:
            proc.stdin.write(reply.encode() + b'\n')
            proc.stdin.flush()
            line = proc.stdout.readline()
            if not line:
                raise ConfigError(proc.stderr.read().decode(errors='replace').strip() or 'Qualification stopped')
            message = json.loads(line)
            reply = message['op']
            if reply == 'busy':
                raise Busy('the state directory is in use: plan --test')
            if reply == 'done':
                if proc.wait() or bool(message['sample']) != bool(only):
                    raise ConfigError('Invalid qualification result')
                return message['sample']
            if reply == 'prepare' and dest is None:
                dest = Path(message['directory'])
                if dest.parent != root.absolute() or not dest.name.startswith('validation-'):
                    raise ConfigError('Unexpected qualification directory')
                scratch = Path(stack.enter_context(TemporaryDirectory(dir=dest)))
                private = replace(config, path=scratch / project.PROJECT_NAME, state=scratch / 'unused-state')
                setup.setup(private, site, qualification=True, trial=trial_id is not None)
            elif reply == 'execute' and private:
                index, tid = message['index'], message['id']
                if not 1 <= index <= len(rows) or rows[index-1]['id'] != tid or (only and only != tid):
                    raise ConfigError('Unexpected qualification task')
                sample = config.evaluation.get('checks', {}).get(tid, {})
                reference = resolve(config.root, sample['reference']) if 'reference' in sample else None
                wrong = resolve(config.root, sample['wrong']) if 'wrong' in sample else None
                if on_task:
                    on_task(dest, inputs['checks'], index, tid)
                tasks_check._run(private, dest, rows[index-1], reference, sample.get('score'), wrong)
            elif reply == 'recheck' and private:
                stack.close()
                _recheck(config, site, inputs, trial_id)
                private = None
            else:
                raise ConfigError('Unexpected qualification operation')


def run(config: project.Project, site: project.Site, inputs: dict, *, evidence_for=None, on_task=None,
        only=None) -> dict | None:
    if only is not None and (not evidence_for or only not in config.split['practice'] or only not in inputs['checks']):
        raise ConfigError('Select a public practice case with validation samples.')
    trial_id = only if not config.split['exam'] else None
    root = _folder(evidence_for or config)
    if EVIDENCE_BINARY and 'HB_INTAKE_DEADLINE' not in os.environ:
        return _native_run(config, site, inputs, root, bool(evidence_for), on_task, only, trial_id)
    root.mkdir(mode=0o700, exist_ok=True)
    key = identity(inputs)
    with exclusive(root, 'plan --test', 'qualification.lock'):
        if only is not None:
            report, _ = read(evidence_for, evaluation.manifest(config, site), inputs)
            if report and 'tasks' in report:
                return next(r for r in report['tasks'] if r['id'] == only)
        dest = root / f'validation-{uuid4().hex}'
        dest.mkdir(mode=0o700)
        marker = root / f'{key}.json'
        rows = tasks_check.read(config, inputs['checks'])
        recovered = _resume(marker, key, rows, inputs) if evidence_for else {}
        checkpoint = {'directory': dest.name, 'complete': False, 'identity': key, 'passed': {}}
        if recovered:
            checkpoint['previous'] = json.loads(marker.read_bytes())['directory']
            for row in rows:
                tid = row['id']
                if tid in recovered:
                    (dest / tid).mkdir()
                    _write(dest / tid / 'result.json', recovered[tid])
                    row.update(recovered[tid])
                    _assess(row, inputs['checks'][tid], dest / tid)
                    checkpoint['passed'][tid] = evaluation.digest(row)
        _write(marker, checkpoint)
        with TemporaryDirectory(dir=dest) as scratch:
            # Only the staging location changes. The resolved source paths stay absolute.
            private = replace(config, path=Path(scratch) / project.PROJECT_NAME,
                              state=Path(scratch) / 'unused-state')
            setup.setup(private, site, qualification=True, trial=trial_id is not None)
            for index, row in enumerate(rows, 1):
                tid = row['id']
                if only is not None and only != tid:
                    continue
                sample = config.evaluation.get('checks', {}).get(tid, {})
                reference = resolve(config.root, sample['reference']) if 'reference' in sample else None
                wrong = resolve(config.root, sample['wrong']) if 'wrong' in sample else None
                if row['problems']:
                    raise ConfigError(f'{tid}: task changed during qualification')
                if tid in recovered:
                    continue
                if on_task:
                    on_task(dest, inputs['checks'], index, tid)
                tasks_check._run(private, dest, row, reference, sample.get('score'), wrong)
                _assess(row, sample, dest / tid)
                if evidence_for and row.get('passed') is True:
                    checkpoint['passed'][tid] = evaluation.digest(row)
                    _write(marker, checkpoint)
        _recheck(config, site, inputs, trial_id)
        if only is not None:
            # Keep the verified checkpoint, never publish a complete validation for a sample.
            return next(r for r in rows if r['id'] == only)
        record = {'identity': key, 'evaluation_id': inputs['evaluation_id'], 'tasks': rows}
        if recovered:
            record.update(resumed=list(recovered), previous=checkpoint['previous'])
        _write(dest / 'summary.json', record)
        _write(marker, {'directory': dest.name, 'complete': True, 'digest': evaluation.digest(record)})


def read(config: project.Project, grading: dict, inputs: dict) -> tuple[dict | None, str | None]:
    """Read back both the host summary and each original result, including failed steps."""
    root = _folder(config)
    if EVIDENCE_BINARY and 'HB_INTAKE_DEADLINE' not in os.environ:
        request = _request(config, root, grading, inputs)
        result = subprocess.run([EVIDENCE_BINARY, '_read-qualification'], env={}, capture_output=True,
                                input=json.dumps(request, allow_nan=False).encode())
        if result.returncode:
            raise ConfigError('Cannot verify qualification evidence')
        try:
            reply = json.loads(result.stdout)
            report, reason = reply['report'], reply['reason']
            if reason not in ('', 'VALIDATION_REQUIRED', 'VALIDATION_INCOMPLETE', 'VALIDATION_DAMAGED',
                              'VALIDATION_FAILED', 'VALIDATION_COVERAGE'):
                raise ValueError
            if not reason and (not isinstance(report, dict) or report.get('identity') != identity(inputs)
                               or report.get('covered') != list(inputs['checks'])):
                raise ValueError
            return report, reason or None
        except (ValueError, KeyError, TypeError):
            raise ConfigError('Invalid qualification response') from None
    key = identity(inputs)
    marker = root / f'{key}.json'
    if not marker.exists():
        return None, 'VALIDATION_REQUIRED'
    try:
        pointer = json.loads(marker.read_bytes())
        if not isinstance(pointer, dict):
            raise ValueError
        dest = root / pointer['directory']
        if dest.parent != root or dest.is_symlink() or not dest.name.startswith('validation-'):
            raise ValueError
        if pointer.get('complete') is not True:
            return progress(dest, inputs['checks']), 'VALIDATION_INCOMPLETE'
        record = json.loads((dest / 'summary.json').read_bytes())
        if (not isinstance(record, dict) or evaluation.digest(record) != pointer['digest']
                or record['identity'] != key or record['evaluation_id'] != inputs['evaluation_id']):
            raise ValueError
        rows = record['tasks']
        if not isinstance(rows, list) or [r['id'] for r in rows] != list(inputs['checks']):
            raise ValueError
        for row in rows:
            folder = dest / row['id']
            checked, _ = _result(folder, row, inputs['checks'][row['id']])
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
