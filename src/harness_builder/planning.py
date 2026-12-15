"""Resolve an experiment without initializing a state, running code or using a bank."""
from __future__ import annotations

from dataclasses import dataclass
from pathlib import Path

from . import evaluation, method, project, runtime, scenario, setup, tasks_check
from .harness_repo import HarnessError, tree_hash
from .project_paths import ConfigError


@dataclass(frozen=True)
class Plan:
    project: project.Project
    site: project.Site
    evaluation: dict
    inputs: dict
    summary: dict


def issue(code: str, path: str, message: str, *, user=False) -> dict:
    return {'code': code, 'path': path, 'message': message, 'requires_user': user}


def incomplete(issues: list[dict], **fields) -> dict:
    return {'schema_version': 1, 'stage': 'evaluation', 'ready': False,
            'plan_id': None, 'evaluation_id': None, 'issues': issues,
            'next_action': 'resolve_issues', **fields}


def budget(split: dict, exam: dict, limits: dict) -> dict:
    def attempts(n):
        return {'runs': n, 'max_runs': n * (1 + exam['invalid_reruns'])}

    objects = 1 + len(exam['compare']) + int(exam.get('without_model', False))
    return {'check': {'runs': 1}, 'baseline': attempts(len(split['practice'])),
            'developer': {'seconds': limits['dev_seconds'], **(limits['dev_budget'] or {})},
            'per_run': {'seconds': limits['run_seconds'], **(limits['run_budget'] or {})},
            'parallel_runs': limits['parallel_runs'], 'delivery_per_nomination': attempts(1),
            'exam': attempts(objects * len(split['exam']) * exam['repeats'])}


def _products(config: project.Project, site: project.Site) -> dict:
    products = {}
    for role, name in [('solver', config.solver_product), ('developer', config.developer_product)]:
        if name not in site.products:
            raise ConfigError(f'configure [products.{name}] in the site file')
        folder, adapter = site.products[name], site.descriptions[name]
        if problem := runtime.problem(folder, adapter):
            raise ConfigError(f'product {name}: {problem}')
        products[role] = {'product': name, 'runtime': tree_hash(folder),
                          'adapter': tree_hash(adapter), 'model': config.models[role]}
        if project.PLACEHOLDER.search(config.models[role]):
            raise ConfigError(f'[{role}] set a model name in project.toml')
    return products


def resolve(config: project.Project, site: project.Site, *, target: str) -> Plan:
    selected = method.load(config.developer_method)
    summary = incomplete([], name=config.name, target=target, method=selected['name'],
                         method_id=selected['method_id'], tasks={k: len(v) for k, v in config.split.items()},
                         models=config.models, solver=config.solver_product, developer=config.developer_product)
    errors = summary['issues']
    for row in tasks_check.read(config):
        errors.extend(issue('TASK_INVALID', row['id'], m) for m in row['problems'])
    if not evaluation.pinned(site.developer['image']):
        errors.append(issue('IMAGE_NOT_PINNED', 'developer.image',
                            'Set an immutable developer image (image@sha256:digest) in site.toml.'))
    if config.proposed:
        errors.append(issue('SPLIT_PROPOSED', 'tasks', 'Confirm the proposed split first.', user=True))
    if site.adapter['reserve_seconds'] >= config.limits['run_seconds']:
        errors.append(issue('LIMIT_INVALID', 'reserve_seconds', 'Reserve leaves no solver time.'))
    try:
        scenario._exam(config.exam, config.scenario)
        summary['budget'] = budget(config.split, config.exam, config.limits)
        project.check_solver_harness(config)
        products = _products(config, site)
        if errors:
            return Plan(config, site, {}, {}, summary)
        grading = evaluation.manifest(config, site)
        checks = evaluation.checks(config, grading)
        adapter = site.descriptions[config.solver_product]
        harness = config.solver_harness or adapter / runtime.descriptor(adapter)['harness']
        inputs = {'evaluation_id': evaluation.digest(grading), 'products': products,
                  'harness': setup._harness_tree_hash(harness), 'method_id': selected['method_id'],
                  'materials': [tree_hash(p) for p in config.materials], 'settings': config.settings,
                  'developer': site.developer, 'limits': config.limits, 'exam': config.exam,
                  'target': target, 'checks': checks, 'new_verifier': config.evaluation.get('new_verifier', False),
                  'model_service': evaluation.digest(site.models)}
    except evaluation.UnpinnedImage as e:
        errors.append(issue('IMAGE_NOT_PINNED', 'tasks', str(e)))
    except (ConfigError, scenario.ScenarioError, HarnessError, OSError, ValueError) as e:
        errors.append(issue('INPUT_INVALID', 'project', str(e)))
    if errors:
        return Plan(config, site, {}, {}, summary)
    summary.update(plan_id=evaluation.digest(inputs), evaluation_id=inputs['evaluation_id'],
                   scoring={**grading['grading'], 'direction': grading['direction'],
                            'rule': config.evaluation.get('rule', 'task_verifiers')},
                   initial_harness=inputs['harness'], checks=list(checks),
                   next_action='test_evaluation')
    errors.append(issue('VALIDATION_REQUIRED', 'evaluation', 'Run hb-host plan --test.'))
    return Plan(config, site, grading, inputs, summary)


def preview(root: Path, site: Path | None, *, exam: bool = False) -> dict:
    try:
        config = project.load_project(root / project.PROJECT_NAME, site_path=site)
        machine = project.load_site(project.find_site(site, config.root))
        return resolve(config, machine, target='exam' if exam else 'deliver').summary
    except (ConfigError, OSError) as e:
        return incomplete([issue('CONFIG_INVALID', 'project', str(e))])


def describe(plan: dict) -> str:
    lines = []
    if 'tasks' in plan:
        lines.extend([f"Project: {plan['name']} ({plan['target']})",
                      f"Tasks: {plan['tasks']['practice']} practice, {plan['tasks']['exam']} exam",
                      f"Developer: {plan['developer']} / {plan['models']['developer']} / {plan['method']}",
                      f"Solver: {plan['solver']} / {plan['models']['solver']}"])
    if 'scoring' in plan:
        scoring = plan['scoring']
        lines.extend([f"Scoring: {scoring['rule']}, higher is better, {scoring['aggregate']}, "
                      f"missing score = {scoring['failure_score']}",
                      f"Evaluation: {plan['evaluation_id']}", f"Plan: {plan['plan_id']}"])
    if 'budget' in plan:
        b = plan['budget']
        lines.extend([f"Development only: {b['developer']}; parallel runs: {b['parallel_runs']}",
                      f"Per run: {b['per_run']}; access check: 1 run"])
        for label, key in [('Baseline', 'baseline'), ('Delivery per nomination', 'delivery_per_nomination'),
                           ('Exam' if plan['target'] == 'exam' else 'Exam (not requested)', 'exam')]:
            lines.append(f"{label}: {b[key]['runs']} runs, at most {b[key]['max_runs']} with retries")
    lines.extend(f"{i['code']} [{i['path']}]: {i['message']}" for i in plan['issues'])
    lines.append('Next: ' + plan['next_action'])
    return '\n'.join(lines)
