"""project.toml and site.toml through new, doctor and setup, to a scenario the core loads."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import shutil
import sys
import threading
import tomllib

import pytest

from harness_builder import cli, project, runtime, scenario, setup
from harness_builder.develop import copy_practice_tasks, make_sandbox, DevSession
from harness_builder.harness_repo import tree_hash
from harness_builder.ledger import Ledger
from harness_builder.sandbox import Layout, install_bin
from harness_builder.state import exclusive

SITE = '''harbor = "/usr/bin/true"
reserve_seconds = 20
stop_grace_seconds = 10
gateway_wait_share_max = 0.9

[models]
upstream_url = "https://example.invalid"
upstream_key_env = "HB_UPSTREAM_KEY"

[developer]
image = "example-developer-image"
args = []

[products.dsh]
path = "study/runtimes/dsh"

[products.claude-code]
path = "study/runtimes/claude-code"
'''


@pytest.fixture(autouse=True)
def _isolate_docker_socket(tmp_path, monkeypatch):
    monkeypatch.setenv('DOCKER_HOST', f'unix://{tmp_path / "no-docker.sock"}')


def make_runtime(folder: Path, name: str) -> Path:
    entry = folder / runtime.executable(runtime.built_in(name))
    entry.parent.mkdir(parents=True)
    entry.write_text('#!/bin/sh\nexit 99\n')
    entry.chmod(0o755)
    return entry


def make_task(root: Path, tid: str, prompt: str) -> Path:
    task = root / tid
    task.mkdir(parents=True)
    (task / 'instruction.md').write_text(prompt)
    (task / 'task.toml').write_text('artifacts = ["/out/report"]\n')
    for part in ('solution', 'tests', 'environment'):
        (task / part).mkdir()
        (task / part / 'canary').write_text(f'{tid} {part}')
    return task


def fill(project_toml: Path, practice='["example-practice"]', exam='["example-exam"]'):
    text = project_toml.read_text()
    project_toml.write_text(text.replace('practice = []', f'practice = {practice}', 1)
                            .replace('exam = []', f'exam = {exam}', 1)
                            .replace('<做题模型名>', 'solver-model', 1)
                            .replace('<开发模型名>', 'developer-model', 1))


@pytest.fixture
def configured(tmp_path, monkeypatch, capsys):
    """A project 'study' with two tasks and a site file outside it (given with --site)."""
    monkeypatch.setenv('HOME', str(tmp_path / 'home'))
    monkeypatch.delenv('HB_SITE', raising=False)
    monkeypatch.chdir(tmp_path)
    site = tmp_path / 'standalone.toml'
    site.write_text(SITE)
    assert cli.main(['--site', str(site), 'new', 'study']) == 0
    capsys.readouterr()
    root = tmp_path / 'study'
    monkeypatch.chdir(root)
    for name in runtime.BUILT_IN:
        make_runtime(root / 'runtimes' / name, name)
    fill(root / 'project.toml')
    make_task(root / 'tasks', 'example-practice', 'practice')
    make_task(root / 'tasks', 'example-exam', 'exam')
    return root, site


def call(site, *args):
    return cli.main(['--site', str(site), *args])


def test_tiny_first_use_offline(tmp_path, monkeypatch, capsys):
    monkeypatch.setenv('HOME', str(tmp_path / 'home'))
    monkeypatch.delenv('HB_SITE', raising=False)
    monkeypatch.chdir(tmp_path)
    assert cli.main(['new', 'blank']) == 0
    out = capsys.readouterr().out
    assert 'template' in out and str(tmp_path / 'blank/site.toml') in out
    blank = (tmp_path / 'blank/project.toml').read_text()
    assert not (tmp_path / 'blank/tasks').exists() and 'example-practice' not in blank
    assert 'practice = []' in blank and 'exam = []' in blank
    site_text = (tmp_path / 'blank/site.toml').read_text()
    assert '<做题模型名>' in blank and 'image = "python:3.12-bookworm"' in site_text
    assert 'hb-host product install' in site_text
    assert cli.main(['new', 'tutorial', '--example', 'tiny']) == 0
    assert cli.main(['new', 'tutorial', '--example', 'tiny']) == 1
    assert 'already exists' in capsys.readouterr().err
    monkeypatch.chdir(tmp_path / 'tutorial')
    assert cli.main(['tasks', 'check']) == 0
    assert capsys.readouterr().out.splitlines()[-1] == '2 tasks, 0 with problems'
    assert 'hb-host baseline' in Path('README.md').read_text()
    for task in Path('tasks').iterdir():
        assert os.access(task / 'tests/test.sh', os.X_OK)
        assert os.access(task / 'solution/solve.sh', os.X_OK)
    assert not Path('state').exists() and not Path('scenario').exists()
    monkeypatch.chdir(tmp_path / 'blank')
    assert cli.main(['setup']) == 1
    err = capsys.readouterr().err
    assert '[tasks] practice is empty' in err and 'project.toml' in err


def test_setup_builds_a_scenario_the_core_loads(configured, capsys, tmp_path, monkeypatch):
    root, site = configured
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'upstream-canary')
    assert call(site, 'setup') == 0
    out = capsys.readouterr().out
    assert f'scenario: {root / "scenario"} (new)' in out and f'state:    {root / "state"}' in out
    assert 'tasks:    1 practice, 1 exam' in out
    assert '2 objects (delivered, baseline) x 1 exam tasks x 1 repeats = 2 runs' in out
    assert 'at most 4 runs' in out and 'at most 12.0 hours' in out and 'hb-host check' in out
    assert not (root / 'state').exists()
    scene = root / 'scenario'
    s = scenario.load(scene)
    assert s.models['url_host'] == 'host.docker.internal' and 'listen_host' not in s.models
    assert s.initial_harness == s.compare_folder('baseline')
    assert s.exam_settings['repeats'] == 1 and s.limits['dev_budget'] == {'requests': 6000}
    assert all((scene / argv[-1]).is_file() for argv in s.commands.values())
    data = json.loads((scene / 'site.json').read_bytes())
    dsh, claude = root / 'runtimes/dsh', root / 'runtimes/claude-code'
    assert data['product_runtime'] == str(dsh) and data['product_runtime_sha256'] == tree_hash(dsh)
    assert s.developer['product_runtime'] == str(claude)
    assert s.developer['product_runtime_sha256'] == tree_hash(claude)
    assert s.developer['product'] == 'claude-code'
    assert s.developer['adapter'] == 'developer'
    assert (scene / 'developer/product.json').is_file()
    assert (scene / 'developer/developer.py').is_file()
    assert s.developer['command'] == [
        'sh', '-c', 'exec "$HB_PYTHON" -B "$HB_BIN/developer/developer.py" "$@"', 'hb-developer']
    assert data['developer_product'] == 'claude-code'
    assert data['developer_adapter'] == str(runtime.built_in('claude-code'))
    assert data['developer_adapter_sha256'] == tree_hash(runtime.built_in('claude-code'))
    assert s.developer['image'] == 'example-developer-image' and 'args' not in s.developer
    builtin = runtime.built_in('dsh')
    assert data['product'] == 'dsh' and data['product_adapter'] == str(builtin)
    assert data['product_adapter_sha256'] == tree_hash(builtin)
    assert 'upstream-canary' not in (scene / 'scenario.json').read_text()
    # The practice task without tests/ and solution/; the exam task only in the private copy.
    visible = tmp_path / 'visible'
    copy_practice_tasks(s, visible)
    assert sorted(p.relative_to(visible).as_posix() for p in visible.rglob('*') if p.is_file()) == [
        'example-practice/environment/canary', 'example-practice/instruction.md',
        'example-practice/task.toml']
    assert s.tasks['example-exam'].files is None
    assert (scene / 'tasks/example-exam/solution/canary').is_file()
    assert [p.relative_to(scene).as_posix() for p in scene.rglob('*')
            if 'example-exam' in p.parts and p.parts[len(scene.parts)] != 'tasks'] == []
    assert cli.main(['status']) == 0
    assert cli.main(['view', '--out', 'view.html']) == 0 and (root / 'view.html').is_file()


def test_project_and_runtime_reached_through_links(tmp_path, monkeypatch, capsys):
    monkeypatch.setenv('HOME', str(tmp_path / 'home'))
    monkeypatch.delenv('HB_SITE', raising=False)
    (tmp_path / 'real').mkdir()
    (tmp_path / 'link').symlink_to(tmp_path / 'real')
    monkeypatch.chdir(tmp_path / 'link')
    assert cli.main(['new', 'study']) == 0
    project = tmp_path / 'link/study'
    monkeypatch.chdir(project)
    for name in runtime.BUILT_IN:
        # The runtime folder is itself a link, and its program is a link inside it.
        real = tmp_path / 'data' / name
        entry = make_runtime(real, name)
        entry.rename(real / 'program')
        entry.symlink_to(os.path.relpath(real / 'program', entry.parent))
        (tmp_path / f'{name}-link').symlink_to(real)
    site = (project / 'site.toml').read_text()
    for placeholder, value in [('<模型服务地址>', 'https://example.invalid'),
                               ('image = "python:3.12-bookworm"', 'image = "example-image"'),
                               ('<DSH 运行包文件夹>', '../../dsh-link'),
                               ('<Claude Code 运行包文件夹>', str(tmp_path / 'claude-code-link'))]:
        site = site.replace(placeholder, value)
    (project / 'site.toml').write_text(site)
    tools = tmp_path / 'tools'
    tools.mkdir()
    (tools / 'docker').write_text('#!/bin/sh\n')
    (tools / 'docker').chmod(0o755)
    (tools / 'harbor').write_text('#!/bin/sh\necho 0.24.0\n')
    (tools / 'harbor').chmod(0o755)
    monkeypatch.setenv('PATH', f'{tools}:{os.environ["PATH"]}')
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'key')
    fill(project / 'project.toml')
    make_task(project / 'tasks', 'example-practice', 'practice')
    make_task(project / 'tasks', 'example-exam', 'exam')
    capsys.readouterr()
    assert cli.main(['doctor']) == 0, capsys.readouterr().out
    out = capsys.readouterr().out
    assert 'PROBLEM' not in out and 'ok  product dsh' in out
    assert cli.main(['setup']) == 0, capsys.readouterr().err
    s = scenario.load(project / 'scenario')
    data = json.loads((project / 'scenario/site.json').read_bytes())
    assert data['product_runtime'] == str(tmp_path / 'data/dsh')
    assert s.developer['product_runtime'] == str(tmp_path / 'data/claude-code')
    assert make_sandbox(s, 'local').product_runtime == tmp_path / 'data/claude-code'


def test_site_lookup_order(tmp_path, monkeypatch, capsys):
    home = tmp_path / 'home'
    monkeypatch.setenv('HOME', str(home))
    monkeypatch.delenv('HB_SITE', raising=False)
    monkeypatch.chdir(tmp_path)
    sites = {}
    for name in ('given', 'env', 'home'):
        sites[name] = tmp_path / name / 'site.toml'
        sites[name].parent.mkdir()
        sites[name].write_text(SITE.replace('/usr/bin/true', f'/{name}/harbor'))
    assert cli.main(['new', 'none-found']) == 0  # nothing found: the template is written
    assert (tmp_path / 'none-found/site.toml').is_file()
    sites['project'] = tmp_path / 'none-found/site.toml'

    def doctor(*args):
        capsys.readouterr()
        cli.main([*args, 'doctor'])
        return capsys.readouterr().out.splitlines()[0].removeprefix('site file: ')

    monkeypatch.chdir(sites['project'].parent)
    (home / '.config/harness-builder').mkdir(parents=True)
    sites['home'].rename(home / '.config/harness-builder/site.toml')
    sites['home'] = home / '.config/harness-builder/site.toml'
    monkeypatch.setenv('HB_SITE', str(sites['env']))
    assert doctor('--site', str(sites['given'])) == str(sites['given'])
    assert doctor() == str(sites['env'])
    monkeypatch.delenv('HB_SITE')
    assert doctor() == str(sites['project'])
    sites['project'].unlink()
    assert doctor() == str(sites['home'])
    sites['home'].unlink()
    assert cli.main(['doctor']) == 1
    err = capsys.readouterr().err
    assert 'no site file found' in err and str(sites['project']) in err and str(sites['home']) in err
    assert cli.main(['--site', str(tmp_path / 'nowhere.toml'), 'doctor']) == 1
    assert 'nowhere.toml, which is not a file' in capsys.readouterr().err
    # A site file that is found is used; new writes no template then.
    monkeypatch.chdir(tmp_path)
    monkeypatch.setenv('HB_SITE', str(sites['env']))
    assert cli.main(['new', 'with-env']) == 0
    assert f'site:    {sites["env"]} (found' in capsys.readouterr().out
    assert not (tmp_path / 'with-env/site.toml').exists()
    monkeypatch.delenv('HB_SITE')
    sites['env'].rename(sites['home'])
    assert cli.main(['new', 'with-home']) == 0
    assert not (tmp_path / 'with-home/site.toml').exists()


def test_setup_again_after_a_changed_limit(configured, capsys):
    root, site = configured
    assert call(site, 'setup') == 0
    assert cli.main(['status']) == 0  # opens the state
    config = root / 'project.toml'
    config.write_text(config.read_text().replace('score_seconds = 1800', 'score_seconds = 45'))
    capsys.readouterr()
    assert call(site, 'setup') == 0
    assert f'scenario: {root / "scenario"} (rebuilt)' in capsys.readouterr().out
    assert not [p for p in root.iterdir() if p.name.startswith('.hb-setup-')]
    assert cli.main(['status']) == 0
    records = Ledger(root / 'state/ledger').entries('scenario')
    assert [r['data']['config']['limits']['score_seconds'] for r in records] == [1800, 45]


def test_setup_again_after_moving_a_task_is_refused(configured, capsys):
    root, site = configured
    make_task(root / 'tasks', 'example-extra', 'extra')
    fill_text = (root / 'project.toml').read_text()
    (root / 'project.toml').write_text(fill_text.replace(
        'practice = ["example-practice"]', 'practice = ["example-practice", "example-extra"]'))
    assert call(site, 'setup') == 0
    assert cli.main(['status']) == 0
    (root / 'project.toml').write_text(fill_text.replace(
        'exam = ["example-exam"]', 'exam = ["example-exam", "example-extra"]'))
    before = (root / 'scenario/scenario.json').read_text()
    capsys.readouterr()
    assert call(site, 'setup') == 1  # said at once, and the scenario in place is left alone
    err = capsys.readouterr().err
    assert 'split locked' in err and 'exam' in err and 'new project' in err
    assert (root / 'scenario/scenario.json').read_text() == before
    assert cli.main(['status']) == 0


def test_setup_waits_for_whatever_holds_the_state(configured, capsys):
    root, site = configured
    assert call(site, 'setup') == 0
    assert cli.main(['status']) == 0
    capsys.readouterr()
    with exclusive(root / 'state', 'development session'):
        assert call(site, 'setup') == 1
    assert 'in use by a running development session' in capsys.readouterr().err
    assert call(site, 'setup') == 0


@pytest.mark.parametrize('kind', ['file', 'folder', 'link'])
def test_setup_replaces_only_its_own_scenario(configured, capsys, tmp_path, kind):
    root, site = configured
    scene = root / 'scenario'
    if kind == 'file':
        scene.write_text('old')
    elif kind == 'folder':
        scene.mkdir()
        (scene / 'notes').write_text('old')
    else:
        (tmp_path / 'elsewhere').mkdir()
        scene.symlink_to(tmp_path / 'elsewhere')
    before = sorted(p.name for p in root.iterdir())
    assert call(site, 'setup') == 1
    err = capsys.readouterr().err
    assert {'file': 'is a file', 'folder': 'did not make', 'link': 'symbolic link'}[kind] in err
    assert sorted(p.name for p in root.iterdir()) == before
    assert kind != 'folder' or (scene / 'notes').read_text() == 'old'


@pytest.mark.parametrize('target', ['tasks/example-exam', 'tasks', 'scenario', 'state', '.'])
def test_materials_overlapping_tasks_scenario_or_state(configured, capsys, target):
    root, site = configured
    config = root / 'project.toml'
    text = config.read_text()
    config.write_text(text.replace('paths = ["materials"]', f'paths = ["{target}"]'))
    assert call(site, 'setup') == 1
    err = capsys.readouterr().err
    assert 'project.toml [materials] paths' in err and str((root / target).resolve()) in err
    config.write_text(text)
    assert call(site, 'setup') == 0
    capsys.readouterr()
    path = str((root / target).resolve())
    for args, where in [(['--site', str(site), 'develop', '--sandbox', 'local', '--materials', path],
                         '--materials'),
                        (['add-material', path], 'add-material')]:
        assert cli.main(args) == 1
        err = capsys.readouterr().err
        assert where in err and 'keep them apart' in err
    assert not (root / 'state').exists()
    # Also with --scenario and --state given outside a project.
    os.chdir(root.parent)
    args = ['--scenario', str(root / 'scenario'), '--state', str(root / 'state')]
    if target in ('scenario', 'state'):
        assert cli.main([*args, 'add-material', path]) == 1
    os.chdir(root)


def test_messages_name_the_file_the_key_and_the_value(configured, capsys):
    root, site = configured
    config = root / 'project.toml'
    original = config.read_text()

    def refused(text):
        config.write_text(text)
        assert call(site, 'setup') == 1
        return capsys.readouterr().err

    lines = original.splitlines()
    at = lines.index('[solver]') + 1
    err = refused('\n'.join(lines[:at] + ['product = '] + lines[at:]))
    assert 'TOML syntax error' in err and f'line {at + 1}' in err
    err = refused(original.replace('reasoning_effort = "high"', 'temperature = "0.2"'))
    assert 'temperature is not a setting of dsh' in err and 'dsh accepts reasoning_effort' in err
    err = refused(original.replace('reasoning_effort = "high"', 'reasoning_effort = "low"'))
    assert 'reasoning_effort = "low"' in err and '"high" or "max"' in err
    err = refused(original.replace('product = "dsh"', 'product = "aider"'))
    assert "unknown product 'aider'" in err and 'claude-code, dsh' in err
    err = refused(original.replace('repeats = 1', 'repeats = "1"'))
    assert 'project.toml [exam] repeats = "1": expected a whole number' in err
    err = refused(original.replace('requests = 6000\n', ''))
    assert 'project.toml [developer]: missing requests' in err
    err = refused(original.replace('exam = ["example-exam"]', 'exam = ["example-gone"]'))
    assert 'task example-gone (exam)' in err and str(root / 'tasks/example-gone') in err
    err = refused(original.replace('exam = ["example-exam"]', 'exam = ["example-practice"]'))
    assert 'duplicate task id example-practice' in err
    err = refused(original.replace('path = "tasks"', 'path = "tasks"\ngroups = { example-practice = "a", '
                                   'example-exam = "a" }'))
    assert 'group "a" has tasks on both sides' in err
    config.write_text(original)
    site.write_text(site.read_text().replace('path = "study/runtimes/dsh"', 'path = "nowhere"'))
    assert call(site, 'setup') == 1
    err = capsys.readouterr().err
    assert f'{site} [products.dsh] path: folder {site.parent / "nowhere"} not found' in err
    site.write_text(SITE.replace('upstream_key_env = "HB_UPSTREAM_KEY"', 'upstream_key_env = "sk-123"'))
    assert call(site, 'doctor') == 1
    assert 'not the key itself' in capsys.readouterr().err
    assert not (root / 'scenario').exists() and not (root / 'state').exists()


def test_doctor_says_what_is_wrong_and_what_to_do(configured, capsys, monkeypatch):
    root, site = configured
    monkeypatch.setenv('PATH', '/missing-local-tools')
    monkeypatch.delenv('HB_UPSTREAM_KEY', raising=False)
    (root / 'runtimes/claude-code' / runtime.executable(runtime.built_in('claude-code'))).chmod(0o644)
    assert call(site, 'doctor') == 1
    out = capsys.readouterr().out.splitlines()
    assert out[0] == f'site file: {site}'
    assert any(line.startswith('PROBLEM  docker: not found') for line in out)
    assert any('export HB_UPSTREAM_KEY' in line for line in out)
    assert f'ok  product dsh ({root / "runtimes/dsh"})' in out
    assert any(line.startswith('PROBLEM  product claude-code') and 'not executable' in line
               and '[products.claude-code] path' in line for line in out)


def test_developer_launch_and_readonly_mount(configured, tmp_path, monkeypatch):
    root, site = configured
    entry = root / 'runtimes/claude-code' / runtime.executable(runtime.built_in('claude-code'))
    entry.write_text(f'#!{sys.executable}\n' + '''import json, os, sys
from pathlib import Path
Path('launch.json').write_text(json.dumps({
    'args': sys.argv[1:], 'prompt': sys.stdin.read(), 'url': os.environ['ANTHROPIC_BASE_URL'],
    'key': os.environ['ANTHROPIC_API_KEY'], 'model': os.environ['ANTHROPIC_MODEL'],
    'upstream': os.environ.get('HB_UPSTREAM_KEY'), 'sandbox': os.environ['IS_SANDBOX']}))
''')
    site.write_text(site.read_text().replace('args = []', 'args = ["--model", "ignored-model", "--debug"]'))
    assert call(site, 'setup') == 0
    scene = scenario.load(root / 'scenario')
    layout = Layout(*(tmp_path / f'layout{i}' for i in range(9)))
    install_bin(layout.bin, developer=scene.root / scene.developer['adapter'])
    layout.brief.write_text('development brief')
    layout.workspace.mkdir()
    sandbox = make_sandbox(scene, 'container')
    argv = sandbox.docker_argv(layout, ['expected-command'], ['HB_MODEL_KEY'], 'example')
    assert f'{root / "runtimes/claude-code"}:/opt/hb/product:ro' in argv
    assert argv[argv.index('--network') + 1] == 'none' and 'HB_MODEL_KEY' in argv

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
    entry.unlink()
    with pytest.raises(Exception, match='developer product runtime'):
        make_sandbox(scene, 'local')


def test_setup_refuses_duplicate_instruction(configured, capsys):
    root, site = configured
    (root / 'tasks/example-exam/instruction.md').write_bytes(
        (root / 'tasks/example-practice/instruction.md').read_bytes())
    assert call(site, 'setup') == 1
    assert 'have the same instruction.md' in capsys.readouterr().err
    assert not (root / 'scenario').exists()


MY_AGENT = {'name': 'informational only', 'launcher': 'run.py', 'harness': 'initial',
            'version_command': ['/opt/hb/product/bin/my-agent', '--version'],
            'settings': {'mode': {'values': ['fast', 'careful'], 'request_path': 'metadata.mode'}}}


def make_adapter(folder: Path, desc=MY_AGENT) -> Path:
    (folder / desc['harness']).mkdir(parents=True)
    (folder / 'product.json').write_text(json.dumps(desc))
    (folder / desc['launcher']).write_text('# my-agent launcher\n')
    start = folder / desc['harness'] / 'start'
    start.write_text('#!/bin/sh\nexec python3 -B /opt/hb/launch.py\n')
    start.chmod(0o755)
    (folder / desc['harness'] / 'MANIFEST.md').write_text('my-agent harness\n')
    return folder


@pytest.fixture
def my_agent(configured):
    """The project's solver is my-agent, a product the site defines by an adapter folder."""
    root, site = configured
    entry = root / 'runtimes/my-agent/bin/my-agent'
    entry.parent.mkdir(parents=True)
    entry.write_text('#!/bin/sh\n')
    entry.chmod(0o755)
    adapter = make_adapter(site.parent / 'adapters/my-agent')
    site.write_text(site.read_text() + '\n[products.my-agent]\npath = "study/runtimes/my-agent"\n'
                    'adapter = "adapters/my-agent"\n')
    config = root / 'project.toml'
    config.write_text(config.read_text().replace('product = "dsh"', 'product = "my-agent"')
                      .replace('reasoning_effort = "high"', 'mode = "careful"'))
    return root, site, adapter


def test_a_product_added_by_an_adapter_folder(my_agent, capsys):
    root, site, adapter = my_agent
    capsys.readouterr()
    call(site, 'doctor')
    assert (f'ok  product my-agent ({root / "runtimes/my-agent"}; adapter {adapter})'
            in capsys.readouterr().out.splitlines())
    assert call(site, 'setup') == 0, capsys.readouterr().err
    scene = root / 'scenario'
    s = scenario.load(scene)
    assert s.solver_settings == {'mode': 'careful'}
    assert (scene / 'launch.py').read_text() == '# my-agent launcher\n'
    assert json.loads((scene / 'product.json').read_bytes()) == MY_AGENT
    assert (scene / 'harness/MANIFEST.md').read_text() == 'my-agent harness\n'
    assert os.access(scene / 'harness/start', os.X_OK) and s.initial_harness == scene / 'harness'
    data = json.loads((scene / 'site.json').read_bytes())
    assert data['product'] == 'my-agent'
    assert data['product_runtime'] == str(root / 'runtimes/my-agent')
    assert data['product_runtime_sha256'] == tree_hash(root / 'runtimes/my-agent')
    assert data['product_adapter'] == str(adapter)
    assert data['product_adapter_sha256'] == tree_hash(adapter)
    # The developer side stays the built-in Claude Code.
    assert s.developer['product'] == 'claude-code'
    assert s.developer['adapter'] == 'developer'
    assert (scene / 'developer/product.json').is_file()
    assert (scene / 'developer/developer.py').is_file()
    assert s.developer['command'] == [
        'sh', '-c', 'exec "$HB_PYTHON" -B "$HB_BIN/developer/developer.py" "$@"', 'hb-developer']
    assert data['developer_product'] == 'claude-code'
    assert data['developer_adapter'] == str(runtime.built_in('claude-code'))
    assert data['developer_adapter_sha256'] == tree_hash(runtime.built_in('claude-code'))
    config = root / 'project.toml'
    config.write_text(config.read_text().replace('mode = "careful"', 'reasoning_effort = "high"'))
    assert call(site, 'setup') == 1
    err = capsys.readouterr().err
    assert 'reasoning_effort is not a setting of my-agent; my-agent accepts mode' in err
    config.write_text(config.read_text().replace('reasoning_effort = "high"', 'mode = "quick"'))
    assert call(site, 'setup') == 1
    assert 'settings mode = "quick": my-agent accepts "fast" or "careful"' in capsys.readouterr().err
    config.write_text(config.read_text().replace('mode = "quick"', 'mode = "careful"')
                      .replace('product = "claude-code"', 'product = "my-agent"'))
    assert call(site, 'setup') == 1
    err = capsys.readouterr().err
    assert 'no developer launcher in product.json' in err and 'claude-code, codex, dsh' in err


def test_a_built_in_product_with_its_own_adapter(configured, capsys):
    root, site = configured
    changed = site.parent / 'adapters/dsh-changed'
    shutil.copytree(runtime.built_in('dsh'), changed, ignore=shutil.ignore_patterns('__pycache__'))
    (changed / 'launch.py').write_text((changed / 'launch.py').read_text() + '# changed\n')
    site.write_text(site.read_text().replace('path = "study/runtimes/dsh"',
                                             'path = "study/runtimes/dsh"\nadapter = "adapters/dsh-changed"'))
    assert call(site, 'setup') == 0, capsys.readouterr().err
    assert (root / 'scenario/launch.py').read_text().endswith('# changed\n')
    data = json.loads((root / 'scenario/site.json').read_bytes())
    assert data['product_adapter'] == str(changed) and data['product_adapter_sha256'] == tree_hash(changed)


def _no_folder(adapter):
    shutil.rmtree(adapter)
    return 'product folder', 'not found'


def _no_json(adapter):
    (adapter / 'product.json').unlink()
    return 'product.json is missing', ''


def _bad_json(adapter):
    (adapter / 'product.json').write_text('{"launcher": "run.py",}')
    return 'product.json: not valid JSON', 'line 1 column 22'


def _no_key(adapter):
    (adapter / 'product.json').write_text(json.dumps({k: v for k, v in MY_AGENT.items() if k != 'harness'}))
    return 'product.json: missing key harness', ''


def _no_launcher(adapter):
    (adapter / 'run.py').unlink()
    return 'the launcher run.py named in product.json is missing', ''


def _start_not_executable(adapter):
    (adapter / 'initial/start').chmod(0o644)
    return 'the harness folder initial named in product.json has no executable start', ''


def _no_harness(adapter):
    shutil.rmtree(adapter / 'initial')
    return 'the harness folder initial named in product.json has no executable start', ''


def _program_outside(adapter):
    (adapter / 'product.json').write_text(json.dumps(dict(MY_AGENT, version_command=['/usr/bin/my-agent'])))
    return 'version_command = ["/usr/bin/my-agent"]', 'under /opt/hb/product'


@pytest.mark.parametrize('defect', [_no_folder, _no_json, _bad_json, _no_key, _no_launcher,
                                    _start_not_executable, _no_harness, _program_outside])
def test_what_is_wrong_with_an_adapter_folder(my_agent, capsys, defect):
    root, site, adapter = my_agent
    said, more = defect(adapter)
    capsys.readouterr()
    assert call(site, 'setup') == 1
    err = capsys.readouterr().err
    assert str(adapter) in err and said in err and more in err, err
    assert 'project.toml [solver] product = "my-agent"' in err and str(site) in err
    assert call(site, 'doctor') == 1
    row = [line for line in capsys.readouterr().out.splitlines() if 'product my-agent' in line][0]
    assert row.startswith('PROBLEM') and said in row and '[products.my-agent] adapter' in row
    assert not (root / 'scenario').exists()


def test_a_site_product_without_adapter_must_be_built_in(configured, capsys):
    root, site = configured
    site.write_text(site.read_text() + '\n[products.my-agent]\npath = "study/runtimes/my-agent"\n')
    assert call(site, 'doctor') == 1
    err = capsys.readouterr().err
    assert f'{site} [products.my-agent]: my-agent is not a built-in product' in err and 'adapter' in err


def test_built_in_products_need_no_site_file(configured, capsys):
    root, _ = configured
    assert project.find_site(None, root, required=False) is None
    loaded = project.load_project(root / 'project.toml')
    assert loaded.solver_product == 'dsh' and loaded.settings == {'reasoning_effort': 'high'}
    capsys.readouterr()
    cli.main(['tasks', 'check'])  # the made-up tasks have problems of their own
    assert capsys.readouterr().out.splitlines()[-1] == '2 tasks, 2 with problems'
    config = root / 'project.toml'
    config.write_text(config.read_text().replace('product = "dsh"', 'product = "my-agent"'))
    assert cli.main(['tasks', 'check']) == 1
    err = capsys.readouterr().err
    assert "(no site file found): unknown product 'my-agent'" in err
    assert 'products the site file defines: none' in err


def test_unknown_product_lists_built_in_and_site_products(my_agent, capsys):
    root, site, _ = my_agent
    config = root / 'project.toml'
    config.write_text(config.read_text().replace('product = "my-agent"', 'product = "aider"'))
    assert call(site, 'setup') == 1
    err = capsys.readouterr().err
    assert "unknown product 'aider'; built-in products: claude-code, dsh, codex; " \
           'products the site file defines: my-agent' in err
    assert '[products.aider] with path = "<runtime folder>" and adapter = ' in err


def test_site_optional_gateway_wait_share_max(configured, capsys):
    root, site = configured
    site.write_text(SITE.replace('gateway_wait_share_max = 0.9\n', ''))
    loaded = project.load_site(site)
    assert 'gateway_wait_share_max' not in loaded.adapter
    assert call(site, 'setup') == 0, capsys.readouterr().err
    site_json = json.loads((root / 'scenario/site.json').read_bytes())
    assert 'gateway_wait_share_max' not in site_json

    for bad in (-0.1, 1.5):
        site.write_text(SITE.replace('gateway_wait_share_max = 0.9', f'gateway_wait_share_max = {bad}'))
        with pytest.raises(project.ConfigError, match='gateway_wait_share_max'):
            project.load_site(site)


def test_site_models_auth_translation_and_conflicts(configured, capsys):
    root, site = configured
    site.write_text(SITE.replace(
        'upstream_key_env = "HB_UPSTREAM_KEY"',
        'upstream_key_env = "HB_UPSTREAM_KEY"\nauth = "bearer"',
    ))
    loaded = project.load_site(site)
    assert 'auth' not in loaded.models
    assert loaded.models['upstream_auth_header'] == 'authorization'
    assert loaded.models['upstream_auth_prefix'] == 'Bearer '
    assert call(site, 'setup') == 0, capsys.readouterr().err
    scene = scenario.load(root / 'scenario')
    assert 'auth' not in scene.models
    assert scene.models['upstream_auth_header'] == 'authorization'
    assert scene.models['upstream_auth_prefix'] == 'Bearer '

    site.write_text(SITE.replace(
        'upstream_key_env = "HB_UPSTREAM_KEY"',
        'upstream_key_env = "HB_UPSTREAM_KEY"\nauth = "x-api-key"',
    ))
    loaded2 = project.load_site(site)
    assert 'auth' not in loaded2.models
    assert 'upstream_auth_header' not in loaded2.models
    assert 'upstream_auth_prefix' not in loaded2.models

    for bad_auth in ('"Bearer"', '"token"', '"   "'):
        site.write_text(SITE.replace(
            'upstream_key_env = "HB_UPSTREAM_KEY"',
            f'upstream_key_env = "HB_UPSTREAM_KEY"\nauth = {bad_auth}',
        ))
        with pytest.raises(project.ConfigError, match='auth'):
            project.load_site(site)

    for conflict in ('upstream_auth_header = "authorization"', 'upstream_auth_prefix = "Bearer "'):
        site.write_text(SITE.replace(
            'upstream_key_env = "HB_UPSTREAM_KEY"',
            f'upstream_key_env = "HB_UPSTREAM_KEY"\nauth = "bearer"\n{conflict}',
        ))
        with pytest.raises(project.ConfigError, match='auth'):
            project.load_site(site)


def test_doctor_checks_local_docker_socket_permissions(configured, tmp_path):
    _, site = configured
    loaded = project.load_site(site)
    tools = tmp_path / 'tools'
    tools.mkdir()
    for tool in ('docker', 'harbor'):
        (tools / tool).write_text('#!/bin/sh\nexit 99\n')
        (tools / tool).chmod(0o755)

    sock = tmp_path / 'docker.sock'
    sock.write_text('')
    sock.chmod(0o660)
    base_env = {'PATH': str(tools), 'HB_UPSTREAM_KEY': 'k', 'USER': 'colleague',
                'DOCKER_HOST': f'unix://{sock}'}

    rows = dict(project.doctor(loaded, base_env))
    assert rows[f'docker socket ({sock})'] is None

    if os.geteuid() != 0:
        sock.chmod(0o444)
        rows = dict(project.doctor(loaded, base_env))
        problem = rows[f'docker socket ({sock})']
        assert problem is not None
        assert 'newgrp docker' in problem
        assert 'sudo usermod -aG docker colleague' in problem

    # Skipped when DOCKER_CONTEXT is set, DOCKER_HOST is tcp://, or socket doesn't exist
    assert all('docker socket' not in k for k, _ in project.doctor(
        loaded, {**base_env, 'DOCKER_CONTEXT': 'remote'}))
    assert all('docker socket' not in k for k, _ in project.doctor(
        loaded, {**base_env, 'DOCKER_HOST': 'tcp://127.0.0.1:2375'}))
    sock.unlink()
    assert all('docker socket' not in k for k, _ in project.doctor(loaded, base_env))


def test_setup_preserves_task_toml_bytes_without_defaults_and_merges_with_defaults(
        configured, capsys):
    root, site = configured
    raw_text = "# header comment\n\nartifacts = ['/out/report']  # inline\n"
    raw_bytes = raw_text.encode('utf-8')
    (root / 'tasks/example-practice/task.toml').write_bytes(raw_bytes)
    assert call(site, 'setup') == 0, capsys.readouterr().err
    capsys.readouterr()
    assert (root / 'scenario/tasks/example-practice/task.toml').read_bytes() == raw_bytes
    assert (root / 'scenario/practice/example-practice/task.toml').read_bytes() == raw_bytes

    defaults = root / 'tasks/defaults.toml'
    defaults.write_text(
        'schema_version = 1\n'
        '[verifier]\n'
        'environment_mode = "separate"\n'
        '[environment]\n'
        'cpus = 8\n'
        'memory_mb = 4096\n',
        encoding='utf-8',
    )
    (root / 'tasks/example-practice/task.toml').write_text(
        'schema_version = "1.3"\n'
        'artifacts = ["/out/report"]\n'
        '[environment]\n'
        'cpus = 4\n',
        encoding='utf-8',
    )
    assert call(site, 'setup') == 0, capsys.readouterr().err
    capsys.readouterr()
    for path in (root / 'scenario/tasks/example-practice/task.toml',
                 root / 'scenario/practice/example-practice/task.toml'):
        parsed = tomllib.loads(path.read_text(encoding='utf-8'))
        assert parsed['schema_version'] == '1.3'
        assert parsed['verifier'] == {'environment_mode': 'separate'}
        assert parsed['environment'] == {'cpus': 4, 'memory_mb': 4096}
    exam_parsed = tomllib.loads((root / 'scenario/tasks/example-exam/task.toml').read_text('utf-8'))
    assert 'schema_version' not in exam_parsed
    assert exam_parsed['environment'] == {'cpus': 8, 'memory_mb': 4096}


def test_setup_reports_syntax_error_in_defaults_toml(configured, capsys):
    root, site = configured
    defaults = root / 'tasks/defaults.toml'
    defaults.write_text('a = 1\nb = = 2\n', encoding='utf-8')
    assert call(site, 'setup') == 1
    err = capsys.readouterr().err
    assert str(defaults) in err
    assert 'TOML syntax error' in err
    assert 'line 2, column 5' in err


@pytest.mark.parametrize(('cmd_args', 'handler_name'), [
    (['check'], '_check'),
    (['baseline'], '_baseline'),
    (['develop', '--sandbox', 'local'], '_develop'),
    (['deliver'], '_deliver'),
    (['exam'], '_exam'),
])
def test_commands_refuse_stale_config_or_tasks_until_setup_runs_again(
        configured, monkeypatch, capsys, cmd_args, handler_name):
    root, site = configured
    called = []
    monkeypatch.setattr(cli, handler_name, lambda ns: called.append(ns.cmd) or 0)

    # Before setup (even without --site, using built-in products), report missing scenario.
    assert cli.main(cmd_args) == 1
    assert 'no scenario built by setup' in capsys.readouterr().err
    assert not called

    assert call(site, 'setup') == 0
    capsys.readouterr()

    # Editing project.toml triggers refusal until setup is run again.
    cfg = root / 'project.toml'
    orig_cfg = cfg.read_text()
    cfg.write_text(orig_cfg.replace('score_seconds = 1800', 'score_seconds = 900'))
    assert call(site, *cmd_args) == 1
    assert 'run hb-host setup again' in capsys.readouterr().err
    assert not called
    assert call(site, 'setup') == 0

    # Editing site.toml triggers refusal until setup is run again.
    site.write_text(site.read_text().replace('stop_grace_seconds = 10', 'stop_grace_seconds = 11'))
    assert call(site, *cmd_args) == 1
    assert 'run hb-host setup again' in capsys.readouterr().err
    assert not called
    assert call(site, 'setup') == 0

    # Same-length edit to a task file triggers refusal (catches same-tick shallow cmp).
    instr = root / 'tasks/example-practice/instruction.md'
    instr.write_text('PRACTICE')
    assert call(site, *cmd_args) == 1
    assert 'run hb-host setup again' in capsys.readouterr().err
    assert not called

    # Editing defaults.toml also triggers refusal.
    assert call(site, 'setup') == 0
    (root / 'tasks/defaults.toml').write_text('[environment]\ncpus = 2\n', encoding='utf-8')
    assert call(site, *cmd_args) == 1
    assert 'run hb-host setup again' in capsys.readouterr().err

    assert call(site, 'setup') == 0
    capsys.readouterr()
    assert call(site, *cmd_args) == 0
    assert called == [cmd_args[0]]


def test_status_exam_close_and_legacy_flags_bypass_setup_freshness_check(
        configured, monkeypatch, capsys, tmp_path):
    root, site = configured
    assert call(site, 'setup') == 0
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text().replace('score_seconds = 1800', 'score_seconds = 900'))

    assert cli.main(['status']) == 0
    capsys.readouterr()

    closed = []
    monkeypatch.setattr(cli, '_exam', lambda ns: closed.append(ns.close) or 0)
    assert cli.main(['exam', '--close']) == 0
    assert closed == [True]

    called = []
    monkeypatch.setattr(cli, '_check', lambda ns: called.append(ns.scenario) or 0)
    assert cli.main(['--scenario', str(tmp_path / 'manual'),
                     '--state', str(tmp_path / 'scratch'), 'check']) == 0
    assert called == [(tmp_path / 'manual').resolve()]


def test_setup_prints_solver_time_and_shorter_task_timeouts(configured, capsys):
    root, site = configured
    assert call(site, 'setup') == 0
    out = capsys.readouterr().out
    assert 'time:     each run gives the solver at most 7180 s (7200 s - 20 s reserve)' in out
    assert 'shorter limit' not in out

    # Boolean, zero, or >= left timeout_sec are ignored as shorter limits.
    (root / 'tasks/example-practice/task.toml').write_text(
        'artifacts = ["/out/report"]\n[agent]\ntimeout_sec = true\n')
    (root / 'tasks/example-exam/task.toml').write_text(
        'artifacts = ["/out/report"]\n[agent]\ntimeout_sec = 7200\n')
    assert call(site, 'setup') == 0
    assert 'shorter limit' not in capsys.readouterr().out

    # <= 5 shorter tasks, including inheritance from defaults.toml.
    (root / 'tasks/defaults.toml').write_text('[agent]\ntimeout_sec = 120\n')
    (root / 'tasks/example-practice/task.toml').write_text('artifacts = ["/out/report"]\n')
    (root / 'tasks/example-exam/task.toml').write_text(
        'artifacts = ["/out/report"]\n[agent]\ntimeout_sec = 300\n')
    assert call(site, 'setup') == 0
    out = capsys.readouterr().out
    assert '2 of 2 tasks set a shorter limit of their own (task.toml [agent] timeout_sec): ' \
           'example-practice 120 s, example-exam 300 s' in out

    # > 5 shorter tasks summarize from shortest to longest.
    (root / 'tasks/defaults.toml').unlink()
    shutil.rmtree(root / 'tasks')
    ids = [f't{i}' for i in range(1, 7)]
    for i, tid in enumerate(ids, 1):
        t = make_task(root / 'tasks', tid, f'prompt {tid}')
        (t / 'task.toml').write_text(f'artifacts = ["/out/report"]\n[agent]\ntimeout_sec = {i * 100}\n')
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text()
                   .replace('practice = ["example-practice"]', f'practice = {json.dumps(ids[:3])}')
                   .replace('exam = ["example-exam"]', f'exam = {json.dumps(ids[3:])}'))
    assert call(site, 'setup') == 0
    out = capsys.readouterr().out
    assert '6 of 6 tasks set a shorter limit of their own (task.toml [agent] timeout_sec): ' \
           'from 100 s (t1) to 600 s (t6)' in out


def test_setup_refuses_placeholder_models_while_load_project_allows_offline_check(
        tmp_path, monkeypatch, capsys):
    monkeypatch.setenv('HOME', str(tmp_path / 'home'))
    monkeypatch.delenv('HB_SITE', raising=False)
    monkeypatch.chdir(tmp_path)
    site = tmp_path / 'site.toml'
    site.write_text(SITE)
    assert cli.main(['--site', str(site), 'new', 'demo', '--example', 'tiny']) == 0
    monkeypatch.chdir(tmp_path / 'demo')
    for name in runtime.BUILT_IN:
        make_runtime(tmp_path / 'demo/runtimes' / name, name)
    site.write_text(site.read_text().replace('study/runtimes/', 'demo/runtimes/'))
    capsys.readouterr()
    assert cli.main(['tasks', 'check']) == 0
    assert '2 tasks, 0 with problems' in capsys.readouterr().out
    assert call(site, 'setup') == 1
    assert 'replace the <...> placeholder' in capsys.readouterr().err


def test_doctor_harbor_version_project_placeholders_and_unused_products(
        configured, tmp_path, monkeypatch, capsys):
    root, site = configured
    tools = tmp_path / 'tools'
    tools.mkdir()
    (tools / 'docker').write_text('#!/bin/sh\n')
    (tools / 'docker').chmod(0o755)
    harbor = tools / 'harbor'
    harbor.write_text('#!/bin/sh\necho "harbor 0.24.0"\n')
    harbor.chmod(0o755)
    monkeypatch.setenv('PATH', f'{tools}:{os.environ["PATH"]}')
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'k')
    site.write_text(site.read_text().replace('/usr/bin/true', 'harbor')
                    + '\n[products.extra]\npath = "<unused product dir>"\nadapter = "adapters/none"\n')

    # Valid project + Harbor 0.24.0 + unused product placeholder in site.toml -> ok!
    assert call(site, 'doctor') == 0
    out = capsys.readouterr().out
    assert 'ok  harbor (harbor, 0.24.0)' in out
    assert 'ok  project.toml' in out
    assert 'extra' not in out

    # Wrong Harbor version and non-zero harbor --version -> PROBLEM.
    harbor.write_text('#!/bin/sh\necho "0.23.5"\n')
    assert call(site, 'doctor') == 1
    assert 'found Harbor 0.23.5, expected 0.24.x' in capsys.readouterr().out
    harbor.write_text('#!/bin/sh\necho boom >&2\nexit 2\n')
    assert call(site, 'doctor') == 1
    assert '--version exited with 2: boom' in capsys.readouterr().out

    # Unfilled <...> placeholder in project.toml is flagged while unused product stays ignored.
    harbor.write_text('#!/bin/sh\necho "0.24.0"\n')
    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text().replace('solver-model', '<做题模型名>'))
    assert call(site, 'doctor') == 1
    out = capsys.readouterr().out
    assert 'PROBLEM  project.toml:' in out and '<做题模型名>' in out
    assert 'extra' not in out


def test_doctor_model_probe_and_secret_redaction(configured, tmp_path, monkeypatch, capsys):
    root, site = configured
    tools = tmp_path / 'tools'
    tools.mkdir()
    (tools / 'docker').write_text('#!/bin/sh\n')
    (tools / 'docker').chmod(0o755)
    (tools / 'harbor').write_text('#!/bin/sh\necho 0.24.0\n')
    (tools / 'harbor').chmod(0o755)
    monkeypatch.setenv('PATH', f'{tools}:{os.environ["PATH"]}')
    secret = 'top-secret-doctor-key-12345'
    monkeypatch.setenv('HB_UPSTREAM_KEY', secret)

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            req = json.loads(self.rfile.read(int(self.headers['content-length'])))
            self.server.calls.append((self.path, dict(self.headers), req))
            status, payload = self.server.handler(req)
            body = json.dumps(payload).encode()
            self.send_response(status)
            self.send_header('content-type', 'application/json')
            self.send_header('content-length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *args):
            pass

    with ThreadingHTTPServer(('127.0.0.1', 0), Handler) as srv:
        srv.calls = []
        srv.handler = lambda req: (200, {'id': 'm1', 'content': [{'type': 'text', 'text': 'ok'}]})
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        site.write_text(site.read_text()
                        .replace('/usr/bin/true', 'harbor')
                        .replace('https://example.invalid', f'http://127.0.0.1:{srv.server_port}'))

        # Bare --model inside project dir probes both solver and developer models.
        assert call(site, 'doctor', '--model') == 0
        out = capsys.readouterr().out
        assert 'ok  model solver-model (solver)' in out
        assert 'ok  model developer-model (developer)' in out
        assert [c[2]['model'] for c in srv.calls] == ['solver-model', 'developer-model']
        assert all(c[0] == '/v1/messages' and c[2]['max_tokens'] == 1 for c in srv.calls)

        # Deduplicates when solver and developer use the same model.
        srv.calls.clear()
        cfg = root / 'project.toml'
        cfg.write_text(cfg.read_text().replace('developer-model', 'solver-model'))
        assert call(site, 'doctor', '--model') == 0
        out = capsys.readouterr().out
        assert 'ok  model solver-model (solver, developer)' in out
        assert len(srv.calls) == 1

        # Outside a project dir: bare --model is refused; --model NAME works.
        monkeypatch.chdir(tmp_path)
        assert call(site, 'doctor', '--model') == 1
        assert 'pass --model NAME' in capsys.readouterr().err
        assert call(site, 'doctor', '--model', 'custom-model') == 0
        assert 'ok  model custom-model' in capsys.readouterr().out

        # 401/403 gives auth hint and never leaks secret even if echoed by upstream.
        srv.handler = lambda req: (401, {'error': {'message': f'bad key {secret}'}})
        assert call(site, 'doctor', '--model', 'custom-model') == 1
        captured = capsys.readouterr()
        assert 'check $HB_UPSTREAM_KEY and [models] auth' in captured.out
        assert secret not in captured.out and secret not in captured.err

        # Other 5xx error body sanitizes secret.
        srv.handler = lambda req: (500, {'error': {'message': f'upstream failed with {secret}'}})
        assert call(site, 'doctor', '--model', 'custom-model') == 1
        captured = capsys.readouterr()
        assert 'HTTP 500: upstream failed with ***' in captured.out
        assert secret not in captured.out and secret not in captured.err

        # Missing key reports not tried without hitting upstream.
        srv.calls.clear()
        monkeypatch.delenv('HB_UPSTREAM_KEY')
        assert call(site, 'doctor', '--model', 'custom-model') == 1
        assert 'not tried' in capsys.readouterr().out
        assert not srv.calls
        srv.shutdown()


def test_solver_harness_override_setup_doctor_permissions_and_staleness(
        configured, tmp_path, monkeypatch, capsys):
    root, site = configured
    custom = tmp_path / 'custom-harness'
    (custom / 'sub').mkdir(parents=True)
    (custom / 'start').write_text('#!/bin/sh\necho custom-v2\n', encoding='utf-8')
    (custom / 'start').chmod(0o755)
    (custom / 'sub' / 'helper.py').write_text('X = 1\n', encoding='utf-8')
    (custom / 'MANIFEST.md').write_text('custom manifest\n', encoding='utf-8')
    # Add ignored files/dirs that must not be copied or hashed.
    (custom / '__pycache__').mkdir()
    (custom / '__pycache__' / 'helper.cpython-312.pyc').write_bytes(b'pyc')
    (custom / '.git').mkdir()
    (custom / '.git' / 'HEAD').write_text('ref: refs/heads/main\n')
    (custom / 'stale.pyc').write_bytes(b'pyc')
    expected_hash = tree_hash(custom / 'sub').replace(tree_hash(custom / 'sub'), '')
    del expected_hash
    # Compute expected hash before making custom read-only.
    from harness_builder.harness_repo import tree_hash_filtered
    expected_hash = tree_hash_filtered(custom, ignore_names={'__pycache__', '.git'},
                                       ignore_suffixes=('.pyc', '.pyo'))
    # Simulate a read-only source harness (0o555 dirs / 0o444 files).
    (custom / 'sub' / 'helper.py').chmod(0o444)
    (custom / 'sub').chmod(0o555)

    cfg = root / 'project.toml'
    cfg.write_text(cfg.read_text().replace(
        'settings = { reasoning_effort = "high" }',
        'settings = { reasoning_effort = "high" }\nharness = "../custom-harness"',
    ))
    tools = tmp_path / 'tools'
    tools.mkdir()
    (tools / 'docker').write_text('#!/bin/sh\n')
    (tools / 'docker').chmod(0o755)
    (tools / 'harbor').write_text('#!/bin/sh\necho 0.24.0\n')
    (tools / 'harbor').chmod(0o755)
    monkeypatch.setenv('PATH', f'{tools}:{os.environ["PATH"]}')
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'k')
    site.write_text(site.read_text().replace('/usr/bin/true', 'harbor'))

    capsys.readouterr()
    assert call(site, 'doctor') == 0
    doc_out = capsys.readouterr().out
    assert f'ok  solver harness ({custom.resolve()})' in doc_out

    assert call(site, 'setup') == 0
    setup_out = capsys.readouterr().out
    assert f'harness:  {custom.resolve()}' in setup_out

    staged = root / 'scenario/harness'
    assert (staged / 'MANIFEST.md').read_text() == 'custom manifest\n'
    assert (staged / 'sub/helper.py').read_text() == 'X = 1\n'
    assert not (staged / '__pycache__').exists()
    assert not (staged / '.git').exists()
    assert not (staged / 'stale.pyc').exists()
    # Staged harness must be user-writable so re-running setup never hits PermissionError.
    assert (staged / 'sub').stat().st_mode & 0o200
    assert (staged / 'sub/helper.py').stat().st_mode & 0o200
    assert os.access(staged / 'start', os.X_OK)

    site_json = json.loads((root / 'scenario/site.json').read_bytes())
    assert site_json['initial_harness_source'] == str(custom.resolve())
    assert site_json['initial_harness_sha256'] == expected_hash

    # Re-running setup from the read-only source succeeds cleanly.
    assert call(site, 'setup') == 0

    # Adding ignored files in custom harness does not invalidate setup.
    (custom / 'extra.pyo').write_bytes(b'pyo')
    loaded_proj = project.load_project(cfg, site_path=site)
    loaded_site = project.load_site(site)
    setup.require_current(loaded_proj, loaded_site)

    # Editing an actual file in custom harness without editing project.toml triggers refusal.
    (custom / 'MANIFEST.md').write_text('edited custom manifest\n', encoding='utf-8')
    with pytest.raises(project.ConfigError, match='run hb-host setup again'):
        setup.require_current(loaded_proj, loaded_site)

    # Re-running setup accepts the edit; removing custom harness triggers refusal.
    assert call(site, 'setup') == 0
    (custom / 'sub').chmod(0o755)
    shutil.rmtree(custom)
    with pytest.raises(project.ConfigError, match='run hb-host setup again'):
        setup.require_current(loaded_proj, loaded_site)


def test_solver_harness_validation_errors(configured, tmp_path, monkeypatch, capsys):
    root, site = configured
    cfg = root / 'project.toml'
    orig = cfg.read_text()

    def with_harness(val: str):
        cfg.write_text(orig.replace(
            'settings = { reasoning_effort = "high" }',
            f'settings = {{ reasoning_effort = "high" }}\nharness = {json.dumps(val)}',
        ))

    # 1. Missing directory: load_project succeeds (tasks check runs), setup & doctor refuse.
    with_harness('missing-harness')
    cli.main(['tasks', 'check'])
    assert capsys.readouterr().out.splitlines()[-1] == '2 tasks, 2 with problems'
    assert call(site, 'setup') == 1
    assert 'not found' in capsys.readouterr().err
    assert call(site, 'doctor') == 1
    assert 'PROBLEM  solver harness' in capsys.readouterr().out

    # 2. Non-executable start
    bad = root / 'nonexec-harness'
    bad.mkdir()
    (bad / 'start').write_text('#!/bin/sh\n')
    (bad / 'start').chmod(0o644)
    with_harness('nonexec-harness')
    assert call(site, 'setup') == 1
    assert 'no executable start' in capsys.readouterr().err

    # 3. Overlapping state, scenario, tasks, and task_bank
    cfg.write_text(orig)
    assert call(site, 'setup') == 0  # create a setup-generated scenario first
    for bad_dir, expected_msg in [
        (root / 'state/v1', 'hb-host export DIR'),
        (root / 'scenario/sub', 'scenario directory'),
        (root / 'tasks/sub', '[tasks] path'),
    ]:
        bad_dir.mkdir(parents=True, exist_ok=True)
        (bad_dir / 'start').write_text('#!/bin/sh\n')
        (bad_dir / 'start').chmod(0o755)
        with_harness(str(bad_dir))
        assert call(site, 'setup') == 1
        assert expected_msg in capsys.readouterr().err

    # 4. Overlapping task_bank
    bank_dir = tmp_path / 'bank'
    bank_harness = bank_dir / 'h'
    bank_harness.mkdir(parents=True)
    (bank_harness / 'start').write_text('#!/bin/sh\n')
    (bank_harness / 'start').chmod(0o755)
    with_harness(str(bank_harness))
    loaded = project.load_project(cfg, site_path=site)
    from dataclasses import replace
    with pytest.raises(project.ConfigError, match='task_bank'):
        project.check_solver_harness(replace(loaded, task_bank=bank_dir))

    # 5. Blank string in [solver] harness rejected by load_project
    with_harness('   ')
    with pytest.raises(project.ConfigError, match='harness'):
        project.load_project(cfg, site_path=site)


def test_runtime_descriptor_optional_developer_validation(tmp_path):
    adapter = make_adapter(tmp_path / 'dev-agent', {**MY_AGENT, 'developer': 'dev.py'})
    (adapter / 'dev.py').write_text('# dev\n')
    desc = runtime.descriptor(adapter)
    assert desc['developer'] == 'dev.py'
    assert runtime.program(desc) == Path('bin/my-agent')
    assert 'dsh' in runtime.developer_products({})
    assert 'claude-code' in runtime.developer_products({})
    assert 'dev-agent' in runtime.developer_products({'dev-agent': adapter, 'broken': tmp_path / 'missing'})

    (adapter / 'dev.py').unlink()
    with pytest.raises(project.ConfigError, match='developer launcher dev.py'):
        runtime.descriptor(adapter)

    for bad, msg in [
        (123, 'expected a text'),
        ('../dev.py', 'file name inside'),
        ('sub/dev.py', 'file name inside'),
        ('.hidden', 'file name inside'),
    ]:
        (adapter / 'product.json').write_text(json.dumps({**MY_AGENT, 'developer': bad}))
        with pytest.raises(project.ConfigError, match=msg):
            runtime.descriptor(adapter)


def test_dsh_as_developer_product_and_custom_developer_adapter_e2e(configured, tmp_path, monkeypatch, capsys):
    root, site = configured
    # 1. Built-in dsh as developer product (setup + LocalSandbox command check).
    cfg = root / 'project.toml'
    orig_cfg = cfg.read_text()
    cfg.write_text(orig_cfg.replace(
        '# 开发 agent 产品：claude-code、dsh、codex，或站点文件 [products.<名称>] 里带 developer 的产品\nproduct = "claude-code"',
        'product = "dsh"'))
    site.write_text(site.read_text().replace('args = []', 'args = ["--effort", "max"]'))
    assert call(site, 'setup') == 0, capsys.readouterr().err
    scene = scenario.load(root / 'scenario')
    assert scene.developer['product'] == 'dsh'
    assert scene.developer['adapter'] == 'developer'
    assert scene.developer['command'][-2:] == ['--effort', 'max']
    assert (scene.root / 'developer/developer.py').is_file()

    # Legacy scenario with product_runtime but no adapter is refused cleanly.
    legacy = tmp_path / 'legacy'
    shutil.copytree(scene.root, legacy)
    legacy_cfg = json.loads((legacy / 'scenario.json').read_text())
    legacy_cfg['developer'].pop('adapter')
    (legacy / 'scenario.json').write_text(json.dumps(legacy_cfg))
    with pytest.raises(Exception, match='earlier hb-host'):
        make_sandbox(scenario.load(legacy), 'local')

    # 2. Custom product adapter with developer launcher + sibling helper module end-to-end.
    custom_desc = {
        'name': 'custom-dev',
        'launcher': 'launch.py',
        'developer': 'custom_dev.py',
        'harness': 'harness',
        'version_command': ['/opt/hb/product/bin/custom-dev', '--version'],
        'settings': {},
    }
    adapter = make_adapter(site.parent / 'adapters/custom-dev', custom_desc)
    (adapter / 'helper.py').write_text('TAG = "from-helper"\n', encoding='utf-8')
    (adapter / 'custom_dev.py').write_text(
        f'import json, os, sys\nfrom pathlib import Path\nfrom helper import TAG\n'
        f'home = Path(os.environ["HOME"]) / ".custom"\nhome.mkdir(exist_ok=True)\n'
        f'Path("dev_ran.json").write_text(json.dumps({{\n'
        f'  "tag": TAG, "args": sys.argv[1:], "brief": Path(os.environ["HB_BRIEF"]).read_text(),\n'
        f'  "url": os.environ["HB_MODEL_URL"], "model": os.environ["HB_MODEL"],\n'
        f'  "key": os.environ["HB_MODEL_KEY"], "runtime": os.environ["HB_DEVELOPER_RUNTIME"],\n'
        f'  "home": str(home), "secret": os.environ.get("HB_UPSTREAM_KEY"),\n'
        f'}}))\n',
        encoding='utf-8',
    )
    rt = root / 'runtimes/custom-dev/bin/custom-dev'
    rt.parent.mkdir(parents=True)
    rt.write_text('#!/bin/sh\n')
    rt.chmod(0o755)
    site.write_text(
        SITE.replace('args = []', 'args = ["--mode", "auto"]')
        + '\n[products.custom-dev]\npath = "study/runtimes/custom-dev"\nadapter = "adapters/custom-dev"\n'
    )
    cfg.write_text(orig_cfg.replace('product = "claude-code"', 'product = "custom-dev"'))
    assert call(site, 'setup') == 0, capsys.readouterr().err
    scene = scenario.load(root / 'scenario')
    assert scene.developer['product'] == 'custom-dev'
    assert 'custom_dev.py' in scene.developer['command'][2]
    assert (scene.root / 'developer/helper.py').is_file()

    # Check require_current detects edits to developer adapter folder.
    loaded_proj = project.load_project(cfg, site_path=site)
    loaded_site = project.load_site(site)
    setup.require_current(loaded_proj, loaded_site)
    (adapter / 'helper.py').write_text('TAG = "edited"\n', encoding='utf-8')
    with pytest.raises(project.ConfigError, match='developer adapter'):
        setup.require_current(loaded_proj, loaded_site)
    assert call(site, 'setup') == 0, capsys.readouterr().err
    scene = scenario.load(root / 'scenario')

    class State:
        def __init__(self, sc):
            self.root = tmp_path / 'custom-state'
            self.ledger = None
            self.scenario = sc

            class Repo:
                versions_dir = tmp_path / 'custom-state/versions'

                def path(self, v):
                    return root / 'scenario/harness'

            self.repo = Repo()

    monkeypatch.setenv('HB_UPSTREAM_KEY', 'host-secret')
    local = make_sandbox(scene, 'local')
    session = DevSession(State(scene), None, local)
    lay = session.prepare()
    assert (lay.bin / 'developer/helper.py').is_file()
    out = local.run(lay, session.command, {'HB_MODEL_KEY': 'sandbox-key', 'HB_MODEL': 'dev-m'},
                    'http://127.0.0.1:9999', tmp_path / 'logs', 5, hidden_env=('HB_UPSTREAM_KEY',))
    assert out['result'].exit_code == 0, out['result'].stderr.read_text()
    ran = json.loads((lay.workspace / 'dev_ran.json').read_text())
    assert ran == {
        'tag': 'edited',
        'args': ['--mode', 'auto'],
        'brief': lay.brief.read_text(),
        'url': 'http://127.0.0.1:9999',
        'model': 'dev-m',
        'key': 'sandbox-key',
        'runtime': str(root / 'runtimes/custom-dev'),
        'home': str(lay.workspace / '.home/.custom'),
        'secret': None,
    }


def test_site_separate_developer_upstream_and_doctor_probe(configured, tmp_path, monkeypatch, capsys):
    root, site = configured
    tools = tmp_path / 'tools'
    tools.mkdir()
    (tools / 'docker').write_text('#!/bin/sh\n')
    (tools / 'docker').chmod(0o755)
    (tools / 'harbor').write_text('#!/bin/sh\necho 0.24.0\n')
    (tools / 'harbor').chmod(0o755)
    monkeypatch.setenv('PATH', f'{tools}:{os.environ["PATH"]}')

    # 1. load_site translation & validation for developer_auth / developer_upstream_*.
    site.write_text(SITE.replace(
        'upstream_key_env = "HB_UPSTREAM_KEY"',
        'upstream_key_env = "HB_UPSTREAM_KEY"\nauth = "bearer"\n'
        'developer_upstream_url = "https://dev.example.invalid"\n'
        'developer_upstream_key_env = "HB_DEV_KEY"\n'
        'developer_auth = "x-api-key"',
    ))
    loaded = project.load_site(site)
    assert loaded.models['upstream_auth_header'] == 'authorization'
    assert loaded.models['upstream_auth_prefix'] == 'Bearer '
    assert loaded.models['developer_upstream_auth_header'] == 'x-api-key'
    assert loaded.models['developer_upstream_auth_prefix'] == ''
    assert 'developer_auth' not in loaded.models

    # Empty developer_upstream_auth_prefix allowed without developer_auth.
    site.write_text(SITE.replace(
        'upstream_key_env = "HB_UPSTREAM_KEY"',
        'upstream_key_env = "HB_UPSTREAM_KEY"\n'
        'developer_upstream_auth_header = "x-custom"\n'
        'developer_upstream_auth_prefix = ""',
    ))
    assert project.load_site(site).models['developer_upstream_auth_prefix'] == ''

    # Conflicts & invalid values rejected.
    for extra, match in [
        ('developer_auth = "bearer"\ndeveloper_upstream_auth_header = "x"', 'developer_auth'),
        ('developer_auth = "bearer"\ndeveloper_upstream_auth_prefix = "Token "', 'developer_auth'),
        ('developer_auth = "token"', 'developer_auth'),
        ('developer_upstream_key_env = "sk-bad"', 'developer_upstream_key_env'),
    ]:
        site.write_text(SITE.replace('upstream_key_env = "HB_UPSTREAM_KEY"',
                                     f'upstream_key_env = "HB_UPSTREAM_KEY"\n{extra}'))
        with pytest.raises(project.ConfigError, match=match):
            project.load_site(site)

    # 2. doctor & doctor --model with two live upstream servers.
    sol_secret = 'solver-top-secret-111'
    dev_secret = 'developer-top-secret-222'
    monkeypatch.setenv('HB_UPSTREAM_KEY', sol_secret)
    monkeypatch.setenv('HB_DEV_KEY', dev_secret)

    def make_srv(status_fn):
        class H(BaseHTTPRequestHandler):
            def do_POST(self):
                req = json.loads(self.rfile.read(int(self.headers['content-length'])))
                self.server.calls.append((self.path, {k.lower(): v for k, v in self.headers.items()}, req))
                st, payload = status_fn(self.headers, req)
                body = json.dumps(payload).encode()
                self.send_response(st)
                self.send_header('content-type', 'application/json')
                self.send_header('content-length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass
        s = ThreadingHTTPServer(('127.0.0.1', 0), H)
        s.calls = []
        threading.Thread(target=s.serve_forever, daemon=True).start()
        return s

    sol_srv = make_srv(lambda h, r: (200, {'id': 's', 'content': [{'type': 'text', 'text': 'ok'}]}))
    dev_status = [200]
    dev_srv = make_srv(lambda h, r: (
        (dev_status[0], {'error': {'message': f'bad {dev_secret}'}})
        if dev_status[0] != 200 else
        (200, {'id': 'd', 'content': [{'type': 'text', 'text': 'ok'}]})
    ))
    try:
        site.write_text(
            SITE.replace('/usr/bin/true', 'harbor')
            .replace('https://example.invalid', f'http://127.0.0.1:{sol_srv.server_port}')
            .replace('upstream_key_env = "HB_UPSTREAM_KEY"',
                     f'upstream_key_env = "HB_UPSTREAM_KEY"\nauth = "bearer"\n'
                     f'developer_upstream_url = "http://127.0.0.1:{dev_srv.server_port}"\n'
                     f'developer_upstream_key_env = "HB_DEV_KEY"\n'
                     f'developer_auth = "x-api-key"')
        )
        # Even when solver and developer use the same model name, separate upstreams probe both.
        cfg = root / 'project.toml'
        cfg.write_text(cfg.read_text().replace('developer-model', 'solver-model'))
        assert call(site, 'doctor', '--model') == 0
        out = capsys.readouterr().out
        assert 'ok  developer model key $HB_DEV_KEY' in out
        assert 'ok  developer model service address' in out
        assert 'ok  model solver-model (solver)' in out
        assert 'ok  model solver-model (developer)' in out
        assert len(sol_srv.calls) == 1 and sol_srv.calls[0][1]['authorization'] == f'Bearer {sol_secret}'
        assert len(dev_srv.calls) == 1 and dev_srv.calls[0][1]['x-api-key'] == dev_secret

        # --model NAME also probes both upstreams when separate.
        sol_srv.calls.clear()
        dev_srv.calls.clear()
        assert call(site, 'doctor', '--model', 'shared-m') == 0
        out = capsys.readouterr().out
        assert 'ok  model shared-m (solver upstream)' in out
        assert 'ok  model shared-m (developer upstream)' in out
        assert len(sol_srv.calls) == 1 and len(dev_srv.calls) == 1

        # 401 on developer upstream cites $HB_DEV_KEY and developer_auth, and redacts dev_secret.
        dev_status[0] = 401
        assert call(site, 'doctor', '--model') == 1
        captured = capsys.readouterr()
        assert 'check $HB_DEV_KEY and [models] developer_auth' in captured.out
        assert dev_secret not in captured.out and dev_secret not in captured.err

        # 500 on developer upstream redacts dev_secret.
        dev_status[0] = 500
        assert call(site, 'doctor', '--model') == 1
        captured = capsys.readouterr()
        assert 'HTTP 500: bad ***' in captured.out
        assert dev_secret not in captured.out

        # Missing developer key marks targets not tried without hitting upstream.
        sol_srv.calls.clear()
        dev_srv.calls.clear()
        monkeypatch.delenv('HB_DEV_KEY')
        assert call(site, 'doctor', '--model') == 1
        out = capsys.readouterr().out
        assert 'PROBLEM  developer model key $HB_DEV_KEY: not set' in out
        assert 'not tried (fix model key/address above)' in out
        assert not sol_srv.calls and not dev_srv.calls
    finally:
        sol_srv.shutdown()
        dev_srv.shutdown()


def test_runtime_descriptor_optional_api_and_codex_built_in(tmp_path):
    assert 'codex' in runtime.BUILT_IN
    assert 'codex' in runtime.developer_products({})

    codex_desc = runtime.descriptor(runtime.built_in('codex'))
    assert runtime.api_format(codex_desc) == 'responses'
    assert runtime.api_format(runtime.descriptor(runtime.built_in('dsh'))) == 'messages'

    adapter = make_adapter(tmp_path / 'resp-agent', {**MY_AGENT, 'api': 'responses'})
    assert runtime.api_format(runtime.descriptor(adapter)) == 'responses'

    for bad, msg in [(123, 'expected a text'), ('chat', 'expected "messages" or "responses"')]:
        (adapter / 'product.json').write_text(json.dumps({**MY_AGENT, 'api': bad}))
        with pytest.raises(project.ConfigError, match=msg):
            runtime.descriptor(adapter)


def test_doctor_model_probe_uses_product_api_and_skips_dedup_on_mismatch(
        configured, tmp_path, monkeypatch, capsys):
    root, site = configured
    tools = tmp_path / 'tools'
    tools.mkdir()
    (tools / 'docker').write_text('#!/bin/sh\n')
    (tools / 'docker').chmod(0o755)
    (tools / 'harbor').write_text('#!/bin/sh\necho 0.24.0\n')
    (tools / 'harbor').chmod(0o755)
    monkeypatch.setenv('PATH', f'{tools}:{os.environ["PATH"]}')
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'probe-secret')

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            req = json.loads(self.rfile.read(int(self.headers['content-length'])))
            self.server.calls.append((self.path, {k.lower(): v for k, v in self.headers.items()}, req))
            body = json.dumps({'id': 'ok', 'object': 'response'}).encode()
            self.send_response(200)
            self.send_header('content-type', 'application/json')
            self.send_header('content-length', str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *args):
            pass

    with ThreadingHTTPServer(('127.0.0.1', 0), Handler) as srv:
        srv.calls = []
        threading.Thread(target=srv.serve_forever, daemon=True).start()
        site.write_text(
            site.read_text()
            .replace('/usr/bin/true', 'harbor')
            .replace('https://example.invalid', f'http://127.0.0.1:{srv.server_port}')
            + '\n[products.codex]\npath = "study/runtimes/codex"\n'
        )
        cfg = root / 'project.toml'
        # Same model and same upstream, but solver=codex (responses) and developer=claude-code (messages)
        # must NOT collapse into one probe.
        cfg.write_text(
            cfg.read_text()
            .replace('product = "dsh"', 'product = "codex"', 1)
            .replace('settings = { reasoning_effort = "high" }',
                     'settings = { reasoning_effort = "xhigh" }', 1)
            .replace('developer-model', 'solver-model')
        )
        assert call(site, 'doctor', '--model') == 0
        out = capsys.readouterr().out
        assert 'ok  model solver-model (solver)' in out
        assert 'ok  model solver-model (developer)' in out
        assert len(srv.calls) == 2
        sol_call, dev_call = srv.calls
        assert sol_call[0] == '/v1/responses'
        assert 'anthropic-version' not in sol_call[1]
        assert sol_call[2] == {'model': 'solver-model', 'input': 'hi',
                               'max_output_tokens': 16, 'store': False}
        assert dev_call[0] == '/v1/messages'
        assert dev_call[1]['anthropic-version'] == '2023-06-01'

        # When both solver and developer use codex and share model/upstream, collapse into 1 responses probe.
        srv.calls.clear()
        cfg.write_text(cfg.read_text().replace('product = "claude-code"', 'product = "codex"'))
        assert call(site, 'doctor', '--model') == 0
        out = capsys.readouterr().out
        assert 'ok  model solver-model (solver, developer)' in out
        assert len(srv.calls) == 1
        assert srv.calls[0][0] == '/v1/responses'
        srv.shutdown()

    # Setup with codex for both solver and developer succeeds and stages codex files.
    assert call(site, 'setup') == 0
    scene = root / 'scenario'
    s = scenario.load(scene)
    assert s.solver_settings == {'reasoning_effort': 'xhigh'}
    assert s.developer['product'] == 'codex'
    assert (scene / 'developer/developer.py').is_file()
    assert json.loads((scene / 'product.json').read_bytes())['api'] == 'responses'
