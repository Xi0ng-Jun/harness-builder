"""Product descriptions and local runtime folders.

A product description folder holds product.json, the launcher it names and the initial
harness folder it names. The built-in ones are in the package; a site adds or replaces
one with ``[products.<name>] adapter``.
"""
from __future__ import annotations

import json
import os
from pathlib import Path, PurePosixPath
import re

from .project_paths import ConfigError

PRODUCT_MOUNT = '/opt/hb/product'
BUILT_IN = {'claude-code': 'claude_code', 'dsh': 'dsh', 'codex': 'codex'}
PACKAGE_PRODUCTS = Path(__file__).parent / 'products'
KEYS = {'launcher': (str, 'a text'), 'harness': (str, 'a text'), 'version_command': (list, 'a list'),
        'settings': (dict, 'an object')}
API_FORMATS = ('messages', 'responses')
OPTIONAL = {'developer': (str, 'a text'), 'api': (str, 'a text')}
FILE_NAME = re.compile(r'[A-Za-z0-9_][A-Za-z0-9_.-]*')


def built_in(name: str) -> Path:
    if name == 'portable':
        return PACKAGE_PRODUCTS / name
    return PACKAGE_PRODUCTS / BUILT_IN[name]


def folder(name: str, descriptions: dict[str, Path]) -> Path:
    """The description folder of product ``name``: the site's (``descriptions``), else built in."""
    if name in descriptions:
        return descriptions[name]
    if name in BUILT_IN:
        return built_in(name)
    own = [n for n in descriptions if n not in BUILT_IN]
    raise ConfigError(f'unknown product {name!r}; built-in products: {", ".join(BUILT_IN)}; '
                      f'products the site file defines: {", ".join(own) or "none"}; to add one, '
                      f'write [products.{name}] with path = "<runtime folder>" and '
                      'adapter = "<product description folder>" in the site file')


def descriptor(where: Path) -> dict:
    """product.json of the description folder ``where``, once the folder is checked."""
    if not where.is_dir():
        raise ConfigError(f'product folder {where} not found')
    path = where / 'product.json'
    try:
        desc = json.loads(path.read_bytes())
    except FileNotFoundError:
        raise ConfigError(f'{where}: product.json is missing') from None
    except OSError as e:
        raise ConfigError(f'{path}: cannot read it ({e.strerror})') from None
    except ValueError as e:
        raise ConfigError(f'{path}: not valid JSON: {e}') from None
    if not isinstance(desc, dict):
        raise ConfigError(f'{path}: expected a JSON object {{...}}')
    for key, (kind, what) in KEYS.items():
        if key not in desc:
            raise ConfigError(f'{path}: missing key {key}')
        if type(desc[key]) is not kind:
            raise ConfigError(f'{path} {key} = {json.dumps(desc[key])}: expected {what}')
    launcher = where / desc['launcher']
    if not launcher.is_file():
        raise ConfigError(f'{where}: the launcher {desc["launcher"]} named in product.json is missing')
    start = where / desc['harness'] / 'start'
    # Installed wheels may drop the executable bit of built-in files; setup sets it again.
    if not start.is_file() or not (os.access(start, os.X_OK) or where.parent == PACKAGE_PRODUCTS):
        raise ConfigError(f'{where}: the harness folder {desc["harness"]} named in product.json '
                          'has no executable start; add one (chmod +x start)')
    argv = desc['version_command']
    first = PurePosixPath(argv[0]) if argv and all(isinstance(a, str) for a in argv) else None
    if first is None or PurePosixPath(PRODUCT_MOUNT) not in first.parents or '..' in first.parts:
        raise ConfigError(f'{path} version_command = {json.dumps(argv)}: the first element must be '
                          f'the product\'s program under {PRODUCT_MOUNT}, for example '
                          f'["{PRODUCT_MOUNT}/bin/<program>", "--version"]')
    for key, spec in desc['settings'].items():
        if not (isinstance(spec, dict) and isinstance(spec.get('request_path'), str)
                and (spec.get('type') == 'positive_integer' or (
                    isinstance(spec.get('values'), list) and spec['values']
                    and all(isinstance(v, str) for v in spec['values'])))):
            raise ConfigError(f'{path} settings {key} = {json.dumps(spec)}: expected '
                              '{"values": ["...", ...], "request_path": "..."} or '
                              '{"type": "positive_integer", "request_path": "..."}')
    for key, (kind, what) in OPTIONAL.items():
        if key not in desc:
            continue
        value = desc[key]
        if type(value) is not kind:
            raise ConfigError(f'{path} {key} = {json.dumps(value)}: expected {what}')
        if key == 'developer':
            if not FILE_NAME.fullmatch(value):
                raise ConfigError(f'{path} {key} = {json.dumps(value)}: '
                                  'expected a file name inside the product folder')
            if not (where / value).is_file():
                raise ConfigError(f'{where}: the developer launcher {value} named in product.json is missing')
        elif key == 'api' and value not in API_FORMATS:
            raise ConfigError(f'{path} api = {json.dumps(value)}: expected "messages" or "responses"')
    return desc


def api_format(desc: dict) -> str:
    """The model wire format declared by a validated product descriptor (default 'messages')."""
    return desc.get('api', 'messages')


def program(desc: dict) -> Path:
    """The product's program from a validated descriptor, relative to its runtime folder."""
    return Path(desc['version_command'][0]).relative_to(PRODUCT_MOUNT)


def executable(where: Path) -> Path:
    """The product's program, relative to its runtime folder."""
    return program(descriptor(where))


def runtime_problem(path: Path, prog: Path) -> str | None:
    """What is wrong with ``path`` as the runtime folder containing ``prog``."""
    if not path.is_dir():
        return f'folder {path} not found'
    entry = path / prog
    if not entry.is_file() or not os.access(entry, os.X_OK):
        return f'{entry} is missing or not executable'
    return None


def problem(path: Path, where: Path) -> str | None:
    """What is wrong with ``path`` as the runtime folder of the product described in ``where``."""
    return runtime_problem(path, executable(where))


def developer_products(descriptions: dict[str, Path]) -> list[str]:
    """Products whose description includes a valid ``developer`` launcher, skipping unreadable folders."""
    candidates = {name: built_in(name) for name in BUILT_IN}
    candidates.update(descriptions)
    names = []
    for name in sorted(candidates):
        try:
            desc = descriptor(candidates[name])
        except ConfigError:
            continue
        if 'developer' in desc:
            names.append(name)
    return names
