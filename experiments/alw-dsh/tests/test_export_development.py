"""Offline export fixtures for a finished development run. No Docker or model calls."""
import base64
import hashlib
import io
import json
from pathlib import Path
import subprocess
import sys
import tarfile

import pytest

SCRIPT = Path(__file__).resolve().parents[1] / 'export_development.py'


def fixture(root: Path) -> Path:
    B = root / 'formal-01'
    for d in ('dev-launch', 'state/ledger', 'state/harness/versions/v0/sub',
              'state/harness/versions/v22/sub', 'state/dev/runs/r0001/out/submission',
              'state/sessions/s0001', 'state/workspace/.home/.claude/projects/p',
              'state/workspace/notes', 'state/workspace/harness/sub', 'state/sandbox'):
        (B / d).mkdir(parents=True, exist_ok=True)
    (B / 'dev-launch/exit').write_text('1\n')
    (B / 'dev-launch/stop-reason').write_text('development request cap reached\n')
    (B / 'state/scenario.json').write_text(json.dumps({'split': {'practice': ['t1']}}))
    (B / 'state/harness/versions/v0.json').write_text(json.dumps({'version': 'v0', 'hash': 'h0'}))
    (B / 'state/harness/versions/v22.json').write_text(json.dumps({'version': 'v22', 'hash': 'h22'}))
    (B / 'state/harness/versions/v0/sub/x.py').write_text('sub\nmore\n')
    (B / 'state/harness/versions/v22/sub/x.py').write_text('sub\nchanged\n')
    (B / 'state/workspace/harness/MANIFEST.md').write_text('wip\n')
    (B / 'state/workspace/notes/a.md').write_text('note\n')
    (B / 'state/ledger/ledger.jsonl').write_text(
        json.dumps({'time': 't1', 'kind': 'op_request',
                    'data': {'op': 'run', 'api_key': 'SECRET'}}) + '\n'
        + json.dumps({'time': 't2', 'kind': 'delivery_designated', 'data': {'version': 'v22'}}) + '\n')
    (B / 'state/sessions/s0001/record.json').write_text(json.dumps({'session': 's0001'}))
    (B / 'state/sandbox/BRIEF.md').write_text('brief\n')
    (B / 'state/model-requests.jsonl').write_text(
        json.dumps({'owner': 'dev/s0001', 'pool': 'dev', 'requests': 2, 'input_tokens': 5,
                    'path': '/v1/messages', 'params': {'thinking': 'on'}}) + '\n'
        + json.dumps({'owner': 'developer/s0001', 'pool': 'dev', 'requests': 3,
                      'path': '/v1/messages'}) + '\n')
    (B / 'state/dev/runs/r0001/record.json').write_text(
        json.dumps({'task': 't1', 'version': 'v22', 'invalid': {'verdict': 'valid'}}))
    (B / 'state/dev/runs/r0001/out/meta.json').write_text(json.dumps({'timed_out': False}))
    (B / 'state/dev/runs/r0001/out/submission/layout.gds').write_bytes(b'G' * 10)
    lines = [
        {'type': 'assistant', 'timestamp': 1, 'message': {'role': 'assistant', 'content': [
            {'type': 'text', 'text': 'I will edit the harness'},
            {'type': 'tool_use', 'name': 'Write', 'input': {'file_path': '/workspace/harness/x'}},
            {'type': 'tool_result', 'content': 'TOOL-RESULT-BYTES'}]}},
    ]
    (B / 'state/workspace/.home/.claude/projects/p/1.jsonl').write_text(
        ''.join(json.dumps(x) + '\n' for x in lines))
    return B


def run(B: Path, part: str) -> tarfile.TarFile:
    out = subprocess.run([sys.executable, '-B', str(SCRIPT), str(B), part],
                         capture_output=True, check=True).stdout
    digest, payload = out.split(b'\n', 1)
    data = base64.b64decode(payload)
    assert hashlib.sha256(data).hexdigest() == digest.decode()
    return tarfile.open(fileobj=io.BytesIO(data))


def get(tar, name):
    return tar.extractfile(name).read().decode()


def test_all_parts(tmp_path):
    tar = run(fixture(tmp_path), 'all')
    names = tar.getnames()
    assert set(names) == {'README.txt', 'scenario.json', 'BRIEF.md', 'ledger.jsonl', 'versions.json',
                          'provenance.json', 'launch/exit', 'launch/stop-reason',
                          'delivery.json', 'delivery.diff', 'workspace-harness.json',
                          'workspace-harness.diff', 'sessions.json', 'runs.json', 'usage.json',
                          'workspace-tree.json', 'workspace/notes/a.md',
                          'transcript/.claude/projects/p/1.jsonl'}
    assert 'SECRET' not in get(tar, 'ledger.jsonl')
    diff = get(tar, 'delivery.diff')
    assert '-more' in diff and '+changed' in diff
    assert 'wip' in get(tar, 'workspace-harness.diff')
    delivery = json.loads(get(tar, 'delivery.json'))
    assert delivery['version'] == 'v22'
    assert json.loads(get(tar, 'runs.json'))['runs'][0]['gds_bytes'] == 10
    usage = json.loads(get(tar, 'usage.json'))
    assert usage['totals']['requests'] == 5
    assert {(g['owner'], g['requests']) for g in usage['groups']} == {('dev', 2), ('developer', 3)}
    transcript = get(tar, 'transcript/.claude/projects/p/1.jsonl')
    assert 'I will edit the harness' in transcript and '/workspace/harness/x' in transcript
    assert 'TOOL-RESULT-BYTES' not in transcript


def test_parts_are_separate(tmp_path):
    (tmp_path / 'a').mkdir()
    (tmp_path / 'b').mkdir()
    core, process = run(fixture(tmp_path / 'a'), 'core'), run(fixture(tmp_path / 'b'), 'process')
    assert not [n for n in core.getnames() if n.startswith(('transcript/', 'workspace/'))]
    assert not [n for n in process.getnames() if n in ('delivery.json', 'ledger.jsonl')]


def test_chunks_rejoin(tmp_path):
    B = fixture(tmp_path)
    out = subprocess.run([sys.executable, '-B', str(SCRIPT), str(B), 'all', '--chunk=200'],
                         capture_output=True, check=True)
    lines = out.stdout.decode().splitlines()
    assert lines[0].startswith('#SHA256 ') and lines[1].startswith('#CHUNK 1/')
    body = ''.join(l for l in lines if not l.startswith('#'))
    data = base64.b64decode(body)
    assert hashlib.sha256(data).hexdigest() == lines[0].split()[1]


def test_rejects_incomplete_run(tmp_path):
    B = fixture(tmp_path)
    (B / 'dev-launch').rename(B / 'elsewhere')
    with pytest.raises(subprocess.CalledProcessError):
        subprocess.run([sys.executable, '-B', str(SCRIPT), str(B), 'core'],
                       capture_output=True, check=True)
