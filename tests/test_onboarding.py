import json
from pathlib import Path
import shutil

import pytest

from harness_builder import cli, evaluation, product_install, project
from harness_builder.harness_repo import tree_hash
from project_support import make_runtime
from test_evaluation import qualifying


@pytest.fixture
def host(tmp_path, capsys, monkeypatch):
    monkeypatch.chdir(tmp_path)
    monkeypatch.setenv('HOME', str(tmp_path / 'home'))
    monkeypatch.delenv('HB_SITE', raising=False)
    monkeypatch.setenv('ANTHROPIC_AUTH_TOKEN', 'private-canary')
    monkeypatch.setenv('ANTHROPIC_BASE_URL', 'https://private-canary.invalid')
    monkeypatch.setattr('builtins.input', lambda *a: pytest.fail('unexpected prompt'))
    def run(*args, code=0):
        rc = cli.main(['--json', *args])
        out, err = capsys.readouterr()
        assert 'private-canary' not in out + err
        assert rc == code, (out, err)
        row = json.loads(out)
        assert row['schema_version'] == 1 and row['stage'] and row['next_action']
        return row
    return run


def test_first_use_and_retry(host, tmp_path, monkeypatch):
    calls = []
    def install(name, dest):
        calls.append(name)
        if len(calls) == 2:
            raise project.ConfigError('interrupted')
        make_runtime(dest, name)
    monkeypatch.setattr(product_install, 'install', install)
    before = tree_hash(tmp_path)
    preview = host('prepare', code=1)
    assert preview['next_command'] == ['hb-host', 'prepare', '--install']
    assert not calls and tree_hash(tmp_path) == before
    assert not host('prepare', '--install', code=1)['ready']
    site = project.HOME_SITE.expanduser()
    assert not site.exists()
    ready = host('prepare', '--install')
    assert ready['ready'] and ready['created'] and len(calls) == 3
    assert 'private-canary' not in site.read_text()
    assert evaluation.pinned(project.load_site(site).developer['image'])
    assert not host('prepare', '--install')['created'] and len(calls) == 3
    result = host('init', '--example', 'tiny', '--model', 'shared', '--method', 'research-v1')
    assert result['created'] and result['next_command'] == ['hb-host', 'plan', '--test']
    before = tree_hash(tmp_path)
    plan = host('plan')
    assert plan['plan_id'] and plan['method'] == 'research-v1' and plan['target'] == 'deliver'
    assert plan['models'] == dict(developer='shared', solver='shared')
    assert plan['budget']['developer']['seconds'] <= 600
    assert plan['budget']['per_run']['requests'] <= 20
    assert plan['site'] == str(site) and plan['next_command'] == result['next_command']
    assert host('init', '--example', 'tiny', '--model', 'different')['differences']
    assert host('new', tmp_path.name, '--example', 'tiny', code=1)['issues']
    assert tree_hash(tmp_path) == before


def test_isolated_reuse_and_harbor_intake(host, tmp_path, monkeypatch):
    shared = project.HOME_SITE.expanduser()
    shared.parent.mkdir(parents=True)
    shared.write_text('not a usable site')
    packages = tmp_path / 'existing packages'
    for name in ('claude-code', 'dsh'):
        make_runtime(packages / name, name)
    monkeypatch.setattr(product_install, 'install', lambda *a: pytest.fail('unexpected install'))
    args = ['prepare', '--local', '--runtime-dir', str(packages)]
    check = host(*args, code=1)
    assert check['next_command'][1:] == [*args, '--apply']
    assert host(*args, '--apply')['ready']
    assert not host(*args, '--apply')['created']
    assert host(*args, '--key-env', 'OTHER', '--apply', code=1)['issues'][0]['code'] == 'SITE_CONFLICT'
    assert shared.read_text() == 'not a usable site'
    assert project.find_site(None, tmp_path) == tmp_path / 'site.toml'
    assert project.load_site(tmp_path / 'site.toml').products['dsh'] == packages / 'dsh'
    source = Path(project.__file__).parent / 'examples/tiny/tasks'
    shutil.copytree(source, tmp_path / 'bench')
    result = host('init', '--tasks', 'bench', '--practice', 'example-practice', '--exam', 'example-exam',
                  '--agent', 'dsh', '--model', 'solve', '--developer-model', 'research',
                  '--hours', '2', '--requests', '80')
    assert result['created'] and not result['issues']
    plan = host('plan')
    assert plan['budget']['developer'] == {'seconds': 7200, 'requests': 80}
    assert plan['models'] == {'solver': 'solve', 'developer': 'research'}
    assert plan['next_command'] == ['hb-host', 'plan', '--test']
    assert not (tmp_path / 'state').exists()


def test_missing_credentials_before_freeze(host, tmp_path, monkeypatch):
    monkeypatch.delenv('ANTHROPIC_AUTH_TOKEN')
    for name in ('claude-code', 'dsh'):
        make_runtime(tmp_path / 'existing' / name, name)
    host('prepare', '--runtime-dir', 'existing', '--apply')
    host('init', '--example', 'tiny', '--model', 'model')
    plan = host('plan')
    assert plan['launch_issues'][0]['path'] == 'ANTHROPIC_AUTH_TOKEN'
    assert plan['next_command'] == ['hb-host', 'plan', '--test']
    refusal = host('go', '--accept-plan', plan['plan_id'], code=1)
    assert refusal['issues'][0]['code'] == 'MODEL_ENV_REQUIRED'
    assert not (tmp_path / 'state').exists() and not (tmp_path / 'task-check').exists()


def test_no_inferred_rule_or_overwrite(host, tmp_path, monkeypatch):
    assert host('init', '--model', 'test', code=1)['next_action'] == 'request_scoring_rule'
    (tmp_path / 'tasks').mkdir()
    before = tree_hash(tmp_path)
    host('init', '--example', 'tiny', '--model', 'test', code=1)
    assert tree_hash(tmp_path) == before
    monkeypatch.setenv('HB_SITE', str(tmp_path / 'other.toml'))
    assert 'HB_SITE' in host('prepare', '--local', '--install', code=1)['issues'][0]['message']
    assert tree_hash(tmp_path) == before


def test_collect_missing_inputs(host, tmp_path, monkeypatch):
    result = host('new', 'demo', '--example', 'tiny')
    assert result['created'] and result['project'] == str(tmp_path / 'demo')
    monkeypatch.chdir(tmp_path / 'demo')
    plan = host('plan', code=1)
    assert {i['path'] for i in plan['issues']} >= {
        'solver.model', 'developer.model', 'site.products.dsh.path', 'site.products.claude-code.path'}
    assert not plan['plan_id'] and not (tmp_path / 'demo/state').exists()


def test_machine_usage_errors_do_not_echo_arguments(host):
    failure = host('init', '--hours', 'private-canary', code=2)
    assert not failure['ready'] and failure['issues'][0]['code'] == 'USAGE_ERROR'


def test_suggested_command_keeps_authorization_scope(qualifying, capsys, monkeypatch):
    root, site = qualifying
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'test-only')
    scope = ['--exam', '--sandbox', 'local']
    prefix = ['hb-host', '--site', str(site)]
    def invoke(argv):
        assert cli.main(['--json', *argv[1:]]) == 0
        return json.loads(capsys.readouterr().out)
    preview = invoke([*prefix, 'plan', *scope])
    assert preview['next_command'] == [*prefix, 'plan', '--test', *scope]
    tested = invoke(preview['next_command'])
    assert tested['launch_ready'] and tested['plan_id'] == preview['plan_id']
    assert tested['next_command'] == [*prefix, 'go', '--detach', *scope]
    assert '--accept-plan' not in tested['next_command']
    monkeypatch.delenv('HB_UPSTREAM_KEY')
    offline = invoke([*prefix, 'plan', *scope])
    assert offline['ready'] and not offline['launch_ready'] and 'next_command' not in offline
    assert not (root / 'state').exists()
