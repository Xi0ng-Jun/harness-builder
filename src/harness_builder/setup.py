"""Assemble the scenario directory from project.toml and site.toml; run again to rebuild it."""
from __future__ import annotations

import filecmp
from hashlib import sha256
import json
import math
import os
from pathlib import Path
import shutil
from tempfile import TemporaryDirectory
import tomllib

from . import bank, method, project as project_mod, runtime, scenario, split_lock, task_toml
from .harbor.files.artifacts import declared
from .harbor.files.job import outputs
from .harness_repo import HarnessError, make_user_writable, tree_hash, tree_hash_filtered
from .project import Project, Site
from .project_paths import ConfigError
from .state import GO_NAME, holder
from .task_catalog import proposal

PACKAGE = Path(__file__).parent
MARK = 'generated_by'  # site.json key: this scenario directory was made by setup
PRIVATE = ('tests', 'solution')  # the parts of a practice task the developer agent does not get
_ignore = shutil.ignore_patterns('__pycache__', '*.pyc', '*.pyo', '.git')


def _harness_tree_hash(source: Path) -> str:
    return tree_hash_filtered(source, ignore_names={'__pycache__', '.git'},
                              ignore_suffixes=('.pyc', '.pyo'))


def site_data(scene) -> dict:
    try:
        data = json.loads((Path(scene) / 'site.json').read_bytes())
    except (OSError, ValueError):
        return {}
    return data if isinstance(data, dict) else {}


def is_generated(scene) -> bool:
    return site_data(scene).get(MARK) == 'hb-host setup'


def _same_tree(a: Path, b: Path) -> bool:
    # Follows links, as the copy made by setup does.
    try:
        d = filecmp.dircmp(a, b, ignore=[])
        same = (not (d.left_only or d.right_only or d.diff_files or d.funny_files)
                and all(filecmp.cmp(a / name, b / name, shallow=False) for name in d.same_files))
        subfolders = d.common_dirs
    except OSError:  # a source folder that is gone or cannot be read counts as changed
        return False
    return same and all(_same_tree(a / sub, b / sub) for sub in subfolders)


def _same_task(source: Path, staged: Path) -> bool:
    if task_toml.defaults_for(source) is None:
        return _same_tree(source, staged)
    try:
        spec = tomllib.loads((source / 'task.toml').read_text(encoding='utf-8'))
        _, expected = task_toml.effective_spec(source, spec)
        actual = (staged / 'task.toml').read_text(encoding='utf-8')
        if expected != actual:
            return False
        d = filecmp.dircmp(source, staged, ignore=[])
        if (d.left_only or d.right_only or d.funny_files
                or [name for name in d.diff_files if name != 'task.toml']
                or any(not filecmp.cmp(source / name, staged / name, shallow=False)
                       for name in d.same_files if name != 'task.toml')):
            return False
        subfolders = d.common_dirs
    except (OSError, UnicodeError, tomllib.TOMLDecodeError, ConfigError):
        return False
    return all(_same_tree(source / sub, staged / sub) for sub in subfolders)


def require_current(project: Project, site: Site, ids=None) -> None:
    """Refuse a scenario that no longer matches the configuration or the task folders.

    ``ids`` names the tasks to compare; None means all tasks of both sides.
    """
    scene = project.scenario
    data = site_data(scene)
    if not is_generated(scene):
        raise ConfigError(f'no scenario built by setup at {scene}; run hb-host setup first')
    if (data.get('project_sha256') != project.sha256 or data.get('site_sha256') != site.sha256
            or data.get('task_manifest_sha256') != project.manifest_sha256):
        raise ConfigError(f'{project.path} or {site.path} changed since the last setup; '
                          'run hb-host setup again')
    if project.solver_harness is not None or data.get('initial_harness_source', 'product') != 'product':
        if project.solver_harness is None or not project.solver_harness.is_dir():
            raise ConfigError(f'{project.path} [solver] harness changed since the last setup; '
                              'run hb-host setup again')
        try:
            current_hash = _harness_tree_hash(project.solver_harness)
        except (OSError, HarnessError):
            current_hash = None
        if current_hash != data.get('initial_harness_sha256'):
            raise ConfigError(f'{project.path} [solver] harness ({project.solver_harness}) '
                              'changed since the last setup; run hb-host setup again')
    for role_label, prod_name, key_prefix in (
        ('solver', project.solver_product, 'product'),
        ('developer', project.developer_product, 'developer'),
    ):
        sha_key = f'{key_prefix}_adapter_sha256'
        path_key = f'{key_prefix}_adapter'
        if sha_key in data:
            where = site.descriptions.get(prod_name)
            try:
                current_adapter = tree_hash(where) if where is not None and where.is_dir() else None
            except (OSError, HarnessError):
                current_adapter = None
            if current_adapter != data.get(sha_key) or (where and str(where) != data.get(path_key)):
                raise ConfigError(f'{prod_name} {role_label} adapter ({where}) changed since the '
                                  'last setup; run hb-host setup again')
    sides = {tid: side for side in ('practice', 'exam') for tid in project.split[side]}
    tasks_dir = data.get('tasks_dir', 'tasks')
    for tid in (sides if ids is None else ids):
        source = project.task_source(sides[tid], tid)
        if not _same_task(source, scene / tasks_dir / tid):
            raise ConfigError(f'task {tid}: {source} changed since the last setup; '
                              'run hb-host setup again')


def _replaceable(dest: Path) -> bool:
    """Whether there is an earlier generated scenario to replace; refuse anything else."""
    if not dest.exists() and not dest.is_symlink():
        return False
    if dest.is_symlink():
        what = f'a symbolic link to {os.readlink(dest)}'
    elif not dest.is_dir():
        what = 'a file'
    elif not is_generated(dest):
        what = 'a folder that hb-host setup did not make (no setup mark in its site.json)'
    else:
        return True
    raise ConfigError(f'{dest} exists and is {what}; setup replaces only a scenario it made '
                      'itself, so move it away first')


def _fits_state(project: Project, built: scenario.Scenario) -> None:
    """Say here what the core would refuse at the next command, before replacing anything."""
    held = holder(project.state) or holder(project.state, GO_NAME)
    if held:
        raise ConfigError(f'{project.state} is in use by a running {held["what"]} '
                          f'(process {held["pid"]}); stop it or wait for it, then run setup again')
    lock = project.state / split_lock.LOCK_NAME
    if lock.is_file():
        locked = json.loads(lock.read_text()).get('split') or {}
        new = split_lock.split_of(built)
        changed = [k for k in ('practice', 'exam', 'groups') if locked.get(k) != new[k]]
        if changed:
            raise ConfigError(
                f'project.toml [tasks]: {", ".join(changed)} differ from the split locked in '
                f'{lock} when this state was first used; put [tasks] back as it was, or start '
                'a new project for a different split')


def _json(path: Path, data: dict) -> None:
    path.write_text(json.dumps(data, indent=2, allow_nan=False) + '\n', encoding='utf-8')


def _copy_tasks(project: Project, stage: Path, site_json: dict) -> list[dict]:
    """Full tasks into the private tasks/ (no sandbox mounts it); practice tasks without
    tests/ and solution/ into practice/, which the developer agent reads."""
    rows, sides = [], {}
    private, public = stage / 'tasks', stage / 'practice'
    private.mkdir()
    public.mkdir()
    for side, ids in project.split.items():
        for tid in ids:
            src = project.task_source(side, tid)
            label = f'task {tid} ({side})'
            if not src.is_dir():
                raise ConfigError(f'{label}: folder {src} not found')
            dst = private / tid
            shutil.copytree(src, dst)
            try:
                spec = tomllib.loads((dst / 'task.toml').read_text(encoding='utf-8'))
            except FileNotFoundError:
                raise ConfigError(f'{label}: {src / "task.toml"} not found') from None
            except (tomllib.TOMLDecodeError, UnicodeError) as e:
                raise ConfigError(f'{label}: {src / "task.toml"}: TOML syntax error: {e}') from None
            try:
                spec, rendered = task_toml.effective_spec(src, spec)
            except ConfigError as e:
                raise ConfigError(f'{label}: {e}') from None
            if rendered is not None:
                task_file = dst / 'task.toml'
                if task_file.is_symlink():
                    task_file.unlink()
                else:
                    task_file.chmod(task_file.stat().st_mode | 0o200)
                task_file.write_text(rendered, encoding='utf-8')
            try:
                declared(outputs({} if project.exam_group and side == 'practice' else site_json,
                                 spec)[0])
            except ValueError as e:
                raise ConfigError(f'{label}: {src / "task.toml"} artifacts: {e}') from None
            instruction = dst / 'instruction.md'
            if not instruction.is_file():
                raise ConfigError(f'{label}: {src / "instruction.md"} not found')
            # Compare the bytes, not the ids: the same question under another name on the
            # practice side would show an exam task to the developer agent (rule 1).
            seen = sides.setdefault(sha256(instruction.read_bytes()).digest(), (side, tid))
            if seen[0] != side:
                raise ConfigError(f'{label} and task {seen[1]} ({seen[0]}) have the same '
                                  'instruction.md; a task cannot be on both sides')
            row = {'id': tid, 'group': project.groups[tid]}
            if side == 'practice':
                shutil.copytree(dst, public / tid, ignore=lambda folder, names: [
                    n for n in names if n in PRIVATE and folder == str(dst)])
                row['files'] = f'practice/{tid}'
            rows.append(row)
    return rows


def setup(project: Project, site: Site, *, qualification=False, trial=False) -> tuple[scenario.Scenario, bool]:
    """Build the scenario next to its destination, then put it in place.

    Returns the scenario as built and whether an earlier one was replaced.
    """
    if trial and not qualification:
        raise ConfigError('A trial requires private staging')
    dest = project.scenario
    replacing = _replaceable(dest)
    if not project.task_root.is_dir():
        raise ConfigError(f'project.toml [tasks] path: folder {project.task_root} not found')
    for role, model in project.models.items():
        if project_mod.PLACEHOLDER.search(model):
            raise ConfigError(f'{project.path} [{role}] model = {project_mod.show(model)}: '
                              'replace the <...> placeholder with a real model name')
    for path in project.materials:
        if not path.exists():
            raise ConfigError(f'project.toml [materials] paths: {path} not found')
    project_mod.check_solver_harness(project)
    if site.adapter['reserve_seconds'] >= project.limits['run_seconds']:
        raise ConfigError(f'{site.path} reserve_seconds = {site.adapter["reserve_seconds"]}: must be '
                          f'less than project.toml [solver] hours_per_task '
                          f'({project.limits["run_seconds"]:g} s)')
    solver, developer = project.solver_product, project.developer_product
    for name in (solver, developer):
        if name not in site.products:
            raise ConfigError(f'{site.path}: no [products.{name}]; add one with '
                              f'path = "<runtime folder of {name}>"')
    product = site.descriptions[solver]  # load_project has read it
    desc = runtime.descriptor(product)
    dev_where = site.descriptions[developer]
    dev_desc = runtime.descriptor(dev_where)
    if 'developer' not in dev_desc:
        raise ConfigError(f'{project.path} [developer] product = {project_mod.show(developer)}: '
                          'this product has no developer launcher in product.json')
    for name, where in ((solver, product), (developer, dev_where)):
        problem = runtime.problem(site.products[name], where)
        if problem:
            raise ConfigError(f'{site.path} [products.{name}] path: {problem}')
    runtimes = {name: site.products[name] for name in (solver, developer)}
    hashes = {name: tree_hash(path) for name, path in runtimes.items()}
    harness_source = project.solver_harness if project.solver_harness is not None else (product / desc['harness'])
    initial_harness_source = str(project.solver_harness) if project.solver_harness is not None else 'product'
    initial_harness_sha256 = _harness_tree_hash(harness_source)
    with TemporaryDirectory(prefix='.hb-setup-', dir=dest.parent) as scratch:
        stage = Path(scratch) / 'scenario'
        shutil.copytree(PACKAGE / 'harbor' / 'files', stage, ignore=_ignore)
        shutil.copyfile(product / 'product.json', stage / 'product.json')
        shutil.copyfile(product / desc['launcher'], stage / 'launch.py')
        dev_stage = stage / 'developer'
        dev_stage.mkdir()
        for item in dev_where.iterdir():
            if item.is_file() and not item.name.endswith(('.pyc', '.pyo')):
                shutil.copyfile(item, dev_stage / item.name)
        shutil.copytree(harness_source, stage / 'harness', symlinks=True, ignore=_ignore)
        make_user_writable(stage / 'harness')
        # Some wheel installers materialize package data without any executable bits.
        start_dst = stage / 'harness' / scenario.START_NAME
        if not start_dst.is_symlink():
            start_dst.chmod(0o755)
        site_json = {**site.adapter, **project.task_options, 'tasks_dir': 'tasks',
                     'product': solver, 'product_runtime': str(runtimes[solver]),
                     'product_runtime_sha256': hashes[solver],
                     'product_adapter': str(product), 'product_adapter_sha256': tree_hash(product),
                     'developer_product': developer,
                     'developer_adapter': str(dev_where),
                     'developer_adapter_sha256': tree_hash(dev_where),
                     'initial_harness_source': initial_harness_source,
                     'initial_harness_sha256': initial_harness_sha256,
                     'project_sha256': project.sha256, 'site_sha256': site.sha256,
                     MARK: 'hb-host setup'}
        if project.manifest_sha256:
            site_json['task_manifest_sha256'] = project.manifest_sha256
        tasks = _copy_tasks(project, stage, site_json)
        dev = {k: v for k, v in site.developer.items() if k != 'args'}
        dev.update(
            command=[
                'sh', '-c',
                f'exec "$HB_PYTHON" -B "$HB_BIN/developer/{dev_desc["developer"]}" "$@"',
                'hb-developer',
                *site.developer.get('args', []),
            ],
            product=developer,
            method=project.developer_method,
            method_id=method.load(project.developer_method)['method_id'],
            adapter='developer',
            product_runtime=str(runtimes[developer]),
            product_runtime_sha256=hashes[developer],
        )
        cfg = {'tasks': tasks, 'split': project.split,
               'commands': {cmd: ['python3', '-B', f'{cmd}.py']
                            for cmd in (*scenario.COMMANDS, *scenario.OPTIONAL_COMMANDS)},
               'score': {'file': 'score.json', 'key': 'score'}, 'initial_harness': 'harness',
               'limits': project.limits,
               'models': {**site.models, **project.models, 'url_host': '127.0.0.1'},
               'developer': dev, 'solver_settings': project.settings, 'exam': project.exam}
        if site.native:
            import sys
            from .portable import ADAPTER, NATIVE_BINARY
            if solver != 'hb-file-program' or not desc.get('file_editable'):
                raise ConfigError('trusted-native requires generated file-program tasks.')
            artifacts = {}
            for task in tasks:
                tid = task['id']
                spec = tomllib.loads((stage / 'tasks' / tid / 'task.toml').read_text())
                if spec['environment'].get('hb_native') is not True:
                    raise ConfigError('trusted-native requires generated file-program tasks.')
                if NATIVE_BINARY:
                    paths = list(declared(spec.get('artifacts')))
                    if len(paths) != 1 or Path(paths[0]).parent != Path('/work') or not runtime.FILE_NAME.fullmatch(Path(paths[0]).name):
                        raise ConfigError(f'{tid}: expected one file under /work')
                    artifacts[tid] = Path(paths[0]).name
            dev['backend'] = 'trusted-native'
            if NATIVE_BINARY and dev_where == ADAPTER:
                dev['command'] = [str(NATIVE_BINARY), '_developer']
            if NATIVE_BINARY and desc.get('file_product') == 'portable':
                site_json['native_solver'] = [str(NATIVE_BINARY), '_solver', desc['file_editable'][0]]
            elif NATIVE_BINARY and desc.get('file_command'):
                site_json['file_command'] = desc['file_command']
            if NATIVE_BINARY:
                site_json['native_artifacts'] = artifacts
                cfg['commands'] = {cmd: [str(NATIVE_BINARY), '_worker', cmd] for cmd in cfg['commands']}
            else:
                cfg['commands'] = {cmd: [sys.executable, '-B', 'native_worker.py', cmd] for cmd in cfg['commands']}
                shutil.copyfile(PACKAGE / 'native_worker.py', stage / 'native_worker.py')
                shutil.copyfile(PACKAGE / 'simple_grader.py', stage / 'simple_grader.py')
        _json(stage / 'site.json', site_json)
        _json(stage / scenario.CONFIG_NAME, cfg)
        built = scenario.load(stage, trial=trial)
        built.compare_folder('baseline')
        if not qualification:
            _fits_state(project, built)
        if replacing:
            old = Path(scratch) / 'old'
            os.rename(dest, old)  # deleted with the scratch folder
            if (old / 'harness').is_dir():
                try:
                    make_user_writable(old / 'harness')
                except OSError:
                    pass
        os.rename(stage, dest)
    if project.exam_group and not qualification:
        bank.record_use(project)
    return scenario.load(dest, trial=trial), replacing


def _task_timeout(path: Path):
    """The task's own [agent] timeout_sec in the built scenario, or None."""
    try:
        spec = tomllib.loads(path.read_text(encoding='utf-8'))
    except (OSError, UnicodeError, tomllib.TOMLDecodeError):
        return None
    agent = spec.get('agent')
    value = agent.get('timeout_sec') if isinstance(agent, dict) else None
    return value if type(value) in (int, float) and math.isfinite(value) and value > 0 else None


def solver_time(built: scenario.Scenario, project: Project) -> str:
    """What the solver really gets per run: the run limit less the reserve, or less still
    when a task sets its own shorter [agent] timeout_sec (harbor/files/run.py)."""
    run = built.limits['run_seconds']
    reserve = site_data(project.scenario)['reserve_seconds']
    left = run - reserve
    shorter = sorted((seconds, tid) for tid, seconds in
                     ((tid, _task_timeout(project.scenario / 'tasks' / tid / 'task.toml'))
                      for tid in built.tasks)
                     if seconds is not None and seconds < left)
    line = f'each run gives the solver at most {left:g} s ({run:g} s - {reserve:g} s reserve)'
    if shorter:
        if len(shorter) <= 5:
            which = ', '.join(f'{tid} {seconds:g} s' for seconds, tid in shorter)
        else:
            which = (f'from {shorter[0][0]:g} s ({shorter[0][1]}) '
                     f'to {shorter[-1][0]:g} s ({shorter[-1][1]})')
        line += (f'; {len(shorter)} of {len(built.tasks)} tasks set a shorter limit of their own '
                 f'(task.toml [agent] timeout_sec): {which}')
    return line


def describe(built: scenario.Scenario, project: Project, replaced: bool) -> str:
    exam, limits = built.exam_settings, built.limits
    objects = [scenario.DELIVERED, *exam['compare']]
    if exam.get('without_model'):
        objects.append(scenario.WITHOUT_MODEL)
    runs = len(objects) * len(built.exam) * exam['repeats']
    most = runs * (1 + exam['invalid_reruns'])
    run, score = limits['run_seconds'], limits['score_seconds']
    hours = most * (run + 2 * score) / 3600
    return '\n'.join([
        *([proposal(project.proposed)] if project.proposed else []),
        f'scenario: {project.scenario} ({"rebuilt" if replaced else "new"})',
        f'state:    {project.state}',
        *([f'harness:  {project.solver_harness}'] if project.solver_harness is not None else []),
        f'tasks:    {len(built.practice)} practice, {len(built.exam)} exam',
        f'time:     {solver_time(built, project)}',
        f'exam:     {len(objects)} objects ({", ".join(objects)}) x {len(built.exam)} exam tasks'
        f' x {exam["repeats"]} repeats = {runs} runs',
        f'          with up to {exam["invalid_reruns"]} reruns of each invalid run: at most {most} runs,',
        f'          at most {hours:.1f} hours by the time limits one run at a time '
        f'({run:g} s run + {score:g} s score + {score:g} s invalid check each;',
        f'          parallel_runs = {limits["parallel_runs"]}); the exam may be held {exam["uses"]} time(s)',
        'next:     hb-host check'])
