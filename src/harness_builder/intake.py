"""Static, non-executing intake shared by init, connect and plan."""
from __future__ import annotations

from pathlib import Path
import tomllib

from . import planning, project, task_toml
from .project_paths import ConfigError, resolve


def _cases(folder: Path) -> list[str]:
    if not folder.is_dir():
        return []
    return sorted(p.name for p in folder.iterdir() if not p.is_symlink() and
                  project.IDENTIFIER.fullmatch(p.name) and (p / 'instruction.md').is_file())


def inspect(root: Path) -> dict:
    path = root / project.PROJECT_NAME
    if path.is_symlink():
        raise ConfigError('init does not follow a linked project.toml')
    if path.exists():
        _, data, _ = project._read(path)
        return {'existing': True, 'format': data.get('format', 1), 'data': data}
    tasks = 'cases' if (root / 'cases').is_dir() else 'tasks'
    return {'existing': False, 'format': 2,
            'data': empty_project(root, tasks=tasks, program=(root / 'runtime').is_dir())}


def empty_project(root, *, tasks, program):
    agent = {'runtime': 'runtime', 'command': [], 'editable': []} if program else {}
    name = root.name if project.IDENTIFIER.fullmatch(root.name) else 'experiment'
    return {'format': 2, 'name': name, 'agent': agent, 'tasks': {'path': tasks, 'practice': [], 'exam': []},
            'evaluation': {}, 'developer': {'method': 'default', 'hours': 0.75, 'requests': 200}}


def sample_issues(grading):
    checks = grading.get('checks')
    if not isinstance(checks, dict) or not checks:
        yield planning.issue('SAMPLES_REQUIRED', 'evaluation.checks',
            'Provide known reference and wrong submissions with expected reference, wrong and empty scores.', user=True)
        return
    for tid, check in checks.items():
        prefix = f'evaluation.checks.{tid}'
        for key in ('reference', 'wrong', 'score', 'wrong_score', 'empty_score'):
            kind = str if key in ('reference', 'wrong') else project.NUMBER
            if not isinstance(check, dict) or not project._is(check.get(key), kind):
                yield planning.issue('SAMPLE_FIELD_REQUIRED', f'{prefix}.{key}',
                    'Specify a private sample folder.' if kind is str else 'Confirm the expected numeric score.',
                    user=kind is not str)


def _sections(data):
    for key in ('agent', 'tasks', 'developer', 'evaluation'):
        if not isinstance(data.get(key, {}), dict):
            raise ConfigError(f'[{key}] must be a table')
    return tuple(data.get(key, {}) for key in ('agent', 'tasks', 'developer', 'evaluation'))


def assess(root: Path, data: dict, site=None) -> dict:
    agent, tasks, dev, grading = _sections(data)
    path = tasks.get('path', 'tasks')
    if not project._is(path, str):
        raise ConfigError('[tasks] path must be a folder name')
    folder = resolve(root, path)
    cases = _cases(folder)
    harbor = bool(cases) and all((folder / tid / 'task.toml').is_file() and
                                 (folder / tid / 'tests/test.sh').is_file() for tid in cases)
    issues = []
    def need(code, field, text, *, user=False):
        issues.append(planning.issue(code, field, text, user=user))

    rule = grading.get('rule')
    if rule is not None:
        if not project._is(rule, str) or not (p := resolve(root, rule)).is_file() or not p.read_bytes().strip():
            need('SCORING_RULE_REQUIRED', 'evaluation.rule', 'Specify a nonempty scoring rule file.', user=True)
    elif not harbor or 'runtime' in agent:
        need('SCORING_RULE_REQUIRED', 'evaluation.rule', 'Provide the user scoring standard with --rule FILE.', user=True)
    if issues:
        return planning.incomplete(issues, cases=cases, next_action='request_scoring_rule')
    if not cases:
        need('TASKS_REQUIRED', 'tasks.path', f'Add cases with instruction.md under {path}.')
    if not tasks.get('practice') or not tasks.get('exam'):
        need('SPLIT_REQUIRED', 'tasks', 'Confirm separate practice and exam groups before scoring.', user=True)
    if 'runtime' in agent:
        issues.extend(sample_issues(grading))
        for key, section in [('agent.command', agent), ('agent.editable', agent),
                             ('evaluation.command', grading), ('evaluation.artifact', grading)]:
            if not section.get(key.split('.')[1]):
                need('PROGRAM_INPUT_REQUIRED', key, f'Specify {key} for the file program.')
    elif not agent.get('product'):
        need('AGENT_REQUIRED', 'agent.product', 'Choose a site product or declare an agent.runtime.')
    found = project.find_site(site, root, required=False)
    if not found:
        need('SITE_REQUIRED', 'site.toml', 'Run hb-host prepare to preview machine setup, or specify --site FILE.')
    else:
        machine = project.load_site(found)
        for name in (agent.get('product'), dev.get('product')):
            if name and (not isinstance(name, str) or name not in machine.products):
                need('PRODUCT_REQUIRED', 'site.products', f'Configure the product runtime in {found}.')
            elif name and not machine.products[name].is_dir():
                need('PRODUCT_REQUIRED', f'site.products.{name}.path',
                     f'Install {name} at {machine.products[name]} or update its path in {found}.')
    for field, value in [('agent.model', agent.get('model')), ('developer.product', dev.get('product')),
                         ('developer.model', dev.get('model'))]:
        if not project._is(value, str) or project.PLACEHOLDER.search(value):
            need('SETTING_REQUIRED', field, f'Specify {field} in project.toml.')
    return planning.incomplete(issues, cases=cases, stage='intake',
                               next_action='complete_project' if issues else 'plan')


def initialize(root: Path, *, rule=None, agent=None, tasks=None, site=None, example=None,
               model=None, developer=None, developer_model=None, practice=None, exam=None,
               hours=None, requests=None, method=None, taskset=None) -> dict:
    info = inspect(root)
    data = info['data']
    if taskset:
        from .task_catalog import expand
        if any((example, rule, practice, exam)) or not tasks or not agent:
            raise ConfigError('Supply --tasks DIR and --agent PRODUCT with --taskset; keep its original rule and split.')
        expanded, _, _, status = expand(dict(taskset=taskset, path=tasks, practice='practice', exam='exam'))
        if status != 'established':
            raise ConfigError('SPLIT_PROPOSED: confirm the proposed split before onboarding.')
        practice, exam = expanded['practice'], expanded['exam']
        if not info['existing']:
            base = resolve(root, tasks)
            missing = [tid for tid in practice + exam if not (base / tid / 'task.toml').is_file()]
            if missing:
                raise ConfigError(f'TASKS_REQUIRED: {len(missing)} selected tasks missing under {base}; first: {missing[0]}')
    if example and any((rule, tasks, practice, exam)):
        raise ConfigError('The tiny example already has a fixed rule and split. Omit --example for your own tasks.')
    requested = {'agent.product': agent, 'tasks.path': tasks, 'evaluation.rule': rule,
                 'agent.model': model, 'developer.model': developer_model or model,
                 'developer.product': developer, 'developer.method': method,
                 'developer.hours': hours, 'developer.requests': requests,
                 'tasks.practice': practice, 'tasks.exam': exam, 'tasks.taskset': taskset}
    if example:
        requested.update({'tasks.path': 'tasks', 'tasks.practice': ['example-practice'],
                          'tasks.exam': ['example-exam']})
    if info['existing']:
        _sections(data)
        if not isinstance(data.get('solver', {}), dict):
            raise ConfigError('[solver] must be a table')
        diff = []
        for field, value in requested.items():
            section, key = field.split('.')
            if section == 'agent' and info['format'] == 1:
                section = 'solver'
            if value is not None and data.get(section, {}).get(key) != value:
                diff.append(field)
        return planning.incomplete([], stage='intake', format=info['format'], created=False,
                                   differences=diff, next_action='plan')
    if hours is not None and (not project._is(hours, project.NUMBER) or hours <= 0):
        raise ConfigError('Use positive finite --hours.')
    if requests is not None and requests <= 0:
        raise ConfigError('Use a positive --requests limit.')
    if agent or example:
        data['agent'] = {}
    if model or example:
        data['developer']['product'] = 'claude-code'
    if example:
        if not model:
            raise ConfigError('MODEL_REQUIRED: use hb-host init --example tiny --model NAME.')
        for name in ('tasks', 'README.md', 'state', 'scenario', 'output', '.hb'):
            if (root / name).exists() or (root / name).is_symlink():
                raise ConfigError(f'{name} already exists; use a fresh directory for the example.')
        data['agent'].update(product='dsh', hours_per_task=0.05)
        if not agent or agent == 'dsh':
            data['agent']['settings'] = {'reasoning_effort': 'high'}
        data['developer'].update(hours=5 / 60, requests=40)
        data['limits'] = {'run_budget': {'requests': 10}, 'score_seconds': 120, 'enter_seconds': 120}
    for field, value in requested.items():
        if value is not None:
            section, key = field.split('.')
            data[section][key] = value
    if data['tasks']['practice'] and data['tasks']['exam']:
        project._split(data['tasks'], '[tasks]')
    if example:
        found = project.find_site(site, root, required=False)
        if found:
            project.load_site(found)
        project.copy_tiny(root)
    result = assess(root, data, site)
    if taskset:
        result.update(taskset=taskset, split=dict(practice=practice, exam=exam))
    create = result['next_action'] != 'request_scoring_rule'
    if create:
        text = task_toml.dump_toml(data)
        with (root / project.PROJECT_NAME).open('x', encoding='utf-8') as stream:
            stream.write(text)
    return dict(result, format=2, created=create, differences=[])


def normalize(data: dict) -> dict:
    """Expand v2 defaults into the same strict schema used for v1 Harbor projects."""
    if type(data['format']) is not int or data['format'] != 2:
        raise ConfigError('Unsupported project format; expected 2')
    agent, _, _, _ = _sections(data)
    if 'runtime' in agent:
        raise ConfigError('File programs require a staged adapter; complete intake with hb-host plan')
    if 'solver' in data:
        raise ConfigError('Use [agent] instead of [solver] in format 2')
    defaults = tomllib.loads(project.PROJECT_EXAMPLE.format(name='experiment', practice='[]', exam='[]'))
    result = {k: v for k, v in data.items() if k not in ('agent', 'format')}
    result.setdefault('state', 'state')
    result.setdefault('materials', {'paths': []})
    result['solver'] = {'settings': {}, 'hours_per_task': 2, **agent}
    for key in ('limits', 'exam'):
        if not isinstance(result.get(key, {}), dict):
            raise ConfigError(f'[{key}] must be a table')
        result[key] = {**defaults[key], **result.get(key, {})}
    return result
