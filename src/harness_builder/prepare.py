"""First-use native site setup. Never downloads packages or executes a product."""
from __future__ import annotations

import os
from pathlib import Path
import shlex
from tempfile import TemporaryDirectory

from . import planning, project, runtime, task_toml
from .project_paths import ConfigError


def _publish(path, data):
    path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
    with TemporaryDirectory(dir=path.parent) as tmp:
        draft = Path(tmp) / 'site.toml'
        draft.write_text(task_toml.dump_toml(data), encoding='utf-8')
        draft.chmod(0o600)
        project.load_site(draft)
        os.link(draft, path)  # Publish only a complete file; never replace another writer's site.


def run(ns):
    from .portable import ADAPTER, WARNING, capabilities
    root = Path.cwd()
    if ns.local and (ns.site or os.environ.get('HB_SITE')):
        raise ConfigError('For --local, omit --site and unset HB_SITE first.')
    local = root / project.SITE_NAME
    if local.is_symlink() and ns.local:
        raise ConfigError('Refusing linked local site.toml')
    found = (local if local.exists() else None) if ns.local else project.find_site(ns.site, root, required=False)
    path = found or (local if ns.local else project.HOME_SITE.expanduser())
    key = ns.key_env or 'ANTHROPIC_AUTH_TOKEN'
    url = ns.url_env or 'ANTHROPIC_BASE_URL'
    if not all(project.ENV_VAR.fullmatch(v) for v in (url, key)) or url == key:
        raise ConfigError('Give distinct environment variable names, not credentials.')
    data = dict(backend='trusted-native', reserve_seconds=1, stop_grace_seconds=10,
                models=dict(upstream_url='${' + url + '}', upstream_key_env=key, auth=ns.auth or 'x-api-key'),
                developer=dict(args=[]), products={'portable': {'path': str(ADAPTER / 'harness'), 'adapter': str(ADAPTER)}})
    if ns.model:
        data['default_model'] = ns.model
    if found:
        site = project.load_site(found)
        settings = project.upstream_settings(site.models)
        if (ns.model and ns.model != site.default_model or ns.key_env and ns.key_env != settings['key_env'] or
                ns.url_env and settings['url'] != '${' + ns.url_env + '}' or
                ns.auth and (settings['auth_header'], settings['auth_prefix']) !=
                (('authorization', 'Bearer ') if ns.auth == 'bearer' else ('x-api-key', ''))):
            raise ConfigError(f'SITE_CONFLICT: {path} differs. Use --local in a fresh directory.')
        models, products, adapters = site.models, site.products, site.descriptions
    else:
        models, products, adapters = data['models'], {'portable': ADAPTER / 'harness'}, {'portable': ADAPTER}
    issues, rows = [], []
    for name, dest in products.items():
        problem = runtime.problem(dest, adapters[name])
        if problem:
            issues.append(planning.issue('PRODUCT_INVALID', f'products.{name}.path', problem))
        rows.append(dict(name=name, path=str(dest), action='invalid' if problem else 'reuse'))
    created = False
    action = 'plan' if (root / project.PROJECT_NAME).is_file() else 'connect'
    command = ['hb-host', *(['--site', str(path)] if ns.site else []), action]
    if issues:
        action, command = 'resolve_issues', None
    elif not found and ns.apply:
        _publish(path, data)
        created = True
    elif not found:
        action = 'confirm_site'
        command = ['hb-host', 'prepare', *(['--local'] if ns.local else []), '--apply']
        for flag in ('key_env', 'url_env', 'auth', 'model'):
            if value := getattr(ns, flag):
                command.extend(['--' + flag.replace('_', '-'), value])
        issues.append(planning.issue('SITE_REQUIRED', str(path), 'Register the bundled native runtime.', user=True))
    address = models['upstream_url']
    return dict(site=str(path), created=created, ready=not issues, issues=issues, next_action=action,
                backend='trusted-native', isolation=False, warning=WARNING, host=capabilities(),
                default_model=site.default_model if found else ns.model, next_command=command, products=rows,
                key_env=models['upstream_key_env'], key_configured=bool(os.getenv(models['upstream_key_env'])),
                url_env=address[2:-1] if address.startswith('${') and address.endswith('}') else None,
                url_configured=project._url_problem(address, os.environ) is None)


def describe(result):
    lines = [f"Site: {result['site']}" + (' (created)' if result['created'] else ''),
             result['warning']]
    lines.extend(f"{r['action']}: {r['name']} at {r['path']}" for r in result['products'])
    address = '$' + result['url_env'] if result['url_env'] else 'service address'
    lines.append(f"Model key ${result['key_env']}: {'configured' if result['key_configured'] else 'missing'}; "
                 f"{address}: {'configured' if result['url_configured'] else 'missing or invalid'} (not probed)")
    lines.extend(i['message'] for i in result['issues'])
    if result.get('default_model'):
        lines.append('Guided setup model: ' + result['default_model'])
    if result['next_command']:
        lines.append('Next: ' + shlex.join(result['next_command']))
    return '\n'.join(lines)
