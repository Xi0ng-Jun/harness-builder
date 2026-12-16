"""Host-side intake, separate from the solver and developer sessions."""
import os
from pathlib import Path
import subprocess
import sys
from tempfile import TemporaryDirectory
import time
from urllib.parse import urlsplit

from . import planning, project, runtime, window
from .gateway import Gateway, expand_env, secret_envs, upstream_settings
from .project_paths import ConfigError


def guide():
    source = Path(__file__).resolve().parents[2] / 'skills/hb-operator/SKILL.md'
    installed = Path(sys.prefix) / 'share/harness-builder/SKILL.md'
    return (source if source.is_file() else installed).read_text(encoding='utf-8')


def _service(path):
    if window.intake_deadline():
        return {'probed': False, 'check_in_original_terminal': True}
    models = project.load_site(path).models if path else {
        'upstream_url': '${ANTHROPIC_BASE_URL}', 'upstream_key_env': 'ANTHROPIC_AUTH_TOKEN'}
    result = {'probed': False}
    for role in ('developer', 'solver'):
        cfg = upstream_settings(models, role)
        url = cfg['url']
        variable = url[2:-1] if url.startswith('${') and url.endswith('}') else ''
        result[role] = dict(key_env=cfg['key_env'], key_configured=bool(os.getenv(cfg['key_env'])),
                            url_env=variable if project.ENV_VAR.fullmatch(variable) else None,
                            url_configured=project._url_problem(url, os.environ) is None)
    return result


def inspect(root, site):
    # The delegate decides what is authorized to open. Never traverse a data tree here.
    files = {'scripts': [], 'tables': [], 'documents': [], 'folders': []}
    for p in sorted(root.iterdir()):
        if p.name.startswith('.') or p.is_symlink() or p.name in ('state', 'output', 'task-check', 'scenario'):
            continue
        if p.is_dir():
            files['folders'].append(p.name)
        elif p.is_file():
            for category, extensions in [('scripts', ('.py', '.sh', '.js', '.ts')),
                                         ('tables', ('.csv', '.jsonl')), ('documents', ('.md', '.txt'))]:
                if p.suffix.lower() in extensions:
                    files[category].append(p.name)
    machine = project.find_site(site, root, required=False)
    action = 'prepare' if not machine else 'plan' if (root / project.PROJECT_NAME).exists() else 'inspect'
    return planning.incomplete([], stage='start', inventory=files, site=str(machine) if machine else None,
        next_action=action, guide_command=['hb-host', '--json', 'guide'], model_service=_service(machine),
        next_command=['hb-host', *(['--site', site] if site else []), '--json',
                      *({'prepare': ['prepare', '--product', 'claude-code'], 'plan': ['plan'],
                         'inspect': ['connect']}[action])],
        decisions=['fixed scoring rule and examples', 'public vs reserved cases', 'editable files and materials',
                   'model, limits and authorization'], deadline=window.intake_deadline())


def launch(ns):
    if not sys.stdin.isatty() or not sys.stdout.isatty():
        raise ConfigError('Use start in a terminal, or hb-host --json start for an external operator.')
    path = project.find_site(ns.site, Path.cwd(), required=False)
    if not path:
        raise ConfigError('Run hb-host prepare --product claude-code first. See hb-host guide for setup.')
    machine = project.load_site(path)
    package = machine.products.get('claude-code')
    if not package or runtime.problem(package, runtime.built_in('claude-code')):
        raise ConfigError('Register the Claude Code package with prepare --product claude-code, or use hb-host guide.')
    binary = package / 'bin/claude'
    cfg = upstream_settings(machine.models, 'developer')
    key = os.environ.get(cfg['key_env'])
    if not key:
        raise ConfigError(f"Set ${cfg['key_env']} in your terminal, not in the project or chat.")
    if problem := project._url_problem(cfg['url'], os.environ):
        raise ConfigError(problem)
    url = expand_env(cfg['url'])
    proxy = Gateway(upstream_url=url, upstream_key=key, auth_header=cfg['auth_header'], auth_prefix=cfg['auth_prefix'])
    model = ns.model or os.getenv('HB_INTAKE_MODEL') or os.getenv('ANTHROPIC_MODEL') or input('Intake model: ').strip()
    if not model.strip() or ns.requests < 1:
        raise ConfigError('Specify a model and a positive intake request limit.')
    deadline = window.start(ns.time_limit)
    print(f'Host intake: {Path.cwd()}\nSite: {path}\nAgent: {binary}\nService: {urlsplit(url).hostname} / {model}')
    print(f'Up to {ns.requests} intake requests. Stop by {window.check(deadline)} (including handoff).')
    print('Use only in a trusted directory. This is an interactive host agent, not a sandbox.\n'
          'It can read project files, send context to the service and request local changes. No experiment authorized.')
    if input('Trust this project and site, and authorize intake model calls? [y/N] ').strip().lower() not in ('yes', 'y'):
        return 0
    request = ns.request or 'Help me adapt this project for automatic optimization. Ask me about missing decisions.'
    with TemporaryDirectory(prefix='hb-intake-') as tmp, proxy:
        names = ('HOME', 'USER', 'LOGNAME', 'SHELL', 'LANG', 'LC_ALL', 'LC_CTYPE', 'TERM', 'COLORTERM',
                 'TMPDIR', 'TZ', 'XDG_RUNTIME_DIR', 'DOCKER_HOST', 'DOCKER_CONTEXT', 'DOCKER_CONFIG')
        env = {k: os.environ[k] for k in names if k in os.environ and k not in secret_envs(machine.models)}
        token = proxy.issue('intake', 'intake', model, {'requests': ns.requests})
        env.update(ANTHROPIC_BASE_URL=proxy.url, ANTHROPIC_API_KEY=token, ANTHROPIC_MODEL=model,
                   CLAUDE_CONFIG_DIR=tmp, DISABLE_NON_ESSENTIAL_MODEL_CALLS='1',
                   CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC='1', DISABLE_AUTOUPDATER='1',
                   NO_PROXY='localhost,127.0.0.1,::1', HB_SITE=str(path),
                   HB_INTAKE_DEADLINE=str(deadline), PATH=str(Path(sys.executable).parent) + os.pathsep + os.environ['PATH'])
        instructions = guide() + f'''\nThis is built-in INTAKE ONLY. Hard deadline: {window.check(deadline)}.
Use hb-host --json start for inventory, never launch another session. The authorized intake model is {model}.
The host credentials are withheld. Do not configure them here. Do not run paid trials, go, or exams.
Use the shared tools to prepare and validate, repair adapters (not the fixed rule), then hand off to the user
in the original terminal. Show the project path, remaining time, exact next command, and unverified items.'''
        args = [str(binary), '--bare', '--model', model, '--permission-mode', 'default', '--setting-sources', 'user',
                '--append-system-prompt', instructions, 'Intake request: ' + request]
        try:
            result = subprocess.run(args, env=env, timeout=max(0, deadline - time.time()))
        except subprocess.TimeoutExpired:
            raise window.Expired from None
        finally:
            usage = proxy.close(token, wait=0)
            print(f"Intake requests: {usage['requests']}. No run or exam authorized by start.")
    return result.returncode
