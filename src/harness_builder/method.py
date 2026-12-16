"""Packaged research methods. Dynamic session state is not part of their identity."""
from hashlib import sha256
import json
from pathlib import Path
import tomllib

from .project_paths import ConfigError

ROOT = Path(__file__).parent / 'methods'
TEMPLATES = {'default': ('brief.md',), 'research-v1': ('brief.md', 'progress.md'),
             'research-v2': ('brief.md', 'progress.md', 'engineering.md', 'researcher.md')}


def load(name: str) -> dict:
    if name not in TEMPLATES:
        raise ConfigError(f'unknown developer method {name!r}; available: {", ".join(TEMPLATES)}')
    folder = ROOT / name
    try:
        config = tomllib.loads((folder / 'method.toml').read_text(encoding='utf-8'))
        templates = {key: (folder / key).read_text(encoding='utf-8') for key in TEMPLATES[name]}
    except (OSError, ValueError) as e:
        raise ConfigError(f'developer method {name!r}: {e}') from e
    tools = config.get('tools')
    if (set(config) != {'protocol', 'tools'} or type(config['protocol']) is not int
            or config['protocol'] != 1 or not isinstance(tools, list) or not tools
            or not all(isinstance(t, str) and t for t in tools) or len(set(tools)) != len(tools)
            or not all(text.strip() for text in templates.values())):
        raise ConfigError(f'invalid developer method resources in {folder}')
    data = dict(config, name=name, templates=templates)
    raw = json.dumps(data, sort_keys=True, separators=(',', ':'), ensure_ascii=False)
    return dict(data, method_id=sha256(raw.encode('utf-8')).hexdigest())
