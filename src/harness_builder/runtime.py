"""Product descriptions and the runtime folders that are mounted read-only into containers."""
from __future__ import annotations

import json
import os
from pathlib import Path

from .project_paths import ConfigError

PRODUCT_MOUNT = '/opt/hb/product'
PRODUCTS = {'claude-code': 'claude_code', 'dsh': 'dsh'}


def descriptor_dir(name: str) -> Path:
    if name not in PRODUCTS:
        raise ConfigError(f'unknown product {name!r}; known products: {", ".join(PRODUCTS)}')
    return Path(__file__).parent / 'products' / PRODUCTS[name]


def descriptor(name: str) -> dict:
    return json.loads((descriptor_dir(name) / 'product.json').read_bytes())


def executable(name: str) -> Path:
    """The product's program, relative to its runtime folder."""
    return Path(descriptor(name)['version_command'][0]).relative_to(PRODUCT_MOUNT)


def problem(path: Path, name: str) -> str | None:
    """What is wrong with ``path`` as the runtime folder of product ``name``, if anything."""
    if not path.is_dir():
        return f'folder {path} not found'
    entry = path / executable(name)
    if not entry.is_file() or not os.access(entry, os.X_OK):
        return f'{entry} is missing or not executable'
    return None
