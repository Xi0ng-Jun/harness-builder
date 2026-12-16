import json
import os
from pathlib import Path
import sys
import tomllib

import pytest

from harness_builder import cli, guided, project
from project_support import make_runtime
from stub_model import StubModel
from test_onboarding import host
from test_operator_flow import operator
from test_paired import tickets, install_stub
from test_simple import signoff


MAPPING = dict(program='route.py', editable=['prompt.txt'], args=['{prompt}', '{input}', '{output}'],
               scorer='score.py', grade_args=['{label}', '{submission}'], field='score', scores=[1, 0, 0],
               wrong='wrong.json', materials=['notes'], per_case=True)


def session(monkeypatch, answers, replies):
    calls = []
    replies, answers = iter(replies), iter(answers)

    def ask(self, model, role, *, prompt):
        assert model == 'local' and role == 'developer'
        assert 'secret-canary' not in prompt and 'test-only' not in prompt
        calls.append(prompt)
        return 200, json.dumps({'content': [{'type': 'text', 'text': json.dumps(next(replies))}]})

    monkeypatch.setattr(guided.Gateway, 'ask', ask)
    monkeypatch.setattr(sys.stdin, 'isatty', lambda: True)
    monkeypatch.setattr('builtins.input', lambda *_: next(answers))
    monkeypatch.setenv('HB_INTAKE_MODEL', 'local')
    return calls


def test_project_first_no_formal_launch_or_timer(tickets, monkeypatch, tmp_path, capsys):
    install_stub(tmp_path)
    Path('.env').write_text('secret-canary')
    Path('private.txt').write_text('secret-canary')
    calls = session(monkeypatch, ['y', 'y'], [MAPPING])
    assert cli.main(['start', '--prepare-only', 'use original grading']) == 0
    output = capsys.readouterr()
    assert 'Validated: 4' in output.out and 'test-only' not in output.out
    assert len(calls) == 1 and 'use original grading' in calls[0]
    draft = tomllib.loads(Path('project.toml').read_text())
    assert 'deadline' not in draft and draft['developer']['hours'] == .5
    assert draft['agent']['env']['key'] == 'SUPPORT_KEY'
    assert not Path('.hb').exists() and not Path('state').exists()
    assert cli.main(['start', '--prepare-only']) == 0
    assert 'Validating' not in capsys.readouterr().out and len(calls) == 1


@pytest.mark.parametrize('separate', [True, False])
def test_table_intake_and_clarification(tickets, monkeypatch, tmp_path, capsys, separate):
    install_stub(tmp_path)
    table = dict(path='build.jsonl', id='job', input='note', label='signed')
    rows = [dict(job=tid, signed=json.loads((Path('answers') / split / f'{tid}.json').read_text()),
                 note='secret-canary-' + tid, group=split) for split, tid in [('dev', 'D01'), ('holdout', 'H01')]]
    if separate:
        table.update(reserved='control.jsonl')
        Path('control.jsonl').write_text(json.dumps(rows.pop()))
    else:
        table.update(split='group', practice='dev', exam='holdout')
    Path('build.jsonl').write_text('\n'.join(map(json.dumps, rows)))
    Path('guide.md').write_text('Two independent tasks. Fixed score.py, use original split.')
    calls = session(monkeypatch, ['yes', 'use notes', 'yes'], [{'question': 'materials?'}, dict(MAPPING, table=table)])
    assert cli.main(['start', '--brief', 'guide.md', '--solver-model', 'solver', '--prepare-only', 'help']) == 0
    assert len(calls) == 2 and 'use notes' in calls[-1]
    config = tomllib.loads(Path('project.toml').read_text())
    assert config['agent']['model'] == 'solver' and config['developer']['model'] == 'local'
    assert config['tasks']['exam'] == ['H01'] and config['tasks']['practice'] == ['D01']
    assert 'secret-canary' not in capsys.readouterr().out


@pytest.mark.parametrize('change', [dict(materials=['../outside']), dict(materials=['.env']),
    dict(materials=['answers']), dict(per_case=False), dict(scorer='nonexistent.py'),
    dict(deadline=9999999999), dict(scores=[1, 1, 0]), dict(command=['other']), dict(field='\x1b[31m')])
def test_untrusted_proposal_does_not_write(tickets, monkeypatch, change):
    session(monkeypatch, ['y'], [dict(MAPPING, **change)])
    assert cli.main(['start', '--requests', '1', 'assist']) == 1
    assert not Path('project.toml').exists() and not Path('task-check').exists()


def test_no_intake_without_approval_or_service(tickets, monkeypatch):
    calls = session(monkeypatch, ['no'], [])
    assert cli.main(['start', 'intake']) == 0
    monkeypatch.delenv('HB_UPSTREAM_KEY')
    assert cli.main(['start', 'intake']) == 1
    assert not calls and not Path('project.toml').exists()


def test_messages_with_two_tables_named_flags_and_custom_score(tickets, monkeypatch, tmp_path, capsys):
    install_stub(tmp_path)
    Path('route.py').rename('dispatch.py')
    Path('score.py').rename('evaluate.py')
    Path('prompt.txt').rename('system_prompt.txt')
    Path('wrong.json').rename('rejected.json')
    Path('notes.md').write_text('private-canary')
    for name, tid, split in [('weekday', 'D01', 'dev'), ('weekend', 'H01', 'holdout')]:
        label = json.loads(Path(f'answers/{split}/{tid}.json').read_text())
        Path(name + '.jsonl').write_text(json.dumps(dict(ref=tid, note='private-canary-' + tid, signed=label)))
    Path('README.md').write_text('Approved fixed scoring brief')
    stub = StubModel(key='test-only').start()
    stub.reply_text = json.dumps(dict(MAPPING, program='dispatch.py', editable=['system_prompt.txt'],
        args=['--note', '{input}', '--instructions', '{prompt}', '--out', '{output}'],
        scorer='evaluate.py', grade_args=['--actual', '{submission}', '--expected', '{label}'],
        field='quality', wrong='rejected.json', materials=['notes.md'],
        table=dict(path='weekday.jsonl', reserved='weekend.jsonl', id='ref', input='note', label='signed')))
    site = Path(os.environ['HB_SITE'])
    site.write_text('default_model = "warehouse-model"\n' + site.read_text().replace('https://example.invalid', stub.url))
    for key in ('HB_INTAKE_MODEL', 'ANTHROPIC_MODEL'):
        monkeypatch.delenv(key, raising=False)
    answers = iter(['yes', 'yes'])
    monkeypatch.setattr(sys.stdin, 'isatty', lambda: True)
    monkeypatch.setattr('builtins.input', lambda *_: next(answers))
    try:
        assert cli.main(['start', '--prepare-only', 'optimize']) == 0
    finally:
        stub.stop()
    sent, = stub.received
    assert sent['path'] == '/v1/messages' and sent['body']['model'] == 'warehouse-model'
    body = sent['body']['messages'][0]['content']
    assert 'Approved fixed scoring brief' in body and 'private-canary' not in body and 'test-only' not in body
    assert 'Score field: quality' in capsys.readouterr().out
    data = tomllib.loads(Path('project.toml').read_text())
    assert data['agent']['args'][0] == '--note' and data['tasks']['exam'] == ['H01']
    assert not Path('.hb').exists()


def test_model_name_is_reusable_not_credentials(host, tmp_path):
    make_runtime(tmp_path / 'runtime/claude-code', 'claude-code')
    args = ['prepare', '--local', '--product', 'claude-code', '--runtime-dir', 'runtime', '--model', 'my-model']
    response = host(*args, '--apply')
    assert response['default_model'] == project.load_site(response['site']).default_model == 'my-model'
    assert 'private-canary' not in Path(response['site']).read_text()
    assert host(*args, '--model', 'another', '--apply', code=1)['issues'][0]['code'] == 'SITE_CONFLICT'
