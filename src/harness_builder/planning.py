"""Resolve an experiment without initializing a state, running code or using a bank."""
from __future__ import annotations

from dataclasses import dataclass, replace
import os
from pathlib import Path
import shlex

from . import evaluation, method, project, qualification, runtime, scenario, setup, tasks_check
from .harness_repo import HarnessError, tree_hash
from .project_paths import ConfigError, check_materials


@dataclass(frozen=True)
class Plan:
    project: project.Project | None
    site: project.Site | None
    evaluation: dict
    inputs: dict
    summary: dict
    folders: tuple[Path, ...] = ()


def _material_hash(path):
    if path.is_file():
        from .simple import Layout
        layout = Layout()
        layout.copy(path, Path('material') / path.name)
        return layout.digest('material')
    return tree_hash(path)


def scoped(plan: Plan, options) -> Plan:
    """Use exactly the same execution overrides for a preview and its approval."""
    if not plan.inputs or options is None:
        return plan
    config = plan.project
    state = options.state or (config.state if config else None)
    scene = config.scenario if config else Path(options.scenario)
    keep = [('scenario', scene), *(config.keep_apart() if config else
            [('private qualification', scene.parent / f'.{scene.name}-qualification')])]
    if state:
        keep.append(('state', state))
    extra = getattr(options, 'materials', [])
    folders = check_materials([*(config.materials if config else ()), *extra], 'materials', keep)
    materials = []
    for path in folders:
        declared_file = config and path in config.materials and path.is_file()
        if not (path.is_dir() or declared_file) or any(p.is_symlink() for p in path.rglob('*')):
            raise ConfigError(f'{path}: materials must be directories without symbolic links')
        materials.append({'name': path.name, 'hash': _material_hash(path)})
    if state and (state / 'materials').exists():
        # Existing add-material entries are part of the proposal, not a side channel.
        from .ledger import Ledger
        from .materials import Materials
        if not (state / 'ledger/lock').is_file():
            raise ConfigError('Unrecorded materials in state')
        store = Materials(state / 'materials', Ledger(state / 'ledger'), create=False)
        if store.verify():
            raise ConfigError('Materials changed since registration')
        frozen = store.ledger.last('evaluation_frozen')
        saved = [{'name': e['data']['material'], 'hash': e['data']['hash']}
                 for e in store.ledger.entries('material_added') if not frozen or e['seq'] < frozen['seq']]
    else:
        saved = []
    if state and not extra and (state / 'frozen/materials').is_dir():
        materials = [{'name': p.name, 'hash': tree_hash(p)}
                     for p in sorted((state / 'frozen/materials').glob('*/*'))]
    target = getattr(options, 'until', None) or plan.inputs['target']
    tasks = getattr(options, 'task', None)
    if isinstance(tasks, str):
        tasks = [tasks]
    repeats = getattr(options, 'repeats', 1)
    if repeats < 1 or (tasks and len(set(tasks)) != len(tasks)):
        raise ConfigError('Use a positive repeat count and unique practice tasks')
    if tasks:
        practice = config.split['practice'] if config else plan.evaluation['split']['practice']
        if not set(tasks) <= set(practice):
            raise ConfigError('Select only practice tasks')
    scope = {'sandbox': getattr(options, 'sandbox', 'local'), 'tasks': tasks, 'repeats': repeats}
    if plan.site and plan.site.native:
        scope['sandbox'] = 'trusted-native'
    inputs = dict(plan.inputs, target=target, scope=scope, material_files=materials, registered=saved)
    runs = (len(tasks) if tasks else plan.summary['tasks']['practice']) * repeats
    baseline = {'runs': runs, 'max_runs': runs * (1 + inputs['exam']['invalid_reruns'])}
    summary = dict(plan.summary, target=target, plan_id=evaluation.digest(inputs), scope=scope,
                   materials=materials + saved, budget=dict(plan.summary['budget'], baseline=baseline))
    if imported := inputs.get('baseline_import'):
        if tasks or repeats != 1:
            raise ConfigError('Reused baseline requires one repeat of the full practice set')
        summary['baseline_import'] = imported
        baseline.update(runs=0, max_runs=0, reused=len(imported['runs']))
    score = plan.evaluation.get('score', {'file': 'score.json', 'key': 'score'})
    field = score['file'] + (':' + score['key'] if 'key' in score else '')
    summary['scoring'] = dict(summary['scoring'], field=field)
    summary['check_samples'] = {
        tid: {'expected': qualification._expected(row), 'digest': evaluation.digest(row)}
        for tid, row in inputs['checks'].items()}
    summary['not_selected'] = [tid for group in plan.evaluation['split'].values()
                               for tid in group if tid not in inputs['checks']]
    return replace(plan, inputs=inputs, summary=summary, folders=folders)


def authorize(plan: dict, accepted_id: str, *, exam: bool) -> None:
    if not accepted_id or accepted_id != plan['plan_id'] or exam != (plan.get('target') == 'exam'):
        raise ConfigError('PLAN_CHANGED: preview the requested scope and confirm its current plan ID')
    if not plan['ready']:
        raise ConfigError('Validation required: ' + '; '.join(i['message'] for i in plan['issues']))


def issue(code: str, path: str, message: str, *, user=False) -> dict:
    return {'code': code, 'path': path, 'message': message, 'requires_user': user}


def model_issues(models):
    problems = []
    for role in ('solver', 'developer'):
        settings = project.upstream_settings(models, role)
        key = settings['key_env']
        if not os.getenv(key):
            problems.append(issue('KEY_REQUIRED', key, f'Set ${key} in the launch environment.', user=True))
        if problem := project._url_problem(settings['url'], os.environ):
            problems.append(issue('SERVICE_REQUIRED', 'models', problem, user=True))
    return [row for i, row in enumerate(problems) if row not in problems[:i]]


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


def _products(config: project.Project, site: project.Site, errors, layout=None) -> dict:
    products = {}
    for role, name in [('solver', config.solver_product), ('developer', config.developer_product)]:
        if project.PLACEHOLDER.search(config.models[role]):
            errors.append(issue('MODEL_REQUIRED', role + '.model',
                                f'Set the {role} model name in project.toml.', user=True))
        if role == 'solver' and layout:
            identity = tree_hash(layout.external_runtime) if layout.external_runtime else layout.digest('runtime')
            products[role] = {'product': name, 'runtime': identity,
                              'adapter': layout.digest('adapter'), 'model': config.models[role]}
            continue
        if name not in site.products:
            errors.append(issue('PRODUCT_REQUIRED', f'site.products.{name}.path',
                                f'Configure [products.{name}] in {site.path}.'))
            continue
        folder, adapter = site.products[name], site.descriptions[name]
        if problem := runtime.problem(folder, adapter):
            hint = f'Set [products.{name}] path in {site.path}.'
            errors.append(issue('PRODUCT_REQUIRED', f'site.products.{name}.path', f'{problem}. {hint}'))
            continue
        products[role] = {'product': name, 'runtime': tree_hash(folder),
                          'adapter': tree_hash(adapter), 'model': config.models[role]}
    return products


def resolve(config: project.Project, site: project.Site, *, target: str, layout=None) -> Plan:
    from . import trial
    if not layout and not config.exam_group:
        trial.check_exam(config.root, dict(config.split, path=str(config.task_root), groups=config.groups))
    selected = method.load(config.developer_method)
    summary = incomplete([], name=config.name, target=target, method=selected['name'], site=str(site.path),
                         launch_issues=model_issues(site.models),
                         method_id=selected['method_id'], tasks={k: len(v) for k, v in config.split.items()},
                         models=config.models, solver=config.solver_product, developer=config.developer_product)
    errors = summary['issues']
    for row in ([] if layout else tasks_check.read(config)):
        errors.extend(issue('TASK_INVALID', row['id'], m) for m in row['problems'])
    if site.native:
        from .portable import WARNING, capabilities
        summary.update(isolation=False, warning=WARNING, host=capabilities())
        if target == 'exam':
            raise ConfigError('Blind exams require an isolated backend; trusted-native cannot run exams.')
        if config.solver_product != 'hb-file-program':
            raise ConfigError('trusted-native requires a file program via connect, not Docker/Harbor tasks.')
    if config.proposed:
        errors.append(issue('SPLIT_PROPOSED', 'tasks', 'Confirm the proposed split first.', user=True))
    if site.adapter['reserve_seconds'] >= config.limits['run_seconds']:
        errors.append(issue('LIMIT_INVALID', 'reserve_seconds', 'Reserve leaves no solver time.'))
    try:
        scenario._exam(config.exam, config.scenario)
        summary['budget'] = budget(config.split, config.exam, config.limits)
        project.check_solver_harness(config)
        products = _products(config, site, errors, layout)
        if errors:
            return Plan(config, site, {}, {}, summary)
        grading = evaluation.manifest(config, site, layout=layout)
        if not layout and (missing := evaluation.missing_references(config, grading)):
            tid = next(iter(missing))
            errors.append(issue('REFERENCE_REQUIRED', 'evaluation.checks',
                f'{len(missing)} saved references needed. Set [evaluation.checks.{tid}] reference (folder containing '
                f'{", ".join(missing[tid])}) and score (known value). Do not infer scores.'))
            summary.update(required_references=missing, evaluation_id=evaluation.digest(grading),
                           next_action='provide_references')
            return Plan(config, site, grading, {}, summary)
        checks = evaluation.checks(config, grading, layout=layout)
        if layout:
            initial = layout.digest('adapter/harness')
        else:
            adapter = site.descriptions[config.solver_product]
            harness = config.solver_harness or adapter / runtime.descriptor(adapter)['harness']
            initial = setup._harness_tree_hash(harness)
        inputs = {'evaluation_id': evaluation.digest(grading), 'products': products,
                  'harness': initial, 'method_id': selected['method_id'],
                  'materials': [_material_hash(p) for p in config.materials], 'settings': config.settings,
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
    validation, reason = qualification.read(config, grading, inputs)
    if reason == 'VALIDATION_INCOMPLETE':
        summary['validation_progress'] = validation
    elif validation is not None:
        summary['validation'] = validation
    if reason:
        message = {'VALIDATION_REQUIRED': 'Run hb-host plan --test.',
                   'VALIDATION_INCOMPLETE': 'Validation is in progress or was interrupted. '
                       'Check the original process and remaining time before retrying --test.',
                   'VALIDATION_COVERAGE': 'Include a sample for every distinct verifier.',
                   'VALIDATION_FAILED': 'Check the failed step and expected scores.'}.get(
                       reason, 'Validation evidence is incomplete or damaged. Run hb-host plan --test.')
        errors.append(issue(reason, 'evaluation', message))
    else:
        summary.update(ready=True, next_action='confirm_plan')
    return Plan(config, site, grading, inputs, summary)


def preview(root: Path, site: Path | None, *, exam: bool = False, test: bool = False, options=None) -> dict:
    try:
        from . import intake
        path = root / project.PROJECT_NAME
        if not path.exists():
            return intake.assess(root, intake.inspect(root)['data'], site)
        _, data, _ = project._read(path)
        found = project.find_site(site, root, required=False)
        if getattr(options, 'test_one', None) is not None:
            if data.get('format') != 2 or not isinstance(data.get('agent'), dict) or 'runtime' not in data['agent']:
                raise ConfigError('Use --test-one for file programs only. For Harbor projects use --test.')
            from . import simple
            return simple.resolve_plan(root, site, exam=exam, test=test, options=options).summary
        if data.get('format') == 2:
            from . import trial
            if data.get('mode') == 'paired':
                from . import simple
                return simple.resolve_plan(root, site, exam=exam, test=test, options=options).summary
            trial.check_exam(root, data.get('tasks', {}))
            draft = intake.assess(root, data, site)
            if draft['issues']:
                draft['site'] = str(found) if found else None
                if any(i['code'] == 'SITE_REQUIRED' for i in draft['issues']):
                    draft['next_command'] = ['hb-host', 'prepare']
                return draft
            if 'runtime' in data.get('agent', {}):
                from . import simple
                return simple.resolve_plan(root, site, exam=exam, test=test, options=options).summary
        if not found:
            return incomplete([issue('SITE_REQUIRED', 'site.toml', 'Preview machine setup with hb-host prepare.')],
                              next_command=['hb-host', 'prepare'])
        config = project.load_project(root / project.PROJECT_NAME, site_path=site)
        machine = project.load_site(project.find_site(site, config.root))
        target = 'exam' if exam else 'deliver'
        plan = scoped(resolve(config, machine, target=target), options)
        if test and plan.inputs:
            qualification.run(config, machine, plan.inputs, on_task=getattr(options, 'on_task', None))
            return preview(root, site, exam=exam, options=options)
        return plan.summary
    except (ConfigError, OSError) as e:
        code = 'EXAM_EXPOSED' if str(e).startswith('EXAM_EXPOSED:') else 'CONFIG_INVALID'
        return incomplete([issue(code, 'project', str(e))])


def _limits(values):
    seconds = values.get('seconds')
    duration = 'no time limit'
    if seconds is not None:
        for size, unit in ((3600, 'h'), (60, 'min'), (1, 's')):
            if seconds % size == 0 or size == 1:
                duration = f'{seconds / size:g} {unit}'
                break
    caps = [f'{v} {k}' for k, v in values.items() if k != 'seconds']
    return ', '.join([duration, *(caps or ['no request cap'])])


def describe(plan: dict) -> str:
    lines = [plan['warning']] if plan.get('warning') else []
    if plan.get('site'):
        lines.append('Site: ' + plan['site'])
    if 'tasks' in plan:
        lines.extend([f"Project: {plan['name']} ({plan['target']})",
                      f"Tasks: {plan['tasks']['practice']} practice, {plan['tasks']['exam']} exam",
                      f"Developer: {plan['developer']} / {plan['models']['developer']} / {plan['method']}",
                      f"Solver: {plan['solver']} / {plan['models']['solver']}"])
    if program := plan.get('program'):
        lines.extend([f"Program: {program['entry']} -> {program['artifact']}",
                      'Editable: ' + ', '.join(program['editable']),
                      'Practice: ' + ', '.join(plan['split']['practice']),
                      'Reserved exam: ' + (', '.join(plan['split']['exam']) or 'none')])
    if 'scoring' in plan:
        scoring = plan['scoring']
        if 'grader' in scoring:
            lines.append('Grader: ' + scoring['grader'])
        lines.extend([f"Scoring: {scoring['rule']}, higher is better, {scoring['aggregate']}, "
                      f"missing score = {scoring['failure_score']}",
                      f"Evaluation: {plan['evaluation_id']}", f"Plan: {plan['plan_id']}"])
        if 'check_samples' in plan:
            lines.append(f"Score field: {plan.get('program', {}).get('score_field', scoring['field'])}")
            if not plan.get('validation'):
                lines.append(f"Validation sample: {len(plan['check_samples'])} tasks (no model calls)")
                for tid, sample in plan['check_samples'].items():
                    if sample['expected']:
                        lines.append(f"Check {tid}: expected {sample['expected']}")
                if plan['not_selected']:
                    lines.append('Outside validation sample: ' + ', '.join(plan['not_selected']))
    if 'budget' in plan:
        if exp := plan.get('experiment'):
            lines.append(f"Experiment {exp['id']}: {exp['seconds']}s after approval, including all stages.")
            if plan.get('resume_until'):
                lines.append('Resume until: ' + plan['resume_until'])
        if plan.get('deadline'):
            lines.append('Project stop time (UTC, including validation and approval): ' + plan['deadline'])
            if info := plan.get('window'):
                lines.append(f"Remaining: {info['remaining_seconds']}s. Completion time unknown.")
                if not plan.get('validation') and info['validation_cases']:
                    lines.append(f"Validation: {info['validation_cases']} cases, at most "
                                 f"{info['seconds_per_case_if_only_validation']}s/case on average even if "
                                 'nothing is reserved for execution. For a quick check use plan --test-one TASK.')
        if 'scope' in plan:
            scope = plan['scope']
            lines.append(f"Sandbox: {scope['sandbox']}; tasks: {scope['tasks'] or 'all practice'}; "
                         f"repeats: {scope['repeats']}")
            lines.extend(f"Material: {row['name']} ({row['hash']})" for row in plan['materials'])
        b = plan['budget']
        if plan.get('delivery_check') == 'static':
            lines.append('Delivery: static files and hash only; no trial, no score threshold.')
        if plan.get('optimization'):
            lines.append('Optimization: default 30 min after separate approval; onboarding and validation excluded. '
                         'Preview a new plan ID; do not reuse this ID.')
        label = 'Legacy go development only' if plan.get('optimization') else 'Development only'
        lines.extend([f"{label}: {_limits(b['developer'])}; parallel runs: {b['parallel_runs']}",
                      f"Per run: {_limits(b['per_run'])}; access check: 1 run",
                      'Access check, baseline, delivery and exam are outside the development budget.'])
        for label, key in [('Baseline', 'baseline'), ('Delivery per nomination', 'delivery_per_nomination'),
                           ('Exam' if plan['target'] == 'exam' else 'Exam (not requested)', 'exam')]:
            lines.append(f"{label}: {b[key]['runs']} runs, at most {b[key]['max_runs']} with retries")
    if imported := plan.get('baseline_import'):
        lines.append(f"Reused baseline: {len(imported['runs'])} valid v0 runs; archive {imported['sha256']}")
    if sample := plan.get('sample'):
        lines.append('One practice check only; this does not authorize a run.')
        lines.append(tasks_check._line(sample, len(sample['id'])))
        lines.append(f"  expected: {sample['expected']}")
    if progress := plan.get('validation_progress'):
        lines.append(f"Validation reports: {progress['reported']}/{progress['total']} (not verified)")
        if progress['last_task']:
            lines.append(f"Last task: {progress['last_task']}; last step: {progress['last_step'] or 'starting'}")
        lines.append(f"Evidence: {progress['directory']}")
    if validation := plan.get('validation'):
        if validation.get('resumed'):
            lines.append('Resumed verified tasks: ' + ', '.join(validation['resumed']))
        lines.append(f"Validated: {len(validation['covered'])}; untested: " +
                     (', '.join(validation['untested']) or 'none'))
        for row in validation['tasks']:
            lines.append(tasks_check._line(row, len(row['id']), Path(validation['directory'])))
            if row['expected']:
                lines.append(f"  expected: {row['expected']}")
        lines.append(f"Evidence: {validation['directory']}")
    lines.extend(f"{i['code']} [{i['path']}]: {i['message']}" for i in plan['issues'])
    for tid, paths in plan.get('required_references', {}).items():
        lines.append(f"  {tid}: {', '.join(paths)}")
    lines.extend(f"Before launch: {i['message']}" for i in plan.get('launch_issues', ()))
    if plan.get('cases') and any(i['code'] == 'SPLIT_REQUIRED' for i in plan['issues']):
        lines.append('Available cases: ' + ', '.join(plan['cases']))
    if plan['ready'] and plan.get('launch_issues'):
        lines.append('Next: configure the model environment above, then repeat this plan.')
    elif plan.get('next_command'):
        lines.append('Next: ' + shlex.join(plan['next_command']))
    else:
        lines.append('Next: ' + {'request_scoring_rule': 'provide a fixed scoring rule with hb-host init --rule FILE',
                    'complete_project': 'complete project.toml, then run hb-host plan',
                    'resolve_issues': 'resolve the issues above, then run hb-host plan',
                    'confirm_plan': 'review and confirm the plan before using models',
                    'test_evaluation': 'validate scoring before using models'}.get(plan['next_action'], plan['next_action']))
    return '\n'.join(lines)
