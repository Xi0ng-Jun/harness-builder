"""Connect a Python CLI and fixed scorer to two already split trees of files."""
from __future__ import annotations

import ast
from hashlib import sha256
import json
from pathlib import Path

from . import discovery, input_table, planning, project, runtime
from .harness_repo import _file_hash
from .project_paths import ConfigError

DEFAULT_ARGS = ['{prompt}', '{input}', '{output}']
GRADE_ARGS = ['{label}', '{submission}']


def _files(folder):
    if not folder.is_dir() or folder.is_symlink():
        return []
    return sorted(p for p in folder.iterdir() if not p.is_symlink() and not p.name.startswith('.'))


def _only(values):
    return values[0] if len(values) == 1 else ''


def _environment(script):
    # Read literal variable names, never import the program or inspect environment values.
    try:
        tree = ast.parse(script.read_bytes())
    except (SyntaxError, ValueError):
        return {}
    names = set()
    for node in ast.walk(tree):
        if isinstance(node, ast.Subscript) and ast.unparse(node.value) == 'os.environ':
            key = node.slice
        elif (isinstance(node, ast.Call) and node.args and
              ast.unparse(node.func) in ('os.getenv', 'os.environ.get')):
            key = node.args[0]
        else:
            continue
        if isinstance(key, ast.Constant) and isinstance(key.value, str) and project.ENV_VAR.fullmatch(key.value):
            names.add(key.value)
    mapping = {}
    for field, endings in [('url', ('_BASE_URL', '_MODEL_URL')), ('key', ('_KEY', '_TOKEN')),
                           ('model', ('_MODEL', '_MODEL_NAME'))]:
        if name := _only([n for n in names if n.endswith(endings)]):
            mapping[field] = name
    return mapping


def interface(script):
    if script.suffix != '.py':
        raise ConfigError('Only approved Python entry points can be inspected.')
    try:
        tree = ast.parse(script.read_bytes())
    except (SyntaxError, ValueError):
        raise ConfigError('Cannot parse the selected Python entry point.') from None
    # Only argument names and model variable names, never defaults, help strings or source.
    flags = []
    for call in ast.walk(tree):
        if isinstance(call, ast.Call) and isinstance(call.func, ast.Attribute) and call.func.attr == 'add_argument':
            flags.extend(a.value for a in call.args if isinstance(a, ast.Constant) and isinstance(a.value, str)
                         and a.value.lstrip('-').replace('-', '_').isidentifier())
    return dict(arguments=flags, env=_environment(script))


def discover(root, site, table=None, *, product=None, mapping=None):
    files = _files(root)
    if not table and not mapping and (root / 'runtime').is_dir():
        return None
    info = discovery.inspect(root)
    pairs = [(root / r['path'], r['practice'], r['exam']) for r in info['trees']]
    if not pairs:
        pairs = [(p, side, '') for p in files if p.is_dir() for side in ('dev', 'train', 'practice')
                 if len(_files(p / side)) == 1 and len(_files(p)) == 1]
    if not table and not pairs and not mapping:
        return None
    scripts = [p for p in info['scripts'] if p.endswith('.py') and Path(p).name != '__init__.py']
    editable = [p.name for p in files if p.stem in ('prompt', 'system_prompt', 'config') and p.is_file()]
    editable += [p for p in info['documents'] if '/' in p and Path(p).stem in ('prompt', 'system_prompt', 'config')]
    labels = [str(p.relative_to(root)) for p, _, _ in pairs if p.name.lower() in discovery.LABELS]
    sources = [(p, a, b) for p, a, b in pairs if p.name.lower() not in discovery.LABELS]
    if mapping:
        from .simple import _path
        source, target, practice, exam = mapping
        for folder in (source, target):
            base = _path(root, folder)
            for name in (practice, exam):
                if Path(name).name != name or name in ('.', '..') or practice == exam:
                    raise ConfigError('Use distinct, single-directory split names.')
                _path(base, name)
        labels, sources = [target], [(root / source, practice, exam)]
        scripts = [s for s in scripts if not any(Path(s).is_relative_to(t) for t in (source, target))]
        editable = [s for s in editable if not any(Path(s).is_relative_to(t) for t in (source, target))]
    graders = [p for p in scripts if Path(p).stem in ('score', 'grade', 'evaluate', 'grader')]
    graders.extend(p.name for p in files if p.name.endswith('.score.json') and p.is_file()
                   and p.stat().st_nlink == 1)
    programs = [p for p in scripts if p not in graders]
    program, grader, label, prompt = map(_only, (programs, graders, labels, editable))
    weighted = grader.endswith('.score.json')
    inputs, practice, exam = _only(sources) or (None, '', '')
    notes = [p.name for p in files if p.name in ('notes', 'materials') and p.is_dir()]
    env = _environment(root / program) if program and not product else {}
    machine = project.find_site(site, root, required=False)
    station = project.load_site(machine) if machine else None
    available = [name for name in ('portable',) if station and name in station.products and
                 station.descriptions[name] == runtime.built_in(name) and
                 not runtime.problem(station.products[name], station.descriptions[name])]
    if product:
        program = '@' + product
        if not editable:
            prompt = '@task'
    issues = []
    if not grader and (graders or scripts or any(Path(p).stem in ('rubric', 'rules', 'scoring') for p in info['documents'])):
        issues.append(planning.issue('SCORER_UNRESOLVED', 'evaluation.rule',
                                    'Select the fixed scorer or implement the supplied rule. Ask if the rule is missing.'))
    elif not grader or not (root / grader).read_bytes().strip():
        issues.append(planning.issue('SCORING_RULE_REQUIRED', 'evaluation.rule',
                                    'Identify the fixed scorer. Do not invent a scoring rule.', user=True))
    if not program or not prompt or not (table or label and inputs):
        issues.append(planning.issue('PROGRAM_INPUT_REQUIRED', 'draft',
                                    'Confirm program, prompt and input/label trees. Without a program use connect --agent portable.'))
    if product and product not in available:
        issues.append(planning.issue('PRODUCT_REQUIRED', 'agent.runtime', f'Register the built-in {product} runtime in the site.'))
    if not machine:
        issues.append(planning.issue('SITE_REQUIRED', 'site.toml', 'Run hb-host prepare --local --apply.'))
    split = {'path': str(inputs.relative_to(root)) if inputs else '', 'labels': label, 'practice_dir': practice, 'exam_dir': exam}
    for side in ('practice', 'exam'):
        folder = split[side + '_dir']
        split[side] = [input_table.case_id(p.stem) for p in _files(inputs / folder) if p.is_file()] if inputs and folder else []
    unused = [str(p.relative_to(root)) for tree in (inputs, root / label if label else None) if tree
              for p in _files(tree) if p.is_dir() and p.name not in (practice, exam)]
    wrong = _only([p.name for p in files if p.is_file() and p.stem == 'wrong'] +
                  ['wrong/' for p in files if p.is_dir() and p.name == 'wrong'])
    if table:
        split, unused = table, []
    draft = {'format': 2, 'name': root.name if project.IDENTIFIER.fullmatch(root.name) else 'experiment',
             'mode': 'paired', 'tasks': split, 'materials': {'paths': notes},
             'agent': {'runtime': program, 'model': '', 'editable': [prompt] if prompt else [], 'env': env},
             'evaluation': {'rule': grader, 'artifact': 'result.json', 'wrong': wrong, 'scores': []},
             'developer': {'product': 'claude-code', 'model': '', 'hours': 0.5, 'requests': 40}}
    if station and station.native:
        draft['developer']['product'] = 'portable'
    if station and station.default_model:
        draft['agent']['model'] = draft['developer']['model'] = station.default_model
    return planning.incomplete(issues, stage='connect', created=False, draft=draft,
        candidates={'programs': programs, 'graders': graders, 'editable': editable, 'labels': labels,
                    'inputs': [str(p.relative_to(root)) for p, _, _ in sources], 'materials': notes},
        available_agents=available, discovery_truncated=info['truncated'],
        site=str(machine) if machine else None, cases=split['practice'] + split['exam'],
        unselected=unused,
        next_action='request_scoring_rule' if any(i['code'] == 'SCORING_RULE_REQUIRED' for i in issues)
                    else 'complete_inputs' if issues else 'confirm_inputs',
        contract={'program': product or 'python3 PROGRAM PROMPT INPUT OUTPUT',
                  'grader': 'weighted-strings-v1' if weighted else 'python3 SCORER LABEL OUTPUT -> {"score": number}',
                  'reference': 'label file itself', 'wrong': 'required: valid format but incorrect content',
                  'agent_args': [] if product else DEFAULT_ARGS, 'grader_args': [] if weighted else GRADE_ARGS,
                  'scores': ['reference', 'wrong', 'empty'], 'model_env': 'url, key, model: names only'})


def describe(row):
    data = row['draft']
    agent, tasks, grading = data['agent'], data['tasks'], data['evaluation']
    entry = agent['runtime']
    lines = ['Paired cases (read only). Confirm these commands and groups:',
             f"  Agent: {entry[1:]} with input.txt -> {grading['artifact']}" if entry.startswith('@') else
             f"  python3 {entry} {' '.join(agent['editable'])} INPUT {grading['artifact']}",
             (f"  weighted-strings-v1: {grading['rule']}" if grading['rule'].endswith('.score.json') else
              f"  python3 {grading['rule']} LABEL {grading['artifact']} -> JSON score"),
             f"  Inputs: {tasks['path']}; label = reference; mapping: {tasks.get('table', tasks.get('labels'))}",
             f"  Practice ({len(tasks['practice'])}): " + ' '.join(tasks['practice']),
             f"  Reserved ({len(tasks['exam'])}): " + ' '.join(tasks['exam']),
             '  Editable: ' + ', '.join(agent['editable']), '  Materials: ' + ', '.join(data['materials']['paths']),
             f"  Model variable names: {agent['env'] or 'HB_MODEL_URL, HB_MODEL_KEY, HB_MODEL'}",
             '  No timer yet. optimize defaults to 30 min after approval, 40 development requests.']
    if row['unselected']:
        lines.append('Not selected: ' + ', '.join(row['unselected']))
    return '\n'.join(lines)


def ask(row):
    data = row['draft']
    agent, grade = data['agent'], data['evaluation']
    candidates = row['candidates']

    def choose(label, values):
        choice = input(label + ' (' + ', '.join(values) + '): ').strip()
        if choice not in values:
            raise ConfigError('Select one of the listed files or use hb-host start to adapt another layout.')
        return choice

    if not agent['runtime']:
        agent['runtime'] = choose('Program', candidates['programs'])
        agent['env'] = _environment(Path(agent['runtime']))
    if not grade['rule']:
        grade['rule'] = choose('Scorer', [p for p in candidates['graders'] + candidates['programs']
                                         if p != agent['runtime']])
    if not agent['editable']:
        agent['editable'] = [choose('Editable path', candidates['editable'])]
    print(describe(row))
    default = project.load_site(row['site']).default_model if row.get('site') else None
    prompt = f'Model for both roles [{default}]: ' if default else 'Model for both roles: '
    model = ''
    while not model:
        model = input(prompt).strip() or default
    data['agent']['model'] = data['developer']['model'] = model
    grade['wrong'] = input(f"Wrong submission (file or directory by ID) [{grade['wrong']}]: ").strip() or grade['wrong']
    while True:
        try:
            scores = list(map(float, input('Expected scores: reference wrong empty: ').split()))
            if _valid_scores(scores):
                data['evaluation']['scores'] = scores
                break
        except ValueError:
            pass
        print('Enter three finite scores. Reference must beat both wrong and empty.')
    return data


def _valid_scores(scores):
    return (len(scores) == 3 and all(project._is(v, project.NUMBER) for v in scores)
            and scores[0] > max(scores[1:]))


def _index(folder):
    files = list(folder.iterdir())
    rows = {input_table.case_id(p.stem): p for p in files if p.is_file() and not p.is_symlink()}
    if len(rows) != len(files):
        raise ConfigError(f'{folder}: use one regular file per distinct case ID, no subdirectories')
    return rows


def _wrong(reference, wrong):
    def shape(val):
        if isinstance(val, dict):
            return {k: shape(v) for k, v in val.items()}
        return 'number' if type(val) in (float, int) else type(val)

    a = (reference.read_bytes() if isinstance(reference, Path) else reference.encode()).strip()
    b = wrong.read_bytes().strip()
    invalid = not b or a == b
    try:
        expected = json.loads(a)
    except (ValueError, UnicodeError):
        invalid |= b in (b'{}', b'[]', b'null')
    else:
        try:
            actual = json.loads(b)
            invalid |= shape(expected) != shape(actual) or actual == expected
        except (ValueError, UnicodeError):
            invalid = True
    if invalid:
        raise ConfigError('WRONG_SAMPLE_REQUIRED: provide a different, valid-format wrong submission for this scorer.')


def _args(section, defaults, fields):
    args = project._strings(section.pop('args', defaults), 'args')
    if not all(f in args for f in fields) or any('\0' in a or ('{' in a and a not in fields) for a in args):
        raise ConfigError('ARGUMENTS_REQUIRED: include these placeholder arguments: ' + ', '.join(fields))
    return args


def _check_program(program, dependencies, root, args):
    try:
        tree = ast.parse(program.read_bytes())
    except (SyntaxError, ValueError):
        raise ConfigError('Invalid Python program; check the entry point.') from None
    names = [alias.name for n in ast.walk(tree) if isinstance(n, ast.Import) for alias in n.names]
    names += [n.module for n in ast.walk(tree) if isinstance(n, ast.ImportFrom) and n.module]
    for name in names:
        part = name.split('.')[0]
        for local in [program.parent / (part + '.py'), program.parent / part]:
            if local.exists() and not any(p == local or local in p.parents for p in dependencies):
                raise ConfigError(f'DEPENDENCY_REQUIRED: declare {local.relative_to(root)} in agent.files or use runtime/.')
    for node in ast.walk(tree):
        if (not isinstance(node, ast.Call) or not isinstance(node.func, ast.Attribute)
                or node.func.attr != 'add_argument' or not any(k.arg == 'required' and
                isinstance(k.value, ast.Constant) and k.value.value is True for k in node.keywords)):
            continue
        flags = [arg.value for arg in node.args if isinstance(arg, ast.Constant)
                 and isinstance(arg.value, str) and arg.value.startswith('-')]
        if flags and not any(arg.split('=', 1)[0] in flags for arg in args):
            raise ConfigError('ARGUMENTS_REQUIRED: set agent.args for ' + ' or '.join(flags))


def prepare(root, data, layout, path, trial_id=None):
    """Resolve the live sources on every preview. Only generated adapters go into the layout."""
    project._table(data, 'paired', dict(format=int, name=str, mode=str, tasks=dict, agent=dict,
                                        evaluation=dict, developer=dict), {'materials': dict, 'limits': dict})
    tasks, agent, grade = data['tasks'], data['agent'], data['evaluation']
    table = tasks.get('table')
    mapping = {'table': dict} if table is not None else dict(labels=str, practice_dir=str, exam_dir=str)
    project._table(tasks, 'tasks', dict(path=str, practice=list, exam=list, **mapping),
                   {'groups': dict}, allow_empty=('exam_dir',))
    project._table(agent, 'agent', dict(runtime=str, model=str, editable=list, env=dict),
                   dict(args=list, files=list, hours_per_task=project.NUMBER))
    project._table(grade, 'evaluation', dict(rule=str, artifact=str, wrong=str, scores=list),
                   dict(args=list, field=str), allow_empty=('wrong',))
    if data['format'] != 2 or not agent['editable'] or not runtime.FILE_NAME.fullmatch(grade['artifact']):
        raise ConfigError('Use format 2, editable paths and a single output filename.')
    project._strings(agent['editable'], 'agent.editable')
    tokens = agent.get('args', [])
    folder = '{harness}' in tokens
    if not folder and (len(agent['editable']) != 1 or agent['editable'][0].endswith('/')):
        raise ConfigError('Use {harness} in agent.args for multiple editable paths or directories.')
    args = _args(agent, DEFAULT_ARGS, ['{harness}' if folder else '{prompt}',
                                      '{stdin}' if '{stdin}' in tokens else '{input}',
                                      '{stdout}' if '{stdout}' in tokens else '{output}'])
    weighted = grade['rule'].endswith('.score.json')
    if weighted:
        if grade.pop('args', []) or 'field' in grade:
            raise ConfigError('Weighted rules accept no scorer arguments or field override.')
    else:
        grade_args = _args(grade, GRADE_ARGS, GRADE_ARGS)
    scores = grade['scores']
    if not _valid_scores(scores):
        raise ConfigError('SAMPLE_SCORES_INVALID: require higher-is-better reference, wrong and empty scores. Do not change the metric.')
    env = project._table(agent['env'], 'agent.env', {}, dict(url=str, key=str, model=str))
    if len(set(env.values())) != len(env) or not all(project.ENV_VAR.fullmatch(n) and
            n.endswith(('_URL', '_KEY', '_TOKEN', '_MODEL', '_MODEL_NAME')) for n in env.values()):
        raise ConfigError('Use distinct model variable names, never values.')
    product = agent['runtime'] == '@portable'
    dependencies = []
    if product:
        if tokens or env or agent.pop('files', []):
            raise ConfigError('An installed product accepts one editable prompt, not Python arguments, files or env.')
    else:
        program = path(root, agent['runtime'], directory=False)
        if program.suffix != '.py' or not program.read_bytes().strip():
            raise ConfigError('Provide the original Python program.')
        if not env:
            env = _environment(program)
        dependencies = [path(root, name, directory=name.endswith('/'))
                        for name in project._strings(agent.pop('files', []), 'agent.files')]
        _check_program(program, dependencies, root, args)
        for dep in dependencies:
            if not dep.is_relative_to(program.parent) or dep.relative_to(program.parent).parts[0] in ('program.py', 'run'):
                raise ConfigError('agent.files must be beside the program and not replace the fixed entry.')
            layout.copy(dep, Path('runtime') / dep.relative_to(program.parent))
    scorer = path(root, grade['rule'], directory=False)
    if weighted:
        from .simple_grader import weights_from
        try:
            weights_from(scorer)
        except ValueError as error:
            raise ConfigError(f'Invalid weighted scoring rule: {error}') from None
    elif scorer.suffix != '.py' or not scorer.read_bytes().strip():
        raise ConfigError('Provide a nonempty fixed Python scorer.')
    if table is not None:
        actual, records, sources = input_table.read(root, tasks['path'], table)
        if any(actual[k] != tasks[k] for k in actual):
            raise ConfigError('SPLIT_REQUIRED: table case IDs or assignments changed; review the mapping.')
        dependencies.extend(sources[1:])
        labels = None
    else:
        inputs, labels = path(root, tasks['path']), path(root, tasks['labels'])
        if inputs.name.casefold() in discovery.ANSWERS or tasks['practice_dir'].casefold() in discovery.RESERVED:
            raise ConfigError('SPLIT_REQUIRED: keep labels and reserved inputs out of practice.')
    if not grade['wrong']:
        raise ConfigError('WRONG_SAMPLE_REQUIRED: supply a valid-format but incorrect submission file.')
    wrong = path(root, grade['wrong'], directory=grade['wrong'].endswith('/'))
    by_id = _index(wrong) if wrong.is_dir() else None
    rows = {}
    if trial_id and tasks['practice'] == [trial_id] and not tasks['exam'] and project.IDENTIFIER.fullmatch(trial_id):
        split = {'practice': [trial_id]}
    else:
        split, _ = project._split(tasks, 'tasks')
    if trial_id and trial_id not in split['practice']:
        raise ConfigError('Choose a public practice case, never a reserved case.')
    seen = set()
    for side, ids in split.items():
        if table is None:
            name = tasks[side + '_dir']
            if Path(name).name != name or name in ('', '.', '..'):
                raise ConfigError('Use distinct subdirectory names for practice and exam.')
            public, private = _index(path(inputs, name)), _index(path(labels, name))
            if set(public) != set(ids) or set(private) != set(ids):
                mismatch = (set(public) ^ set(ids)) | (set(private) ^ set(ids))
                raise ConfigError(f'{name}: input/label ID mismatch: {sorted(mismatch)}')
        for tid in ids:
            item, truth = records[tid] if table is not None else (public[tid], private[tid])
            digest = _file_hash(item) if isinstance(item, Path) else sha256(item.encode()).hexdigest()
            if digest in seen:
                raise ConfigError('Duplicate input in paired data; resolve related cases before connecting.')
            seen.add(digest)
            if trial_id and tid != trial_id:
                continue
            incorrect = by_id.get(tid) if by_id is not None else wrong
            if incorrect is None:
                raise ConfigError(f'WRONG_SAMPLE_REQUIRED: supply a wrong submission for {tid}.')
            _wrong(truth, incorrect)
            rows[tid] = (item, truth, incorrect)
    if grade['artifact'] == 'input.txt':
        raise ConfigError('The output cannot replace input.txt')
    if not product:
        _python_adapter(layout, program, env, grade, args)
    grade['command'] = ['@weighted-strings-v1'] if weighted else ['python3', 'score.py', *grade_args]
    grade['checks'] = {tid: dict(score=scores[0], wrong_score=scores[1], empty_score=scores[2]) for tid in rows}
    agent['command'] = ['run', '{harness}' if folder else '{harness}/' + agent['editable'][0]]
    del agent['env'], grade['scores'], grade['wrong'], data['mode']
    for key in mapping:
        del tasks[key]
    return rows, labels, wrong, dependencies


def _python_adapter(layout, program, env, grade, args):
    aliases = {v: {'url': 'HB_MODEL_URL', 'key': 'HB_MODEL_KEY', 'model': 'HB_MODEL'}[k] for k, v in env.items()}
    layout.write(Path('runtime/run'), f'''#!/usr/bin/env python3
import os, pathlib, sys
script = pathlib.Path(__file__).with_name('program.py')
if sys.argv[1:] == ['--version']:
    compile(script.read_bytes(), str(script), 'exec')
    print('paired-python 1')
    sys.exit(0)
os.environ.update({{key: os.environ[src] for key, src in {aliases!r}.items()}})
values = {{'{{prompt}}': sys.argv[1], '{{harness}}': sys.argv[1], '{{input}}': 'input.txt', '{{output}}': {grade['artifact']!r}}}
args = {args!r}
if '{{stdin}}' in args:
    os.dup2(os.open('input.txt', os.O_RDONLY), 0)
if '{{stdout}}' in args:
    os.dup2(os.open({grade['artifact']!r}, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600), 1)
argv = [values.get(arg, arg) for arg in args if arg not in ('{{stdin}}', '{{stdout}}')]
os.execv(sys.executable, [sys.executable, '-B', str(script), *argv])
''', True)
    layout.write(Path('runtime/program.py'), program)
