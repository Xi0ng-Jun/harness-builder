"""Filesystem checks for configuration assembly (not a sandbox for concurrent writers)."""
from __future__ import annotations

import ctypes
import errno
import os
from pathlib import Path
import stat


class ConfigError(Exception):
    """A project/site configuration or its referenced local data is not usable."""


def plain_path(base: Path, value: str | Path, label: str) -> Path:
    """Make an absolute path without following even intermediate symbolic links."""
    path = base / value
    if '\0' in str(path):
        raise ConfigError(f'{label}: NUL is not allowed in paths')
    current = Path(path.anchor)
    for part in path.parts[1:]:
        if part == '..':
            current = current.parent
            continue
        current /= part
        if current.is_symlink():
            raise ConfigError(f'{label}: symbolic links are not allowed in this path')
    return current


def overlap(a: Path, b: Path) -> bool:
    return a == b or a in b.parents or b in a.parents


def disjoint(a: Path, b: Path, label: str) -> None:
    if overlap(a, b):
        raise ConfigError(f'{label}: paths must not overlap ({a}, {b})')


def cached(name: str) -> bool:
    return (name in {'__pycache__', '.pytest_cache', '.mypy_cache', '.ruff_cache', '.cache'}
            or name.endswith(('.pyc', '.pyo')))


def package_extra(name: str) -> bool:
    return cached(name) or name.endswith(('.dist-info', '.egg-info')) or name == '.git'


def credential_file(name: str) -> bool:
    return (name in {'.env', '.envrc', '.npmrc', '.netrc', '.git-credentials', '.ssh',
                     'id_rsa', 'id_ed25519'} or (name.startswith('.env.') and name not in {'.env.example', '.env.sample', '.env.template'}))


def tree_entries(root: Path, label: str, *, skip=lambda name: False, links=False,
                 reject_credentials=False):
    """Walk without following links and reject ambiguous/special files."""
    for p in root.iterdir():
        if skip(p.name):
            continue
        if reject_credentials and credential_file(p.name):
            raise ConfigError(f'{label}: credential files are not allowed')
        info = p.lstat()
        if stat.S_ISLNK(info.st_mode):
            if not links:
                raise ConfigError(f'{label}: symbolic links are not allowed ({p})')
        elif not (stat.S_ISDIR(info.st_mode) or (stat.S_ISREG(info.st_mode) and info.st_nlink == 1)):
            raise ConfigError(f'{label}: not a directory or singly linked regular file ({p})')
        yield p, info.st_mode
        if stat.S_ISDIR(info.st_mode):
            yield from tree_entries(p, label, skip=skip, links=links,
                                    reject_credentials=reject_credentials)


def require_dir(path: Path, label: str) -> None:
    if not path.is_dir():
        raise ConfigError(f'{label}: directory not found: {path}')


def vacant(path: Path, label: str) -> None:
    if path.exists() or path.is_symlink():
        raise ConfigError(f'{label}: {path} already exists; refusing to overwrite it')


def publish(stage: Path, dest: Path, label: str) -> None:
    """Rename a validated private tree atomically without replacing an existing path.

    Use Linux renameat2 (the host platform for this local Docker workflow). Python's
    Path.rename may silently replace a concurrently created empty directory.
    """
    rename = getattr(ctypes.CDLL(None, use_errno=True), 'renameat2', None)
    if rename is None:
        raise ConfigError(f'{label}: this host does not support atomic no-replace directory rename')
    rename.argtypes = (ctypes.c_int, ctypes.c_char_p, ctypes.c_int, ctypes.c_char_p, ctypes.c_uint)
    rename.restype = ctypes.c_int
    at_fdcwd, rename_noreplace = -100, 1
    if rename(at_fdcwd, os.fsencode(stage), at_fdcwd, os.fsencode(dest), rename_noreplace):
        error = ctypes.get_errno()
        if error == errno.EEXIST:
            vacant(dest, label)
        raise OSError(error, os.strerror(error), dest)
