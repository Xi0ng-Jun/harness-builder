"""Load independent project and site inputs; no experiment defaults are implicit."""
from __future__ import annotations

from dataclasses import dataclass
from hashlib import sha256
import math
import os
from pathlib import Path
import re
import shutil
from tempfile import TemporaryDirectory
import tomllib
from urllib.parse import urlsplit

from . import runtime, scenario
from .gateway import CAP_KEYS, GatewayError, expand_env
from .project_paths import (ConfigError, credential_file, disjoint, plain_path, publish,
                            tree_entries, vacant)

PROJECT_NAME = 'project.toml'
SITE_NAME = 'site.toml'
NUMBER = (int, float)
IDENTIFIER = re.compile(r'[A-Za-z0-9][A-Za-z0-9._-]*')
ENV_VAR = re.compile(r'[A-Za-z_][A-Za-z0-9_]*')
TASK_OPTIONS = {'groups': dict, 'artifacts': list, 'build_args': dict, 'reward_key': str,
                'public_verifier_files': list}


def _is(value, kind):
    if kind is str:
        return isinstance(value, str) and bool(value.strip()) and '\0' not in value
    if kind == NUMBER:
        return type(value) is int or (type(value) is float and math.isfinite(value))
    return type(value) is kind


def _table(value, label, required, optional=None):
    optional = optional or {}
    if not isinstance(value, dict):
        raise ConfigError(f'{label}: expected a table')
    allowed = {**required, **optional}
    missing, unknown = required.keys() - value.keys(), value.keys() - allowed.keys()
    if unknown or missing:
        raise ConfigError(f'{label}: missing keys {sorted(missing)}; unknown keys {sorted(unknown)}')
    for key, entry in value.items():
        kind = allowed[key]
        if not _is(entry, kind):
            expected = 'finite number' if kind == NUMBER else kind.__name__
            raise ConfigError(f'{label}.{key}: expected {expected}')
    return value


def _strings(value, label, *, nonempty=False):
    if (nonempty and not value) or not all(_is(x, str) for x in value):
        raise ConfigError(f'{label}: expected an array of non-empty strings')
    return value


def _positive(value, label):
    if value <= 0 or (isinstance(value, float) and not math.isfinite(value)):
        raise ConfigError(f'{label}: must be positive and finite')
    return value


def _read(path):
    path = plain_path(Path.cwd(), path, 'configuration file')
    try:
        info = path.stat()
        if not path.is_file() or info.st_nlink != 1:
            raise ConfigError(f'{path}: expected a singly linked regular configuration file')
        raw = path.read_bytes()
        return path, tomllib.loads(raw.decode('utf-8')), sha256(raw).hexdigest()
    except OSError:
        raise ConfigError(f'{path}: cannot open configuration file') from None
    except (tomllib.TOMLDecodeError, UnicodeError):
        # The parser's diagnostic can contain the offending input (including a secret).
        raise ConfigError(f'{path}: invalid UTF-8 or TOML; check the configuration syntax') from None


@dataclass(frozen=True)
class Project:
    path: Path
    name: str
    state: Path
    task_root: Path
    materials: tuple[Path, ...]
    split: dict[str, list[str]]
    groups: dict[str, str]
    task_options: dict
    solver_product: str
    developer_product: str
    models: dict[str, str]
    settings: dict[str, str]
    limits: dict
    exam: dict
    check_reference: str = 'oracle'
    manifest_sha256: str | None = None
    exam_group: str | None = None
    task_bank: Path | None = None
    exam_root: Path | None = None
    sha256: str = ''

    def task_source(self, side: str, tid: str) -> Path:
        if tid not in self.split[side]:
            raise ConfigError('task source: not selected on this side')
        return (self.exam_root if side == 'exam' and self.exam_root else self.task_root) / tid

    def reference_kind(self, side: str) -> str:
        return 'oracle' if side == 'practice' and self.exam_group else self.check_reference

    @property
    def root(self) -> Path:
        return self.path.parent

    @property
    def scenario(self) -> Path:
        return self.root / 'scenario'


@dataclass(frozen=True)
class Site:
    path: Path
    harbor: str
    runtime_store: Path
    products: dict[str, runtime.Runtime]
    models: dict
    developer: dict
    adapter: dict
    task_bank: Path | None = None
    sha256: str = ''


def _split(tasks):
    split = {key: _strings(tasks[key], f'project.toml tasks.{key}', nonempty=True)
             for key in ('practice', 'exam')}
    if any(not IDENTIFIER.fullmatch(name) for names in split.values() for name in names):
        raise ConfigError('project.toml tasks: invalid task id; use letters, digits, ., _, -')
    all_ids = split['practice'] + split['exam']
    if len(all_ids) != len(set(all_ids)):
        raise ConfigError('project.toml tasks: duplicate task id')
    groups = tasks.get('groups', {})
    if groups.keys() - set(all_ids) or any(not _is(g, str) for g in groups.values()):
        raise ConfigError('project.toml tasks.groups: map selected task ids to non-empty strings')
    group = {name: groups.get(name, name) for name in all_ids}
    if {group[x] for x in split['practice']} & {group[x] for x in split['exam']}:
        raise ConfigError('project.toml tasks.groups: related tasks cannot be on both sides')
    return split, group


def _task_options(tasks):
    options = {k: tasks[k] for k in TASK_OPTIONS.keys() - {'groups'} if k in tasks}
    label = 'project.toml tasks'
    if 'build_args' in options and not all(_is(x, str) and type(y) is str and '\0' not in y
                                           for x, y in options['build_args'].items()):
        raise ConfigError(f'{label}.build_args: expected a string-to-string table')
    if 'public_verifier_files' in options:
        paths = _strings(options['public_verifier_files'], f'{label}.public_verifier_files')
        if (len(paths) != len(set(paths)) or any(
                Path(x).is_absolute() or '..' in Path(x).parts or str(Path(x)) != x or x == '.'
                for x in paths)):
            raise ConfigError(f'{label}.public_verifier_files: expected unique relative file paths')
    if 'artifacts' in options:
        from .harbor.files.artifacts import declared
        for item in options['artifacts']:
            if isinstance(item, dict):
                _table(item, f'{label}.artifacts', {'source': str},
                       {'destination': str, 'exclude': list, 'service': str})
                if 'exclude' in item:
                    _strings(item['exclude'], f'{label}.artifacts.exclude')
            elif not _is(item, str):
                raise ConfigError(f'{label}.artifacts: expected strings or artifact tables')
        try:
            declared(options['artifacts'])
        except ValueError as e:
            raise ConfigError(f'{label}.artifacts: {e}') from None
    return options


def _solver_settings(solver):
    accepted = runtime.descriptor(solver['product'])['settings']
    result = {}
    for key, value in solver['settings'].items():
        spec = accepted.get(key)
        if spec is None:
            raise ConfigError('project.toml solver.settings: setting is not supported by this product')
        if 'values' in spec and type(value) is str and value in spec['values']:
            result[key] = value
        elif spec.get('type') == 'positive_integer' and type(value) is int and value > 0:
            result[key] = str(value)
        else:
            raise ConfigError(f'project.toml solver.settings.{key}: invalid value for this product')
    return result


def load_project(path=PROJECT_NAME, *, site_path=None) -> Project:
    path, data, digest = _read(path)
    label = 'project.toml'
    _table(data, label, {'name': str, 'state': str, 'tasks': dict, 'materials': dict, 'solver': dict,
                        'developer': dict, 'limits': dict, 'exam': dict})
    if not IDENTIFIER.fullmatch(data['name']):
        raise ConfigError(f'{label}.name: expected a name using letters, digits, ., _, -')
    tasks = data['tasks']
    reference, manifest_sha256 = 'oracle', None
    exam_group = tasks.get('exam_group')
    site = bank = exam_root = None
    if 'exam_group' in tasks:
        from .task_catalog import bank_group
        _table(tasks, f'{label}.tasks', {'path': str, 'practice': list, 'exam_group': str},
               {'groups': dict})
        name, members, manifest, manifest_sha256 = bank_group(exam_group)
        practice = _strings(tasks['practice'], 'project.toml tasks.practice', nonempty=True)
        own = tasks.get('groups', {})
        if own.keys() - set(practice):
            raise ConfigError('tasks.groups: only custom practice groups may be assigned')
        groups = {tid: manifest['groups'][tid] for tid in members}
        # A known ID keeps its established family, even when supplied locally.
        for tid in practice:
            known = manifest['groups'].get(tid)
            if known and tid in own and own[tid] != known:
                raise ConfigError('tasks.groups: cannot override an established task family')
            groups[tid] = known or own.get(tid, tid)
        tasks = {'path': tasks['path'], 'practice': practice, 'exam': members, 'groups': groups,
                 'artifacts': manifest['options']['artifacts']}
        reference = manifest['reference']
        site = load_site(site_path or path.parent / SITE_NAME)
        bank = site.task_bank
        if bank is None:
            raise ConfigError('site.toml task_bank: required for tasks.exam_group')
        exam_root = plain_path(bank, name, 'tasks.exam_group')
    elif 'taskset' in tasks:
        from .task_catalog import expand
        tasks, reference, manifest_sha256 = expand(tasks)
    elif any(isinstance(tasks.get(k), str) for k in ('practice', 'exam')):
        raise ConfigError(f'{label}.tasks: named task sets require taskset; otherwise use task id arrays')
    _table(tasks, f'{label}.tasks', {'path': str, 'practice': list, 'exam': list}, TASK_OPTIONS)
    split, groups = _split(tasks)
    materials = _table(data['materials'], f'{label}.materials', {'paths': list})['paths']
    solver = _table(data['solver'], f'{label}.solver',
                    {'product': str, 'model': str, 'hours_per_task': NUMBER, 'settings': dict})
    dev = _table(data['developer'], f'{label}.developer',
                 {'product': str, 'model': str, 'hours': NUMBER, 'requests': int})
    if dev['product'] != 'claude-code':
        raise ConfigError(f'{label}.developer.product: only claude-code is supported')
    limits = _table(data['limits'], f'{label}.limits',
                    {'score_seconds': NUMBER, 'enter_seconds': NUMBER, 'parallel_runs': int,
                     'run_budget': dict})
    _table(limits['run_budget'], f'{label}.limits.run_budget', {}, dict.fromkeys(CAP_KEYS, int))
    limits = scenario.check_limits({**limits,
        'run_seconds': _positive(solver['hours_per_task'] * 3600, f'{label}.solver.hours_per_task'),
        'dev_seconds': _positive(dev['hours'] * 3600, f'{label}.developer.hours'),
        'dev_budget': {'requests': dev['requests']}})
    exam = _table(data['exam'], f'{label}.exam',
                  {'repeats': int, 'aggregate': str, 'failure_score': NUMBER,
                   'invalid_reruns': int, 'uses': int, 'without_model': bool})
    state = plain_path(path.parent, data['state'], f'{label}.state')
    task_root = plain_path(path.parent, tasks['path'], f'{label}.tasks.path')
    materials = tuple(plain_path(path.parent, m, f'{label}.materials.paths')
                      for m in _strings(materials, f'{label}.materials.paths'))
    result = Project(path, data['name'], state, task_root, materials, split, groups,
                   _task_options(tasks), solver['product'], dev['product'],
                   {'solver': solver['model'], 'developer': dev['model']},
                   _solver_settings(solver), limits, dict(exam, compare={'baseline': 'harness'}),
                   reference, manifest_sha256, exam_group, bank, exam_root, digest)
    if bank is not None:
        # Reject aliases before static preflight opens either side of this split.
        _check_private_paths(result, site)
        for material in materials:
            disjoint(material, bank, 'public materials and task bank')
    return result


def _url(value, env):
    try:
        text = expand_env(value, env)
    except GatewayError as e:
        raise ConfigError(str(e)) from None
    try:
        u = urlsplit(text)
        if (u.scheme not in ('http', 'https') or not u.hostname or u.username is not None
                or u.password is not None or u.query or u.fragment or any(c.isspace() for c in text)):
            raise ValueError
        _ = u.port
    except ValueError:
        raise ConfigError('site.toml models.upstream_url: use an HTTP(S) URL without credentials, '
                          'query or fragment') from None


def load_site(path=SITE_NAME) -> Site:
    path, data, digest = _read(path)
    label = 'site.toml'
    _table(data, label, {'harbor': str, 'runtime_store': str, 'reserve_seconds': NUMBER,
                        'stop_grace_seconds': NUMBER, 'gateway_wait_share_max': NUMBER,
                        'models': dict, 'developer': dict, 'products': dict}, {'task_bank': str})
    models = dict(data['models'])
    prefix = models.pop('upstream_auth_prefix', None)
    _table(models, f'{label}.models', {'upstream_url': str, 'upstream_key_env': str},
           {k: v for k, v in scenario.MODEL_OPTIONAL.items() if k != 'upstream_auth_prefix'})
    if 'upstream_auth_prefix' in data['models']:
        if type(prefix) is not str or any(c in prefix for c in '\r\n\0'):
            raise ConfigError(f'{label}.models.upstream_auth_prefix: expected a header prefix string')
        models['upstream_auth_prefix'] = prefix
    if not ENV_VAR.fullmatch(models['upstream_key_env']):
        raise ConfigError(f'{label}.models.upstream_key_env: expected an environment variable name')
    if 'listen_port' in models and not 0 <= models['listen_port'] <= 65535:
        raise ConfigError(f'{label}.models.listen_port: expected 0 through 65535')
    if 'upstream_auth_header' in models and not re.fullmatch(r"[!#$%&'*+.^_`|~0-9A-Za-z-]+",
                                                           models['upstream_auth_header']):
        raise ConfigError(f'{label}.models.upstream_auth_header: expected an HTTP header name')
    if '${' not in models['upstream_url']:
        _url(models['upstream_url'], {})
    dev = _table(data['developer'], f'{label}.developer', {'image': str, 'command': list},
                 {k: v for k, v in scenario.DEVELOPER_OPTIONAL.items()
                  if k not in ('image', 'product_runtime', 'product_runtime_sha256')})
    command = _strings(dev['command'], f'{label}.developer.command', nonempty=True)
    entry = runtime.descriptor('claude-code')['version_command'][0]
    if command[0] != entry:
        raise ConfigError(f'{label}.developer.command: first argument must be {entry}')
    for k in ('cpus', 'pids_limit'):
        if k in dev:
            _positive(dev[k], f'{label}.developer.{k}')
    adapter = {k: data[k] for k in ('reserve_seconds', 'stop_grace_seconds', 'gateway_wait_share_max')}
    if not 0 <= adapter['gateway_wait_share_max'] <= 1:
        raise ConfigError(f'{label}.gateway_wait_share_max: must be between 0 and 1')
    _positive(adapter['reserve_seconds'], f'{label}.reserve_seconds')
    _positive(adapter['stop_grace_seconds'], f'{label}.stop_grace_seconds')
    products = {}
    store = plain_path(path.parent, data['runtime_store'], f'{label}.runtime_store')
    disjoint(store, path, 'site config and runtime_store')
    for name, item in data['products'].items():
        runtime.descriptor_dir(name)
        field = f'{label}.products.{name}'
        _table(item, field, {'source': str, 'sha256': str})
        if not re.fullmatch(r'[a-fA-F0-9]{64}', item['sha256']):
            raise ConfigError(f'{field}.sha256: expected a 64 digit external tree_hash')
        source = plain_path(path.parent, item['source'], f'{field}.source')
        disjoint(source, path, 'site config and runtime source')
        disjoint(source, store, 'product source and runtime_store')
        products[name] = runtime.Runtime(source, item['sha256'].lower())
    harbor = data['harbor']
    if '/' in harbor:
        harbor = os.path.normpath(path.parent / harbor)
    bank = plain_path(path.parent, data['task_bank'], 'site.toml task_bank') if 'task_bank' in data else None
    if bank is not None:
        for other in [path, store, *(r.source for r in products.values())]:
            disjoint(bank, other, 'task bank and site paths')
    return Site(path, harbor, store, products, models, dev, adapter, bank, digest)


def _site_paths(site):
    return [site.path, site.runtime_store, *(r.source for r in site.products.values())] if site else []


def protected_paths(project, site):
    paths = _site_paths(site)
    if site and site.task_bank is not None:
        paths.append(site.task_bank)
    if project is not None:
        if project.task_bank is not None and project.task_bank not in paths:
            paths.append(project.task_bank)
        paths.extend([project.path, project.scenario, project.state, project.task_root])
        default_site = project.root / SITE_NAME
        if site is None or default_site != site.path:
            paths.append(default_site)
    return paths


def _check_private_paths(project: Project, site: Site | None) -> None:
    if project.task_bank is not None:
        plain_path(project.root, project.task_bank, 'task bank')
        if site and project.task_bank != site.task_bank:
            raise ConfigError('selected task bank differs from the setup site')
    for label, path in [('scenario', project.scenario), ('state', project.state), ('tasks.path', project.task_root)]:
        plain_path(project.root, path, label)
    private = protected_paths(project, site)
    for i, a in enumerate(private):
        for b in private[:i]:
            disjoint(a, b, 'project/site paths')


def check_project_paths(project: Project, site: Site | None) -> None:
    """Reject aliases and source/output overlaps before copying or creating anything."""
    _check_private_paths(project, site)
    for i, material in enumerate(project.materials):
        check_material(material, project, site, *project.materials[:i])


def check_material(path, project: Project | None, site: Site | None, *extra,
                   allow_file=False) -> Path:
    path = plain_path(Path.cwd(), path, 'public materials')
    protected = [*protected_paths(project, site), *extra]
    if project and (path == project.root or path in project.root.parents):
        raise ConfigError('public materials must not contain the project directory')
    for other in protected:
        if other is not None:
            disjoint(path, other, 'public materials and protected paths')
    if allow_file and path.is_file():
        if path.stat().st_nlink != 1 or credential_file(path.name):
            raise ConfigError('public materials: expected a singly linked, non-credential file')
        return path
    if not path.is_dir():
        raise ConfigError(f'public materials: directory not found: {path}')
    for _ in tree_entries(path, 'public materials', reject_credentials=True):
        pass
    return path


def install_product(site: Site, name: str) -> Path:
    return runtime.install(site.runtime_store, site.products, name)


def doctor(site: Site, env=None, products=None) -> list[str]:
    """Static checks only; do not start commands, bind sockets or disclose key values."""
    env = os.environ if env is None else env
    issues = []
    if not shutil.which('docker', path=env.get('PATH', os.defpath)):
        issues.append('Docker CLI not found; install Docker and put docker on PATH')
    if not shutil.which(site.harbor, path=env.get('PATH', os.defpath)):
        issues.append('Harbor command not found or not executable; correct site.toml harbor')
    name = site.models['upstream_key_env']
    if not env.get(name):
        issues.append(f'export {name} with the upstream key before using the model gateway')
    try:
        _url(site.models['upstream_url'], env)
    except ConfigError as e:
        issues.append(str(e))
    for name in (site.products if products is None else products):
        try:
            runtime.require_installed(site.runtime_store, site.products, name)
        except (ConfigError, OSError) as e:
            issues.append(f'{name}: {e}; check its site.toml product and install a verified runtime')
    return issues


PROJECT_EXAMPLE = '''# Example only: replace every experiment choice before setup.
name = {name!r}
state = "state"

[tasks]
path = "tasks"
practice = ["example-practice"]
exam = ["example-exam"]

[materials]
paths = ["materials"]

[solver]
product = "dsh"
model = "example-model"
hours_per_task = 0.5
settings = {{ reasoning_effort = "high" }}

[developer]
product = "claude-code"
model = "example-model"
hours = 1
requests = 100

[limits]
score_seconds = 60
enter_seconds = 60
parallel_runs = 1
run_budget = {{ requests = 10 }}

[exam]
repeats = 1
aggregate = "mean"
failure_score = 0
invalid_reruns = 1
uses = 1
without_model = false
'''
SITE_EXAMPLE = '''# Example only: point at real local installations and use independently trusted hashes.
harbor = "harbor"
runtime_store = "runtimes"
reserve_seconds = 20
stop_grace_seconds = 10
gateway_wait_share_max = 0.9

[models]
upstream_url = "https://example.invalid"
upstream_key_env = "HB_UPSTREAM_KEY"

[developer]
image = "example-developer-image"
command = ["/opt/hb/product/bin/claude"]

[products.dsh]
source = "example-dsh-runtime"
sha256 = "{digest}"

[products.claude-code]
source = "example-claude-runtime"
sha256 = "{digest}"
'''


def new(name: str, *, example: str | None = None) -> Path:
    if example not in (None, 'tiny'):
        raise ConfigError('unknown project example')
    if not IDENTIFIER.fullmatch(name):
        raise ConfigError('project name must be one component using letters, digits, ., _, -')
    root = Path.cwd() / name
    vacant(root, 'new project')
    with TemporaryDirectory(prefix='.hb-new-', dir=root.parent) as scratch:
        stage = Path(scratch) / 'project'
        stage.mkdir()
        (stage / PROJECT_NAME).write_text(PROJECT_EXAMPLE.format(name=name), encoding='utf-8')
        (stage / SITE_NAME).write_text(SITE_EXAMPLE.format(digest='0' * 64), encoding='utf-8')
        (stage / 'materials').mkdir()
        if example == 'tiny':
            source = Path(__file__).parent / 'examples' / 'tiny'
            shutil.copytree(source / 'tasks', stage / 'tasks')
            shutil.copyfile(source / 'README.md', stage / 'README.md')
            for task in (stage / 'tasks').iterdir():
                for script in ('solution/solve.sh', 'tests/test.sh'):
                    (task / script).chmod(0o755)
        publish(stage, root, 'new project')
    return root
