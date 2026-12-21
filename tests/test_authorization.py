"""A query is not an experiment; an experiment needs an unchanged, confirmed plan."""
import json
from pathlib import Path

import pytest

from harness_builder import cli
from harness_builder.harness_repo import tree_hash
from harness_builder.ledger import Ledger
from test_evaluation import qualifying, read_plan
from test_simple import signoff  # noqa: F401 - fixture needed by qualifying
from project_support import approved, call, native_samples


@pytest.mark.parametrize('data', [{}, {'snapshot_hash': None}, {'snapshot_hash': ''}, {'snapshot_hash': 0}])
def test_resume_requires_recorded_snapshot_hash(tmp_path, data):
    from harness_builder import authorization
    with pytest.raises(authorization.ConfigError, match='Frozen snapshot changed'):
        authorization._snapshot_hash(tmp_path, None, record={'data': data})


def test_go_prepares_fresh_project_without_manual_setup(qualifying, capsys, monkeypatch):
    from contextlib import nullcontext
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'test-only')
    root, site = qualifying
    plan = read_plan(site, capsys)
    assert not (root / 'scenario').exists()
    assert call(site, 'go', '--accept-plan', 'wrong') == 1
    assert not (root / 'state').exists() and not (root / 'task-check').exists()
    monkeypatch.setattr(cli, '_gateway', lambda s: nullcontext())
    def run(state, *args, **kwargs):
        state.revalidate()
        assert state.scenario.root == root / 'state/frozen/scenario'
        return 0, {'reached': True}
    monkeypatch.setattr(cli.go, 'run', run)
    assert call(site, '--json', 'go', '--accept-plan', plan['plan_id']) == 0
    assert not (root / 'scenario').exists()
    assert call(site, '--json', 'go', '--accept-plan', plan['plan_id']) == 0
    assert call(site, '--json', 'status') == 0
    assert len(Ledger(root / 'state/ledger').entries('evaluation_frozen')) == 1


def test_cli_overrides_need_their_own_plan(stub_dir, tmp_path, monkeypatch, capsys):
    native_samples(stub_dir)
    state = tmp_path / 'run'
    base = ['--scenario', str(stub_dir), '--state', str(state), '--json']
    notes = tmp_path / 'notes'
    notes.mkdir()
    (notes / 'rules').write_text('read me')
    def preview(*args):
        assert cli.main([*base, 'plan', *args]) == 0
        return json.loads(capsys.readouterr().out)
    original = preview('--test')
    monkeypatch.setattr(cli, '_gateway', lambda s: pytest.fail('unapproved execution'))
    for cmd, opts in [('go', ['--materials', str(notes)]),
                      ('baseline', ['--repeats', '3']), ('baseline', ['--task', 'p1']),
                      ('go', ['--until', 'baseline'])]:
        changed = preview(*opts)
        assert changed['plan_id'] != original['plan_id']
        assert changed['evaluation_id'] == original['evaluation_id']
        assert cli.main([*base, cmd, *opts, '--accept-plan', original['plan_id']]) == 1
        capsys.readouterr()
        assert not state.exists()
    assert preview('--task', 'p1', '--repeats', '3')['budget']['baseline']['runs'] == 3
    prior = preview('--materials', str(notes))
    (notes / 'rules').write_text('changed')
    assert cli.main([*base, 'develop', '--materials', str(notes), '--accept-plan', prior['plan_id']]) == 1
    assert not state.exists()


def test_incomplete_history_fails_cleanly(stub_dir, tmp_path, capsys):
    assert cli.main(['--scenario', str(stub_dir), '--state', str(tmp_path), 'report']) == 1
    assert 'no complete experiment history' in capsys.readouterr().err


def test_exam_rechecks_after_an_intervening_change(stub_dir, tmp_path, monkeypatch, capsys):
    from contextlib import nullcontext
    state = tmp_path / 'run'
    base = ['--scenario', str(stub_dir), '--state', str(state)]
    def drift(_):
        (stub_dir / 'score.py').write_text('raise RuntimeError()')
        return nullcontext()
    monkeypatch.setattr(cli, '_gateway', drift)
    monkeypatch.setattr(cli.exam, '_begin', lambda *_: pytest.fail('exam began despite drift'))
    assert cli.main(base + approved(stub_dir, ['exam'])) == 1
    assert 'PLAN_CHANGED' in capsys.readouterr().err
    assert not Ledger(state / 'ledger').entries('exam_started')


def test_empty_status_creates_nothing(stub_dir, tmp_path, capsys):
    folder = tmp_path / 'not-started'
    assert cli.main(['--scenario', str(stub_dir), '--state', str(folder), '--json', 'status']) == 0
    assert json.loads(capsys.readouterr().out)['stage'] == 'not_started'
    assert not folder.exists()


@pytest.mark.parametrize('command', ['status', 'verify', 'report'])
def test_read_old_history_after_source_changes(open_stub_state, stub_dir, command, capsys):
    state = open_stub_state()
    original = tree_hash(state.root)
    (stub_dir / 'score.py').write_text('raise RuntimeError()')
    before = tree_hash(state.root / 'ledger')
    assert cli.main(['--scenario', str(stub_dir), '--state', str(state.root), command]) == 0
    assert tree_hash(state.root / 'ledger') == before
    assert not state.ledger.entries('evaluation_frozen')
    if command != 'report':
        assert tree_hash(state.root) == original


def test_native_qualification_needs_user_rule_and_evidence(stub_dir, tmp_path, capsys):
    base = ['--scenario', str(stub_dir), '--state', str(tmp_path / 'run'), '--json', 'plan']
    assert cli.main(base) == 1
    assert json.loads(capsys.readouterr().out)['issues'][0]['code'] == 'SCORING_RULE_REQUIRED'
    native_samples(stub_dir)
    before = tree_hash(stub_dir)
    assert cli.main(base) == 0
    plan = json.loads(capsys.readouterr().out)
    assert plan['plan_id'] and not plan['ready']
    assert cli.main([*base, '--test']) == 0
    valid = json.loads(capsys.readouterr().out)
    assert valid['ready'] and valid['plan_id'] == plan['plan_id']
    assert valid['validation']['covered'] == ['p1']
    assert not (tmp_path / 'run').exists() and tree_hash(stub_dir) == before
    (stub_dir / 'private/wrong/answer.json').write_text((stub_dir / 'private/reference/answer.json').read_text())
    assert cli.main([*base, '--test']) == 1
    invalid = json.loads(capsys.readouterr().out)
    assert invalid['issues'][0]['code'] == 'VALIDATION_FAILED'
    assert invalid['plan_id'] != valid['plan_id'] and invalid['evaluation_id'] == plan['evaluation_id']


@pytest.mark.parametrize('args', [('baseline',), ('develop',), ('deliver',), ('exam',),
                                  ('go',), ('go', '--detach'), ('go', '--exam')])
def test_no_formal_entry_without_authorization(stub_dir, tmp_path, args, monkeypatch):
    def forbidden(*a, **kw):
        pytest.fail('execution started before approval')
    monkeypatch.setattr(cli, '_gateway', forbidden)
    monkeypatch.setattr(cli.go, 'detach', forbidden)
    root = tmp_path / 'state'
    assert cli.main(['--scenario', str(stub_dir), '--state', str(root), *args]) == 1
    assert not root.exists()


def test_project_lifecycle_uses_snapshot_and_rejects_stale_plan(qualifying, capsys, monkeypatch):
    root, site = qualifying
    plan = read_plan(site, capsys, '--test')
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'test-only')
    seen = []
    from contextlib import nullcontext
    monkeypatch.setattr(cli, '_gateway', lambda s: nullcontext())
    def run(state, gateway, **kwargs):
        seen.append(state.scenario.root)
        site_data = json.loads((state.scenario.root / 'site.json').read_text())
        for role in (site_data, state.scenario.developer):
            folder = Path(role['product_runtime'])
            assert folder.is_relative_to(state.root / 'frozen')
            assert tree_hash(folder) == role['product_runtime_sha256']
        state.revalidate()
        return 0, {'runs': [], 'without_valid_run': []}
    monkeypatch.setattr(cli.go, 'run', run)
    assert call(site, 'go') == 1 and not (root / 'state').exists()
    assert call(site, 'go', '--accept-plan', 'old') == 1
    args = ['--json', 'go', '--accept-plan', plan['plan_id']]
    assert call(site, *args) == 0
    assert seen[0] != root / 'scenario' and seen[0].is_relative_to(root / 'state')
    assert call(site, *args) == 0
    ledger = Ledger(root / 'state/ledger')
    assert len(ledger.entries('plan_accepted')) == len(ledger.entries('evaluation_frozen')) == 1
    assert ledger.last('evaluation_frozen')['data']['evaluation_id'] == plan['evaluation_id']
    assert call(site, 'go', '--exam', '--accept-plan', plan['plan_id']) == 1
    before = tree_hash(root / 'state')
    (root / 'cases/a/private/limit').write_text('different')
    capsys.readouterr()
    assert not read_plan(site, capsys)['ready']
    assert call(site, *args) == 1
    assert tree_hash(root / 'state') == before and len(seen) == 2


def test_legacy_history_cannot_be_adopted(open_stub_state, stub_dir, monkeypatch, capsys):
    state = open_stub_state()
    state.ledger.append('run_started', pool='baseline', area='dev', run='r0001')
    args = approved(stub_dir, ['baseline'])
    before = tree_hash(state.root)
    assert cli.main(['--scenario', str(stub_dir), '--state', str(state.root), *args]) == 1
    assert 'LEGACY_READ_ONLY' in capsys.readouterr().err
    assert before == tree_hash(state.root)


def test_actual_baseline_then_changed_scoring_is_refused(stub_dir, tmp_path, stub_model,
                                                        monkeypatch, capsys, edit_config):
    monkeypatch.setenv('STUB_UPSTREAM_KEY', stub_model.key)
    monkeypatch.setenv('STUB_UPSTREAM_URL', stub_model.url)
    state = tmp_path / 'experiment'
    base = ['--scenario', str(stub_dir), '--state', str(state)]
    args = approved(stub_dir, ['baseline', '--task', 'p1'])
    assert cli.main(base + args) == 0
    ledger = Ledger(state / 'ledger')
    assert len(ledger.entries('baseline_run')) == 1
    edit_config(lambda cfg: cfg['limits'].update(dev_seconds=750))
    assert cli.main(base + args) == 1
    extended = approved(stub_dir, ['baseline', '--task', 'p1'])
    assert cli.main(base + extended) == 0
    assert len(ledger.entries('baseline_run')) == 1
    assert ledger.last('plan_accepted')['data']['budget_change'] == {
        'before': {'seconds': 600}, 'after': {'seconds': 750}}
    before = tree_hash(state)
    scorer = stub_dir / 'score.py'
    original = scorer.read_bytes()
    scorer.write_text('raise RuntimeError()')
    assert cli.main(base + extended) == 1
    assert tree_hash(state) == before
    scorer.write_bytes(original)
    frozen = state / 'frozen/scenario/score.py'
    frozen.chmod(0o600)
    frozen.write_text('raise RuntimeError()')
    assert cli.main(base + extended) == 1
    assert 'snapshot changed' in capsys.readouterr().err
    assert len(ledger.entries('baseline_run')) == 1
