"""Compare complete results --list invocations on the same generated history."""
import json
import os
from pathlib import Path
import statistics
import subprocess
import sys
import tarfile
import tempfile
import time

REF_DEFAULT = Path('/home/wabiwabi/silicon-notebook/harness-builder')
REF_SRC = (REF_DEFAULT if REF_DEFAULT.exists() else Path(__file__).resolve().parents[1]) / 'src'
sys.path.insert(0, str(REF_SRC))
from harness_builder.ledger import _canonical, _entry_hash


def generate(root, count):
    ledger = root / '.hb/experiments/000001/state/ledger'
    ledger.mkdir(parents=True, exist_ok=True)
    (ledger / 'lock').touch()
    prev = ''
    with (ledger / 'ledger.jsonl').open('w', encoding='utf-8') as stream:
        for seq in range(count):
            kind, data = 'run_finished', {'task': str(seq), 'score': 0.125, 'cost': 1e-7}
            if seq == 0:
                kind, data = 'experiment_started', {'experiment': {'id': '000001'}, 'deadline': 1}
            elif seq == count - 1:
                kind, data = 'workflow_finished', {'reached': True}
            row = dict(seq=seq, time='2026-12-21T00:00:00+00:00', kind=kind, data=data, prev=prev)
            prev = row['hash'] = _entry_hash(row)
            stream.write(_canonical(row) + '\n')
    (ledger / 'head.json').write_text(_canonical(dict(count=count, hash=prev)))


def resolve_binary(target, root):
    path = Path(target).resolve()
    if path.suffix in ('.gz', '.tgz') or str(path).endswith('.tar.gz'):
        with tarfile.open(path) as tar:
            tar.extractall(root / 'bin', filter='data')
        binary, = (root / 'bin').glob('*/hb-host')
        return binary
    return path


def compare(target, root):
    binary = resolve_binary(target, root)
    py_env = dict(HOME=str(root), PATH=os.defpath, PYTHONPATH=str(REF_SRC))
    go_env = dict(HOME=str(root), PATH=os.defpath)
    commands = {
        'go': ([str(binary), '--json', 'results', '--list'], go_env),
        'python': ([sys.executable, '-B', '-X', 'utf8', '-m', 'harness_builder', '--json', 'results', '--list'], py_env),
    }
    for count in (2, 50000):
        generate(root, count)
        times = {key: [] for key in commands}
        expected = None
        for i in range(8):
            for key in list(commands)[::1 if i % 2 else -1]:
                cmd, env = commands[key]
                start = time.perf_counter()
                raw = subprocess.check_output(cmd, cwd=root, env=env, timeout=120)
                elapsed = (time.perf_counter() - start) * 1000
                data = json.loads(raw)
                if expected is None:
                    expected = data
                if data != expected:
                    raise RuntimeError(f'experiment lists differ: {data!r} != {expected!r}')
                if i:
                    times[key].append(elapsed)
        print(count, 'records, median ms:', {k: round(statistics.median(v), 2) for k, v in times.items()})


if __name__ == '__main__':
    with tempfile.TemporaryDirectory() as tmp:
        compare(sys.argv[1], Path(tmp))
