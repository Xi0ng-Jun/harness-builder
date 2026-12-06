"""Offline task preflight, independent of an assembled scenario or installed site."""
from hashlib import sha256
import json
import os
from pathlib import Path
import shutil
import socket
import subprocess

import pytest

from harness_builder import cli, project, task_catalog, tasks_check


VALID = '''schema_version = "1.4"
artifacts = ["/work/answer"]
[environment]
os = "Linux"
cpus = 2
[agent]
user = 1000
[verifier]
timeout_sec = 30
'''
RUNTIME = {'qualified', 'oracle', 'nop', 'native_score_replay', 'product_launch'}


@pytest.fixture
def collection(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    Path('project.toml').write_text(project.PROJECT_EXAMPLE.format(
        name='preflight', practice='["example-practice"]', exam='["example-exam"]'))
    for side in ('practice', 'exam'):
        root = Path('tasks') / f'example-{side}'
        for name, content in {
            'task.toml': VALID,
            'instruction.md': f'Private {side} task description canary',
            'environment/Dockerfile': 'FROM debian:stable-slim\n',
            'tests/test.sh': 'touch ran-private-verifier; exit 55\n',
            'solution/solve.sh': 'touch ran-private-oracle; exit 55\n',
        }.items():
            dest = root / name
            dest.parent.mkdir(exist_ok=True, parents=True)
            dest.write_text(content)
    return Path('tasks/example-practice'), Path('tasks/example-exam')


def _run(capsys, *flags, code=0):
    assert cli.main(['tasks', 'check', *flags]) == code
    captured = capsys.readouterr()
    assert not captured.err
    report = json.loads(captured.out)
    assert report['mode'] == 'static'
    for row in [report, *report['tasks']]:
        assert all(row[k] == 'not_run' for k in RUNTIME)
        assert 'score' not in row
    return report, captured.out


def test_manual_project_is_checked_without_state_or_execution(collection, monkeypatch, capsys):
    def forbidden(*args, **kwargs):
        pytest.fail('static check tried to execute or contact a runtime dependency')

    monkeypatch.setattr(cli, '_open', forbidden)
    monkeypatch.setattr(cli, '_gateway', forbidden)
    monkeypatch.setattr(project, 'load_site', forbidden)
    monkeypatch.setattr(subprocess, 'Popen', forbidden)
    monkeypatch.setattr(shutil, 'which', forbidden)
    monkeypatch.setattr(os, 'system', forbidden)
    monkeypatch.setattr(socket, 'socket', forbidden)
    report, raw = _run(capsys)
    assert _run(capsys, '--static')[0] == report
    assert report['static_ok'] and not report['issues']
    assert [(r['id'], r['split'], r['static_ok']) for r in report['tasks']] == [
        ('example-practice', 'practice', True), ('example-exam', 'exam', True)]
    assert all(r['verifier_mode'] == 'shared' for r in report['tasks'])
    assert all(r['reference'] == {'kind': 'oracle', 'status': 'not_run', 'script': 'present'}
               for r in report['tasks'])
    assert 'canary' not in raw and 'ran-private' not in raw
    assert not Path('state').exists() and not Path('scenario').exists()
    assert not Path('ran-private-verifier').exists() and not Path('ran-private-oracle').exists()


def test_reports_multiple_tasks_and_does_not_inherit_defaults(collection, capsys):
    practice, exam = collection
    (practice / 'task.toml').write_text('bad = private-syntax-canary')
    (practice / 'instruction.md').write_bytes(b'private-instruction-canary\xff')
    (practice / 'tests/test.sh').unlink()
    (practice / 'environment/Dockerfile').unlink()
    (exam / 'task.toml').write_text('[[steps]]\nname = "phase"\n[environment]\nos = "windows"\n'
                                    '[verifier]\nenvironment_mode = "private-mode-canary"\n')
    (exam / 'tests/test.sh').unlink()
    (exam / 'environment/Dockerfile').unlink()
    (exam / 'solution/solve.sh').unlink()
    (exam.parent / 'defaults.toml').write_text(VALID)
    report, raw = _run(capsys, code=1)
    assert not report['static_ok']
    assert 'canary' not in raw and 'defaults.toml is not inherited' in raw
    assert {i['field'] for i in report['tasks'][0]['issues']} == {
        'task.toml', 'instruction.md', 'tests/test.sh', 'environment'}
    assert {i['field'] for i in report['tasks'][1]['issues']} == {
        'steps', 'environment.os', 'verifier.environment_mode', 'environment',
        'artifacts', 'tests/test.sh', 'solution/solve.sh'}


@pytest.mark.parametrize('variant', ['symlink', 'hardlink', 'fifo', 'credential', 'rootlink'])
def test_unsafe_tree_rejected_before_content_reads(collection, capsys, monkeypatch, variant):
    practice, exam = collection
    target = Path('private-target-canary').absolute()
    target.write_text('private-value-canary')
    bad = practice / 'tests' / 'private-entry-canary'
    if variant == 'symlink':
        bad.symlink_to(target)
    elif variant == 'hardlink':
        os.link(target, bad)
    elif variant == 'fifo':
        os.mkfifo(bad)
    elif variant == 'credential':
        (practice / 'tests' / '.env').write_text('private-credential-canary')
    elif variant == 'rootlink':
        moved = practice.rename(practice.with_name('private-root-canary'))
        practice.symlink_to(moved.absolute(), target_is_directory=True)
    calls = []
    original = tasks_check._validate

    def record(fd, config, row):
        calls.append(row['id'])
        original(fd, config, row)

    monkeypatch.setattr(tasks_check, '_validate', record)
    report, raw = _run(capsys, code=1)
    assert calls == [exam.name]  # no content validation on the unsafe task
    assert not report['tasks'][0]['static_ok'] and report['tasks'][1]['static_ok']
    assert 'canary' not in raw


def _named_fixture(monkeypatch, *, reference, status):
    monkeypatch.setattr(task_catalog, '__file__', Path('task_catalog.py').absolute())
    manifest = Path('tasksets/stub.toml')
    manifest.parent.mkdir()
    manifest.write_text(f'''reference = "{reference}"
status = "{status}"
[options]
artifacts = ["/work/fallback"]
[sets]
practice = ["example-practice"]
exam = ["example-exam"]
[groups]
example-practice = "group-one"
example-exam = "group-two"
''')
    cfg = Path('project.toml')
    cfg.write_text(cfg.read_text().replace('[tasks]', '[tasks]\ntaskset = "stub"')
                   .replace('["example-practice"]', '"practice"').replace('["example-exam"]', '"exam"'))
    return sha256(manifest.read_bytes()).hexdigest()


def test_catalog_artifact_fallback_and_saved_artifact_reference(collection, capsys, monkeypatch):
    digest = _named_fixture(monkeypatch, reference='saved_artifact', status='established')
    for task in collection:
        (task / 'solution/solve.sh').unlink()
        (task / 'environment/Dockerfile').unlink()
        (task / 'task.toml').write_text('[environment]\ndocker_image = "debian:stable-slim"\n')
    report, _ = _run(capsys)
    assert report['manifest_sha256'] == digest
    for row in report['tasks']:
        assert row['static_ok'] and row['environment_definitions'] == ['prebuilt_image']
        reference = row['reference']
        assert reference['kind'] == 'saved_artifact' and reference['status'] == 'not_run'
        assert 'archived submission' in reference['message'] and 'recorded score' in reference['message']


def test_proposed_catalog_requires_reviewed_manifest(collection, capsys, monkeypatch):
    digest = _named_fixture(monkeypatch, reference='oracle', status='proposed')
    report, _ = _run(capsys, code=1)
    assert report['issues'][0]['field'] == 'tasks.accepted_manifest_sha256'
    assert 'needs approval' in report['issues'][0]['message']
    cfg = Path('project.toml')
    cfg.write_text(cfg.read_text().replace('[tasks]', f'[tasks]\naccepted_manifest_sha256 = "{digest}"'))
    assert _run(capsys)[0]['manifest_sha256'] == digest


@pytest.mark.parametrize(('duplicate', 'field', 'diagnostic'), [
    (True, 'tasks', 'duplicate task ID'), (False, 'tasks.groups', 'a group spans practice and exam'),
])
def test_project_rejects_nonisolated_split_with_redacted_message(collection, capsys, monkeypatch,
                                                                   duplicate, field, diagnostic):
    cfg = Path('project.toml')
    if duplicate:
        cfg.write_text(cfg.read_text().replace('example-practice', 'private-id-canary')
                       .replace('example-exam', 'private-id-canary'))
    else:
        cfg.write_text(cfg.read_text() + '\n[tasks.groups]\nexample-practice = "private-group-canary"\n'
                       'example-exam = "private-group-canary"\n')
    monkeypatch.setattr(tasks_check, '_task', lambda *args: pytest.fail('unsafe split was inspected'))
    report, raw = _run(capsys, code=1)
    assert report['issues'][0]['field'] == field and diagnostic in report['issues'][0]['message']
    assert not report['tasks'] and 'canary' not in raw


def test_toml_artifact_shapes_are_validated_and_redacted(collection, capsys):
    practice, exam = collection
    prefix = VALID.replace('artifacts = ["/work/answer"]\n', '')
    (practice / 'task.toml').write_text('artifacts = [{source="/collect/private-source-canary", '
                                       'destination="../private-dest-canary", service="db", exclude=7}]\n' + prefix)
    (exam / 'task.toml').write_text('artifacts = ["/first", "/first/private-child-canary"]\n' + prefix)
    report, raw = _run(capsys, code=1)
    assert 'canary' not in raw
    assert len(report['tasks'][0]['issues']) == 3
    assert {i['field'] for i in report['tasks'][1]['issues']} == {'artifacts', 'artifacts[1]'}


def test_separate_verifier_can_bundle_test_script(collection, capsys):
    practice, exam = collection
    (practice / 'tests/test.sh').unlink()
    (practice / 'task.toml').write_text(VALID + '[verifier.environment]\ndocker_image = "debian:stable-slim"\n')
    (exam / 'task.toml').write_text(VALID + 'environment_mode = "separate"\n')
    report, _ = _run(capsys)
    assert all(r['verifier_mode'] == 'separate' for r in report['tasks'])
    assert report['tasks'][0]['verifier_script'] == 'bundled_unverified'
    assert report['tasks'][1]['verifier_script'] == 'present'


def test_bad_project_is_json_without_raw_input(tmp_path, monkeypatch, capsys):
    monkeypatch.chdir(tmp_path)
    Path('project.toml').write_text('private-project-canary = "private-value-canary"')
    report, raw = _run(capsys, code=1)
    assert not report['static_ok'] and not report['tasks']
    assert report['issues'][0]['field'] == 'project.toml'
    assert 'canary' not in raw


def test_legacy_scenario_check_still_bypasses_project(tmp_path, monkeypatch):
    monkeypatch.chdir(tmp_path)
    def legacy_check(ns):
        assert ns.scenario == 'manual' and ns.state == 'scratch'
        assert ns.task == 'demo' and ns.seconds == 3 and ns.sandbox == 'none'
        return 17

    monkeypatch.setattr(cli, '_check', legacy_check)
    assert cli.main(['--scenario', 'manual', '--state', 'scratch', 'check', '--task', 'demo',
                     '--seconds', '3', '--sandbox', 'none']) == 17


def test_static_preflight_does_not_open_script_or_build_inputs(collection, capsys, monkeypatch):
    names = {'instruction.md', 'task.toml'}
    real_open = os.open

    def tracked_open(path, flags, *args, **kwargs):
        if kwargs.get('dir_fd') is not None and not flags & os.O_DIRECTORY:
            assert path in names
        return real_open(path, flags, *args, **kwargs)

    monkeypatch.setattr(os, 'open', tracked_open)
    _run(capsys)


def test_unknown_tasks_mode_is_usage_error(collection, capsys):
    with pytest.raises(SystemExit) as exc:
        cli.main(['tasks', 'check', '--bogus-mode'])
    assert exc.value.code == 2
    assert not capsys.readouterr().out


def test_duplicate_instruction_across_different_ids(collection, capsys):
    practice, exam = collection
    (exam / 'instruction.md').write_bytes((practice / 'instruction.md').read_bytes())
    report, raw = _run(capsys, code=1)
    assert all(not r['static_ok'] and r['issues'][0]['field'] == 'instruction.md' for r in report['tasks'])
    assert '_instruction_digest' not in raw and 'canary' not in raw
