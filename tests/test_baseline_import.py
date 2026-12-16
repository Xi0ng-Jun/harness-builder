import hashlib
import json
import shutil

import pytest

from harness_builder import baseline_import, cli, evaluation, evidence, scenario, split_lock
from harness_builder.harness_repo import tree_hash
from harness_builder.ledger import Ledger
from harness_builder.project_paths import ConfigError
from harness_builder.runs import Runner
from harness_builder.state import open_state
from project_support import native_samples
from test_go import host
from tools import prepare_alw_research as alw


def fixture_row(scene, task, rid):
    result = dict(exit_code=0, timed_out=False, seconds=3)
    return dict(area='dev', pool='baseline', version='v0', run=rid, task=task,
                model_allowed=True, harness_hash=tree_hash(scene.initial_harness),
                run_seconds=scene.limits['run_seconds'], solver_settings=scene.solver_settings,
                invalid=dict(verdict='valid'), usage=dict(requests=8, response_models=['deepseek-v4-1-flash-261017']),
                run_result=result, score_result=result)


@pytest.fixture
def archive(stub_dir, edit_config):
    edit_config(lambda c: c['developer'].update(method='research-v1'))
    native_samples(stub_dir)
    scene = scenario.load(stub_dir)
    root = stub_dir / 'private/baseline'
    runs = {task: f'r{i:04d}' for i, task in enumerate(scene.practice, 1)}
    for task, rid in runs.items():
        d = root / rid
        (d / 'score').mkdir(parents=True)
        alw.write(d / 'record.json', dict(fixture_row(scene, task, rid), score=0.25))
        alw.write(d / 'score/score.json', {'score': .25})
        (d / 'trace').write_text('practice trace')
    alw.write(root / 'manifest.json', dict(runs=runs, contract=baseline_import.contract(scene), source='test'))
    rules = stub_dir / 'evaluation.toml'
    rules.write_text(f'baseline_sha256 = "{baseline_import.archive_hash(root)}"\n' + rules.read_text())
    return root


def test_go_reuses_history_without_charging_or_replaying(host, archive, monkeypatch, stub_model):
    stub_model.reply_model = 'deepseek-v4-1-flash-261017'
    def no_baseline(self, *args, **kwargs):
        assert self.pool != 'baseline', 'attempted to run a paid baseline'
        return run(self, *args, **kwargs)
    run = Runner.run
    monkeypatch.setattr(Runner, 'run', no_baseline)
    cmd = ['--json', 'go', '--until', 'baseline', '--sandbox', 'local']
    status, out, err = host('--json', 'plan', '--test')
    assert status == 0, (err, out)
    summary = json.loads(out)
    assert summary['budget']['baseline'] == dict(runs=0, max_runs=0, reused=3)
    assert not host.state.exists()
    for _ in range(2):
        status, out, err = host(*cmd)
        assert status == 0, (out, err)
        assert json.loads(out)['steps'][1]['skipped']
    ledger = Ledger(host.state / 'ledger')
    assert len(ledger.entries('baseline_imported')) == 1
    assert len(ledger.entries('baseline_run')) == 3
    assert not [e for e in ledger.entries('run_started') if e['data']['pool'] == 'baseline']
    rows = evidence.history(ledger.entries())
    assert len(rows) == 3 and all(evidence.eligible(r) and r['imported'] for r in rows)
    assert (host.state / 'dev/runs/r0001/trace').read_text() == 'practice trace'
    assert not (host.state / 'dev/runs/r0001/wrong').exists()
    data = json.loads(host('--json', 'results')[1])
    assert data['costs']['baseline']['requests'] == data['costs']['development']['total']['requests'] == 0
    state = open_state(host.state, scenario.load(host.state / 'frozen/scenario'))
    candidate = dict(rows[0], **evidence.conditions(state, 60), version='v1', harness_hash='new', score=.75)
    assert evidence.compare([*rows, candidate], 'v0', 'v1')['delta'] == .5
    assert host('verify')[0] == 0
    trace = host.state / 'dev/runs/r0001/trace'
    trace.chmod(0o600)
    trace.write_text('changed')
    assert host('verify')[0] == 1
    assert host(*cmd)[0] == 1


def test_mismatched_response_model_stops_at_check(host, archive):
    status, out, err = host('--json', 'go', '--sandbox', 'local')
    assert status == 1 and json.loads(out)['stopped_at'] == 'check', (out, err)
    assert 'response model differs' in out
    assert not Ledger(host.state / 'ledger').last('dev_session_started')


@pytest.mark.parametrize('change', ['trace', 'model', 'score', 'exam', 'missing', 'symlink', 'short'])
def test_import_refuses_drift(archive, edit_config, change, capsys):
    root = archive.parent.parent
    if change == 'model':
        edit_config(lambda cfg: cfg['models'].update(solver='different'))
    elif change == 'trace':
        (archive / 'r0001/trace').write_text('changed')
    elif change == 'symlink':
        (archive / 'r0001/link').symlink_to(root / 'private/wrong')
    else:
        p = archive / ('manifest.json' if change in ('exam', 'missing') else 'r0001/record.json')
        item = alw.read(p)
        if change == 'exam':
            item['runs']['e1'] = item['runs'].pop('p1')
        elif change == 'missing':
            item['runs'].pop('p2')
        elif change == 'score':
            item['score'] = 1
        else:
            item['run_seconds'] = 1
        old = baseline_import.archive_hash(archive)
        alw.write(p, item)
        rules = root / 'evaluation.toml'
        rules.write_text(rules.read_text().replace(old, baseline_import.archive_hash(archive)))
    assert cli.main(['--scenario', str(root), '--json', 'plan']) == 1
    assert not json.loads(capsys.readouterr().out)['ready']


def test_server_preparation(tmp_path, stub_dir, edit_config, monkeypatch):
    old = tmp_path / 'old'
    old.mkdir()
    monkeypatch.setattr(alw, 'MODEL_SHA256', hashlib.sha256(b'fixture-model').hexdigest())
    def change(c):
        c['models']['solver'] = 'fixture-model'
        c['solver_settings'] = {'reasoning_effort': 'max'}
        c['limits'].update(run_seconds=11700, run_budget=None, parallel_runs=4)
        c['score'] = {'file': alw.METRICS, 'key': 'score'}
    edit_config(change)
    alw.write(stub_dir / 'site.json', {})
    config = stub_dir / 'scenario.json'
    config.write_text(json.dumps(alw.read(config), indent=1))
    root = shutil.copytree(stub_dir, old / 'scenario')
    scene = scenario.load(root)
    state = open_state(old / 'state', scene)
    for name, expected in [('code.rev', alw.CODE), ('alw.rev', alw.ALW), ('solver-image.id', alw.IMAGE), ('baseline.exit', '0')]:
        (old / name).write_text(expected)
    cfg = alw.read(root / 'scenario.json')
    cfg['limits']['dev_seconds'] = 172800
    alw.write(root / 'scenario.json', cfg)
    monkeypatch.setattr(alw, 'check_environment', lambda *a: None)
    monkeypatch.setattr(alw, 'SPLIT', split_lock.split_hash(split_lock.split_of(scene)))
    monkeypatch.setattr(alw, 'V0', tree_hash(scene.initial_harness))
    monkeypatch.setattr(alw, 'REFERENCE', 'p1')
    hashes = {}
    for i, task in enumerate(scene.practice, 1):
        rid = f'r{i:04d}'
        row = fixture_row(scene, task, rid)
        d = state.root / 'dev/runs' / rid
        (d / 'out/submission').mkdir(parents=True)
        (d / 'out/submission/layout.gds').write_bytes(b'test')
        (d / 'score' / alw.METRICS).parent.mkdir(parents=True)
        h = hashlib.sha256(b'test').hexdigest()
        hashes[task] = [rid, .3, h]
        alw.write(d / 'score' / alw.METRICS, dict(score=.3, score_valid=True,
                  scoring_version='analoglayoutworld-paper-v1', snapshot_hashes={'submission': {'layout.gds': h}}))
        log = d / 'out/harbor/job/trial/agent/hb'
        log.mkdir(parents=True)
        (log / 'dsh.ndjson').write_text('{}')
        (log / 'private').write_text('not shared')
        alw.write(d / 'record.json', row)
        alw.write(d / 'usage.json', row['usage'])
        slot = dict(area='dev', task=task, repeat=1, version='v0')
        state.ledger.append('baseline_run', **slot, attempt=1, run=f'r{i+5:04d}', invalid='invalid')
        state.ledger.append('run_finished', **row)
        state.ledger.append('baseline_run', **slot, attempt=2, run=rid, invalid='valid')
    state.ledger.append('scenario', hash=tree_hash(root), config=cfg)
    state.ledger.append('dev_session_started', session='s1')
    state.ledger.append('delivery_designated', version='v22')
    monkeypatch.setattr(alw, 'RESULTS', evaluation.digest(hashes))
    dest = tmp_path / 'prepared'
    before = tree_hash(old)
    with pytest.raises(ConfigError, match='baseline ledger differs'):
        alw.prepare(old, dest)
    monkeypatch.setattr(alw, 'BASELINE_HEAD', state.ledger.last('baseline_run')['hash'])
    alw.prepare(old, dest)
    assert tree_hash(old) == before
    copied = scenario.load(dest / 'scenario')
    assert copied.limits['dev_seconds'] == 86400 and copied.developer['method'] == 'research-v1'
    assert len(list(dest.rglob('dsh.ndjson'))) == 3 and not list(dest.rglob('hb/private'))
    assert not (dest / 'state').exists()
    assert cli.main(['--scenario', str(copied.root), 'plan']) == 0
    with pytest.raises(ConfigError):
        alw.prepare(old, dest)
    (root / 'score.py').write_text('modified')
    with pytest.raises(ConfigError, match='Historical scenario'):
        alw.prepare(old, tmp_path / 'changed')
