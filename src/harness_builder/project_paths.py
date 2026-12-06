"""Path handling for project and site configuration."""
from __future__ import annotations

from pathlib import Path


class ConfigError(Exception):
    """A project/site configuration or its referenced local data is not usable."""


def resolve(base: Path, value: str | Path) -> Path:
    """A configured path: ``~`` expanded, relative to ``base``, links resolved."""
    return (Path(base) / Path(value).expanduser()).resolve()


def overlap(a: Path, b: Path) -> bool:
    return a == b or a in b.parents or b in a.parents


def disjoint(a: Path, b: Path, label: str) -> None:
    if overlap(a, b):
        raise ConfigError(f'{label}: {a} and {b} overlap; keep them apart')


def check_materials(paths, where: str, keep_apart) -> tuple[Path, ...]:
    """Materials are copied into the developer sandbox, so they must not reach exam
    tasks, their answers or exam results (rule 1). ``keep_apart``: (name, path) pairs."""
    result = []
    for path in paths:
        path = Path(path).expanduser().resolve()
        for name, other in keep_apart:
            other = Path(other).resolve()
            if overlap(path, other):
                how = 'is' if path == other else 'lies inside' if other in path.parents else 'contains'
                raise ConfigError(
                    f'{where}: {path} {how} {name} {other}; materials are given to the developer '
                    'agent, so keep them apart from the tasks, the scenario and the state')
        if path not in result:
            result.append(path)
    return tuple(result)
