"""Host-side intake, separate from the solver and developer sessions."""
from contextlib import suppress
import os
from pathlib import Path
import subprocess
import sys
import termios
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


def inspect(root, site, *, discover=False, scripts=(), tables=()):
    # Default inventory is top-level names only. Deeper inspection is opt-in.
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
    from importlib.metadata import PackageNotFoundError, version
    extra = {}
    try:
        extra['version'] = version('harness-builder')
    except PackageNotFoundError:
        extra['version'] = 'source'
    if machine:
        station = project.load_site(machine)
        extra['default_model'] = station.default_model
        extra['products'] = {name: 'available' if not runtime.problem(path, station.descriptions[name]) else 'check'
                             for name, path in station.products.items() if name in runtime.BUILT_IN}
    if discover or scripts or tables:
        from . import discovery, input_table, paired
        info = discovery.inspect(root)
        extra['discovery'] = info
        extra['interfaces'] = {name: paired.interface(discovery.allowed_file(root, name, info)) for name in scripts}
        extra['columns'] = {name: input_table.columns(discovery.allowed_file(root, name, info, table=True))
                            for name in tables}
    action = 'prepare' if not machine else 'plan' if (root / project.PROJECT_NAME).exists() else 'inspect'
    return planning.incomplete([], stage='start', inventory=files, site=str(machine) if machine else None,
        next_action=action, guide_command=['hb-host', '--json', 'guide'], model_service=_service(machine),
        next_command=['hb-host', *(['--site', site] if site else []), '--json',
                      *({'prepare': ['prepare', '--product', 'claude-code'], 'plan': ['plan'],
                         'inspect': ['connect']}[action])],
        decisions=['fixed scoring rule and examples', 'public vs reserved cases', 'editable files and materials',
                   'model, limits and authorization'], deadline=window.intake_deadline(), **extra)


def _interactive(args, env, deadline):
    # The child shares the shell's tty and open file descriptions. A timeout
    # kills it without letting its UI restore raw mode or mouse reporting.
    attrs = termios.tcgetattr(0) if os.isatty(0) else None
    blocking = {fd: os.get_blocking(fd) for fd in (0, 1, 2) if os.isatty(fd)}
    clean = False
    try:
        remaining = deadline - time.time()
        if remaining <= 0:
            raise window.Expired
        result = subprocess.run(args, env=env, timeout=remaining)
        clean = result.returncode == 0
        return result.returncode
    except subprocess.TimeoutExpired:
        raise window.Expired from None
    finally:
        for fd, previous in blocking.items():
            with suppress(OSError):
                os.set_blocking(fd, previous)
        if not clean and 1 in blocking and env.get('TERM') != 'dumb':
            with suppress(OSError):
                os.write(1, b'\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l\x1b[?1004l'
                            b'\x1b[?2004l\x1b[?2026l\x1b[?1049l\x1b[0m\x1b[?25h\r\n')
        if attrs is not None:
            with suppress(termios.error, OSError):
                termios.tcsetattr(0, termios.TCSANOW, attrs)
                if not clean:
                    termios.tcflush(0, termios.TCIFLUSH)


def intake_model(ns, machine):
    return (ns.model or os.getenv('HB_INTAKE_MODEL') or os.getenv('ANTHROPIC_MODEL') or
            machine.default_model or input('Intake model: ').strip())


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
    model = intake_model(ns, machine)
    if ns.requests is None:
        ns.requests = 40
    if not model.strip() or ns.requests < 1:
        raise ConfigError('Specify a model and a positive intake request limit.')
    deadline = window.start(ns.time_limit)
    print(f'Host intake: {Path.cwd()}\nSite: {path}\nAgent: {binary}\nService: {urlsplit(url).hostname} / {model}')
    print(f'Up to {ns.requests} intake requests. Stop by {window.check(deadline)} (including handoff).')
    print('Manual permissions: stay available for prompts. Waiting counts toward the time limit.')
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
            return _interactive(args, env, deadline)
        except window.Expired:
            print('Intake timed out. Review progress with hb-host plan.' if Path(project.PROJECT_NAME).is_file()
                  else 'Intake timed out. No project.toml here. Review local files before starting again.')
            raise
        finally:
            usage = proxy.close(token, wait=0)
            print(f"Intake requests: {usage['requests']}. No run or exam authorized by start.")
