"""Qualification for trusted native scenarios using their actual scoring command."""
from __future__ import annotations

from hashlib import sha256
import json
import shutil
import tomllib
from uuid import uuid4

from . import baseline_import, evaluation, method, planning, project, qualification, scenario, setup
from .harness_repo import tree_hash
from .project_paths import ConfigError, disjoint
from .state import exclusive


def _samples(scene, raw):
    project._table(raw, 'evaluation.toml', {'rule': str, 'checks': dict},
                   {'baseline_sha256': str, 'solver_product': str})
    if not raw['checks']:
        raise ConfigError('evaluation.toml: provide at least one known scored submission')
    samples = {}
    for tid, row in raw['checks'].items():
        if tid not in scene.tasks:
            raise ConfigError(f'unknown qualification task {tid}')
        project._table(row, f'checks.{tid}', {'reference': str, 'score': project.NUMBER},
                       {'wrong': str, 'empty_score': project.NUMBER, 'wrong_score': project.NUMBER})
        if 'wrong_score' in row and 'wrong' not in row:
            raise ConfigError(f'{tid}: missing wrong sample')
        samples[tid] = dict(row)
        for name in ('reference', 'wrong'):
            if name not in row:
                continue
            folder = (scene.root / row[name]).resolve()
            if not folder.is_relative_to(scene.root / 'private') or not folder.is_dir():
                raise ConfigError(f'{tid}: place {name} in a private/ subdirectory')
            samples[tid][name] = tree_hash(folder)
    return samples


def _run(scene, raw, dest):
    rows = []
    for tid, sample in raw['checks'].items():
        work = dest / tid
        empty = work / 'empty'
        empty.mkdir(parents=True)
        row = {'id': tid, 'side': 'practice' if tid in scene.practice else 'exam',
               'problems': [], 'passed': True, 'expected': qualification._expected(sample)}
        for step, key in [('reference', 'reference'), ('nop', None), ('replay', 'reference'),
                          ('wrong', 'wrong')]:
            if key and key not in sample:
                continue
            folder = work / step
            product = empty if not key else scene.root / sample[key]
            result = scene.score(tid, product, folder / 'score', folder,
                                 timeout=scene.limits['score_seconds'], private_out=folder / 'private')
            value = row[step] = scene.score_value(folder / 'score')
            expected = row['expected'].get(step, value)
            if (result.exit_code != 0 or result.timed_out or value is None or value != expected
                    or (step in ('nop', 'wrong') and value >= row['reference'])
                    or (step == 'replay' and value != row['reference'])):
                row.update(passed=False, step=step, log=str(result.stderr),
                           error=f'{step}: unexpected score {value}; check the known submission')
                break
        rows.append(row)
    return rows


def resolve(scene: scenario.Scenario, *, target: str, test=False) -> planning.Plan:
    scene.check_host_execution()
    root = scene.root
    rules = root / 'evaluation.toml'
    if setup.is_generated(root):
        raise ConfigError('Use the source project and site for a generated scenario.')
    if not rules.is_file():
        summary = planning.incomplete([planning.issue('SCORING_RULE_REQUIRED', 'evaluation.toml',
            'Declare the user rule and known submissions in evaluation.toml.', user=True)],
            next_action='request_scoring_rule')
        return planning.Plan(None, None, {}, {}, summary)
    if any(p.is_symlink() for p in root.rglob('*')):
        raise ConfigError('Native scenario snapshots require regular files and directories')
    for tid in scene.practice:
        if folder := scene.tasks[tid].files:
            disjoint(folder, root / 'private', 'private validation samples')
    disjoint(scene.initial_harness, root / 'private', 'private validation samples')
    try:
        with rules.open('rb') as stream:
            raw = tomllib.load(stream)
    except tomllib.TOMLDecodeError as e:
        raise ConfigError(f'evaluation.toml: {e}') from None
    samples = _samples(scene, raw)
    selected = method.load(scene.developer.get('method', 'default'))
    if scene.developer.get('method_id', selected['method_id']) != selected['method_id']:
        raise ConfigError('Developer method changed; create a new experiment')
    config = scene.config
    # All native commands and task dependencies are part of the scenario. Keep private
    # qualification samples separate from grading inputs, and hash both for approval.
    files = {p.name: tree_hash(p) if p.is_dir() else sha256(p.read_bytes()).hexdigest()
             for p in root.iterdir() if p.name not in ('private', 'evaluation.toml', 'scenario.json',
                                                       '__pycache__', config['initial_harness'])}
    grading = {'files': files, 'rule': raw['rule'], 'direction': 'higher', 'tasks': config['tasks'],
               'commands': config['commands'], 'split': config['split'], 'score': config['score'],
               'grading': {k: config['exam'][k] for k in ('failure_score', 'invalid_reruns', 'aggregate')},
               'score_seconds': scene.limits['score_seconds']}
    inputs = {'evaluation_id': evaluation.digest(grading), 'method_id': selected['method_id'],
              'target': target, 'checks': samples, 'harness': tree_hash(scene.initial_harness),
              'developer': config['developer'], 'solver_settings': scene.solver_settings,
              'limits': scene.limits, 'exam': config['exam'], 'models': evaluation.digest(scene.models),
              'scenario_files': {p.name: tree_hash(p) if p.is_dir() else sha256(p.read_bytes()).hexdigest()
                                 for p in root.iterdir() if p.name not in ('__pycache__', scenario.CONFIG_NAME)}}
    if 'baseline_sha256' in raw or (root / 'private/baseline').exists():
        inputs['baseline_import'] = baseline_import.inspect(scene, raw.get('baseline_sha256'))
    summary = planning.incomplete([], name=root.name, target=target, method=selected['name'],
        launch_issues=planning.model_issues(scene.models),
        method_id=selected['method_id'], tasks={k: len(v) for k, v in config['split'].items()},
        models={role: scene.models[role] for role in ('solver', 'developer')},
        developer=scene.developer.get('product', 'native'), solver=raw.get('solver_product', 'native'),
        budget=planning.budget(config['split'], config['exam'], scene.limits),
        scoring={**grading['grading'], 'direction': 'higher', 'rule': raw['rule']},
        evaluation_id=inputs['evaluation_id'], plan_id=evaluation.digest(inputs),
        initial_harness=inputs['harness'], checks=list(samples), next_action='test_evaluation')
    if scene.developer.get('delivery_check') == 'static':
        summary['delivery_check'] = 'static'
        summary['budget']['delivery_per_nomination'] = {'runs': 0, 'max_runs': 0}
    evidence = root.parent / f'.{root.name}-qualification'
    if evidence.is_symlink():
        raise ConfigError('Private validation directory must not be a symlink')
    key = evaluation.digest({'evaluation': inputs['evaluation_id'], 'samples': samples})
    marker = evidence / f'{key}.json'
    if test:
        evidence.mkdir(mode=0o700, exist_ok=True)
        with exclusive(evidence, 'qualification', 'validation.lock'):
            qualification._write(marker, {'complete': False})
            dest = evidence / uuid4().hex
            dest.mkdir(mode=0o700)
            snapshot = dest / 'scenario'
            shutil.copytree(root, snapshot)
            source_hash = tree_hash(root)
            if tree_hash(snapshot) != source_hash:
                raise ConfigError('Scenario changed while creating qualification snapshot')
            rows = _run(scenario.load(snapshot), raw, dest)
            if tree_hash(snapshot) != source_hash or tree_hash(root) != source_hash:
                raise ConfigError('Scenario changed during qualification')
            record = {'directory': str(dest), 'tasks': rows, 'identity': key}
            qualification._write(dest / 'summary.json', record)
            qualification._write(marker, {'complete': True, 'directory': dest.name,
                                          'digest': evaluation.digest(record)})
    reason = 'VALIDATION_REQUIRED'
    if marker.exists():
        try:
            pointer = json.loads(marker.read_bytes())
            dest = evidence / pointer['directory']
            if dest.parent != evidence or dest.resolve() != dest or pointer['complete'] is not True:
                raise ValueError
            record = json.loads((dest / 'summary.json').read_bytes())
            if record['identity'] != key or evaluation.digest(record) != pointer['digest']:
                raise ValueError
            covered = [r['id'] for r in record['tasks'] if r['passed'] is True]
            summary['validation'] = dict(record, covered=covered,
                                         untested=[tid for tid in scene.tasks if tid not in samples])
            if covered == list(samples):
                summary.update(ready=True, next_action='confirm_plan')
            else:
                reason = 'VALIDATION_FAILED'
        except (KeyError, ValueError, TypeError, OSError):
            reason = 'VALIDATION_DAMAGED'
    if not summary['ready']:
        summary['issues'].append(planning.issue(reason, 'evaluation.toml',
                                                 'Verify known scores with plan --test.'))
    return planning.Plan(None, None, grading, inputs, summary)
