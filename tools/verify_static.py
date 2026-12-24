"""Black-box checks for the single executable, with no interpreter on its PATH."""
import csv
import json
import fcntl
import os
import pty
from hashlib import sha256
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import threading
import time
import tomllib
from datetime import datetime, timezone

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'tests'))
sys.path.insert(0, str(Path(__file__).resolve().parents[1] / 'src'))
from stub_model import StubModel


def trials(cli, env, work, reference):
    from harness_builder import trial
    log = work / '.hb/exposures.jsonl'
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    original = (work / 'project.toml').read_bytes()
    seen = []

    def answer(body):
        seen.append((trial.read(work), body))
        return (work / 'answers/dev/D01.json').read_text()

    stub.reply_text = answer
    try:
        proposal = cli('try', 'D01', code=1)
        assert proposal['budget'] == dict(requests=3, seconds=180), proposal
        assert proposal['stage'] == 'try' and proposal['runs'] == 1 and proposal['has_exam']
        assert proposal['issues'][0]['code'] == 'PLAN_CONFIRMATION_REQUIRED'
        assert proposal['issues'][0]['requires_user'] and not proposal['ready']
        if reference:
            old = cli('try', 'D01', code=1, exe=reference)
            for k in proposal.keys() - {'issues', 'plan_id'}:
                assert proposal[k] == old[k], (k, proposal[k], old[k])
            assert proposal['plan_id'] != old['plan_id']
        accepted = ('try', 'D01', '--accept-plan', proposal['plan_id'])
        assert 'reserved' in str(cli('try', 'H01', code=1))
        assert cli('try', 'D02', '--accept-plan', proposal['plan_id'], code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
        assert cli('try', 'D01', '--accept-plan', code=2)['issues']
        assert cli('try', 'D01', '--exam', code=2)['issues']
        del env['HB_TRUSTED_NATIVE']
        assert 'HB_TRUSTED_NATIVE' in str(cli(*accepted, code=1))
        env['HB_TRUSTED_NATIVE'] = '1'
        assert not log.exists() and not stub.received
        log.parent.mkdir(exist_ok=True)
        with (log.parent / 'exposures.lock').open('w') as stream:
            fcntl.flock(stream, fcntl.LOCK_EX)
            assert cli(*accepted, code=1)['issues'][0]['code'] == 'ALREADY_RUNNING'
        assert not log.exists() and not stub.received
        result = cli(*accepted)
        assert result['score'] == 1 and result['usage']['requests'] == 1 and result['next_action'] == 'plan'
        assert len(seen) == 1 and len(seen[0][0]) == 1
        row = seen[0][0][0]
        assert row['source'] == 'tickets/dev/D01.txt' and row['mode'] == 'paired'
        assert row['plan_id'] == proposal['plan_id'] and row['digest'] == sha256((work / row['source']).read_bytes()).hexdigest()
        assert '银行卡' in str(seen[0][1]) and '公司前台' not in str(seen[0][1])
        assert cli(*accepted, code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
        assert len(stub.received) == 1
        stub.fail_status = 503
        second = cli('try', 'D01', code=1)
        assert second['plan_id'] != proposal['plan_id']
        failed = cli('try', 'D01', '--accept-plan=' + second['plan_id'], code=1)
        assert failed['issues'][0]['code'] == 'TRIAL_FAILED' and failed['next_action'] == 'review_trial'
        assert len(stub.received) == 2 and len(trial.read(work)) == 2
        # A new case name does not turn an exposed input into a blind one.
        source = work / row['source']
        reserved = work / 'tickets/holdout/H01.txt'
        public_text, private_text = source.read_bytes(), reserved.read_bytes()
        source.write_bytes(b'new practice input')
        reserved.write_bytes(public_text)
        assert cli('plan', code=1)['issues'][0]['code'] == 'EXAM_EXPOSED'
        source.write_bytes(public_text)
        reserved.write_bytes(private_text)
        assert (work / 'project.toml').read_bytes() == original and not (work / 'state').exists()
        assert not (work / '.hb/experiments').exists()
        assert b'private-canary' not in log.read_bytes()
        print('PASS: one-use trial, exposure before model access, reserved cases, lock, failed trial retained')
    finally:
        stub.stop()


def single_trial(cli, env, work, draft):
    for name in ('tickets/dev/D02.txt', 'answers/dev/D02.json'):
        (work / name).unlink()
    one = dict(draft, tasks=dict(draft['tasks'], practice=['D01'], exam=[], exam_dir=''),
               limits=dict(run_budget=dict(requests=1, total_tokens=101)),
               agent=dict(draft['agent'], hours_per_task=0.025))
    assert cli('connect', '--apply', data=one)['next_command'][-2:] == ['try', 'D01']
    proposal = cli('try', 'D01', code=1)
    assert not proposal['has_exam'] and proposal['budget'] == dict(seconds=90, requests=1, total_tokens=101)
    assert cli('optimize', code=1)['issues'][0]['code'] == 'SPLIT_REQUIRED'
    assert not (work / '.hb').exists()
    stub = StubModel(key='private-canary').start()
    stub.reply_text = '{}'
    env['ANTHROPIC_BASE_URL'] = stub.url
    try:
        row = cli('try', 'D01', '--accept-plan', proposal['plan_id'])
        assert row['next_action'] == 'add_independent_cases' and row['score'] == 0
        assert row['usage']['caps']['requests'] == 1 and len(stub.received) == 1
        assert cli('results')['stage'] == 'not_started'
        assert not (work / 'task-check').exists() and not (work / 'state').exists()
        print('PASS: single public trial keeps tighter limits; zero score is valid and never triggers optimization')
    finally:
        stub.stop()


def timed_intake(cli, binary, env, work, draft, reference):
    config = work / 'project.toml'
    exposure = work / '.hb/exposures.jsonl'
    key = 'HB_INTAKE_DEADLINE'
    for opts in [('--check', '--time-limit', '1m'), ('--apply', '--time-limit=0s'),
                 ('--apply', '--time-limit'), ('--apply', '--time-limit=1h', '--time-limit=2h')]:
        assert cli('connect', *opts, data=draft, code=1)['issues']
    assert 'deadline' in str(cli('connect', '--apply', data=dict(draft, deadline=123), code=1))
    with subprocess.Popen([binary, '--json', 'connect', '--apply', '--time-limit=1s'], cwd=work,
                          env=env, stdin=subprocess.PIPE, stdout=subprocess.PIPE) as pending:
        try:
            pending.stdin.write(json.dumps(draft).encode())
            pending.stdin.flush()
            assert pending.wait(timeout=5) == 124
            assert json.load(pending.stdout)['issues'][0]['code'] == 'TIME_LIMIT'
        finally:
            if pending.poll() is None:
                pending.kill()
    assert not config.exists()
    env[key] = '1'
    assert cli('connect', '--apply', data=draft, code=124)['next_action'] == 'review_budget'
    env[key] = 'invalid'
    assert cli('results', code=1)['issues'][0]['code'] == 'CONFIG_INVALID'
    end = int(time.time()) + 90
    env[key] = str(end)
    assert cli('connect', '--check', data=draft)['next_action'] == 'confirm_inputs'
    assert not config.exists()
    assert cli('connect', '--time-limit', '10m', '--apply', data=draft)['created']
    contents = config.read_text()
    assert f'deadline = {end}\n' in contents
    assert cli('connect', '--apply', data=draft, code=1)['issues'][0]['code'] == 'PROJECT_EXISTS'
    first = cli('plan')
    assert first['deadline'] == datetime.fromtimestamp(end, timezone.utc).isoformat()
    assert 'optimization' not in first and 0 < first['window']['remaining_seconds'] <= 90
    assert first['window']['validation_cases'] == len(first['checks'])
    if reference:
        other = cli('plan', exe=reference)
        for field in ('budget', 'deadline', 'split', 'scoring', 'checks'):
            assert other[field] == first[field], field
        assert first['window']['validation_cases'] == other['window']['validation_cases']
    assert cli('plan', '--test-one', 'D01')['sample']['passed']
    checked = cli('plan', '--test')
    assert checked['ready'] and 'next_command' not in checked and 'optimization' not in checked
    proposal = cli('try', 'D01', code=1)
    assert proposal['deadline'] == first['deadline']
    for args in [('try', 'D01', '--accept-plan', proposal['plan_id']),
                 ('try', 'D01', '--accept-plan=' + proposal['plan_id']), ('plan', '--exam'),
                 ('optimize', '--test'), ('go',), ('prepare', '--local', '--apply'), ('stop',),
                 ('connect', '--handoff=other'), ('events', '000001'), ('_gateway',), ('_worker', 'qualify')]:
        assert cli(*args, code=1)['issues'][0]['code'] == 'INTAKE_ONLY', args
    assert not exposure.exists() and not (work / '.hb/experiments').exists()
    del env[key]
    optimized = cli('optimize')
    assert 'deadline' not in optimized and 'window' not in optimized
    config.write_text(contents.replace(f'deadline = {end}', f'deadline = {end + 1}'))
    assert cli('try', 'D01', code=1)['plan_id'] != proposal['plan_id']
    assert cli('try', 'D01', '--accept-plan', proposal['plan_id'], code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
    config.write_text(contents.replace(f'deadline = {end}', 'deadline = 1'))
    expired = cli('plan', code=1)
    assert expired['issues'][0]['code'] == 'TIME_LIMIT' and expired['next_action'] == 'review_budget'
    assert not expired['ready'] and not expired['launch_ready'] and expired['window']['remaining_seconds'] == 0
    assert expired['plan_id'] != first['plan_id'] and expired['evaluation_id'] == first['evaluation_id']
    for args in [('plan', '--test'), ('plan', '--test-one', 'D01'), ('try', 'D01')]:
        assert cli(*args, code=124)['issues'][0]['code'] == 'TIME_LIMIT'
    assert not exposure.exists() and cli('optimize', '--test')['plan_id'] == optimized['plan_id']
    assert 'deadline = 1\n' in config.read_text()
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    stub.wait_for_disconnect = threading.Event()
    try:
        stop = int(time.time()) + 3
        config.write_text(contents.replace(f'deadline = {end}', f'deadline = {stop}'))
        trial = cli('try', 'D01', code=1)
        error = cli('try', 'D01', '--accept-plan', trial['plan_id'], code=124)
        assert error['next_action'] == 'review_budget' and time.time() < stop + 3
        assert stub.wait_for_disconnect.wait(1), 'upstream request not cancelled'
        assert len(stub.received) == len(exposure.read_text().splitlines()) == 1
    finally:
        stub.stop()
    print('PASS: intake and project deadlines, blocked input, separate budget, interrupted upstream trial')


def terminal_runner(binary, env, work):
    def terminal(*args, answers, code=0):
        master, slave = pty.openpty()
        try:
            os.write(master, answers.encode())
            run = subprocess.run([binary, *args], cwd=work, env=env, stdin=slave,
                                 capture_output=True, timeout=15)
        finally:
            os.close(slave)
            os.close(master)
        text = (run.stdout + run.stderr).decode()
        assert run.returncode == code and 'private-canary' not in text, text
        return text
    return terminal


def guided(cli, binary, env, work, reference, table):
    terminal = terminal_runner(binary, env, work)
    stub = StubModel(key='private-canary').start()
    env.update(ANTHROPIC_BASE_URL=stub.url, HB_PROJECT_PYTHON=sys.executable)
    config = work / 'project.toml'
    mapping = dict(program='route.py', editable=['prompt.txt'], args=['{prompt}', '{input}', '{output}'],
                   scorer='score.py', grade_args=['{label}', '{submission}'], field='score', scores=[1, 0, 0],
                   wrong='wrong.json', materials=['notes'], per_case=True)
    try:
        (work / '.env').write_text('private-canary')
        (work / 'README.md').write_text('Approved description')
        (work / 'other.md').write_text('private-canary')
        (work / 'answers/holdout/private-canary.py').touch()
        (work / 'interface.py').write_text('raise Exception("private-canary")\np.add_argument("--dry-run")\n')
        (work / 'data.jsonl').write_text('{"job":1,"描述":"private-canary","signed":null}\n')
        args = ('start', '--inspect-script', 'interface.py', '--inspect-table', 'data.jsonl')
        before = set(work.iterdir())
        info = cli(*args)
        assert info['columns'] == {'data.jsonl': ['job', '描述', 'signed']}, info
        assert info['interfaces']['interface.py']['arguments'] == ['--dry-run'], info
        assert info['model_service']['developer']['key_configured'] and not info['model_service']['probed']
        assert 'discovery' not in cli('start') and cli('guide')['guide']
        if reference:
            old = cli(*args, exe=reference)
            for key in (info.keys() | old.keys()) - {'version'}:
                assert info[key] == old[key], (key, info[key], old[key])
            assert cli('guide') == cli('guide', exe=reference)
        env['HB_INTAKE_DEADLINE'] = str(int(time.time()) + 30)
        assert cli('start')['model_service'] == dict(probed=False, check_in_original_terminal=True)
        for action, code in [('start', 0), ('optimize', 1)]:
            proc = subprocess.run([binary, '--site', info['site'], '--json', action], cwd=work, env=env,
                                  capture_output=True, timeout=10)
            assert proc.returncode == code and b'private-canary' not in proc.stdout + proc.stderr
            row = json.loads(proc.stdout)
            if code:
                assert row['issues'][0]['code'] == 'INTAKE_ONLY'
            else:
                assert row['next_command'] == ['hb-host', '--site', info['site'], '--json', 'connect']
        del env['HB_INTAKE_DEADLINE']
        assert before == set(work.iterdir()) and not stub.received
        (work / 'answers/holdout/private-canary.py').unlink()
        (work / 'interface.py').unlink()
        if table:
            mapping['table'] = dict(path='data.jsonl', id='job', input='note', label='signed',
                                    split='group', practice='dev', exam='holdout')
            rows = [dict(job=tid, note='private-canary-' + tid, group=group,
                         signed=json.loads((work / 'answers' / group / (tid + '.json')).read_text()))
                    for tid, group in [('D01', 'dev'), ('H01', 'holdout')]]
            (work / 'data.jsonl').write_text('\n'.join(map(json.dumps, rows)))
        piped = subprocess.run([binary, 'start', 'test'], cwd=work, env=env, capture_output=True, input=b'y\ny\n')
        assert piped.returncode == 1 and 'Cancelled' in terminal('start', 'test', answers='n\n')
        assert not stub.received and not config.exists()
        stub.reply_text = json.dumps(dict(mapping, command=['other']))
        assert 'Mapping rejected' in terminal('start', '--requests=1', 'test', answers='y\n', code=1)
        assert not config.exists() and not (work / 'task-check').exists()
        replies = iter([{'question': 'Materials?'} if table else dict(mapping, materials=['answers']), mapping])
        stub.reply_text = lambda body: json.dumps(next(replies))
        result = terminal('start', '--prepare-only', '--solver-model', 'solver', 'test',
                          answers='yes\nuse notes\ny\n' if table else 'yes\ny\n')
        assert 'Score field: score' in result and 'Authorize these model calls' not in result, result
        assert ('Validated: 2' if table else 'Validated: 4') in result, result
        assert len(stub.received) == 3 and all(r['body']['model'] == 'offline' for r in stub.received)
        assert 'private-canary' not in str([r['body'] for r in stub.received])
        sent = stub.received[-1]['body']['messages'][0]['content']
        assert 'Approved description' in sent and ('use notes' if table else 'retry') in sent
        raw = config.read_bytes()
        saved = tomllib.loads(raw.decode())
        assert 'deadline' not in saved and saved['developer']['hours'] == .5
        assert saved['agent']['env']['key'] == 'SUPPORT_KEY' and saved['agent']['model'] == 'solver'
        assert 'Validating' not in terminal('start', '--prepare-only', answers='')
        assert 'Not started.' in terminal('start', answers='n\n')
        assert len(stub.received) == 3 and config.read_bytes() == raw
        assert not (work / '.hb').exists() and not (work / 'state').exists()
        print('PASS: read-only intake, scoped consent, no automatic launch,', 'table' if table else 'directories')
    finally:
        del env['HB_PROJECT_PYTHON']
        stub.stop()


def terminal_consent(cli, binary, env, work, draft):
    cli('connect', '--apply', data=draft)
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    stub.fail_status = 503
    terminal = terminal_runner(binary, env, work)

    try:
        assert 'Validate the fixed scorer' in terminal('optimize', answers='n\n', code=1)
        assert not (work / 'task-check').exists()
        declined = terminal('optimize', '--time-limit=90s', answers='yes\n\n')
        for expected in ['Not started.', 'reference / wrong / missing', 'Total after approval: 90 s',
                         'Reserved (no exam)', 'Authorize these model calls', 'Development cap']:
            assert expected in declined, declined
        piped = subprocess.run([binary, 'optimize'], cwd=work, env=env, capture_output=True,
                               input=b'yes\n', check=True, timeout=10)
        assert b'confirm_plan' in piped.stdout and not stub.received
        assert not (work / '.hb/experiments').exists()
        assert 'started' in terminal('optimize', '--time-limit=90s', answers='y\n')
        for _ in range(150):
            if cli('results', '--list')['experiments'][0]['stage'] != 'running':
                break
            time.sleep(.05)
        assert len(stub.received) == 1
        resume = terminal('optimize', '--resume', '000001', answers='no\n')
        assert 'no extra time or requests' in resume and 'Not started' in resume
        assert len(stub.received) == 1
        print('PASS: terminal validation and approval, pipes cannot authorize, detached launch and resume')
    finally:
        stub.stop()


def stop_and_resume(cli, env, work, draft):
    cli('connect', '--apply', data=draft)
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    entered, release = threading.Event(), threading.Event()
    pause_at = 2

    def reply(body):
        if len(stub.received) == pause_at:
            entered.set()
            assert release.wait(10)
        if 'This is the portable file editor.' in body.get('system', ''):
            return json.dumps(dict(files={'prompt.txt': 'Updated'}, reason='after resume'))
        return '{}'

    stub.reply_text = reply
    try:
        assert cli('stop', code=1)['issues'][0]['code'] == 'NO_EXPERIMENT'
        assert cli('stop', '../other', code=2)['issues']
        preview = cli('optimize', '--test', '--until', 'baseline')
        launch = cli('optimize', '--until', 'baseline', '--accept-plan', preview['plan_id'])
        assert entered.wait(8)
        status = cli('status')
        assert status['go'] == dict(pid=launch['pid'], what='go'), status
        assert status['in_use']['what'] == 'baseline'
        assert cli('stop', '000002', code=1)['issues'][0]['code'] == 'REQUEST_REFUSED'
        assert cli('stop', '000001')['pid'] == cli('stop')['pid'] == launch['pid']
        assert cli('results')['stage'] == 'running'
        release.set()
        for _ in range(160):
            if cli('results', '--list')['experiments'][0]['stage'] != 'running':
                break
            time.sleep(.05)
        assert cli('stop', code=1)['issues'][0]['code'] == 'REQUEST_REFUSED'
        stopped = cli('results')
        assert stopped['outcome']['code'] == 'INTERRUPTED', stopped
        assert stopped['baseline']['covered'] == 1 and len(stub.received) == 2
        assert 'stopped' in Path(launch['log']).read_text()
        kinds = [e['kind'] for e in cli('events', '000001')['events']]
        assert kinds.count('stop_requested') == 1 and kinds.index('stop_requested') < kinds.index('baseline_run')
        assert 'run_started' not in kinds[kinds.index('stop_requested'):]
        resume = cli('optimize', '--resume', '000001')
        result = cli('optimize', '--resume', '000001', '--accept-plan', resume['plan_id'], '--foreground')
        assert result['reached'] and result['deadline'] == launch['deadline']
        costs = cli('results')['costs']
        assert costs['baseline']['requests'] == 1 and costs['access_checks']['requests'] == 1
        assert not any(cli('verify').values())
        entered.clear()
        release.clear()
        pause_at = len(stub.received) + 3
        preview = cli('optimize')
        launch = cli('optimize', '--accept-plan', preview['plan_id'])
        assert entered.wait(8) and cli('status')['in_use']['what'] == 'delivery'
        assert cli('stop')['pid'] == launch['pid']
        release.set()
        for _ in range(160):
            if cli('results', '--list')['experiments'][0]['stage'] != 'running':
                break
            time.sleep(.05)
        assert cli('results')['output'] and len(stub.received) == pause_at
        print('PASS: stop during baseline or delivery, single audit event, settlement and resume without replay')
    finally:
        release.set()
        stub.stop()


def project_scorer(cli, env, work, reference):
    # This scorer is supplied by the project. The host and both agents are
    # still the static executable, with no interpreter available on PATH.
    (work / 'weights.score.json').unlink()
    rule = work / 'score.py'
    code = '''import json, os, sys
from pathlib import Path
assert not {'HB_MODEL_KEY', 'ANTHROPIC_AUTH_TOKEN', 'HB_MODEL_URL'} & os.environ.keys()
assert sys.argv[1] == '--compare'
submission, label = map(Path, sys.argv[2:])
assert label == Path(os.environ['HB_CASE_DIR']) / 'label'
assert submission == Path(os.environ['HB_SUBMISSION_DIR']) / 'result.json'
if not submission.exists():
    value = -3
else:
    value = 7 if json.loads(submission.read_text()) == json.loads(label.read_text()) else 2
print(json.dumps({'exact': value, 'detail': 'private detail'}))
'''
    rule.write_text(code)
    draft = cli('connect', '--agent', 'portable')['draft']
    assert draft['evaluation']['rule'] == 'score.py'
    draft['evaluation'].update(scores=[7, 2, -3], field='exact', args=['--compare', '{submission}', '{label}'])
    checked = cli('connect', '--check', data=draft)
    assert checked['program']['score_field'] == 'exact'
    if reference:
        old = cli('connect', '--check', data=draft, exe=reference)
        for key in ('budget', 'scoring', 'program', 'split'):
            assert checked[key] == old[key], (key, checked[key], old[key])
    assert cli('connect', '--apply', data=draft)['created']
    assert cli('plan', code=1)['issues'][0]['code'] == 'PYTHON_REQUIRED'
    env['HB_PROJECT_PYTHON'] = sys.executable
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    answer = (work / 'answers/dev/D01.json').read_text()

    def reply(body):
        if 'This is the portable file editor.' in body.get('system', ''):
            return json.dumps(dict(files={'prompt.txt': 'custom scoring'}, reason='nominate'))
        return answer

    stub.reply_text = reply
    try:
        initial = cli('plan')
        assert not initial['ready'] and not (work / 'task-check').exists()
        if reference:
            original = cli('plan', '--test', exe=reference)
            assert original['ready'] and not cli('plan')['ready']
        proposal = cli('optimize', '--test')
        assert proposal['launch_ready'] and not stub.received
        if reference:
            def measured(plan):
                return {r['id']: [r[k] for k in ('reference', 'wrong', 'nop', 'replay', 'passed')]
                        for r in plan['validation']['tasks']}
            assert measured(proposal) == measured(original)
        for row in proposal['validation']['tasks']:
            assert [row[k] for k in ('reference', 'wrong', 'nop', 'replay')] == [7, 2, -3, 7], row
        launch = ('optimize', '--accept-plan', proposal['plan_id'], '--foreground')
        rule.write_text(code + '\n# new scoring policy\n')
        assert cli(*launch, code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
        assert not cli('plan')['ready'] and not stub.received
        rule.write_text(code)
        alternate = work.parent / 'another-python'
        alternate.symlink_to(sys.executable)
        env['HB_PROJECT_PYTHON'] = str(alternate)
        assert cli('plan')['evaluation_id'] != initial['evaluation_id']
        assert cli(*launch, code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
        env['HB_PROJECT_PYTHON'] = sys.executable
        assert not stub.received and not (work / '.hb/experiments').exists()
        trial = cli('try', 'D01', code=1)
        assert cli('try', 'D01', '--accept-plan', trial['plan_id'])['score'] == 7
        done = precompute_then_deliver(cli)
        assert done['reached'] and len(stub.received) == 6
        state = work / '.hb/experiments/000001/state'
        scene = state / 'frozen/scenario'
        assert (scene / 'tasks/D01/tests/grading/score.py').read_text() == code
        assert not list((scene / 'practice').rglob('*.py')) and not list(scene.rglob('verify.py'))
        scores = [json.loads(p.read_bytes())['score'] for p in sorted((state / 'dev/runs').glob('*/score/score.json'))]
        assert sorted(scores) == [2, 7], scores
        assert not any(cli('verify').values())
        compare_history(state, cli('results'), json.loads(Path(done['report']['json']).read_bytes()))
        print('PASS: project Python scorer, arguments, score field, interpreter identity, trial and delivery')
    finally:
        del env['HB_PROJECT_PYTHON']
        stub.stop()


def file_program(cli, env, work, reference, binary):
    for folder in ('runtime/bin', 'grading', 'plugins', 'private/good', 'private/bad'):
        (work / folder).mkdir(parents=True)
    for tid in ('a', 'b'):
        case = work / 'cases' / tid
        (case / 'input/nested/empty').mkdir(parents=True)
        (case / 'input/input.txt').write_text('public-' + tid)
        (case / 'instruction.md').write_text('Check ' + tid)
        (case / 'private').mkdir()
        (case / 'private/limit').write_text('private-limit')
    (work / 'config.json').write_text('{}')
    (work / 'private/good/result').write_text('yes')
    (work / 'private/bad/result').write_text('no')
    (work / 'grading/rules.md').write_text('Accept yes')
    judge = work / 'grading/judge'
    judge.write_text('''#!/bin/sh
set -eu
test -f "$HB_CASE_DIR/limit"
test -z "${HB_MODEL_KEY-}${ANTHROPIC_AUTH_TOKEN-}"
score=0
if [ -f "$HB_SUBMISSION_DIR/result" ] && [ "$(/bin/cat "$HB_SUBMISSION_DIR/result")" = yes ]; then score=1; fi
printf '{"score":%s}' "$score"
''')
    judge.chmod(0o700)
    shutil.copy2(binary, work / 'runtime/engine')
    bot = work / 'runtime/bin/agent'
    bot.write_text('''#!/bin/sh
set -eu
if [ "$1" = --version ]; then exit 0; fi
test "$1" = "--config=$HB_HARNESS"
test -d nested/empty
test ! -e private
test -z "${ANTHROPIC_AUTH_TOKEN-}"
exec "$HB_PRODUCT_RUNTIME/engine" _solver config.json
''')
    bot.chmod(0o700)
    row = cli('connect')
    assert row['cases'] == ['a', 'b'] and row['candidates']['artifacts'] == ['result'], row
    if reference:
        old = cli('connect', exe=reference)
        for key in ('draft', 'cases', 'issues', 'candidates', 'sample_fields', 'requires_confirmation'):
            assert row[key] == old[key], (key, row[key], old[key])
    draft = row['draft']
    draft['agent'].update(model='offline', command=['bin/agent', '--config={harness}'], editable=['config.json', 'plugins/'])
    draft['developer'].update(model='offline', product='portable')
    draft['tasks'].update(practice=['a'], exam=['b'])
    sample = dict(reference='private/good', wrong='private/bad', score=1, wrong_score=0, empty_score=0)
    draft['evaluation'].update(rule='grading/rules.md', command=['./judge'], artifact='result', checks={'a': sample})
    checked = cli('connect', '--check', data=draft)
    assert not (work / 'project.toml').exists()
    if reference:
        old = cli('connect', '--check', data=draft, exe=reference)
        for key in ('program', 'scoring', 'split', 'budget'):
            assert checked[key] == old[key], (key, checked[key], old[key])
    assert cli('connect', '--apply', data=draft)['created']
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url

    def reply(body):
        assert 'private-limit' not in str(body) and 'public-b' not in str(body)
        if 'This is the portable file editor.' in body.get('system', ''):
            return json.dumps(dict(files={'config.json': '{"new":true}'}, reason='nominate'))
        assert 'Check a' in body['system'] and 'public-a' in str(body)
        return 'yes'

    stub.reply_text = reply
    try:
        preview = cli('plan')
        assert preview['checks'] == ['a'] and preview['not_selected'] == ['b']
        if reference:
            old = cli('plan', exe=reference)
            for key in ('budget', 'program', 'split', 'checks', 'not_selected', 'check_samples'):
                assert preview[key] == old[key], (key, preview[key], old[key])
        limit = work / 'cases/b/private/limit'
        limit.write_text('different')
        assert 'VALIDATION_COVERAGE' in str(cli('plan', '--test', code=1))
        limit.write_text('private-limit')
        proposal = cli('optimize', '--test')
        assert proposal['launch_ready'] and not stub.received
        launch = ('optimize', '--accept-plan', proposal['plan_id'], '--foreground')
        (work / 'runtime/extra').mkdir()
        assert 'PLAN_CHANGED' in str(cli(*launch, code=1))
        (work / 'runtime/extra').rmdir()
        trial = cli('try', 'a', code=1)
        assert cli('try', 'a', '--accept-plan', trial['plan_id'])['score'] == 1
        done = cli(*launch)
        assert done['reached'], done
        scene = work / '.hb/experiments/000001/state/frozen/scenario'
        assert (scene / 'practice/a/environment/nested/empty').is_dir()
        assert not (scene / 'practice/a/tests').exists() and not (scene / 'practice/b').exists()
        assert (scene / 'tasks/b/tests/case/limit').is_file() and not (scene / 'private').exists()
        assert not any(cli('verify').values())
        exported = work / 'exported'
        assert cli('export', str(exported))['version'] == 'v1'
        assert 'runtime/bin/agent' in (exported / 'README.md').read_text()
        assert json.loads((exported / 'harness/config.json').read_text()) == {'new': True}
        print('PASS: file program discovery, sparse checks, qualification, trial, delivery and export')
    finally:
        stub.stop()


def project_program(cli, env, work, reference, custom):
    env['HB_PROJECT_PYTHON'] = sys.executable
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    original = (work / 'prompt.txt').read_bytes()
    script = work / 'route.py'
    discover = ['connect']
    if custom:
        for old, new in [('tickets', 'raw'), ('answers', 'expected-files')]:
            tree = (work / old).rename(work / new)
            (tree / 'dev').rename(tree / 'tune')
            (tree / 'holdout').rename(tree / 'sealed')
        discover.extend(['--inputs', 'raw', '--labels', 'expected-files',
                         '--practice-value', 'tune', '--exam-value', 'sealed'])
        assert cli('connect', '--inputs', 'raw', code=1)['issues']
    preview = cli(*discover)
    draft = preview['draft']
    agent = draft['agent']
    assert agent['runtime'] == 'route.py' and agent['env'] == dict(
        url='SUPPORT_BASE_URL', key='SUPPORT_KEY', model='SUPPORT_MODEL'), preview
    if reference:
        old = cli(*discover, exe=reference)
        for k in ('draft', 'candidates', 'contract', 'issues', 'available_agents'):
            assert preview[k] == old[k], (k, preview[k], old[k])
    draft['evaluation']['scores'] = [1, 0, 0]
    extra = 'instructions/extra.txt'
    marker = work / 'invoked'
    changed = script
    if custom:
        (work / 'instructions/empty').mkdir(parents=True)
        (work / extra).write_text('initial')
        (work / 'support').mkdir()
        changed = work / 'support/__init__.py'
        changed.write_bytes(script.read_bytes())
        script.write_text(f'''import argparse, os, sys, support
from pathlib import Path
Path({str(marker)!r}).touch()
assert 'ANTHROPIC_AUTH_TOKEN' not in os.environ
assert os.getenv('SUPPORT_KEY') == os.environ['HB_MODEL_KEY']
parser = argparse.ArgumentParser()
parser.add_argument('-d', '--dir', required=True)
root = Path(parser.parse_args().dir)
assert (root / 'instructions/empty').is_dir()
assert (root / 'instructions/extra.txt').read_text() in ['initial', 'updated']
assert sys.stdin.read() == Path('input.txt').read_text()
support.main(root / 'prompt.txt', Path('input.txt'), Path('output'))
print(Path('output').read_text())
''')
        assert 'DEPENDENCY_REQUIRED' in str(cli('connect', '--check', data=draft, code=1))
        agent['files'] = ['support/']
        assert 'ARGUMENTS_REQUIRED' in str(cli('connect', '--check', data=draft, code=1))
        agent.update(editable=['prompt.txt', 'instructions/'], args=['--dir', '{harness}', '{stdin}', '{stdout}'])
        for path in ('expected-files/', 'route.py', 'support/', 'instructions/extra.txt'):
            invalid = dict(draft, agent=dict(agent, editable=agent['editable'] + [path]))
            assert cli('connect', '--check', data=invalid, code=1)['issues']
    source = changed.read_bytes()
    checked = cli('connect', '--check', data=draft)
    assert checked['program']['harness_args'] == ([2] if custom else [1])
    if reference:
        old = cli('connect', '--check', data=draft, exe=reference)
        for k in ('budget', 'scoring', 'program', 'split'):
            assert checked[k] == old[k], (k, checked[k], old[k])
    assert cli('connect', '--apply', data=draft)['created']

    def reply(body):
        if 'This is the portable file editor.' in body.get('system', ''):
            files = json.loads(body['messages'][0]['content'])['files']
            assert set(files) == ({'prompt.txt', extra} if custom else {'prompt.txt'})
            return json.dumps(dict(files={name: 'updated' for name in files}, reason='nominate'))
        return (work / draft['tasks']['labels'] / draft['tasks']['practice_dir'] / 'D01.json').read_text()

    stub.reply_text = reply
    try:
        proposal = cli('optimize', '--test')
        assert proposal['launch_ready'] and not marker.exists() and not stub.received
        launch = ('optimize', '--accept-plan', proposal['plan_id'], '--foreground')
        changed.write_bytes(source + b'\n# changed\n')
        assert cli(*launch, code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
        changed.write_bytes(source)
        config = work / 'project.toml'
        saved = config.read_bytes()
        for before, after in [(b'SUPPORT_KEY', b'NEW_KEY')] + ([(b'--dir', b'-d')] if custom else []):
            config.write_bytes(saved.replace(before, after))
            assert cli(*launch, code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
        config.write_bytes(saved)
        assert not marker.exists() and not stub.received
        trial = cli('try', 'D01', code=1)
        assert cli('try', 'D01', '--accept-plan', trial['plan_id'])['score'] == 1
        done = cli(*launch)
        assert done['reached'] and len(stub.received) == 4, done
        state = work / '.hb/experiments/000001/state'
        assert not (state / 'frozen/scenario/runtime/run').exists()
        assert (work / 'prompt.txt').read_bytes() == original and changed.read_bytes() == source
        assert not any(cli('verify').values())
        compare_history(state, cli('results'), json.loads(Path(done['report']['json']).read_bytes()))
        target = work / 'exported'
        assert cli('export', str(target))['version'] == 'v1'
        assert (target / 'harness/prompt.txt').read_text() == 'updated'
        assert 'route.py' in (target / 'README.md').read_text()
        if custom:
            assert marker.exists() and (target / 'harness' / extra).read_text() == 'updated'
            assert (work / extra).read_text() == 'initial'
        print('PASS: project program, validation, trial, delivery, export, custom arguments:', custom)
    finally:
        del env['HB_PROJECT_PYTHON']
        stub.stop()


def table_project(cli, env, work, reference, separate):
    from harness_builder import trial
    rows = [dict(number='样例 1', question='visible,\r\ninput', answer=dict(queue='PAY', priority='P1'), part='tune'),
            dict(number=123, question='second public input', answer=dict(queue='SUP', priority='P2'), part='tune'),
            dict(number='z', question='withheld-canary', answer=dict(queue='gold-canary', priority='P2'), part='sealed')]
    for row in rows:
        row['unmapped'] = 'omitted-canary'
    args = ['connect', '--agent', 'portable', '--input-field', 'question', '--label-field', 'answer', '--id-field', 'number']
    if separate:
        rows[0]['question'] = {'z': [1.0, '订单'], 'a': False}
        for name, selected in [('dev.jsonl', rows[:2]), ('reserved.jsonl', rows[2:])]:
            (work / name).write_text(''.join(json.dumps(row) + '\n' for row in selected))
        changed = work / 'reserved.jsonl'
        args += ['--table', 'dev.jsonl', '--reserved-table', 'reserved.jsonl']
    else:
        changed = work / 'data.csv'
        with changed.open('w', newline='', encoding='utf-8-sig') as stream:
            writer = csv.DictWriter(stream, fieldnames=list(rows[0]))
            writer.writeheader()
            for row in rows:
                writer.writerow(dict(row, answer=json.dumps(row['answer'])))
        args += ['--table', 'data.csv', '--split-field', 'part', '--practice-value', 'tune', '--exam-value', 'sealed']
    assert cli(*args, code=1)['issues'][0]['code'] == 'METRIC_SCOPE_REQUIRED'
    args.append('--per-case')
    preview = cli(*args)
    assert 'canary' not in json.dumps(preview) and 'visible' not in json.dumps(preview)
    if reference:
        old = cli(*args, exe=reference)
        for k in ('draft', 'cases', 'candidates', 'contract', 'issues', 'unselected'):
            assert old[k] == preview[k], (k, old[k], preview[k])
    draft = preview['draft']
    tasks = draft['tasks']
    first = tasks['practice'][0]
    assert first.startswith('case-') and tasks['practice'][1:] == ['123'] and tasks['exam'] == ['z']
    draft['evaluation']['scores'] = [1, 0, 0]
    invalid = dict(draft, tasks=dict(tasks, practice=['123', first]))
    assert cli('connect', '--check', data=invalid, code=1)['issues'][0]['code'] == 'SPLIT_REQUIRED'
    for name in {tasks['path'], changed.name}:
        invalid = dict(draft, materials={'paths': [name]})
        assert cli('connect', '--check', data=invalid, code=1)['issues']
    assert cli('connect', '--check', data=draft)['split']['exam'] == ['z']
    assert cli('connect', '--apply', data=draft)['created']
    assert 'canary' not in (work / 'project.toml').read_text()
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    seen = []

    def reply(body):
        seen.append(json.dumps(body))
        if 'This is the portable file editor.' in body.get('system', ''):
            return json.dumps(dict(files={'prompt.txt': 'table candidate'}, reason='nominate'))
        return json.dumps(rows[0]['answer'])

    stub.reply_text = reply
    try:
        initial = cli('plan')
        if reference:
            old = cli('plan', exe=reference)
            for k in ('budget', 'split', 'checks', 'check_samples', 'scoring', 'program', 'tasks'):
                assert old[k] == initial[k], (k, old[k], initial[k])
        plan = cli('optimize', '--test')
        assert plan['launch_ready'] and not seen and 'canary' not in json.dumps(plan)
        launch = ('optimize', '--accept-plan', plan['plan_id'], '--foreground')
        saved = changed.read_bytes()
        changed.write_bytes(saved.replace(b'gold-canary', b'other-canary'))
        assert cli('plan')['evaluation_id'] != initial['evaluation_id']
        assert cli(*launch, code=1)['issues'][0]['code'] == 'PLAN_CHANGED' and not seen
        changed.write_bytes(saved)
        assert cli('try', 'z', code=1)['issues']
        proposal = cli('try', first, code=1)
        assert cli('try', first, '--accept-plan', proposal['plan_id'])['score'] == 1
        expected = trial._cases(work, tasks)(first)
        assert expected.items() <= trial.read(work)[0].items()
        done = cli(*launch)
        assert done['reached'] and len(seen) == 4 and all('canary' not in body for body in seen)
        state = work / '.hb/experiments/000001/state'
        scene = state / 'frozen/scenario'
        question = rows[0]['question']
        text = json.dumps(question, ensure_ascii=False) if separate else question
        assert (scene / 'practice' / first / 'environment/input.txt').read_bytes() == text.encode()
        assert not (scene / 'practice/z').exists() and not list(scene.rglob(changed.name))
        assert 'gold-canary' in (scene / 'tasks/z/tests/case/label').read_text()
        assert not any(cli('verify').values())
        compare_history(state, cli('results'), json.loads(Path(done['report']['json']).read_bytes()))
        print('PASS: per-case table mappings, exposure, consent, private labels and delivery:', changed.suffix)
    finally:
        stub.stop()


def compare_history(state, result, actual):
    # The reference reader is used only by this test, never by the CLI.
    from harness_builder import report, results
    from harness_builder.state import read_state
    old = read_state(state, None)
    expected = report.build(old)
    assert expected.keys() == actual.keys()
    for field in expected.keys() - {'generated'}:
        assert expected[field] == actual[field], (field, expected[field], actual[field])
    summary = results.summary(old, expected)
    for field, value in summary.items():
        if field == 'outcome':
            value.pop('remaining_seconds')
            assert value.items() <= result[field].items(), (value, result[field])
        else:
            assert result[field] == value, (field, value, result[field])


def deliveries(cli, env, work, flags):
    stub = StubModel(key='private-canary').start()
    original = (work / 'prompt.txt').read_bytes()
    env['ANTHROPIC_BASE_URL'] = stub.url
    edits = []

    def reply(body):
        if 'This is the portable file editor.' not in body.get('system', ''):
            return '{}'
        context = json.loads(body['messages'][0]['content'])
        edits.append(context)
        if 'feedback' not in context:
            return json.dumps(dict(files={'prompt.txt': 'Candidate'}, test='D01', reason='trial'))
        return json.dumps(dict(files={'prompt.txt': 'Revised'}, reason='after practice'))

    stub.reply_text = reply
    try:
        restored = cli('optimize', '--resume', '000001')
        recovered = cli('optimize', '--resume', '000001', '--foreground', '--accept-plan', restored['plan_id'])
        assert recovered['reached'] and recovered['deadline'] == restored['resume_until']
        assert not (work / '.hb/experiments/000001/state/ledger/pending.jsonl').exists()
        for background in [True, False]:
            stub.delay = .08 if background else 0
            before = len(stub.received)
            plan = cli(*flags)
            number = plan['experiment']['id']
            extra = [] if background else ['--foreground']
            launch = cli(*flags, '--accept-plan', plan['plan_id'], *extra)
            assert launch['experiment'] == plan['experiment']
            if background:
                assert launch['detached'] and launch['pid'] and Path(launch['log']).exists()
                assert cli('results')['stage'] == 'running'
                assert cli('status', number)['go']['pid'] == launch['pid']
                assert cli('optimize', '--resume', number, code=1)['issues'][0]['code'] == 'ALREADY_RUNNING'
                for _ in range(150):
                    if cli('results', '--list')['experiments'][0]['stage'] != 'running':
                        break
                    time.sleep(.05)
                launch = json.loads(Path(launch['log']).read_text())
                assert launch['reached']
            else:
                assert launch['reached'] and launch['output']
            assert [s['step'] for s in launch['steps']] == ['check', 'baseline', 'develop', 'deliver']
            assert [s['skipped'] for s in launch['steps']] == [False, True, False, False]
            assert launch['steps'][1]['result'] is None
            assert launch['steps'][3]['result']['outcome'] == 'passed'
            result = cli('results', number)
            assert result['stage'] == 'delivered' and result['candidate'] == 'v2', result
            assert result['outcome']['deadline'] == launch['deadline'] and not result['exams']
            assert result['baseline']['covered'] == 0 and result['development_runs'] == 1
            assert result['practice']['common'] == 0 and result['practice']['delta'] is None
            assert result['practice']['unverified'] == ['D01', 'D02']
            costs = result['costs']
            assert costs['access_checks']['requests'] == 1 and costs['baseline']['requests'] == 0
            assert costs['development']['total']['requests'] == 3 and costs['delivery_trials']['requests'] == 1
            assert result['remaining_after_settled_usage']['requests'] == 37
            output = Path(result['output'])
            assert (output / 'harness/prompt.txt').read_text() == 'Revised'
            assert (work / 'prompt.txt').read_bytes() == original
            state = work / '.hb/experiments' / number / 'state'
            report = json.loads((output / 'report.json').read_bytes())
            assert report['costs'] == costs and report['scenario']['practice_tasks'] == ['D01', 'D02']
            compare_history(state, result, report)
            assert launch['report'] == cli('report', '--experiment', number)
            assert 'No blind exam' in Path(launch['report']['text']).read_text()
            assert cli('status')['development'] == report['development']
            assert not any(cli('verify', '--experiment', number).values())
            assert json.loads((output / 'delivery.json').read_bytes())['experiment'] == result['experiment']
            assert edits[-1]['feedback']['task'] == 'D01' and edits[-1]['files']['prompt.txt'] == 'Candidate'
            assert all({k.split('/')[0] for k in edit['practice']} == {'D01', 'D02'} for edit in edits)
            assert cli('optimize', '--resume', number, code=1)['issues'][0]['code'] == 'ALREADY_DELIVERED'
            assert len(stub.received) - before == 5
            (output / 'harness/prompt.txt').write_text('changed')
            assert cli('results')['output'] is None
            exported = work / f'export-{number}'
            row = cli('export', str(exported), '--experiment', number)
            assert row['version'] == 'v2' and (exported / 'harness/prompt.txt').read_text() == 'Revised'
            assert cli('export', str(exported), '--experiment', number, code=1)['issues'][0]['code'] == 'EXPORT_REFUSED'
            (exported / 'harness/prompt.txt').write_text('tampered')
            assert cli('export', str(work / f'export-tampered-{number}'), '--experiment', number)['version'] == 'v2'
            assert (work / f'export-tampered-{number}/harness/prompt.txt').read_text() == 'Revised'
            nonempty = work / f'nonempty-{number}'
            nonempty.mkdir()
            (nonempty / 'keep').write_text('x')
            assert cli('export', str(nonempty), '--experiment', number, code=1)['issues'][0]['code'] == 'EXPORT_REFUSED'
            link = work / f'link-{number}'
            link.symlink_to(nonempty, target_is_directory=True)
            for bad in (link, link / 'nested', state, state / 'subdir', state.parent):
                assert cli('export', str(bad), code=1)['issues'][0]['code'] == 'EXPORT_REFUSED'
            assert list(nonempty.iterdir()) == [nonempty / 'keep']
            meta = state / 'harness/versions/v2.json'
            meta.write_text('{}')
            assert cli('verify', code=1)['harness_versions']
            assert cli('export', str(work / 'broken'), code=1)['issues'][0]['code'] == 'EXPORT_REFUSED'
            assert not (work / 'broken').exists() and len(stub.received) - before == 5
        stub.fail_status = 503
        plan = cli(*flags)
        failed = cli(*flags, '--foreground', '--accept-plan', plan['plan_id'], code=1)
        assert not failed['reached'] and failed['stopped_at'] == 'check' and not failed['ready']
        assert cli('results')['output'] is None
        assert Path(failed['report']['json']).is_file()
        assert [s['step'] for s in failed['steps']] == ['check']
        stub.fail_status = None
        resume = ('optimize', '--resume', plan['experiment']['id'])
        assert cli(*resume)['plan_id'] == plan['plan_id']
        retry = cli(*resume, '--accept-plan', plan['plan_id'], '--foreground')
        assert retry['reached'] and retry['deadline'] == failed['deadline']
        assert cli('results')['costs']['access_checks']['requests'] == 2
        assert cli('results', '../other', code=1)['issues']
        env['HB_INTAKE_DEADLINE'] = str(int(time.time()) + 60)
        assert cli('results')['stage'] == 'delivered'
        assert cli('results', '--list')['experiments'] and cli('status')['ready']
        assert cli('report', code=1)['issues'][0]['code'] == 'INTAKE_ONLY'
        for cmd in [('view',), ('archive-baseline', '000001'), ('doctor', '--model', 'offline')]:
            assert cli(*cmd, code=1)['issues'][0]['code'] == 'INTAKE_ONLY'
        del env['HB_INTAKE_DEADLINE']
        print('PASS: standalone foreground and detached delivery, accounting, access failure and tamper detection')
    finally:
        stub.stop()


def experience_snapshots(cli, work, reference):
    from harness_builder.experience import ExperienceRepo
    from harness_builder.ledger import Ledger
    from harness_builder.harness_repo import tree_hash

    state = work / '.hb/experiments/000001/state'
    log = Ledger(state / 'ledger')
    repo = ExperienceRepo(state / 'knowledge', log)
    workspace = state / 'workspace'
    draft = workspace / 'experience'
    draft.mkdir(parents=True)
    (draft / 'GUIDE.md').write_text('Read the trace.')
    first = repo.share(workspace)
    log.append('experience_cited', version=first['version'], hash=first['hash'], sources=[dict(id='r0001')])
    (draft / 'GUIDE.md').write_text('Changed')
    (draft / 'probe').write_text('#!/bin/sh\nexit 1\n')
    (draft / 'probe').chmod(0o755)
    repo.share(workspace)
    before = tree_hash(state)
    for args in [(), ('e0',), ('e1',)]:
        explicit = ('--state', str(state), 'experience', *args)
        row = cli(*explicit)
        assert row == cli('experience', *args, '--experiment', '000001') == cli('experience', *args)
        if reference:
            old = cli(*explicit, exe=reference)
            assert row == old, (row, old)
        if args == ('e0',):
            assert row['hash'] == first['hash'] and row['citations'][0]['sources'][0]['id'] == 'r0001'
        elif args == ('e1',):
            assert row['files'][1]['executable']
        else:
            assert [v['version'] for v in row['versions']] == ['e0', 'e1']
    assert tree_hash(state) == before
    assert cli('experience', 'e2', code=1)['issues']
    path = state / 'knowledge/versions/e0/GUIDE.md'
    path.chmod(0o600)
    path.write_text('Different')
    assert cli('experience', 'e0', code=1)['issues']
    assert cli('experience', 'e1')['ready']
    print('PASS: verified read-only experience snapshots, citations and tamper rejection')


def drafts(cli, work, reference):
    project = work / 'project.toml'

    def compare(*args, code=0):
        row = cli(*args, code=code)
        if reference:
            old = cli(*args, code=code, exe=reference)
            assert old == row, (args, old, row)
        return row

    assert compare('init', '--hours', 'private-canary', code=2)['issues'][0]['code'] == 'USAGE_ERROR'
    assert compare('init', '--model', 'test', code=1)['next_action'] == 'request_scoring_rule'
    assert compare('plan', code=1)['plan_id'] is None
    for taskset, issue in [('alw', 'TASKS_REQUIRED'), ('analog-design-bench', 'SPLIT_PROPOSED')]:
        row = compare('init', '--tasks', 'cases', '--taskset', taskset, '--agent', 'portable', code=1)
        assert row['issues'][0]['code'] == issue, row
    assert not project.exists()
    (work / 'runtime').mkdir()
    (work / 'grading').mkdir()
    (work / 'grading/rules.md').write_text('Exact match')
    for tid in ['a', 'b', 'c']:
        args = ('tasks', 'new', tid, '--tasks', 'cases')
        row = cli(*args)
        folder = work / 'cases' / tid
        assert row['folder'] == str(folder) and row['files'] == ['instruction.md', 'input/input.txt', 'private/label']
        assert (folder / 'private/label').stat().st_mode & 0o777 == 0o600
        if reference:
            folder.rename(work / 'saved')
            assert cli(*args, exe=reference) == row
            shutil.rmtree(folder)
            (work / 'saved').rename(folder)
        (folder / 'instruction.md').write_text('Solve ' + tid)
    args = ('init', '--model', 'test', '--rule', 'grading/rules.md', '--hours', '0.5', '--requests', '23',
            '--practice', 'a', '--practice=b', '--exam', 'c')
    saved = cli(*args)
    assert saved['created'] and saved['cases'] == ['a', 'b', 'c']
    raw = project.read_bytes()
    if reference:
        project.unlink()
        assert cli(*args, exe=reference) == saved
        assert tomllib.loads(project.read_text()) == tomllib.loads(raw.decode())
        project.write_bytes(raw)
    assert compare(*args)['differences'] == []
    assert compare('init', '--model', 'other')['differences'] == ['agent.model', 'developer.model']
    assert 'agent.editable' in {i['path'] for i in compare('plan', code=1)['issues']}
    assert project.read_bytes() == raw and not (work / 'state').exists()
    assert cli('tasks', 'new', 'd')['folder'] == str(work / 'cases/d')
    project.write_text('[solver]\nproduct = "legacy"\n')
    assert compare('init', '--agent', 'portable')['differences'] == ['agent.product']
    assert project.read_text() == '[solver]\nproduct = "legacy"\n'
    print('PASS: scoring-first draft, task creation, named splits, reopen, legacy and plan diagnostics')


def exam_history_cycle(cli, state):
    # Construct historical records only. Never pass a private task to a solver.
    from harness_builder import exam
    from harness_builder.ledger import Ledger
    log = Ledger(state / 'ledger')
    scenario = log.last('scenario')['data']
    cfg = scenario['config']
    delivery = log.last('delivery_checked')['data']
    objects = [dict(name='baseline', version='v0', hash=log.entries('harness_saved')[0]['data']['hash']),
               dict(name='delivered', version=delivery['version'], hash=delivery['hash'])]
    start = dict(exam='x0001', objects=objects, tasks=log.last('split_locked')['data']['split']['exam'],
                 settings=cfg['exam'], limits=cfg['limits'], solver_model=cfg['models']['solver'],
                 solver_settings=cfg.get('solver_settings', {}), scenario_hash=scenario['hash'])
    log.append('exam_started', **start)
    assert cli('results')['stage'] == 'exam_incomplete'
    runs = []
    original = log.entries('run_finished')[0]['data']
    for i, (repeat, task, name) in enumerate(exam.slots(start)):
        area, run = 'exam/x0001', f'r{i+1:04d}'
        obj = next(o for o in objects if o['name'] == name)
        score = 0.25 if name == 'baseline' else 0.75
        row = dict(exam='x0001', repeat=repeat, task=task, object=name, version=obj['version'],
                   attempt=1, area=area, run=run, outcome='scored', score=score)
        record = dict(original, pool='exam', area=area, run=run, task=task, version=obj['version'],
                      hash=obj['hash'], score=score)
        log.append_batch([('run_finished', record), ('exam_run', row)])
        runs.append(row)
    log.append('exam_finished', exam='x0001', changed_since_start=[], results=exam.results(start, runs))
    result = cli('results')
    assert result['stage'] == 'examined' and result['next_action'] == 'review_exam'
    assert cli('results', '--list')['experiments'][0]['stage'] == 'examined'
    report = cli('report')
    assert 'No blind exam' not in Path(report['text']).read_text()
    compare_history(state, result, json.loads(Path(report['json']).read_text()))
    log.append('exam_closed', exam='x0001', changed_since_start=[], results={})
    assert cli('results', code=1)['issues'][0]['code'] == 'HISTORY_INVALID'
    print('PASS: historical exam progress, accounting, aggregate and report parity; duplicate close refused')


def exam_cycle(cli, env, work, draft):
    from harness_builder.ledger import Ledger
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    stub.reply_text = lambda body: (json.dumps(dict(files={'prompt.txt': 'Improved'}, reason='exam-test'))
                                    if 'This is the portable file editor.' in body.get('system', '') else '{}')
    sock_dir = tempfile.mkdtemp(prefix='hbe-')
    proc = None
    try:
        (work / 'tickets/holdout/H01.txt').write_text('Secret EXAM_IN_CANARY_8877\n')
        (work / 'answers/holdout/H01.json').write_text('{"queue":"EXAM_LBL_CANARY_5544","priority":"P1"}')
        cli('connect', '--apply', data=draft)
        cli('plan', '--test')
        store = work.parent / 'exam-store'
        init = cli('exam-server', 'init', '--store', str(store))
        fp = init['fingerprint']
        pack = cli('exam-server', 'pack', '--store', str(store), '--project', str(work))
        grant = cli('exam-server', 'grant', '--store', str(store), '--pack', pack['pack'], '--uses', '1')
        tok = work.parent / 'exam.token'
        tok.write_text(grant['token'] + '\n')
        tok.chmod(0o600)
        sock = Path(sock_dir) / 'e.sock'
        proc = subprocess.Popen([env['_BIN'], 'exam-server', 'serve', '--store', str(store), '--socket', str(sock)],
                                cwd=work, env={k: v for k, v in env.items() if k != '_BIN'},
                                stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        for _ in range(50):
            if sock.exists():
                break
            time.sleep(0.05)
        assert sock.exists()
        dev = work.parent / 'exam-dev'
        cli('exam-server', 'export-public', '--store', str(store), '--pack', pack['pack'],
            '--out', str(dev), '--backend', f'unix:{sock}', '--grant', grant['grant'], '--token-file', str(tok))
        saved_work = work
        run_env = {k: v for k, v in env.items() if k != '_BIN'}
        def dcli(*args, code=0):
            r = subprocess.run([env['_BIN'], '--json', *args], cwd=dev, env=run_env, capture_output=True, timeout=30)
            assert r.returncode == code, (args, r.returncode, r.stdout[:1500], r.stderr[:500])
            return json.loads(r.stdout)
        dcli('prepare', '--local', '--apply', '--model', 'offline')
        dplan = dcli('optimize', '--test', '--exam')
        assert dplan['target'] == 'exam' and dplan['ready'] and dplan['launch_ready']
        # Same-user test must be refused without explicit test switch.
        opt_only = dcli('optimize')
        dcli('optimize', '--foreground', '--accept-plan', opt_only['plan_id'])
        ref = dcli('exam', '--accept-plan', dcli('exam', code=1)['plan_id'], code=1)
        assert 'EXAM_NOT_ISOLATED' in str(ref), ref
        run_env['HB_EXAM_SAME_USER_TEST'] = '1'
        preview = dcli('exam', code=1)
        done = dcli('exam', '--accept-plan', preview['plan_id'])
        assert done['ready'] and done['results']['delivered']['counted'] == 2
        pub = Path(dcli('results')['output'])
        assert list(pub.glob('exam-*.json'))
        md = Path(done['report']['text']).read_text()
        assert '未隔离（同用户测试，非盲考）' in md
        for p in dev.rglob('*'):
            if p.is_file():
                b = p.read_bytes()
                assert b'EXAM_IN_CANARY_8877' not in b and b'EXAM_LBL_CANARY_5544' not in b, p
        # Uses exhausted on second exam attempt.
        assert dcli('exam', '--accept-plan', preview['plan_id'], code=1)['issues'][0]['code'] == 'USES_EXHAUSTED'
        # Development resume refused after exam started.
        assert 'closed after an exam starts' in str(dcli('optimize', '--resume', '000001', code=1))
        # Verify combined `optimize --exam --foreground` in a single command on a fresh grant.
        grant_c = cli('exam-server', 'grant', '--store', str(store), '--pack', pack['pack'], '--uses', '1')
        tok_c = work.parent / 'exam_combo.token'
        tok_c.write_text(grant_c['token'] + '\n')
        tok_c.chmod(0o600)
        dev_c = work.parent / 'combo-dev'
        cli('exam-server', 'export-public', '--store', str(store), '--pack', pack['pack'],
            '--out', str(dev_c), '--backend', f'unix:{sock}', '--grant', grant_c['grant'], '--token-file', str(tok_c))
        def ccli(*args, code=0):
            r = subprocess.run([env['_BIN'], '--json', *args], cwd=dev_c, env=run_env, capture_output=True, timeout=30)
            assert r.returncode == code, (args, r.returncode, r.stdout[:1500], r.stderr[:500])
            return json.loads(r.stdout)
        ccli('prepare', '--local', '--apply', '--model', 'offline')
        cplan = ccli('optimize', '--test', '--exam')
        assert cplan['target'] == 'exam' and cplan['ready'] and cplan['launch_ready']
        cdone = ccli('optimize', '--exam', '--foreground', '--accept-plan', cplan['plan_id'])
        assert cdone['reached'] is True and cdone['target'] == 'exam', cdone
        cres = ccli('results')
        assert cres['stage'] == 'examined' and cres['exams'][-1]['status'] == 'finished', cres
        for p in dev_c.rglob('*'):
            if p.is_file():
                b = p.read_bytes()
                assert b'EXAM_IN_CANARY_8877' not in b and b'EXAM_LBL_CANARY_5544' not in b, p
        # Also verify study exam end-to-end on a fresh grant.
        grant2 = cli('exam-server', 'grant', '--store', str(store), '--pack', pack['pack'], '--uses', '1')
        tok2 = work.parent / 'exam2.token'
        tok2.write_text(grant2['token'] + '\n')
        tok2.chmod(0o600)
        dev2 = work.parent / 'study-dev'
        cli('exam-server', 'export-public', '--store', str(store), '--pack', pack['pack'],
            '--out', str(dev2), '--backend', f'unix:{sock}', '--grant', grant2['grant'], '--token-file', str(tok2))
        def scli(*args, code=0):
            r = subprocess.run([env['_BIN'], '--json', *args], cwd=dev2, env=run_env, capture_output=True, timeout=30)
            assert r.returncode == code, (args, r.returncode, r.stdout[:1500], r.stderr[:500])
            return json.loads(r.stdout)
        scli('prepare', '--local', '--apply', '--model', 'offline')
        scli('plan', '--test')
        sp = scli('study', 'plan')
        scli('study', 'run', '--accept-plan', sp['plan_id'])
        sealed = scli('study', 'seal')
        assert sealed['plan_id'] and sealed['next_action'] == 'confirm_common_exam'
        sexam = scli('study', 'exam', '--accept-plan', sealed['plan_id'])
        assert sexam['ready'] and 'r001' in sexam['results'] and 'baseline' in sexam['results']
        sres = scli('study', 'results')
        assert sres['exam']['status'] == 'finished', sres
        print('PASS: blind exam domain, zero canary leak, same-user refusal, unisolated marker, study exam and uses limit')
    finally:
        if proc:
            proc.terminate()
            proc.wait(timeout=5)
        shutil.rmtree(sock_dir, ignore_errors=True)
        stub.stop()


def staged_cycle(cli, env, work, draft):
    from harness_builder.ledger import Ledger
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    edits = []

    def reply(body):
        if 'This is the portable file editor.' in body.get('system', ''):
            edits.append(1)
            return json.dumps(dict(files={'prompt.txt': 'Staged'}, reason='staged'))
        return '{}'

    stub.reply_text = reply
    try:
        cli('connect', '--apply', data=draft)
        cli('optimize', '--test')
        full = cli('optimize')
        narrow = cli('optimize', '--until', 'baseline')
        assert narrow['target'] == 'baseline' and narrow['plan_id'] != full['plan_id']
        assert narrow['next_command'][-2:] == ['--until', 'baseline'] and full['plan_id'] not in json.dumps(narrow)
        for bad in [('--until', 'baseline', '--accept-plan', full['plan_id']),
                    ('--until', 'develop', '--accept-plan', narrow['plan_id']),
                    ('--accept-plan', narrow['plan_id'])]:
            assert cli('optimize', *bad, code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
        for bad in [('--until', 'exam'), ('--until', 'baseline', '--until', 'develop'), ('--until',)]:
            assert cli('optimize', *bad, code=2)['issues'][0]['code'] == 'USAGE_ERROR'
        assert cli('go', '--sandbox', 'local', code=2)['issues'][0]['code'] == 'USAGE_ERROR'
        assert not (work / '.hb/experiments').exists()
        launch = cli('optimize', '--until', 'baseline', '--accept-plan', narrow['plan_id'])
        assert launch['detached'] and launch['target'] == 'baseline'
        for _ in range(200):
            if cli('results', '--list')['experiments'][0]['stage'] != 'running':
                break
            time.sleep(.05)
        listed = cli('results', '--list')['experiments'][0]
        assert listed['stage'] == 'baseline_reached', listed
        first = cli('results')
        assert first['stage'] != 'delivered' and first['output'] is None and first['outcome']['code'] == 'STAGE_REACHED'
        calls = len(stub.received)
        assert calls == 1 + len(draft['tasks']['practice']) and not edits
        resume = cli('optimize', '--resume', '000001', '--until', 'develop')
        assert resume['target'] == 'develop' and resume['resume_until'] == launch['deadline']
        assert cli('go', '--resume', '000001', '--until', 'develop', '--accept-plan', narrow['plan_id'], code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
        developed = cli('go', '--resume', '000001', '--until', 'develop', '--accept-plan', resume['plan_id'])
        assert developed['reached'] and developed['target'] == 'develop' and developed['output'] is None
        assert developed['next_command'][-3:] == ['optimize', '--resume', '000001']
        assert [s['step'] for s in developed['steps']] == ['check', 'baseline', 'develop']
        assert cli('results')['stage'] == 'nominated' and edits
        final = cli('optimize', '--resume', '000001')
        assert final['plan_id'] == full['plan_id'] and final['target'] == 'deliver'
        done = cli('optimize', '--resume', '000001', '--foreground', '--accept-plan', final['plan_id'])
        assert done['reached'] and done['output'] and done['deadline'] == launch['deadline']
        result = cli('results')
        assert result['stage'] == 'delivered' and result['costs']['baseline']['requests'] == len(draft['tasks']['practice'])
        assert result['costs']['access_checks']['requests'] == 1
        assert cli('optimize', '--resume', '000001', code=1)['issues'][0]['code'] == 'ALREADY_DELIVERED'
        state = work / '.hb/experiments/000001/state'
        ledger = Ledger(state / 'ledger')
        assert len(ledger.entries('baseline_run')) == len(draft['tasks']['practice'])
        assert [e['data']['target'] for e in ledger.entries('workflow_authorized')] == ['baseline', 'develop', 'deliver']
        assert [e['data']['target'] for e in ledger.entries('workflow_finished')] == ['baseline', 'develop', 'deliver']
        compare_history(state, result, json.loads(Path(done['report']['json']).read_text()))
        assert not any(cli('verify').values())
        print('PASS: staged go until baseline and develop, scoped approvals, same clock, no repeated baseline, delivery')
    finally:
        stub.stop()


def precompute_then_deliver(cli):
    plan = cli('optimize', '--test', '--until', 'baseline')
    first = cli('optimize', '--until', 'baseline', '--foreground', '--accept-plan', plan['plan_id'])
    assert first['reached']
    resume = ('optimize', '--resume', plan['experiment']['id'])
    return cli(*resume, '--foreground', '--accept-plan', cli(*resume)['plan_id'])


def baseline_cycle(cli, env, work, draft):
    from harness_builder import baseline_import
    from harness_builder.ledger import Ledger
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    stub.reply_text = lambda body: (json.dumps(dict(files={'prompt.txt': 'Change'}, reason='test'))
                                   if 'This is the portable file editor.' in body.get('system', '') else '{}')
    try:
        cli('connect', '--apply', data=draft)
        assert cli('doctor')['ready'] and not stub.received
        first = precompute_then_deliver(cli)
        assert first['reached']
        page = Path(cli('view', '--experiment', '000001'))
        assert page.stat().st_mode & 0o777 == 0o600 and 'private-canary' not in page.read_text()
        assert '只读快照' in page.read_text() and 'v0' in page.read_text()
        archived = cli('archive-baseline', '000001')
        exam_history_cycle(cli, work / '.hb/experiments/000001/state')
        digest = archived['baseline_sha256']
        directory = Path(archived['directory'])
        assert baseline_import.archive_hash(directory) == digest
        cli('archive-baseline', '000001', code=1)
        cli('plan', code=1)
        config = work / 'project.toml'
        config.write_text(config.read_text().replace('[evaluation]', f'[evaluation]\nbaseline_sha256 = "{digest}"'))
        approved = cli('optimize')
        count = len(draft['tasks']['practice'])
        assert approved['budget']['baseline'] == dict(runs=0, max_runs=0, reused=count)
        assert approved['baseline_import'] == archived['baseline_import']
        before = len(stub.received)
        run = cli('optimize', '--foreground', '--accept-plan', approved['plan_id'])
        assert run['reached'] and len(stub.received) - before == 3, run
        assert run['steps'][1] == dict(step='baseline', skipped=True, result=dict(reused=count))
        state = work / '.hb/experiments/000002/state'
        ledger = Ledger(state / 'ledger')
        assert len(ledger.entries('baseline_run')) == count and len(ledger.entries('baseline_imported')) == 1
        assert not any(e['data']['pool'] == 'baseline' for e in ledger.entries('run_started'))
        result = cli('results')
        assert result['baseline']['covered'] == count and result['costs']['baseline']['requests'] == 0
        report = json.loads(Path(run['report']['json']).read_text())
        assert report['development']['reused_baseline']['count'] == count
        compare_history(state, result, report)
        assert not any(cli('verify').values())
        (state / 'dev/runs/r0001').chmod(0o700)
        (state / 'dev/runs/r0001/extra').touch()
        assert cli('verify', code=1)['baseline_import']
        stub.reply_model = 'unexpected-model'
        approved = cli('optimize')
        bad = cli('optimize', '--foreground', '--accept-plan', approved['plan_id'], code=1)
        assert bad['stopped_at'] == 'check' and 'response model differs' in str(bad)
        (directory / '__pycache__').mkdir()
        cli('plan', code=1)
        print('PASS: approved native baseline archive, zero replay or recharge, model drift and tamper refusal')
    finally:
        stub.stop()


def study_cycle(cli, env, work, draft):
    from harness_builder import study
    from harness_builder.ledger import Ledger
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    calls = []

    def reply(body):
        if 'This is the portable file editor.' in body.get('system', ''):
            calls.append(body['system'])
            return json.dumps(dict(files={'prompt.txt': 'Study edit'}, reason='study'))
        return '{}'

    stub.reply_text = reply
    try:
        cli('connect', '--apply', data=draft)
        cli('study', 'plan', code=1)
        cli('plan', '--test')
        notes = work / 'study-notes'
        notes.mkdir()
        (notes / 'idea.md').write_text('reviewed material')
        guide = work.parent / 'researcher/.hb/experiments/000001/state/researcher/versions/r1'
        for name, flags in [('methods', ()), ('guides', ('--researcher', str(guide))),
                            ('notes', ('--experience', str(notes)))]:
            root = work / '.hb/studies' / name
            prefix = ('--state', str(root), 'study')
            proposal = cli(*prefix, 'plan', *flags)
            assert 'exam' not in proposal['budget_per_round']
            assert not root.exists()
            assert cli(*prefix, 'run', *flags, '--accept-plan', 'wrong', code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
            assert not root.exists()
            accepted = (*prefix, 'run', '--accept-plan', proposal['plan_id'])
            assert cli(*accepted, *flags)['next_action'] == 'seal'
            assert cli(*prefix, 'status') == study.status(root)
            before = len(stub.received)
            if name == 'notes':
                (notes / 'idea.md').unlink()
                for n in (1, 2):
                    materials = root / f'rounds/r00{n}/frozen/materials'
                    assert bool(list(materials.rglob('idea.md'))) == (n == 2)
            if name == 'guides':
                assert ['private selected guide' in text for text in calls[-2:]] == [False, True]
            cli(*accepted)
            assert len(stub.received) == before
            sealed = cli(*prefix, 'seal')
            assert sealed == cli(*prefix, 'seal')
            assert len(sealed['start']['objects']) == 3, sealed
            assert cli(*prefix, 'status') == study.status(root)
            result = cli(*prefix, 'results')
            assert result['delivered'] == 2 and result['exam'] is None
            assert all(row['delta'] is None for row in result['rounds'])
            if flags:
                assert result['transfer']['complete_pairs'] == 0
            cli(*accepted, code=1)
            assert cli(*prefix, 'exam', '--accept-plan', sealed['plan_id'], code=1)['issues'][0]['code'] == 'EXAM_REFUSED'
            assert not Ledger(root / 'ledger').last('exam_started') and len(stub.received) == before
            manifest = root / 'rounds/r001/harness/versions/v1/MANIFEST.md'
            manifest.chmod(0o600)
            manifest.write_text('tampered')
            cli(*prefix, 'seal', code=1)
        print('PASS: paired study approvals, frozen transfers, resume, status parity, seal and tamper refusal')
    finally:
        stub.stop()


def researcher_cycle(cli, env, work, draft):
    from harness_builder import evidence
    from harness_builder.ledger import Ledger
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    dev = dict(draft['developer'], method='research-v2')
    cli('connect', '--apply', data=dict(draft, developer=dev, limits={'parallel_runs': 2}))
    requests, solvers, workers = [], [], []
    pair = threading.Barrier(2, timeout=4)
    guide = 'private selected guide {practice}'
    draft_only = 'private later draft'
    actions = [dict(action='save', guide=guide), dict(action='save'), dict(action='list'),
               dict(action='diff', left='r0', right='r1'),
               dict(action='restore', version='r1', to='candidates/notes'),
               dict(action='save', guide=draft_only), dict(action='use', version='r1')]

    def reply(body):
        if body.get('system', '').startswith('You are a delegated developer.'):
            workers.append(body)
            pair.wait()
            return 'private worker: ' + ('saved' if guide in body['system'] else 'draft')
        if 'This is the portable file editor.' not in body.get('system', ''):
            solvers.append(body)
            return '{}'
        requests.append((body['system'], json.loads(body['messages'][0]['content'])))
        if len(requests) == 7:
            return json.dumps(dict(op='worker', args={'jobs': [dict(brief='first', researcher='r1', timeout=10),
                                                               dict(brief='second', researcher='draft')]}))
        if len(requests) == 8:
            return json.dumps(dict(op='researcher', args=actions[-1]))
        if len(requests) <= len(actions):
            return json.dumps(dict(op='researcher', args=actions[len(requests)-1]))
        if len(requests) == 9:
            return 'invalid response'
        return json.dumps(dict(files={'prompt.txt': 'After rollback'}, reason='final'))

    stub.reply_text = reply
    try:
        plan = cli('optimize', '--test')
        result = cli('optimize', '--accept-plan', plan['plan_id'], '--foreground')
        assert result['reached'] and len(requests) == 10, result
        state = work / '.hb/experiments/000001/state'
        ledger = Ledger(state / 'ledger')
        versions = state / 'researcher/versions'
        observed = [row['observation']['result'] for _, row in requests[1:7]]
        assert observed[0] == observed[1] and observed[0]['version'] == 'r1'
        assert observed[2]['selected'] == 'r0' and len(observed[2]['versions']) == 2
        assert observed[3] == evidence.diff(versions / 'r0', versions / 'r1')
        assert observed[4] == ledger.last('researcher_restored')['data'] and observed[5]['version'] == 'r2'
        assert (state / 'workspace/candidates/notes/GUIDE.md').read_text() == guide
        assert (state / 'workspace/researcher/GUIDE.md').read_text() == draft_only
        assert len(workers) == 2 and all((guide in w['system']) != (draft_only in w['system']) for w in workers)
        jobs = requests[7][1]['observation']['result']['jobs']
        assert [j['result'] for j in jobs] == ['private worker: saved', 'private worker: draft'], jobs
        assert jobs[0]['directory'] != jobs[1]['directory']
        assert len(ledger.entries('research_worker_finished')) == 2
        for job in jobs:
            folder = Path(job['directory'])
            assert job['ok'] and (folder / 'home').is_dir() and (folder / 'result.md').read_text() == job['result']
            assert json.loads((folder / 'receipt.json').read_text()) == {k: v for k, v in job.items() if k != 'result'}
        assert guide in requests[8][0] and draft_only not in requests[8][0]
        assert guide not in requests[9][0] and draft_only not in requests[9][0]
        statuses = [requests[i][1]['status'] for i in (0, 8, 9)]
        assert [s['researcher'] for s in statuses] == ['r0', 'r1', 'r0']
        assert [s['budget']['used']['requests'] for s in statuses] == [0, 10, 11]
        assert statuses[2]['dev_time']['remaining_seconds'] < statuses[1]['dev_time']['remaining_seconds']
        report = json.loads(Path(result['report']['json']).read_text())
        research = report['development']['researcher']
        assert research['selected'] == 'r0' and research['versions']['count'] == 3
        assert [s['rolled_back'] for s in research['sessions']] == [False, True, False]
        assert research['selections']['count'] == 2 and 'rolled back' in Path(result['report']['text']).read_text()
        assert cli('status')['development']['researcher'] == research
        compare_history(state, cli('results'), report)
        assert not any(cli('verify').values())
        for private in (guide, draft_only, 'private worker:'):
            assert private not in str(report) and private not in str(solvers)
        assert not list((state.parent / 'output').rglob('GUIDE.md'))
        (versions / 'r0.json').unlink()
        assert cli('verify', code=1)['researcher_versions'][0].startswith('r0:')
        print('PASS: researcher revisions, parallel workers, next-session switch, rollback, shared budget and private guides')
    finally:
        stub.stop()


def batch_cycle(cli, env, work, draft):
    from harness_builder.ledger import Ledger
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    dev = dict(draft['developer'], method='research-v2')
    cli('connect', '--apply', data=dict(draft, developer=dev))
    requests = []
    tasks = ['D02', 'D01']

    def reply(body):
        if 'This is the portable file editor.' not in body.get('system', ''):
            return '{}'
        requests.append(json.loads(body['messages'][0]['content']))
        if len(requests) == 1:
            return json.dumps(dict(files={'prompt.txt': 'Batch'}, reason='batch', save=True))
        if len(requests) == 2:
            return json.dumps(dict(op='run-many', args=dict(version='v1', tasks=tasks, no_wait=True)))
        if len(requests) in (3, 4):
            return json.dumps(dict(op='wait', args=dict(id=requests[2]['observation']['result']['id'])))
        if len(requests) == 5:
            return json.dumps(dict(op='run-many', args=dict(version='v1', tasks=tasks[:1])))
        return json.dumps(dict(op='deliver', args=dict(version='v1')))

    stub.reply_text = reply
    try:
        plan = cli('optimize', '--test')
        result = cli('optimize', '--accept-plan', plan['plan_id'], '--foreground')
        assert result['reached'] and len(requests) == 6, result
        state = work / '.hb/experiments/000001/state'
        ledger = Ledger(state / 'ledger')
        assert requests[2]['observation']['result']['status'] == 'queued'
        first = requests[3]['observation']['result']
        second = requests[5]['observation']['result']
        assert requests[4]['observation']['result'] == first
        assert [entry['data'] for entry in ledger.entries('batch_done')] == [first, second]
        assert [child['task'] for child in first['children']] == tasks
        review = first['practice_review']
        assert review['common'] == 0 and review['delta'] is None
        assert review['gaps']['missing_left'] == 2 and len(second['children']) == 1
        children = first['children'] + second['children']
        assert all(row['status'] == 'finished' and row['score'] == 0 for row in children)
        assert len({row['run'] for row in children}) == 3
        stats = cli('results')
        assert stats['development_runs'] == 3
        compare_history(state, stats, json.loads(Path(result['report']['json']).read_text()))
        assert not any(cli('verify').values())
        print('PASS: ordered practice batches, async wait, repeat receipt, synchronous batch and accounting')
    finally:
        stub.stop()


def candidate_cycle(cli, env, work, draft):
    from harness_builder import evidence
    from harness_builder.ledger import Ledger
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    dev = dict(draft['developer'], method='research-v2')
    cli('connect', '--apply', data=dict(draft, developer=dev))
    requests = []
    pair = dict(left='v1', right='v2')
    replies = [dict(files={'prompt.txt': 'First'}, reason='one', save=True),
               dict(op='run', args=dict(version='v1', task='D01')),
               dict(files={'prompt.txt': 'Second'}, reason='two', test='D01', seconds=1),
               dict(op='run', args=dict(version='v2', task='D01')),
               dict(op='compare', args=pair), dict(op='diff', args=pair),
               dict(op='restore', args=dict(version='v1', to='candidates/first')),
               dict(op='deliver', args=dict(version='v1'))]

    def reply(body):
        if 'This is the portable file editor.' not in body.get('system', ''):
            return '{}'
        requests.append(json.loads(body['messages'][0]['content']))
        return json.dumps(replies[min(len(requests), len(replies)) - 1])

    stub.reply_text = reply
    try:
        plan = cli('optimize', '--test')
        result = cli('optimize', '--accept-plan', plan['plan_id'], '--foreground')
        assert result['reached'] and len(requests) == len(replies), result
        state = work / '.hb/experiments/000001/state'
        ledger = Ledger(state / 'ledger')
        versions = state / 'harness/versions'
        assert requests[1]['observation']['result']['version'] == 'v1'
        assert requests[2]['observation']['result']['version'] == 'v1'
        assert requests[3]['feedback']['shortened'] and requests[3]['feedback']['version'] == 'v2'
        review = requests[5]['observation']['result']
        assert review['common'] == 1 and review['excluded']['D01']['v2']['shortened'] == [requests[3]['feedback']['run']]
        assert review == evidence.review(ledger.entries(), ['D01', 'D02'], **pair), review
        assert requests[6]['observation']['result'] == evidence.diff(versions / 'v1', versions / 'v2')
        assert requests[7]['observation']['result'] == ledger.last('version_restored')['data']
        assert (state / 'workspace/candidates/first/prompt.txt').read_text() == 'First'
        assert (state / 'workspace/harness/prompt.txt').read_text() == 'Second'
        stats = cli('results')
        assert stats['candidate'] == 'v1' and stats['development_runs'] == 3
        compare_history(state, stats, json.loads(Path(result['report']['json']).read_text()))
        assert not any(cli('verify').values())
        print('PASS: saved versions, shortened probe, arbitrary comparison, diff, restore and earlier nomination')
    finally:
        stub.stop()


def prediction_cycle(cli, env, work, draft):
    from harness_builder.ledger import Ledger
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    dev = dict(draft['developer'], method='research-v2')
    cli('connect', '--apply', data=dict(draft, developer=dev))
    requests = []
    expect = dict(why='private primary', min=1, alternatives=[dict(why='private alternative', max=0)])
    revision = dict(why='private revision', min=0, max=0, revises='s0001')
    replies = [dict(op='score', args=dict(task='D01', submission='{}', expect=expect)),
               dict(files={'prompt.txt': 'Test'}, reason='test', test='D01', expect=revision),
               dict(op='history', args=dict(task='D01', offset=0, limit=1)),
               dict(op='predictions', args=dict(task='D01', limit=1)),
               dict(op='predictions', args=dict(offset=1)),
               dict(files={}, reason='test')]

    def reply(body):
        if 'This is the portable file editor.' not in body.get('system', ''):
            return '{}'
        requests.append(json.loads(body['messages'][0]['content']))
        return json.dumps(replies[len(requests) - 1]) if len(requests) <= len(replies) else json.dumps(replies[-1])

    stub.reply_text = reply
    try:
        plan = cli('optimize', '--test')
        result = cli('optimize', '--accept-plan', plan['plan_id'], '--foreground')
        assert result['reached'] and len(requests) == len(replies)
        probe = requests[1]['observation']['result']
        assert probe['id'] == 's0001' and probe['prediction'] == dict(expect=expect, actual=0, outcome='missed', matches=[1])
        tested = requests[2]['feedback']
        assert tested['prediction'] == dict(expect=revision, actual=0, outcome='met')
        assert tested['practice_review']['common'] == 0 and 'misses_without_rerun' not in tested['practice_review']
        run = tested['run']
        history = requests[3]['observation']['result']
        assert history['rows'][0]['run'] == run and history['next_offset'] is None
        page = requests[4]['observation']['result']
        assert page['rows'][0]['id'] == run and page['next_offset'] == 1
        assert requests[5]['observation']['result']['rows'][0]['prediction'] == probe['prediction']
        state = work / '.hb/experiments/000001/state'
        ledger = Ledger(state / 'ledger')
        assert ledger.last('score_started')['data']['prediction'] == {'expect': expect}
        assert ledger.last('run_started')['data']['pool'] == 'delivery'
        assert [e['data']['prediction'] for e in ledger.entries('run_started') if 'prediction' in e['data']] == [{'expect': revision}]
        report = json.loads(Path(result['report']['json']).read_text())
        assert 'private primary' not in str(report) and 'private alternative' not in str(report) and 'private revision' not in str(report)
        assert report['development']['last_nomination']['misses_without_rerun'] == []
        assert report['development']['predictions'][1]['matches'] == [1]
        stats = cli('results')
        assert stats['development_runs'] == stats['scorings'] == 1
        compare_history(state, stats, report)
        assert not any(cli('verify').values())
        print('PASS: prospective probe, revised prediction, practice history, pagination and redacted report parity')
    finally:
        stub.stop()


def experience_transfer(cli, env, work, draft):
    from harness_builder.experience import inspect
    from harness_builder.ledger import Ledger
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    dev = dict(draft['developer'], method='research-v2')
    proposal = dict(draft, developer=dev, materials={'paths': []})
    cli('connect', '--apply', data=proposal)
    requests = []
    note = 'Check each field independently.'

    def reply(body):
        if 'This is the portable file editor.' not in body.get('system', ''):
            return '{}'
        context = json.loads(body['messages'][0]['content'])
        requests.append(context)
        edit = dict(files={'prompt.txt': 'Candidate'}, reason='practice only')
        if context['materials']:
            edit['review'] = dict(material='000000', decision='adapt', why='private rationale')
        elif 'feedback' not in context:
            edit['test'] = 'D01'
        else:
            edit['share'] = dict(note=note, scope='Structured results.', recheck='Schema changes.',
                                 sources=[context['feedback']['run']])
        return json.dumps(edit)

    stub.reply_text = reply
    try:
        plan = cli('optimize', '--test')
        first = cli('optimize', '--foreground', '--accept-plan', plan['plan_id'])
        assert first['reached'] and len(requests) == 2
        state = work / '.hb/experiments/000001/state'
        detail = cli('experience', 'e0')
        assert inspect(state, 'e0').items() <= detail.items()
        assert detail['citations'][0]['sources'][0]['id'] == requests[-1]['feedback']['run']
        assert not any(cli('verify').values())
        assert json.loads(Path(first['report']['json']).read_text())['development']['experience']['count'] == 1
        assert not (Path(first['output']) / 'harness/GUIDE.md').exists()
        guide = Path(detail['directory']) / 'GUIDE.md'
        text = guide.read_text()
        assert note in text and 'D01' not in text and requests[-1]['feedback']['run'] not in text
        before = cli('optimize')
        assert not before['materials']
        config = work / 'project.toml'
        original = config.read_text()
        assert 'paths = []' in original
        config.write_text(original.replace('paths = []', 'paths = ' + json.dumps([detail['directory']])))
        selected = cli('optimize')
        assert selected['materials'] == [dict(name='e0', **{k: detail[k] for k in ('version','hash','record')})]
        assert selected['plan_id'] != before['plan_id']
        assert cli('optimize', '--foreground', '--accept-plan', before['plan_id'], code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
        guide.chmod(0o600)
        guide.write_text('tampered')
        assert cli('optimize', '--foreground', '--accept-plan', selected['plan_id'], code=1)['issues']
        assert cli('verify', code=1)['experience_versions']
        guide.write_text(text)
        guide.chmod(0o400)
        assert not (work / '.hb/experiments/000002').exists()
        second = cli('optimize', '--foreground', '--accept-plan', selected['plan_id'])
        assert second['reached'] and len(requests) == 3
        assert requests[-1]['materials'] == {'000000/e0/GUIDE.md': text}
        assert detail['record'] not in str(requests[-1]) and detail['directory'] not in str(requests[-1])
        report = json.loads(Path(second['report']['json']).read_text())
        review, = report['development']['experience_reviews']
        assert review['decision'] == 'adapt' and review['hash'] == detail['hash']
        assert 'private rationale' not in str(report)
        assert 'private rationale' not in (Path(second['output']) / 'report.json').read_text()
        rendered = Path(second['report']['text']).read_text()
        assert 'adapt' in rendered and 'private rationale' not in rendered
        log = Ledger(work / '.hb/experiments/000002/state/ledger')
        assert log.last('experience_reviewed')['data']['why'] == 'private rationale'
        assert not cli('experience')['versions'] and not any(cli('verify').values())
        print('PASS: explicit experience transfer, citations, plan binding, tamper refusal and private review')
    finally:
        stub.stop()


def research_methods(cli, env, work, draft):
    from harness_builder import method
    stub = StubModel(key='private-canary').start()
    env['ANTHROPIC_BASE_URL'] = stub.url
    config = work / 'project.toml'
    dev = dict(draft['developer'])
    dev.pop('requests', None)
    for name in ('default', 'research-v1', 'other'):
        assert cli('connect', '--check', data=dict(draft, developer=dict(dev, method=name)), code=1)['issues']
    dev['method'] = 'research-v2'
    assert cli('connect', '--check', data=dict(draft, developer=dict(dev, requests=0)), code=1)['issues']
    cli('connect', '--apply', data=dict(draft, developer=dev))
    original = config.read_text()
    requests = []

    def reply(body):
        if 'This is the portable file editor.' not in body.get('system', ''):
            return '{}'
        requests.append(body)
        edit = dict(files={'prompt.txt': 'Changed'}, reason='practice review')
        if mode == 'time' and len(requests) == 1:
            edit['test'] = 'D01'
        if mode == 'time' and len(requests) == 2:
            (work / '.hb/experiments' / plan['experiment']['id'] / 'state/workspace/research/progress.md').write_text('handoff')
            return 'invalid edit'
        if mode in ('fallback', 'exhausted'):
            edit['test'] = 'D01'
        if mode == 'fallback':
            edit['fallback'] = 'v0'
        return json.dumps(edit)

    stub.reply_text = reply
    try:
        prev = None
        for mode in ('v1', 'time', 'fallback', 'exhausted'):
            name = 'research-v1' if mode == 'v1' else 'research-v2'
            text = original.replace('research-v2', name)
            if mode != 'time':
                text = text.replace('[developer]', '[developer]\nrequests = 2')
            config.write_text(text)
            plan = cli('optimize', '--test')
            assert plan['method'] == name and plan['method_id'] == method.load(name)['method_id']
            assert ('requests' not in plan['budget']['developer']) == (mode == 'time')
            if prev:
                assert cli('optimize', '--accept-plan', prev, '--foreground', code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
            prev = plan['plan_id']
            requests.clear()
            result = cli('optimize', '--accept-plan', prev, '--foreground', code=1 if mode == 'exhausted' else 0)
            assert len(requests) == (3 if mode == 'time' else 1), len(requests)
            context = json.loads(requests[0]['messages'][0]['content'])
            assert context['status']['practice_tasks'] == ['D01', 'D02']
            assert {s.split('/')[0] for s in context['practice']} == {'D01', 'D02'}
            for task in draft['tasks']['exam']:
                assert (work / 'tickets/holdout' / f'{task}.txt').read_text().strip() not in str(requests)
            state = work / '.hb/experiments' / plan['experiment']['id'] / 'state'
            assert json.loads((state / 'frozen/method.json').read_text()) == method.load(name)
            notes = (state / 'workspace/research/progress.md').read_text()
            assert notes == ('handoff' if mode == 'time' else method.load(name)['templates']['progress.md'])
            brief = (state / 'sessions/s0001/BRIEF.md').read_text()
            assert '{snapshot}' not in brief and '{bin}' not in brief and brief in requests[0]['system']
            snapshot = json.loads(next(line for line in brief.splitlines() if line.startswith('{"baseline_gaps"')))
            assert snapshot['baseline_gaps'] == ['D01', 'D02'] and snapshot['workspace_version'] == 'v0'
            assert snapshot['recent_runs'] == [] and snapshot['prior_sessions'] == 0
            if mode != 'v1':
                assert '{{"why"' not in brief and (state / 'sessions/s0001/engineering.md').is_file()
            summary = cli('results')
            if mode == 'exhausted':
                assert not result['reached'] and 'no eligible nomination' in result['reason'], result
            else:
                assert result['reached'] and summary['candidate'] == ('v0' if mode == 'fallback' else 'v1'), summary
            if mode == 'time':
                assert 'requests' not in summary['remaining_after_settled_usage'] and snapshot['remaining'] == {}
                resumed = (state / 'sessions/s0002/BRIEF.md').read_text()
                handoff = json.loads(next(line for line in resumed.splitlines() if line.startswith('{"baseline_gaps"')))
                assert handoff['prior_sessions'] == 1 and handoff['used_seconds'] > 0
                assert handoff['workspace_version'] == 'v1' and handoff['practice_reviews']['v1']['common'] == 0
        print('PASS: frozen research methods, practice snapshots, time-only budget and explicit fallback')
    finally:
        stub.stop()


def verify(binary, root, reference=None, *, study_only=False, baseline_only=False, staged_only=False, exam_only=False):
    binary = Path(shutil.copy2(binary, root / 'hb-host'))
    env = dict(PATH='/no-tools', HOME=str(root))
    work = root

    def cli(*args, data=None, code=0, exe=binary):
        run = subprocess.run([exe, '--json', *args], cwd=work, env={k: v for k, v in env.items() if k != '_BIN'}, capture_output=True,
                             input=json.dumps(data).encode() if data else b'', timeout=30)
        assert b'private-canary' not in run.stdout + run.stderr
        assert run.returncode == code, (args, run.returncode, run.stdout[:2200], run.stderr[:500])
        if args[0] == 'view' and not code:
            return run.stdout.decode().strip()
        return json.loads(run.stdout)

    assert not cli('system')['runtime_present']
    if study_only or baseline_only or staged_only or exam_only:
        env.update(HB_TRUSTED_NATIVE='1', ANTHROPIC_AUTH_TOKEN='private-canary', _BIN=str(binary))
        checks = ([('exam-case', exam_cycle)] if exam_only else
                  [('staged-case', staged_cycle)] if staged_only else
                  [('baseline-case', baseline_cycle)] if baseline_only else
                  [('researcher', researcher_cycle), ('study-case', study_cycle)])
        for name, check in checks:
            work = root
            cli('new', name, '--example', 'tickets-native')
            work = root / name
            cli('prepare', '--local', '--apply', '--model', 'offline')
            draft = cli('connect', '--agent', 'portable')['draft']
            draft['evaluation']['scores'] = [1.0, 0, 0.0]
            check(cli, env, work, draft)
        return
    work = root / 'draft'
    work.mkdir()
    drafts(cli, work, reference)
    work = root / 'experience'
    work.mkdir()
    experience_snapshots(cli, work, reference)
    work = root
    assert cli('results')['stage'] == 'not_started'
    assert cli('export', code=2)['issues'][0]['code'] == 'USAGE_ERROR'
    cli('new', 'tickets', '--example', 'tickets-native')
    work = root / 'tickets'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    draft = cli('connect', '--agent', 'portable')['draft']
    draft['evaluation']['scores'] = [1.0, 0, 0.0]
    checked = cli('connect', '--check', data=draft)
    cli('connect', '--apply', data=draft)
    initial = cli('plan')
    assert initial['budget'] == checked['budget'] and initial['split'] == checked['split']
    assert not initial['ready'] and initial['issues'][0]['code'] == 'VALIDATION_REQUIRED'
    assert [i['code'] for i in initial['launch_issues']] == ['KEY_REQUIRED', 'SERVICE_REQUIRED']
    assert 'HB_TRUSTED_NATIVE' in str(cli('plan', '--test', code=1))
    assert not (work / 'task-check').exists()
    pending = cli('optimize', code=1)
    assert pending['experiment'] == dict(id='000001', seconds=1800, development_seconds=1800)
    assert pending['next_command'][-1] == '--test' and pending['plan_id'] != initial['plan_id']
    assert 'HB_TRUSTED_NATIVE' in str(cli('optimize', '--test', code=1))
    env['HB_TRUSTED_NATIVE'] = '1'
    env['ANTHROPIC_AUTH_TOKEN'] = 'private-canary'
    work = root / 'signoff'
    work.mkdir()
    cli('prepare', '--local', '--apply', '--model', 'offline')
    file_program(cli, env, work, reference, binary)
    work = root / 'tickets'
    del env['ANTHROPIC_AUTH_TOKEN'], env['ANTHROPIC_BASE_URL']
    assert cli('plan', '--test-one', 'H01', code=1)['issues']
    assert not (work / 'task-check').exists()
    one = cli('plan', '--test-one', 'D02')
    assert one['sample']['passed'] and not one['ready'] and not one['launch_ready']
    assert cli('plan', code=1)['validation_progress']['reported'] == 1
    result = cli('plan', '--test')
    assert result['ready'] and not result['launch_ready'] and result == cli('plan')
    assert result['validation']['resumed'] == ['D02'] and result['validation']['covered'] == initial['checks']
    assert result['plan_id'] == initial['plan_id'] and len(result['plan_id']) == 64
    assert not (work / 'state').exists() and not list(work.rglob('hb-tasks-*'))
    missing = cli('optimize', '--test', code=1)
    assert missing['ready'] and not missing['launch_ready'] and missing['next_action'] == 'configure_model'
    assert missing['validation'] == result['validation'] and missing['plan_id'] == pending['plan_id']
    flags = ('optimize', '--development-time', '1m', '--time-limit', '90s')
    if reference:
        previous = cli('plan', exe=reference)
        assert not previous['ready'] and previous['evaluation_id'] != result['evaluation_id']
        for field in ('budget', 'split', 'scoring', 'checks', 'check_samples', 'method_id', 'models',
                      'launch_issues', 'program', 'materials', 'scope', 'tasks', 'optimization'):
            assert previous[field] == result[field], (field, previous[field], result[field])
        expected = cli(*flags, exe=reference, code=1)
        actual = cli(*flags, code=1)
        for field in ('budget', 'experiment', 'models', 'split', 'scoring'):
            assert expected[field] == actual[field], (field, expected[field], actual[field])
    env.update(ANTHROPIC_AUTH_TOKEN='private-canary', ANTHROPIC_BASE_URL='http://127.0.0.1:1')
    for table in (False, True):
        work = root
        name = 'guided-table' if table else 'guided'
        cli('new', name, '--example', 'tickets')
        work = root / name
        cli('prepare', '--local', '--apply', '--model', 'offline')
        guided(cli, binary, env, work, reference, table)
    for separate in (False, True):
        work = root
        name = 'jsonl' if separate else 'csv'
        cli('new', name, '--example', 'tickets-native')
        work = root / name
        cli('prepare', '--local', '--apply', '--model', 'offline')
        table_project(cli, env, work, reference, separate)
    work = root / 'tickets'
    env['ANTHROPIC_BASE_URL'] = 'http://127.0.0.1:1'
    configured = cli('plan')
    assert configured['launch_ready'] and configured['plan_id'] == result['plan_id']
    preview = cli(*flags)
    assert preview['experiment'] == dict(id='000001', seconds=90, development_seconds=60)
    assert preview['budget']['developer']['seconds'] == 60 and preview['next_action'] == 'confirm_plan'
    assert preview['plan_id'] == cli('optimize', '--time-limit=90s', '--development-time=60s')['plan_id']
    assert preview['plan_id'] != cli('optimize', '--time-limit', '90s')['plan_id']
    assert preview['plan_id'] != cli(*flags[:-1], '91s')['plan_id']
    assert cli(*flags, '--accept-plan', result['plan_id'], code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
    trials(cli, env, work, reference)
    assert 'cannot exceed' in str(cli(*flags[:-1], '59s', code=1))
    for bad in [('--test-one', 'D01'), ('--test', '--test'), ('--time-limit', ''), ('--time-limit=1m', '--time-limit=2m')]:
        assert cli('optimize', *bad, code=2)['issues'][0]['code'] == 'USAGE_ERROR'
    history = work / '.hb/experiments'
    assert not history.exists()
    def start(number, deadline):
        folder = history / number / 'state/ledger'
        folder.mkdir(parents=True)
        data = dict(plan_id=preview['plan_id'], experiment={**preview['experiment'], 'id': number}, deadline=deadline)
        payload = dict(action='append', dir=str(folder), entries=[dict(kind='experiment_started', data=data)])
        subprocess.run([binary, '_ledger'], cwd=work, env=env, input=json.dumps(payload).encode(),
                       capture_output=True, check=True, timeout=10)
        return folder

    end = int(time.time()) + 90
    log = start('000001', end)
    path = log / 'ledger.jsonl'
    raw = path.read_bytes()
    head = log / 'head.json'
    pending = log / 'pending.jsonl'
    pending.write_bytes(json.dumps(dict(offset=0, final=json.loads(head.read_bytes())), separators=(',', ':')).encode()
                        + b'\n' + raw)
    head.unlink()
    path.write_bytes(raw[:10])
    resume = ('optimize', '--resume', '000001')
    restored = cli(*resume)
    assert restored['plan_id'] == preview['plan_id'] and restored['budget'] == preview['budget']
    assert restored['next_command'] == ['hb-host', *resume]
    assert restored['resume_until'] == datetime.fromtimestamp(end, timezone.utc).isoformat()
    assert 'original budget' in str(cli(*resume, '--time-limit', '90s', code=1))
    assert cli(*resume, '--accept-plan', 'wrong', code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
    assert pending.exists() and not head.exists() and path.read_bytes() == raw[:10]
    start('000002', int(time.time()) - 1)
    assert cli('optimize', '--resume', '000002', code=1)['issues'][0]['code'] == 'TIME_LIMIT'
    (history / '000007').mkdir(parents=True)
    assert cli(*flags)['experiment']['id'] == '000008'
    assert cli(*flags, '--accept-plan', preview['plan_id'], code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
    assert not (history / '000008').exists()
    deliveries(cli, env, work, flags)
    assert 'Blind exams' in str(cli('plan', '--exam', code=1))
    prompt = work / 'prompt.txt'
    original = prompt.read_bytes()
    prompt.write_bytes(original + b'!')
    changed = cli('plan')
    assert not changed['ready'] and changed['plan_id'] != result['plan_id']
    prompt.write_bytes(original)
    config = work / 'project.toml'
    original = config.read_text()
    config.write_text(original.replace('requests = 40', 'requests = 39'))
    updated = cli('plan')
    assert updated['ready'] and updated['plan_id'] != result['plan_id']
    assert updated['budget']['developer']['requests'] == 39
    config.write_text(original)
    path = Path(result['validation']['directory']) / 'D01/result.json'
    path.write_text('{"passed": true}')
    assert cli('plan', code=1)['issues'][0]['code'] == 'VALIDATION_DAMAGED'
    assert cli('optimize', '--test')['ready']
    config.write_text(original.replace('scores = [1.0,', 'scores = [0.8,'))
    wrong = cli('plan', '--test', code=1)
    assert wrong['issues'][0]['code'] == 'VALIDATION_FAILED'
    assert wrong['validation']['tasks'][0]['step'] == 'reference'
    assert not list(work.rglob('*.py')) and not list(work.rglob('*.sh'))
    print('PASS: static plan, consent, isolated evidence identity, single and full validation, tamper and wrong scores')
    work = root
    cli('new', 'single', '--example', 'tickets-native')
    work = root / 'single'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    single_trial(cli, env, work, draft)
    work = root
    cli('new', 'research', '--example', 'tickets-native')
    work = root / 'research'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    research_methods(cli, env, work, draft)
    work = root
    cli('new', 'researcher', '--example', 'tickets-native')
    work = root / 'researcher'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    researcher_cycle(cli, env, work, draft)
    work = root
    cli('new', 'study-case', '--example', 'tickets-native')
    work = root / 'study-case'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    study_cycle(cli, env, work, draft)
    work = root
    cli('new', 'baseline-case', '--example', 'tickets-native')
    work = root / 'baseline-case'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    baseline_cycle(cli, env, work, draft)
    work = root
    cli('new', 'staged-case', '--example', 'tickets-native')
    work = root / 'staged-case'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    staged_cycle(cli, env, work, draft)
    work = root
    cli('new', 'exam-case', '--example', 'tickets-native')
    work = root / 'exam-case'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    env['_BIN'] = str(binary)
    exam_cycle(cli, env, work, draft)
    work = root
    cli('new', 'transfer', '--example', 'tickets-native')
    work = root / 'transfer'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    experience_transfer(cli, env, work, draft)
    work = root
    cli('new', 'predictions', '--example', 'tickets-native')
    work = root / 'predictions'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    prediction_cycle(cli, env, work, draft)
    work = root
    cli('new', 'candidates', '--example', 'tickets-native')
    work = root / 'candidates'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    candidate_cycle(cli, env, work, draft)
    work = root
    cli('new', 'batch', '--example', 'tickets-native')
    work = root / 'batch'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    batch_cycle(cli, env, work, draft)
    work = root
    cli('new', 'timed', '--example', 'tickets-native')
    work = root / 'timed'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    timed_intake(cli, binary, env, work, draft, reference)
    work = root
    cli('new', 'terminal', '--example', 'tickets-native')
    work = root / 'terminal'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    terminal_consent(cli, binary, env, work, draft)
    work = root
    cli('new', 'stopping', '--example', 'tickets-native')
    work = root / 'stopping'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    stop_and_resume(cli, env, work, draft)
    work = root
    cli('new', 'scorer', '--example', 'tickets-native')
    work = root / 'scorer'
    cli('prepare', '--local', '--apply', '--model', 'offline')
    project_scorer(cli, env, work, reference)
    for custom in (False, True):
        work = root
        name = 'custom' if custom else 'original'
        cli('new', name, '--example', 'tickets')
        work = root / name
        cli('prepare', '--local', '--apply', '--model', 'offline')
        project_program(cli, env, work, reference, custom)
    extra_native_checks(binary, env, root, draft)


def extra_native_checks(binary, env, root, draft):
    cur = [root]
    def rcli(*args, code=0, data=None):
        cmd = [str(binary), '--json', *args]
        run = subprocess.run(cmd, cwd=cur[0], env=dict(env, PATH='/usr/bin:/bin', HB_TRUSTED_NATIVE='1'),
                             input=None if data is None else json.dumps(data).encode(), capture_output=True)
        assert run.returncode == code, (args, run.returncode, run.stdout[:1200], run.stderr[:600])
        return json.loads(run.stdout)

    # 1. tasks list (with task_bank in site.toml), new --example tiny, and tasks check.
    bank = root / 'task-bank'
    bank.mkdir(parents=True, exist_ok=True)
    site_toml = root / 'site.toml'
    rcli('prepare', '--local', '--apply', '--model', 'offline')
    site_toml.write_text(f'task_bank = "{bank}"\n' + site_toml.read_text())
    assert rcli('--site', str(site_toml), 'tasks', 'list')['ready']
    rcli('new', 'tiny-demo', '--example', 'tiny')
    cur[0] = root / 'tiny-demo'
    rcli('prepare', '--local', '--apply', '--model', 'offline')
    tiny_draft = rcli('connect', '--agent', 'portable')['draft']
    tiny_draft['evaluation']['scores'] = [1, 0, 0]
    rcli('connect', '--apply', data=tiny_draft)
    assert (cur[0] / 'project.toml').is_file()
    checked = rcli('tasks', 'check')
    assert checked['ready'] and checked['tasks'], checked

    # 2. connect --handoff exports restricted draft outside project.
    cur[0] = root
    rcli('new', 'handoff-src', '--example', 'tickets-native')
    cur[0] = root / 'handoff-src'
    rcli('prepare', '--local', '--apply', '--model', 'offline')
    ho_dir = root / 'handoff-out'
    res = rcli('connect', '--handoff', str(ho_dir))
    assert res['next_action'] == 'review_returned_draft' and (ho_dir / 'draft.json').is_file(), res

    # 3. study plan --compare-tool score emits paired without/with rounds.
    local_draft = rcli('connect', '--agent', 'portable')['draft']
    local_draft['evaluation']['scores'] = [1, 0, 0]
    rcli('connect', '--apply', data=local_draft)
    rcli('plan', '--test')
    tool_plan = rcli('study', 'plan', '--pairs', '2', '--compare-tool', 'score')
    assert tool_plan['compare_tool'] == 'score', tool_plan
    assert [r['arm'] for r in tool_plan['rounds']] == ['without', 'with', 'with', 'without'], tool_plan

    # 4. product install offline --from-dir and prepare --pull-image exit 2 refusal.
    fake_rt = root / 'fake-claude'
    (fake_rt / 'bin').mkdir(parents=True)
    prog = fake_rt / 'bin' / 'claude'
    prog.write_text('#!/bin/sh\necho 2.1.302\n')
    prog.chmod(0o755)
    inst_dest = root / 'installed-claude'
    inst = rcli('product', 'install', 'claude-code', '--dest', str(inst_dest), '--from-dir', str(fake_rt))
    assert inst['ready'] and (inst_dest / 'product-install.json').is_file(), inst
    assert rcli('prepare', '--pull-image', code=2)['issues'][0]['code'] == 'USAGE_ERROR'

    # 5. Explicit --scenario/--state unified engine flow: plan --test, unnominated deliver refusal,
    #    partial baseline -> go --until baseline gap-fill, develop + deliver, status, verify, export.
    lstub = StubModel(key='private-canary').start()
    try:
        scen = root / 'legacy-scen'
        for d in ('harness', 'private/ref', 'private/wrong'):
            (scen / d).mkdir(parents=True)
        (scen / 'harness/MANIFEST.md').write_text('# Stub harness\n')
        (scen / 'private/ref/out.txt').write_text('ok\n')
        (scen / 'private/wrong/out.txt').write_text('no\n')
        (scen / 'evaluation.toml').write_text(
            'rule = "Exact match ok"\n'
            '[checks.p1]\nreference = "private/ref"\nwrong = "private/wrong"\nscore = 1\nwrong_score = 0\nempty_score = 0\n'
        )
        py_exe = sys.executable
        for name, body in [
            ('harness/start', f'#!{py_exe}\nimport json, os, urllib.request\n'
                              'if os.environ.get("HB_MODEL_URL"):\n'
                              '    req = urllib.request.Request(os.environ["HB_MODEL_URL"]+"/v1/messages", '
                              'data=json.dumps({"model":os.environ["HB_MODEL"],"max_tokens":4,"messages":[{"role":"user","content":"hi"}]}).encode(), '
                              'headers={"x-api-key":os.environ["HB_MODEL_KEY"],"content-type":"application/json"})\n'
                              '    urllib.request.urlopen(req).read()\n'
                              'open("out.txt","w").write("ok\\n")\n'),
            ('run.sh', '#!/bin/sh\nmkdir -p "$HB_OUT"\ncd "$HB_OUT"\nexec "$HB_HARNESS/start"\n'),
            ('score.sh', '#!/bin/sh\nmkdir -p "$HB_OUT"\nif [ -f "$HB_PRODUCT/out.txt" ] && [ "$(cat "$HB_PRODUCT/out.txt")" = "ok" ]; then echo 1.0 > "$HB_OUT/score.txt"; else echo 0.0 > "$HB_OUT/score.txt"; fi\n'),
            ('enter.sh', '#!/bin/sh\nexec "$@"\n'),
            ('dev.sh', f'#!{py_exe}\nimport json, os, subprocess, urllib.request\n'
                       'req = urllib.request.Request(os.environ["HB_MODEL_URL"]+"/v1/messages", '
                       'data=json.dumps({"model":os.environ["HB_MODEL"],"max_tokens":4,"messages":[{"role":"user","content":"plan"}]}).encode(), '
                       'headers={"x-api-key":os.environ["HB_MODEL_KEY"],"content-type":"application/json"})\n'
                       'urllib.request.urlopen(req).read()\n'
                       'subprocess.check_call(["hb", "deliver"])\n'),
        ]:
            p = scen / name
            p.write_text(body)
            p.chmod(0o755)
        (scen / 'scenario.json').write_text(json.dumps({
            'tasks': [{'id': 'p1'}, {'id': 'p2'}, {'id': 'e1'}],
            'split': {'practice': ['p1', 'p2'], 'exam': ['e1']},
            'commands': {'run': ['/bin/sh', str(scen / 'run.sh')], 'score': ['/bin/sh', str(scen / 'score.sh')], 'enter': ['/bin/sh', str(scen / 'enter.sh')], 'invalid': ['/bin/sh', '-c', 'exit 0']},
            'score': {'file': 'score.txt'},
            'initial_harness': 'harness',
            'limits': {'run_seconds': 30, 'score_seconds': 30, 'enter_seconds': 30, 'run_budget': {'requests': 5}, 'dev_budget': {'requests': 5}, 'dev_seconds': 60, 'parallel_runs': 1},
            'models': {'solver': 'sol-m', 'developer': 'dev-m', 'upstream_url': lstub.url, 'upstream_key_env': 'ANTHROPIC_AUTH_TOKEN'},
            'developer': {'command': [str(scen / 'dev.sh')], 'memory': '1g', 'cpus': 1},
            'exam': {'compare': {}, 'repeats': 1, 'aggregate': 'mean', 'failure_score': 0, 'invalid_reruns': 0, 'uses': 1},
        }))
        lstate = root / 'legacy-state'
        assert rcli('--scenario', str(scen), '--state', str(lstate), 'plan', code=0)['ready'] is False
        assert not lstate.exists()
        lplan = rcli('--scenario', str(scen), '--state', str(lstate), 'plan', '--test')
        assert lplan['ready'] and len(lplan['plan_id']) == 64, lplan
        assert rcli('--scenario', str(scen), '--state', str(lstate), 'check', '--sandbox', 'none')['ok']
        assert 'PLAN_CHANGED' in str(rcli('--scenario', str(scen), '--state', str(lstate), 'baseline', '--accept-plan', 'bad-id', code=1))
        assert 'no version has been delivered' in str(rcli('--scenario', str(scen), '--state', str(lstate), 'deliver', '--accept-plan', lplan['plan_id'], code=1))
        p1_id = rcli('--scenario', str(scen), '--state', str(lstate), 'plan', '--task', 'p1')['plan_id']
        base_id = rcli('--scenario', str(scen), '--state', str(lstate), 'plan', '--until', 'baseline')['plan_id']
        rcli('--scenario', str(scen), '--state', str(lstate), 'baseline', '--task', 'p1', '--accept-plan', p1_id)
        n_after_p1 = len(lstub.received)
        assert n_after_p1 == 1, n_after_p1
        go_b = rcli('--scenario', str(scen), '--state', str(lstate), 'go', '--until', 'baseline', '--accept-plan', base_id)
        assert go_b['reached'] is True and go_b['target'] == 'baseline', go_b
        # 1 access check + 1 remaining baseline (p2) = 2 new requests (p1 NOT rerun).
        assert len(lstub.received) - n_after_p1 == 2, len(lstub.received)
        rcli('--scenario', str(scen), '--state', str(lstate), 'baseline', '--task', 'p1', '--accept-plan', p1_id)
        assert len(lstub.received) - n_after_p1 == 2
        assert 'PLAN_CHANGED' in str(rcli('--scenario', str(scen), '--state', str(lstate), 'develop', '--accept-plan', base_id, code=1))
        rcli('--scenario', str(scen), '--state', str(lstate), 'develop', '--accept-plan', lplan['plan_id'])
        ldel = rcli('--scenario', str(scen), '--state', str(lstate), 'deliver', '--accept-plan', lplan['plan_id'])
        assert ldel['outcome'] == 'passed', ldel
        lst = rcli('--state', str(lstate), 'status')
        assert lst['stage'] == 'delivered', lst
        lver = rcli('--state', str(lstate), 'verify')
        assert not any(lver.values()), lver
        lexp = root / 'legacy-export'
        assert rcli('--state', str(lstate), 'export', str(lexp))['ready']
        assert (lexp / 'README.md').is_file() and (lexp / 'harness/start').is_file()
    finally:
        lstub.stop()

    # 6. External solver product ([agent] product = "claude-code") + multi-task tasks check --run.
    ext = root / 'ext-solver'
    for d in ('cases/p1/input', 'cases/e1/input', 'grading', 'private/p1/ref', 'private/p1/wrong', 'private/e1/ref', 'private/e1/wrong'):
        (ext / d).mkdir(parents=True)
    (ext / 'guide.md').write_text('Initial guide.\n')
    (ext / 'cases/p1/instruction.md').write_text('Write ok to answer.txt.\n')
    (ext / 'cases/e1/instruction.md').write_text('Write ok to answer.txt (exam).\n')
    (ext / 'grading/rule.md').write_text('Exact match against ok.\n')
    gbin = ext / 'grading/grade'
    gbin.write_text('#!/bin/sh\nif [ -f "$HB_SUBMISSION_DIR/answer.txt" ] && [ "$(cat "$HB_SUBMISSION_DIR/answer.txt")" = "ok" ]; then echo \'{"score":1}\'; else echo \'{"score":0}\'; fi\n')
    gbin.chmod(0o755)
    for s in ('p1', 'e1'):
        (ext / f'private/{s}/ref/answer.txt').write_text('ok')
        (ext / f'private/{s}/wrong/answer.txt').write_text('no')
    (ext / 'project.toml').write_text(
        'format = 2\nname = "ext-solver"\n\n'
        '[tasks]\npath = "cases"\npractice = ["p1"]\nexam = ["e1"]\n\n'
        '[agent]\nproduct = "claude-code"\nmodel = "offline"\nhours_per_task = 0.05\neditable = ["guide.md"]\n\n'
        '[evaluation]\nrule = "grading/rule.md"\ncommand = ["./grade"]\nartifact = "answer.txt"\n\n'
        '[evaluation.checks.p1]\nreference = "private/p1/ref"\nwrong = "private/p1/wrong"\nscore = 1\nwrong_score = 0\nempty_score = 0\n\n'
        '[evaluation.checks.e1]\nreference = "private/e1/ref"\nwrong = "private/e1/wrong"\nscore = 1\nwrong_score = 0\nempty_score = 0\n\n'
        '[developer]\nproduct = "portable"\nmodel = "offline"\nhours = 0.05\nrequests = 10\n'
    )
    cur[0] = ext
    rcli('prepare', '--local', '--apply', '--model', 'offline')
    st_file = ext / 'site.toml'
    st_file.write_text(st_file.read_text() + f'\n[products.claude-code]\npath = "{inst_dest}"\n')
    assert rcli('tasks', 'check', '--run', 'p1', 'e1')['ready']
    ext_plan = rcli('plan')
    assert ext_plan['solver'] == 'claude-code', ext_plan
    print('PASS: tasks list/check --run, tiny example, connect --handoff, study --compare-tool, product install, prepare --pull-image refusal, external solver product, and legacy --scenario/--state --accept-plan')


if __name__ == '__main__':
    with tempfile.TemporaryDirectory(prefix='hb static ') as folder:
        verify(Path(sys.argv[1]).resolve(), Path(folder), study_only='--study-only' in sys.argv[2:],
               baseline_only='--baseline-only' in sys.argv[2:], staged_only='--staged-only' in sys.argv[2:],
               exam_only='--exam-only' in sys.argv[2:])
