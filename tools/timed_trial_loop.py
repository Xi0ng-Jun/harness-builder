"""Repeat the timed_intake upstream-deadline boundary against one hb-host binary.

Usage: python3 tools/timed_trial_loop.py HB_HOST [RUNS]

Each run creates a fresh tickets-native project, sets the project deadline to
now+3s, holds the solver's model call open until the client disconnects and
accepts a single trial. Every run must exit 124/TIME_LIMIT after the deadline,
cancel the upstream call, leave exactly one request and one exposure record and
leave no hb-host processes behind. Raw per-run results are printed as JSON.
"""
import json
import os
import shutil
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'tests'))
from stub_model import StubModel


def leftovers(binary):
    out = subprocess.run(['ps', '-eo', 'pid,ppid,stat,args'], capture_output=True, text=True).stdout
    return [line for line in out.splitlines() if str(binary) in line]


def once(source, index):
    root = Path(tempfile.mkdtemp(prefix=f'hb-e1-{index:02d}-'))
    binary = Path(shutil.copy2(source, root / 'hb-host'))
    env = dict(PATH='/no-tools', HOME=str(root), HB_TRUSTED_NATIVE='1', ANTHROPIC_AUTH_TOKEN='private-canary')
    work = root

    def cli(*args, data=None, code=None):
        run = subprocess.run([binary, '--json', *args], cwd=work, env=env, capture_output=True,
                             input=json.dumps(data).encode() if data else b'', timeout=60)
        if code is not None:
            assert run.returncode == code, (args, run.returncode, run.stdout[:1000], run.stderr[:500])
        return run.returncode, json.loads(run.stdout)

    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    try:
        cli('new', 'timed', '--example', 'tickets-native', code=0)
        work = root / 'timed'
        cli('prepare', '--local', '--apply', '--model', 'offline', code=0)
        draft = cli('connect', '--agent', 'portable', code=0)[1]['draft']
        draft['evaluation']['scores'] = [1.0, 0, 0.0]
        cli('connect', '--apply', data=draft, code=0)
        cli('plan', '--test', code=0)
        config = work / 'project.toml'
        contents = config.read_text()
        stub.wait_for_disconnect = threading.Event()
        stop = int(time.time()) + 3
        config.write_text(f'deadline = {stop}\n' + contents)
        plan_id = cli('try', 'D01', code=1)[1]['plan_id']
        cut = []
        watcher = threading.Thread(target=lambda: stub.wait_for_disconnect.wait(30) and cut.append(time.time()),
                                   daemon=True)
        watcher.start()
        started = time.time()
        code, row = cli('try', 'D01', '--accept-plan', plan_id)
        finished = time.time()
        disconnected = stub.wait_for_disconnect.wait(1)
        exposure = work / '.hb/exposures.jsonl'
        records = exposure.read_text().splitlines() if exposure.exists() else []
        time.sleep(0.2)
        result = dict(run=index, exit=code, issue=(row.get('issues') or [{}])[0].get('code'),
                      next_action=row.get('next_action'), requests=len(stub.received),
                      exposures=len(records), exposed=[json.loads(r)['source'] for r in records],
                      disconnected=disconnected, after_deadline=round(finished - stop, 3),
                      upstream_cut_after_deadline=round(cut[0] - stop, 3) if cut else None,
                      seconds=round(finished - started, 3), leftover=leftovers(root))
        result['ok'] = (code == 124 and result['issue'] == 'TIME_LIMIT' and result['next_action'] == 'review_budget'
                        and result['requests'] == 1 and result['exposures'] == 1 and disconnected
                        and 0 <= result['after_deadline'] < 3 and not result['leftover'])
        return result
    finally:
        stub.stop()
        shutil.rmtree(root, ignore_errors=True)


def main():
    source, runs = Path(sys.argv[1]).resolve(), int(sys.argv[2]) if len(sys.argv) > 2 else 20
    results = []
    for i in range(1, runs + 1):
        result = once(source, i)
        results.append(result)
        print(json.dumps(result, ensure_ascii=False), flush=True)
    bad = [r['run'] for r in results if not r['ok']]
    print(f'SUMMARY: {runs - len(bad)}/{runs} ok; exit codes {sorted({r["exit"] for r in results})}; failed runs {bad}')
    return 1 if bad else 0


if __name__ == '__main__':
    sys.exit(main())
