from contextlib import nullcontext
import json
from hashlib import sha256
import shutil

import pytest

from harness_builder import cli, exam, go, scenario, study
from harness_builder.ledger import Ledger
from harness_builder.state import read_state
from project_support import native_samples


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
        from harness_builder.sandbox import ContainerSandbox
        from harness_builder.gateway import Gateway
        dev = go.DevSession(state, Gateway(upstream_url='http://localhost', upstream_key='unused'),
                            ContainerSandbox('unused'))
        assert ('hb run-many' in dev.prepare().brief.read_text()) == (state.scenario.developer['method'] == 'research-v1')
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
