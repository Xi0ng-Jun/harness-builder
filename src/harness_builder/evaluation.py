"""Content identities for grading and host-only qualification inputs."""
from __future__ import annotations

from hashlib import sha256
import json
from pathlib import Path
import re
import tomllib

from . import task_toml, tasks_check
from .harness_repo import tree_hash, tree_hash_filtered
from .project import Project, Site
from .project_paths import ConfigError, disjoint, resolve


def digest(data: dict) -> str:
    raw = json.dumps(data, sort_keys=True, ensure_ascii=False, allow_nan=False,
                     separators=(',', ':')).encode('utf-8')
    return sha256(raw).hexdigest()


def pinned(image: str) -> bool:
    return bool(re.fullmatch(r'(?:[^\s@]+@)?sha256:[a-f0-9]{64}', image))


# Only this literal, single-service verifier build has a known context, Dockerfile
# and no image override, build args or interpolation. Do not approximate YAML parsing.
VERIFIER_BUILD = '''services:
  main:
    build:
      context: ..
      dockerfile: tests/Dockerfile
    network_mode: none
    cap_drop:
      - NET_RAW
      - NET_ADMIN
    security_opt:
      - no-new-privileges:true
'''


def _check_images(folder: Path, spec: dict, *, build_args=None) -> None:
    for part, section in [('environment', spec), ('tests', spec.get('verifier', {}))]:
        if not isinstance(section, dict):
            raise ConfigError(f'{folder.name}: verifier must be a table')
        env = section.get('environment', {})
        if not isinstance(env, dict):
            raise ConfigError(f'{folder.name}: environment must be a table')
        image = env.get('docker_image')
        if image is not None and (not isinstance(image, str) or not pinned(image)):
            raise UnpinnedImage(f'{folder.name}/{part}: docker_image needs a sha256 digest')
        build = folder / part / 'Dockerfile'
        compose = folder / part / 'docker-compose.yaml'
        if compose.exists() and not (part == 'tests' and section.get('environment_mode') == 'separate'
                and build.is_file() and compose.read_text(encoding='utf-8').rstrip() == VERIFIER_BUILD.rstrip()):
            raise UnpinnedImage(f'{folder.name}/{part}: Compose image identity is not verified')
        if not build.exists():
            continue
        stages = {'scratch'}
        defaults = {}
        has_base = False
        for line in build.read_text(encoding='utf-8').splitlines():
            words = line.split()
            if not has_base and words and words[0].lower() == 'arg':
                key, _, value = line.strip()[3:].strip().partition('=')
                if (not re.fullmatch('[A-Za-z_][A-Za-z_0-9]*', key) or key in defaults or
                        key.startswith(('BUILD', 'TARGET')) or '$' in value):
                    raise UnpinnedImage(f'{folder.name}/{part}: ambiguous global ARG')
                defaults[key] = value
            if not words or words[0].lower() != 'from':
                continue
            values = [w for w in words[1:] if not w.startswith('--')]
            base = values[0] if values else ''
            if variable := re.fullmatch(r'\$\{([A-Za-z_][A-Za-z_0-9]*)\}', base):
                base = defaults.get(variable[1], '')
                if build_args or env.get('build_args') or not pinned(base):
                    raise UnpinnedImage(f'{folder.name}/{part}/Dockerfile: pin the global ARG default without overrides')
            if '$' in base or (base.lower() not in stages and not pinned(base)):
                raise UnpinnedImage(f'{folder.name}/{part}/Dockerfile: pin FROM to image@sha256:digest')
            has_base = True
            if len(values) == 3 and values[1].lower() == 'as':
                stages.add(values[2].lower())
        if not has_base:
            raise UnpinnedImage(f'{folder.name}/{part}/Dockerfile: no fixed base image')


class UnpinnedImage(ConfigError):
    pass


def task_identity(folder: Path, *, build_args=None) -> dict:
    # setup copies the targets of links; hashing just their names would miss a change.
    if any(p.is_symlink() for p in folder.rglob('*')):
        raise ConfigError(f'task {folder.name}: use regular files, not symbolic links')
    with (folder / 'task.toml').open('rb') as f:
        spec, _ = task_toml.effective_spec(folder, tomllib.load(f))
    _check_images(folder, spec, build_args=build_args)
    private = folder / 'tests'
    verifier = {'files': tree_hash(private) if private.is_dir() else None,
                'config': spec.get('verifier', {}), 'environment': spec.get('environment', {}),
                'artifacts': spec.get('artifacts')}
    return {'tree': tree_hash(folder), 'effective': digest(spec), 'verifier': digest(verifier)}


def manifest(config: Project, site: Site, *, layout=None) -> dict:
    tasks = {tid: (layout.task_identity(tid) if layout else task_identity(
                  config.task_source(side, tid), build_args=config.task_options.get('build_args')))
             for side, ids in config.split.items() for tid in ids}
    rule = config.evaluation.get('rule')
    if layout:
        rule = sha256(layout.files[Path('rules.md')][0].encode()).hexdigest()
    elif rule is not None:
        path = resolve(config.root, rule)
        if not path.is_file() or not (content := path.read_bytes()).strip():
            raise ConfigError(f'[evaluation] rule: missing or empty file {path}')
        rule = sha256(content).hexdigest()
    # An existing Harbor project can present the versioned verifier itself for approval.
    engine = tree_hash_filtered(Path(__file__).parent / 'harbor/files', ignore_suffixes=('.pyc', '.pyo'))
    if site.native:
        from .portable import NATIVE_BINARY, capabilities
        engine = digest({'shared': engine, 'host': capabilities(),
                         **({'native_sha256': sha256(NATIVE_BINARY.read_bytes()).hexdigest()} if NATIVE_BINARY else {}),
                         'files': {
            name: sha256(Path(__file__).with_name(name).read_bytes()).hexdigest()
            for name in ('portable.py', 'native_worker.py', 'simple_grader.py')}})
    return {'rule': rule or 'task_verifiers', 'direction': 'higher', 'tasks': tasks,
            'options': config.task_options, 'split': config.split, 'groups': config.groups,
            'catalog': config.manifest_sha256, 'adapter': site.adapter,
            'grading': {k: config.exam[k] for k in ('aggregate', 'failure_score', 'invalid_reruns')},
            'score_seconds': config.limits['score_seconds'],
            'engine': engine}


def missing_references(config, grading):
    """One approved sample per distinct verifier, never derive a score from a task."""
    given = config.evaluation.get('checks', {})
    covered = {grading['tasks'][tid]['verifier'] for tid, row in given.items()
               if {'reference', 'score'} <= row.keys()}
    missing = {}
    for side, ids in config.split.items():
        if config.reference_kind(side) != 'saved_artifact':
            continue
        for tid in ids:
            verifier = grading['tasks'][tid]['verifier']
            if verifier not in covered or (tid in given and not {'reference', 'score'} <= given[tid].keys()):
                missing[tid] = ['artifacts/' + rel for rel in tasks_check._declared_outputs(config, side, tid).values()]
                covered.add(verifier)
    return missing


def checks(config: Project, evaluation: dict, *, layout=None) -> dict:
    """Coverage and expected values are approved separately from the rule itself."""
    given = config.evaluation.get('checks', {})
    selected = given or dict.fromkeys(evaluation['tasks'], {})
    rows = {}
    for tid, sample in selected.items():
        side = 'practice' if tid in config.split['practice'] else 'exam'
        saved = config.reference_kind(side) == 'saved_artifact'
        if saved and not {'reference', 'score'} <= sample.keys():
            raise ConfigError(f'{tid}: supply a saved reference and its expected score')
        if not saved and 'reference' in sample:
            raise ConfigError(f'{tid}: use the task reference solution, not a saved reference')
        if config.evaluation.get('new_verifier') and not {'wrong', 'score'} <= sample.keys():
            raise ConfigError(f'{tid}: a new verifier requires a wrong sample and expected score')
        row = dict(sample)
        for key in ('wrong', 'reference'):
            if key not in sample:
                continue
            if layout:
                row[key] = layout.digest(sample[key])
                continue
            path = resolve(config.root, sample[key])
            for other in (config.task_root, config.state, config.scenario, config.task_check):
                disjoint(path, other, f'{tid}: keep private samples separate')
            if not path.is_dir() or any(p.is_symlink() for p in path.rglob('*')):
                raise ConfigError(f'{tid}: {key} must be a folder of regular files: {path}')
            for rel in tasks_check._declared_outputs(config, side, tid).values():
                if not (path / 'artifacts' / rel).exists():
                    raise ConfigError(f'{tid}: {key} sample missing artifacts/{rel}')
            row[key] = tree_hash(path)
        rows[tid] = row
    return rows
