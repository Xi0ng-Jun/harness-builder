import json
import os
from pathlib import Path
import tomllib

import pytest

from harness_builder.harbor.files.artifacts import collect, declared

ALW_TASKS = Path(os.getenv('HB_ALW_TASKS', str(Path(__file__).resolve().parents[1] / 'external/AnalogLayoutWorld/repo/tasks')))


@pytest.mark.parametrize('entries', [
    None, [], ['relative'], ['/'], ['//work/file'], ['/work/../file'], ['/work/file/'],
    ['/logs/artifacts/x'], ['/work', '/work/file'], ['/work/file', '/work/file'], [7],
    [{'destination': 'x'}], [{'source': '/db/dump', 'service': 'db'}]])
def test_declarations_this_version_cannot_score(entries):
    with pytest.raises(ValueError):
        declared(entries)


def test_both_harbor_forms_map_to_the_container_path():
    entries = ['/work/answer.txt', {'source': '/circuit/submission', 'destination': 'submission'},
               {'source': '/one/out', 'service': 'main', 'exclude': ['*.log']}, '/two/out']
    assert declared(entries) == {'/work/answer.txt': 'work/answer.txt',
                                 '/circuit/submission': 'circuit/submission',
                                 '/one/out': 'one/out', '/two/out': 'two/out'}


@pytest.mark.skipif(not ALW_TASKS.is_dir(), reason='no AnalogLayoutWorld checkout on this machine')
def test_every_alw_task_declares_scoreable_outputs():
    tasks = sorted(ALW_TASKS.glob('*/task.toml'))
    assert len(tasks) == 40
    for path in tasks:
        with path.open('rb') as stream:
            assert declared(tomllib.load(stream)['artifacts']), path


def harbor_downloads(trial, rows):
    """What Harbor leaves in a trial: each download where its manifest says, plus the manifest."""
    downloads = trial / 'artifacts'
    downloads.mkdir(parents=True, exist_ok=True)
    (downloads / 'manifest.json').write_text(json.dumps(
        [dict(type='file', service=None, exclude=[], **row) for row in rows]))
    return downloads


def test_collect_follows_the_manifest_for_both_forms(tmp_path):
    trial = tmp_path / 'trial'
    entries = [{'source': '/circuit/submission', 'destination': 'submission'}, '/work/answer.txt',
               '/work/failed', '/work/missing']
    downloads = harbor_downloads(trial, [
        dict(source='/logs/artifacts', destination='artifacts', status='empty'),
        dict(source='/circuit/submission', destination='artifacts/submission', status='ok'),
        dict(source='/work/answer.txt', destination='artifacts/work/answer.txt', status='ok'),
        dict(source='/work/failed', destination='artifacts/work/failed', status='failed'),
        dict(source='/work/extra', destination='artifacts/work/extra', status='ok')])
    nested = downloads / 'submission/nested'
    nested.mkdir(parents=True)
    (nested / 'diagram').write_bytes(b'layout')
    (nested / 'alias').symlink_to(tmp_path)
    os.mkfifo(nested / 'pipe')
    (downloads / 'work').mkdir()
    for name, text in (('answer.txt', 'answer'), ('failed', 'stale'), ('extra', 'not declared')):
        (downloads / 'work' / name).write_text(text)
    out = tmp_path / 'out'
    out.mkdir()
    assert collect(trial, out, entries) == {
        '/circuit/submission': 'artifacts/circuit/submission', '/work/answer.txt': 'artifacts/work/answer.txt',
        '/work/failed': None, '/work/missing': None}
    files = sorted(str(p.relative_to(out)) for p in out.rglob('*') if not p.is_dir())
    assert files == ['artifacts/circuit/submission/nested/diagram', 'artifacts/work/answer.txt']
    assert (out / 'artifacts/work/answer.txt').read_text() == 'answer'


@pytest.mark.parametrize('where', ['artifacts/../../outside', '/etc/hostname', 'elsewhere/answer', 'artifacts'])
def test_manifest_cannot_point_outside_the_downloads(tmp_path, where):
    trial = tmp_path / 'trial'
    harbor_downloads(trial, [dict(source='/task/answer', destination=where, status='ok')])
    (tmp_path / 'outside').write_text('not a download')
    (trial / 'elsewhere').mkdir()
    (trial / 'elsewhere/answer').write_text('not a download')
    out = tmp_path / 'out'
    out.mkdir()
    assert collect(trial, out, ['/task/answer']) == {'/task/answer': None}
    assert not list((out / 'artifacts').iterdir())


def test_symlinked_download_directory_not_trusted(tmp_path):
    trial = tmp_path / 'trial'
    trial.mkdir()
    external = tmp_path / 'unrelated'
    external.mkdir()
    (external / 'answer').write_text('outside trial')
    (external / 'manifest.json').write_text(
        '[{"source":"/task/answer","destination":"artifacts/answer","status":"ok"}]')
    (trial / 'artifacts').symlink_to(external)
    assert collect(trial, tmp_path, ['/task/answer']) == {'/task/answer': None}
    assert not list((tmp_path / 'artifacts').iterdir())
