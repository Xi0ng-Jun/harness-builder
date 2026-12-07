"""Start DSH for one solver run, with the researcher's fixed settings applied.

The task comes on stdin; DSH's event stream goes to stdout, which the run keeps, and its
home folder (profile and session files) is under the run's log folder. A harness changes
DSH in two ways, both read from the harness folder:

  plugins/cordis.patch.json   extra local plugins (see ``plugin_args``)
  product/                    edited DSH source files, loaded in place of the shipped ones
"""
import json
import os
from pathlib import Path
import re
import sys

PRODUCT = '/opt/hb/product'  # the read-only runtime folder
FIXED = '/opt/hb/fixed.json'  # read-only; not taken from the environment, which start controls


def plugin_args(harness):
    """``--patch`` for the harness's own plugins, which may only add rows under plugins/."""
    root = harness / 'plugins'
    patch = root / 'cordis.patch.json'
    if root.is_symlink() or patch.is_symlink():
        raise ValueError('plugins/ and its patch must not be links')
    if not patch.exists():
        return []
    rows = json.loads(patch.read_text(encoding='utf-8'))
    if not isinstance(rows, list):
        raise ValueError('expected a JSON list in plugins/cordis.patch.json')
    ids = set()
    for item in rows:
        if not isinstance(item, dict) or set(item) != {'insert'} or not isinstance(item['insert'], list):
            raise ValueError('a harness patch may only insert plugin rows')
        for row in item['insert']:
            if not isinstance(row, dict) or set(row) - {'name', 'id', 'config'}:
                raise ValueError('invalid plugin row')
            ident, name = row.get('id'), row.get('name')
            if not isinstance(ident, str) or not re.fullmatch(r'hb-local-[a-z0-9-]+', ident) or ident in ids:
                raise ValueError('plugin row ids must be unique and start with hb-local-')
            ids.add(ident)
            if not isinstance(name, str) or not re.fullmatch(r'\./(?:[\w-]+/)*[\w-]+\.mjs', name):
                raise ValueError('a plugin entry must be ./name.mjs under plugins/')
            entry = root / name
            if entry.resolve(strict=True) != entry or not entry.is_file():
                raise ValueError('a plugin entry must be a regular file')
            if not isinstance(row.get('config', {}), dict):
                raise ValueError('a plugin config must be an object')
    return ['--patch', str(patch)]


def route(home: Path, base: str, model_name: str, effort: str | None = None) -> Path:
    """Write ``home/route.yml`` directing DSH to ``base`` and ``model_name`` with auxiliary plugins off."""
    model = {'provider': 'deepseek-official', 'model': model_name}
    provider = {'baseURL': base, 'apiKeyEnv': 'HB_MODEL_KEY'}  # the key's name, never the key
    if effort:
        model['reasoningEffort'] = provider['reasoningEffort'] = effort
    overlay = home / 'route.yml'  # JSON is valid YAML
    overlay.write_text(json.dumps([
        # The shipped title generator makes an extra call without thinking; session
        # logs and the plugin inventory would be sent as extra request fields.
        {'id': 'session-title-llm', 'disabled': True},
        {'id': 'session-log-deepseek', 'disabled': True},
        {'id': 'plugin-package-inventory-deepseek', 'disabled': True},
        {'id': 'agent-default-model', 'config': model},
        {'id': 'llm-deepseek', 'config': provider},
    ]))
    return overlay


def environment(home: Path, base: str) -> dict[str, str]:
    """Environment for DSH with inherited DSH_/DEEPSEEK_ stripped and ``DSH_HOME`` set."""
    env = {k: v for k, v in os.environ.items() if not k.startswith(('DSH_', 'DEEPSEEK_'))}
    env.update(DSH_HOME=str(home), DSH_TELEMETRY_DISABLED='1', DEEPSEEK_BASE_URL=base)
    return env


def launch(fixed, argv):
    if argv:
        raise ValueError('the DSH launcher takes the task on stdin and no arguments')
    settings = fixed['settings']
    if settings.keys() - {'reasoning_effort'}:
        raise ValueError('unsupported DSH solver setting')
    effort = settings.get('reasoning_effort')
    if effort is not None and effort not in ('high', 'max'):
        raise ValueError('unsupported DSH reasoning effort')
    base = os.environ['HB_MODEL_URL']
    harness = Path(os.environ['HB_HARNESS']).resolve(strict=True)
    home = Path(os.environ.get('HB_LOGS', '/logs/agent/hb')) / 'dsh-home'
    home.mkdir(parents=True, exist_ok=True)
    overlay = route(home, base, fixed['model'], effort)
    # With edited source in the harness, the runtime's loader reads it from $HB_HARNESS/product.
    binary = PRODUCT + '/bin/' + ('dsh-from-snapshot' if (harness / 'product').is_dir() else 'dsh')
    os.execve(binary, [binary, 'headless', *plugin_args(harness), '--patch', str(overlay), '--json',
                       '--permission-mode', 'danger-full-access', '--approval-policy', 'never', '-'],
              environment(home, base))


if __name__ == '__main__':
    launch(json.loads(Path(FIXED).read_bytes()), sys.argv[1:])
