import pytest

from harness_builder import evidence, view
from harness_builder.runs import Runner


def row(task, version, score, ident, **extra):
    return dict({'area': 'dev', 'run': ident, 'pool': 'baseline' if version == 'v0' else 'dev',
                 'task': task, 'version': version, 'harness_hash': version + '-hash',
                 'condition_id': 'conditions', 'failure_score': -1, 'score': score,
                 'invalid': {'verdict': 'valid'}, 'status': 'finished'}, **extra)


def test_common_coverage():
    pair = evidence.paired_means({'a': .2, 'b': .8, 'c': 1}, {'a': .8, 'b': .6})
    assert pair['common'] == 2 and pair['delta'] == pytest.approx(.2)
    assert (pair['left_mean'], pair['right_mean']) == pytest.approx((.5, .7))
    assert evidence.paired_means({'a': 0}, {'b': 1})['delta'] is None
    rows = [row('a', 'v0', 0, 'r1'), row('a', 'v0', .4, 'r2'), row('b', 'v0', .8, 'r3'),
            row('c', 'v0', 1, 'r4'), row('a', 'v1', .8, 'r5'), row('b', 'v1', .6, 'r6')]
    result = evidence.compare(rows, 'v0', 'v1')
    assert result['common'] == 2 and result['delta'] == pytest.approx(.2)
    assert result['unverified'] == ['c'] and result['regressions'] == ['b']
    cell = result['tasks']['a']['left']
    assert cell['count'] == 2 and cell['min'] == 0 and cell['max'] == .4
    assert cell['sources'] == [{'area': 'dev', 'run': 'r1'}, {'area': 'dev', 'run': 'r2'}]


@pytest.mark.parametrize('change', [{'area':'dev/trial'}, {'pool':'check'}, {'status':'aborted'},
                                    {'invalid': {'verdict': 'invalid'}}, {'condition_id': None},
                                    {'condition_id':'other'}, {'harness_hash':'v0-hash'}, {'shortened': True}])
def test_not_comparable(change):
    rows = [row('a', 'v0', 0, 'r1'), row('a', 'v1', 1, 'r2', **change)]
    assert evidence.compare(rows, 'v0', 'v1')['delta'] is None


def test_missing_valid_score_and_normal_timeout():
    rows = [row('a', 'v0', None, 'r1', run_result={'timed_out': True}), row('a', 'v1', 0, 'r2')]
    assert evidence.compare(rows, 'v0', 'v1')['delta'] == 1


def review(rows, tasks=('a',)):
    entries = [dict(kind='harness_saved', data={'version': v, 'hash': v + '-hash'})
               for v in ('v0', 'v1', 'v2')]
    entries.extend(dict(kind='run_' + r['status'], data=r) for r in rows)
    return evidence.review(entries, tasks, 'v0', 'v2')


def test_review_separates_candidate_coverage_from_other_versions_and_unseen_tasks():
    rows = [row('a', 'v0', .4, 'r1'), row('a', 'v1', 1, 'r2'),
            row('a', 'v2', None, 'r3', status='aborted', error='/host/private'),
            row('b', 'v2', .8, 'r4'), row('b', 'v0', 0, 'r5', invalid={'verdict': 'invalid'}),
            row('exam-task', 'v2', 1, 'hidden'), row('c', 'v2', 1, 'hidden', area='exam/x1'),
            row('c', 'v2', 1, 'hidden', pool='check')]
    result = review(rows, ('a', 'b', 'c'))
    assert result['practice_total'] == 3 and result['right_tested'] == ['b']
    assert result['common'] == 0 and result['delta'] is None and result['regressions'] == []
    assert result['unverified'] == ['a', 'b', 'c']
    assert result['gaps'] == {'a': 'missing_right', 'b': 'missing_left', 'c': 'missing_both'}
    assert result['other_version_runs'] == {'a': {'v1': ['r2']}}
    assert result['excluded'] == {'a': {'v2': {'aborted': ['r3']}}, 'b': {'v0': {'invalid': ['r5']}}}
    assert 'hidden' not in str(result) and 'private' not in str(result)
    summary = evidence.summary(result)
    assert summary['right_tested'] == 1 and summary['other_versions_only'] == 1
    assert summary['common'] == 0 and summary['delta'] is None


def test_review_exposes_contrary_samples_without_changing_the_mean():
    rows = [row('a', 'v0', .4, 'r1'), row('a', 'v2', .2, 'r2'), row('a', 'v2', 1, 'r3'),
            row('b', 'v0', .9, 'r4'), row('b', 'v2', .8, 'r5'),
            row('b', 'v2', 1, 'r6', shortened=True), row('b', 'v2', 1, 'r7', status='started'),
            row('c', 'v0', None, 'r8'), row('c', 'v2', 0, 'r9'), row('c', 'v2', -1, 'r10')]
    result = review(rows, ('a', 'b', 'c'))
    assert result['delta'] == pytest.approx((.2 - .1 + .5) / 3)
    assert result['regressions'] == ['b'] and result['ranges_cross'] == ['a']
    assert result['tasks']['c']['left']['missing'] == 1
    assert result['excluded']['b']['v2'] == {'shortened': ['r6'], 'started': ['r7']}
    summary = evidence.summary(result)
    assert summary['single_each'] == 1 and summary['ranges_cross'] == ['a']
    assert summary['excluded_runs'] == {'shortened': 1, 'started': 1}


def test_review_rejects_wrong_bytes_and_ambiguous_conditions():
    rows = [row('a', 'v0', 0, 'r1'), row('a', 'v2', 1, 'r2', harness_hash='wrong'),
            row('b', 'v0', 0, 'r3'), row('b', 'v2', 1, 'r4', condition_id='different'),
            row('c', 'v0', 0, 'r5'), row('c', 'v2', 1, 'r6'),
            row('c', 'v0', 1, 'r7', condition_id='second'), row('c', 'v2', 0, 'r8', condition_id='second')]
    result = review(rows, ('a', 'b', 'c'))
    assert result['common'] == 0 and result['delta'] is None
    assert result['excluded']['a']['v2'] == {'version_mismatch': ['r2']}
    assert result['gaps'] == {'a': 'missing_right', 'b': 'condition_mismatch', 'c': 'ambiguous'}


def test_runner_and_view_use_same_frozen_evidence(open_stub_state, make_harness, tmp_path):
    state = open_stub_state()
    state.ledger.append('evaluation_frozen', evaluation_id='verified')
    state.ledger.append('plan_accepted', inputs={'products': {'solver': {'runtime':'stable'}}})
    version = state.repo.save(make_harness('correct'))['version']
    left = Runner(state, 'dev', state.scenario.practice, pool='baseline').run('p1', 'v0')
    right = Runner(state, 'dev', state.scenario.practice).run('p1', version)
    assert left['condition_id'] == right['condition_id'] and left['condition_id']
    short = Runner(state, 'dev', state.scenario.practice).run('p1', version, seconds=1)
    assert short['shortened'] and short['condition_id'] != left['condition_id']
    pair = evidence.compare(evidence.history(state.ledger.entries()), 'v0', version)
    assert pair['common'] == 1 and pair['tasks']['p1']['right']['count'] == 1
    out = view.write(state.root, tmp_path / 'snapshot.html')
    assert '共同覆盖 1/3' in out.read_text()
