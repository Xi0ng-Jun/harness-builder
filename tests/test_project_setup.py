"""project.toml and site.toml through new, doctor and setup, to a scenario the core loads."""
import json
import os
from pathlib import Path
import sys

import pytest

from harness_builder import cli, runtime, scenario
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


def make_runtime(folder: Path, name: str) -> Path:
    entry = folder / runtime.executable(name)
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
                            .replace('exam = []', f'exam = {exam}', 1))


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
    for name in runtime.PRODUCTS:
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
    assert '<做题模型名>' in blank and '<开发沙盒镜像>' in (tmp_path / 'blank/site.toml').read_text()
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
    assert 'at most 4 runs' in out and 'at most 2.1 hours' in out and 'hb-host check' in out
    assert not (root / 'state').exists()
    scene = root / 'scenario'
    s = scenario.load(scene)
    assert s.models['url_host'] == 'host.docker.internal' and 'listen_host' not in s.models
    assert s.initial_harness == s.compare_folder('baseline')
    assert s.exam_settings['repeats'] == 1 and s.limits['dev_budget'] == {'requests': 100}
    assert all((scene / argv[-1]).is_file() for argv in s.commands.values())
    data = json.loads((scene / 'site.json').read_bytes())
    dsh, claude = root / 'runtimes/dsh', root / 'runtimes/claude-code'
    assert data['product_runtime'] == str(dsh) and data['product_runtime_sha256'] == tree_hash(dsh)
    assert s.developer['product_runtime'] == str(claude)
    assert s.developer['product_runtime_sha256'] == tree_hash(claude)
    assert s.developer['command'] == runtime.descriptor('claude-code')['version_command'][:1]
    assert s.developer['image'] == 'example-developer-image' and 'args' not in s.developer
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
    for name in runtime.PRODUCTS:
        # The runtime folder is itself a link, and its program is a link inside it.
        real = tmp_path / 'data' / name
        entry = make_runtime(real, name)
        entry.rename(real / 'program')
        entry.symlink_to(os.path.relpath(real / 'program', entry.parent))
        (tmp_path / f'{name}-link').symlink_to(real)
    site = (project / 'site.toml').read_text()
    for placeholder, value in [('<模型服务地址>', 'https://example.invalid'),
                               ('<开发沙盒镜像>', 'example-image'),
                               ('<DSH 运行包文件夹>', '../../dsh-link'),
                               ('<Claude Code 运行包文件夹>', str(tmp_path / 'claude-code-link'))]:
        site = site.replace(placeholder, value)
    (project / 'site.toml').write_text(site)
    tools = tmp_path / 'tools'
    tools.mkdir()
    for tool in ('docker', 'harbor'):
        (tools / tool).write_text('#!/bin/sh\n')
        (tools / tool).chmod(0o755)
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
    config.write_text(config.read_text().replace('score_seconds = 60', 'score_seconds = 45'))
    capsys.readouterr()
    assert call(site, 'setup') == 0
    assert f'scenario: {root / "scenario"} (rebuilt)' in capsys.readouterr().out
    assert not [p for p in root.iterdir() if p.name.startswith('.hb-setup-')]
    assert cli.main(['status']) == 0
    records = Ledger(root / 'state/ledger').entries('scenario')
    assert [r['data']['config']['limits']['score_seconds'] for r in records] == [60, 45]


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
    for args, where in [(['develop', '--sandbox', 'local', '--materials', path], '--materials'),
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
    err = refused(original.replace('requests = 100\n', ''))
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
    (root / 'runtimes/claude-code' / runtime.executable('claude-code')).chmod(0o644)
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
    entry = root / 'runtimes/claude-code' / runtime.executable('claude-code')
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
    install_bin(layout.bin, developer_product=True)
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
