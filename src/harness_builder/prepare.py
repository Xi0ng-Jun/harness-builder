"""First-use site setup. Preview never starts Docker or executes a product."""
from __future__ import annotations

import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
from tempfile import TemporaryDirectory

from . import evaluation, planning, product_install, project, runtime, task_toml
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
    root = Path.cwd()
    if ns.pull_image and not ns.install:
        raise ConfigError('--pull-image requires --install (allows downloads).')
    if ns.local and (ns.site or os.environ.get('HB_SITE')):
        raise ConfigError('For --local, omit --site and unset HB_SITE first; both override local files.')
    local = root / project.SITE_NAME
    if local.is_symlink() and (ns.local or not local.exists()):
        raise ConfigError('Refusing linked local site.toml')
    found = (local if local.exists() else None) if ns.local else project.find_site(ns.site, root, required=False)
    path = found or (local if ns.local else project.HOME_SITE.expanduser())
    if found:
        site = project.load_site(found)
        image = site.developer['image']
        products = site.products
        settings = project.upstream_settings(site.models)
        if (ns.model and ns.model != site.default_model or
                ns.runtime_dir and any(dest != Path(ns.runtime_dir).expanduser().resolve() / name
                                   for name, dest in products.items()) or
                ns.product and not set(ns.product).issubset(products) or
                ns.key_env and ns.key_env != settings['key_env'] or
                ns.url_env and settings['url'] != '${' + ns.url_env + '}' or
                ns.auth and (settings['auth_header'], settings['auth_prefix']) !=
                (('authorization', 'Bearer ') if ns.auth == 'bearer' else ('x-api-key', ''))):
            raise ConfigError(f'SITE_CONFLICT: {path} differs. Omit creation options or use --local in a fresh directory.')
    else:
        key = ns.key_env or 'ANTHROPIC_AUTH_TOKEN'
        url = ns.url_env or 'ANTHROPIC_BASE_URL'
        if not all(project.ENV_VAR.fullmatch(v) for v in (url, key)) or url == key:
            raise ConfigError('Give distinct environment variable names for --url-env and --key-env, never values.')
        image = project.PYTHON_IMAGE
        base = (Path(ns.runtime_dir).expanduser() if ns.runtime_dir else
                Path.home() / '.local/share/harness-builder/runtimes').resolve()
        products = {name: base / name for name in ns.product or ('dsh', 'claude-code')}
        local_harbor = Path(sys.executable).with_name('harbor')
        harbor = str(local_harbor) if not shutil.which('harbor') and local_harbor.is_file() else 'harbor'
        data = dict(harbor=harbor, reserve_seconds=20, stop_grace_seconds=10,
                    models=dict(upstream_url='${' + url + '}', upstream_key_env=key, auth=ns.auth or 'x-api-key'),
                    developer=dict(image=image, args=[]),
                    products={name: {'path': str(dest)} for name, dest in products.items()})
        if ns.model:
            data['default_model'] = ns.model
    models = site.models if found else data['models']
    issues, rows, missing = [], [], []
    if not evaluation.pinned(image):
        issues.append(planning.issue('IMAGE_NOT_PINNED', 'developer.image',
                      f'Pin the developer image in {path} to image@sha256:digest.'))
    for name, dest in products.items():
        if ns.product and name not in ns.product:
            continue
        problem = runtime.problem(dest, site.descriptions[name] if found else runtime.built_in(name))
        state = 'reuse'
        if problem:
            if not found and not dest.is_symlink() and (not dest.exists() or (dest.is_dir() and not any(dest.iterdir()))):
                product_install._validate_dest(dest)
                missing.append(name)
                state = 'install'
            else:
                issues.append(planning.issue('PRODUCT_INVALID', f'products.{name}.path', problem))
                state = 'invalid'
        rows.append(dict(name=name, path=str(dest), action=state))
    created = False
    command = None
    action = 'resolve_issues'
    if ns.pull_image and not issues:
        if subprocess.run(['docker', 'image', 'inspect', image], stdout=subprocess.DEVNULL,
                          stderr=subprocess.DEVNULL).returncode:
            print(f'Preparing {image} ...', file=sys.stderr, flush=True)
            if subprocess.run(['docker', 'pull', image], stdout=sys.stderr).returncode:
                raise ConfigError('IMAGE_UNAVAILABLE: prepare the pinned image on this Docker host and retry.')
    if not found and not issues:
        if ns.install or (ns.apply and not missing):
            for row in rows:
                if row['action'] == 'install':
                    name = row['name']
                    print(f'Installing {name} via {product_install.NODE_IMAGE} ...', file=sys.stderr, flush=True)
                    product_install.install(name, products[name])
                    if problem := runtime.problem(products[name], runtime.built_in(name)):
                        raise ConfigError(problem)
                    row['action'] = 'installed'
            _publish(path, data)
            created = True
        else:
            action = 'confirm_install' if missing else 'confirm_site'
            args = ['prepare']
            if ns.local:
                args.append('--local')
            for flag in ('runtime_dir', 'key_env', 'url_env', 'auth', 'model'):
                if value := getattr(ns, flag):
                    args.extend(['--' + flag.replace('_', '-'), value])
            for product in ns.product or []:
                args.extend(['--product', product])
            command = ['hb-host', *args, '--install' if missing else '--apply']
            issues.append(planning.issue('INSTALL_REQUIRED' if missing else 'SITE_REQUIRED', str(path),
                'Download missing runtimes and create site.toml.' if missing else 'Register existing runtimes.', user=True))
    if not issues:
        action = 'plan' if (root / project.PROJECT_NAME).is_file() else 'init'
        if action == 'init' and (ns.product == ['claude-code'] or set(products) == {'claude-code'}):
            action = 'connect'
        command = ['hb-host', *(['--site', str(path)] if ns.site else []), action]
    return dict(site=str(path), created=created, ready=not issues, issues=issues, next_action=action,
                default_model=site.default_model if found else ns.model,
                next_command=command, products=rows, developer_image=image,
                installer_image=product_install.NODE_IMAGE if missing else None,
                key_env=models['upstream_key_env'], key_configured=bool(os.getenv(models['upstream_key_env'])),
                url_env=models['upstream_url'][2:-1] if models['upstream_url'].startswith('${') and
                project.ENV_VAR.fullmatch(models['upstream_url'][2:-1]) else None,
                url_configured=project._url_problem(models['upstream_url'], os.environ) is None)


def describe(result):
    lines = [f"Site: {result['site']}" + (' (created)' if result['created'] else ''),
             f"Developer sandbox: {result['developer_image']}"]
    if result['installer_image']:
        lines.append(f"Runtime installer only: {result['installer_image']} (Docker + npm)")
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
