"""Local configuration CLI, staged resources and developer launch integration."""
import json
import os
from pathlib import Path
import sys

import pytest

from harness_builder import cli, project, runtime, scenario
from harness_builder.develop import copy_practice_tasks, make_sandbox, DevSession
from harness_builder.harness_repo import tree_hash
from harness_builder.sandbox import Layout, install_bin
from harness_builder.setup import PROTECTED


HOST_CONFIG = '''harbor = "/usr/bin/true"
runtime_store = "store"
reserve_seconds = 20
stop_grace_seconds = 10
gateway_wait_share_max = 0.9

[models]
upstream_url = "https://example.invalid"
upstream_key_env = "HB_UPSTREAM_KEY"

[developer]
image = "example-developer-image"
command = ["/opt/hb/product/bin/claude"]
'''


@pytest.fixture
def configured(tmp_path, monkeypatch, capsys):
    monkeypatch.chdir(tmp_path)
    assert cli.main(['new', 'study']) == 0
    capsys.readouterr()
    root = tmp_path / 'study'
    monkeypatch.chdir(root)
    for name, entry in [('dsh', 'dsh'), ('claude-code', 'claude')]:
        binary = root / f'example-{name.split("-")[0]}-runtime' / 'bin' / entry
        binary.parent.mkdir(parents=True)
        binary.write_text('#!/bin/sh\nexit 99\n')
        binary.chmod(0o755)
    # Paths are site-relative, even when it is outside the current project.
    site = tmp_path / 'standalone.toml'
    site.write_text(HOST_CONFIG + ''.join(
        f'\n[products.{name}]\nsource = "study/{folder.name}"\nsha256 = "{tree_hash(folder)}"\n'
        for name, folder in [('dsh', root / 'example-dsh-runtime'),
                             ('claude-code', root / 'example-claude-runtime')]))
    for side in ('practice', 'exam'):
        task = root / 'tasks' / f'example-{side}'
        task.mkdir(parents=True)
        (task / 'instruction.md').write_text(side)
        (task / 'task.toml').write_text('artifacts = ["/out/report"]\n')
        for private in ('solution', 'tests', 'environment'):
            (task / private).mkdir()
            (task / private / 'canary').write_text(f'{side} private {private}')
    return root, site


def test_product_hash_without_site(tmp_path, monkeypatch, capsys):
    monkeypatch.chdir(tmp_path)
    package = Path('runtime'); package.mkdir()
    binary = package / 'solver'; binary.write_bytes(b'local fixture')
    assert cli.main(['product', 'hash', 'runtime']) == 0
    before = capsys.readouterr().out.strip()
    assert before == tree_hash(package)
    binary.chmod(0o755)
    assert cli.main(['product', 'hash', 'runtime']) == 0
    after = capsys.readouterr().out.strip()
    assert after == tree_hash(package) and after != before
    assert cli.main(['product', 'hash', 'nowhere']) == 1
    assert 'cannot hash runtime directory' in capsys.readouterr().err


def test_tiny_first_use_offline(tmp_path, monkeypatch, capsys):
    monkeypatch.chdir(tmp_path)
    assert cli.main(['new', 'blank']) == 0
    assert not (tmp_path / 'blank/tasks').exists()
    assert cli.main(['new', 'tutorial', '--example', 'tiny']) == 0
    assert cli.main(['new', 'tutorial', '--example', 'tiny']) == 1
    monkeypatch.chdir(tmp_path / 'tutorial')
    capsys.readouterr()
    assert cli.main(['tasks', 'check']) == 0
    assert json.loads(capsys.readouterr().out)['static_ok'] is True
    assert 'hb-host baseline' in Path('README.md').read_text()
    for task in Path('tasks').iterdir():
        assert os.access(task / 'tests/test.sh', os.X_OK)
        assert os.access(task / 'solution/solve.sh', os.X_OK)
    assert not Path('state').exists() and not Path('scenario').exists()


def call(site, *args):
    return cli.main(['--site', str(site), *args])


def install(site):
    for name in runtime.PRODUCTS:
        assert call(site, 'product', 'install', name) == 0


def test_cli_build_load_copy_and_view(configured, capsys, tmp_path, monkeypatch):
    root, site = configured
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'upstream-canary')
    install(site)
    capsys.readouterr()
    metadata = Path('tasks/example-exam/environment/fixture.dist-info/METADATA')
    metadata.parent.mkdir()
    metadata.write_text('Name: verifier-fixture')
    assert call(site, 'setup') == 0
    assert (root / 'scenario' / metadata).read_bytes() == metadata.read_bytes()
    summary = json.loads(capsys.readouterr().out)
    assert summary['exam']['objects'] == ['delivered', 'baseline']
    assert summary['exam']['attempts_per_exam_upper_bound'] == 4
    assert summary['development_attempts'].startswith('unknown')
    assert not (root / 'state').exists()
    scene = root / 'scenario'
    assert not (scene / 'developer.py').exists()
    assert 'HB_DEVELOPER_RUNTIME' not in (scene / 'launch.py').read_text()
    s = scenario.load(scene)
    # Solver relay accepts this advertised address and connects to host loopback.
    assert s.models['url_host'] == 'host.docker.internal'
    assert 'listen_host' not in s.models
    assert s.initial_harness == s.compare_folder('baseline')
    assert s.exam_settings['repeats'] == 1 and s.tasks['example-exam'].files is None
    assert s.limits['dev_budget'] == {'requests': 100}
    assert all((scene / argv[-1]).is_file() for argv in s.commands.values())
    assert os.access(s.initial_harness / 'start', os.X_OK)
    data = json.loads((scene / 'site.json').read_bytes())
    assert Path(data['product_runtime']).name == data['product_runtime_sha256']
    assert Path(s.developer['product_runtime']).name == s.developer['product_runtime_sha256']
    assert (scene / 'tasks/example-exam/solution/canary').is_file()
    visible = tmp_path / 'visible'
    copy_practice_tasks(s, visible)
    assert [p.relative_to(visible).as_posix() for p in visible.rglob('*') if p.is_file()] == [
        'example-practice/instruction.md']
    assert 'upstream-canary' not in (scene / 'scenario.json').read_text()
    assert cli.main(['status']) == 0
    assert cli.main(['view', '--out', 'view.html']) == 0
    assert cli.main(['--state', str(root / 'state'), 'view', '--out', 'view2.html']) == 0
    assert (root / 'view.html').is_file() and (root / 'view2.html').is_file()
    saved = tree_hash(scene)
    assert call(site, 'setup') == 1
    assert tree_hash(scene) == saved


@pytest.mark.parametrize('old,new,error', [
    ('example-practice', '..', 'invalid task id'),
    ('example-practice', '.', 'invalid task id'),
    ('practice = ["example-practice"]', 'practice = "practice"', 'named task sets'),
    ('exam = ["example-exam"]', 'exam = ["example-practice"]', 'duplicate task id'),
    ('path = "tasks"', 'path = "tasks"\ngroups = {example-practice="a", example-exam="a"}',
     'both sides'),
    ('requests = 100\n', '', 'missing keys'),
    ('without_model = false', 'without_model = 1', 'expected bool'),
    ('repeats = 1', 'repeats = 0', 'positive integer'),
    ('settings = { reasoning_effort = "high" }', 'settings = { unknown = "high" }', 'not supported'),
    ('paths = ["materials"]', 'paths = ["."]', 'project directory'),
    ('paths = ["materials"]', 'paths = ["tasks/example-exam"]', 'overlap'),
    ('paths = ["materials"]', 'paths = ["state"]', 'overlap'),
    ('paths = ["materials"]', 'paths = ["example-dsh-runtime"]', 'overlap'),
    ('paths = ["materials"]', 'paths = ["../store"]', 'overlap'),
    ('state = "state"', 'state = "tasks/example-exam"', 'overlap'),
    ('state = "state"', 'state = "tasks"', 'overlap'),
])
def test_invalid_project_never_publishes(configured, capsys, old, new, error):
    root, site = configured
    install(site)
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text().replace(old, new))
    assert call(site, 'setup') == 1
    assert error in capsys.readouterr().err
    assert not (root / 'scenario').exists() and not (root / 'state').exists()


def test_private_aliases_and_existing_outputs(configured, tmp_path, capsys):
    root, site = configured
    install(site)
    task = root / 'tasks/example-exam/solution/canary'
    bad = root / 'materials/alias'
    bad.symlink_to(task)
    assert call(site, 'setup') == 1
    assert 'symbolic links' in capsys.readouterr().err
    bad.unlink()
    os.link(task, bad)
    assert call(site, 'setup') == 1
    assert 'singly linked' in capsys.readouterr().err
    bad.unlink()
    (root / 'scenario').write_text('old')
    assert call(site, 'setup') == 1
    assert (root / 'scenario').read_text() == 'old'
    (root / 'scenario').unlink()
    dangling = tmp_path / 'old-target'
    (root / 'scenario').symlink_to(dangling)
    assert call(site, 'setup') == 1
    assert (root / 'scenario').is_symlink() and not dangling.exists()
    for name in ('.', '..'):
        assert cli.main(['new', name]) == 1
    assert cli.main(['new', 'study']) == 0
    child = root / 'study'
    existing = child / 'project.toml'
    existing.write_text('keep old file')
    assert cli.main(['new', 'study']) == 1
    assert existing.read_text() == 'keep old file'


def test_materials_rechecked_after_setup_and_with_explicit_paths(configured, capsys):
    root, site = configured
    install(site)
    assert call(site, 'setup') == 0
    scene = root / 'scenario'
    data = json.loads((scene / 'site.json').read_bytes())
    assert str(root / 'tasks') in data[PROTECTED]
    for path in (root / 'tasks', Path(data['product_runtime']), root / 'scenario'):
        args = ['--scenario', str(scene), '--state', str(root / 'state')]
        assert cli.main([*args, 'develop', '--materials', str(path)]) == 1
        assert 'overlap' in capsys.readouterr().err
        assert cli.main([*args, 'add-material', str(path)]) == 1
    link = root / 'materials/after-setup'
    link.symlink_to(scene)
    assert cli.main(['develop']) == 1
    assert 'symbolic links' in capsys.readouterr().err
    assert not (root / 'state').exists()


def test_runtime_hash_links_and_static_doctor(configured, capsys, monkeypatch):
    root, site_path = configured
    site = project.load_site(site_path)
    dsh = site.products['dsh']
    source = dsh.source
    binary = source / 'bin/dsh'
    real = source / 'dsh-real'
    binary.rename(real)
    binary.symlink_to('../dsh-real')
    (source / '__pycache__').mkdir()
    (source / '__pycache__' / 'private').write_text('ignored bytes')
    (source / '.env.example').write_text('PROVIDER=example')
    (source / 'package.dist-info').mkdir()
    (source / 'package.dist-info' / 'METADATA').write_text('Name: test')
    digest = tree_hash(source)
    site_path.write_text(site_path.read_text().replace(dsh.sha256, digest))
    assert call(site_path, 'product', 'install', 'dsh') == 0
    store = site.runtime_store / digest
    assert (store / 'bin/dsh').is_symlink() and os.access(store / 'bin/dsh', os.X_OK)
    assert not (store / '__pycache__').exists()
    assert (store / '.env.example').is_file() and (store / 'package.dist-info/METADATA').is_file()
    (store / '__pycache__').mkdir()
    assert call(site_path, 'product', 'install', 'dsh') == 1
    assert 'excluded cache' in capsys.readouterr().err
    (store / '__pycache__').rmdir()
    (store / 'dsh-real').write_text('changed')
    assert call(site_path, 'product', 'install', 'dsh') == 1
    assert 'tree_hash' in capsys.readouterr().err
    monkeypatch.setenv('PATH', '/missing-local-tools')
    monkeypatch.delenv('HB_UPSTREAM_KEY', raising=False)
    assert call(site_path, 'doctor') == 1
    issues = json.loads(capsys.readouterr().out)['issues']
    assert any('docker' in issue for issue in issues)
    assert any('export HB_UPSTREAM_KEY' in issue for issue in issues)
    assert any('product install claude-code' in issue for issue in issues)


@pytest.mark.parametrize('kind', ['absolute', 'escaping', 'dangling', 'cycle', 'credentials', 'mode'])
def test_bad_runtime_never_installs(configured, capsys, kind):
    _, site_path = configured
    site = project.load_site(site_path)
    spec = site.products['dsh']
    source = spec.source
    if kind == 'credentials':
        (source / '.npmrc').write_text('secret-canary')
    elif kind == 'mode':
        (source / 'bin/dsh').chmod(0o644)
    else:
        (source / 'bin/extra').symlink_to({'absolute': '/usr/bin/true', 'escaping': '../../outside',
                                            'dangling': 'missing', 'cycle': 'extra'}[kind])
    digest = tree_hash(source)
    site_path.write_text(site_path.read_text().replace(spec.sha256, digest))
    assert call(site_path, 'product', 'install', 'dsh') == 1
    assert not (site.runtime_store / digest).exists()
    assert 'secret-canary' not in capsys.readouterr().err


def test_developer_launch_and_readonly_mount(configured, tmp_path, monkeypatch):
    root, site_path = configured
    site = project.load_site(site_path)
    claude = site.products['claude-code']
    entry = claude.source / 'bin/claude'
    entry.write_text(f'#!{sys.executable}\n' + '''import json, os, sys
from pathlib import Path
Path('launch.json').write_text(json.dumps({
    'args': sys.argv[1:], 'prompt': sys.stdin.read(), 'url': os.environ['ANTHROPIC_BASE_URL'],
    'key': os.environ['ANTHROPIC_API_KEY'], 'model': os.environ['ANTHROPIC_MODEL'],
    'upstream': os.environ.get('HB_UPSTREAM_KEY'), 'sandbox': os.environ['IS_SANDBOX']}))
''')
    site_path.write_text(site_path.read_text().replace(claude.sha256, tree_hash(claude.source))
                        .replace('/bin/claude"]', '/bin/claude", "--model", "ignored-model", "--debug"]'))
    install(site_path)
    assert call(site_path, 'setup') == 0
    scene = scenario.load(root / 'scenario')
    layout = Layout(*(tmp_path / f'layout{i}' for i in range(9)))
    install_bin(layout.bin, developer_product=True)
    layout.brief.write_text('development brief')
    layout.workspace.mkdir()
    sandbox = make_sandbox(scene, 'container')
    argv = sandbox.docker_argv(layout, ['expected-command'], ['HB_MODEL_KEY'], 'example')
    expected = f'{scene.developer["product_runtime"]}:/opt/hb/product:ro'
    assert expected in argv and argv[argv.index('--network') + 1] == 'none'
    assert 'HB_MODEL_KEY' in argv
    class State:
        def __init__(self, scene):
            self.root = tmp_path / 'local-state'
            self.ledger = None
            self.scenario = scene
    local = make_sandbox(scene, 'local')
    session = DevSession(State(scene), None, local)
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'host-secret-canary')
    out = local.run(layout, session.command, {'HB_MODEL_KEY': 'sandbox-key', 'HB_MODEL': 'actual-model'},
                    'http://127.0.0.1:8790', tmp_path / 'logs', 3, hidden_env=('HB_UPSTREAM_KEY',))
    assert out['result'].exit_code == 0, out['result'].stderr.read_text()
    row = json.loads((layout.workspace / 'launch.json').read_bytes())
    assert row == {'args': ['--debug', '--print', '--verbose', '--output-format', 'stream-json',
                           '--model', 'actual-model', '--permission-mode', 'bypassPermissions'],
                   'prompt': 'development brief', 'url': 'http://127.0.0.1:8790', 'key': 'sandbox-key',
                   'model': 'actual-model', 'upstream': None, 'sandbox': '1'}


def test_site_validation_and_explicit_shared_directory(configured, capsys, monkeypatch, tmp_path):
    root, site = configured
    config = root / 'project.toml'
    (root / 'tasks').rename(tmp_path / 'shared-tasks')
    config.write_text(config.read_text().replace('path = "tasks"', 'path = "../shared-tasks"'))
    install('../standalone.toml')
    capsys.readouterr()
    assert call('../standalone.toml', 'setup') == 0
    original = site.read_text()
    for text, error in [(original.replace('reserve_seconds = 20', 'reserve_seconds = true'), 'finite number'),
                        (original.replace('upstream_key_env', 'key_material'), 'unknown keys'),
                        (original.replace('https://example.invalid', 'https://sensitive-canary@example.invalid'),
                         'without credentials')]:
        site.write_text(text)
        assert call(site, 'doctor') == 1
        diagnostic = capsys.readouterr().err
        assert error in diagnostic and 'sensitive-canary' not in diagnostic
    site.write_text(original.split('[products.claude-code]')[0])
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'host-secret-canary')
    assert call(site, 'doctor') in (0, 1)  # Availability of Docker varies by host.
    diagnostic = capsys.readouterr().out
    assert 'claude-code' not in diagnostic and 'host-secret-canary' not in diagnostic


def test_setup_refuses_duplicate_instruction_before_publication(configured, capsys):
    root, site = configured
    install(site)
    (root / 'tasks/example-exam/instruction.md').write_bytes(
        (root / 'tasks/example-practice/instruction.md').read_bytes())
    assert call(site, 'setup') == 1
    assert 'identical instruction.md' in capsys.readouterr().err
    assert not (root / 'scenario').exists()
