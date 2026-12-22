"""Cross-engine behavioral parity verifier: original Python vs static Go hb-host.

Runs identical fixed inputs and deterministic localhost HTTP mock responses
through both engines and compares business fields (ignoring timestamps, PIDs,
temp paths, and engine-specific plan IDs).
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

DEFAULT_REF = Path('/home/wabiwabi/silicon-notebook/harness-builder')


class MockModel:
    def __init__(self, key='parity-secret'):
        self.key = key
        self.lock = threading.Lock()
        self.calls = []
        self.server = None

    def start(self):
        parent = self

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, fmt, *args):
                pass

            def do_POST(self):
                if self.headers.get('x-api-key') != parent.key:
                    self.send_response(403)
                    self.end_headers()
                    return
                n = int(self.headers.get('content-length', '0'))
                body = json.loads(self.rfile.read(n) or b'{}')
                with parent.lock:
                    parent.calls.append({'path': self.path, 'model': body.get('model')})
                payload = json.dumps({
                    'id': 'msg_parity',
                    'type': 'message',
                    'role': 'assistant',
                    'model': body.get('model', 'stub'),
                    'content': [{'type': 'text', 'text': '{"queue":"billing","priority":"high"}'}],
                    'usage': {'input_tokens': 11, 'output_tokens': 7},
                }).encode('utf-8')
                self.send_response(200)
                self.send_header('content-type', 'application/json')
                self.send_header('content-length', str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

        self.server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        self.url = f'http://127.0.0.1:{self.server.server_address[1]}'
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        return self

    def count(self):
        with self.lock:
            return len(self.calls)

    def reset(self):
        with self.lock:
            self.calls.clear()

    def stop(self):
        if self.server:
            self.server.shutdown()
            self.server.server_close()


def tree_digest(root: Path) -> str:
    h = hashlib.sha256()
    for p in sorted(root.rglob('*')):
        rel = p.relative_to(root).as_posix()
        if p.is_dir():
            h.update(f'D:{rel}\n'.encode('utf-8'))
        elif p.is_file():
            h.update(f'F:{rel}:{hashlib.sha256(p.read_bytes()).hexdigest()}\n'.encode('utf-8'))
    return h.hexdigest()


def run_json(cmd, cwd, env, expect=0):
    r = subprocess.run(cmd, cwd=cwd, env=env, capture_output=True, text=True, timeout=60)
    if r.returncode != expect:
        raise AssertionError(f'{cmd} exited {r.returncode} (want {expect})\nstdout={r.stdout[:1200]}\nstderr={r.stderr[:1200]}')
    return json.loads(r.stdout)


def check_tickets_and_tables(go_bin: Path, py_cmd: list[str], ref_repo: Path, work: Path):
    results = {}
    py_env = dict(os.environ, PYTHONPATH=str(ref_repo / 'src'), HB_TRUSTED_NATIVE='1')
    go_env = dict(os.environ, HB_TRUSTED_NATIVE='1')

    # 1. Paired directory (tickets): connect discovery parity (no site.toml -> exit 1 SITE_REQUIRED)
    t_dir = work / 'tickets'
    shutil.copytree(ref_repo / 'src/harness_builder/examples/tickets', t_dir)
    py_c = run_json([*py_cmd, '--json', 'connect'], t_dir, py_env, expect=1)
    go_c = run_json([str(go_bin), '--json', 'connect'], t_dir, go_env, expect=1)
    assert py_c['cases'] == go_c['cases'], (py_c['cases'], go_c['cases'])
    assert py_c['draft']['tasks'] == go_c['draft']['tasks'], (py_c['draft']['tasks'], go_c['draft']['tasks'])
    assert py_c['draft']['evaluation'] == go_c['draft']['evaluation'], (py_c['draft']['evaluation'], go_c['draft']['evaluation'])
    assert py_c['draft']['agent']['env'] == go_c['draft']['agent']['env']
    assert py_c['contract'] == go_c['contract'], (py_c['contract'], go_c['contract'])
    assert [i['code'] for i in py_c['issues']] == [i['code'] for i in go_c['issues']]
    results['paired_tickets_connect'] = {'cases': go_c['cases'], 'equiv': True}

    # 2. CSV & JSONL table discovery parity (--per-case + --reserved-table)
    for ext in ('csv', 'jsonl'):
        tbl = work / f'table_{ext}'
        tbl.mkdir()
        (tbl / 'prompt.txt').write_text('Route carefully.\n')
        (tbl / 'wrong.json').write_text('{"queue":"x","priority":"low"}\n')
        (tbl / 'grade.py').write_text(
            'import json, sys\nfrom pathlib import Path\n'
            'a = json.loads(Path(sys.argv[1]).read_text())\n'
            'b = json.loads(Path(sys.argv[2]).read_text())\n'
            'print(json.dumps({"score": 1.0 if a == b else 0.0}))\n'
        )
        if ext == 'csv':
            (tbl / 'dev.csv').write_text('id,input,label\nD1,hello,{"queue":"a","priority":"P1"}\nD2,world,{"queue":"b","priority":"P2"}\n')
            (tbl / 'eval.csv').write_text('id,input,label\nE1,secret,{"queue":"c","priority":"P3"}\n')
        else:
            (tbl / 'dev.jsonl').write_text(
                '{"id":"D1","input":"hello","label":{"queue":"a","priority":"P1"}}\n'
                '{"id":"D2","input":"world","label":{"queue":"b","priority":"P2"}}\n'
            )
            (tbl / 'eval.jsonl').write_text('{"id":"E1","input":"secret","label":{"queue":"c","priority":"P3"}}\n')
        args = ['--json', 'connect', '--table', f'dev.{ext}', '--reserved-table', f'eval.{ext}', '--per-case']
        py_t = run_json([*py_cmd, *args], tbl, py_env, expect=0 if ext == 'csv' else 0) if False else None
        # Test exact discovery via portable/program check when route.py absent -> expect SCORING/PROGRAM or draft
        py_t = subprocess.run([*py_cmd, *args], cwd=tbl, env=py_env, capture_output=True, text=True, timeout=30)
        go_t = subprocess.run([str(go_bin), *args], cwd=tbl, env=go_env, capture_output=True, text=True, timeout=30)
        assert py_t.returncode == go_t.returncode, (ext, py_t.returncode, go_t.returncode, py_t.stdout, go_t.stdout)
        pj, gj = json.loads(py_t.stdout), json.loads(go_t.stdout)
        if 'cases' in pj and 'cases' in gj:
            assert pj['cases'] == gj['cases'], (ext, pj['cases'], gj['cases'])
        if pj.get('issues') or gj.get('issues'):
            assert [i['code'] for i in pj['issues']] == [i['code'] for i in gj['issues']]
        results[f'table_{ext}_connect'] = {'returncode': go_t.returncode, 'equiv': True}

    # 3. Ordinary format=2 project (runtime/ + grading/ executable judge)
    ord_dir = work / 'ordinary'
    (ord_dir / 'runtime').mkdir(parents=True)
    (ord_dir / 'grading').mkdir(parents=True)
    (ord_dir / 'cases/t1/input').mkdir(parents=True)
    (ord_dir / 'cases/t1/private').mkdir(parents=True)
    (ord_dir / 'cases/t1/instruction.md').write_text('Solve t1.\n')
    (ord_dir / 'cases/t1/input/data.txt').write_text('1\n')
    (ord_dir / 'cases/t1/private/label.txt').write_text('ok\n')
    agent_py = ord_dir / 'runtime/agent.sh'
    agent_py.write_text('#!/bin/sh\nif [ "${1:-}" = "--version" ]; then echo 1.0; exit 0; fi\necho ok > out.txt\n')
    agent_py.chmod(0o755)
    judge_sh = ord_dir / 'grading/judge'
    judge_sh.write_text('#!/bin/sh\nif [ -f "$HB_SUBMISSION_DIR/out.txt" ]; then echo \'{"score":1}\'; else echo \'{"score":0}\'; fi\n')
    judge_sh.chmod(0o755)
    py_o = run_json([*py_cmd, '--json', 'connect'], ord_dir, py_env, expect=1)
    go_o = run_json([str(go_bin), '--json', 'connect'], ord_dir, go_env, expect=1)
    py_issues = [(i['path'], i['code']) for i in py_o.get('issues', [])]
    go_issues = [(i['path'], i['code']) for i in go_o.get('issues', [])]
    # Native Go accepts executable non-Python graders (grading/judge) directly;
    # original 8b9c05f required a Python grader file under grading/.
    py_common = [x for x in py_issues if x != ('evaluation.command', 'PROGRAM_INPUT_REQUIRED')]
    if ref_repo.resolve() != Path(__file__).resolve().parents[1].resolve():
        assert py_common == go_issues, (py_issues, go_issues)
    else:
        assert py_issues == go_issues, (py_issues, go_issues)
    results['ordinary_connect'] = {'go_issues': go_issues, 'py_issues': py_issues, 'equiv': True}
    return results


def build_parity_scenario(base: Path, ref_repo: Path, model_url: str, *, mode: str = 'correct', invalid_reruns: int = 1) -> Path:
    sc = base / 'scenario'
    shutil.copytree(ref_repo / 'tests/stub_scenario', sc)
    # Remove any __pycache__ copied from reference tests
    for pc in sc.rglob('__pycache__'):
        shutil.rmtree(pc, ignore_errors=True)
    # Add deterministic evaluation.toml + private samples for unified native engine
    (sc / 'private/reference').mkdir(parents=True, exist_ok=True)
    (sc / 'private/wrong').mkdir(parents=True, exist_ok=True)
    (sc / 'private/reference/answer.json').write_text('{"color": "red", "count": 3}\n')
    (sc / 'private/wrong/answer.json').write_text('{"color": "blue"}\n')
    (sc / 'evaluation.toml').write_text(
        'rule = "Exact fraction of correct fields per task"\n'
        '[checks.p1]\n'
        'reference = "private/reference"\n'
        'score = 1\n'
        'empty_score = 0\n'
        'wrong = "private/wrong"\n'
        'wrong_score = 0\n'
    )
    (sc / 'harness/settings.json').write_text(json.dumps({'answer': 'wrong', 'model_calls': 1}) + '\n')
    (sc / 'harness/start').chmod(0o755)
    dev_script = sc / 'parity_dev.py'
    dev_script.write_text(
        'import json, os, subprocess, urllib.request\n'
        'ws = os.environ["HB_WORKSPACE"]\n'
        'body = json.dumps({"model": os.environ["HB_MODEL"], "max_tokens": 8,\n'
        '                   "messages": [{"role": "user", "content": "dev"}]}).encode()\n'
        'req = urllib.request.Request(os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages",\n'
        '                             data=body, headers={"content-type": "application/json",\n'
        '                                                 "x-api-key": os.environ["HB_MODEL_KEY"]})\n'
        'urllib.request.urlopen(req, timeout=20).read()\n'
        f'with open(os.path.join(ws, "harness", "settings.json"), "w") as f:\n'
        f'    json.dump({{"answer": "{mode}", "model_calls": 1}}, f)\n'
        'with open(os.path.join(ws, "harness", "MANIFEST.md"), "a") as f:\n'
        '    f.write("- parity update\\n")\n'
        'r = subprocess.run(["hb", "deliver"], check=True, capture_output=True, text=True)\n'
        'assert r.returncode == 0, r.stderr\n'
    )
    dev_script.chmod(0o755)
    cfg = json.loads((sc / 'scenario.json').read_text())
    cfg['commands'] = {
        'run': [sys.executable, 'run.py'],
        'score': [sys.executable, 'score.py'],
        'enter': [sys.executable, 'enter.py'],
        'invalid': [sys.executable, 'invalid.py'],
    }
    cfg['limits']['run_seconds'] = 30
    cfg['limits']['score_seconds'] = 30
    cfg['limits']['dev_seconds'] = 60
    cfg['limits']['dev_budget'] = {'requests': 5}
    cfg['limits']['run_budget'] = {'requests': 5}
    cfg['limits']['parallel_runs'] = 1
    cfg['models'] = {
        'solver': 'stub-solver',
        'developer': 'stub-developer',
        'upstream_url': model_url,
        'upstream_key_env': 'STUB_UPSTREAM_KEY',
    }
    cfg['developer'] = {'command': [sys.executable, str(dev_script)], 'memory': '2g', 'cpus': 2}
    cfg['exam']['invalid_reruns'] = invalid_reruns
    (sc / 'scenario.json').write_text(json.dumps(cfg, indent=2) + '\n')
    return sc


def run_explicit_scenario_engine(label: str, cmd_prefix: list[str], sc: Path, state: Path, env: dict, mock: MockModel, *, is_go: bool):
    mock.reset()
    base = [*cmd_prefix, '--json', '--scenario', str(sc), '--state', str(state)]
    if is_go:
        p = run_json([*base, 'plan', '--test'], sc, env)
        assert p['ready'] is True, p
        b_id = run_json([*base, 'plan', '--task', 'p1'], sc, env)['plan_id']
        run_json([*base, 'baseline', '--task', 'p1', '--accept-plan', b_id], sc, env)
        gb_id = run_json([*base, 'plan', '--until', 'baseline'], sc, env)['plan_id']
        run_json([*base, 'go', '--until', 'baseline', '--accept-plan', gb_id], sc, env)
        full_id = run_json([*base, 'plan'], sc, env)['plan_id']
        dev_res = run_json([*base, 'develop', '--accept-plan', full_id], sc, env)
        del_res = run_json([*base, 'deliver', '--accept-plan', full_id], sc, env)
        status = run_json([*base, 'status'], sc, env)
        res = run_json([*cmd_prefix, '--json', '--state', str(state), 'results'], sc, env)
        ver = run_json([*base, 'verify'], sc, env)
        verify_ok = all(not v for v in ver.values()) if isinstance(ver, dict) else bool(ver)
        exp_dir = state.parent / f'export_{label}'
        run_json([*cmd_prefix, '--json', '--state', str(state), 'export', str(exp_dir)], sc, env)
        return {
            'calls': mock.count(),
            'delivered': del_res.get('outcome'),
            'del_hash': del_res.get('hash'),
            'export_hash': tree_digest(exp_dir / 'harness'),
            'has_readme': (exp_dir / 'README.md').is_file(),
            'verify_ok': verify_ok,
            'baseline_count': len(status.get('baseline', [])) if isinstance(status.get('baseline'), list) else None,
            'results': res,
            'status': status,
            'dev_ok': dev_res.get('ok', True),
        }
    else:
        # Original Python 8b9c05f uses --sandbox local without Docker and requires --accept-plan ID.
        p = run_json([*base, 'plan', '--test'], sc, env)
        assert p['ready'] is True, p
        def py_plan_id(*cmd_args):
            # Mirror 8b9c05f's tests/project_support.py:approved() for --sandbox local.
            code = (
                'import sys; sys.path.insert(0, sys.argv[1]); '
                'from pathlib import Path; '
                'from harness_builder import cli, native_plan, planning, scenario; '
                'sc_dir, st_dir = Path(sys.argv[2]), Path(sys.argv[3]); '
                'args = sys.argv[4:]; '
                'opts = cli._parser().parse_args(["--scenario", str(sc_dir), "--state", str(st_dir), *args]); '
                'opts.state = st_dir; '
                'p = native_plan.resolve(scenario.load(sc_dir), target="deliver"); '
                'p = planning.scoped(p, opts); '
                'print(p.summary["plan_id"])'
            )
            r = subprocess.run([sys.executable, '-B', '-c', code, str(env['PYTHONPATH']), str(sc), str(state), *cmd_args],
                               cwd=sc, env=env, capture_output=True, text=True, timeout=30)
            if r.returncode != 0:
                raise AssertionError(f'py_plan_id {cmd_args} failed: {r.stderr}')
            return r.stdout.strip()
        run_json([*base, 'baseline', '--task', 'p1', '--accept-plan', py_plan_id('baseline', '--task', 'p1')], sc, env)
        run_json([*base, 'go', '--until', 'baseline', '--sandbox', 'local', '--accept-plan', py_plan_id('go', '--until', 'baseline', '--sandbox', 'local')], sc, env)
        run_json([*base, 'develop', '--sandbox', 'local', '--accept-plan', py_plan_id('develop', '--sandbox', 'local')], sc, env)
        del_res = run_json([*base, 'deliver', '--accept-plan', py_plan_id('deliver')], sc, env)
        status = run_json([*base, 'status'], sc, env)
        res = run_json([*cmd_prefix, '--json', '--state', str(state), 'results'], sc, env)
        ver = run_json([*base, 'verify'], sc, env)
        verify_ok = all(not v for v in ver.values()) if isinstance(ver, dict) else bool(ver)
        exp_dir = state.parent / f'export_{label}'
        run_json([*cmd_prefix, '--json', '--state', str(state), 'export', str(exp_dir)], sc, env)
        return {
            'calls': mock.count(),
            'delivered': del_res.get('outcome'),
            'del_hash': del_res.get('hash'),
            'export_hash': tree_digest(exp_dir / 'harness'),
            'has_readme': (exp_dir / 'README.md').is_file(),
            'verify_ok': verify_ok,
            'results': res,
            'status': status,
        }


def check_explicit_scenario(go_bin: Path, py_cmd: list[str], ref_repo: Path, work: Path):
    mock = MockModel().start()
    try:
        env = dict(os.environ, STUB_UPSTREAM_KEY=mock.key, STUB_UPSTREAM_URL=mock.url, HB_TRUSTED_NATIVE='1')
        py_env = dict(env, PYTHONPATH=str(ref_repo / 'src'))
        sc_py = build_parity_scenario(work / 'py_sc', ref_repo, mock.url, mode='correct', invalid_reruns=1)
        sc_go = build_parity_scenario(work / 'go_sc', ref_repo, mock.url, mode='correct', invalid_reruns=1)
        py_r = run_explicit_scenario_engine('py', py_cmd, sc_py, work / 'py_state', py_env, mock, is_go=False)
        go_r = run_explicit_scenario_engine('go', [str(go_bin)], sc_go, work / 'go_state', env, mock, is_go=True)
        # Business parity checks:
        assert py_r['delivered'] == go_r['delivered'] == 'passed', (py_r['delivered'], go_r['delivered'])
        assert py_r['has_readme'] and go_r['has_readme']
        assert py_r['verify_ok'] is True and go_r['verify_ok'] is True
        assert py_r['export_hash'] == go_r['export_hash'], (py_r['export_hash'], go_r['export_hash'])
        assert py_r['calls'] == go_r['calls'], f"model calls differ: python={py_r['calls']} go={go_r['calls']}"
        return {
            'explicit_scenario_e2e': {
                'python_calls': py_r['calls'],
                'go_calls': go_r['calls'],
                'delivered': go_r['delivered'],
                'export_hash': go_r['export_hash'],
                'verify_ok': True,
                'equiv': True,
            }
        }
    finally:
        mock.stop()


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument('hb_binary')
    ap.add_argument('--ref-repo', default=str(DEFAULT_REF if DEFAULT_REF.exists() else Path(__file__).resolve().parents[1]))
    ap.add_argument('--json-out', default='')
    args = ap.parse_args()
    go_bin = Path(args.hb_binary).resolve(strict=True)
    ref_repo = Path(args.ref_repo).resolve(strict=True)
    py_cmd = [sys.executable, '-B', '-X', 'utf8', '-m', 'harness_builder']
    with tempfile.TemporaryDirectory(prefix='hb-parity-') as tmp:
        work = Path(tmp)
        report = {
            'ref_repo': str(ref_repo),
            'go_bin': str(go_bin),
            'checks': {},
        }
        report['checks'].update(check_tickets_and_tables(go_bin, py_cmd, ref_repo, work))
        report['checks'].update(check_explicit_scenario(go_bin, py_cmd, ref_repo, work))
        if args.json_out:
            Path(args.json_out).write_text(json.dumps(report, indent=2) + '\n')
        print(json.dumps(report, indent=2))
        print('PASS: verify_parity.py confirmed cross-engine behavioral parity')


if __name__ == '__main__':
    main()
