#!/usr/bin/env python3
"""Offline wheel demo: python3 offline_demo.py WHEEL [--output-dir NEW_DIRECTORY]

Linux, Python 3.12+ with venv/pip and standard POSIX utilities. Use a trusted wheel:
local sandbox is NOT isolation. HB is installed and run unchanged, including its hb
client, version store, gateway, accounting, scoring adapter, report and ledger. Only
Harbor/container execution, product binaries and the model upstream are fixtures.
No installation credentials, external services, checkout or executable script bit needed.
"""
import argparse
from collections import Counter
import hashlib
import http.client
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import shlex
import shutil
import socket
import subprocess as sp
import sys
import tempfile
import threading
import time
import tomllib

PRACTICE, EXAM = 'example-practice', 'example-exam'
SRC = '/work/answer'
KEY = 'offline-upstream-key'
IMAGE = 'offline-fixture@sha256:' + '1' * 64


def read(path):
    return json.loads(path.read_bytes())


def put(path, obj):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(obj))


def digest(data):
    return hashlib.sha256(data).hexdigest()


def tree(root):
    return {p.relative_to(root): (digest(p.read_bytes()) if p.is_file() else None,
                                  p.stat().st_mode) for p in root.rglob('*')}


def wrapper(script, role):
    return f'#!/bin/sh\nexec python3 -I {shlex.quote(str(script))} --fixture {role} "$@"\n'


def docker(args):
    # The only allowed call is the host cleanup watcher's lookup of its own label.
    with (Path(os.environ['HOME'])/'docker.jsonl').open('a') as f:
        print(json.dumps(args), file=f)
    assert args[:3] == ['ps', '-aq', '--filter'] and args[3].startswith('label=hb.run=hb-')
    assert args[4:] == ['--no-trunc']


def score_tiny(task, hb, trial):
    rel = read(hb/'submission.json')[SRC]
    assert rel in (None, 'work/answer')
    # Execute tiny's shipped byte-for-byte check; translate only its container paths.
    work = trial/'work'; work.mkdir()
    if rel is not None:
        shutil.copyfile(hb/'inputs'/rel, work/'answer')
    verifier = trial/'verifier'
    body = (task/'tests/test.sh').read_text().replace('/logs/verifier', '"$VERIFIER"').replace(SRC, '"$ANSWER"')
    sp.run(['sh', '-eu', '-c', body], env=dict(os.environ, VERIFIER=str(verifier), ANSWER=str(work/'answer')),
           check=True, timeout=10)
    reward = int((verifier/'reward.txt').read_text())
    put(trial/'result.json', {'verifier_result': {'rewards': {'reward': reward}}})


def harbor(args):
    if args == ['--version']:
        print('0.24.0')
        return
    assert args[:2] == ['run', '--config'] and len(args) == 3
    hb = Path(args[2]).parent
    job = read(Path(args[2])); task = Path(job['tasks'][0]['path'])
    assert task.name in (PRACTICE, EXAM) and tomllib.loads((task/'task.toml').read_text())['artifacts'] == [SRC]
    trial = Path(job['jobs_dir']) / job['job_name'] / 'trial'
    trial.mkdir(parents=True)
    service = read(hb/'compose.yaml')['services']['main']
    assert service['network_mode'] == 'none'
    mounts = {dst: (Path(src), mode) for src, dst, mode in (v.rsplit(':', 2) for v in service['volumes'])}
    agent = job['agents'][0].get('import_path')
    phase = job['job_name'].split('-')[1]
    if phase in ('oracle', 'nop', 'version', 'score'):
        name = {'version':'hb-version', 'score':'hb-submission'}.get(phase, phase)
        meta, reward = {}, 0
        if phase == 'oracle':
            answer = trial/'artifacts/answer'
            answer.parent.mkdir()
            command = (task/'solution/solve.sh').read_text().replace(SRC, 'answer')
            sp.run(['sh', '-ec', command], cwd=answer.parent, check=True)
            put(answer.parent/'manifest.json', [dict(source=SRC, destination='artifacts/answer', status='ok')])
            reward = 1
        elif phase == 'version':
            binary = mounts['/opt/hb/product'][0]/'bin/dsh'
            sp.run([binary, '--version'], check=True, timeout=5)
            meta = {'python3':True, 'version_command':True, 'user':None}
        elif phase == 'score':
            score_tiny(task, hb, trial)
            reward = read(trial/'result.json')['verifier_result']['rewards']['reward']
            meta = {'restored':int(read(hb/'submission.json')[SRC] is not None)}
        stats = dict(n_completed_trials=1, n_errored_trials=0, n_cancelled_trials=0,
                     n_retries=0, n_running_trials=0, n_pending_trials=0)
        put(trial.parent/'result.json', dict(finished_at='now', n_total_trials=1, stats=stats))
        put(trial/'result.json', dict(task_id={'path':str(task)}, agent_info={'name':name},
            finished_at='now', trial_name='trial', exception_info=None, agent_execution={'finished_at':'now'},
            verifier={'finished_at':'now'}, verifier_result={'rewards':{'reward':reward}}, agent_result={'metadata':meta}))
        put(hb/'isolation.json', dict.fromkeys(('network_none','not_privileged','required_mounts_readonly',
                                               'only_expected_mounts'), True))
        return
    assert job['verifier']['disable'] == (agent != 'score_agent:SubmissionAgent')
    if agent == 'enter_agent:CommandAgent':
        argv = read(hb/'argv.json'); assert argv == ['true']
        proc = sp.run(argv, cwd=mounts['/hb-work'][0], capture_output=True)
        (trial/'agent').mkdir(); (trial/'agent/command.stdout').write_bytes(proc.stdout)
        (trial/'agent/command.stderr').write_bytes(proc.stderr)
        put(hb/'command-result.json', {'trial': 'trial', 'code': proc.returncode})
    elif agent == 'score_agent:SubmissionAgent':
        score_tiny(task, hb, trial)
    else:
        assert agent == 'hb_agents:SolverAgent' and all(mode == 'ro' for _, mode in mounts.values())
        fixed = mounts['/opt/hb/fixed.json'][0]; bridge = mounts['/opt/hb-bridge'][0]
        runtime = mounts['/opt/hb/product'][0]; harness = mounts['/opt/hb-harness'][0]
        out = trial/'artifacts/work'; out.mkdir(parents=True)
        assert read(fixed)['workdir'] == '/work'
        # Run the mounted harness's start logic with just the container launcher
        # invocation translated into a call of our installed stub runtime.
        body = (harness/'start').read_text()
        launch = 'python3 -B /opt/hb/launch.py'
        assert body.count(launch) == 1
        body = body.replace(launch, '"$RUNTIME" "$BRIDGE" "$FIXED"')
        env = dict(PATH=os.environ['PATH'], RUNTIME=str(runtime/'bin/dsh'), BRIDGE=str(bridge),
                   FIXED=str(fixed), HB_HARNESS=str(harness), LANG='C.UTF-8')
        start = time.monotonic()
        with (task/'instruction.md').open('rb') as prompt:
            sp.run(['sh', '-ec', body], env=env, stdin=prompt, cwd=out, check=True, timeout=20)
        put(trial/'agent/hb/run.json', {'started': True, 'returncode': 0, 'timed_out': False,
                                        'seconds': time.monotonic()-start})
        put(out.parent/'manifest.json', [{'source': SRC, 'destination': 'artifacts/work/answer', 'status': 'ok'}])
        # Emulated receipt: this demo does not test Docker isolation.
        put(hb/'isolation.json', dict.fromkeys(('network_none', 'not_privileged', 'required_mounts_readonly',
                                               'only_expected_mounts'), True))


def solver(args):
    if args == ['--version']:
        print('offline fixture')
        return
    bridge, fixed = Path(args[0]), read(Path(args[1]))
    req = {'model': fixed['model'], 'output_config': {'effort': fixed['settings']['reasoning_effort']},
           'messages': [{'role': 'user', 'content': sys.stdin.read()}]}
    with socket.socket(socket.AF_UNIX) as sock:
        sock.settimeout(5); sock.connect(str(bridge/'gateway.sock'))
        conn = http.client.HTTPConnection('localhost'); conn.sock = sock
        conn.request('POST', '/v1/messages', json.dumps(req), {'x-api-key': (bridge/'credential').read_text(),
                                                              'content-type': 'application/json'})
        resp = conn.getresponse()
        assert resp.status == 200, resp.status
        answer = json.load(resp)['content'][0]['text']
        Path('answer').write_text(answer)


class Model(BaseHTTPRequestHandler):
    def do_POST(self):
        req = json.loads(self.rfile.read(int(self.headers['content-length'])))
        assert self.path == '/v1/messages' and self.headers['x-api-key'] == KEY
        self.server.calls.append(req)
        # Both responses intentionally lack the final newline required by tiny.
        answer = self.server.answers[req['messages'][0]['content']]
        body = json.dumps({'model': req['model'], 'content': [{'type': 'text', 'text': answer}],
                           'usage': {'input_tokens': 3, 'output_tokens': 1}}).encode()
        self.send_response(200); self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(body))); self.end_headers(); self.wfile.write(body)

    def log_message(self, *args):
        pass


def developer(args):
    assert os.environ['HB_SANDBOX'] == 'local' and '--print' in args
    brief = sys.stdin.read()
    assert 'MANIFEST.md' in brief
    ws = Path(os.environ['HB_WORKSPACE']); harness = ws/'harness'

    def hb(*cmd):
        p = sp.run(['hb', *cmd], stdout=sp.PIPE, text=True, timeout=60)
        print('+ hb', *cmd, '\n', p.stdout, flush=True)
        p.check_returncode()
        return json.loads(p.stdout)['result']

    status = hb('status')
    assert status['practice_tasks'] == [PRACTICE] and [v['version'] for v in status['versions']] == ['v0']
    base, = status['baseline_runs']
    run = Path(base['run_dir'])
    if 'hb run-many' in brief:
        assert (ws/'research/progress.md').is_file()
        assert hb('history', '--task', PRACTICE)['rows'][0]['score'] == 1
        assert hb('deliver', '--version', 'v0')['version'] == 'v0'
        return
    assert read(run/'score/score.json')['score'] == 0 and (run/'out/artifacts/work/answer').read_bytes() == b'25'
    # A real, task-independent repair: finish the generated answer with a newline.
    # The solver's workdir is /work, so the same start works on both tiny tasks.
    start = harness/'start'; old = start.read_text(); assert old.count('exec python3') == 1
    start.write_text(old.replace('exec python3', 'set -e\npython3') + '\npython3 "$HB_HARNESS/finish.py"\n')
    (harness/'finish.py').write_text("from pathlib import Path\np = Path('answer')\n"
                                     "p.write_bytes(p.read_bytes().rstrip(b'\\n') + b'\\n')\n")
    with (harness/'MANIFEST.md').open('a') as f:
        f.write('\nfinish.py adds the missing final newline observed in the v0 practice run.\n')
    tested = hb('run', PRACTICE)
    assert tested['record']['version'] == 'v1' and json.loads(tested['score_output']['score.json'])['score'] == 1
    assert hb('deliver', '--version', 'v1')['version'] == 'v1'


def check_report(state, report, delivery, exam):
    ledger = state/'ledger/ledger.jsonl'
    entries = [json.loads(line) for line in ledger.read_bytes().splitlines()]
    assert report['ledger'] == {'entries': len(entries), 'last_hash': entries[-1]['hash'], 'problems': []}
    by_seq = {e['seq']: e for e in entries}

    def record(seq, kind):
        e = by_seq[seq]; assert e['kind'] == kind
        return e['data']

    for name, version, score in [('baseline_runs', 'v0', 0), ('runs', 'v1', 1)]:
        seq, = report['development'][name]['records']
        run = record(seq, 'run_finished'); assert (run['version'], run['task']) == (version, PRACTICE)
        assert read(state/run['area']/'runs'/run['run']/'score/score.json')['score'] == score
    frozen = report['delivery']['delivered']
    assert frozen['version'] == 'v1' and frozen['folder_matches_hash'] and frozen['manifest_matches_hash']
    assert record(frozen['record'], 'delivery_checked') == delivery and frozen['hash'] == delivery['hash']
    result, = report['exams']
    assert result['status'] == 'finished' and result['tasks'] == [EXAM]
    assert record(result['results_record'], 'exam_finished') == exam and result['results'] == exam['results']
    expected = {'baseline': ('v0', 0), 'delivered': ('v1', 1)}
    assert {o['name']: o['version'] for o in result['objects']} == {k: v for k, (v, _) in expected.items()}
    for name, (version, score) in expected.items():
        repeat, = result['scores'][name][EXAM]; attempt, = repeat['attempts']
        actual = record(attempt['record'], 'exam_run')
        assert (actual['version'], actual['object'], actual['outcome'], actual['task']) == (version, name, 'scored', EXAM)
        assert actual['score'] == attempt['score'] == repeat['counts'] == result['results'][name]['aggregate'] == score
        assert read(state/attempt['run']/'score/score.json')['score'] == score
        usage = read(state/attempt['run']/'usage.json')
        assert usage['requests'] == 1
    return ledger


def demo(wheel, output):
    if not wheel.is_file() or wheel.suffix != '.whl':
        sys.exit(f'Expected a wheel file: {wheel}')
    if output is None:
        root = Path(tempfile.mkdtemp(prefix='hb-tiny-demo-', dir='/tmp'))
    else:
        root = output.resolve(); root.mkdir(mode=0o700, parents=True, exist_ok=False)
    print(f'Offline tiny demo (trusted local fixtures, not container isolation)\nWork/logs: {root}\n'
          f'Wheel: {wheel} sha256={digest(wheel.read_bytes())}', flush=True)
    fake = root/'bin'; fake.mkdir(); home = root/'home'; home.mkdir()
    script = root/'fixture.py'; shutil.copyfile(__file__, script)
    env = dict(PATH=str(fake), HOME=str(home), LANG='C.UTF-8', PYTHONDONTWRITEBYTECODE='1',
               PIP_CONFIG_FILE='/dev/null', PIP_NO_INDEX='1', PIP_DISABLE_PIP_VERSION_CHECK='1',
               DOCKER_HOST=f'unix://{root / "no-docker.sock"}')
    (fake/'python3').symlink_to(sys.executable)
    for cmd in ('true', 'sh', 'dirname', 'mkdir', 'cmp'):
        (fake/cmd).symlink_to(shutil.which(cmd, path=os.defpath))
    for cmd in ('harbor', 'docker'):
        (fake/cmd).write_text(wrapper(script, cmd)); (fake/cmd).chmod(0o755)
    envbin = root/'venv/bin'; sp.run([sys.executable, '-Im', 'venv', root/'venv'], cwd=root, env=env, check=True)
    sp.run([envbin/'python', '-Im', 'pip', 'install', '--no-index', '--no-deps', wheel], cwd=root, env=env, check=True)
    project = root/'my-project'

    def host(*args, text=False, cwd=None, check_rc=True):
        cmd = args if text else ('--json', *args)
        name = '-'.join(args).strip('-').replace('/', '_'); print('+ hb-host', *cmd, flush=True)
        run_cwd = cwd if cwd is not None else (project if project.exists() else root)
        p = sp.run([envbin/'hb-host', *cmd], cwd=run_cwd,
                   env=env, capture_output=True, timeout=90)
        (root/(name+'.out')).write_bytes(p.stdout); (root/(name+'.err')).write_bytes(p.stderr)
        if not check_rc:
            return p.returncode, p.stdout.decode(), p.stderr.decode()
        if p.returncode:
            raise RuntimeError(f'{name}: exit {p.returncode}\n{p.stdout.decode()}\n{p.stderr.decode()}')
        return p.stdout.decode().strip() if text else json.loads(p.stdout)

    host('new', 'my-project', '--example', 'tiny', text=True)
    def pin(folder):
        for dockerfile in folder.glob('*/environment/Dockerfile'):
            dockerfile.write_text(dockerfile.read_text().replace('python:3.12-bookworm', IMAGE))

    path = project/'project.toml'; raw = path.read_text()
    raw = raw.replace('<做题模型名>', 'offline-solver').replace('<开发模型名>', 'offline-developer')
    path.write_text(raw)
    project_bytes = path.read_bytes(); config = tomllib.loads(path.read_text()); tasks = project/config['tasks']['path']
    pin(tasks)
    original = tree(tasks)
    assert config['tasks']['practice'] == [PRACTICE] and config['tasks']['exam'] == [EXAM]
    pre = host('tasks', 'check', text=True).splitlines()
    assert pre == [f'ok       practice  {PRACTICE}', f'ok       exam      {EXAM}', '2 tasks, 0 with problems'], pre
    path = project/'site.toml'; site = path.read_text(); data = tomllib.loads(site)
    with ThreadingHTTPServer(('127.0.0.1', 0), Model) as srv:
        srv.answers = {(tasks/t/'instruction.md').read_text(): answer for t, answer in
                       [(PRACTICE, '25'), (EXAM, 'apple,banana,cherry')]}
        srv.calls = []; threading.Thread(target=srv.serve_forever, daemon=True).start()
        site = site.replace(data['models']['upstream_url'], f'http://127.0.0.1:{srv.server_port}')
        env[data['models']['upstream_key_env']] = KEY
        site = site.replace(data['developer']['image'], IMAGE)
        scripts = {'dsh': ('dsh', wrapper(script, 'solver')), 'claude-code': ('claude', wrapper(script, 'developer'))}
        for name, spec in data['products'].items():
            entry, body = scripts[name]; binary = project/'runtimes'/name/'bin'/entry
            binary.parent.mkdir(parents=True); binary.write_text(body); binary.chmod(0o755)
            site = site.replace(spec['path'], f'runtimes/{name}', 1)
        path.write_text(site)
        doctor = host('doctor', text=True); assert 'PROBLEM' not in doctor, doctor
        setup = host('setup', text=True); scene, state = project/'scenario', project/config['state']
        assert f'scenario: {scene} (new)' in setup and f'state:    {state}' in setup and not state.exists()
        staged = tree(scene)
        preview = host('plan')
        assert preview['method'] == 'default' and not preview['ready'] and not state.exists()
        plan = host('plan', '--test')
        assert plan['ready'] and plan['plan_id'] == preview['plan_id'] and not srv.calls
        for args, expected in [((), 'PLAN_CONFIRMATION_REQUIRED'), (('--accept-plan','stale'), 'PLAN_CHANGED')]:
            rc, raw, _ = host('go', *args, check_rc=False)
            assert rc == 1 and json.loads(raw)['issues'][0]['code'] == expected and not srv.calls
        check = host('check','--sandbox','none'); steps = {s['step']:s for s in check['steps']}
        assert list(steps) == ['enter','score_empty','run_initial','score_again'] and all(s['ok'] for s in steps.values())
        assert check['ok'] and check['task'] == PRACTICE and [steps[s]['score'] for s in list(steps)[1:]] == [0,0,0]
        assert steps['run_initial']['invalid']['verdict'] == 'valid' and steps['run_initial']['model']['requests'] == 1
        base = host('baseline', '--accept-plan', plan['plan_id']); row, = base['runs']
        assert not base['without_valid_run'] and (row['version'],row['task'],row['invalid']) == ('v0',PRACTICE,'valid')
        local = host('plan', '--sandbox', 'local')
        session = host('develop', '--sandbox', 'local', '--accept-plan', local['plan_id'])
        assert session['agent_result']['exit_code'] == 0
        delivery = host('deliver', '--accept-plan', plan['plan_id'])
        assert delivery['version'] == 'v1' and delivery['outcome'] == 'passed'
        assert host('results')['exams'] == []
        exam_plan = host('plan', '--exam')
        exam = host('exam', '--accept-plan', exam_plan['plan_id']); assert not exam['changed_since_start']
        assert not any(host('verify').values())
        markdown = host('report', text=True); report_dir = state/'report'; md = report_dir/'report.md'
        assert markdown == md.read_text().strip()
        assert markdown.index('## 对比汇总') < markdown.index('## 详细记录')
        assert all(x in markdown for x in ('相对基线', '耗时', '请求数', 'Token', '+1.0'))
        rep_json = read(report_dir/'report.json')
        comp = rep_json['exams'][0]['comparison']
        assert comp['baseline'] == 'baseline'
        comp_by_obj = {r['object']: r for r in comp['rows']}
        assert comp_by_obj['delivered']['delta_text'] == '+1.0'
        assert comp_by_obj['baseline']['delta_text'] == '—'
        ledger = check_report(state, rep_json, delivery, exam)
        before = ledger.read_bytes(); head = (ledger.parent/'head.json').read_bytes()
        view = Path(host('view',text=True)); html = view.read_text()
        assert view == project/'hb-view.html' and all(x in html for x in (PRACTICE,EXAM,'baseline',row['run'],'v0','v1','相对基线','耗时','请求数','Token','+1.0'))
        assert ledger.read_bytes() == before and (ledger.parent/'head.json').read_bytes() == head

        # Export accepted v1 harness + README.md; verify permissions, tree_hash, and non-empty refusal.
        export_dir = root/'round1-export'
        exp = host('export', str(export_dir))
        assert exp['version'] == 'v1' and exp['hash'] == delivery['hash']
        exp_start = export_dir/'harness/start'
        assert exp_start.is_file() and os.access(exp_start, os.X_OK) and (exp_start.stat().st_mode & 0o200)
        readme_text = (export_dir/'README.md').read_text(encoding='utf-8')
        assert all(x in readme_text for x in ('v1', delivery['hash'], '[solver]', 'harness ='))
        exp_hash = sp.run([envbin/'python', '-c',
                           f'from harness_builder.harness_repo import tree_hash; print(tree_hash({str(export_dir / "harness")!r}))'],
                          env=env, capture_output=True, text=True, check=True).stdout.strip()
        assert exp_hash == delivery['hash']
        rc, _, err = host('export', str(export_dir), text=True, check_rc=False)
        assert rc == 1 and '非空' in err

        # Round 2 project reusing exported harness via [solver] harness + hb-host go --until baseline.
        host('new', 'my-project-r2', '--example', 'tiny', text=True, cwd=root)
        project2 = root/'my-project-r2'
        p2_toml = project2/'project.toml'
        p2_raw = p2_toml.read_text()
        p2_raw = p2_raw.replace('<做题模型名>', 'offline-solver').replace('<开发模型名>', 'offline-developer')
        p2_raw = p2_raw.replace('settings = { reasoning_effort = "high" }',
                                'settings = { reasoning_effort = "high" }\nharness = "../round1-export/harness"')
        p2_toml.write_text(p2_raw.replace('[developer]', '[developer]\nmethod = "research-v1"'))
        pin(project2/config['tasks']['path'])
        site_flag = ('--site', str(path))
        host(*site_flag, 'setup', text=True, cwd=project2)
        s2_json = read(project2/'scenario/site.json')
        assert s2_json['initial_harness_source'] == str((export_dir/'harness').resolve())
        assert s2_json['initial_harness_sha256'] == delivery['hash']
        args = ('--until', 'baseline', '--sandbox', 'local')
        second = host(*site_flag, 'plan', '--test', *args, cwd=project2)
        assert second['method'] == 'research-v1' and second['ready']
        go_r2 = host(*site_flag, 'go', *args, '--accept-plan', second['plan_id'], cwd=project2)
        assert go_r2['reached'] is True
        r2_base_step = next(s for s in go_r2['steps'] if s['step'] == 'baseline')
        r2_run = r2_base_step['result']['runs'][0]['run']
        assert read(project2/'state/dev/runs'/r2_run/'score/score.json')['score'] == 1
        second = host(*site_flag, 'plan', '--sandbox', 'local', cwd=project2)
        session = host(*site_flag, 'develop', '--sandbox', 'local', '--accept-plan', second['plan_id'], cwd=project2)
        assert session['agent_result']['exit_code'] == 0
        assert host(*site_flag, 'results', cwd=project2)['candidate'] == 'v0'
        with (export_dir/'harness/MANIFEST.md').open('a', encoding='utf-8') as f:
            f.write('\nround2 stale edit\n')
        rc, _, err = host(*site_flag, 'go', '--sandbox', 'local', '--accept-plan', second['plan_id'],
                          text=True, cwd=project2, check_rc=False)
        assert rc == 1 and 'PLAN_CHANGED' in err

        prompts = Counter(req['messages'][0]['content'] for req in srv.calls)
        assert prompts == {(tasks/PRACTICE/'instruction.md').read_text(): 6, (tasks/EXAM/'instruction.md').read_text(): 2}
        assert all(r['model'] == config['solver']['model'] and r['output_config']['effort'] == 'high' for r in srv.calls)
        srv.shutdown()
    assert tree(scene) == staged and tree(tasks) == original and (project/'project.toml').read_bytes() == project_bytes
    assert (home/'docker.jsonl').stat().st_size > 0
    print('PASS: default and research-v1; stale approval rejected; tiny baseline=0, delivered=1; ledger verified.')
    print(f'Project: {project}\nHTML: {view}\nReport: {md}\nJSON: {report_dir / "report.json"}\nLedger: {ledger}')


if __name__ == '__main__':
    if not __debug__: sys.exit('Run without -O: assertions are acceptance checks')
    if sys.argv[1:2] == ['--fixture']:
        {'harbor': harbor, 'docker': docker, 'solver': solver, 'developer': developer}[sys.argv[2]](sys.argv[3:])
    else:
        parser = argparse.ArgumentParser(description=__doc__)
        parser.add_argument('wheel', type=Path, help='local Harness Builder wheel')
        parser.add_argument('--output-dir', type=Path, help='new directory (default: a fresh /tmp/hb-tiny-demo-*)')
        args = parser.parse_args(); demo(args.wheel.resolve(), args.output_dir)
