"""Inheritance and stdlib TOML serialization for per-task ``task.toml`` files."""
from __future__ import annotations

import copy
import datetime
import math
from pathlib import Path
import re
import tomllib
from typing import Any

from .project_paths import ConfigError

DEFAULTS_NAME = 'defaults.toml'
_BARE_KEY = re.compile(r'[A-Za-z0-9_-]+', re.ASCII)
_ESCAPES = {'\\': '\\\\', '"': '\\"', '\b': '\\b', '\t': '\\t', '\n': '\\n',
            '\f': '\\f', '\r': '\\r'}


def defaults_for(task_dir: Path) -> Path | None:
    """Return ``task_dir.parent / 'defaults.toml'`` if present (including broken symlinks)."""
    path = task_dir.parent / DEFAULTS_NAME
    return path if (path.exists() or path.is_symlink()) else None


def load_defaults(path: Path) -> dict[str, Any]:
    """Read and parse ``defaults.toml``, dropping its own top-level ``schema_version``."""
    try:
        raw = path.read_bytes()
    except OSError as e:
        raise ConfigError(f'{path}: cannot read it ({e.strerror or e})') from None
    try:
        data = tomllib.loads(raw.decode('utf-8'))
    except UnicodeError:
        raise ConfigError(f'{path}: not UTF-8 text') from None
    except tomllib.TOMLDecodeError as e:
        raise ConfigError(f'{path}: TOML syntax error: {e}') from None
    if not isinstance(data, dict):
        raise ConfigError(f'{path}: top-level value must be a table')
    return {k: v for k, v in data.items() if k != 'schema_version'}


def merge_defaults(defaults: dict[str, Any], spec: dict[str, Any]) -> dict[str, Any]:
    """Recursively merge ``defaults`` and ``spec`` without mutating either input."""
    merged = {k: copy.deepcopy(v) for k, v in defaults.items()}
    for key, value in spec.items():
        if key in merged and isinstance(merged[key], dict) and isinstance(value, dict):
            merged[key] = merge_defaults(merged[key], value)
        else:
            merged[key] = copy.deepcopy(value)
    return merged


def _format_str(text: str) -> str:
    out = ['"']
    for ch in text:
        if ch in _ESCAPES:
            out.append(_ESCAPES[ch])
        elif ord(ch) < 0x20 or ord(ch) == 0x7F:
            out.append(f'\\u{ord(ch):04x}')
        else:
            out.append(ch)
    out.append('"')
    return ''.join(out)


def _format_key(key: str) -> str:
    if not isinstance(key, str):
        raise TypeError(f'TOML key must be a string, got {type(key).__name__}')
    return key if _BARE_KEY.fullmatch(key) else _format_str(key)


def _format_value(value: Any) -> str:
    if isinstance(value, bool):
        return 'true' if value else 'false'
    if isinstance(value, int):
        return str(value)
    if isinstance(value, float):
        if not math.isfinite(value):
            raise ValueError(f'non-finite float cannot be written to TOML: {value!r}')
        return repr(value)
    if isinstance(value, str):
        return _format_str(value)
    if isinstance(value, datetime.datetime):
        return value.isoformat()
    if isinstance(value, datetime.date):
        return value.isoformat()
    if isinstance(value, datetime.time):
        if value.tzinfo is not None:
            raise ValueError('TOML does not support offset times')
        return value.isoformat()
    if isinstance(value, list):
        return '[' + ', '.join(_format_value(item) for item in value) + ']'
    if isinstance(value, dict):
        pairs = ', '.join(f'{_format_key(k)} = {_format_value(v)}' for k, v in value.items())
        return '{' + pairs + '}'
    raise TypeError(f'unsupported TOML value type: {type(value).__name__}')


def _is_aot(value: Any) -> bool:
    return isinstance(value, list) and bool(value) and all(isinstance(x, dict) for x in value)


def _write_table(table: dict[str, Any], path: tuple[str, ...], blocks: list[str], *,
                 is_aot_elem: bool = False) -> None:
    scalars = [(k, v) for k, v in table.items() if not isinstance(v, dict) and not _is_aot(v)]
    sections = [(k, v) for k, v in table.items() if isinstance(v, dict) or _is_aot(v)]
    lines = []
    if path and (is_aot_elem or scalars or not sections):
        header = '.'.join(_format_key(part) for part in path)
        lines.append(f'[[{header}]]' if is_aot_elem else f'[{header}]')
    for key, value in scalars:
        lines.append(f'{_format_key(key)} = {_format_value(value)}')
    if lines:
        blocks.append('\n'.join(lines))
    for key, value in sections:
        subpath = (*path, key)
        if isinstance(value, dict):
            _write_table(value, subpath, blocks, is_aot_elem=False)
        else:
            for item in value:
                _write_table(item, subpath, blocks, is_aot_elem=True)


def dump_toml(data: dict[str, Any]) -> str:
    """Serialize a nested dict to TOML using stdlib only and verify exact round-trip."""
    if not isinstance(data, dict):
        raise TypeError(f'top-level TOML value must be a table, got {type(data).__name__}')
    blocks: list[str] = []
    _write_table(data, (), blocks)
    rendered = ('\n\n'.join(blocks) + '\n') if blocks else ''
    if tomllib.loads(rendered) != data:
        raise ValueError('serialized TOML failed round-trip verification')
    return rendered


def effective_spec(task_dir: Path, spec: dict[str, Any]) -> tuple[dict[str, Any], str | None]:
    """Merge ``defaults.toml`` if present; return ``(merged_spec, rendered_text_or_None)``."""
    defaults_path = defaults_for(task_dir)
    if defaults_path is None:
        return spec, None
    defaults = load_defaults(defaults_path)
    merged = merge_defaults(defaults, spec)
    try:
        rendered = dump_toml(merged)
    except (ValueError, TypeError) as e:
        raise ConfigError(f'{task_dir / "task.toml"}: {e}') from None
    return merged, rendered
