import os

import pytest

from harness_builder.harbor.files.submission import snapshot


def test_select_declared_inputs(tmp_path):
    product = tmp_path / 'product'
    answer = product / 'artifacts/work/answer'
    answer.mkdir(parents=True)
    (answer / 'layout').write_bytes(b'\x00layout')
    (answer.parent / 'extra').write_text('not declared')
    (product / 'notes.txt').write_text('not an output')
    dest = tmp_path / 'snapshot'
    entries = [{'source': '/work/answer', 'destination': 'answer'}, '/other/missing']
    assert snapshot(product, dest, entries) == {'/work/answer': 'work/answer', '/other/missing': None}
    assert [str(p.relative_to(dest)) for p in dest.rglob('*') if p.is_file()] == ['work/answer/layout']
    assert (dest / 'work/answer/layout').read_bytes() == b'\x00layout'
    assert (answer / 'layout').is_file() and (answer.parent / 'extra').is_file()


def test_missing_submission_is_empty(tmp_path):
    product = tmp_path / 'product'; product.mkdir()
    dest = tmp_path / 'snapshot'
    assert snapshot(product, dest, ['/work/answer']) == {'/work/answer': None}
    assert not list(dest.iterdir())


@pytest.mark.parametrize('bad', ['symlink', 'dirlink', 'parentlink', 'hardlink', 'fifo'])
def test_unsafe_inputs_are_not_copied(tmp_path, bad):
    product = tmp_path / 'product'
    root = product / 'artifacts'; root.mkdir(parents=True)
    src = root / 'work/answer'
    target = tmp_path / 'hidden'; target.write_text('private')
    if bad == 'parentlink':
        (tmp_path / 'elsewhere').mkdir()
        (tmp_path / 'elsewhere/answer').write_text('private')
        (root / 'work').symlink_to(tmp_path / 'elsewhere')
    else:
        src.parent.mkdir()
    if bad == 'symlink':
        src.symlink_to(target)
    elif bad == 'dirlink':
        src.mkdir(); (src / 'link').symlink_to(tmp_path)
    elif bad == 'hardlink':
        os.link(target, src)
    elif bad == 'fifo':
        os.mkfifo(src)
    dest = tmp_path / 'snapshot'
    with pytest.raises((ValueError, OSError)):
        snapshot(product, dest, ['/work/answer'])
    assert all(not f.is_file() for f in dest.rglob('*'))
