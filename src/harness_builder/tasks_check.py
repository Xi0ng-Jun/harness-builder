"""hb-host tasks check: can each task be used at all?

Reading looks only at what decides whether a task can be connected; Harbor checks the
rest of task.toml itself, and its errors show up with --run. --run runs each task in the
built scenario without a model (harbor/files/qualify.py, one task per call): the
reference, Harbor's nop, the reference's outputs scored again by score.py, and the
product started in the task image. Everything stays on the host with the researcher.
"""
from __future__ import annotations

from datetime import datetime, timezone
import filecmp
import json
import math
import os
from pathlib import Path
import sys
import tomllib

from . import project, scenario, setup, task_toml
from .harbor.files.artifacts import declared
from .harbor.files.job import HOST_ENV, outputs
from .project_paths import ConfigError, check_materials
from .task_catalog import proposal

STEPS = ('reference', 'nop', 'replay', 'product')
NO_NETWORK = ('task containers run without network, so a task that needs network or '
              'external services cannot be used')


def _table(spec, key):
    value = spec.get(key, {})
    return value if isinstance(value, dict) else {}


def read_task(config, side, tid) -> list[str]:
    """What keeps this task from being connected, one sentence per problem."""
    folder = config.task_source(side, tid)
    if not folder.is_dir():
        return [f'folder {folder} not found']
    problems = []
    try:
        if not (folder / 'instruction.md').read_bytes().strip():
            problems.append('instruction.md is empty')
    except OSError as e:
        problems.append(f'instruction.md: {e.strerror}')
    try:
        spec = tomllib.loads((folder / 'task.toml').read_text(encoding='utf-8'))
    except OSError as e:
        return problems + [f'task.toml: {e.strerror}']
    except (UnicodeError, tomllib.TOMLDecodeError) as e:
        return problems + [f'task.toml: {e}']
    try:
        spec, _ = task_toml.effective_spec(folder, spec)
    except ConfigError as e:
        return problems + [str(e)]
    env, verifier = _table(spec, 'environment'), _table(spec, 'verifier')
    if spec.get('steps'):
        problems.append('task.toml has steps; only single-step tasks (instruction.md in the '
                        'task folder) are supported')
    if str(env.get('os', 'linux')).lower() != 'linux':
        problems.append(f'task.toml [environment] os = {project.show(env["os"])}: '
                        'only Linux tasks are supported')
    entries, _ = outputs({} if config.exam_group and side == 'practice' else config.task_options, spec)
    if not entries:
        problems.append('task.toml: no artifacts declared; add artifacts = ["/path/of/the/answer"], '
                        'the container paths that are handed in and scored')
    else:
        try:
            declared(entries)
        except ValueError as e:
            problems.append(f'task.toml artifacts: {e}')
    if not ((folder / 'environment/Dockerfile').is_file()
            or (folder / 'environment/docker-compose.yaml').is_file() or env.get('docker_image')):
        problems.append('no environment/Dockerfile, environment/docker-compose.yaml or '
                        'task.toml [environment] docker_image; the task needs an image to run in')
    mode = verifier.get('environment_mode', 'separate' if 'environment' in verifier else 'shared')
    # A separate verifier environment may bring its own test script inside its image.
    own = mode == 'separate' and (_table(verifier, 'environment').get('docker_image') or any(
        (folder / 'tests' / name).is_file() for name in ('Dockerfile', 'docker-compose.yaml')))
    if not own and not (folder / 'tests/test.sh').is_file():
        problems.append('tests/test.sh not found; it is the verifier that scores the task')
    if config.reference_kind(side) == 'oracle' and not (folder / 'solution/solve.sh').is_file():
        problems.append("solution/solve.sh not found; this task set uses each task's own "
                        'solution as the reference')
    for label, section in (('environment', env), ('agent', _table(spec, 'agent')),
                           ('verifier', verifier),
                           ('verifier.environment', _table(verifier, 'environment'))):
        asks = [k for k in ('allow_internet', 'allowed_hosts', 'mcp_servers') if section.get(k)]
        if section.get('network_mode') not in (None, 'no-network'):
            asks.append('network_mode')
        problems += [f'task.toml [{label}] {k} = {project.show(section[k])}: {NO_NETWORK}'
                     for k in asks]
    return problems


def _clashes(config) -> dict[str, str]:
    """Tasks whose instruction.md is also on the other side, with the problem to report."""
    seen = {}
    for side in ('practice', 'exam'):
        for tid in config.split[side]:
            try:
                text = (config.task_source(side, tid) / 'instruction.md').read_bytes()
            except OSError:
                continue
            seen.setdefault(text, {}).setdefault(side, []).append(tid)
    result = {}
    for sides in seen.values():
        if len(sides) == 2:
            for side, ids in sides.items():
                other = 'exam' if side == 'practice' else 'practice'
                for tid in ids:
                    result[tid] = (f'instruction.md is the same as that of {other} task '
                                   f'{", ".join(sides[other])}; a task cannot be on both sides')
    return result


def read(config, names=()) -> list[dict]:
    """Rows {id, side, problems} for the named tasks, or all tasks of both sides."""
    sides = {tid: side for side in ('practice', 'exam') for tid in config.split[side]}
    unknown = [name for name in names if name not in sides]
    if unknown:
        raise ConfigError(f'{", ".join(unknown)}: not a task of this project; its tasks are '
                          f'listed in {config.path} [tasks]')
    clashes = _clashes(config)
    rows = []
    for tid in dict.fromkeys(names) or sides:
        problems = read_task(config, sides[tid], tid)
        if tid in clashes:
            problems.append(clashes[tid])
        rows.append({'id': tid, 'side': sides[tid], 'problems': problems})
    return rows


def _same_tree(a: Path, b: Path) -> bool:
    # Follows links, as the copy made by setup does.
    d = filecmp.dircmp(a, b, ignore=[])
    return (not (d.left_only or d.right_only or d.diff_files or d.funny_files)
            and all(_same_tree(a / sub, b / sub) for sub in d.common_dirs))


def _same_task(source: Path, staged: Path) -> bool:
    if task_toml.defaults_for(source) is None:
        return _same_tree(source, staged)
    try:
        spec = tomllib.loads((source / 'task.toml').read_text(encoding='utf-8'))
        _, expected = task_toml.effective_spec(source, spec)
        actual = (staged / 'task.toml').read_text(encoding='utf-8')
    except (OSError, UnicodeError, tomllib.TOMLDecodeError, ConfigError):
        return False
    if expected != actual:
        return False
    d = filecmp.dircmp(source, staged, ignore=[])
    return (not (d.left_only or d.right_only or d.funny_files)
            and not [name for name in d.diff_files if name != 'task.toml']
            and all(_same_tree(source / sub, staged / sub) for sub in d.common_dirs))


def _prepare(config, site, rows, out, reference, score):
    """Refuse at once what would make the run test something else; make the results folder."""
    scene = config.scenario
    data = setup.site_data(scene)
    if not setup.is_generated(scene):
        raise ConfigError(f'no scenario built by setup at {scene}; run hb-host setup first')
    if data.get('project_sha256') != config.sha256 or data.get('site_sha256') != site.sha256:
        raise ConfigError(f'{config.path} or {site.path} changed since the last setup; '
                          'run hb-host setup again')
    for row in rows:
        source = config.task_source(row['side'], row['id'])
        if not row['problems'] and not _same_task(source, scene / data['tasks_dir'] / row['id']):
            raise ConfigError(f'task {row["id"]}: {source} changed since the last setup; '
                              'run hb-host setup again')
    saved = [row for row in rows if config.reference_kind(row['side']) == 'saved_artifact']
    if reference is not None or score is not None:
        if reference is None or score is None:
            raise ConfigError('give --reference DIR and --score N together')
        if len(rows) != 1:
            raise ConfigError('--reference and --score are for one task; name exactly one TASK')
        if not saved:
            raise ConfigError(f'task {rows[0]["id"]} has its own reference solution '
                              '(solution/solve.sh); leave out --reference and --score')
        reference = Path(reference).expanduser().resolve()
        if not (reference / 'artifacts').is_dir():
            raise ConfigError(f'--reference {reference}: no artifacts/ folder in it; give a product '
                              'folder that holds the handed-in outputs under artifacts/')
        if not math.isfinite(score):
            raise ConfigError(f'--score {score}: give the score this product is known to get')
    else:
        for row in saved:
            row['problems'].append('not run: this task set has no reference solutions; check this '
                                   'task alone with --run --reference DIR --score N')
    if out is None:
        out = config.task_check / datetime.now(timezone.utc).strftime('%Y%m%dT%H%M%SZ')
    out = Path(out).expanduser().resolve()
    # It holds the reference outputs of exam tasks (rule 1).
    check_materials(config.materials, f'{config.path} [materials] paths',
                    [('the task check results', out)])
    out.mkdir(parents=True, exist_ok=True)
    if any(out.iterdir()):
        raise ConfigError(f'{out} is not empty; give --out a new or empty folder')
    return out, reference


def _run(config, out, row, reference, score):
    folder = out / row['id']
    folder.mkdir()
    env = {k: os.environ[k] for k in HOST_ENV if k in os.environ}
    env.update(HB_TASK=row['id'], HB_OUT=str(folder), PYTHONDONTWRITEBYTECODE='1')
    if reference is not None:
        env.update(HB_REFERENCE_PRODUCT=str(reference), HB_REFERENCE_SCORE=repr(score))
    # Each Harbor step inside has the scenario's own time limit.
    result = scenario.call([sys.executable, '-B', 'qualify.py'], cwd=config.scenario, env=env,
                           logs=folder, name='qualify', timeout=None)
    try:
        row.update(json.loads((folder / 'result.json').read_bytes()))
    except (OSError, ValueError):
        row.update(passed=False, step='start', log=str(result.stderr),
                   traceback=str(result.stderr),
                   error=f'qualify.py exited with status {result.exit_code} without a result'
                         + (f': {result.error}' if result.error else ''))


def _ok(row):
    return not row['problems'] and row.get('passed', True)


def _line(row, width, out=None):
    scores = '  '.join(f'{k} {row[k]}' for k in STEPS if k in row)
    if row['problems']:
        detail = '; '.join(row['problems'])
    elif row.get('passed') is False:
        error = ' '.join(row['error'].split())
        error = error if len(error) <= 200 else error[:197] + '...'
        log = Path(row['log'])
        detail = (f'{scores}  failed at {row["step"]}: {error} '
                  f'(see {log.relative_to(out) if log.is_relative_to(out) else log})').lstrip()
    else:
        detail = scores
    return f'{"ok" if _ok(row) else "PROBLEM":<9}{row["side"]:<10}{row["id"]:<{width + 2}}{detail}'.rstrip()


def check(ns) -> int:
    config = project.load_project(site_path=ns.site)
    if config.proposed:
        print(proposal(config.proposed))
    if not ns.run and (ns.out or ns.reference or ns.score is not None):
        raise ConfigError('--out, --reference and --score are used with --run')
    rows = read(config, ns.task)
    width = max(len(row['id']) for row in rows)
    out = None
    if ns.run:
        site = project.load_site(project.find_site(ns.site, config.root))
        out, reference = _prepare(config, site, rows, ns.out, ns.reference, ns.score)
        print(f'results: {out}', flush=True)
        started = datetime.now(timezone.utc).isoformat(timespec='seconds')
        for done, row in enumerate(rows, 1):
            if not row['problems']:
                _run(config, out, row, reference, ns.score)
            print(_line(row, width, out), flush=True)
            summary = {'project': str(config.path), 'scenario': str(config.scenario),
                       'started': started, 'reference': reference and str(reference),
                       'tasks': [dict(r, ok=_ok(r)) for r in rows[:done]]}
            (out / 'summary.json').write_text(json.dumps(summary, indent=2) + '\n')
    else:
        for row in rows:
            print(_line(row, width))
    bad = sum(not _ok(row) for row in rows)
    print(f'{len(rows)} tasks, {bad} with problems' + (f'; details in {out}' if out else ''))
    return 1 if bad else 0
