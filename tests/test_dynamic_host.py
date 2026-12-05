"""Test the public CLI boundary independently of the native qualification runner."""
import json
from pathlib import Path
import shutil

import pytest

from harness_builder import cli, project, setup
from test_project_setup import configured, install, call


@pytest.fixture
def assembled(configured, capsys):
    root, site = configured
    for folder in (setup.PACKAGE / 'examples/tiny/tasks').iterdir():
        shutil.copytree(folder, root / 'tasks' / folder.name, dirs_exist_ok=True)
    install(site)
    assert call(site, 'setup') == 0
    capsys.readouterr()
    return root, site


def test_dynamic_host_end_to_end(assembled, tmp_path, capsys, monkeypatch):
    root, site = assembled
    script = root / 'scenario/qualify.py'
    script.write_text('''import os,json,pathlib
assert 'HB_UPSTREAM_KEY' not in os.environ
p=pathlib.Path(os.environ['HB_OUT'])
assert p.stat().st_mode & 0o077 == 0
(p/'qualification.json').write_text(json.dumps(dict(qualified=True,product_launch='passed',oracle=1,nop=0,native_score_replay=1)))
''')
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'never-export')
    args = ['tasks', 'check', '--dynamic', '--timeout', '10', '--audit', str(tmp_path/'audit')]
    assert call(site, *args, '--task', 'example-exam') == 1
    assert not (tmp_path/'audit').exists()
    assert call(site, *args, '--all-practice') == 0
    result = json.loads(capsys.readouterr().out)
    assert result['qualified'] and [x['id'] for x in result['tasks']] == ['example-practice']
    assert not (root/'state').exists()
    assert call(site, *args, '--all-practice') == 1  # never reuse an audit
    with (root/'tasks/example-practice/instruction.md').open('a') as f:
        f.write('\nrevision')
    assert call(site, *args[:-1], str(tmp_path/'other'), '--all-practice') == 1
    assert 'changed since setup' in capsys.readouterr().err
    assert not (tmp_path/'other').exists()


def test_nonpassing_evidence_is_not_success(assembled, tmp_path, capsys):
    root, site = assembled
    (root/'scenario/qualify.py').write_text('pass\n')
    assert call(site,'tasks','check','--dynamic','--all-selected','--timeout','10','--audit',str(tmp_path/'audit')) == 1
    result = json.loads(capsys.readouterr().out)
    assert not result['qualified'] and len(result['tasks']) == 1
    assert result['tasks'][0]['exit_code'] == 0
    with site.open('a') as f:
        f.write('\n# configuration changed\n')
    assert call(site,'tasks','check','--dynamic','--all-practice','--timeout','10','--audit',str(tmp_path/'stale')) == 1
    assert not (tmp_path/'stale').exists()
