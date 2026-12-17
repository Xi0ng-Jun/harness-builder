"""Read project.toml and site.toml; create a new project; check a site.

Every value is written out in the files; nothing about the experiment is a hidden default.
"""
from __future__ import annotations

from dataclasses import dataclass, field, replace
import getpass
from hashlib import sha256
import json
import math
import os
from pathlib import Path
import re
import shutil
import subprocess
import tomllib
from urllib.parse import urlsplit

from . import method, runtime, scenario
from .gateway import CAP_KEYS, ROLES, Gateway, GatewayError, expand_env, upstream_settings
from .project_paths import ConfigError, check_materials, overlap, resolve

PROJECT_NAME = 'project.toml'
SITE_NAME = 'site.toml'
SITE_ENV = 'HB_SITE'
HOME_SITE = Path('~/.config/harness-builder') / SITE_NAME
# Python 3.12 Bookworm, shared by the bundled tasks and the default developer sandbox.
PYTHON_IMAGE = 'python@sha256:d1f53c761efb83cc3c238a8ee02e85384c7482f2b282fcbc817e5a38e3d55cd7'
NUMBER = (int, float)
IDENTIFIER = re.compile(r'[A-Za-z0-9][A-Za-z0-9._-]*')
ENV_VAR = re.compile(r'[A-Za-z_][A-Za-z0-9_]*')
PLACEHOLDER = re.compile(r'<[^<>\n]+>')
TASK_OPTIONS = {'groups': dict, 'artifacts': list, 'build_args': dict, 'reward_key': str,
                'public_verifier_files': list}
KINDS = {str: 'text', int: 'a whole number', NUMBER: 'a number', bool: 'true or false',
         list: 'a list [...]', dict: 'a table'}


def show(value) -> str:
    return json.dumps(value, ensure_ascii=False, default=str)


def _is(value, kind):
    if kind is str:
        return isinstance(value, str) and bool(value.strip())
    if kind == NUMBER:
        return type(value) is int or (type(value) is float and math.isfinite(value))
    return type(value) is kind


def _table(value, label, required, optional=None, *, allow_empty=()):
    allowed = {**required, **(optional or {})}
    if not isinstance(value, dict):
        raise ConfigError(f'{label}: expected a table, found {show(value)}')
    missing = [key for key in required if key not in value]
    if missing:
        raise ConfigError(f'{label}: missing {", ".join(missing)}')
    unknown = [key for key in value if key not in allowed]
    if unknown:
        raise ConfigError(f'{label}: unknown key {", ".join(unknown)}; '
                          f'the keys here are {", ".join(allowed)}')
    for key, entry in value.items():
        if key in allow_empty and type(entry) is str:
            continue
        if not _is(entry, allowed[key]):
            raise ConfigError(f'{label} {key} = {show(entry)}: expected {KINDS[allowed[key]]}')
    return value


def _strings(value, label):
    if not all(_is(x, str) for x in value):
        raise ConfigError(f'{label} = {show(value)}: expected a list of texts')
    return value


def _positive(value, label):
    if value <= 0:
        raise ConfigError(f'{label} = {show(value)}: must be more than 0')
    return value


def _read(path):
    path = Path(path).expanduser().resolve()
    try:
        raw = path.read_bytes()
    except OSError as e:
        raise ConfigError(f'{path}: cannot read it ({e.strerror})') from None
    try:
        return path, tomllib.loads(raw.decode('utf-8')), sha256(raw).hexdigest()
    except UnicodeError:
        raise ConfigError(f'{path}: not UTF-8 text') from None
    except tomllib.TOMLDecodeError as e:
        raise ConfigError(f'{path}: TOML syntax error: {e}') from None


def tasks_root_of(path=PROJECT_NAME) -> Path:
    """Resolve ``[tasks] path`` from ``project.toml`` without validating non-empty splits."""
    proj_path = Path(path)
    if not (proj_path.exists() or proj_path.is_symlink()):
        raise ConfigError(f'no {PROJECT_NAME} here; run inside a project folder or pass --tasks DIR')
    resolved, data, _ = _read(proj_path)
    tasks = data.get('tasks')
    if not isinstance(tasks, dict):
        raise ConfigError(f'{PROJECT_NAME} [tasks]: missing or invalid [tasks] table')
    if 'taskset' in tasks:
        raise ConfigError(
            f'{PROJECT_NAME} [tasks] uses taskset {show(tasks["taskset"])}; '
            'pass --tasks DIR to create a task in a local folder'
        )
    if not _is(tasks.get('path'), str):
        raise ConfigError(f'{PROJECT_NAME} [tasks] path: expected a non-empty folder path')
    return resolve(resolved.parent, tasks['path'])


def find_site(given=None, project_dir=None, *, required=True) -> Path | None:
    """The site file: --site, then $HB_SITE, then the project folder, then the home config."""
    for source, value in (('--site', given), (SITE_ENV, os.environ.get(SITE_ENV))):
        if value:
            path = Path(value).expanduser().resolve()
            if not path.is_file():
                raise ConfigError(f'{source} names {path}, which is not a file')
            return path
    places = ([Path(project_dir) / SITE_NAME] if project_dir is not None else []) + [
        HOME_SITE.expanduser()]
    for path in places:
        if path.is_file():
            return path.resolve()
    if required:
        raise ConfigError(f'no site file found; looked at --site, ${SITE_ENV}, '
                          f'{", ".join(map(str, places))}')
    return None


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
    proposed: str | None = None  # the named task set, if its split is only a proposal
    solver_harness: Path | None = None
    developer_method: str = 'default'
    evaluation: dict = field(default_factory=dict)

    def task_source(self, side: str, tid: str) -> Path:
        if tid not in self.split[side]:
            raise ConfigError(f'task {tid} is not a {side} task of this project')
        return (self.exam_root if side == 'exam' and self.exam_root else self.task_root) / tid

    def reference_kind(self, side: str) -> str:
        return 'oracle' if side == 'practice' and self.exam_group else self.check_reference

    @property
    def root(self) -> Path:
        return self.path.parent

    @property
    def scenario(self) -> Path:
        return self.root / 'scenario'

    @property
    def task_check(self) -> Path:
        """Default folder of tasks check --run results; holds exam tasks' reference outputs."""
        return self.root / 'task-check'

    def keep_apart(self) -> list[tuple[str, Path]]:
        """What materials must not overlap, besides the scenario and state in use."""
        rows = [('the task folder', self.task_root), ('the task check results', self.task_check)]
        if self.task_bank is not None:
            rows.append(('the shared task bank', self.task_bank))
        if 'rule' in self.evaluation:
            rows.append(('the grading rule', resolve(self.root, self.evaluation['rule'])))
        for check in self.evaluation.get('checks', {}).values():
            for key in ('reference', 'wrong'):
                if key in check:
                    rows.append((f'the {key} sample', resolve(self.root, check[key])))
        return rows


def solver_harness_problem(project: Project) -> str | None:
    """Return a problem description for ``project.solver_harness``, or None if valid/unset."""
    if project.solver_harness is None:
        return None
    h = project.solver_harness
    if not h.is_dir():
        return f'{project.path} [solver] harness: folder {h} not found'
    start = h / scenario.START_NAME
    if not start.is_file() or not os.access(start, os.X_OK):
        return f'{project.path} [solver] harness: {h} has no executable {scenario.START_NAME}'
    apart = [
        ('project.toml state', project.state),
        ('scenario directory', project.scenario),
        ('project.toml [tasks] path', project.task_root),
    ]
    if project.task_bank is not None:
        apart.append(('site.toml task_bank', project.task_bank))
    for label, other in apart:
        other_resolved = other.resolve()
        if overlap(h, other_resolved):
            hint = '; export it first with hb-host export DIR' if other == project.state else ''
            return f'{project.path} [solver] harness: {h} overlaps {label} {other_resolved}{hint}'
    return None


def check_solver_harness(project: Project) -> None:
    """Validate ``project.solver_harness`` when set; raise ConfigError on any problem."""
    problem = solver_harness_problem(project)
    if problem is not None:
        raise ConfigError(problem)


@dataclass(frozen=True)
class Site:
    path: Path
    harbor: str
    products: dict[str, Path]  # product name -> its runtime folder
    descriptions: dict[str, Path]  # product name -> its description folder (adapter or built in)
    models: dict
    developer: dict
    adapter: dict
    task_bank: Path | None = None
    sha256: str = ''
    default_model: str | None = None


def _split(tasks, label):
    split = {}
    for side in ('practice', 'exam'):
        ids = _strings(tasks[side], f'{label} {side}')
        if not ids:
            raise ConfigError(f'{label} {side} is empty; list the {side} task ids '
                              f'(folder names under {tasks["path"]})')
        bad = [x for x in ids if not IDENTIFIER.fullmatch(x)]
        if bad:
            raise ConfigError(f'{label} {side}: invalid task id {show(bad[0])}; '
                              'use letters, digits, ., _, -')
        split[side] = ids
    all_ids = split['practice'] + split['exam']
    twice = sorted({x for x in all_ids if all_ids.count(x) > 1})
    if twice:
        raise ConfigError(f'{label}: duplicate task id {", ".join(twice)}; list each task once')
    groups = tasks.get('groups', {})
    stray = sorted(groups.keys() - set(all_ids))
    if stray:
        raise ConfigError(f'{label} groups: {", ".join(stray)} is not a selected task')
    _strings(list(groups.values()), f'{label} groups')
    group = {name: groups.get(name, name) for name in all_ids}
    exam = {group[x]: x for x in split['exam']}
    for tid in split['practice']:
        if group[tid] in exam:
            raise ConfigError(f'{label} groups: group {show(group[tid])} has tasks on both sides '
                              f'({tid} practice, {exam[group[tid]]} exam); related tasks must '
                              'be on one side')
    return split, group


def _solver_settings(solver, accepted, label):
    product = solver['product']
    result = {}
    for key, value in solver['settings'].items():
        spec = accepted.get(key)
        if spec is None:
            raise ConfigError(f'{label} settings: {key} is not a setting of {product}; '
                              f'{product} accepts {", ".join(accepted) or "no settings"}')
        if 'values' in spec and type(value) is str and value in spec['values']:
            result[key] = value
        elif spec.get('type') == 'positive_integer' and type(value) is int and value > 0:
            result[key] = str(value)
        else:
            allowed = ' or '.join(map(show, spec['values'])) if 'values' in spec else 'a whole number above 0'
            raise ConfigError(f'{label} settings {key} = {show(value)}: {product} accepts {allowed}')
    return result


def load_project(path=PROJECT_NAME, *, site_path=None, trial_id=None) -> Project:
    path, data, digest = _read(path)
    if 'format' in data:
        from .intake import normalize
        data = normalize(data)
    return parse_project(path, data, digest, site_path=site_path, trial_id=trial_id)


def parse_project(path, data, digest, *, site_path=None, generated=False, trial_id=None) -> Project:
    label = PROJECT_NAME
    _table(data, label, {'name': str, 'state': str, 'tasks': dict, 'materials': dict,
                         'solver': dict, 'developer': dict, 'limits': dict, 'exam': dict},
           {'evaluation': dict})
    # A project of built-in products loads without a site file; a site may add products.
    found = find_site(site_path, path.parent, required='exam_group' in data['tasks'])
    site = found and load_site(found)
    if not IDENTIFIER.fullmatch(data['name']):
        raise ConfigError(f'{label} name = {show(data["name"])}: use letters, digits, ., _, -')
    tasks, tlabel = data['tasks'], f'{label} [tasks]'
    reference, manifest_sha256, proposed = 'oracle', None, None
    exam_group = tasks.get('exam_group')
    bank = exam_root = None
    if 'exam_group' in tasks:
        from .task_catalog import bank_group
        _table(tasks, tlabel, {'path': str, 'practice': list, 'exam_group': str}, {'groups': dict})
        name, members, manifest, manifest_sha256 = bank_group(exam_group)
        practice = _strings(tasks['practice'], f'{tlabel} practice')
        own = tasks.get('groups', {})
        if own.keys() - set(practice):
            raise ConfigError(f'{tlabel} groups: only practice tasks may be given a group '
                              'when the exam is a shared group')
        groups = {tid: manifest['groups'][tid] for tid in members}
        # A known ID keeps its established family, even when supplied locally.
        for tid in practice:
            known = manifest['groups'].get(tid)
            if known and tid in own and own[tid] != known:
                raise ConfigError(f'{tlabel} groups: {tid} belongs to group {show(known)} '
                                  'in the shared bank; it cannot be changed')
            groups[tid] = known or own.get(tid, tid)
        tasks = {'path': tasks['path'], 'practice': practice, 'exam': members, 'groups': groups,
                 'artifacts': manifest['options']['artifacts']}
        reference = manifest['reference']
        bank = site.task_bank
        if bank is None:
            raise ConfigError(f'{site.path}: task_bank is not set; it is needed for '
                              f'{tlabel} exam_group')
        exam_root = bank / name
    elif 'taskset' in tasks:
        from .task_catalog import expand
        name = tasks['taskset']
        tasks, reference, manifest_sha256, status = expand(tasks)
        proposed = name if status == 'proposed' else None
    elif any(isinstance(tasks.get(k), str) for k in ('practice', 'exam')):
        raise ConfigError(f'{tlabel}: named task sets require taskset; otherwise list task ids '
                          'as ["id", ...]')
    _table(tasks, tlabel, {'path': str, 'practice': list, 'exam': list}, TASK_OPTIONS)
    if trial_id is not None:
        if (not IDENTIFIER.fullmatch(trial_id) or tasks['practice'] != [trial_id] or tasks['exam']):
            raise ConfigError('A trial must select a single public case')
        split = {'practice': [trial_id], 'exam': []}
        groups = {trial_id: tasks.get('groups', {}).get(trial_id, trial_id)}
    else:
        split, groups = _split(tasks, tlabel)
    evaluation = _table(data.get('evaluation', {}), '[evaluation]', {},
                        {'rule': str, 'checks': dict, 'new_verifier': bool})
    for tid, check in evaluation.get('checks', {}).items():
        if tid not in groups:
            raise ConfigError(f'[evaluation.checks] unknown task: {tid}')
        _table(check, f'[evaluation.checks.{tid}]', {},
               {'score': NUMBER, 'empty_score': NUMBER, 'wrong_score': NUMBER,
                'reference': str, 'wrong': str})
        if 'wrong_score' in check and 'wrong' not in check:
            raise ConfigError(f'[evaluation.checks.{tid}] wrong_score needs a wrong sample')
    materials = _table(data['materials'], f'{label} [materials]', {'paths': list})['paths']
    solver = _table(data['solver'], f'{label} [solver]',
                    {'product': str, 'model': str, 'hours_per_task': NUMBER, 'settings': dict},
                    {'harness': str})
    solver_harness = resolve(path.parent, solver['harness']) if 'harness' in solver else None
    if solver['product'] == 'hb-file-program':
        reference = 'saved_artifact'
    try:
        described = ({'settings': {}} if generated and solver['product'] == 'hb-file-program' else
                     runtime.descriptor(runtime.folder(solver['product'], site.descriptions if site else {})))
    except ConfigError as e:
        raise ConfigError(f'{label} [solver] product = {show(solver["product"])}'
                          f'{f" (site file {site.path})" if site else " (no site file found)"}: '
                          f'{e}') from None
    dev = _table(data['developer'], f'{label} [developer]',
                 {'product': str, 'model': str, 'hours': NUMBER}, {'method': str, 'requests': int})
    selected = method.load(dev.get('method', 'default'))
    if 'requests' not in dev and selected['name'] != 'research-v2':
        raise ConfigError(f'{label} [developer]: missing requests')
    descriptions = site.descriptions if site else {}
    try:
        dev_where = runtime.folder(dev['product'], descriptions)
        dev_desc = runtime.descriptor(dev_where)
    except ConfigError as e:
        raise ConfigError(f'{label} [developer] product = {show(dev["product"])}'
                          f'{f" (site file {site.path})" if site else " (no site file found)"}: '
                          f'{e}') from None
    if 'developer' not in dev_desc:
        dev_products = ', '.join(runtime.developer_products(descriptions)) or 'none'
        raise ConfigError(f'{label} [developer] product = {show(dev["product"])}: '
                          f'this product has no developer launcher in product.json; '
                          f'developer products: {dev_products}')
    limits = _table(data['limits'], f'{label} [limits]',
                    {'score_seconds': NUMBER, 'enter_seconds': NUMBER, 'parallel_runs': int,
                     'run_budget': dict})
    _table(limits['run_budget'], f'{label} [limits] run_budget', {}, dict.fromkeys(CAP_KEYS, int))
    try:
        limits = scenario.check_limits({
            **limits,
            'run_seconds': _positive(solver['hours_per_task'], f'{label} [solver] hours_per_task') * 3600,
            'dev_seconds': _positive(dev['hours'], f'{label} [developer] hours') * 3600,
            'dev_budget': {'requests': dev['requests']} if 'requests' in dev else None})
    except scenario.ScenarioError as e:
        raise ConfigError(f'{label} [limits]: {e}') from None
    exam = _table(data['exam'], f'{label} [exam]',
                  {'repeats': int, 'aggregate': str, 'failure_score': NUMBER,
                   'invalid_reruns': int, 'uses': int, 'without_model': bool})
    options = {k: tasks[k] for k in TASK_OPTIONS.keys() - {'groups'} if k in tasks}
    result = Project(path, data['name'], resolve(path.parent, data['state']),
                     resolve(path.parent, tasks['path']), (), split, groups,
                     options, solver['product'], dev['product'],
                     {'solver': solver['model'], 'developer': dev['model']},
                     _solver_settings(solver, described['settings'], f'{label} [solver]'), limits,
                     dict(exam, compare={'baseline': 'harness'}),
                     reference, manifest_sha256, exam_group, bank, exam_root, digest, proposed,
                     solver_harness=solver_harness, developer_method=selected['name'],
                     evaluation=evaluation)
    paths = [resolve(path.parent, m) for m in _strings(materials, f'{label} [materials] paths')]
    keep_apart = [*result.keep_apart(), ('the scenario directory', result.scenario),
                  ('the state directory', result.state)]
    materials = check_materials(paths, f'{label} [materials] paths', keep_apart)
    return replace(result, materials=materials)


def load_site(path) -> Site:
    path, data, digest = _read(path)
    label = str(path)
    _table(data, label, {'harbor': str, 'reserve_seconds': NUMBER, 'stop_grace_seconds': NUMBER,
                         'models': dict, 'developer': dict, 'products': dict},
                         {'task_bank': str, 'gateway_wait_share_max': NUMBER, 'default_model': str})
    models = dict(_table(data['models'], f'{label} [models]',
                         {'upstream_url': str, 'upstream_key_env': str},
                         {**scenario.MODEL_OPTIONAL, 'auth': str, 'developer_auth': str},
                         allow_empty=('upstream_auth_prefix', 'developer_upstream_auth_prefix')))
    for prefix, auth_key in (('', 'auth'), ('developer_', 'developer_auth')):
        h_key, p_key = f'{prefix}upstream_auth_header', f'{prefix}upstream_auth_prefix'
        if auth_key in models:
            if h_key in models or p_key in models:
                raise ConfigError(f'{label} [models]: cannot combine {auth_key} with '
                                  f'{h_key} or {p_key}')
            auth = models.pop(auth_key)
            if auth == 'bearer':
                models[h_key] = 'authorization'
                models[p_key] = 'Bearer '
            elif auth == 'x-api-key':
                if prefix:
                    models[h_key] = 'x-api-key'
                    models[p_key] = ''
            else:
                raise ConfigError(f'{label} [models] {auth_key} = {show(auth)}: '
                                  'expected "x-api-key" or "bearer"')
    for key_field in ('upstream_key_env', 'developer_upstream_key_env'):
        if key_field in models and not ENV_VAR.fullmatch(models[key_field]):
            raise ConfigError(f'{label} [models] {key_field}: '
                              'write the name of the environment variable that holds the key, '
                              'not the key itself')
    dev = _table(data['developer'], f'{label} [developer]', {'image': str},
                 {'args': list, 'python': str, 'memory': str, 'cpus': NUMBER, 'pids_limit': int})
    _strings(dev.get('args', []), f'{label} [developer] args')
    adapter = {k: data[k] for k in ('reserve_seconds', 'stop_grace_seconds')}
    _positive(adapter['reserve_seconds'], f'{label} reserve_seconds')
    _positive(adapter['stop_grace_seconds'], f'{label} stop_grace_seconds')
    if 'gateway_wait_share_max' in data:
        share = data['gateway_wait_share_max']
        if not 0 <= share <= 1:
            raise ConfigError(f'{label} gateway_wait_share_max = {share}: '
                              'must be between 0 and 1')
        adapter['gateway_wait_share_max'] = share
    products, descriptions = {}, {}
    for name, item in data['products'].items():
        _table(item, f'{label} [products.{name}]', {'path': str}, {'adapter': str})
        products[name] = resolve(path.parent, item['path'])
        if 'adapter' in item:  # read when it is used
            descriptions[name] = resolve(path.parent, item['adapter'])
        elif name in runtime.BUILT_IN:
            descriptions[name] = runtime.built_in(name)
        else:
            raise ConfigError(f'{label} [products.{name}]: {name} is not a built-in product '
                              f'({", ".join(runtime.BUILT_IN)}); add adapter = '
                              '"<product description folder>"')
    harbor = data['harbor']
    if '/' in harbor:
        harbor = os.path.normpath(path.parent / Path(harbor).expanduser())
    bank = resolve(path.parent, data['task_bank']) if 'task_bank' in data else None
    return Site(path, harbor, products, descriptions, models, dev, adapter, bank, digest, data.get('default_model'))


def _url_problem(value, env, *, name='upstream_url') -> str | None:
    try:
        text = expand_env(value, env)
    except GatewayError as e:
        return str(e)
    try:
        u = urlsplit(text)
        if u.scheme in ('http', 'https') and u.hostname and not u.username and not u.password:
            return None
    except ValueError:
        pass
    return f'{name} is not an http(s):// address without credentials'


def _find_placeholders(value, prefix: str = '') -> list[tuple[str, str]]:
    found = []
    if isinstance(value, str):
        if PLACEHOLDER.search(value):
            found.append((prefix, value))
    elif isinstance(value, list):
        for i, item in enumerate(value):
            found.extend(_find_placeholders(item, f'{prefix}[{i}]'))
    elif isinstance(value, dict):
        for k, v in value.items():
            if not prefix:
                key = f'[{k}]' if isinstance(v, dict) else k
            else:
                key = f'{prefix} {k}'
            found.extend(_find_placeholders(v, key))
    return found


def _harbor_version(harbor_bin: str, env: dict) -> tuple[str | None, str | None]:
    try:
        proc = subprocess.run(
            [harbor_bin, '--version'],
            stdin=subprocess.DEVNULL,
            capture_output=True,
            text=True,
            timeout=15,
            env=env,
        )
    except (OSError, subprocess.SubprocessError) as e:
        return None, f'could not run {harbor_bin} --version ({e})'
    output = (proc.stdout or '') + '\n' + (proc.stderr or '')
    if proc.returncode != 0:
        msg = ' '.join(output.split())[:120]
        detail = f': {msg}' if msg else ''
        return None, f'--version exited with {proc.returncode}{detail}'
    m = re.search(r'\b(\d+\.\d+(?:\.\d+)?)\b', output)
    if not m:
        return None, 'could not read version from harbor --version; expected Harbor 0.24.x'
    ver = m.group(1)
    if ver.split('.')[:2] != ['0', '24']:
        return ver, f'found Harbor {ver}, expected 0.24.x'
    return ver, None


def _probe_model(gw: Gateway, model: str, key_env: str, site_path: Path,
                 role: str = 'solver', separate: bool = False, api: str = 'messages') -> str | None:
    try:
        status, body = gw.ask(model, upstream=role, api=api)
    except GatewayError as e:
        return ' '.join(str(e).split())[:200]
    if 200 <= status < 300:
        return None
    if status in (401, 403):
        auth_key = 'developer_auth' if role == 'developer' and separate else 'auth'
        return f'HTTP {status}; check ${key_env} and [models] {auth_key} in {site_path}'
    msg = body
    try:
        parsed = json.loads(body)
        if isinstance(parsed, dict) and isinstance(parsed.get('error'), dict):
            err_msg = parsed['error'].get('message')
            if isinstance(err_msg, str):
                msg = err_msg
    except ValueError:
        pass
    snippet = ' '.join(msg.split())[:200]
    return f'HTTP {status}: {snippet}' if snippet else f'HTTP {status}'


def doctor(site: Site, env=None, *, project_dir: Path | None = None,
           model: str | None = None) -> list[tuple[str, str | None]]:
    """(what was checked, the problem and what to do, or None). Starts a tiny request only with --model."""
    env = os.environ if env is None else env
    search = env.get('PATH', os.defpath)
    sol, dev = (upstream_settings(site.models, r) for r in ROLES)
    separate = dev != sol
    key = sol['key_env']
    url = _url_problem(sol['url'], env)
    docker_bin = shutil.which('docker', path=search)
    rows = [('docker', None if docker_bin else
             'not found on PATH; install Docker and put docker on PATH')]
    if docker_bin and not env.get('DOCKER_CONTEXT'):
        docker_host = env.get('DOCKER_HOST')
        if not docker_host:
            sock = Path('/var/run/docker.sock')
        elif docker_host.startswith('unix:///'):
            sock = Path(docker_host.removeprefix('unix://'))
        else:
            sock = None
        if sock is not None and sock.exists():
            user = env.get('USER')
            if not user:
                try:
                    user = getpass.getuser()
                except (OSError, KeyError):
                    user = '<user>'
            sock_problem = None if os.access(sock, os.W_OK) else (
                'not writable; if already in the docker group, run "newgrp docker" or log in again; '
                f'otherwise ask an admin to run "sudo usermod -aG docker {user}"'
            )
            rows.append((f'docker socket ({sock})', sock_problem))
    harbor_bin = shutil.which(site.harbor, path=search)
    if not harbor_bin:
        rows.append((f'harbor ({site.harbor})',
                     f'not found or not executable; correct harbor in {site.path}'))
    else:
        ver, ver_problem = _harbor_version(harbor_bin, env)
        harbor_what = f'harbor ({site.harbor}, {ver})' if ver else f'harbor ({site.harbor})'
        rows.append((harbor_what,
                     ver_problem and f'{ver_problem}; check harbor in {site.path}'))
    key_ok = bool(env.get(key))
    url_ok = url is None
    rows += [
            (f'model key ${key}', None if key_ok else
             f'not set; export {key}=<the key> in this shell before check, baseline, develop or exam'),
            ('model service address', url and f'{url}; correct [models] in {site.path}')]
    dev_key_ok = True
    dev_url_ok = True
    if dev['key_env'] != sol['key_env']:
        dev_key = dev['key_env']
        dev_key_ok = bool(env.get(dev_key))
        rows.append((f'developer model key ${dev_key}', None if dev_key_ok else
                     f'not set; export {dev_key}=<the key> in this shell before check, develop or exam'))
    if dev['url'] != sol['url']:
        dev_url = _url_problem(dev['url'], env, name='developer_upstream_url')
        dev_url_ok = dev_url is None
        rows.append(('developer model service address',
                     dev_url and f'{dev_url}; correct [models] in {site.path}'))
    used_products: set[str] | None = None
    loaded_project: Project | None = None
    has_project = file_program = False
    if project_dir is not None:
        proj_path = project_dir / PROJECT_NAME
        if proj_path.exists() or proj_path.is_symlink():
            has_project = True
            proj_problems: list[str] = []
            try:
                _, raw_data, _ = _read(proj_path)
                placeholders = _find_placeholders(raw_data)
                if placeholders:
                    shown = ', '.join(f'{k} = {show(v)}' for k, v in placeholders)
                    proj_problems.append(f'replace <...> placeholder(s): {shown}')
                used = [raw_data.get(sec, {}).get('product') for sec in ('solver', 'agent', 'developer')
                        if isinstance(raw_data.get(sec), dict)
                        and isinstance(raw_data.get(sec, {}).get('product'), str)
                        and raw_data.get(sec, {}).get('product').strip()]
                if used:
                    used_products = set(used)
                file_program = (raw_data.get('format') == 2 and isinstance(raw_data.get('agent'), dict)
                                and 'runtime' in raw_data['agent'])
                if file_program:
                    from . import simple
                    loaded_project = simple.resolve_plan(proj_path.resolve().parent, site.path, exam=False,
                                                         test=False, options=None).project
                else:
                    loaded_project = load_project(proj_path, site_path=site.path)
            except ConfigError as e:
                proj_problems.append(str(e))
            rows.append((PROJECT_NAME, '; '.join(proj_problems) if proj_problems else None))
            if loaded_project is not None and loaded_project.solver_harness is not None:
                rows.append((f'solver harness ({loaded_project.solver_harness})',
                             solver_harness_problem(loaded_project)))
    for name, path in site.products.items():
        if used_products is not None and name not in used_products:
            continue
        where = site.descriptions[name]
        adapter = '' if where.parent == runtime.PACKAGE_PRODUCTS else f'; adapter {where}'
        what = f'product {name} ({path}{adapter})'
        try:
            problem = runtime.problem(path, where)
            problem = problem and f'{problem}; correct [products.{name}] path in {site.path}'
        except ConfigError as e:
            problem = f'{e}; fix that folder, or correct [products.{name}] adapter in {site.path}'
        rows.append((what, problem))
    if model is not None:
        solver_api = 'messages'
        developer_api = 'messages'
        if loaded_project is not None:
            if not file_program:
                solver_api = runtime.api_format(runtime.descriptor(
                    runtime.folder(loaded_project.solver_product, site.descriptions)))
            developer_api = runtime.api_format(runtime.descriptor(
                runtime.folder(loaded_project.developer_product, site.descriptions)))
        if model != '':
            if separate:
                targets = [(f'model {model} (solver upstream)', model, 'solver', solver_api),
                           (f'model {model} (developer upstream)', model, 'developer', developer_api)]
            else:
                targets = [(f'model {model}', model, 'solver', solver_api)]
        elif not has_project:
            raise ConfigError('no project.toml here; pass --model NAME to test a model')
        elif loaded_project is None:
            targets = []
            rows.append(('model', 'not tried (fix project.toml first)'))
        else:
            sm, dm = loaded_project.models['solver'], loaded_project.models['developer']
            if sm == dm and not separate and solver_api == developer_api:
                targets = [(f'model {sm} (solver, developer)', sm, 'solver', solver_api)]
            else:
                targets = [(f'model {sm} (solver)', sm, 'solver', solver_api),
                           (f'model {dm} (developer)', dm, 'developer', developer_api)]
        if targets:
            gw: Gateway | None = None
            gw_err: str | None = None
            if not key_ok or not url_ok or not dev_key_ok or not dev_url_ok:
                gw_err = 'not tried (fix model key/address above)'
            else:
                try:
                    gw = Gateway.from_models(site.models, env=env, upstream_timeout=30.0)
                except GatewayError as e:
                    gw_err = ' '.join(str(e).split())[:200]
            for label, target, role, api in targets:
                if PLACEHOLDER.search(target):
                    rows.append((label, 'not tried (replace <...> placeholder in project.toml first)'))
                elif gw_err is not None:
                    rows.append((label, gw_err))
                else:
                    assert gw is not None
                    target_key = sol['key_env'] if role == 'solver' else dev['key_env']
                    rows.append((label, _probe_model(gw, target, target_key, site.path,
                                                     role, separate, api=api)))
    return rows


PROJECT_EXAMPLE = '''# 项目配置：一次实验的全部选择。每个值都要写；下面的值是示例，请换成你的选择。
# 相对路径从本文件所在的文件夹算起。改完后运行 hb-host setup（可以反复运行）。

# 项目名：字母、数字、.、_、-
name = "{name}"
# 状态文件夹：运行记录、各个 harness 版本和考试结果都写在这里
state = "state"

[tasks]
# 题目文件夹：每道题是其中一个 Harbor 格式的子文件夹，子文件夹名就是题号
path = "tasks"
# 练习题：开发 agent 能看到、能反复运行的题，例如 practice = ["opamp-01", "opamp-02"]
practice = {practice}
# 考试题：开发 agent 看不到，只在最后的考试里用，例如 exam = ["opamp-03"]
exam = {exam}
# 可选：相关的题写同一个组名，同组的题必须在同一侧，例如
# groups = {{ opamp-01 = "opamp", opamp-02 = "opamp" }}

[materials]
# 给开发 agent 读的参考资料（文件夹），例如 paths = ["materials", "/data/papers/ldo"]
# 不能与题目文件夹、scenario 文件夹或状态文件夹重叠
paths = ["materials"]

[solver]
# 做题的 agent 产品：dsh、claude-code、codex，或站点文件 [products.<名称>] 里加的产品
product = "dsh"
# 做题模型：模型服务里的模型名
model = "<做题模型名>"
# 每道题的总时限（小时），包含容器启动、首次构建镜像和收卷；hb-host setup 会打印实际留给做题的时间
hours_per_task = 2
# 研究员固定的做题设置，harness 改不了；dsh 可写 reasoning_effort = "high" 或 "max"，
# codex 可写 "low"、"medium"、"high" 或 "xhigh"
settings = {{ reasoning_effort = "high" }}
# 可选：用已导出的外挂文件夹代替产品自带的初始外挂（相对 project.toml 算起；改过目录内容须重跑 setup）
# harness = "../round1-export/harness"

[developer]
# 开发 agent 产品：claude-code、dsh、codex，或站点文件 [products.<名称>] 里带 developer 的产品
product = "claude-code"
# 开发模型：模型服务里的模型名
model = "<开发模型名>"
# 整个开发阶段最多几小时
hours = 24
# 整个开发阶段最多几次模型请求（开发 agent 自己的加上它发起的运行）
# 仅 method = "research-v2" 可省略 requests，按 hours 限时。单次做题另看 run_budget。
requests = 6000

[limits]
# 下列秒数均包含容器启动与首次构建 Docker 镜像时间（含题目镜像和独立判卷镜像）。
# 建议先运行 hb-host tasks check --run 预热镜像，不占后续做题与模型预算。
# 一次判卷最多几秒
score_seconds = 1800
# 一次进入题目环境执行命令最多几秒
enter_seconds = 600
# 同时进行几个运行
parallel_runs = 1
# 一次做题的模型用量上限，可用 requests、input_tokens、output_tokens、total_tokens 等，
# 例如 {{ requests = 200, total_tokens = 5000000 }}
run_budget = {{ requests = 1000 }}

[exam]
# 每道考试题、每个对比对象做几次
repeats = 1
# 几次的分数怎么合成一个：mean、median、min、max 或 sum
aggregate = "mean"
# 一次运行没有得到分数时记几分
failure_score = 0
# 被判为无效的运行最多重做几次
invalid_reruns = 1
# 这些考试题最多考几次
uses = 1
without_model = false
'''
SITE_EXAMPLE = '''# 站点配置：描述这台服务器，每台机器写一次，多个项目共用。
# hb-host 依次找：--site 选项、环境变量 HB_SITE、项目文件夹里的 site.toml、
# ~/.config/harness-builder/site.toml。相对路径从本文件所在的文件夹算起。

# Harbor 命令：命令名或路径，例如 "harbor" 或 "/opt/harbor/bin/harbor"
harbor = "harbor"
# 每次做题的时限里留给准备环境和收卷的秒数
reserve_seconds = 20
# 做题时间用完后再等几秒才强行停止
stop_grace_seconds = 10
# 可选：超时后若等模型服务的时间超过做题时间的这个比例，这次运行算无效（0 到 1 之间）
# gateway_wait_share_max = 0.9
# 可选：共用考试题库所在的文件夹，例如 task_bank = "/data/hb-task-bank"

[models]
# 上游模型服务的地址，例如 "https://llm.example.com"；也可以写 "${{变量名}}" 从环境变量取
upstream_url = "<模型服务地址>"
# 存放上游密钥的环境变量名；这里只写变量名，不写密钥本身
upstream_key_env = "HB_UPSTREAM_KEY"
# 可选：auth = "x-api-key"（默认）或 auth = "bearer"（OpenAI 式服务）
# 非标准认证头仍可改用 upstream_auth_header / upstream_auth_prefix
# 可选：开发 agent 单独用另一套模型服务（不写则与做题共用上面配置）
# developer_upstream_url = "<开发模型服务地址>"
# developer_upstream_key_env = "HB_DEV_UPSTREAM_KEY"
# developer_auth = "x-api-key"  # 或 "bearer"

[developer]
# 开发沙盒用的 Docker 镜像，镜像里要有 python3
image = "{image}"
# 传给开发 agent 产品的额外参数，例如 ["--effort", "max"]；不需要就写 []
args = []
# 可选：python = "/usr/bin/python3"、memory = "16g"、cpus = 4、pids_limit = 1024

# agent 产品的运行包文件夹，只读挂进容器。可用以下命令准备内置运行包：
#   hb-host product install dsh <目录>
#   hb-host product install claude-code <目录>
#   hb-host product install codex <目录>
# 文件夹里要有产品的程序：dsh 是 {dsh}，claude-code 是 {claude}，codex 是 {codex}
[products.dsh]
path = "<DSH 运行包文件夹>"

[products.claude-code]
path = "<Claude Code 运行包文件夹>"

# 若使用 Codex（OpenAI Responses 接口 /v1/responses，通常配 [models] auth = "bearer"）：
# [products.codex]
# path = "<Codex 运行包文件夹>"

# 其他产品：再写一节，加上 adapter（产品描述文件夹，见 docs/add-a-product.md），例如
# [products.my-agent]
# path = "/data/runtimes/my-agent"
# adapter = "/data/hb-products/my-agent"
'''


def copy_tiny(root: Path):
    source = Path(__file__).parent / 'examples' / 'tiny'
    shutil.copytree(source / 'tasks', root / 'tasks')
    for task in (root / 'tasks').iterdir():
        for script in ('solution/solve.sh', 'tests/test.sh'):
            (task / script).chmod(0o755)
    with (root / 'README.md').open('xb') as out:
        out.write((source / 'README.md').read_bytes())


def new(name: str, *, example: str | None = None, site=None) -> tuple[Path, Path, bool]:
    """Create the project folder; (folder, the site file it will use, whether a template was written)."""
    if not IDENTIFIER.fullmatch(name):
        raise ConfigError(f'project name {show(name)}: use one name of letters, digits, ., _, -')
    if (Path.cwd() / PROJECT_NAME).exists():
        raise ConfigError('PROJECT_EXISTS: Already in a project. Run hb-host plan or change to its parent first.')
    found = find_site(site, required=False)
    root = Path.cwd() / name
    try:
        root.mkdir()
    except FileExistsError:
        raise ConfigError(f'{root} already exists; choose another name') from None
    ids = (['example-practice'], ['example-exam']) if example == 'tiny' else ([], [])
    (root / PROJECT_NAME).write_text(PROJECT_EXAMPLE.format(
        name=name, practice=show(ids[0]), exam=show(ids[1])), encoding='utf-8')
    if found is None:
        (root / SITE_NAME).write_text(SITE_EXAMPLE.format(
            image=PYTHON_IMAGE,
            dsh=runtime.executable(runtime.built_in('dsh')),
            claude=runtime.executable(runtime.built_in('claude-code')),
            codex=runtime.executable(runtime.built_in('codex'))), encoding='utf-8')
    (root / 'materials').mkdir()
    if example == 'tiny':
        copy_tiny(root)
    return root, found or root / SITE_NAME, found is None
