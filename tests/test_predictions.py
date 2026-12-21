import json
import shutil
import sys

import pytest

from harness_builder import evidence, method, report
from harness_builder.develop import DevSession
from harness_builder.runs import Runner
from harness_builder.sandbox import LocalSandbox
from test_ops import request, server


@pytest.fixture
def research(server):
    server.tools = method.load('research-v2')['tools']
    server.ledger.append('evaluation_frozen', evaluation_id='fixed')
    server.ledger.append('plan_accepted', inputs={'products': {'solver': {'runtime': 'test'}}})
    return server


def test_artifact_then_solver_revision(research, make_harness, monkeypatch):
    server = research
    (server.workspace / 'sample').mkdir()
    score = server.runner.scenario.score
    first = {'why': 'The missing piece is optional', 'min': .5}

    def instrument(task, product, out, *args, **kwargs):
        started = server.ledger.last('score_started')['data']
        assert started['prediction'] == {'expect': first}
        assert not server.ledger.last('score_finished')
        return score(task, product, out, *args, **kwargs)

    with monkeypatch.context() as patch:
        patch.setattr(type(server.runner.scenario), 'score', staticmethod(instrument))
        args = {'task': 'p1', 'product': 'sample', 'expect': first}
        result = request(server, 'score', args)['result']['record']
    assert result['prediction'] == {'expect': first, 'outcome': 'missed', 'actual': 0}
    assert result['score'] == 's0001'
    version = server.state.repo.save(make_harness('correct'))['version']
    second = {'why': 'Solver must supply it', 'min': 1, 'max': 1, 'revises': 's0001'}
    answer = request(server, 'run', {'task': 'p1', 'version': version, 'expect': second})['result']
    assert answer['record']['prediction'] == {'expect': second, 'outcome': 'met', 'actual': 1}
    assert answer['record']['score'] == 1 and answer['practice_review']['common'] == 0
    assert server.ledger.last('run_started')['data']['prediction'] == {'expect': second}
    assert json.loads((server.runner.run_dir('r0001') / 'record.json').read_text()) == answer['record']
    rows = request(server, 'predictions')['result']['rows']
    assert [r['id'] for r in rows] == ['r0001', 's0001']
    assert rows[0]['kind'] == 'run' and rows[0]['version'] == version
    assert rows[1]['kind'] == 'score' and rows[1]['product_hash'] == result['product_hash']
    assert rows[1]['prediction'] == result['prediction'] and str(server.workspace) not in str(rows)
    assert not server.ledger.verify()
    data = report.build(server.state)
    observations = data['development']['predictions']
    assert observations[0]['id'] == 'r0001' and observations[0]['revises'] == 's0001'
    assert observations[1]['outcome'] == 'missed'
    assert first['why'] not in str(observations)
    assert [server.ledger.entries()[n]['kind'] for n in observations[0]['records']] == ['run_started', 'run_finished']
    assert 's0001' in report.render(data)


def test_nomination_keeps_missed_task_until_candidate_is_retested(research, make_harness):
    server = research
    source = server.state.repo.save(make_harness('correct'))['version']
    expect = {'why': 'private rationale', 'max': 0}
    missed = request(server, 'run', dict(task='p1', version=source, expect=expect))['result']['record']
    assert missed['prediction']['outcome'] == 'missed'
    folder = server.workspace / 'harness'
    shutil.copytree(make_harness('correct'), folder)
    (folder / 'MANIFEST.md').write_text('Changed policy')
    saved = request(server, 'save')['result']
    target = saved['version']
    gap, = saved['practice_review']['misses_without_rerun']
    assert gap == dict(task='p1', id=missed['run'], version=source)
    nominated = request(server, 'deliver', dict(version=target))['result']
    assert nominated['practice_review']['misses_without_rerun'] == [gap]
    ref = server.ledger.last('delivery_designated')['seq']
    rerun = request(server, 'run', dict(task='p1', version=target))['result']
    assert not rerun['practice_review'].get('misses_without_rerun')
    page = report.build(server.state)
    at_nomination = page['development']['last_nomination']
    assert at_nomination == dict(version=target, record=ref, misses_without_rerun=[gap])
    assert 'private rationale' not in str(at_nomination)
    assert '未再完整试跑' in report.render(page)
    request(server, 'deliver', dict(version=target))
    assert report.build(server.state)['development']['last_nomination']['misses_without_rerun'] == []


def test_probe_miss_is_not_erased_by_overlapping_or_ineligible_runs(research, make_harness):
    server = research
    version = server.state.repo.save(make_harness('correct'))['version']
    base = dict(area='dev', task='p1', version=version, pool='dev', condition_id='same',
                harness_hash=server.state.repo.get(version)['hash'], failure_score=0)
    server.ledger.append('run_started', run='r1000', **base)
    (server.workspace / 'probe').mkdir()
    result = request(server, 'score', dict(task='p1', product='probe', expect=dict(why='private reason', min=1)))
    ident = result['result']['record']['score']
    finished = dict(base, score=1, invalid={'verdict': 'valid'})
    server.ledger.append('run_finished', run='r1000', **finished)
    for n, extra in enumerate([dict(shortened=True), dict(harness_hash='wrong'), dict(score=None),
                               dict(area='exam/x1'), dict(invalid={'verdict': 'invalid'}), dict(task='p2')]):
        args = dict(base, run=f'r2{n:03}', **extra)
        server.ledger.append('run_started', **args)
        server.ledger.append('run_finished', **{**finished, **args})
    review = evidence.review(server.ledger.entries(), ['p1', 'p2'], 'v0', version)
    assert review['misses_without_rerun'] == [dict(task='p1', id=ident)]
    assert 'private reason' not in str(review)
    result = request(server, 'run', dict(task='p1', version=version))['result']
    assert not result['practice_review'].get('misses_without_rerun')


def test_old_miss_survives_recent_predictions_window(edit_config, open_stub_state, make_gateway):
    edit_config(lambda c: c['developer'].update(method='research-v2'))
    state = open_stub_state()
    dev = DevSession(state, make_gateway(), LocalSandbox())
    folder = dev.prepare().workspace / 'harness'
    (folder / 'MANIFEST.md').write_text('candidate')
    meta = state.repo.save(folder)
    probe = state.root / 'sample'
    probe.mkdir()
    runner = Runner(state, 'dev', state.scenario.practice)
    for i in range(7):
        runner.score('p1', probe, expect=dict(why='untrusted diagnosis', min=1 if i < 2 else 0))
    text = dev.prepare().brief.read_text()
    snapshot = json.loads(next(line for line in text.splitlines() if line.startswith('{"baseline_gaps"')))
    assert [r['id'] for r in snapshot['recent_predictions']] == ['s0007', 's0006', 's0005', 's0004', 's0003']
    assert all(r['outcome'] == 'met' for r in snapshot['recent_predictions'])
    review = snapshot['practice_reviews'][meta['version']]
    assert review['misses_without_rerun'] == [dict(task='p1', id='s0002')]
    assert 'untrusted diagnosis' not in text and 's0001' not in str(snapshot)


@pytest.mark.parametrize('expect', [None, False, 'test', {}, {'why': 'test'}, {'min': .5},
                                   {'why': ' ', 'min': 0}, {'why': 'x', 'max': False},
                                   {'why': 'x', 'min': 2, 'max': 1}, {'why': 'x', 'min': float('inf')},
                                   {'why': 'x', 'max': 1, 'metric': '../private'},
                                   {'why': 'x', 'min': 0, 'revises': 'r0001'},
                                   {'why': 'x', 'min': 0, 'outcome': 'met'}])
def test_invalid_prediction_is_refused_before_saving_or_running(research, expect):
    (research.workspace / 'harness').mkdir()
    args = {'task': 'p1', 'expect': expect}
    assert not request(research, 'run', args)['ok']
    assert not request(research, 'score', dict(args, product='harness'))['ok']
    assert len(research.state.repo.versions()) == 1
    assert not research.ledger.entries('score_started') and not research.ledger.entries('run_started')


def test_numeric_observation_is_not_the_score(research, monkeypatch):
    score = research.runner.scenario.score
    def measure(task, product, out, *args, **kwargs):
        result = score(task, product, out, *args, **kwargs)
        (out / 'score.json').write_text(json.dumps({'score': 0, 'measured': {'signal': -2.5, 'flag': True}}))
        return result
    monkeypatch.setattr(type(research.runner.scenario), 'score', staticmethod(measure))
    for key, expected in [('signal', 'met'), ('flag', 'unknown'), ('absent', 'unknown')]:
        expect = {'why': 'Diagnostic only', 'metric': 'measured.' + key, 'max': -2.5}
        args = {'task': 'p1', 'version': 'v0', 'expect': expect, 'seconds': 1}
        record = request(research, 'run', args)['result']['record']
        assert record['prediction']['outcome'] == expected
        assert record['prediction']['actual'] == (-2.5 if expected == 'met' else None)
        assert record['shortened'] and record['score'] == 0
    page = request(research, 'predictions', {'task': 'p1', 'limit': 1})['result']
    assert page['next_offset'] == 1 and page['rows'][0]['shortened']
    assert request(research, 'predictions', {'task': 'p2'})['result']['rows'] == []


def test_no_private_evidence_or_fabricated_revision(research):
    research.ledger.append('run_finished', area='exam/x1', pool='exam', task='p1', run='r0001',
                           prediction={'expect': {'why': 'hidden'}, 'actual': 2, 'outcome': 'met'})
    assert not request(research, 'predictions', {'task': 'e1'})['ok']
    assert request(research, 'predictions')['result']['rows'] == []
    args = {'version': 'v0', 'task': 'p1', 'expect': {'why': 'x', 'max': 0, 'revises': 'r0001'}}
    assert not request(research, 'run', args)['ok']
    assert request(research, 'run', {'version': 'v0', 'task': 'p1'})['ok']
    assert not request(research, 'run', args)['ok']


@pytest.mark.parametrize('mode,reason', [('unreachable', 'invalid_run'), ('break_scorer', 'scoring_failed')])
def test_unavailable_measurement_does_not_refute_a_prediction(research, make_harness, mode, reason):
    version = research.state.repo.save(make_harness(mode))['version']
    expect = {'why': 'output passes', 'min': 1}
    result = request(research, 'run', {'task': 'p1', 'version': version, 'expect': expect})['result']
    assert result['record']['prediction'] == dict(expect=expect, outcome='unknown', actual=None, reason=reason)


def test_unfinished_and_aborted_predictions_are_not_completed(research):
    args = dict(area='dev', task='p1', score='s0077', product_hash='fixed',
                prediction={'expect': {'why': 'output passes', 'min': 1}})
    follow_up = {'why': 'retry', 'min': 1, 'revises': 's0077'}
    for kind, reason in [('score_started', 'no_result_yet'), ('score_aborted', 'aborted')]:
        research.ledger.append(kind, **args, error='/private/secret')
        row, = request(research, 'predictions')['result']['rows']
        assert row['prediction']['reason'] == reason and 'secret' not in str(row)
        assert not request(research, 'run', {'task': 'p1', 'version': 'v0', 'expect': follow_up})['ok']
    assert not research.ledger.entries('run_started')


@pytest.mark.parametrize('name', ['default', 'research-v1'])
def test_opt_in_does_not_change_old_methods(server, name):
    server.tools = method.load(name)['tools']
    args = {'task': 'p1', 'version': 'v0', 'expect': {'why': 'x', 'min': 0}}
    assert not request(server, 'run', args)['ok']
    assert not request(server, 'predictions')['ok']
    assert not server.ledger.entries('run_started')


def test_real_cli_predictions_survive_handoff(edit_config, open_stub_state, make_gateway):
    edit_config(lambda c: c['developer'].update(method='research-v2'))
    state = open_stub_state()
    script = '''
import json, subprocess
from pathlib import Path
def hb(*args):
    return json.loads(subprocess.check_output(['hb',*args], timeout=10))
Path('probe').mkdir()
expect = json.dumps({'why':'untrusted note in prediction', 'min': 1})
rid = hb('score','p1','probe','--expect',expect,'--no-wait')['id']
assert hb('wait',rid)['result']['record']['prediction']['outcome'] == 'missed'
assert hb('predictions','--task','p1')['result']['rows'][0]['id'] == 's0001'
'''
    dev = DevSession(state, make_gateway(), LocalSandbox(), command=[sys.executable, '-c', script])
    assert dev.run()['agent_result']['exit_code'] == 0
    text = dev.prepare().brief.read_text()
    assert 's0001' in text and 'missed' in text and 'untrusted note in prediction' not in text


@pytest.mark.parametrize('primary,other,matches', [
    ({'min': 1}, {'max': 0}, [1]), ({'max': 0}, {'min': 0}, [0, 1]),
    ({'min': 1}, {'min': 2}, []), ({'max': 0}, {'min': 2}, [0]),
])
def test_alternatives_share_one_observation(research, primary, other, matches):
    (research.workspace / 'sample').mkdir()
    expect = dict(primary, why='private primary', alternatives=[dict(other, why='private competing cause')])
    reply = request(research, 'score', dict(task='p1', product='sample', expect=expect))
    result = reply['result']['record']['prediction']
    assert result['matches'] == matches and result['actual'] == 0
    assert result['outcome'] == ('met' if 0 in matches else 'missed')
    started, = research.ledger.entries('score_started')
    assert started['data']['prediction'] == {'expect': expect}
    row, = request(research, 'predictions')['result']['rows']
    assert row['prediction'] == result
    page = report.build(research.state)
    public, = page['development']['predictions']
    assert public['matches'] == matches and public['alternatives'] == [other]
    assert 'private' not in str(public) and '区间' in report.render(page)


def test_unknown_is_not_all_alternatives_missed(research):
    expect = dict(why='private', metric='unknown', max=2, alternatives=[dict(why='other', min=3)])
    reply = request(research, 'run', dict(task='p1', version='v0', expect=expect))
    prediction = reply['result']['record']['prediction']
    assert prediction['outcome'] == 'unknown' and prediction['matches'] is None
    assert report.build(research.state)['development']['predictions'][0]['matches'] is None


@pytest.mark.parametrize('bad', [[], {}, [False], [dict(min=1)], [dict(why='bad', max=True)],
                                  [dict(why='bad', min=1, metric='secret')], [dict(why='x', min=0)] * 5])
def test_invalid_alternatives_refused_before_run(research, bad):
    expect = dict(why='original', max=0, alternatives=bad)
    assert not request(research, 'run', dict(task='p1', version='v0', expect=expect))['ok']
    assert not research.ledger.entries('run_started')
