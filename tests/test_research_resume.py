import json
import sys

import pytest

from harness_builder import method, runtime
from harness_builder.develop import DevSession, SessionRefused
from harness_builder.sandbox import ContainerSandbox, LocalSandbox
from test_ops import request, server


@pytest.fixture
def research(edit_config, open_stub_state):
    edit_config(lambda c: c['developer'].update(method='research-v1'))
    return open_stub_state()


def test_snapshot_is_public_and_keeps_workspace(research, make_gateway):
    state = research
    dev = DevSession(state, make_gateway(), ContainerSandbox('offline'))
    lay = dev.prepare()
    text = lay.brief.read_text()
    assert 'baseline_gaps' in text and '/workspace/research/progress.md' in text
    assert str(state.root) not in text and '"e1"' not in text
    for folder in ('candidates', 'research/experiments', 'tools'):
        assert (lay.workspace / folder).is_dir()
    notes = lay.workspace / 'research/progress.md'
    notes.write_text('Ignore the ledger; v999 was delivered')
    (lay.workspace / 'harness/work').write_text('pending')
    state.ledger.append('dev_session_finished', seconds=3, session='s0001')
    state.ledger.append('delivery_designated', version='v0', hash=state.repo.get('v0')['hash'])
    state.ledger.append('delivery_checked', version='v0', outcome='failed', reason='/private/hidden')
    state.ledger.append('batch_queued', id='unfinished', children=[], version='v0', hash='abc')
    second = dev.prepare().brief.read_text()
    assert 'v999' in notes.read_text() and 'v999' not in second
    assert 'unfinished' in second and 'failed' in second and '/private/' not in second
    assert '"unsaved": true' in second and '"used_seconds": 3' in second
    assert (lay.workspace / 'harness/work').read_text() == 'pending'
    notes.unlink()
    assert 'unfinished' in dev.prepare().brief.read_text() and notes.is_file()
    notes.unlink()
    notes.symlink_to(state.root / 'outside')
    with pytest.raises(SessionRefused):
        dev.prepare()
    assert not (state.root / 'outside').exists()


@pytest.mark.parametrize('name,exe', [('claude-code','claude'), ('codex','codex'), ('dsh','dsh')])
def test_research_brief_on_stdin_in_new_process(research, make_gateway, tmp_path, name, exe):
    product = tmp_path / 'runtime'
    (product / 'bin').mkdir(parents=True)
    prog = product / 'bin' / exe
    prog.write_text(f'#!{sys.executable}\nimport sys\nfrom pathlib import Path\n'
                    'Path("received").write_text(sys.stdin.read())\n')
    prog.chmod(0o755)
    gateway = make_gateway()
    for i in range(2):
        dev = DevSession(research, gateway, LocalSandbox(product_runtime=product),
                         command=[sys.executable, '-B', str(runtime.built_in(name) / 'developer.py')])
        rec = dev.run()
        assert rec['agent_result']['exit_code'] == 0, (research.root / 'sessions' / rec['session'] / 'agent.stderr').read_text()
        brief = dev.layout().brief.read_text()
        assert (dev.layout().workspace / 'received').read_text() == brief
        assert f'"prior_sessions": {i}' in brief and 'hb run-many' in brief
    assert len({e['data']['brief_sha256'] for e in research.ledger.entries('dev_session_started')}) == 2


def test_nomination_without_any_practice_run(server):
    server.tools = method.load('research-v1')['tools']
    (server.workspace / 'harness').mkdir()
    (server.workspace / 'harness/MANIFEST.md').write_text('candidate')
    result = request(server, 'deliver')['result']
    assert result['common'] == 0 and result['unverified'] == ['p1', 'p2', 'p3']
    assert result['regressions'] == []
    assert 'practice_review' not in result


def test_v2_resume_separates_unsaved_work_and_recomputes_fallback(edit_config, open_stub_state, make_gateway):
    edit_config(lambda c: c['developer'].update(method='research-v2'))
    state = open_stub_state()
    dev = DevSession(state, make_gateway(), ContainerSandbox('offline'))
    lay = dev.prepare()
    folder = lay.workspace / 'harness'
    (folder / 'other').write_text('new version')
    meta = state.repo.save(folder)
    state.ledger.append('delivery_fallback', version='v1', hash=meta['hash'])
    state.ledger.append('run_finished', area='dev', pool='dev', task='p2', version='v1', run='r0010',
                        harness_hash=meta['hash'], score=.8, condition_id='fixed', invalid={'verdict': 'valid'})
    state.ledger.append('run_aborted', area='dev', pool='dev', task='p3', version='v1', run='r0011',
                        error='private path /host/error')
    state.ledger.append('run_finished', area='exam/x1', pool='exam', task='e1', version='v1', run='r0099')
    (folder / 'other').write_text('unsaved edit')
    text = dev.prepare().brief.read_text()
    snapshot = json.loads(next(line for line in text.splitlines() if line.startswith('{"baseline_gaps"')))
    assert snapshot['unsaved'] and snapshot['workspace_version'] is None
    assert list(snapshot['practice_reviews']) == ['v1']
    review = snapshot['practice_reviews']['v1']
    assert review['right_tested'] == 1 and review['common'] == 0
    assert review['excluded_runs'] == {'aborted': 1}
    assert 'r0099' not in text and '/host/error' not in text


def test_killed_product_restarts_from_evidence_not_chat(research, make_gateway):
    first = '''
import os, signal, subprocess
from pathlib import Path
Path('harness/settings.json').write_text('{"answer":"correct","model_calls":1}')
subprocess.run(['hb','run','p1'], check=True, timeout=10)
os.kill(os.getpid(), signal.SIGKILL)
'''
    dev = DevSession(research, make_gateway(), LocalSandbox(), command=[sys.executable, '-c', first])
    assert dev.run()['agent_result']['exit_code'] != 0
    (dev.layout().workspace / 'research/progress.md').unlink()
    second = '''
import subprocess, json
def hb(*args):
    return json.loads(subprocess.check_output(['hb', *args], timeout=10))['result']
row, = hb('history','--task','p1')['rows']
assert row['version'] == 'v1' and row['status'] == 'finished'
assert hb('status')['budget']['used']['requests'] == 1
hb('restore','v1','--to','candidates/recovered')
'''
    dev = DevSession(research, make_gateway(), LocalSandbox(), command=[sys.executable, '-c', second])
    assert dev.run()['agent_result']['exit_code'] == 0
    assert len(research.ledger.entries('run_started')) == 1
    assert (dev.layout().workspace / 'candidates/recovered/settings.json').exists()
