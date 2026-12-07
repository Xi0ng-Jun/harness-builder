"""Assemble the scenario directory from project.toml and site.toml; run again to rebuild it."""
from __future__ import annotations

from hashlib import sha256
import json
import os
from pathlib import Path
import shutil
from tempfile import TemporaryDirectory
import tomllib

from . import bank, runtime, scenario, split_lock, task_toml
from .harbor.files.artifacts import declared
from .harbor.files.job import outputs
from .harness_repo import tree_hash
from .project import Project, Site
from .project_paths import ConfigError
from .state import holder
from .task_catalog import proposal

PACKAGE = Path(__file__).parent
MARK = 'generated_by'  # site.json key: this scenario directory was made by setup
PRIVATE = ('tests', 'solution')  # the parts of a practice task the developer agent does not get
_ignore = shutil.ignore_patterns('__pycache__', '*.pyc', '*.pyo')


def site_data(scene) -> dict:
    try:
        data = json.loads((Path(scene) / 'site.json').read_bytes())
    except (OSError, ValueError):
        return {}
    return data if isinstance(data, dict) else {}


def is_generated(scene) -> bool:
    return site_data(scene).get(MARK) == 'hb-host setup'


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
    held = holder(project.state)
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


def setup(project: Project, site: Site) -> tuple[scenario.Scenario, bool]:
    """Build the scenario next to its destination, then put it in place.

    Returns the scenario as built and whether an earlier one was replaced.
    """
    dest = project.scenario
    replacing = _replaceable(dest)
    if not project.task_root.is_dir():
        raise ConfigError(f'project.toml [tasks] path: folder {project.task_root} not found')
    for path in project.materials:
        if not path.exists():
            raise ConfigError(f'project.toml [materials] paths: {path} not found')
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
    # The developer side is always the built-in Claude Code.
    for name, where in ((solver, product), (developer, runtime.built_in(developer))):
        problem = runtime.problem(site.products[name], where)
        if problem:
            raise ConfigError(f'{site.path} [products.{name}] path: {problem}')
    runtimes = {name: site.products[name] for name in (solver, developer)}
    for label, path in [*((f'{site.path} [products.{n}] path', p) for n, p in runtimes.items()),
                        ('scenario directory', dest), ('project.toml state', project.state)]:
        if ':' in str(path) or '$' in str(path):
            raise ConfigError(f'{label} {path}: contains ":" or "$", which a Docker Compose '
                              'mount cannot express; move or rename it')
    hashes = {name: tree_hash(path) for name, path in runtimes.items()}
    with TemporaryDirectory(prefix='.hb-setup-', dir=dest.parent) as scratch:
        stage = Path(scratch) / 'scenario'
        shutil.copytree(PACKAGE / 'harbor' / 'files', stage, ignore=_ignore)
        shutil.copyfile(product / 'product.json', stage / 'product.json')
        shutil.copyfile(product / desc['launcher'], stage / 'launch.py')
        shutil.copytree(product / desc['harness'], stage / 'harness', ignore=_ignore)
        # Some wheel installers materialize package data without any executable bits.
        (stage / 'harness' / scenario.START_NAME).chmod(0o755)
        site_json = {**site.adapter, **project.task_options, 'tasks_dir': 'tasks',
                     'harbor': shutil.which(site.harbor) or site.harbor,
                     'product': solver, 'product_runtime': str(runtimes[solver]),
                     'product_runtime_sha256': hashes[solver],
                     'product_adapter': str(product), 'product_adapter_sha256': tree_hash(product),
                     'project_sha256': project.sha256, 'site_sha256': site.sha256,
                     MARK: 'hb-host setup'}
        if project.manifest_sha256:
            site_json['task_manifest_sha256'] = project.manifest_sha256
        tasks = _copy_tasks(project, stage, site_json)
        dev = {k: v for k, v in site.developer.items() if k != 'args'}
        dev.update(command=[runtime.descriptor(runtime.built_in(developer))['version_command'][0],
                            *site.developer.get('args', [])],
                   product_runtime=str(runtimes[developer]),
                   product_runtime_sha256=hashes[developer])
        cfg = {'tasks': tasks, 'split': project.split,
               'commands': {cmd: ['python3', '-B', f'{cmd}.py']
                            for cmd in (*scenario.COMMANDS, *scenario.OPTIONAL_COMMANDS)},
               'score': {'file': 'score.json', 'key': 'score'}, 'initial_harness': 'harness',
               'limits': project.limits,
               'models': {'url_host': 'host.docker.internal', **site.models, **project.models},
               'developer': dev, 'solver_settings': project.settings, 'exam': project.exam}
        _json(stage / 'site.json', site_json)
        _json(stage / scenario.CONFIG_NAME, cfg)
        built = scenario.load(stage)
        built.compare_folder('baseline')
        _fits_state(project, built)
        if replacing:
            os.rename(dest, Path(scratch) / 'old')  # deleted with the scratch folder
        os.rename(stage, dest)
    if project.exam_group:
        bank.record_use(project)
    return built, replacing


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
        f'tasks:    {len(built.practice)} practice, {len(built.exam)} exam',
        f'exam:     {len(objects)} objects ({", ".join(objects)}) x {len(built.exam)} exam tasks'
        f' x {exam["repeats"]} repeats = {runs} runs',
        f'          with up to {exam["invalid_reruns"]} reruns of each invalid run: at most {most} runs,',
        f'          at most {hours:.1f} hours by the time limits one run at a time '
        f'({run:g} s run + {score:g} s score + {score:g} s invalid check each;',
        f'          parallel_runs = {limits["parallel_runs"]}); the exam may be held {exam["uses"]} time(s)',
        'next:     hb-host check'])
