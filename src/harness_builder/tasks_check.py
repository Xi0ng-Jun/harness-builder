"""Read-only preflight for the single-step Linux Harbor task layout.

This is not Harbor's loader and does not establish that an image builds, a
script works, a reward is meaningful, or a product can run in the environment.
"""
from __future__ import annotations

from contextlib import contextmanager
from hashlib import sha256
import math
import os
from pathlib import Path, PurePosixPath
import stat
import tomllib

from . import project, scenario
from .harbor.files.artifacts import declared
from .harbor.files.job import outputs

_NOT_RUN = dict.fromkeys(('qualified', 'oracle', 'nop', 'native_score_replay', 'product_launch'), 'not_run')
_TEXT_LIMIT = 8 * 1024 * 1024
_DIR = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW


class _Unsafe(ValueError):
    pass


@contextmanager
def _directory(path, parent=None):
    fd = os.open(path, _DIR, dir_fd=parent)
    try:
        yield fd
    finally:
        os.close(fd)


@contextmanager
def _absolute_dir(path: Path):
    # Pin each ancestor rather than following path replacements during the walk.
    fd = os.open(path.anchor, _DIR)
    try:
        for part in path.parts[1:]:
            child = os.open(part, _DIR, dir_fd=fd)
            os.close(fd)
            fd = child
        yield fd
    finally:
        os.close(fd)


def credential_file(name):
    return (name in {'.env', '.envrc', '.npmrc', '.netrc', '.git-credentials', '.ssh',
                     'id_rsa', 'id_ed25519'} or (name.startswith('.env.') and name not in {'.env.example', '.env.sample', '.env.template'}))


def _regular(info):
    return stat.S_ISREG(info.st_mode) and info.st_nlink == 1


def _scan(fd):
    """Inspect entry metadata before any content reads. Never log private names."""
    for name in os.listdir(fd):
        if credential_file(name):
            raise _Unsafe('credential files are not allowed in a task tree')
        info = os.stat(name, dir_fd=fd, follow_symlinks=False)
        if stat.S_ISDIR(info.st_mode):
            with _directory(name, fd) as child:
                _scan(child)
        elif not _regular(info):
            raise _Unsafe('task tree contains a symbolic link, hard link or special file')


def _issue(issues, field, message):
    issues.append({'field': field, 'message': message})


def _text(fd, relative, issues, *, required=True):
    path = PurePosixPath(relative)
    try:
        with _directory(path.parent.as_posix(), fd) as folder:
            info = os.stat(path.name, dir_fd=folder, follow_symlinks=False)
            if not _regular(info):
                raise _Unsafe('expected a singly linked regular file')
            handle = os.open(path.name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK,
                             dir_fd=folder)
            with os.fdopen(handle, 'rb') as f:
                current = os.fstat(f.fileno())
                if not _regular(current) or not os.path.samestat(info, current):
                    raise _Unsafe('expected an unchanged, singly linked regular file')
                data = f.read(_TEXT_LIMIT + 1)
            if len(data) > _TEXT_LIMIT:
                raise _Unsafe('text file exceeds the 8 MiB preflight limit')
            text = data.decode('utf-8')
            if not text.strip() or '\0' in text:
                raise _Unsafe('expected non-empty text without NUL bytes')
            return text
    except FileNotFoundError:
        if required:
            _issue(issues, relative, 'required file is missing')
    except UnicodeError:
        _issue(issues, relative, 'expected UTF-8 text')
    except _Unsafe as e:
        _issue(issues, relative, str(e))  # only fixed, trusted messages
    except OSError:
        _issue(issues, relative, 'cannot safely read this file')
    return None


def _file(fd, relative, issues, *, required=True):
    """Check a conventional file without opening any script or build input."""
    path = PurePosixPath(relative)
    try:
        with _directory(path.parent.as_posix(), fd) as folder:
            info = os.stat(path.name, dir_fd=folder, follow_symlinks=False)
        if _regular(info) and info.st_size:
            return 'present'
        _issue(issues, relative, 'expected a non-empty, singly linked regular file')
    except FileNotFoundError:
        if required:
            _issue(issues, relative, 'required file is missing')
        return 'missing'
    except OSError:
        _issue(issues, relative, 'cannot safely inspect this file')
    return 'invalid'


def _string(value):
    return isinstance(value, str) and bool(value.strip()) and '\0' not in value


def _positive(value):
    return ((type(value) is int and 0 < value < 2**63)
            or (type(value) is float and math.isfinite(value) and value > 0))


def _section(spec, name, issues, prefix=''):
    value = spec.get(name, {})
    if not isinstance(value, dict):
        _issue(issues, prefix + name, 'expected a TOML table')
        return {}
    return value


def _phase(cfg, label, issues):
    if 'timeout_sec' in cfg and not _positive(cfg['timeout_sec']):
        _issue(issues, label + '.timeout_sec', 'expected a positive finite number of seconds')
    if 'user' in cfg:
        user = cfg['user']
        if not (_string(user) or (type(user) is int and user >= 0)):
            _issue(issues, label + '.user', 'expected a non-empty username or a non-negative UID')


def _env_vars(cfg, label, issues):
    if 'env' in cfg and (not isinstance(cfg['env'], dict) or not all(
            project.ENV_VAR.fullmatch(k) and isinstance(v, str) and '\0' not in v
            for k, v in cfg['env'].items())):
        _issue(issues, label + '.env', 'expected a table of environment variable names and string values')


def _environment(cfg, label, issues):
    target_os = cfg.get('os', 'linux')
    if not isinstance(target_os, str) or target_os.lower() != 'linux':
        _issue(issues, label + '.os', 'only Linux task environments are supported')
    for key in ('cpus', 'memory_mb', 'storage_mb', 'gpus'):
        if key in cfg:
            val = cfg[key]
            if type(val) is not int or not (int(key != 'gpus') <= val < 2**63):
                _issue(issues, label + '.' + key, 'invalid integer resource count')
    if 'build_timeout_sec' in cfg and not _positive(cfg['build_timeout_sec']):
        _issue(issues, label + '.build_timeout_sec', 'expected a positive finite number of seconds')
    image = cfg.get('docker_image')
    if 'docker_image' in cfg and (not _string(image) or any(c.isspace() for c in image)):
        _issue(issues, label + '.docker_image', 'expected a non-empty image reference without whitespace')
        image = None
    _env_vars(cfg, label, issues)
    return image is not None


def _outputs(spec, options, issues):
    if 'artifacts' in spec and not isinstance(spec['artifacts'], list):
        _issue(issues, 'artifacts', 'expected an array of artifact paths or tables')
        return
    entries, _ = outputs(options, spec)
    if not entries:
        _issue(issues, 'artifacts', 'declare submission outputs in task.toml or project task options; defaults.toml is not inherited')
        return

    shape_ok = True
    destinations = [PurePosixPath('manifest.json'), PurePosixPath('artifacts')]
    for idx, item in enumerate(entries):
        field = f'artifacts[{idx}]'
        if isinstance(item, dict):
            if not _string(item.get('source')):
                _issue(issues, field + '.source', 'expected a non-empty container path')
                shape_ok = False
            if 'service' in item and item['service'] != 'main':
                _issue(issues, field + '.service', 'only artifacts from the main container are supported')
                shape_ok = False
            if 'exclude' in item and (not isinstance(item['exclude'], list)
                                      or not all(_string(p) for p in item['exclude'])):
                _issue(issues, field + '.exclude', 'expected an array of non-empty patterns')
            dest = item.get('destination')
            if dest == '':  # Harbor normalizes empty destination to the default placement.
                dest = None
            if dest is not None and (not _string(dest) or '\\' in dest):
                _issue(issues, field + '.destination', 'expected a relative POSIX destination')
                continue
            source = item.get('source')
        else:
            source, dest = item, None
            if not _string(item):
                _issue(issues, field, 'expected a non-empty container path or an artifact table')
                shape_ok = False
        path = PurePosixPath(dest or source.lstrip('/')) if _string(dest or source) else None
        if path is None:
            continue
        if path.is_absolute() or not path.parts or '..' in path.parts or any(
                path == other or path in other.parents or other in path.parents for other in destinations):
            _issue(issues, field, 'artifact download destination is unsafe, reserved or overlaps another download')
        else:
            destinations.append(path)
    if shape_ok:
        try:
            declared(entries)
        except ValueError:
            # The adapter diagnostic can interpolate paths defined in private task TOML.
            _issue(issues, 'artifacts', 'use distinct, non-overlapping absolute Linux submission paths outside /logs')


def _validate(fd, config, row):
    issues = row['issues']
    text = _text(fd, 'instruction.md', issues)
    if text is not None:
        row['_instruction_digest'] = sha256(text.encode('utf-8')).digest()
    if row['reference']['kind'] == 'oracle':
        row['reference']['script'] = _file(fd, 'solution/solve.sh', issues)

    choices = [name for name in ('Dockerfile', 'docker-compose.yaml')
               if _file(fd, 'environment/' + name, issues, required=False) == 'present']
    row['environment_definitions'] = choices
    text = _text(fd, 'task.toml', issues)
    spec = None
    if text is not None:
        try:
            spec = tomllib.loads(text)
        except (ValueError, RecursionError):
            _issue(issues, 'task.toml', 'invalid TOML; check syntax and nesting')
    if spec is None:
        row['verifier_script'] = _file(fd, 'tests/test.sh', issues)
        if not choices:
            _issue(issues, 'environment', 'no local build definition; a prebuilt image could not be checked')
        return

    # Harbor uses the steps/ layout even if an explicit [[steps]] array has one entry.
    if spec.get('steps', []) != [] or 'multi_step_reward_strategy' in spec:
        _issue(issues, 'steps', 'use the single-step layout with instruction.md at the task root')
    for field in ('version', 'schema_version', 'source'):
        if field in spec and not _string(spec[field]):
            _issue(issues, field, 'expected a non-empty string')
    for field in ('task', 'metadata'):
        _section(spec, field, issues)
    agent = _section(spec, 'agent', issues)
    verifier = _section(spec, 'verifier', issues)
    env = _section(spec, 'environment', issues)
    solution = _section(spec, 'solution', issues)
    _phase(agent, 'agent', issues)
    _phase(verifier, 'verifier', issues)
    _env_vars(solution, 'solution', issues)
    _env_vars(verifier, 'verifier', issues)
    prebuilt = _environment(env, 'environment', issues)
    opts = {} if config.exam_group and row['split'] == 'practice' else config.task_options
    _outputs(spec, opts, issues)

    if prebuilt:
        choices.append('prebuilt_image')
    if not choices:
        _issue(issues, 'environment', 'requires environment/Dockerfile, environment/docker-compose.yaml or environment.docker_image')

    mode = verifier.get('environment_mode', 'separate' if 'environment' in verifier else 'shared')
    verifier_prebuilt = _environment(_section(verifier, 'environment', issues, 'verifier.'),
                                     'verifier.environment', issues)
    if mode not in ('shared', 'separate'):
        _issue(issues, 'verifier.environment_mode', 'expected shared or separate')
    elif mode == 'shared' and 'environment' in verifier:
        _issue(issues, 'verifier.environment_mode', 'shared mode cannot declare a separate verifier environment')
    else:
        row['verifier_mode'] = mode

    bundled = False
    if mode == 'separate':
        builds = [_file(fd, 'tests/' + name, issues, required=False)
                  for name in ('Dockerfile', 'docker-compose.yaml')]
        bundled = verifier_prebuilt or 'present' in builds
    # Harbor permits bundle-only tests in a separate verifier. Image contents
    # are never inspected, so do not report the container-side script as found.
    status = _file(fd, 'tests/test.sh', issues, required=not bundled)
    row['verifier_script'] = 'bundled_unverified' if bundled and status == 'missing' else status


def _row(config, side, task_id):
    kind = config.reference_kind(side)
    reference = {'kind': kind, 'status': 'not_run'}
    if kind == 'saved_artifact':
        reference['message'] = 'Runtime validation needs a known archived submission and its recorded score.'
    return {'id': task_id, 'split': side, 'issues': [], 'reference': reference, **_NOT_RUN}


def _task(config, root, side, task_id):
    row = _row(config, side, task_id)
    issues = row['issues']
    try:
        with _directory(task_id, root) as fd:
            _scan(fd)
            _validate(fd, config, row)
    except FileNotFoundError:
        _issue(issues, 'task', 'selected task directory is missing or changed during preflight')
    except _Unsafe as e:
        _issue(issues, 'task', str(e))
    except (OSError, RecursionError):
        _issue(issues, 'task', 'cannot safely inspect the selected task tree')
    row['static_ok'] = not issues
    return row


def _project_issue(exc):
    # The existing loader uses unstructured exceptions with potentially private
    # values. Classify stable diagnostics; never echo the exception itself.
    if isinstance(exc, project.ConfigError):
        message = str(exc)
        if 'duplicate task id' in message:
            return 'tasks', 'duplicate task ID; select each task only once'
        if 'has tasks on both sides' in message:
            return 'tasks.groups', 'a group spans practice and exam; keep each group on one side'
        if ': proposed split not approved;' in message:
            return ('tasks.accepted_manifest_sha256',
                    'proposed split needs approval; review its families and license and pin its manifest hash')
        if message == 'tasks.accepted_manifest_sha256: packaged manifest has changed':
            return 'tasks.accepted_manifest_sha256', 'manifest hash changed; review and re-pin the packaged split'
        if message.startswith('tasks.taskset:'):
            return 'tasks.taskset', 'choose a valid, packaged task set'
        for field in ('practice', 'exam', 'groups', 'path'):
            if message.startswith('tasks.' + field + ':') or f'[tasks] {field}' in message:
                return 'tasks.' + field, 'invalid selection, group mapping or task root path'
        if 'TOML syntax error' in message or 'not UTF-8 text' in message:
            return 'project.toml', 'invalid UTF-8 or TOML syntax'
        if 'cannot read it' in message:
            return 'project.toml', 'configuration file is missing or unreadable'
    return 'project.toml', 'invalid or unsafe project configuration; check required fields and local paths'


def run(*, site_path=None) -> dict:
    """Load the current project and report on every selected task without executing it."""
    report = {'mode': 'static', 'static_ok': False, 'issues': [], 'tasks': [], **_NOT_RUN}
    try:
        config = project.load_project(site_path=site_path)
    except (project.ConfigError, scenario.ScenarioError, OSError, ValueError, OverflowError, RecursionError) as exc:
        _issue(report['issues'], *_project_issue(exc))
        return report
    if config.manifest_sha256 is not None:
        report['manifest_sha256'] = config.manifest_sha256
    for side in ('practice', 'exam'):
        try:
            root_path = config.task_source(side, config.split[side][0]).parent
            with _absolute_dir(root_path) as root:
                report['tasks'].extend(_task(config, root, side, tid) for tid in config.split[side])
        except OSError:
            for task_id in config.split[side]:
                row = _row(config, side, task_id)
                _issue(row['issues'], 'tasks.path', 'cannot open a safe task root directory')
                row['static_ok'] = False
                report['tasks'].append(row)
    by_prompt = {}
    for row in report['tasks']:
        digest = row.pop('_instruction_digest', None)
        if digest is not None:
            by_prompt.setdefault(digest, []).append(row)
    for rows in by_prompt.values():
        if len({row['split'] for row in rows}) > 1:
            for row in rows:
                _issue(row['issues'], 'instruction.md', 'identical instruction.md across practice and exam')
                row['static_ok'] = False
    report['static_ok'] = bool(report['tasks']) and all(row['static_ok'] for row in report['tasks'])
    return report
