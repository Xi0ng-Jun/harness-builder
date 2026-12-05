"""Stage packaged Harbor commands, a product adapter, and an isolated local split."""
from __future__ import annotations

from hashlib import file_digest
import json
from pathlib import Path
import shutil
from tempfile import TemporaryDirectory
import tomllib

from . import bank, runtime, scenario
from .harbor.files.artifacts import declared
from .harbor.files.job import outputs
from .project import Project, Site, check_material, check_project_paths, load_site, protected_paths
from .project_paths import (ConfigError, disjoint, package_extra, plain_path, publish, require_dir,
                            tree_entries, vacant)

PACKAGE = Path(__file__).parent
PROTECTED = 'project_protected_paths'
CONFIGURED_STATE = 'configured_state'


def is_generated(scene) -> bool:
    return (Path(scene) / 'site.json').is_file() and bool(_protected_paths(scene))


def _site_data(scene) -> dict:
    path = Path(scene) / 'site.json'
    if not path.is_file():
        return {}
    try:
        data = json.loads(path.read_bytes())
        return data if isinstance(data, dict) else {}
    except ValueError:
        return {}  # Existing hand-written scenarios need not use setup's site.json.


def _protected_paths(scene) -> tuple[Path, ...]:
    rows = _site_data(scene).get(PROTECTED, ())
    return tuple(Path(row) for row in rows)


def check_active_paths(project: Project | None, scene, state) -> None:
    scene = plain_path(Path.cwd(), scene, 'scenario')
    state = plain_path(Path.cwd(), state, 'state')
    disjoint(scene, state, 'scenario and state')
    roots = list(_protected_paths(scene))
    if project:
        roots.extend((project.path, project.path.with_name('site.toml'), project.task_root,
                      *project.materials))
        if project.task_bank is not None:
            roots.append(project.task_bank)
    for other in roots:
        disjoint(scene, other, 'scenario and project inputs')
        disjoint(state, other, 'state and project inputs')


def check_materials(paths, project, scene, state, *, site_path=None, allow_file=False):
    site = load_site(site_path) if site_path else None
    configured_state = _site_data(scene).get(CONFIGURED_STATE)
    protected = (plain_path(Path.cwd(), scene, 'scenario'), plain_path(Path.cwd(), state, 'state'),
                 Path(configured_state) if configured_state else None, *_protected_paths(scene))
    result = []
    for path in paths:
        checked = check_material(path, project, site, *protected, allow_file=allow_file)
        if checked not in result:
            for other in result:
                disjoint(checked, other, 'public materials')
            result.append(checked)
    return tuple(result)


def _harbor_command(harbor: str) -> str:
    executable = shutil.which(harbor)
    return str(Path(executable).absolute()) if executable is not None else harbor


def _json(path: Path, data: dict) -> None:
    path.write_text(json.dumps(data, indent=2, allow_nan=False) + '\n', encoding='utf-8')


def _ignore(_folder, names):
    return [name for name in names if package_extra(name)]


def _copy_tasks(project: Project, stage: Path, site_data: dict) -> list[dict]:
    tasks = []
    instruction_sides = {}
    private, public = stage / 'tasks', stage / 'practice'
    private.mkdir(mode=0o700)
    public.mkdir()
    for side, ids in project.split.items():
        for tid in ids:
            label = f'task {tid}'
            src = plain_path(project.root, project.task_source(side, tid), label)
            require_dir(src, label)
            # No ancestor or nested links (including hard links) into private or unrelated data.
            for _ in tree_entries(src, label, reject_credentials=True):
                pass
            dst = private / tid
            # The task's build context and verifier fixtures are experiment inputs.
            # Package-data filtering applies only to our own staged adapter files.
            shutil.copytree(src, dst, symlinks=True)
            for _ in tree_entries(dst, label, reject_credentials=True):
                pass
            instruction = dst / 'instruction.md'
            try:
                if not instruction.is_file():
                    raise OSError('missing instruction.md')
                spec = tomllib.loads((dst / 'task.toml').read_text(encoding='utf-8'))
                opts = {} if project.exam_group and side == 'practice' else site_data
                declared(outputs(opts, spec)[0])
            except (OSError, ValueError) as e:
                if type(e) is ValueError:  # adapter's artifact diagnostic, not the TOML input
                    raise ConfigError(f'{label}: {e}') from None
                raise ConfigError(f'{label}: requires instruction.md and valid task.toml') from None
            # Compare the staged bytes, not paths or IDs: identical prompts can
            # otherwise leak an exam question under another name.
            with instruction.open('rb') as stream:
                digest = file_digest(stream, 'sha256').digest()
            if instruction_sides.setdefault(digest, side) != side:
                raise ConfigError(f'{label}: identical instruction.md across practice and exam')
            row = {'id': tid, 'group': project.groups[tid]}
            if side == 'practice':
                folder = public / tid
                folder.mkdir()
                shutil.copyfile(instruction, folder / 'instruction.md')
                row['files'] = folder.relative_to(stage).as_posix()
            tasks.append(row)
    return tasks


def estimate(s: scenario.Scenario) -> dict:
    exam = s.exam_settings
    objects = [scenario.DELIVERED, *exam['compare']]
    if exam.get('without_model'):
        objects.append(scenario.WITHOUT_MODEL)
    slots = len(s.exam) * len(objects) * exam['repeats']
    maximum = slots * (1 + exam['invalid_reruns'])
    per_attempt = s.limits['run_seconds'] + 2 * s.limits['score_seconds']
    return {'practice_tasks': len(s.practice), 'exam_tasks': len(s.exam),
            'exam': {'objects': objects, 'repeats': exam['repeats'], 'uses_limit': exam['uses'],
                     'invalid_reruns_per_slot': exam['invalid_reruns'],
                     'slots_per_exam': slots, 'attempts_per_exam_upper_bound': maximum,
                     'attempts_all_exams_upper_bound': maximum * exam['uses'],
                     'command_timeout_sum_seconds_per_exam_at_max_attempts': maximum * per_attempt,
                     'command_timeout_sum_seconds_all_exams_at_max_attempts': (
                         maximum * per_attempt * exam['uses'])},
            'limits': {'run_seconds': s.limits['run_seconds'], 'score_seconds': s.limits['score_seconds'],
                       'invalid_seconds': s.limits['score_seconds'],
                       'enter_seconds': s.limits['enter_seconds'], 'dev_seconds': s.limits['dev_seconds'],
                       'parallel_runs': s.limits['parallel_runs']},
            'development_attempts': 'unknown (researcher/agent driven)',
            'timing_note': 'Serial run + score + invalid command timeouts only; not a wall-clock '
                           'guarantee. Excludes setup, process termination grace and other overhead.'}


def setup(project: Project, site: Site) -> dict:
    dest = project.scenario
    vacant(dest, 'setup')
    check_project_paths(project, site)
    require_dir(project.task_root, 'tasks.path')
    if site.adapter['reserve_seconds'] >= project.limits['run_seconds']:
        raise ConfigError('site.toml reserve_seconds must leave time within solver.hours_per_task')
    solver, developer = project.solver_product, project.developer_product
    installed = {name: runtime.require_installed(site.runtime_store, site.products, name)
                 for name in dict.fromkeys((solver, developer))}
    if any(c in str(path) for path in installed.values() for c in ':$'):
        raise ConfigError('runtime_store contains characters not supported by Docker Compose mounts')
    with TemporaryDirectory(prefix='.hb-setup-', dir=project.root) as scratch:
        stage = Path(scratch) / 'scenario'
        shutil.copytree(PACKAGE / 'harbor' / 'files', stage, ignore=_ignore, symlinks=True)
        # Built-in resources are trusted package files; never read a linked-in file.
        for _ in tree_entries(stage, 'packaged Harbor adapter', reject_credentials=True):
            pass
        stage.chmod(0o700)
        desc = runtime.descriptor(solver)
        product = runtime.descriptor_dir(solver)
        for path in ('product.json', desc['launcher'], desc['harness']):
            plain_path(product, path, 'packaged product')
        for _ in tree_entries(product / desc['harness'], 'packaged harness', skip=package_extra,
                              reject_credentials=True):
            pass
        shutil.copyfile(product / 'product.json', stage / 'product.json')
        shutil.copyfile(product / desc['launcher'], stage / 'launch.py')
        shutil.copytree(product / desc['harness'], stage / 'harness', ignore=_ignore, symlinks=True)
        # Some wheel installers materialize package data without any executable bits.
        (stage / 'harness' / scenario.START_NAME).chmod(0o755)
        site_data = {**site.adapter, **project.task_options, 'tasks_dir': 'tasks',
                     'harbor': _harbor_command(site.harbor),
                     'product_runtime': str(installed[solver]),
                     'product_runtime_sha256': site.products[solver].sha256,
                     'project_sha256': project.sha256, 'site_sha256': site.sha256,
                     CONFIGURED_STATE: str(project.state),
                     PROTECTED: [str(path) for path in protected_paths(project, site)
                                 if path not in (project.scenario, project.state)]}
        if project.manifest_sha256:
            site_data['task_manifest_sha256'] = project.manifest_sha256
        tasks = _copy_tasks(project, stage, site_data)
        dev = {**site.developer, 'product_runtime': str(installed[developer]),
               'product_runtime_sha256': site.products[developer].sha256}
        cfg = {'tasks': tasks, 'split': project.split,
               'commands': {cmd: ['python3', '-B', f'{cmd}.py']
                            for cmd in (*scenario.COMMANDS, *scenario.OPTIONAL_COMMANDS)},
               'score': {'file': 'score.json', 'key': 'score'}, 'initial_harness': 'harness',
               'limits': project.limits, 'models': {'url_host': 'host.docker.internal', **site.models, **project.models},
               'developer': dev, 'solver_settings': project.settings, 'exam': project.exam}
        _json(stage / 'site.json', site_data)
        _json(stage / scenario.CONFIG_NAME, cfg)
        loaded = scenario.load(stage)
        loaded.compare_folder('baseline')
        summary = estimate(loaded)
        if project.exam_group:
            warning = bank.publish_use(project, stage)
            if warning:
                summary['bank_warning'] = warning
        else:
            publish(stage, dest, 'setup')
    return {'project': project.name, 'scenario': str(dest), 'state': str(project.state), **summary}
