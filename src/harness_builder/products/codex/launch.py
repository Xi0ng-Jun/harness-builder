"""Start Codex for one solver run, with the researcher's fixed settings applied.

The task comes on stdin; Codex's JSONL event stream goes to stdout, which the run
keeps, and its home folder (copied from ``codex-home/`` if present, plus session files)
is under the run's log folder.
"""
import json
import os
from pathlib import Path
import shutil
import sys

PRODUCT = '/opt/hb/product'  # the read-only runtime folder
FIXED = '/opt/hb/fixed.json'  # read-only; not taken from the environment, which start controls
PROVIDER = 'hb'
EFFORTS = ('low', 'medium', 'high', 'xhigh')


def overrides(base: str, model: str, effort: str | None = None) -> list[str]:
    """Return ``-c key=value`` flags locking Codex to the gateway model, provider, and effort."""
    pairs: list[tuple[str, object]] = [
        ('model', model),
        ('model_provider', PROVIDER),
        (f'model_providers.{PROVIDER}.name', 'harness-builder model exit'),
        (f'model_providers.{PROVIDER}.base_url', base.rstrip('/') + '/v1'),
        (f'model_providers.{PROVIDER}.env_key', 'HB_MODEL_KEY'),
        (f'model_providers.{PROVIDER}.wire_api', 'responses'),
        (f'model_providers.{PROVIDER}.requires_openai_auth', False),
        (f'model_providers.{PROVIDER}.supports_websockets', False),
        ('web_search', 'disabled'),
        ('analytics.enabled', False),
        ('otel.exporter', 'none'),
    ]
    if effort is not None:
        pairs.append(('model_reasoning_effort', effort))
    args = []
    for key, value in pairs:
        args += ['-c', f'{key}={json.dumps(value)}']
    return args


def environment(home: Path, runtime_dir: str) -> dict[str, str]:
    """Environment for Codex with inherited CODEX_/OPENAI_ stripped and ``CODEX_HOME`` set."""
    env = {k: v for k, v in os.environ.items() if not k.startswith(('CODEX_', 'OPENAI_'))}
    path = env.get('PATH', '')
    bin_dir = runtime_dir.rstrip('/') + '/bin'
    env['PATH'] = f'{path}:{bin_dir}' if path else bin_dir
    env['CODEX_HOME'] = str(home)
    return env


def command(runtime_dir: str, config: list[str]) -> list[str]:
    binary = runtime_dir.rstrip('/') + '/bin/codex'
    return [
        binary,
        'exec',
        '--json',
        '--skip-git-repo-check',
        '--dangerously-bypass-approvals-and-sandbox',
        *config,
        '-',
    ]


def _copy_codex_home(harness: Path, home: Path) -> None:
    src = harness / 'codex-home'
    if src.is_symlink():
        raise ValueError('codex-home must not be a symbolic link')
    if not src.exists():
        return
    if not src.is_dir():
        raise ValueError('codex-home must be a directory')
    if (src / 'auth.json').exists() or (src / 'auth.json').is_symlink():
        raise ValueError('codex-home must not contain auth.json')
    for root, dirs, files in os.walk(src, followlinks=False):
        for name in (*dirs, *files):
            if (Path(root) / name).is_symlink():
                raise ValueError('codex-home must not contain symbolic links')
    shutil.copytree(src, home, dirs_exist_ok=True)


def launch(fixed, argv):
    if argv:
        raise ValueError('the Codex launcher takes the task on stdin and no arguments')
    settings = fixed['settings']
    if settings.keys() - {'reasoning_effort'}:
        raise ValueError('unsupported Codex solver setting')
    effort = settings.get('reasoning_effort')
    if effort is not None and effort not in EFFORTS:
        raise ValueError('unsupported Codex reasoning effort')
    base = os.environ['HB_MODEL_URL']
    _ = os.environ['HB_MODEL_KEY']
    harness = Path(os.environ['HB_HARNESS']).resolve(strict=True)
    home = Path(os.environ.get('HB_LOGS', '/logs/agent/hb')) / 'codex-home'
    home.mkdir(parents=True, exist_ok=True)
    _copy_codex_home(harness, home)
    args = command(PRODUCT, overrides(base, fixed['model'], effort))
    os.execve(args[0], args, environment(home, PRODUCT))


if __name__ == '__main__':
    launch(json.loads(Path(FIXED).read_bytes()), sys.argv[1:])
