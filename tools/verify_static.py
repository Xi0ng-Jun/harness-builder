"""Black-box checks for the single executable, with no interpreter on its PATH."""
import json
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time
from datetime import datetime, timezone


def verify(binary, root, reference=None):
    binary = Path(shutil.copy2(binary, root / 'hb-host'))
    env = dict(PATH='/no-tools', HOME=str(root))
    work = root

    def cli(*args, data=None, code=0, exe=binary):
        run = subprocess.run([exe, '--json', *args], cwd=work, env=env, capture_output=True,
                             input=json.dumps(data).encode() if data else b'', timeout=15)
        assert b'private-canary' not in run.stdout + run.stderr
        assert run.returncode == code, (args, run.returncode, run.stdout[:2200], run.stderr[:500])
        return json.loads(run.stdout)

    assert not cli('system')['runtime_present']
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
    configured = cli('plan')
    assert configured['launch_ready'] and configured['plan_id'] == result['plan_id']
    preview = cli(*flags)
    assert preview['experiment'] == dict(id='000001', seconds=90, development_seconds=60)
    assert preview['budget']['developer']['seconds'] == 60 and preview['next_action'] == 'confirm_plan'
    assert preview['plan_id'] == cli('optimize', '--time-limit=90s', '--development-time=60s')['plan_id']
    assert preview['plan_id'] != cli('optimize', '--time-limit', '90s')['plan_id']
    assert preview['plan_id'] != cli(*flags[:-1], '91s')['plan_id']
    assert cli(*flags, '--accept-plan', result['plan_id'], code=1)['issues'][0]['code'] == 'PLAN_CHANGED'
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


if __name__ == '__main__':
    with tempfile.TemporaryDirectory(prefix='hb static ') as folder:
        verify(Path(sys.argv[1]).resolve(), Path(folder))
