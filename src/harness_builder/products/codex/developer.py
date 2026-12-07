"""Launch Codex as the development agent, using the sandbox gateway and public brief."""
import json
import os
from pathlib import Path
import sys

PRODUCT = '/opt/hb/product'
PROVIDER = 'hb'
EFFORTS = ('low', 'medium', 'high', 'xhigh')


def _overrides(base: str, model: str, effort: str | None = None) -> list[str]:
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


def _environment(home: Path, runtime_dir: str) -> dict[str, str]:
    env = {k: v for k, v in os.environ.items() if not k.startswith(('CODEX_', 'OPENAI_'))}
    path = env.get('PATH', '')
    bin_dir = runtime_dir.rstrip('/') + '/bin'
    env['PATH'] = f'{path}:{bin_dir}' if path else bin_dir
    env['CODEX_HOME'] = str(home)
    return env


def develop(argv):
    """Run Codex in its workspace with the fixed brief on stdin."""
    if not argv:
        effort = None
    elif len(argv) == 2 and argv[0] == '--effort' and argv[1] in EFFORTS:
        effort = argv[1]
    else:
        raise SystemExit('codex developer supports only no arguments or --effort low|medium|high|xhigh')
    base = os.environ['HB_MODEL_URL']
    model = os.environ['HB_MODEL']
    _ = os.environ['HB_MODEL_KEY']
    root = os.environ.get('HOME') or os.environ['HB_WORKSPACE']
    home = Path(root) / '.codex'
    home.mkdir(parents=True, exist_ok=True)
    with open(os.environ['HB_BRIEF'], 'rb') as brief:
        os.dup2(brief.fileno(), 0)
    runtime_dir = os.environ.get('HB_DEVELOPER_RUNTIME', PRODUCT)
    binary = runtime_dir.rstrip('/') + '/bin/codex'
    args = [
        binary,
        'exec',
        '--json',
        '--skip-git-repo-check',
        '--dangerously-bypass-approvals-and-sandbox',
        *_overrides(base, model, effort),
        '-',
    ]
    os.execve(binary, args, _environment(home, runtime_dir))


if __name__ == '__main__':
    develop(sys.argv[1:])
