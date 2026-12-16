import json
import os
from pathlib import Path
import select
import subprocess
import sys
import termios
import time

import pytest

from harness_builder import cli
from test_operator_flow import operator
from test_simple import signoff


def test_delegate_inventory_never_launches(tmp_path, operator, monkeypatch):
    monkeypatch.delenv('HB_SITE', raising=False)
    monkeypatch.setenv('HOME', str(tmp_path))
    for name in ['metrics.py', 'model.py', 'dev.csv', 'test.jsonl', 'README.md', '.env']:
        Path(name).write_text('private-canary')
    Path('answers').mkdir()
    Path('answers/private-canary').touch()
    before = set(tmp_path.iterdir())
    result = operator('start')
    assert result['next_action'] == 'prepare' and result['inventory']['tables'] == ['dev.csv', 'test.jsonl']
    assert 'metrics.py' in result['inventory']['scripts'] and 'private-canary' not in json.dumps(result)
    assert set(tmp_path.iterdir()) == before and result['guide_command'] == ['hb-host', '--json', 'guide']
    assert 'SCORING_RULE_REQUIRED' not in json.dumps(result)


def test_start_is_a_separate_interactive_session(signoff, monkeypatch, capsys):
    monkeypatch.chdir(signoff)
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'private-canary')
    monkeypatch.setenv('ANTHROPIC_AUTH_TOKEN', 'do-not-pass')
    monkeypatch.setenv('UNRELATED_SERVICE_SECRET', 'do-not-pass')
    monkeypatch.setenv('ANTHROPIC_MODEL', 'my-model')
    monkeypatch.setattr(sys.stdin, 'isatty', lambda: True)
    monkeypatch.setattr(sys.stdout, 'isatty', lambda: True)
    seen = []

    def run(args, **kw):
        env = kw['env']
        assert args[-1].endswith('prepare search') and 'bypassPermissions' not in args
        assert 'hb-host --json' in args[args.index('--append-system-prompt') + 1]
        assert args[args.index('--model') + 1] == 'my-model'
        assert 'private-canary' not in str(args) + str(env) and 'do-not-pass' not in str(env)
        assert env['ANTHROPIC_API_KEY'].startswith('hb-') and env['ANTHROPIC_BASE_URL'].startswith('http://127.0.0.1:')
        assert 0 < int(env['HB_INTAKE_DEADLINE']) - time.time() <= 600
        assert Path(env['HB_SITE']) == signoff / 'site.toml'
        seen.append(env['CLAUDE_CONFIG_DIR'])
        return type('Result', (), {'returncode': 0})()

    monkeypatch.setattr('subprocess.run', run)
    answers = iter(['no', 'yes'])
    monkeypatch.setattr('builtins.input', lambda *_: next(answers))
    args = ['start', '--interactive', '--time-limit', '10m', 'prepare search']
    assert cli.main(args) == 0 and not seen
    assert cli.main(args) == 0 and len(seen) == 1
    assert not Path(seen[0]).exists() and 'private-canary' not in capsys.readouterr().out


def test_inventory_reports_only_service_status(signoff, operator, monkeypatch):
    monkeypatch.chdir(signoff)
    monkeypatch.setenv('HB_UPSTREAM_KEY', 'key-not-for-operator')
    status = operator('start')
    assert status['model_service']['developer']['key_env'] == 'HB_UPSTREAM_KEY'
    assert status['model_service']['solver']['key_configured']
    assert 'key-not-for-operator' not in json.dumps(status)
    assert not status['model_service']['probed']
    monkeypatch.setenv('HB_INTAKE_DEADLINE', str(int(time.time()) + 100))
    assert operator('start')['model_service'] == {'probed': False, 'check_in_original_terminal': True}


@pytest.mark.parametrize('stop, expected', [('timeout', 124), ('error', 2), ('normal', 0)])
def test_start_returns_a_usable_terminal(signoff, stop, expected):
    client = signoff / 'dev/bin/claude'
    client.write_text(f'''#!/usr/bin/env python3
import os, tty, time
print('session started', flush=True)
if {stop!r} == 'normal':
    raise SystemExit(0)
tty.setraw(0)
os.set_blocking(0, False)
os.write(1, b'\\x1b[?1049h\\x1b[?1003h\\x1b[?1006h\\x1b[?25l')
if {stop!r} == 'timeout':
    time.sleep(30)
raise SystemExit(2)
''')
    env = dict(os.environ, HB_UPSTREAM_KEY='test-only', HB_SITE=str(signoff / 'site.toml'),
               PYTHONPATH=str(Path(__file__).resolve().parents[1] / 'src'), TERM='xterm')
    master, slave = os.openpty()
    try:
        before = termios.tcgetattr(slave)
        command = [sys.executable, '-c', 'from harness_builder.cli import main; raise SystemExit(main())',
                   'start', '--interactive', '--model', 'test', '--time-limit', '2s']
        with subprocess.Popen(command, cwd=signoff, env=env, stdin=slave, stdout=slave, stderr=slave) as proc:
            os.write(master, b'y\n')
            try:
                code = proc.wait(timeout=8)
            finally:
                if proc.poll() is None:
                    proc.kill()
        os.set_blocking(master, False)
        output = bytearray()
        while select.select([master], [], [], 0)[0]:
            output.extend(os.read(master, 4096))
        assert code == expected and b'session started' in output, output
        assert termios.tcgetattr(slave) == before and os.get_blocking(slave)
        if stop == 'normal':
            assert b'\x1b[?1049l' not in output
        else:
            for mode in (b'?1003l', b'?1006l', b'?1049l', b'?25h'):
                assert output.index(b'\x1b[' + mode) < output.index(b'Intake requests:')
    finally:
        os.close(master)
        os.close(slave)


def test_intake_budget_and_authorization(operator, monkeypatch, tmp_path):
    monkeypatch.setenv('HB_INTAKE_DEADLINE', str(int(time.time()) + 90))
    for command in [('go', '--detach'), ('try', 'one', '--accept-plan', 'anything'), ('start', '--model', 'test')]:
        if command[0] == 'start':
            assert operator(*command)['next_action'] in ('prepare', 'inspect', 'plan')
        else:
            assert operator(*command, code=1)['issues'][0]['code'] == 'INTAKE_ONLY'
    monkeypatch.setenv('HB_INTAKE_DEADLINE', '1')
    assert operator('connect', '--apply', code=124)['issues'][0]['code'] == 'TIME_LIMIT'
    assert not (tmp_path / 'project.toml').exists()
