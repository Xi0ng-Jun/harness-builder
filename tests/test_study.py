from contextlib import nullcontext
import json
from hashlib import sha256
import shutil
import sys

import pytest

from harness_builder import baseline_import, cli, exam, go, scenario, study
from harness_builder.ledger import Ledger
from harness_builder.state import open_state, read_state
from harness_builder.researcher import Researchers
from project_support import approved, native_samples


@pytest.fixture
def group(stub_dir, edit_config, tmp_path, capsys, monkeypatch, make_harness, designate):
    monkeypatch.setenv('STUB_UPSTREAM_KEY', 'test-only')
    for tid in ('e4', 'e5'):
        shutil.copytree(stub_dir / 'tasks/e1', stub_dir / 'tasks' / tid)
        edit_config(lambda c: c['tasks'].append({'id': tid, 'files': 'tasks/' + tid}))
        edit_config(lambda c: c['split']['exam'].append(tid))
    edit_config(lambda c: c['limits'].update(parallel_runs=1))
    native_samples(stub_dir)
    root = tmp_path / 'study'
    base = ['--scenario', str(stub_dir), '--state', str(root), '--json']
    assert cli.main([*base, 'plan', '--test']) == 0
    capsys.readouterr()
    seen = []
    winners = []
    def develop(state, gateway, *, target, **kwargs):
        assert target == 'deliver'
        from harness_builder.sandbox import LocalSandbox
        from harness_builder.gateway import Gateway
        dev = go.DevSession(state, Gateway(upstream_url='http://localhost', upstream_key='unused'),
                            LocalSandbox())
        assert ('hb run-many' in dev.prepare().brief.read_text()) == (state.scenario.developer['method'] != 'default')
        seen.append(state.scenario.developer['method'])
        if len(seen) in winners:
            folder = make_harness('correct', n=len(seen))
            (folder / 'MANIFEST.md').write_text('trial')
            meta = designate(state, folder)
            state.ledger.append('delivery_checked', outcome='passed', version=meta['version'],
                                manifest_sha256=sha256(b'trial').hexdigest(),
                                hash=meta['hash'], designation=state.ledger.last('delivery_designated')['seq'])
            return 0, {'reached': True}
        return 1, {'reached': False, 'reason': 'development budget is used up'}
    monkeypatch.setattr(go, 'run', develop)
    monkeypatch.setattr(cli, '_gateway', lambda _: nullcontext())
    def invoke(*args, code=0):
        assert cli.main([*base, 'study', *args]) == code
        return json.loads(capsys.readouterr().out)
    return root, invoke, seen, winners


@pytest.mark.parametrize('count,expected', [(2,30), (1,20), (0,0)])
def test_common_exam_and_denominator(group, count, expected):
    root, invoke, seen, winners = group
    winners.extend(range(1, count + 1))
    plan = invoke('plan')
    assert not root.exists()
    invoke('run', '--accept-plan', 'wrong', code=1)
    assert not seen
    invoke('run', '--accept-plan', plan['plan_id'])
    assert seen == ['default','research-v1']
    child = read_state(root / 'rounds/r001', scenario.load(root / 'frozen/scenario'))
    with pytest.raises(exam.ExamRefused):
        exam.run(child, None)
    sealed = invoke('seal')
    assert sealed['runs'] == expected and sealed['max_runs'] == expected * 2
    invoke('exam', '--accept-plan', plan['plan_id'], code=1)
    if count:
        invoke('exam', '--accept-plan', sealed['plan_id'])
        invoke('exam', '--accept-plan', sealed['plan_id'], code=1)
    result = invoke('results')
    assert result['started'] == 2 and result['delivered'] == count
    assert result['default_method'] == 'default'
    assert len([r for r in result['rounds'] if r['delta'] is not None]) == count
    ledger = Ledger(root / 'ledger')
    assert len(ledger.entries('exam_started')) == int(count > 0)
    assert len(ledger.entries('exam_run')) == expected
    invoke('run', '--accept-plan', plan['plan_id'], code=1)
    assert len(seen) == 2


def test_changed_child_blocks_exam(group):
    root, invoke, _, winners = group
    winners.append(1)
    invoke('run', '--accept-plan', invoke('plan')['plan_id'])
    sealed = invoke('seal')
    file = root / 'rounds/r001/harness/versions/v1/settings.json'
    file.chmod(0o644)
    file.write_text('{}')
    invoke('exam','--accept-plan',sealed['plan_id'],code=1)
    assert not Ledger(root / 'ledger').entries('exam_started')


def test_changed_scoring_blocks_exam(group, stub_dir):
    root, invoke, _, winners = group
    winners.append(1)
    invoke('run', '--accept-plan', invoke('plan')['plan_id'])
    sealed = invoke('seal')
    (stub_dir / 'score.py').write_text('raise SystemExit(1)')
    invoke('exam', '--accept-plan', sealed['plan_id'], code=1)
    assert not Ledger(root / 'ledger').entries('exam_started')


def test_resume_only_missing_slots(group, monkeypatch):
    root, invoke, _, winners = group
    winners.append(2)
    invoke('run', '--accept-plan', invoke('plan')['plan_id'])
    sealed = invoke('seal')
    run = exam.Runner.run
    def interrupt(self, *args, **kwargs):
        if len(self.ledger.entries('exam_run')) == 2:
            raise KeyboardInterrupt
        return run(self, *args, **kwargs)
    monkeypatch.setattr(exam.Runner, 'run', interrupt)
    invoke('exam', '--accept-plan', sealed['plan_id'], code=1)
    monkeypatch.setattr(exam.Runner, 'run', run)
    invoke('exam', '--accept-plan', sealed['plan_id'])
    ledger = Ledger(root / 'ledger')
    assert len(ledger.entries('exam_started')) == 1
    assert len(ledger.entries('exam_run')) == 20


@pytest.fixture
def experience(tmp_path):
    folder = tmp_path / 'reviewed'
    folder.mkdir()
    (folder / 'GUIDE.md').write_text('Compare two traces.')
    return folder


def test_transfer_isolates_experience_and_counts_missing_pairs(group, experience):
    root, invoke, seen, winners = group
    args = ['--experience', str(experience), '--pairs', '2']
    plan = invoke('plan', *args)
    assert not root.exists()
    assert [r['arm'] for r in plan['rounds']] == ['fresh', 'inherited', 'inherited', 'fresh']
    assert len({r['method_id'] for r in plan['rounds']}) == 1
    winners.extend([1, 2, 3])
    invoke('run', *args, '--accept-plan', plan['plan_id'])
    assert seen == ['research-v2'] * 4
    assert not list((root / 'frozen').rglob('GUIDE.md'))
    for row in plan['rounds']:
        child = root / 'rounds' / row['name']
        inputs = Ledger(child / 'ledger').last('plan_accepted')['data']['inputs']
        inherited = row['arm'] == 'inherited'
        assert inputs['material_files'] == ([plan['experience']] if inherited else [])
        files = list((child / 'materials').rglob('GUIDE.md'))
        assert len(files) == int(inherited)
        brief = (child / 'sandbox/BRIEF.md').read_text()
        assert ('0001-experience' in brief) == inherited
        assert 'Compare two traces.' not in brief and str(experience) not in brief
        if files:
            assert files[0].read_text() == 'Compare two traces.'
            assert not (files[0].stat().st_mode & 0o222)
        assert not list((child / 'workspace').rglob('GUIDE.md'))
    (experience / 'GUIDE.md').unlink()
    sealed = invoke('seal')
    assert invoke('results')['transfer']['complete_pairs'] == 0
    result = invoke('exam', '--accept-plan', sealed['plan_id'])
    assert result['arms']['fresh']['delivery_rate'] == 0.5
    assert result['arms']['inherited']['delivery_rate'] == 1
    transfer = result['transfer']
    assert transfer['complete_pairs'] == 1 and transfer['total_pairs'] == 2
    assert transfer['mean_delta'] == 0
    assert [p['delta'] for p in transfer['pairs']] == [0, None]
    assert transfer['pairs'][1]['reason'] == 'undelivered'
    assert set(transfer['pairs'][0]['practice_baseline_gaps']['fresh']) == {'p1', 'p2', 'p3'}


@pytest.mark.parametrize('shared', [False, True])
def test_tool_comparison_isolates_developer_and_resumes(stub_dir, edit_config, tmp_path, stub_model,
                                                       monkeypatch, capsys, shared):
    monkeypatch.setenv('STUB_UPSTREAM_KEY', stub_model.key)
    monkeypatch.setenv('STUB_UPSTREAM_URL', stub_model.url)
    monkeypatch.setenv('HB_DISABLED_TOOL', 'parent-value-must-not-leak')
    (stub_dir / 'harness/settings.json').write_text(json.dumps(dict(answer='wrong', model_calls=1)))
    native_samples(stub_dir)
    adapter = stub_dir / 'adapter'
    adapter.mkdir()
    (adapter / 'product.json').write_text(json.dumps(dict(name='stub', study_tools=['replay', 'other'])))
    (adapter / 'dev.py').write_text('''
import json, os, subprocess
from pathlib import Path
assert Path(os.environ['HB_RESEARCHER']).name == 'r0'
assert not list(Path(os.environ['HB_MATERIALS']).iterdir())
disabled = os.getenv('HB_DISABLED_TOOL')
assert disabled in (None, 'replay')
Path('harness/settings.json').write_text(json.dumps({'answer': 'wrong' if disabled else 'correct', 'model_calls': 1}))
Path('harness/MANIFEST.md').write_text('Test fixture')
subprocess.run(['hb', 'deliver'], check=True, timeout=10)
''')
    edit_config(lambda c: c['developer'].update(command=['sh', '-c', 'exec "$HB_PYTHON" -B "$HB_BIN/developer/dev.py"'],
                                                adapter='adapter', method='research-v2', delivery_check='static'))
    edit_config(lambda c: c['exam'].update(repeats=1))
    if shared:
        source = tmp_path / 'baseline'
        cmd = ['go', '--until', 'baseline', '--sandbox', 'local']
        assert cli.main(['--scenario', str(stub_dir), '--state', str(source),
                         *approved(stub_dir, cmd, source)]) == 0
        ledger = Ledger(source / 'ledger')
        runs = {e['data']['task']: e['data']['run'] for e in ledger.entries('baseline_run')}
        archive = stub_dir / 'private/baseline'
        archive.mkdir()
        for rid in runs.values():
            for name in ('record.json', 'out/answer.json', 'score/score.json'):
                dest = archive / rid / name
                dest.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(source / 'dev/runs' / rid / name, dest)
        manifest = dict(runs=runs, contract=baseline_import.contract(scenario.load(stub_dir)),
                        source=ledger.verified_entries()[-1]['hash'])
        (archive / 'manifest.json').write_text(json.dumps(manifest))
        digest = baseline_import.archive_hash(archive)
        rules = stub_dir / 'evaluation.toml'
        rules.write_text(f'baseline_sha256 = "{digest}"\n' + rules.read_text())
        receipt = baseline_import.inspect(scenario.load(stub_dir), digest)
    root = tmp_path / 'comparison'
    base = ['--scenario', str(stub_dir), '--state', str(root), '--json']
    assert cli.main([*base, 'plan', '--test', '--sandbox', 'local']) == 0
    capsys.readouterr()

    def invoke(action, *args, code=0):
        assert cli.main([*base, 'study', action, '--sandbox', 'local', *args]) == code
        return json.loads(capsys.readouterr().out)

    args = ['--compare-tool', 'replay', '--pairs', '2']
    invoke('plan', '--compare-tool', 'missing', code=1)
    assert cli.main([*base, 'study', 'plan', *args]) == 0
    assert json.loads(capsys.readouterr().out)['inputs']['scope']['sandbox'] == 'local'
    plan = invoke('plan', *args)
    assert [r['arm'] for r in plan['rounds']] == ['without', 'with', 'with', 'without']
    assert plan['compare_tool'] == 'replay' and len({r['method_id'] for r in plan['rounds']}) == 1
    approval = ['--accept-plan', plan['plan_id']]
    invoke('run', '--compare-tool', 'other', '--pairs', '2', *approval, code=1)
    assert not root.exists()
    original = go.run
    def interrupt(child, *a, **kw):
        if child.root.name == 'r002':
            raise KeyboardInterrupt
        return original(child, *a, **kw)
    with monkeypatch.context() as patch:
        patch.setattr(go, 'run', interrupt)
        invoke('run', *args, *approval, code=1)
    assert invoke('status')['finished'] == 1
    invoke('run', '--pairs', '2', *approval)
    for spec in plan['rounds']:
        child = root / 'rounds' / spec['name']
        launch, = Ledger(child / 'ledger').entries('dev_session_started')
        assert launch['data']['disabled_tool'] == ('replay' if spec['arm'] == 'without' else None)
        assert launch['data']['researcher'] == 'r0'
        if shared:
            ledger = Ledger(child / 'ledger')
            assert ledger.last('baseline_imported')['data'] == receipt
            assert not any(e['data']['pool'] == 'baseline' for e in ledger.entries('run_started'))
    if shared:
        assert plan['budget_per_round']['baseline'] == dict(runs=0, max_runs=0, reused=3)
        path = child / 'dev/runs' / receipt['runs']['p1'] / 'out/answer.json'
        original = path.read_bytes()
        path.chmod(0o600)
        path.write_text('{}')
        assert 'Imported run changed' in str(invoke('seal', code=1))
        path.write_bytes(original)
        path.chmod(0o400)
    sealed = invoke('seal')
    assert sealed['runs'] == 15, [r['reason'] for r in sealed['rounds']]
    report = invoke('exam', '--accept-plan', sealed['plan_id'])
    assert 'transfer' not in report and 'experience' not in report and 'researcher' not in report
    effect = report['tool_effect']
    assert effect['contrast'] == 'with - without' and effect['tool'] == 'replay'
    assert effect['mean_delta'] == 1 and effect['complete_pairs'] == 2
    assert [r['with'] for r in effect['pairs']] == ['r002', 'r003']
    assert invoke('status')['tool_effect'] == invoke('results')['tool_effect'] == effect


def test_tool_pairs_do_not_impute_missing_observations():
    rows = [dict(name=str(i), arm=arm, pair=1+i//2, delivery=True, tool='replay',
                 score=dict(aggregate=.5, without_valid_run=[]))
            for i, arm in enumerate(('without', 'with', 'with', 'without', 'without', 'with'))]
    rows[1]['score']['aggregate'] = 0
    rows[2]['delivery'] = None
    rows[4]['score']['without_valid_run'] = [{'task': 'e1', 'repeat': 1}]
    result = study._paired(rows, dict(status='finished', changed_since_start=False))['tool_effect']
    assert [p['reason'] for p in result['pairs']] == [None, 'undelivered', 'incomplete_scores']
    assert result['mean_delta'] == -.5 and result['complete_pairs'] == 1


def test_transfer_approval_and_tamper_checks(group, experience):
    root, invoke, seen, _ = group
    args = ['--experience', str(experience)]
    old = invoke('plan', *args)
    (experience / 'GUIDE.md').write_text('Changed')
    invoke('run', *args, '--accept-plan', old['plan_id'], code=1)
    assert not root.exists() and not seen
    plan = invoke('plan', *args)
    invoke('run', *args, '--accept-plan', plan['plan_id'])
    copy = next((root / 'rounds/r002/materials').rglob('GUIDE.md'))
    copy.chmod(0o644)
    copy.write_text('Edited after development')
    invoke('seal', code=1)
    assert not Ledger(root / 'ledger').last('study_sealed')


def test_transfer_rejects_unreviewable_inputs(group, experience, stub_dir):
    root, invoke, _, _ = group
    for path in (stub_dir / 'private', root.parent, experience / 'GUIDE.md'):
        invoke('plan', '--experience', str(path), code=1)
    (experience / 'link').symlink_to(stub_dir / 'private')
    invoke('plan', '--experience', str(experience), code=1)
    (experience / 'link').unlink()
    (experience / 'GUIDE.md').unlink()
    invoke('plan', '--experience', str(experience), code=1)
    assert not root.exists()


@pytest.mark.parametrize('stop', ['snapshot', 'round'])
def test_transfer_resumes_from_registered_snapshot(group, experience, monkeypatch, stop):
    root, invoke, seen, _ = group
    args = ['--experience', str(experience)]
    plan = invoke('plan', *args)
    approval = ['--accept-plan', plan['plan_id']]
    with monkeypatch.context() as patch:
        if stop == 'snapshot':
            freeze = study._freeze_experience
            def interrupt(*args):
                freeze(*args)
                raise KeyboardInterrupt
            patch.setattr(study, '_freeze_experience', interrupt)
        else:
            append = Ledger.append
            def interrupt(self, kind, **data):
                if kind == 'study_round' and data['name'] == 'r002':
                    raise KeyboardInterrupt
                return append(self, kind, **data)
            patch.setattr(Ledger, 'append', interrupt)
        invoke('run', *args, *approval, code=1)
    assert len(seen) == int(stop == 'round')
    (experience / 'GUIDE.md').unlink()
    invoke('run', '--accept-plan', 'wrong', code=1)
    invoke('run', '--pairs', '2', *approval, code=1)
    invoke('run', *approval)
    assert seen == ['research-v2'] * 2
    assert len(Ledger(root / 'ledger').entries('study_registered')) == 1
    assert (root / 'rounds/r002/materials/0001-experience/GUIDE.md').read_text() == 'Compare two traces.'
    invoke('seal')


def test_transfer_resume_refuses_changed_snapshot(group, experience):
    root, invoke, seen, _ = group
    args = ['--experience', str(experience)]
    plan = invoke('plan', *args)
    invoke('run', *args, '--accept-plan', plan['plan_id'])
    guide = root / 'experience/GUIDE.md'
    guide.chmod(0o644)
    guide.write_text('Edited')
    invoke('run', '--accept-plan', plan['plan_id'], code=1)
    invoke('seal', code=1)
    assert len(seen) == 2


@pytest.fixture
def revision(group, stub_dir, tmp_path):
    state = open_state(tmp_path / 'previous', scenario.load(stub_dir))
    repo = Researchers(state)
    draft = tmp_path / 'draft'
    draft.mkdir()
    repo.save(draft)
    (draft / 'GUIDE.md').write_text('Intermediate revision.')
    repo.save(draft)
    (draft / 'GUIDE.md').write_text('A reviewed research change.')
    return repo.path(repo.save(draft)['version'])


def test_researcher_study_activates_only_in_treatment(group, revision):
    root, invoke, seen, winners = group
    args = ['--researcher', str(revision)]
    plan = invoke('plan', *args)
    assert plan['researcher']['version'] == 'r2' and 'experience' not in plan
    assert not root.exists()
    winners.extend([1, 2])
    invoke('run', *args, '--accept-plan', plan['plan_id'])
    assert seen == ['research-v2'] * 2
    for name in ('r001', 'r002'):
        child = root / 'rounds' / name
        ledger = Ledger(child / 'ledger')
        text = (child / 'sandbox/BRIEF.md').read_text()
        assert ('A reviewed research change.' in text) == (name == 'r002')
        assert not ledger.entries('material_added')
        if name == 'r002':
            picked = ledger.last('researcher_selected')['data']
            assert picked['version'] == 'r1' and picked['hash'] == plan['researcher']['hash']
        else:
            assert not ledger.entries('researcher_selected')
            assert not (child / 'researcher/versions/r1').exists()
    invoke('run', '--accept-plan', plan['plan_id'])
    assert len(seen) == 2
    seal = invoke('seal')
    result = invoke('exam', '--accept-plan', seal['plan_id'])
    assert result['researcher'] == plan['researcher'] and 'experience' not in result
    assert result['transfer']['complete_pairs'] == 1
    assert result['rounds'][1]['researcher_sessions'] == []  # no actual launch in this stub


def test_researcher_study_rejects_changed_version_and_wrong_source(group, revision, experience):
    root, invoke, seen, _ = group
    invoke('plan', '--researcher', str(experience), code=1)
    invoke('plan', '--researcher', str(revision.parent / 'r0'), code=1)
    args = ['--researcher', str(revision)]
    plan = invoke('plan', *args)
    guide = revision / 'GUIDE.md'
    guide.chmod(0o600)
    guide.write_text('tampered')
    invoke('run', *args, '--accept-plan', plan['plan_id'], code=1)
    assert not root.exists() and not seen


def test_researcher_study_validates_imported_copy_before_exam(group, revision):
    root, invoke, _, _ = group
    args = ['--researcher', str(revision)]
    invoke('run', *args, '--accept-plan', invoke('plan', *args)['plan_id'])
    guide = root / 'rounds/r002/researcher/versions/r1/GUIDE.md'
    guide.chmod(0o600)
    guide.write_text('changed after development')
    invoke('seal', code=1)
    assert not Ledger(root / 'ledger').last('study_sealed')


def test_study_status_during_development_and_after_exam(group, revision, monkeypatch, capsys):
    root, invoke, _, winners = group
    winners.extend([1, 2])
    args = ['--researcher', str(revision)]
    plan = invoke('plan', *args)
    original = go.run
    snapshots = []
    def observe(state, gateway, **kw):
        before = state.ledger.entries()
        snapshots.append(study.status(root))
        assert state.ledger.entries() == before
        return original(state, gateway, **kw)
    monkeypatch.setattr(go, 'run', observe)
    invoke('run', *args, '--accept-plan', plan['plan_id'])
    first, second = snapshots
    assert first['busy'] and first['finished'] == 0 and first['total'] == 2
    assert first['rounds'][1]['phase'] == 'pending'
    assert second['busy'] and second['finished'] == 1 and second['rounds'][0]['delivery'] == 'v1'
    assert second['rounds'][1]['selected'] == 'r1' and not second['rounds'][1]['launched']
    assert 'A reviewed research change.' not in str(second)
    ready = invoke('status')
    assert not ready['busy'] and ready['next_action'] == 'seal' and ready['delivered'] == 2
    seal = invoke('seal')
    waiting = invoke('status')
    assert waiting['next_action'] == 'confirm_common_exam' and waiting['exam']['total'] == 30
    assert waiting['exam']['finished'] == 0 and 'transfer' not in waiting
    result = invoke('exam', '--accept-plan', seal['plan_id'])
    after = invoke('status')
    assert after['exam']['finished'] == 30 and after['transfer'] == result['transfer']
    assert after['rounds'][0]['score'] == 1 and after['rounds'][1]['launched'] == []
    assert after['next_action'] == 'results'
    ledger = Ledger(root / 'ledger')
    before = ledger.entries()
    assert cli.main(['--state', str(root), 'study', 'status']) == 0
    text = capsys.readouterr().out
    assert '2/2' in text and '30/30' in text and '1/1' in text and 'inherited' in text
    assert ledger.entries() == before
    (root / 'study.lock').chmod(0o444)
    assert study.status(root)['rounds'] == after['rounds']


def test_study_status_no_creation_or_partial_results(group):
    root, invoke, _, _ = group
    invoke('status', code=1)
    assert not root.exists()
    invoke('run', '--accept-plan', invoke('plan')['plan_id'])
    invoke('seal')
    status = invoke('status')
    assert status['finished'] == 2 and status['delivered'] == 0 and status['next_action'] == 'results'
    assert status['exam']['total'] == 0 and not status.get('transfer')
    assert all(row['score'] is None for row in status['rounds'])
    path = root / 'ledger/ledger.jsonl'
    path.write_text(path.read_text().replace('study_sealed', 'study_closed'))
    invoke('status', code=1)


def test_study_status_pending_retry_and_missing_baseline(group, experience, capsys):
    root, invoke, _, winners = group
    winners.extend([1, 2])
    args = ['--experience', str(experience)]
    invoke('run', *args, '--accept-plan', invoke('plan', *args)['plan_id'])
    sealed = invoke('seal')
    start = sealed['start']
    ledger = Ledger(root / 'ledger')
    ledger.append('study_exam_approved', plan_id=sealed['plan_id'], start=start)
    ledger.append('exam_started', **start)
    slot = dict(exam=start['exam'], repeat=1, task='e1', object='baseline', outcome='invalid')
    ledger.append('exam_run', **slot, attempt=1)
    interrupted = invoke('status')
    assert interrupted['next_action'] == 'exam'
    assert interrupted['exam'] == dict(finished=0, total=30, attempts=1)
    ledger.append('exam_run', **slot, attempt=2)
    retried = invoke('status')
    assert retried['exam'] == dict(finished=1, total=30, attempts=2)
    assert all(r['score'] is None for r in retried['rounds'])
    closed = exam.results(start, [slot, slot])
    ledger.append('exam_closed', exam=start['exam'], results=closed, changed_since_start=False)
    final = invoke('status')
    assert final['next_action'] == 'results' and len(final['exam']['baseline_missing']) == 10
    assert final['transfer']['pairs'][0]['reason'] == 'exam_incomplete'
    assert cli.main(['--state', str(root), 'study', 'status']) == 0
    assert 'Baseline missing 10' in capsys.readouterr().out


def test_status_flags_only_confirmed_zero_developer_requests(group, monkeypatch, capsys):
    root, invoke, _, _ = group
    original = go.run

    def record(state, gateway, **kw):
        outcome = original(state, gateway, **kw)
        state.ledger.append('run_finished', area='dev', pool='dev', usage={'requests': 1})
        for sid, usage in [('s1', {'requests': 0}), ('s2', {'requests': 0, 'in_flight_at_close': 1}),
                           ('s3', None), ('s4', {'requests': 1})]:
            state.ledger.append('dev_session_finished', session=sid, seconds=1, usage=usage)
        return outcome

    monkeypatch.setattr(go, 'run', record)
    invoke('run', '--accept-plan', invoke('plan')['plan_id'])
    assert all(r['no_request_sessions'] == ['s1'] for r in invoke('status')['rounds'])
    assert cli.main(['--state', str(root), 'study', 'status']) == 0
    assert 'rounds/r001/sessions/s1/agent.stderr' in capsys.readouterr().out


def test_study_status_new_session_after_nomination(tmp_path):
    spec = dict(name='r001', method='default')
    registration = dict(plan_id='test')
    ledger = Ledger(tmp_path / 'rounds/r001/ledger')
    ledger.append('study_round', **spec, registration='test')
    ledger.append('dev_session_started', session='s1')
    ledger.append('delivery_designated', version='v1')
    assert study._round_status(tmp_path, registration, spec, None)['phase'] == 'nominated'
    ledger.append('dev_session_started', session='s2')
    assert study._round_status(tmp_path, registration, spec, None)['phase'] == 'development'


def test_study_status_compares_only_recorded_baseline_scores(group, experience, monkeypatch):
    root, invoke, _, _ = group
    original = go.run
    def record(state, gateway, **kw):
        outcome = original(state, gateway, **kw)
        second = state.root.name == 'r002'
        ledger = state.ledger
        for task, score in [('p1', int(second)), ('p2', None), ('p3', 0)]:
            ledger.append('run_finished', area='dev', pool='baseline', task=task, run=task,
                          invalid={'verdict': 'valid'}, score=score, usage={'requests': 7})
            ledger.append('baseline_run', area='dev', task=task, run=task, repeat=1, invalid='valid')
        ledger.append('dev_session_started', session='s1', researcher='r0')
        ledger.append('run_finished', area='dev', pool='dev', task='p1', run='trial',
                      invalid={'verdict': 'valid'}, score=1, usage={'requests': 2})
        ledger.append('dev_session_finished', session='s1', seconds=3, usage={'requests': 4, 'in_flight_at_close': 1},
                      agent_result={'seconds': 2.5, 'timed_out': True, 'exit_code': 143})
        return outcome
    monkeypatch.setattr(go, 'run', record)
    args = ['--experience', str(experience)]
    invoke('run', *args, '--accept-plan', invoke('plan', *args)['plan_id'])
    data = invoke('status')
    assert data['baseline_comparison'] == [dict(pair=1, different=['p1'], unavailable=['p2'])]
    assert all(r['requests'] == 6 and r['seconds'] == 3 for r in data['rounds'])
    assert all(r['launched'] == ['r0'] for r in data['rounds'])
    assert all(r['timeouts'] == [dict(session='s1', agent_seconds=2.5, seconds=3)]
               and r['in_flight_at_close'] == 1 for r in data['rounds'])


def test_researcher_study_read_only_source_and_resume_after_switch(group, revision, monkeypatch):
    root, invoke, seen, _ = group
    lock = revision.parents[2] / 'ledger/lock'
    lock.chmod(0o444)
    args = ['--researcher', str(revision)]
    plan = invoke('plan', *args)
    approval = ['--accept-plan', plan['plan_id']]
    develop = go.run
    def interrupt(state, *args, **kwargs):
        repo = Researchers(state)
        if repo.active() == 'r1':
            repo.select('r0', reason='switch before interruption')
            raise KeyboardInterrupt
        return develop(state, *args, **kwargs)
    with monkeypatch.context() as patch:
        patch.setattr(go, 'run', interrupt)
        invoke('run', *args, *approval, code=1)
    assert seen == ['research-v2']
    revision.rename(revision.with_name('removed'))
    invoke('run', *approval)
    assert seen == ['research-v2'] * 2
    selected = Ledger(root / 'rounds/r002/ledger').entries('researcher_selected')
    assert [row['data']['version'] for row in selected] == ['r1', 'r0']
    assert 'A reviewed research change.' not in (root / 'rounds/r002/sandbox/BRIEF.md').read_text()
    invoke('seal')


def test_researcher_study_never_imports_code_locally(group, revision, stub_dir, tmp_path):
    root, invoke, seen, _ = group
    repo = Researchers(read_state(revision.parents[2], scenario.load(stub_dir)))
    draft = tmp_path / 'draft'
    (draft / 'start').write_text('#!/bin/sh\nexit 42\n')
    (draft / 'start').chmod(0o755)
    args = ['--researcher', str(repo.path(repo.save(draft)['version']))]
    assert 'GUIDE.md' in str(invoke('plan', *args, code=1))
    invoke('plan', *args, '--sandbox', 'local', code=1)
    invoke('seal', *args, code=1)
    assert not root.exists() and not seen


def test_researcher_study_rejects_missing_source_history(group, revision):
    root, invoke, _, _ = group
    lock = revision.parents[2] / 'ledger/lock'
    lock.unlink()
    invoke('plan', '--researcher', str(revision), code=1)
    assert not lock.exists() and not root.exists()


@pytest.mark.parametrize('mode', ['experience', 'researcher'])
def test_transfer_local_pipeline(stub_dir, edit_config, tmp_path, stub_model, monkeypatch, capsys, mode):
    """Trusted fixture only: exercise the real developer process, delivery and common exam."""
    monkeypatch.setenv('STUB_UPSTREAM_KEY', stub_model.key)
    monkeypatch.setenv('STUB_UPSTREAM_URL', stub_model.url)
    (stub_dir / 'harness/settings.json').write_text(json.dumps({'answer': 'wrong', 'model_calls': 1}))
    native_samples(stub_dir)
    author = tmp_path / 'author.py'
    author.write_text('''
import json, subprocess
from pathlib import Path
def hb(*args):
    return json.loads(subprocess.check_output(['hb', *args], timeout=10))['result']
Path('experience').mkdir()
Path('experience/GUIDE.md').write_text('Compare two traces.')
Path('private-note').write_text('Not selected')
assert hb('researcher', 'share')['version'] == 'e0'
Path('experience/GUIDE.md').write_text('Later draft')
assert hb('researcher', 'list')['experience'][0]['version'] == 'e0'
Path('researcher/GUIDE.md').write_text('A developer revision.')
assert hb('researcher', 'save')['version'] == 'r1'
Path('harness/settings.json').write_text(json.dumps({'answer': 'correct', 'model_calls': 1}))
Path('harness/MANIFEST.md').write_text('Source delivery')
hb('deliver')
''')
    edit_config(lambda c: c['developer'].update(command=[sys.executable, str(author)], method='research-v2'))
    source = tmp_path / 'source'
    old = ['--scenario', str(stub_dir), '--state', str(source), '--json']
    assert cli.main([*old, 'plan', '--test']) == 0
    assert cli.main([*old, *approved(stub_dir, ['go', '--sandbox', 'local'], source)]) == 0
    capsys.readouterr()
    assert cli.main(['--state', str(source), '--json', 'experience', 'e0']) == 0
    detail = json.loads(capsys.readouterr().out)
    assert [f['path'] for f in detail['files']] == ['GUIDE.md']
    assert not list((source / 'harness').rglob('GUIDE.md'))
    developer = tmp_path / 'developer.py'
    developer.write_text('''
import json, os, subprocess
from pathlib import Path
revision = Path(os.environ['HB_RESEARCHER']).name == 'r1'
assert ('A developer revision.' in Path(os.environ['HB_BRIEF']).read_text()) == revision
assert json.loads(Path('harness/settings.json').read_text())['answer'] == 'wrong'
assert not Path('private-note').exists() and not Path('experience').exists()
guides = list(Path(os.environ['HB_MATERIALS']).glob('*/GUIDE.md'))
if revision:
    assert not guides
    raise SystemExit(42)
if guides:
    assert guides[0].read_text() == 'Compare two traces.'
    subprocess.run(['hb', 'researcher', 'review', guides[0].parent.name, '--decision', 'adapt',
                    '--why', 'private interpretation', '--from', 'r0001'], check=True, timeout=10)
    Path('harness/settings.json').write_text(json.dumps({'answer': 'correct', 'model_calls': 1}))
Path('harness/MANIFEST.md').write_text('Fixture delivery')
subprocess.run(['hb', 'deliver'], check=True, timeout=10)
''')
    edit_config(lambda c: c['developer'].update(command=[sys.executable, str(developer)]))
    edit_config(lambda c: c['exam'].update(repeats=1))
    root = tmp_path / 'study'
    base = ['--scenario', str(stub_dir), '--state', str(root), '--json']
    assert cli.main([*base, 'plan', '--test']) == 0
    capsys.readouterr()
    def invoke(*args):
        assert cli.main([*base, 'study', *args, '--sandbox', 'local']) == 0
        return json.loads(capsys.readouterr().out)

    args = ['--experience', detail['directory']] if mode == 'experience' else [
        '--researcher', str(source / 'researcher/versions/r1')]
    plan = invoke('plan', *args)
    assert plan['inputs']['scope']['sandbox'] == 'local'
    assert cli.main([*base, 'study', 'run', *args, '--accept-plan', 'wrong']) == 1
    capsys.readouterr()
    assert not root.exists()
    invoke('run', *args, '--accept-plan', plan['plan_id'])
    inputs = Ledger(root / 'rounds/r002/ledger').last('plan_accepted')['data']['inputs']
    assert not list(root.rglob('private-note'))
    assert not list((root / 'rounds/r002/harness').rglob('GUIDE.md'))
    sealed = invoke('seal')
    assert sealed['runs'] == 9, [r['reason'] for r in sealed['rounds']]
    report = invoke('exam', '--accept-plan', sealed['plan_id'])
    if mode == 'researcher':
        assert inputs['material_files'] == [] and report['researcher'] == plan['researcher']
        assert report['transfer']['mean_delta'] == 0
        fresh, inherited = report['rounds']
        assert [r['researcher'] for r in fresh['researcher_sessions']] == ['r0']
        first, second = inherited['researcher_sessions']
        assert first['researcher'] == 'r1' and first['rolled_back'] and first['exit_code'] == 42
        assert second['researcher'] == 'r0' and second['exit_code'] == 0
        return
    assert plan['experience'] == dict(name='experience', version='e0', hash=detail['hash'], record=detail['record'])
    assert inputs['material_files'] == [dict(name='experience', hash=detail['hash'])]
    assert report['experience'] == plan['experience']
    assert [row['delta'] for row in report['rounds']] == [0, 1]
    assert report['transfer']['mean_delta'] == 1
    assert report['transfer']['complete_pairs'] == 1
    assert 'practice_baseline_gaps' not in report['transfer']['pairs'][0]
    assert not report['rounds'][0].get('experience_reviews')
    review, = report['rounds'][1]['experience_reviews']
    assert review['decision'] == 'adapt' and review['hash'] == detail['hash']
    assert 'private interpretation' not in str(report)
