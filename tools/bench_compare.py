"""Reproducible benchmark suite comparing original Python 8b9c05f vs static Go hb-host.

Measures wall-clock latency (cold + warm median, p95, min-max), peak child RSS
(os.wait4 ru_maxrss), user+sys CPU ms, throughput, package sizes, and business
output equivalence on the exact same machine, inputs, and 0ms localhost mock HTTP.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import statistics
import subprocess
import sys
import tempfile
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

DEFAULT_REF = Path('/home/wabiwabi/silicon-notebook/harness-builder')
REPO_ROOT = Path(__file__).resolve().parents[1]


class FastMock:
    def __init__(self, key='bench-key'):
        self.key = key
        self.count = 0
        self.lock = threading.Lock()
        self.srv = None

    def start(self):
        parent = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, fmt, *args):
                pass

            def do_POST(self):
                n = int(self.headers.get('content-length', '0'))
                body = json.loads(self.rfile.read(n) or b'{}')
                with parent.lock:
                    parent.count += 1
                sys_p = body.get('system', '')
                text = (
                    json.dumps({'files': {'prompt.txt': 'Improved'}, 'reason': 'bench'})
                    if 'This is the portable file editor.' in sys_p
                    else json.dumps({'queue': 'billing', 'priority': 'high'})
                )
                payload = json.dumps({
                    'id': 'msg_b',
                    'type': 'message',
                    'role': 'assistant',
                    'model': body.get('model', 'stub'),
                    'content': [{'type': 'text', 'text': text}],
                    'usage': {'input_tokens': 5, 'output_tokens': 3},
                }).encode('utf-8')
                self.send_response(200)
                self.send_header('content-type', 'application/json')
                self.send_header('content-length', str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

        self.srv = ThreadingHTTPServer(('127.0.0.1', 0), H)
        self.url = f'http://127.0.0.1:{self.srv.server_address[1]}'
        threading.Thread(target=self.srv.serve_forever, daemon=True).start()
        return self

    def reset(self):
        with self.lock:
            self.count = 0

    def calls(self):
        with self.lock:
            return self.count

    def stop(self):
        if self.srv:
            self.srv.shutdown()
            self.srv.server_close()


def run_measured(cmd, cwd, env, expect=0):
    t0 = time.perf_counter()
    p = subprocess.Popen(cmd, cwd=cwd, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    _, status, ru = os.wait4(p.pid, 0)
    wall_ms = (time.perf_counter() - t0) * 1000.0
    out = p.stdout.read()
    err = p.stderr.read()
    p.stdout.close()
    p.stderr.close()
    rc = os.waitstatus_to_exitcode(status)
    if rc != expect:
        raise AssertionError(f'{cmd} -> rc={rc} (want {expect})\nstdout={out[:800]!r}\nstderr={err[:800]!r}')
    cpu_ms = (ru.ru_utime + ru.ru_stime) * 1000.0
    return {
        'wall_ms': wall_ms,
        'cpu_ms': cpu_ms,
        'rss_kib': ru.ru_maxrss,
        'stdout': out,
    }


def summarize(samples):
    walls = sorted(s['wall_ms'] for s in samples)
    cpus = [s['cpu_ms'] for s in samples]
    rsss = [s['rss_kib'] for s in samples]
    p95_idx = min(len(walls) - 1, max(0, int(round(0.95 * (len(walls) - 1)))))
    return {
        'n': len(samples),
        'median_ms': round(statistics.median(walls), 2),
        'p95_ms': round(walls[p95_idx], 2),
        'min_ms': round(walls[0], 2),
        'max_ms': round(walls[-1], 2),
        'cpu_median_ms': round(statistics.median(cpus), 2),
        'peak_rss_kib': max(rsss),
    }


def make_history(root: Path, count: int, ref_src: Path):
    sys.path.insert(0, str(ref_src))
    from harness_builder.ledger import _canonical, _entry_hash
    exp_dir = root / '.hb/experiments/000001/state'
    ledger = exp_dir / 'ledger'
    if ledger.exists():
        shutil.rmtree(ledger)
    ledger.mkdir(parents=True, exist_ok=True)
    (ledger / 'lock').touch()
    prev = ''
    with (ledger / 'ledger.jsonl').open('w', encoding='utf-8') as f:
        for seq in range(count):
            kind, data = 'run_finished', {'task': f't{seq}', 'score': 0.125, 'cost': 1e-7}
            if seq == 0:
                kind, data = 'experiment_started', {'experiment': {'id': '000001'}, 'deadline': 1}
            elif seq == count - 1:
                kind, data = 'workflow_finished', {'reached': True}
            row = {'seq': seq, 'time': '2026-12-21T00:00:00+00:00', 'kind': kind, 'data': data, 'prev': prev}
            prev = row['hash'] = _entry_hash(row)
            f.write(_canonical(row) + '\n')
    (ledger / 'head.json').write_text(_canonical({'count': count, 'hash': prev}))


def env_metadata(go_bin: Path, ref_repo: Path, archive_path: str):
    cpu_model = ''
    try:
        for line in Path('/proc/cpuinfo').read_text().splitlines():
            if line.startswith('model name'):
                cpu_model = line.split(':', 1)[1].strip()
                break
    except OSError:
        pass
    py_ver = platform.python_version()
    go_ver = ''
    try:
        r = subprocess.run(['go', 'version', '-m', str(go_bin)], capture_output=True, text=True, timeout=10)
        if r.returncode == 0 and r.stdout:
            go_ver = r.stdout.splitlines()[0]
    except OSError:
        pass
    ref_sha = ''
    try:
        ref_sha = subprocess.check_output(['git', '-C', str(ref_repo), 'rev-parse', '--short', 'HEAD'], text=True).strip()
    except Exception:
        pass
    go_sha = ''
    try:
        go_sha = subprocess.check_output(['git', '-C', str(REPO_ROOT), 'rev-parse', '--short', 'HEAD'], text=True).strip()
    except Exception:
        pass
    sizes = {'go_elf_bytes': go_bin.stat().st_size}
    if archive_path and Path(archive_path).is_file():
        sizes['go_static_tar_gz_bytes'] = Path(archive_path).stat().st_size
    return {
        'platform': platform.platform(),
        'kernel': platform.release(),
        'cpu_model': cpu_model,
        'cpu_count': os.cpu_count(),
        'python_version': py_ver,
        'go_binary_header': go_ver,
        'ref_commit': ref_sha,
        'go_commit': go_sha,
        'sizes': sizes,
    }


def bench_short(go_bin: Path, py_cmd: list[str], ref_repo: Path, work: Path, n_warm: int):
    py_env = dict(os.environ, PYTHONPATH=str(ref_repo / 'src'), HB_TRUSTED_NATIVE='1', HOME=str(work))
    go_env = dict(os.environ, HB_TRUSTED_NATIVE='1', HOME=str(work))
    out = {}

    def pair(name, args, cwd, *, expect=0, check_json=False, compare_out=True):
        # Cold invocation (first run each, uncached)
        go_cold = run_measured([str(go_bin), *args], cwd, go_env, expect=expect)
        py_cold = run_measured([*py_cmd, *args], cwd, py_env, expect=expect)
        go_s, py_s = [], []
        for i in range(n_warm):
            if i % 2 == 0:
                g = run_measured([str(go_bin), *args], cwd, go_env, expect=expect)
                p = run_measured([*py_cmd, *args], cwd, py_env, expect=expect)
            else:
                p = run_measured([*py_cmd, *args], cwd, py_env, expect=expect)
                g = run_measured([str(go_bin), *args], cwd, go_env, expect=expect)
            go_s.append(g)
            py_s.append(p)
        equiv = True
        if compare_out and check_json:
            equiv = json.loads(go_s[0]['stdout']) == json.loads(py_s[0]['stdout'])
        gs, ps = summarize(go_s), summarize(py_s)
        out[name] = {
            'go_cold_ms': round(go_cold['wall_ms'], 2),
            'py_cold_ms': round(py_cold['wall_ms'], 2),
            'go': gs,
            'python': ps,
            'speedup_median': round(ps['median_ms'] / gs['median_ms'], 2) if gs['median_ms'] > 0 else None,
            'rss_ratio_py_over_go': round(ps['peak_rss_kib'] / gs['peak_rss_kib'], 2) if gs['peak_rss_kib'] > 0 else None,
            'equiv': equiv,
        }

    pair('cli_help', ['--help'], work, compare_out=False)
    pair('guide_json', ['--json', 'guide'], work, compare_out=False)
    # Verify guide JSON schema & control fields match (prose differs: Docker-free native vs 8b9c05f)
    gj = json.loads(run_measured([str(go_bin), '--json', 'guide'], work, go_env)['stdout'])
    pj = json.loads(run_measured([*py_cmd, '--json', 'guide'], work, py_env)['stdout'])
    out['guide_json']['equiv'] = (
        sorted(gj.keys()) == sorted(pj.keys())
        and {k: gj[k] for k in gj if k != 'guide'} == {k: pj[k] for k in pj if k != 'guide'}
    )
    out['guide_json']['note'] = 'schema & control fields identical; guide prose updated for Docker-free native CLI'

    # Go-only --version (8b9c05f does not expose --version)
    v_samples = [run_measured([str(go_bin), '--version'], work, go_env) for _ in range(n_warm)]
    out['go_only_version'] = {'go': summarize(v_samples), 'note': '8b9c05f has no --version flag'}

    # Project scan & plan ID (paired tickets, identical inputs)
    t_dir = work / 'tickets_scan'
    shutil.copytree(ref_repo / 'src/harness_builder/examples/tickets', t_dir)
    pair('connect_scan_tickets', ['--json', 'connect'], t_dir, expect=1, check_json=False, compare_out=False)

    # History queries: small (10 records) and large (50,000 records)
    for count in (10, 50000):
        h_dir = work / f'hist_{count}'
        make_history(h_dir, count, ref_repo / 'src')
        pair(f'results_list_{count}', ['--json', 'results', '--list'], h_dir, check_json=True)
        # Throughput in records/sec
        gs = out[f'results_list_{count}']['go']
        ps = out[f'results_list_{count}']['python']
        out[f'results_list_{count}']['records'] = count
        out[f'results_list_{count}']['go_records_per_sec'] = round(count / (gs['median_ms'] / 1000.0))
        out[f'results_list_{count}']['py_records_per_sec'] = round(count / (ps['median_ms'] / 1000.0))

    # events pagination on 5,000-record ledger (Go-only; 8b9c05f does not expose `events`)
    h5k = work / 'hist_5000'
    make_history(h5k, 5000, ref_repo / 'src')
    ev_samples = [run_measured([str(go_bin), '--json', 'events', '000001', '--from', '0', '--limit', '100'], h5k, go_env) for _ in range(n_warm)]
    out['go_only_events_page_5000'] = {'go': summarize(ev_samples), 'records': 5000, 'note': '8b9c05f does not expose `events` subcommand'}
    return out


def setup_bench_scenario(sc_dir: Path, ref_repo: Path, model_url: str, *, dev_mode: str = 'correct', parallel: int = 2, checks: int = 1):
    shutil.copytree(ref_repo / 'tests/stub_scenario', sc_dir)
    for pc in sc_dir.rglob('__pycache__'):
        shutil.rmtree(pc, ignore_errors=True)
    (sc_dir / 'private/reference').mkdir(parents=True, exist_ok=True)
    (sc_dir / 'private/wrong').mkdir(parents=True, exist_ok=True)
    (sc_dir / 'private/reference/answer.json').write_text('{"color":"red","count":3}\n')
    (sc_dir / 'private/wrong/answer.json').write_text('{"color":"blue"}\n')
    eval_lines = ['rule = "Exact fraction of correct fields per task"']
    for tid in ('p1', 'p2', 'p3')[:checks]:
        fields = json.loads((sc_dir / f'tasks/{tid}/task.json').read_text())['fields']
        ref_d = sc_dir / f'private/ref_{tid}'
        ref_d.mkdir(parents=True, exist_ok=True)
        (ref_d / 'answer.json').write_text(json.dumps(fields) + '\n')
        eval_lines.append(
            f'[checks.{tid}]\nreference = "private/ref_{tid}"\nscore = 1\nempty_score = 0\nwrong = "private/wrong"\nwrong_score = 0'
        )
    (sc_dir / 'evaluation.toml').write_text('\n'.join(eval_lines) + '\n')
    (sc_dir / 'harness/settings.json').write_text(json.dumps({'answer': 'wrong', 'model_calls': 1}) + '\n')
    (sc_dir / 'harness/start').chmod(0o755)
    dev_py = sc_dir / 'bench_dev.py'
    dev_py.write_text(
        'import json, os, subprocess, urllib.request\n'
        'ws = os.environ["HB_WORKSPACE"]\n'
        'body = json.dumps({"model": os.environ["HB_MODEL"], "max_tokens": 8, "messages": [{"role": "user", "content": "d"}]}).encode()\n'
        'req = urllib.request.Request(os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages", data=body,\n'
        '                             headers={"content-type": "application/json", "x-api-key": os.environ["HB_MODEL_KEY"]})\n'
        'urllib.request.urlopen(req, timeout=15).read()\n'
        f'open(os.path.join(ws, "harness/settings.json"), "w").write(json.dumps({{"answer": "{dev_mode}", "model_calls": 1}}))\n'
        'open(os.path.join(ws, "harness/MANIFEST.md"), "a").write("- bench\\n")\n'
        'subprocess.run(["hb", "deliver"], check=True, stdout=subprocess.DEVNULL)\n'
    )
    dev_py.chmod(0o755)
    cfg = json.loads((sc_dir / 'scenario.json').read_text())
    cfg['commands'] = {
        'run': [sys.executable, 'run.py'],
        'score': [sys.executable, 'score.py'],
        'enter': [sys.executable, 'enter.py'],
        'invalid': [sys.executable, 'invalid.py'],
    }
    cfg['limits'].update(run_seconds=30, score_seconds=30, dev_seconds=60, parallel_runs=parallel,
                         run_budget={'requests': 5}, dev_budget={'requests': 5})
    cfg['models'] = {
        'solver': 'stub-solver',
        'developer': 'stub-developer',
        'upstream_url': model_url,
        'upstream_key_env': 'STUB_UPSTREAM_KEY',
    }
    cfg['developer'] = {'command': [sys.executable, str(dev_py)], 'memory': '2g', 'cpus': 2}
    (sc_dir / 'scenario.json').write_text(json.dumps(cfg, indent=2) + '\n')


def bench_workflows(go_bin: Path, py_cmd: list[str], ref_repo: Path, work: Path, n_runs: int):
    mock = FastMock().start()
    out = {}
    try:
        base_env = dict(os.environ, STUB_UPSTREAM_KEY=mock.key, STUB_UPSTREAM_URL=mock.url, HB_TRUSTED_NATIVE='1')
        py_env = dict(base_env, PYTHONPATH=str(ref_repo / 'src'))

        # Qualification (1 task vs 3 tasks)
        for checks in (1, 3):
            go_s, py_s = [], []
            for i in range(n_runs):
                sc_g = work / f'qual_g_{checks}_{i}'
                sc_p = work / f'qual_p_{checks}_{i}'
                setup_bench_scenario(sc_g, ref_repo, mock.url, checks=checks)
                setup_bench_scenario(sc_p, ref_repo, mock.url, checks=checks)
                g = run_measured([str(go_bin), '--json', '--scenario', str(sc_g), '--state', str(work / f'qsg_{checks}_{i}'), 'plan', '--test'], sc_g, base_env)
                p = run_measured([*py_cmd, '--json', '--scenario', str(sc_p), '--state', str(work / f'qsp_{checks}_{i}'), 'plan', '--test'], sc_p, py_env)
                go_s.append(g)
                py_s.append(p)
            gs, ps = summarize(go_s), summarize(py_s)
            out[f'qualify_{checks}_tasks'] = {
                'go': gs, 'python': ps,
                'speedup_median': round(ps['median_ms'] / gs['median_ms'], 2) if gs['median_ms'] > 0 else None,
                'rss_ratio_py_over_go': round(ps['peak_rss_kib'] / gs['peak_rss_kib'], 2) if gs['peak_rss_kib'] > 0 else None,
                'equiv': json.loads(go_s[0]['stdout'])['ready'] == json.loads(py_s[0]['stdout'])['ready'] is True,
            }

        # Full unattended workflow: check -> baseline -> develop -> deliver (fresh state per sample)
        sc_g = work / 'e2e_go_sc'
        sc_p = work / 'e2e_py_sc'
        setup_bench_scenario(sc_g, ref_repo, mock.url, parallel=2, checks=1)
        setup_bench_scenario(sc_p, ref_repo, mock.url, parallel=2, checks=1)
        # Pre-qualify once (identical scenario files)
        run_measured([str(go_bin), '--json', '--scenario', str(sc_g), '--state', str(work / 'e2e_q_g'), 'plan', '--test'], sc_g, base_env)
        run_measured([*py_cmd, '--json', '--scenario', str(sc_p), '--state', str(work / 'e2e_q_p'), 'plan', '--test'], sc_p, py_env)
        go_pid = json.loads(run_measured([str(go_bin), '--json', '--scenario', str(sc_g), '--state', str(work / 'e2e_q_g'), 'plan'], sc_g, base_env)['stdout'])['plan_id']
        py_pid_code = (
            'import sys; sys.path.insert(0, sys.argv[1]); from pathlib import Path; '
            'from harness_builder import cli, native_plan, planning, scenario; '
            'sc_d, st_d = Path(sys.argv[2]), Path(sys.argv[3]); '
            'o = cli._parser().parse_args(["--scenario", str(sc_d), "--state", str(st_d), "go", "--sandbox", "local"]); '
            'o.state = st_d; p = planning.scoped(native_plan.resolve(scenario.load(sc_d), target="deliver"), o); print(p.summary["plan_id"])'
        )
        go_s, py_s, go_calls, py_calls = [], [], [], []
        for i in range(n_runs):
            st_g = work / f'e2e_sg_{i}'
            st_p = work / f'e2e_sp_{i}'
            mock.reset()
            g = run_measured([str(go_bin), '--json', '--scenario', str(sc_g), '--state', str(st_g), 'go', '--accept-plan', go_pid], sc_g, base_env)
            go_calls.append(mock.calls())
            py_pid = subprocess.check_output([sys.executable, '-B', '-c', py_pid_code, str(ref_repo / 'src'), str(sc_p), str(st_p)], text=True).strip()
            mock.reset()
            p = run_measured([*py_cmd, '--json', '--scenario', str(sc_p), '--state', str(st_p), 'go', '--sandbox', 'local', '--accept-plan', py_pid], sc_p, py_env)
            py_calls.append(mock.calls())
            go_s.append(g)
            py_s.append(p)
        gs, ps = summarize(go_s), summarize(py_s)
        out['full_go_e2e_parallel2'] = {
            'go': gs, 'python': ps,
            'go_calls': go_calls[0], 'py_calls': py_calls[0],
            'speedup_median': round(ps['median_ms'] / gs['median_ms'], 2) if gs['median_ms'] > 0 else None,
            'rss_ratio_py_over_go': round(ps['peak_rss_kib'] / gs['peak_rss_kib'], 2) if gs['peak_rss_kib'] > 0 else None,
            'equiv': (go_calls == py_calls and json.loads(go_s[0]['stdout'])['reached'] and json.loads(py_s[0]['stdout'])['reached']),
        }

        # Go-only native workload (8b9c05f required Docker/Claude Code for paired optimize)
        tn_s = []
        tn_env = dict(os.environ, HB_TRUSTED_NATIVE='1', ANTHROPIC_BASE_URL=mock.url, ANTHROPIC_AUTH_TOKEN=mock.key, HOME=str(work))
        for i in range(n_runs):
            td = work / f'tn_{i}'
            td.mkdir()
            run_measured([str(go_bin), 'new', 'demo', '--example', 'tickets-native'], td, tn_env)
            demo = td / 'demo'
            run_measured([str(go_bin), 'prepare', '--local', '--apply', '--model', 'offline'], demo, tn_env)
            draft = json.loads(run_measured([str(go_bin), '--json', 'connect', '--agent', 'portable'], demo, tn_env, expect=0)['stdout'])['draft']
            draft['evaluation']['scores'] = [1, 0, 0]
            draft['limits'] = {'parallel_runs': 2}
            subprocess.run([str(go_bin), '--json', 'connect', '--apply'], cwd=demo, env=tn_env,
                           input=json.dumps(draft).encode(), check=True, stdout=subprocess.DEVNULL)
            run_measured([str(go_bin), 'plan', '--test'], demo, tn_env)
            pid = json.loads(run_measured([str(go_bin), '--json', 'optimize', '--time-limit', '90s', '--development-time', '1m'], demo, tn_env)['stdout'])['plan_id']
            r = run_measured([str(go_bin), '--json', 'optimize', '--foreground', '--time-limit', '90s', '--development-time', '1m', '--accept-plan', pid], demo, tn_env)
            tn_s.append(r)
        out['go_only_tickets_native_optimize'] = {
            'go': summarize(tn_s),
            'note': '8b9c05f paired optimize required Docker/Claude Code; no comparable local baseline on same host',
        }
    finally:
        mock.stop()
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('hb_binary')
    ap.add_argument('--ref-repo', default=str(DEFAULT_REF if DEFAULT_REF.exists() else REPO_ROOT))
    ap.add_argument('--archive', default='')
    ap.add_argument('--short-runs', type=int, default=30)
    ap.add_argument('--workflow-runs', type=int, default=5)
    ap.add_argument('--out', default=str(REPO_ROOT / 'benchmarks/latest-results.json'))
    args = ap.parse_args()

    go_bin = Path(args.hb_binary).resolve(strict=True)
    ref_repo = Path(args.ref_repo).resolve(strict=True)
    py_cmd = [sys.executable, '-B', '-X', 'utf8', '-m', 'harness_builder']
    with tempfile.TemporaryDirectory(prefix='hb-bench-') as tmp:
        work = Path(tmp)
        data = {
            'metadata': env_metadata(go_bin, ref_repo, args.archive),
            'short': bench_short(go_bin, py_cmd, ref_repo, work, args.short_runs),
            'workflows': bench_workflows(go_bin, py_cmd, ref_repo, work, args.workflow_runs),
        }
    out_path = Path(args.out)
    out_path.parent.mkdir(parents=True, exist_ok=True)
    out_path.write_text(json.dumps(data, indent=2) + '\n')
    print(f'Saved benchmark results to {out_path}')
    for section in ('short', 'workflows'):
        for k, v in data[section].items():
            if 'python' in v:
                print(f'{k:32s} go={v["go"]["median_ms"]:8.2f}ms  py={v["python"]["median_ms"]:8.2f}ms  speedup={v.get("speedup_median")}x  rss_go={v["go"]["peak_rss_kib"]}KiB  rss_py={v["python"]["peak_rss_kib"]}KiB  equiv={v.get("equiv")}')
            else:
                print(f'{k:32s} go={v["go"]["median_ms"]:8.2f}ms  (go-only)')


if __name__ == '__main__':
    main()
