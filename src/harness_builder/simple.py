"""Translate a declared single-file program into the existing Harbor project format."""
from __future__ import annotations

from copy import deepcopy
import json
from hashlib import sha256
import os
from pathlib import Path
import shutil
import subprocess
import time
import tomllib
from tempfile import TemporaryDirectory

from . import evaluation, intake, planning, project, qualification, runtime, task_toml, window
from .harness_repo import _file_hash
from .project_paths import ConfigError, disjoint, check_materials, resolve
from .simple_grader import grade
from .portable import NATIVE_BINARY as LAYOUT_BINARY


NATIVE_START = '#!/bin/sh\nexec "$HB_PYTHON" -I -B "$HB_LAUNCHER"\n'
PRODUCT = 'hb-file-program'


def _path(root, value, *, directory=True):
    if not project._is(value, str) or '\0' in value:
        raise ConfigError('Expected a project-relative path')
    rel = Path(value)
    path = root / rel
    if (rel.is_absolute() or '..' in rel.parts or not rel.parts or path.resolve() != path
            or not (path.is_dir() if directory else path.is_file())):
        raise ConfigError(f'{value}: missing or unsafe path')
    if directory and any(p.is_symlink() or not (p.is_file() or p.is_dir()) for p in path.rglob('*')):
        raise ConfigError(f'{value}: use regular files and folders without links')
    return path


def _project_tasks(root, site, **request):
    process = subprocess.run([LAYOUT_BINARY, '_paired-layout'], cwd=root, env={}, capture_output=True,
                             input=json.dumps(dict(request, site=str(site)), allow_nan=False).encode())
    if process.returncode:
        raise ConfigError(process.stderr.decode(errors='replace').strip() or 'Task staging failed')
    return json.loads(process.stdout)


class Layout:
    """A staged tree, keeping large files as source references until publication."""
    def __init__(self):
        self.files = {}
        self.directories = set()
        self.external_runtime = None
        self.native_tasks = None

    def write(self, path, content, executable=False):
        self.directories.update(path.parents)
        self.files[path] = (content, executable)

    def copy(self, source, target):
        if source.is_dir():
            self.directories.update([target, *target.parents])
            for child in source.iterdir():
                if child.name not in ('__pycache__', '.git') and not child.name.endswith(('.pyc', '.pyo')):
                    self.copy(child, target / child.name)
        else:
            self.write(target, source, bool(source.stat().st_mode & 0o111))

    def digest(self, folder):
        # Match harness_repo._tree_lines, including empty folders and executable bits.
        folder = Path(folder)
        if self.native_tasks and len(folder.parts) == 3 and folder.parts[0] == 'private':
            return self.native_tasks['checks'][folder.parts[1]][folder.parts[2]]
        h = sha256()
        for path in sorted(self.directories.union(self.files), key=lambda p: p.parts):
            if path == folder or not path.is_relative_to(folder):
                continue
            name = path.relative_to(folder).as_posix()
            row = ['d', name]
            if path in self.files:
                data, executable = self.files[path]
                if isinstance(data, Path):
                    digest = _file_hash(data)
                else:
                    digest = sha256(data.encode()).hexdigest()
                row = ['f', name, executable, digest]
            h.update(json.dumps(row).encode() + b'\n')
        return h.hexdigest()

    def task_identity(self, tid):
        if self.native_tasks:
            return self.native_tasks['tasks'][tid]
        task = Path('tasks') / tid
        spec = tomllib.loads(self.files[task / 'task.toml'][0])
        verifier = {'files': self.digest(task / 'tests'), 'config': {},
                    'environment': spec['environment'], 'artifacts': spec['artifacts']}
        return {'tree': self.digest(task), 'effective': evaluation.digest(spec),
                'verifier': evaluation.digest(verifier)}

    def publish(self, dest):
        dest.mkdir(mode=0o700)
        if self.native_tasks:
            staged = _project_tasks(*self.native_source, parent=str(dest.absolute()), **self.native_tasks)
            if not staged or Path(staged['directory']).parent != dest.absolute():
                raise ConfigError('Native task layout changed; review the new plan.')
            folder = Path(staged['directory'])
            for name in ('tasks', 'private'):
                (folder / name).rename(dest / name)
            folder.rmdir()
        for folder in self.directories:
            (dest / folder).mkdir(exist_ok=True, parents=True)
        for path, (content, executable) in self.files.items():
            target = dest / path
            if isinstance(content, Path):
                shutil.copyfile(content, target)
            else:
                target.write_text(content, encoding='utf-8')
            target.chmod(0o755 if executable else 0o644)


def _command(section):
    args = section.get('command')
    if not isinstance(args, list) or not args or not all(project._is(a, str) and '\0' not in a for a in args):
        raise ConfigError('command must be a nonempty array of arguments')
    return args


def _adapter(layout, source, command, editable, *, installed=None):
    if not installed and source.is_dir():
        layout.copy(source, Path('runtime'))
    product = Path('adapter')
    harness = product / 'harness'
    layout.write(harness / 'start', NATIVE_START, True)
    layout.write(harness / 'MANIFEST.md', 'File program. Editable paths: ' + ', '.join(editable) + '\n')
    for name, path in editable.items():
        if path is None:
            layout.write(harness / name, 'Follow the task described in input.txt.\n')
        else:
            layout.copy(path, harness / name)
    descriptor = {'launcher': 'launch.py', 'harness': 'harness', 'settings': {},
                  'version_command': [f'{runtime.PRODUCT_MOUNT}/{command[0]}', '--version'],
                  'file_editable': list(editable)}
    if installed:
        # Keep the shipped product launcher and version probe. Prefix only the solver's stdin.
        adapter = runtime.built_in(installed)
        original = runtime.descriptor(adapter)
        descriptor.update(version_command=original['version_command'], file_product=installed)
        layout.write(product / 'product.json', json.dumps(descriptor))
        layout.external_runtime = source
        prefix = f'''import os, sys, tempfile
from pathlib import Path
prompt = Path(os.environ['HB_HARNESS']) / {next(iter(editable))!r}
with tempfile.TemporaryFile() as task:
    task.write(prompt.read_bytes() + b'\\n\\n' + sys.stdin.buffer.read())
    task.seek(0)
    os.dup2(task.fileno(), 0)
'''
        layout.write(product / 'launch.py', prefix + (adapter / original['launcher']).read_text(encoding='utf-8'))
        return
    descriptor['file_command'] = command
    layout.write(product / 'product.json', json.dumps(descriptor))
    layout.write(product / 'launch.py', f'''import os
from pathlib import Path
args = {command!r}
args[0] = str(Path(os.environ['HB_PRODUCT_RUNTIME']) / args[0])
args = [arg.replace('{{harness}}', os.environ['HB_HARNESS']) for arg in args]
os.execv(args[0], args)
''')


def validate_candidate(scene, harness):
    path = scene.root / 'product.json'
    if not path.is_file():
        return
    allowed = json.loads(path.read_bytes()).get('file_editable')
    if allowed is None:
        return
    start = harness / 'start'
    expected = NATIVE_START
    if start.is_symlink() or not start.is_file() or start.read_bytes() != expected.encode():
        raise ConfigError('File program launcher must not be replaced')
    for entry in harness.rglob('*'):
        rel = entry.relative_to(harness)
        if entry.is_symlink():
            raise ConfigError('Links in file program candidates are not allowed')
        if rel.as_posix() in ('start', 'MANIFEST.md') and entry.is_file():
            continue
        if not any((entry.is_dir() and rel in Path(name).parents) or
                   (name.endswith('/') and rel.is_relative_to(Path(name))) or
                   (entry.is_file() and rel.as_posix() == name) for name in allowed):
            raise ConfigError(f'Not an editable path: {rel}')


def _check_public(paths):
    # Path disjointness alone misses hard links to labels and credentials.
    for path in paths:
        path = Path(path).expanduser()
        for item in (path.rglob('*') if path.is_dir() else [path]):
            if item.is_file() and (item.stat().st_nlink != 1 or item.name.lower() in
                                   ('.env', 'site.toml', 'credentials.json', 'id_rsa', 'id_ed25519') or
                                   item.name.lower().startswith('.env.')):
                raise ConfigError('Keep linked files and credential files out of public project inputs.')


def layout_for(root: Path, site=None, *, extra=(), trial_id=None, draft=None, experiment=None):
    layout = Layout()
    data = deepcopy(draft) if draft is not None else project._read(root / project.PROJECT_NAME)[1]
    saved = (LAYOUT_BINARY and not trial_id and 'deadline' not in data and 'HB_INTAKE_DEADLINE' not in os.environ
             and data.get('mode') == 'paired' and (root / project.PROJECT_NAME).is_file()
             and (draft is None or draft == project._read(root / project.PROJECT_NAME)[1]))
    if 'deadline' in data:
        window.check(data.pop('deadline'))
    if experiment:
        _, _, dev, _ = intake._sections(data)
        dev['hours'] = experiment['development_seconds'] / 3600
    pairs = labels = None
    if data.get('mode') == 'paired':
        from . import paired
        pairs, labels, wrong, dependencies = paired.prepare(root, data, layout, _path, trial_id)
    agent, tasks, _, grading = intake._sections(data)
    project._table(tasks, 'tasks', {'path': str, 'practice': list, 'exam': list}, {'groups': dict})
    project._table(agent, 'agent', {'runtime': str, 'command': list, 'editable': list, 'model': str},
                   {'hours_per_task': project.NUMBER})
    project._table(grading, 'evaluation', {'rule': str, 'command': list, 'artifact': str, 'checks': dict},
                   {'field': str} if pairs else None)
    if trial_id is not None:
        if not project.IDENTIFIER.fullmatch(trial_id) or trial_id in tasks['exam']:
            raise ConfigError('Expected a public case')
        split = {'practice': [trial_id], 'exam': []}
        tasks = {'path': tasks['path'], **split, 'groups': {trial_id: tasks.get('groups', {}).get(trial_id, trial_id)}}
        grading['checks'] = {k: v for k, v in grading['checks'].items() if k == trial_id}
    else:
        split, _ = project._split(tasks, 'tasks')
    site_path = project.find_site(site, root)
    machine = project.load_site(site_path)
    installed = 'portable' if pairs and agent['runtime'] == '@portable' else None
    if installed:
        if machine.descriptions.get(installed) != runtime.built_in(installed):
            raise ConfigError(f'PRODUCT_REQUIRED: register the built-in {installed} runtime in the site.')
        source = machine.products[installed]
        if problem := runtime.problem(source, runtime.built_in(installed)):
            raise ConfigError(f'PRODUCT_REQUIRED: {problem}')
    else:
        source = _path(root, agent['runtime'], directory=not pairs)
    cases = _path(root, tasks['path'], directory=not pairs or labels is not None)
    rule = _path(root, grading['rule'], directory=False)
    package = rule if pairs else _path(root, 'grading')
    if not rule.is_relative_to(package) or not rule.read_bytes().strip():
        raise ConfigError('Provide the scoring rule in grading/')
    command = _command(agent)
    if not pairs and not os.access(_path(source, command[0], directory=False), os.X_OK):
        raise ConfigError('The agent program must be executable')
    grader = _command(grading)
    weighted = bool(pairs and grader == ['@weighted-strings-v1'])
    if grader[0] == 'python3':
        if len(grader) < 2 or grader[1].startswith('-'):
            raise ConfigError('Use an offline python3 script in grading/')
        if not pairs:
            _path(package, grader[1], directory=False)
    elif not weighted and (pairs or grader[0] != './' + str(Path(grader[0])) or
                           not os.access(_path(package, grader[0], directory=False), os.X_OK)):
        raise ConfigError('Use python3 SCRIPT or ./EXECUTABLE inside grading/')
    artifact = grading['artifact']
    if not runtime.FILE_NAME.fullmatch(artifact):
        raise ConfigError('Declare a single output file name')
    if not grading['checks']:
        raise ConfigError('Supply known reference and wrong submissions')
    fixed = [source, cases, package]
    if pairs:
        fixed.extend([wrong, *dependencies])
        if labels is not None:
            fixed.append(labels)
    reserved = [*fixed, root / 'private', root / '.hb', root / 'state', root / 'output',
                root / 'scenario', root / 'task-check', root / 'site.toml', root / 'project.toml']
    for index, path in enumerate(fixed):
        for other in reserved[index + 1:]:
            disjoint(path, other, 'program inputs')
    editable = {}
    for name in project._strings(agent['editable'], 'agent.editable'):
        if installed and name == '@task':
            editable['task.md'] = None
            continue
        path = _path(root, name, directory=name.endswith('/'))
        if path.relative_to(root).parts[0] in ('start', 'MANIFEST.md'):
            raise ConfigError('Reserved harness path')
        for other in [*reserved, *editable.values()]:
            disjoint(path, other, 'editable file')
        editable[path.relative_to(root).as_posix() + ('/' if path.is_dir() else '')] = path
    if not editable:
        raise ConfigError('Specify agent.editable')
    public_files = [p for p in editable.values() if p is not None]
    for path in [*fixed, *public_files]:
        disjoint(path, site_path, 'site file and public inputs')
    material_paths = project._table(data.get('materials', {'paths': []}), 'materials', {'paths': list})['paths']
    paths = [resolve(root, m) for m in project._strings(material_paths, 'materials.paths')]
    keep = [('private or fixed inputs', p) for p in [*reserved, *public_files, site_path]]
    check_materials([*paths, *extra], 'materials', keep)
    _check_public([*public_files, *paths, *extra])
    if pairs:
        _check_public([item for item, _, _ in pairs.values() if isinstance(item, Path)])
        if not installed:
            _check_public([source, *dependencies])
    for index, path in enumerate(paths):
        if not (path.is_dir() or path.is_file()) or any(p.is_symlink() for p in path.rglob('*')):
            raise ConfigError('Materials must be files or directories without symbolic links')
        target = Path('materials') / str(index) / path.name
        layout.copy(path, target / path.name if path.is_file() else target)
    _, site_data, _ = project._read(site_path)
    if PRODUCT in machine.products:
        raise ConfigError(f'{PRODUCT} is reserved for generated adapters')
    for name, item in site_data['products'].items():
        if item.get('builtin') is True:
            continue
        item['path'] = str(machine.products[name])
        if 'adapter' in item:
            item['adapter'] = str(machine.descriptions[name])
    site_data['products'][PRODUCT] = {'path': str(source) if installed else 'runtime', 'adapter': 'adapter'}
    _adapter(layout, source, command, editable, installed=installed)
    layout.write(Path('site.toml'), task_toml.dump_toml(site_data))
    layout.write(Path('rules.md'), rule.read_text(encoding='utf-8'))
    selected = [tid for ids in split.values() for tid in ids]
    if saved and installed and weighted and labels is not None:
        layout.native_source = root, site_path
        layout.native_tasks = _project_tasks(*layout.native_source)
        if layout.native_tasks and (set(layout.native_tasks['tasks']) != set(selected)
                                    or set(layout.native_tasks['checks']) != set(selected)):
            raise ConfigError('Native task split changed; review the new plan.')
    if set(grading['checks']) - set(selected):
        raise ConfigError('Unknown task in evaluation.checks')
    checks = {}
    seen = {}
    for tid in selected:
        if layout.native_tasks:
            checks[tid] = dict(grading['checks'][tid], reference=f'private/{tid}/reference',
                               wrong=f'private/{tid}/wrong')
            continue
        target = Path('tasks') / tid
        if pairs:
            inputs, label, incorrect = pairs[tid]
            text = f'Process input.txt for {tid} and write {artifact}.'
        else:
            case = _path(cases, tid)
            inputs = _path(case, 'input')
            if (inputs / artifact).exists():
                raise ConfigError('The declared output must not exist in the public input')
            text = _path(case, 'instruction.md', directory=False).read_text(encoding='utf-8')
        side = tid in split['practice']
        if not text.strip() or seen.setdefault(text, side) != side:
            raise ConfigError(f'{tid}: empty or shared practice and exam instruction')
        layout.write(target / 'instruction.md', text)
        layout.write(target / 'task.toml', task_toml.dump_toml({'schema_version': '1.4',
               'artifacts': [f'/work/{artifact}'], 'environment': {'workdir': '/work',
                   'hb_native': True}}))
        tests = target / 'tests'
        if pairs:
            layout.write(target / 'environment/input.txt', inputs)
            layout.write(tests / ('grading/rule.json' if weighted else 'grading/score.py'), rule)
            layout.write(tests / 'case/label', label)
        else:
            if any(p.name.lower() in ('dockerfile', 'docker-compose.yaml') for p in inputs.iterdir()):
                raise ConfigError(f'{tid}: reserved Harbor build file in public inputs')
            layout.copy(inputs, target / 'environment')
            layout.copy(package, tests / 'grading')
            if (case / 'private').is_dir():
                layout.copy(case / 'private', tests / 'case')
            else:
                layout.directories.add(tests / 'case')
        if not weighted:
            layout.write(tests / 'verify.py', Path(__file__).with_name('simple_grader.py'))
            layout.write(tests / 'test.sh', '#!/bin/sh\nexec python3 -I -B /tests/verify.py\n', True)
        settings = {'command': grader, 'artifact': artifact}
        if pairs:
            settings['field'] = grading.get('field', '')
        layout.write(tests / 'grading.json', json.dumps(settings))
        sample = grading['checks'].get(tid)
        if sample is None:
            continue
        if pairs:
            checks[tid] = dict(sample)
            for key, content in [('reference', label), ('wrong', incorrect)]:
                out = Path('private') / tid / key / 'artifacts/work'
                layout.write(out / artifact, content)
                checks[tid][key] = f'private/{tid}/{key}'
            continue
        project._table(sample, f'checks.{tid}', {'reference': str, 'wrong': str,
                       'score': project.NUMBER, 'empty_score': project.NUMBER, 'wrong_score': project.NUMBER})
        checks[tid] = dict(sample)
        for key in ('reference', 'wrong'):
            folder = _path(root, sample[key])
            if not folder.is_relative_to(root / 'private'):
                raise ConfigError('Keep known submissions in private/')
            sample_file = _path(folder, artifact, directory=False)
            out = Path('private') / tid / key / 'artifacts/work'
            layout.write(out / artifact, sample_file)
            checks[tid][key] = f'private/{tid}/{key}'
    data['agent'] = {'product': PRODUCT, 'model': agent['model'], 'hours_per_task': agent.get('hours_per_task', 2)}
    data['tasks'] = {**tasks, 'path': 'tasks'}
    data['evaluation'] = {'rule': 'rules.md', 'checks': checks, 'new_verifier': True}
    data = intake.normalize(data)
    if trial_id:
        if not isinstance(data['limits']['run_budget'], dict) or type(data['limits']['run_budget'].get('requests', 3)) is not int:
            raise ConfigError('Use a positive request count for limits.run_budget.requests.')
        data['solver']['hours_per_task'] = min(data['solver']['hours_per_task'], .05)
        budget = data['limits']['run_budget']
        budget['requests'] = min(budget.get('requests', 3), 3)
    published = dict(data, materials={'paths': [f'materials/{i}/{p.name}' for i, p in enumerate(paths)]})
    layout.write(Path(project.PROJECT_NAME), task_toml.dump_toml(published))
    return layout, data, machine


def stage(root: Path, dest: Path, *, site=None) -> Path:
    root, dest = root.resolve(), dest.absolute()
    disjoint(root, dest.resolve(), 'staging and source')
    layout, _, _ = layout_for(root, site)
    layout.publish(dest)
    return dest


def program_plan(root, site, draft, digest, *, target, options=None, trial_id=None):
    """The same static checks before and after project.toml is created."""
    from . import trial
    experiment = getattr(options, 'experiment', None)
    layout, data, machine = layout_for(root, site, extra=getattr(options, 'materials', ()),
                                       draft=draft, trial_id=trial_id, experiment=experiment)
    trial.check_exam(root, draft['tasks'])
    path = root / project.PROJECT_NAME
    config = project.parse_project(path, data, digest, site_path=machine.path, generated=True, trial_id=trial_id)
    plan = planning.scoped(planning.resolve(config, machine, target=target, layout=layout), options)
    if plan.inputs and experiment:
        plan.inputs['experiment'] = experiment
        plan.summary.update(experiment=experiment, plan_id=evaluation.digest(plan.inputs))
    elif plan.inputs and 'deadline' in draft:
        deadline = draft['deadline']
        plan.inputs['deadline'] = deadline
        plan.summary.update(deadline=window.check(deadline), plan_id=evaluation.digest(plan.inputs))
        remaining = max(0, int(deadline - time.time()))
        cases = len(plan.inputs['checks'])
        plan.summary['window'] = dict(remaining_seconds=remaining, validation_cases=cases,
                                      estimated_duration_seconds=None,
                                      seconds_per_case_if_only_validation=remaining // cases if cases else None)
        if deadline <= time.time():
            plan.summary.update(ready=False, launch_ready=False, next_action='review_budget')
            plan.summary['issues'].insert(0, planning.issue('TIME_LIMIT', 'deadline',
                'Project time expired. Review results before starting a new experiment.', user=True))
    agent, grading = draft['agent'], draft['evaluation']
    paired = draft.get('mode') == 'paired'
    plan.summary['program'] = {'entry': agent['runtime'] if paired else str(Path(agent['runtime']) / agent['command'][0]),
                               'editable': agent['editable'], 'artifact': grading['artifact'],
                               'harness_args': [1] if paired else [i for i, arg in enumerate(agent['command'])
                                                if i and '{harness}' in arg]}
    plan.summary['split'] = config.split
    if paired:
        plan.summary['program']['mode'] = 'paired'
        if layout.external_runtime:
            plan.summary['program'].update(product=agent['runtime'][1:], harness_args=[],
                editable=['task.md'] if agent['editable'] == ['@task'] else agent['editable'])
        if 'args' in agent:
            plan.summary['program'].update(args=agent['args'], harness_args=[i for i, a in enumerate(agent['args'], 1)
                if a in ('{harness}', '{prompt}')])
        plan.summary['program']['dependencies'] = agent.get('files', [])
        plan.summary['program']['score_field'] = grading.get('field', 'score')
    if 'scoring' in plan.summary:
        grader = grading['rule']
        if not paired:
            argv = grading['command']
            grader = str(Path('grading') / (argv[1] if argv[0] == 'python3' else argv[0]))
        plan.summary['scoring'].update(rule=grading['rule'], grader=grader)
    return plan, layout


def resolve_plan(root, site, *, exam, test, options):
    _, draft, digest = project._read(root / project.PROJECT_NAME)
    only = getattr(options, 'test_one', None)
    trial_id = None
    if only is not None:
        _, tasks, _, _ = intake._sections(draft)
        if not isinstance(tasks.get('practice'), list) or only not in tasks['practice']:
            raise ConfigError('Choose a public practice case, never a reserved case.')
        if tasks.get('exam') == [] and tasks['practice'] == [only]:
            trial_id = only
    target = 'try' if trial_id else 'exam' if exam else 'deliver'
    plan, layout = program_plan(root, site, draft, digest, target=target, options=options, trial_id=trial_id)
    if test and plan.inputs:
        from .portable import require_consent
        require_consent()
        with TemporaryDirectory(prefix='hb-files-') as tmp:
            dest = Path(tmp) / 'project'
            layout.publish(dest)
            staged = project.load_project(dest / project.PROJECT_NAME, site_path=dest / 'site.toml', trial_id=trial_id)
            local = project.load_site(dest / 'site.toml')
            actual = planning.resolve(staged, local, target=target)
            if not actual.inputs or qualification.identity(actual.inputs) != qualification.identity(plan.inputs):
                raise ConfigError('Generated tasks or products differ from the preview')
            sample = qualification.run(staged, local, actual.inputs, evidence_for=plan.project,
                                       on_task=getattr(options, 'on_task', None), only=only)
        updated = resolve_plan(root, site, exam=exam, test=False, options=options)
        if only is not None:
            if updated.inputs != plan.inputs:
                raise ConfigError('Inputs changed during validation; check the new plan.')
            passed = sample.get('passed') is True
            issues = [] if passed else [planning.issue('VALIDATION_FAILED', only, 'Check the failed step and expected scores.')]
            action = 'confirm_trial' if trial_id else 'test_evaluation'
            updated.summary.update(ready=False, launch_ready=False, sample=sample, issues=issues,
                                   next_action=action if passed else 'resolve_issues')
        return updated
    return plan
