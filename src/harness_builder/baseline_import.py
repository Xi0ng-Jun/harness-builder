"""Approved, complete practice baselines for native scenarios."""
from __future__ import annotations

import json
import math
import re
import shutil
from hashlib import sha256
from pathlib import Path
from tempfile import TemporaryDirectory

from . import evaluation, evidence
from .harness_repo import make_read_only, tree_hash, tree_hash_filtered
from .project_paths import ConfigError


def contract(scene):
    # Exclude the researcher and its budget, not the solver or scoring commands.
    cfg = scene.config
    return evaluation.digest({
        'files': {p.name: tree_hash(p) if p.is_dir() else sha256(p.read_bytes()).hexdigest()
                  for p in scene.root.iterdir() if p.name not in
                  ('private', 'scenario.json', 'evaluation.toml', '__pycache__')},
        'config': {k: cfg[k] for k in ('tasks', 'commands', 'score', 'split', 'exam', 'initial_harness')},
        'models': {k: v for k, v in scene.models.items() if not k.startswith('developer')},
        'settings': scene.solver_settings,
        'limits': {k: scene.limits[k] for k in ('run_seconds', 'run_budget', 'score_seconds')},
    })


def archive_hash(folder):
    return tree_hash_filtered(folder, ignore_names=frozenset())


def inspect(scene, expected):
    folder = scene.root / 'private/baseline'
    if (not expected or folder.resolve() != folder or any(p.is_symlink() for p in folder.rglob('*'))
            or archive_hash(folder) != expected):
        raise ConfigError('Baseline archive changed; prepare a new experiment')
    try:
        manifest = json.loads((folder / 'manifest.json').read_bytes())
        if manifest['contract'] != contract(scene):
            raise ConfigError('Imported baseline does not match the solver, tasks or evaluator')
        runs = manifest['runs']
        if (not isinstance(runs, dict) or set(runs) != set(scene.practice)
                or len(set(runs.values())) != len(runs)):
            raise ConfigError('Need exactly one distinct baseline per practice task')
        initial = tree_hash(scene.initial_harness)
        models = None
        for task, rid in runs.items():
            if not re.fullmatch(r'r[0-9]+', rid):
                raise ConfigError('Invalid imported run ID')
            d = folder / rid
            row = json.loads((d / 'record.json').read_bytes())
            actual = row['usage']['response_models']
            if (not isinstance(actual, list) or len(actual) != 1 or not isinstance(actual[0], str)
                    or not actual[0] or (models and actual != models)):
                raise ConfigError('Expected one consistent solver response model across the baseline')
            models = actual
            if (row['run'] != rid or row['task'] != task or row['area'] != 'dev'
                    or row['pool'] != 'baseline' or row['version'] != 'v0'
                    or row['harness_hash'] != initial or row['model_allowed'] is not True
                    or row['invalid']['verdict'] != 'valid' or row['solver_settings'] != scene.solver_settings
                    or row['run_seconds'] != scene.limits['run_seconds']
                    or row['score_result']['exit_code'] != 0 or row['score_result']['timed_out']
                    or type(row['score']) not in (int, float) or not math.isfinite(row['score'])
                    or scene.score_value(d / 'score') != row['score']):
                raise ConfigError(f'Incompatible baseline record for {task}')
        return dict(sha256=expected, source=manifest['source'], runs=runs, response_models=models)
    except (KeyError, TypeError, ValueError, OverflowError) as exc:
        raise ConfigError('Invalid baseline archive') from exc


def install(state, info, *, verify_only=False):
    """Under the approval lock, resume even between publishing a run and indexing it."""
    ledger = state.ledger
    archive = state.scenario.root / 'private/baseline'
    if inspect(state.scenario, info['sha256']) != info:
        raise ConfigError('Frozen baseline differs from approved baseline')
    finished = {e['data']['run']: e['data'] for e in ledger.entries('run_finished')
                if e['data']['area'] == 'dev'}
    indexed = {e['data']['run']: e['data'] for e in ledger.entries('baseline_run')}
    conditions = evidence.conditions(state, state.scenario.limits['run_seconds'])
    parent = state.root / 'dev/runs'
    if parent.resolve() != parent:
        raise ConfigError('Invalid baseline destination')
    if not verify_only:
        parent.mkdir(parents=True, exist_ok=True)
    for task, rid in info['runs'].items():
        source, dest = archive / rid, parent / rid
        origin = {'archive': info['sha256'], 'run': rid}
        row = dict(json.loads((source / 'record.json').read_bytes()), **conditions, imported=origin)
        slot = dict(task=task, repeat=1, attempt=1, area='dev', run=rid, version='v0',
                    invalid='valid', imported=origin)
        if finished.get(rid, row) != row or indexed.get(rid, slot) != slot:
            raise ConfigError(f'Conflicting baseline run {rid}')
        if verify_only and (rid not in finished or rid not in indexed):
            raise ConfigError(f'Incomplete imported baseline: {rid}')
        if not dest.exists() and rid not in finished and not dest.is_symlink():
            with TemporaryDirectory(dir=state.root) as tmp:
                stage = shutil.copytree(source, Path(tmp) / 'run')
                # Moving a directory across parents updates '..' on Linux.
                stage.chmod(0o700)
                stage.rename(dest)
        if (dest.is_symlink() or not dest.is_dir() or any(p.is_symlink() for p in dest.rglob('*'))
                or archive_hash(dest) != archive_hash(source)):
            raise ConfigError(f'Imported run changed: {rid}')
        if verify_only:
            continue
        make_read_only(dest)
        if rid not in finished:
            ledger.append('run_finished', **row)
        if rid not in indexed:
            ledger.append('baseline_run', **slot)
    prior = ledger.last('baseline_imported')
    if prior and prior['data'] != info:
        raise ConfigError('Baseline import receipt differs from approved plan')
    if not prior and verify_only:
        raise ConfigError('Incomplete baseline import')
    if not prior:
        ledger.append('baseline_imported', **info)
