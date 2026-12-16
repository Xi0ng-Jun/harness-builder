import json
from pathlib import Path

import pytest

from harness_builder import cli, go, results, report
from harness_builder.harness_repo import tree_hash
from test_export import _passed_state


def test_empty_results_are_read_only(tmp_path, capsys):
    root = tmp_path / 'state'
    assert cli.main(['--state', str(root), '--json', 'results']) == 0
    assert json.loads(capsys.readouterr().out)['stage'] == 'not_started'
    assert not root.exists()


def test_exam_interruption_preserves_delivery(open_stub_state, designate, make_harness, make_gateway,
                                              tmp_path, monkeypatch):
    state, meta, _ = _passed_state(open_stub_state, designate, make_harness, make_gateway, tmp_path)
    state.ledger.append('dev_session_started', session='finished')
    def interrupt(*args):
        raise KeyboardInterrupt
    monkeypatch.setattr(go.exam, 'run', interrupt)
    with pytest.raises(KeyboardInterrupt):
        go.run(state, None, target='exam')
    output = results.summary(state)['output']
    assert output and tree_hash(Path(output) / 'harness') == meta['hash']


def test_no_nomination_is_not_a_delivery(open_stub_state, make_harness, capsys):
    state = open_stub_state()
    state.repo.save(make_harness('correct'))
    before = tree_hash(state.root)
    assert cli.main(['--state', str(state.root), '--json', 'results']) == 0
    payload = json.loads(capsys.readouterr().out)
    assert payload['stage'] == 'not_nominated' and payload['candidate'] is None
    assert payload['delivery']['delivered'] is None and not payload['output']
    assert before == tree_hash(state.root)


def test_output_is_reused_only_if_unchanged(open_stub_state, designate, make_harness, make_gateway,
                                             tmp_path, capsys, monkeypatch):
    state, meta, _ = _passed_state(open_stub_state, designate, make_harness, make_gateway, tmp_path)
    before = tree_hash(state.root)
    path = results.publish(state, tmp_path / 'output')
    assert tree_hash(path / 'harness') == meta['hash']
    assert (path / 'README.md').is_file() and (path / 'report.json').is_file()
    assert results.publish(state, tmp_path / 'output') == path
    monkeypatch.setattr(report, 'write', lambda *_: (_ for _ in ()).throw(AssertionError('query wrote report')))
    capsys.readouterr()
    assert cli.main(['--state', str(state.root), '--json', 'results']) == 0
    result = json.loads(capsys.readouterr().out)
    assert result['stage'] == 'delivered' and Path(result['output']) == path
    assert result['candidate'] == meta['version'] and result['exams'] == []
    assert tree_hash(state.root) == before
    (path / 'harness/start').write_text('edited')
    assert results.publish(state, tmp_path / 'output') is None
    assert (path / 'harness/start').read_text() == 'edited'
    assert cli.main(['--state', str(state.root), '--json', 'results']) == 0
    result = json.loads(capsys.readouterr().out)
    assert result['stage'] == 'delivered' and not result['output'] and result['next_action'] == 'export'
