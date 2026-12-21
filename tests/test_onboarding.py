import json
from pathlib import Path
import shutil

import pytest

from harness_builder import cli, project
from harness_builder.harness_repo import tree_hash
from project_support import make_runtime
from test_evaluation import qualifying
from test_simple import signoff  # noqa: F401 - fixture needed by qualifying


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


def test_first_use_and_retry(host, tmp_path):
    preview = host('prepare', code=1)
    assert preview['next_command'] == ['hb-host', 'prepare', '--apply']
    assert host('prepare', '--apply')['created']
    assert not host('prepare', '--apply')['created']
    site = project.HOME_SITE.expanduser()
    assert project.load_site(site).native and 'private-canary' not in site.read_text()


def test_no_inferred_rule_or_overwrite(host, tmp_path, monkeypatch):
    assert host('init', '--model', 'test', code=1)['next_action'] == 'request_scoring_rule'
    (tmp_path / 'tasks').mkdir()
    before = tree_hash(tmp_path)
    host('init', '--example', 'tiny', '--model', 'test', code=2)
    assert tree_hash(tmp_path) == before
    monkeypatch.setenv('HB_SITE', str(tmp_path / 'other.toml'))
    assert 'HB_SITE' in host('prepare', '--local', '--apply', code=1)['issues'][0]['message']
    assert tree_hash(tmp_path) == before


def test_collect_missing_inputs(host, tmp_path, monkeypatch):
    result = host('new', 'demo')
    assert result['created'] and result['cwd'] == str(tmp_path / 'demo')
    assert result['next_command'] == ['hb-host', 'connect']
    monkeypatch.chdir(tmp_path / 'demo')
    plan = host('plan', code=1)
    assert plan['issues'][0]['code'] == 'SCORING_RULE_REQUIRED'
    assert not plan['plan_id'] and not (tmp_path / 'demo/project.toml').exists()
    discovered = host('connect', code=1)
    assert discovered['issues'][0]['code'] == 'SITE_REQUIRED'
    assert discovered['draft']['agent']['model'] == '' and discovered['draft']['developer']['model'] == ''
    assert discovered['draft']['evaluation']['scores'] == []
    assert not (tmp_path / 'demo/project.toml').exists() and not (tmp_path / 'demo/state').exists()


def test_machine_usage_errors_do_not_echo_arguments(host):
    failure = host('init', '--hours', 'private-canary', code=2)
    assert not failure['ready'] and failure['issues'][0]['code'] == 'USAGE_ERROR'


def test_suggested_command_keeps_authorization_scope(qualifying, capsys, monkeypatch):
    root, site = qualifying
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'test-only')
    scope = ['--until', 'baseline']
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
