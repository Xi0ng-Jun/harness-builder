"""Install externally pinned product trees without downloading or executing them."""
from __future__ import annotations

from collections import deque
from dataclasses import dataclass
import json
import os
from pathlib import Path
import shutil
import stat
from tempfile import TemporaryDirectory

from .harness_repo import IGNORED, tree_hash
from .project_paths import (ConfigError, disjoint, plain_path, publish,
                            require_dir, tree_entries)

PRODUCT_MOUNT = '/opt/hb/product'
PRODUCTS = {'claude-code': 'claude_code', 'dsh': 'dsh'}


def descriptor_dir(name: str) -> Path:
    if name not in PRODUCTS:
        raise ConfigError('unknown product; choose claude-code or dsh')
    return Path(__file__).parent / 'products' / PRODUCTS[name]


def descriptor(name: str) -> dict:
    return json.loads((descriptor_dir(name) / 'product.json').read_bytes())


@dataclass(frozen=True)
class Runtime:
    source: Path
    sha256: str


def installed_path(store: Path, runtime: Runtime) -> Path:
    return store / runtime.sha256


def _resolve_link(root: Path, link: Path, entries: dict[Path, int], label: str) -> Path:
    # Resolve against the validated directory entries, never a host path outside
    # the tree. Check *each* hop, not just the final result of Path.resolve().
    pending = deque(link.relative_to(root).parts)
    current = root
    hops = 0
    while pending:
        part = pending.popleft()
        if part == '..':
            if current == root:
                raise ConfigError(f'{label}: symbolic link escapes the runtime tree ({link})')
            current = current.parent
        else:
            candidate = current / part
            mode = entries.get(candidate)
            if mode is None:
                raise ConfigError(f'{label}: dangling or excluded symbolic link target ({link})')
            if stat.S_ISLNK(mode):
                target = Path(os.readlink(candidate))
                hops += 1
                if target.is_absolute() or hops > 40:
                    raise ConfigError(f'{label}: absolute or cyclic symbolic link ({link})')
                pending.extendleft(reversed(target.parts))
            else:
                current = candidate
        if pending and current != root and not stat.S_ISDIR(entries[current]):
            raise ConfigError(f'{label}: symbolic link traverses a non-directory ({link})')
    if current == root or current in link.parents:
        raise ConfigError(f'{label}: recursive directory symbolic link ({link})')
    return current


def validate(path: Path, name: str, digest: str, *, source=False) -> None:
    label = f'product {name}'
    path = plain_path(Path.cwd(), path, label)
    require_dir(path, label)
    entries = dict(tree_entries(path, label, skip=lambda n: source and n in IGNORED,
                                links=True, reject_credentials=True))
    for item, mode in entries.items():
        if item.name in IGNORED:
            raise ConfigError(f'{label}: excluded cache is not allowed in an installed runtime ({item})')
        if stat.S_ISLNK(mode):
            _resolve_link(path, item, entries, label)
        elif mode & (stat.S_ISUID | stat.S_ISGID):
            raise ConfigError(f'{label}: set-id files or directories are not allowed')
    command = Path(descriptor(name)['version_command'][0]).relative_to(PRODUCT_MOUNT)
    entry = path / command
    try:
        target = _resolve_link(path, entry, entries, label)
        if not stat.S_ISREG(entries[target]) or not (entries[target] & 0o111):
            raise ConfigError('not executable')
    except ConfigError:
        raise ConfigError(f'{label}: requires usable executable {command}') from None
    if tree_hash(path) != digest:
        raise ConfigError(f'{label}: tree_hash does not match site.toml sha256')


def require_installed(store: Path, packages: dict[str, Runtime], name: str) -> Path:
    pkg = packages.get(name)
    if pkg is None:
        raise ConfigError(f'configure site.toml [products.{name}] with source and sha256')
    dest = installed_path(store, pkg)
    if not dest.exists() and not dest.is_symlink():
        raise ConfigError(f'product {name} missing; run hb-host product install {name} with this site')
    validate(dest, name, pkg.sha256)
    return dest


def install(store: Path, packages: dict[str, Runtime], name: str) -> Path:
    descriptor_dir(name)
    pkg = packages.get(name)
    if pkg is None:
        raise ConfigError(f'configure site.toml [products.{name}] with source and sha256')
    dest = installed_path(store, pkg)
    if dest.exists() or dest.is_symlink():
        return require_installed(store, packages, name)
    disjoint(pkg.source, store, 'product source and runtime_store')
    validate(pkg.source, name, pkg.sha256, source=True)
    store.mkdir(parents=True, exist_ok=True)
    with TemporaryDirectory(prefix='.install-', dir=store) as scratch:
        stage = Path(scratch) / 'runtime'
        shutil.copytree(pkg.source, stage, symlinks=True, ignore=shutil.ignore_patterns(*IGNORED))
        validate(stage, name, pkg.sha256)
        try:
            publish(stage, dest, f'product {name}')
        except ConfigError:
            if not (dest.exists() or dest.is_symlink()):
                raise
            return require_installed(store, packages, name)
    return dest
