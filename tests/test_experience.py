import json
from pathlib import Path

import pytest

from harness_builder import cli, display, report
from harness_builder.harness_repo import HarnessError
from harness_builder.researcher import Researchers
from harness_builder.runs import Runner
from harness_builder.materials import Materials


@pytest.fixture
def source(open_stub_state):
    state = open_stub_state()
    workspace = state.root / 'workspace'
    for name in ('experience', 'researcher', 'tools', 'harness'):
        (workspace / name).mkdir(parents=True)
    (workspace / 'tools/private.txt').write_text('not selected')
    (workspace / 'experience/GUIDE.md').write_text('Inspect a trace.')
    return state


def share(state):
    return Researchers(state).operate({'action': 'share'}, state.root / 'workspace')


def host(state, capsys, *args, code=0):
    assert cli.main(['--state', str(state.root), '--json', 'experience', *args]) == code
    return json.loads(capsys.readouterr().out)


def test_review_named_snapshot_not_latest(source, capsys):
    assert host(source, capsys)['versions'] == []
    first = share(source)
    assert first == share(source) and first['version'] == 'e0'
    draft = source.root / 'workspace/experience'
    (draft / 'GUIDE.md').write_text('Changed')
    (draft / 'probe').write_text('exit 1')
    (draft / 'probe').chmod(0o755)
    assert share(source)['version'] == 'e1'
    assert not source.ledger.entries('researcher_selected')
    assert not source.ledger.entries('researcher_saved')
    assert not source.ledger.entries('delivery_designated')
    assert len(source.repo.versions()) == 1
    head = source.ledger.entries()[-1]
    assert [v['version'] for v in host(source, capsys)['versions']] == ['e0', 'e1']
    detail = host(source, capsys, 'e0')
    assert detail['hash'] == first['hash']
    assert [row['path'] for row in detail['files']] == ['GUIDE.md']
    assert (Path(detail['directory']) / 'GUIDE.md').read_text() == 'Inspect a trace.'
    assert host(source, capsys, 'e1')['files'][1]['executable'] is True
    assert source.ledger.entries()[-1] == head
    data = report.build(source)
    assert data['development']['experience']['count'] == 2
    assert '2 snapshot(s) for review' in display.status_text(data, in_use=None, versions=1, state_root=source.root)
    host(source, capsys, 'r0', code=1)
    host(source, capsys, 'e2', code=1)


@pytest.mark.parametrize('bad', ['empty', 'symlink', 'hardlink', 'root-link', 'cache', 'env', 'git'])
def test_share_only_selected_regular_files(source, bad):
    draft = source.root / 'workspace/experience'
    (draft / 'GUIDE.md').unlink()
    private = draft.parent / 'tools/private.txt'
    if bad == 'symlink':
        (draft / 'link').symlink_to(private)
    elif bad == 'hardlink':
        (draft / 'link').hardlink_to(private)
    elif bad == 'root-link':
        draft.rmdir()
        draft.symlink_to(private.parent)
    elif bad != 'empty':
        (draft / {'cache': '__pycache__', 'git': '.git', 'env': '.env'}[bad]).write_text('excluded')
    with pytest.raises(HarnessError):
        share(source)
    assert not source.ledger.entries('experience_saved')


def test_review_detects_modified_content_and_metadata(source, capsys):
    share(source)
    folder = Path(host(source, capsys, 'e0')['directory'])
    guide = folder / 'GUIDE.md'
    guide.chmod(0o644)
    guide.write_text('Modified')
    host(source, capsys, 'e0', code=1)
    guide.write_text('Inspect a trace.')
    meta = folder.with_suffix('.json')
    meta.write_text(json.dumps(dict(json.loads(meta.read_text()), note='not on ledger')))
    host(source, capsys, 'e0', code=1)


def test_scoped_note_is_standalone_and_sources_stay_private(source, capsys):
    workspace = source.root / 'workspace'
    runner = Runner(source, 'dev', source.scenario.practice)
    runner.score('p1', workspace / 'tools', expect=dict(why='private prediction', min=1))
    args = dict(action='share', note='A failed assumption.', scope='Only with this interface.',
                recheck='If inputs change.', sources=['s0001'])
    repo = Researchers(source)
    snap = repo.operate(args, workspace)
    assert repo.operate(args, workspace) == snap
    assert (workspace / 'experience/GUIDE.md').read_text() == 'Inspect a trace.'
    detail = host(source, capsys, 'e0')
    assert [f['path'] for f in detail['files']] == ['GUIDE.md']
    text = (Path(detail['directory']) / 'GUIDE.md').read_text()
    assert all(args[k] in text for k in ('note', 'scope', 'recheck'))
    assert not any(k in text for k in ('private', 'Inspect a trace', 's0001', 'p1'))
    citation, = detail['citations']
    ref, = citation['sources']
    assert ref['id'] == 's0001' and ref['task'] == 'p1' and ref['outcome'] == 'missed'
    assert ref['record'] == source.ledger.last('score_finished')['seq']
    assert 'private prediction' not in str(detail)
    runner.run('p2', 'v0')
    assert repo.operate(dict(args, sources=['r0001']), workspace) == snap
    assert len(host(source, capsys, 'e0')['citations']) == 2
    assert not source.ledger.last('delivery_designated')


@pytest.mark.parametrize('extra', [dict(note='x'), dict(scope='x'), dict(sources=['r1001']),
                                   dict(sources=['r1002']), dict(sources=['e1']), dict(sources='s0001'),
                                   dict(sources=[]), dict(sources=[{}]), dict(made_up=True)])
def test_bad_provenance_does_not_publish_draft(source, extra):
    source.ledger.append('run_finished', area='exam/x1', pool='exam', task='p1', run='r1001')
    source.ledger.append('run_started', area='dev', pool='dev', task='p1', run='r1002')
    with pytest.raises(HarnessError):
        Researchers(source).operate(dict(action='share', **extra), source.root / 'workspace')
    assert not source.ledger.entries('experience_saved')


def test_reconsideration_keeps_both_decisions_and_only_public_references(source):
    ws = source.root / 'workspace'
    repo = Researchers(source)
    material = Materials(source.root / 'materials', source.ledger).add(ws / 'experience')
    args = dict(action='review', material=material['material'], decision='use', why='private rationale')
    for extra in (dict(material='other'), dict(decision='approved'), dict(why=' '), dict(sources=['s0001'])):
        with pytest.raises(HarnessError):
            repo.operate({**args, **extra}, ws)
    assert not source.ledger.last('experience_reviewed')
    repo.operate(args, ws)
    Runner(source, 'dev', source.scenario.practice).score('p1', ws / 'tools')
    repo.operate(dict(args, sources=['s0001'], decision='set-aside'), ws)
    latest = repo.operate(dict(action='list'), ws)['reviews'][0]
    assert latest['decision'] == 'set-aside' and latest['why'] == args['why']
    data = report.build(source)
    reviews = data['development']['experience_reviews']
    assert [r['decision'] for r in reviews] == ['use', 'set-aside']
    assert all(r['hash'] == material['hash'] for r in reviews)
    assert reviews[1]['sources'][0]['id'] == 's0001'
    assert args['why'] not in str(data) and 'set-aside' in report.render(data)
    assert not source.ledger.entries('experience_saved')
