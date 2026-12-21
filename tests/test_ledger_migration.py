"""Set HB_TEST_BINARY to a compiled hb-host to run the cross-engine tests."""
import json
import os
from pathlib import Path

import pytest

from harness_builder import baseline, ledger, portable
from test_baseline import set_v0


@pytest.fixture
def binary(monkeypatch):
    if 'HB_TEST_BINARY' not in os.environ:
        pytest.skip('requires a native hb-host')
    path = Path(os.environ['HB_TEST_BINARY']).resolve(strict=True)
    monkeypatch.setattr(portable, 'NATIVE_BINARY', path)
    yield path
    ledger._close_writer()


def test_cross_engine_append(tmp_path, binary, monkeypatch):
    log = ledger.Ledger(tmp_path)
    data = dict(text='工单\u2028\u2029<&>' * 15000, values=[1e-7, -0.0, 1.0, 2**80])
    for i, writer in enumerate((None, binary, None, binary)):
        monkeypatch.setattr(portable, 'NATIVE_BINARY', writer)
        entry = log.append('record', **data)
        assert entry['seq'] == i and entry['data'] == data
        assert log.verified_entries()[-1] == entry == log.last('record')
        assert log.entries() == log.verified_entries()
    ledger._writer.kill()
    ledger._writer.wait(timeout=5)
    with pytest.raises(ledger.LedgerError, match='Lost ledger connection'):
        log.append('ambiguous')
    assert len(log.verified_entries()) == 4


def test_recover_baseline_pair(binary, stub_dir, open_stub_state, make_gateway):
    set_v0(stub_dir, answer='correct', model_calls=1)
    state, gw = open_stub_state(), make_gateway()
    log = state.ledger
    done = baseline.run(state, gw, tasks=['p1'])
    original = log.path.read_bytes()
    lines = original.splitlines(keepends=True)
    assert [json.loads(row)['kind'] for row in lines[-2:]] == ['run_finished', 'baseline_run']
    head = json.loads(log.head_path.read_bytes())
    prefix = b''.join(lines[:-2])
    header = json.dumps(dict(offset=len(prefix), final=head), separators=(',', ':'))
    log.pending.write_bytes(header.encode() + b'\n' + b''.join(lines[-2:]))
    log.head_path.write_text(ledger._canonical({'count': head['count'] - 2,
                                               'hash': json.loads(lines[-3])['hash']}))
    torn = prefix + lines[-2] + lines[-1][:5]
    log.path.write_bytes(torn)
    assert log.last('baseline_run')['data'] == done['runs'][0]
    assert log.verify() == [] and log.path.read_bytes() == torn
    with pytest.raises(ledger.LedgerError, match='interrupted'):
        log.append('unrelated')
    log.recover(log.preview_pending()['head']['hash'])
    assert not log.pending.exists() and log.path.read_bytes() == original
    assert baseline.run(state, gw, tasks=['p1']) == done
    assert gw.pool_usage('baseline')['requests'] == 1
