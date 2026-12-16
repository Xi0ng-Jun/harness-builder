"""Connect a Python CLI and fixed scorer to two already split trees of files."""
from __future__ import annotations

import ast
from pathlib import Path

from . import planning, project, runtime
from .harness_repo import _file_hash
from .project_paths import ConfigError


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


def discover(root, site):
    files = _files(root)
    pairs = [(p, a, b) for p in files if p.is_dir() for a, b in
             [('dev', 'holdout'), ('practice', 'exam'), ('train', 'test'), ('dev', 'test')]
             if all((p / d).is_dir() and not (p / d).is_symlink() for d in (a, b))]
    if not pairs or (root / 'runtime').is_dir():
        return None
    scripts = [p.name for p in files if p.suffix == '.py' and p.is_file()]
    graders = [p for p in scripts if Path(p).stem in ('score', 'grade', 'evaluate', 'grader')]
    programs = [p for p in scripts if p not in graders]
    editable = [p.name for p in files if p.stem in ('prompt', 'system_prompt', 'config') and p.is_file()]
    labels = [p.name for p, _, _ in pairs if p.name in ('answers', 'labels', 'expected', 'references')]
    sources = [(p, a, b) for p, a, b in pairs if p.name not in labels]
    program, grader, label, prompt = map(_only, (programs, graders, labels, editable))
    inputs, practice, exam = _only(sources) or (None, '', '')
    notes = [p.name for p in files if p.name in ('notes', 'materials') and p.is_dir()]
    env = _environment(root / program) if program else {}
    machine = project.find_site(site, root, required=False)
    issues = []
    if not grader or not (root / grader).read_bytes().strip():
        issues.append(planning.issue('SCORING_RULE_REQUIRED', 'evaluation.rule',
                                    'Identify the fixed Python scorer. Do not invent a scoring rule.', user=True))
    if not all((program, prompt, label, inputs)):
        issues.append(planning.issue('PROGRAM_INPUT_REQUIRED', 'draft',
                                    'Confirm one program, prompt, input tree and matching label tree.'))
    if not machine:
        issues.append(planning.issue('SITE_REQUIRED', 'site.toml', 'Run hb-host prepare --product claude-code.'))
    split = {'path': inputs.name if inputs else '', 'labels': label, 'practice_dir': practice, 'exam_dir': exam}
    for side in ('practice', 'exam'):
        split[side] = [p.stem for p in _files(inputs / split[side + '_dir']) if p.is_file()] if inputs else []
    draft = {'format': 2, 'name': root.name if project.IDENTIFIER.fullmatch(root.name) else 'experiment',
             'mode': 'paired', 'tasks': split, 'materials': {'paths': notes},
             'agent': {'runtime': program, 'model': '', 'editable': [prompt] if prompt else [], 'env': env},
             'evaluation': {'rule': grader, 'artifact': 'result.json', 'wrong': '', 'scores': []},
             'developer': {'product': 'claude-code', 'model': '', 'hours': 0.1, 'requests': 40}}
    return planning.incomplete(issues, stage='connect', created=False, draft=draft,
        candidates={'programs': programs, 'graders': graders, 'editable': editable, 'labels': labels,
                    'inputs': [p.name for p, _, _ in sources], 'materials': notes},
        site=str(machine) if machine else None, cases=split['practice'] + split['exam'],
        next_action='request_scoring_rule' if not grader else 'complete_inputs' if issues else 'confirm_inputs',
        contract={'program': 'python3 PROGRAM PROMPT INPUT OUTPUT',
                  'grader': 'python3 SCORER LABEL OUTPUT -> {"score": number}',
                  'reference': 'label file itself', 'wrong': 'path to a wrong sample or blank for {}',
                  'scores': ['reference', 'wrong', 'empty'], 'model_env': 'url, key, model: names only'})


def describe(row):
    data = row['draft']
    agent, tasks, grading = data['agent'], data['tasks'], data['evaluation']
    lines = ['Paired Python files (read only). Confirm these commands and groups:',
             f"  python3 {agent['runtime']} {' '.join(agent['editable'])} INPUT {grading['artifact']}",
             f"  python3 {grading['rule']} LABEL {grading['artifact']} -> JSON score",
             f"  Inputs: {tasks['path']}; private labels: {tasks['labels']}; label = reference",
             f"  Practice ({tasks['practice_dir']}): " + ' '.join(tasks['practice']),
             f"  Reserved ({tasks['exam_dir']}): " + ' '.join(tasks['exam']),
             '  Editable: ' + ', '.join(agent['editable']), '  Materials: ' + ', '.join(data['materials']['paths']),
             f"  Model variable names: {agent['env'] or 'HB_MODEL_URL, HB_MODEL_KEY, HB_MODEL'}",
             '  Developer: claude-code, up to 6 min / 40 requests (development only).']
    return '\n'.join(lines)


def ask(row):
    print(describe(row))
    data = row['draft']
    model = ''
    while not model:
        model = input('Model for both roles: ').strip()
    data['agent']['model'] = data['developer']['model'] = model
    data['evaluation']['wrong'] = input('Wrong submission file (blank for {}): ').strip()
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
    rows = {p.stem: p for p in files if p.is_file() and project.IDENTIFIER.fullmatch(p.stem)}
    if len(rows) != len(files) or not rows:
        raise ConfigError(f'{folder}: use one regular file per distinct case ID, no subdirectories')
    return rows


def prepare(root, data, layout, path):
    """Resolve the live sources on every preview. Only generated adapters go into the layout."""
    project._table(data, 'paired', dict(format=int, name=str, mode=str, tasks=dict, agent=dict,
                                        evaluation=dict, developer=dict), {'materials': dict})
    tasks, agent, grade = data['tasks'], data['agent'], data['evaluation']
    project._table(tasks, 'tasks', dict(path=str, labels=str, practice_dir=str, exam_dir=str,
                                        practice=list, exam=list))
    project._table(agent, 'agent', dict(runtime=str, model=str, editable=list, env=dict))
    project._table(grade, 'evaluation', dict(rule=str, artifact=str, wrong=str, scores=list), allow_empty=('wrong',))
    if (data['format'] != 2 or len(agent['editable']) != 1 or
            not project._is(agent['editable'][0], str) or agent['editable'][0].endswith('/') or
            not runtime.FILE_NAME.fullmatch(grade['artifact'])):
        raise ConfigError('Use format 2, one editable prompt and a single output filename.')
    scores = grade['scores']
    if not _valid_scores(scores):
        raise ConfigError('SAMPLE_SCORES_INVALID: supply expected reference, wrong and empty scores.')
    env = project._table(agent['env'], 'agent.env', {}, dict(url=str, key=str, model=str))
    if len(set(env.values())) != len(env) or not all(project.ENV_VAR.fullmatch(n) and
            n.endswith(('_URL', '_KEY', '_TOKEN', '_MODEL', '_MODEL_NAME')) for n in env.values()):
        raise ConfigError('Use distinct model variable names, never values.')
    program = path(root, agent['runtime'], directory=False)
    scorer = path(root, grade['rule'], directory=False)
    if (program.suffix != '.py' or scorer.suffix != '.py' or not program.read_bytes().strip()
            or not scorer.read_bytes().strip()):
        raise ConfigError('Provide the original Python program and a nonempty fixed Python scorer.')
    inputs, labels = path(root, tasks['path']), path(root, tasks['labels'])
    wrong = path(root, grade['wrong'], directory=False) if grade['wrong'] else None
    rows = {}
    split, _ = project._split(tasks, 'tasks')
    seen = set()
    for side, ids in split.items():
        name = tasks[side + '_dir']
        if Path(name).name != name or name in ('', '.', '..'):
            raise ConfigError('Use distinct subdirectory names for practice and exam.')
        public, private = _index(path(inputs, name)), _index(path(labels, name))
        if set(public) != set(ids) or set(private) != set(ids):
            raise ConfigError(f'{name}: case IDs, input files and labels must match exactly')
        for tid in ids:
            digest = _file_hash(public[tid])
            if digest in seen:
                raise ConfigError('Duplicate input in paired data; resolve related cases before connecting.')
            seen.add(digest)
            rows[tid] = (public[tid], private[tid])
    aliases = {v: {'url': 'HB_MODEL_URL', 'key': 'HB_MODEL_KEY', 'model': 'HB_MODEL'}[k] for k, v in env.items()}
    if grade['artifact'] == 'input.txt':
        raise ConfigError('The output cannot replace input.txt')
    layout.write(Path('runtime/run'), f'''#!/usr/bin/env python3
import os, pathlib, sys
script = pathlib.Path(__file__).with_name('program.py')
if sys.argv[1:] == ['--version']:
    compile(script.read_bytes(), str(script), 'exec')
    print('paired-python 1')
    sys.exit(0)
os.environ.update({{key: os.environ[src] for key, src in {aliases!r}.items()}})
os.execv(sys.executable, [sys.executable, '-B', str(script), sys.argv[1], 'input.txt', {grade['artifact']!r}])
''', True)
    layout.write(Path('runtime/program.py'), program)
    grade['command'] = ['python3', 'score.py', '{label}', '{submission}']
    grade['checks'] = {tid: dict(score=scores[0], wrong_score=scores[1], empty_score=scores[2]) for tid in rows}
    agent['command'] = ['run', '{harness}/' + str(agent['editable'][0])]
    del agent['env'], grade['scores'], grade['wrong'], data['mode']
    for key in ('labels', 'practice_dir', 'exam_dir'):
        del tasks[key]
    return rows, labels, wrong
