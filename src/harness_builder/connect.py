"""Read-only discovery and explicit onboarding for a single-output program."""
from __future__ import annotations

from collections import Counter
from hashlib import sha256
import json
import math
import os
from pathlib import Path
import shlex
import sys

from . import intake, paired, planning, project, runtime, simple, task_toml, window
from .project_paths import ConfigError

RULE_EXTENSIONS = {'.md', '.txt', '.rst', '.json', '.toml', '.yaml', '.yml'}


def _children(folder):
    if folder.is_symlink() or not folder.is_dir():
        return []
    return sorted(p for p in folder.iterdir() if not p.is_symlink() and not p.name.startswith('.'))


def discover(root, site, table=None, **options):
    if row := paired.discover(root, site, table, **options):
        return row
    if options.get('product'):
        raise ConfigError('Select paired folders with --inputs and --labels, or a table with --table and --per-case.')
    source = root / 'runtime'
    programs = _children(source)
    if not source.is_symlink():
        programs += _children(source / 'bin')
    grading = [p for p in _children(root / 'grading') if p.is_file()]
    samples = [p for folder in _children(root / 'private') for p in _children(folder) if p.is_file()]
    cases = [p.name for p in _children(root / 'cases') if project.IDENTIFIER.fullmatch(p.name)
             and not (p / 'instruction.md').is_symlink() and (p / 'instruction.md').is_file()]
    names = Counter(p.name for p in samples if runtime.FILE_NAME.fullmatch(p.name))
    found = {'programs': [str(p.relative_to(source)) for p in programs if p.is_file() and os.access(p, os.X_OK)],
             'rules': [str(p.relative_to(root)) for p in grading
                       if p.suffix.lower() in RULE_EXTENSIONS and p.read_bytes().strip()],
             'graders': [p.name for p in grading if p.suffix == '.py' or os.access(p, os.X_OK)],
             'samples': [str(p.relative_to(root)) for p in samples],
             'artifacts': sorted(name for name, count in names.items() if count >= 2),
             'editable': [p.name + ('/' if p.is_dir() else '') for p in _children(root)
                          if (p.name in ('plugins', 'prompts', 'config') and p.is_dir()) or
                          (p.stem in ('config', 'prompt', 'settings') and p.is_file())]}
    issues = []
    if not found['rules'] and any(p.suffix in ('.py', '.csv', '.jsonl') or p.name == 'rules.md' for p in _children(root)):
        issues.append(planning.issue('ADAPTER_REQUIRED', 'evaluation.rule',
                      'No matching adapter. Identify the existing scorer; for row-wise CSV/JSONL use connect --table. '
                      'Use hb-host start or guide to adapt the original commands.'))
    elif not found['rules']:
        issues.append(planning.issue('SCORING_RULE_REQUIRED', 'evaluation.rule',
                      'Provide the fixed user scoring standard in grading/ (e.g. rules.md).', user=True))
    for key, field, hint in [('programs', 'agent.command', 'Add an executable in runtime/ or runtime/bin/.'),
                             ('graders', 'evaluation.command', 'Add a Python script or executable grader in grading/.'),
                             ('artifacts', 'evaluation.checks', 'Use the same output filename in two private/<name>/ sample folders.')]:
        if not found[key]:
            issues.append(planning.issue('PROGRAM_INPUT_REQUIRED', field, hint))
    if not cases:
        issues.append(planning.issue('TASKS_REQUIRED', 'tasks.path', 'Add cases/<id>/instruction.md and input/.'))
    for tid in cases:
        folder = root / 'cases' / tid / 'input'
        if folder.is_symlink() or not folder.is_dir():
            issues.append(planning.issue('INPUT_REQUIRED', f'cases/{tid}/input', 'Add a public input directory.'))
    machine = project.find_site(site, root, required=False)
    if not machine:
        issues.append(planning.issue('SITE_REQUIRED', 'site.toml',
                      'Preview the developer runtime with hb-host prepare.'))
    data = intake.empty_project(root, tasks='cases', program=True)
    data['agent']['model'] = ''
    data['evaluation'].update(rule='', command=[], artifact='', checks={})
    data['developer'].update(product='claude-code', model='')
    if machine and project.load_site(machine).native:
        data['developer']['product'] = 'portable'
    action = 'confirm_inputs'
    if issues:
        action = 'request_scoring_rule' if issues[0]['code'] == 'SCORING_RULE_REQUIRED' else 'complete_inputs'
    return planning.incomplete(issues, stage='connect', created=False, cases=cases, candidates=found,
        draft=data, site=str(machine) if machine else None, next_action=action,
        sample_fields={'reference': '', 'wrong': '', 'score': None, 'wrong_score': None, 'empty_score': None},
        requires_confirmation=['evaluation', 'agent.command', 'agent.editable', 'tasks', 'agent.model', 'developer'])


def describe(row, *, prompts=False):
    lines = []
    if row.get('handoff'):
        return 'Operator handoff: ' + row['handoff'] + '\nShare only this folder. Review the returned draft before --check.'
    if 'contract' in row:
        lines.append(paired.describe(row))
    elif 'candidates' in row:
        lines.append('File program discovery (read only). Candidates, not approvals:')
        for key, values in dict(row['candidates'], cases=row['cases']).items():
            lines.append(f'  {key}: ' + (shlex.join(values) or 'none found'))
        lines.append('Confirm the rule, commands, editable paths, split, sample scores, models and budget.')
    elif row['created']:
        lines.append('Created project.toml. No task or model has run.')
    elif row['next_action'] == 'plan':
        lines.append('Kept existing project.toml.')
    else:
        lines.append('No project created.')
    if prompts:
        return '\n'.join(lines)
    if row.get('candidates') and row['issues']:
        lines.extend(f"{i['code']} [{i['path']}]: {i['message']}" for i in row['issues'])
        lines.append('Next: resolve the missing inputs above, then repeat connect.')
    else:
        lines.append(planning.describe(row))
    return '\n'.join(lines)


def _ask(row):
    def ask(label, choices=(), *, parse=str, optional=False):
        default = choices[0] if len(choices) == 1 else ''
        while True:
            value = input(label + (f' [{default}]' if default else '') + ': ').strip() or default
            try:
                answer = parse(value)
                if optional or answer:
                    return answer
            except (ValueError, ConfigError) as e:
                print(e)
                continue
            print('Required. Press Ctrl-C to cancel.')

    def command(text):
        args = shlex.split(text)
        if not any('{harness}' in a for a in args[1:]):
            raise ValueError('Specify the configuration directory using {harness}.')
        simple._path(Path.cwd() / 'runtime', args[0], directory=False)
        return args

    def ids(text, allowed=None):
        values = text.split()
        choices = row['cases'] if allowed is None else allowed
        if set(values) - set(choices) or len(set(values)) != len(values):
            raise ValueError('Use distinct IDs from: ' + ', '.join(choices))
        if allowed is None and len(values) == len(choices) > 1 and not tasks['practice']:
            raise ValueError('Reserve an independent case for exam, or select just one public case for try.')
        return values

    def scores(text):
        values = list(map(float, text.split()))
        if len(values) != 3 or not all(map(math.isfinite, values)) or values[0] <= max(values[1:]):
            raise ValueError('Enter three finite scores. Reference must beat both wrong and empty.')
        return values

    def sample(text):
        folder = simple._path(Path.cwd(), text)
        if not folder.is_relative_to(Path.cwd() / 'private'):
            raise ValueError('Use a submission folder inside private/.')
        simple._path(folder, grading['artifact'], directory=False)
        return text

    def artifact(text):
        if text not in found['artifacts']:
            raise ValueError('Use a single output filename present in both reference and wrong samples.')
        return text

    print(describe(row, prompts=True))
    data, found = row['draft'], row['candidates']
    agent, tasks, dev, grading = intake._sections(data)
    grading['rule'] = ask('Fixed scoring rule', found['rules'])
    graders = [shlex.join(['python3', p] if p.endswith('.py') else ['./' + p]) for p in found['graders']]
    grading['command'] = ask('Grader command in grading/', graders, parse=shlex.split)
    grading['artifact'] = ask('Output filename', found['artifacts'], parse=artifact)
    agent['command'] = ask('Command in runtime/ (include {harness} for the config directory)', parse=command)
    agent['editable'] = ask('Editable paths only (space separated; end directories with /)', parse=shlex.split)
    tasks['practice'] = ask('Public practice IDs (space separated)', parse=ids)
    while True:
        tasks['exam'] = ask('Reserved exam IDs (blank for one public trial only)', parse=ids,
                            optional=len(tasks['practice']) == 1)
        if not set(tasks['exam']).intersection(tasks['practice']):
            break
        print('Keep practice and exam cases separate.')
    selected = tasks['practice'] + tasks['exam']
    for tid in ask('Case IDs with known validation samples', parse=lambda text: ids(text, selected)):
        ref = ask(f'{tid} reference folder (include private/)', parse=sample)
        while True:
            wrong = ask(f'{tid} wrong folder (include private/)', parse=sample)
            if Path(ref) != Path(wrong):
                break
            print('Use a different submission for the wrong sample.')
        good_score, bad_score, empty = ask(f'{tid} expected scores: reference wrong empty', parse=scores)
        grading['checks'][tid] = dict(reference=ref, wrong=wrong, score=good_score, wrong_score=bad_score,
                                     empty_score=empty)
    agent['model'] = ask('Solver model')
    dev['product'] = ask('Developer product', [dev['product']])
    dev['model'] = ask('Developer model', [agent['model']])
    dev['hours'] = ask('Development hours', [str(dev['hours'])], parse=float)
    dev['requests'] = ask('Development requests', [str(dev['requests'])], parse=int)
    return data


def _unique(pairs):
    obj = dict(pairs)
    if len(obj) != len(pairs):
        raise ConfigError('Duplicate draft field; send each field only once.')
    return obj


def _validate(root, site, data):
    if isinstance(data, dict) and data.get('mode') == 'paired':
        text = task_toml.dump_toml(data)
        _, tasks, _, _ = intake._sections(data)
        ids = tasks.get('practice')
        trial_id = ids[0] if (tasks.get('exam') == [] and isinstance(ids, list) and len(ids) == 1
                              and project._is(ids[0], str)) else None
        plan, _ = simple.program_plan(root, site, data, sha256(text.encode()).hexdigest(),
                                      target='try' if trial_id else 'deliver', trial_id=trial_id)
        return text if plan.inputs else None, plan.summary, trial_id
    project._table(data, 'draft', {'format': int, 'name': str, 'agent': dict, 'developer': dict,
                                  'tasks': dict, 'evaluation': dict}, {'deadline': int, 'limits': dict})
    agent, tasks, _, grading = intake._sections(data)
    if data['format'] != 2 or 'runtime' not in agent:
        raise ConfigError('Send the completed format 2 file program draft, not the discovery response.')
    if not any('{harness}' in a for a in simple._command(agent)[1:]):
        raise ConfigError('Include {harness} in agent.command where the program reads its configuration.')
    if not grading.get('rule'):
        raise ConfigError('SCORING_RULE_REQUIRED: confirm the user scoring rule in grading/.')
    if issues := list(intake.sample_issues(grading)):
        return None, planning.incomplete(issues, stage='connect'), None
    for tid, check in grading['checks'].items():
        if Path(check['reference']) == Path(check['wrong']):
            raise ConfigError(f'{tid}: supply different reference and wrong submissions.')
        if check['score'] <= max(check['wrong_score'], check['empty_score']):
            problem = planning.issue('SAMPLE_SCORES_INVALID', f'evaluation.checks.{tid}',
                                     'Reference must beat both wrong and empty. Confirm the scoring rule.', user=True)
            return None, planning.incomplete([problem], stage='connect'), None
    trial_id = None
    if tasks.get('exam') == []:
        ids = tasks.get('practice')
        if not isinstance(ids, list) or len(ids) != 1 or not project._is(ids[0], str):
            raise ConfigError('Reserve independent exam cases or select just one public practice case for try.')
        trial_id = ids[0]
        if set(tasks.get('groups', {})) - {trial_id}:
            raise ConfigError('Only the selected trial case can have a group.')
        if not isinstance(grading.get('checks'), dict) or set(grading['checks']) != {trial_id}:
            raise ConfigError('Provide checks for the single public trial case only.')
    text = task_toml.dump_toml(data)
    plan, _ = simple.program_plan(root, site, data, sha256(text.encode()).hexdigest(),
                                  target='try' if trial_id else 'deliver', trial_id=trial_id)
    if not plan.inputs:
        return None, plan.summary, trial_id
    return text, plan.summary, trial_id


def _handoff(root, row, destination, include):
    from . import discovery
    from .project_paths import disjoint
    if 'contract' not in row:
        raise ConfigError('Handoff needs paired inputs or a mapped table.')
    tasks = row['draft']['tasks']
    if not tasks.get('path') or not (tasks.get('labels') or tasks.get('table')):
        raise ConfigError('Identify the input and label roots before sharing any files.')
    dest = Path(os.path.abspath(Path(destination).expanduser()))
    disjoint(root, dest.resolve(), 'operator handoff')
    if dest.exists() or dest.is_symlink() or not dest.parent.is_dir() or dest.parent.resolve() != dest.parent:
        raise ConfigError('Handoff requires a new directory under a real, existing parent.')
    inventory = discovery.inspect(root)
    protected = [tasks['path'], tasks.get('labels'), tasks.get('table', {}).get('reserved')]
    approved = {}
    for name in include:
        path = discovery.allowed_file(root, name, inventory)
        for private in filter(None, protected):
            disjoint(path, root / private, 'private data and handoff')
        if row['site']:
            disjoint(path, Path(row['site']), 'site and handoff')
        approved[name] = path
    # No task files, environment, site, absolute paths, logs, scores or examples by default.
    context = {k: row[k] for k in ('contract', 'candidates', 'available_agents', 'unselected')}
    context.update(included=list(approved), instructions='Return draft.json for human review. Do not run files. '
                   'Use only the supplied scoring rule. Ask for missing decisions. No run is authorized.')
    dest.mkdir(mode=0o700)
    for name, obj in [('draft.json', row['draft']), ('context.json', context)]:
        (dest / name).write_text(json.dumps(obj, ensure_ascii=False, indent=2) + '\n', encoding='utf-8')
    for name, path in approved.items():
        target = dest / 'public' / name
        target.parent.mkdir(parents=True, exist_ok=True)
        target.write_bytes(path.read_bytes())
    return planning.incomplete([], stage='connect', created=False, handoff=str(dest), included=list(approved),
                               next_action='review_returned_draft')


def run(ns):
    root = Path.cwd()
    if ns.include and not ns.handoff:
        raise ConfigError('Use --include only for an explicit --handoff.')
    if ns.handoff and window.intake_deadline():
        raise ConfigError('Only the original operator may export a handoff.')
    if ns.check and not ns.json:
        raise ConfigError('Use hb-host --json connect --check with a draft on stdin.')
    if (ns.table or ns.agent or ns.inputs or ns.labels) and ns.json and (ns.apply or ns.check):
        raise ConfigError('The JSON draft already includes the mapping and program. Omit discovery options here.')
    if bool(ns.inputs) != bool(ns.labels) or (ns.inputs and ns.table):
        raise ConfigError('Use --inputs and --labels together, without --table.')
    if not ns.table and (ns.reserved_table or ns.per_case):
        raise ConfigError('Supply --table for a row-wise mapping.')
    if ns.time_limit is not None and not ns.apply:
        raise ConfigError('Use --time-limit when creating a project with connect --apply.')
    deadline = window.earliest(window.start(ns.time_limit) if ns.time_limit is not None else None,
                               window.intake_deadline())
    path = root / project.PROJECT_NAME
    prefix = ['hb-host', *(['--site', ns.site] if ns.site else [])]
    if (path.exists() and not ns.check) or path.is_symlink():
        if ns.apply or ns.handoff or path.is_symlink():
            raise ConfigError('PROJECT_EXISTS: connect never overwrites project.toml. Review it with plan.')
        return planning.incomplete([], stage='connect', created=False, next_action='plan',
                                   next_command=[*prefix, 'plan'])
    if not (ns.apply or ns.check) or not ns.json:
        from . import input_table
        mapping = (ns.inputs, ns.labels, ns.practice_value, ns.exam_value) if ns.inputs else None
        row = discover(root, ns.site, input_table.discover(root, ns) if ns.table else None,
                       product=ns.agent, mapping=mapping)
        if 'contract' in row and not row['draft']['agent']['runtime'] and row['available_agents']:
            args = ns._argv[ns._argv.index('connect') + 1:]
            if not ns.apply and not ns.handoff:
                row['agent_options'] = [[*prefix, 'connect', *args, '--agent', p] for p in row['available_agents']]
        if ns.handoff:
            return _handoff(root, row, ns.handoff, ns.include)
        selectable = ('contract' in row and ns.apply and not ns.json and sys.stdin.isatty()
                      and row['draft']['tasks']['path'] and row['draft']['tasks'].get('labels', True)
                      and (row['candidates']['programs'] or ns.agent) and row['candidates']['editable']
                      and all(i['code'] in ('PROGRAM_INPUT_REQUIRED', 'SCORER_UNRESOLVED') for i in row['issues']))
        if row['issues'] and not selectable:
            return row
        if not ns.apply:
            return dict(row, next_command=[*prefix, 'connect', '--apply',
                         *(ns._argv[ns._argv.index('connect')+1:] if not ns.json else [])])
    try:
        if ns.json:
            if sys.stdin.isatty():
                raise ConfigError('Pass the confirmed draft as a JSON object on stdin.')
            data = json.load(sys.stdin, object_pairs_hook=_unique)
            if isinstance(data, dict) and 'deadline' in data:
                raise ConfigError('Do not set deadline in the draft. Use --time-limit on connect --apply.')
        else:
            if not sys.stdin.isatty():
                raise ConfigError('Use --json connect --apply with a completed draft on stdin.')
            data = paired.ask(row) if 'contract' in row else _ask(row)
        if deadline and isinstance(data, dict):
            data['deadline'] = deadline
        text, summary, trial_id = _validate(root, ns.site, data)
        if not text:
            return dict(summary, created=False)
        if ns.check:
            return planning.incomplete([], stage='connect', created=False, next_action='confirm_inputs',
                program=summary['program'], budget=summary['budget'], split=summary['split'],
                scoring=summary['scoring'], next_command=[*prefix, 'plan'] if path.exists() else [*prefix, 'connect', '--apply'])
        if not ns.json:
            print(text)
            if deadline:
                print('Stop time (UTC): ' + window.check(deadline))
            if input('Create project.toml only? [y/N] ').strip().lower() not in ('yes', 'y'):
                return planning.incomplete([], stage='connect', created=False, next_action='cancelled')
    except (EOFError, KeyboardInterrupt):
        raise ConfigError('Cancelled. No project created.') from None
    except (TypeError, ValueError, OverflowError) as e:
        raise ConfigError(f'Invalid draft: {e}') from None
    with path.open('x', encoding='utf-8') as stream:
        stream.write(text)
    return planning.incomplete([], stage='connect', created=True, site=summary['site'],
        next_action='confirm_trial' if trial_id else 'test_evaluation',
        next_command=[*prefix, 'try', trial_id] if trial_id else [*prefix, 'plan', '--test'])
