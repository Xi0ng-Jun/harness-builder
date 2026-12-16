import io
import json
from pathlib import Path
import sys

import pytest

from harness_builder import input_table, simple, trial
from test_operator_flow import operator
from test_paired import tickets
from test_simple import signoff


@pytest.mark.parametrize('separate', [False, True])
def test_rows_preserve_private_data_and_refresh(tickets, operator, tmp_path, monkeypatch, separate):
    options = ['--input-field', 'question', '--label-field', 'answer', '--per-case']
    if separate:
        options += ['--table', 'dev.jsonl', '--reserved-table', 'eval.jsonl']
        Path('dev.jsonl').write_text('{"id":"样例 1","question":"visible","answer":"alpha"}\n')
        source = Path('eval.jsonl')
        source.write_text('{"id":"z","question":"withheld","answer":"secret_gold"}\n')
    else:
        options += ['--table', 'data.csv']
        source = Path('data.csv')
        source.write_text('id,split,question,answer\n样例 1,dev,visible,alpha\nz,test,withheld,secret_gold\n')
    Path('wrong.json').write_text('beta')
    Path('score.py').write_text('''import json, sys
from pathlib import Path
label, out = map(Path, sys.argv[1:])
print(json.dumps({'score':int(out.exists() and label.read_text()==out.read_text())}))
''')
    result = operator('connect', *options)
    assert 'secret_gold' not in json.dumps(result) and 'withheld' not in json.dumps(result)
    draft = result['draft']
    tid, = draft['tasks']['practice']
    assert tid.startswith('case-') and draft['tasks']['exam'] == ['z']
    draft['evaluation']['scores'] = [1,0,0]
    draft['agent']['model'] = draft['developer']['model'] = 'local'
    for mode in ['--check', '--apply']:
        monkeypatch.setattr(sys, 'stdin', io.StringIO(json.dumps(draft)))
        row = operator('connect', mode)
        assert row['created'] == (mode == '--apply') == Path('project.toml').exists()
    plan = operator('plan')
    assert operator('try', tid, code=1)['next_action'] == 'confirm_trial'
    dest = simple.stage(tickets, tmp_path / 'stage')
    practice = dest / 'tasks' / tid
    assert (practice / 'environment/input.txt').read_text() == 'visible'
    assert (practice / 'tests/case/label').read_text() == 'alpha'
    assert simple.grade(practice / 'tests', dest / 'private' / tid / 'reference/artifacts/work') == 1
    source.write_text(source.read_text().replace('secret_gold', 'changed'))
    assert operator('plan')['evaluation_id'] != plan['evaluation_id']
    assert 'secret_gold' not in Path('project.toml').read_text()


def test_table_refuses_unknown_split_and_batch_metric(tickets, operator):
    Path('data.csv').write_text('id,split,input,label\na,dev,public,blue\nb,validation,private,red\n')
    args = ['connect', '--table', 'data.csv']
    assert operator(*args, code=1)['issues'][0]['code'] == 'METRIC_SCOPE_REQUIRED'
    assert operator(*args, '--per-case', code=1)['issues'][0]['code'] == 'SPLIT_REQUIRED'
    assert not Path('project.toml').exists()


def test_per_case_wrong_examples_for_binary_classes(tickets, tmp_path, operator, monkeypatch):
    Path('data.csv').write_text('id,split,input,label\na,dev,first,0\nb,test,second,1\n')
    Path('wrong.json').unlink()
    Path('wrong').mkdir()
    Path('wrong/a.txt').write_text('1')
    draft = operator('connect', '--table', 'data.csv', '--per-case')['draft']
    assert draft['evaluation']['wrong'] == 'wrong/'
    draft['evaluation']['scores'] = [1, 0, 0]
    draft['agent']['model'] = draft['developer']['model'] = 'local'
    monkeypatch.setattr(sys, 'stdin', io.StringIO(json.dumps(draft)))
    assert operator('connect', '--check', code=1)['issues'][0]['code'] == 'WRONG_SAMPLE_REQUIRED'
    Path('wrong/b.txt').write_text('0')
    monkeypatch.setattr(sys, 'stdin', io.StringIO(json.dumps(draft)))
    assert operator('connect', '--apply')['created']
    dest = simple.stage(tickets, tmp_path / 'stage')
    for tid, value in [('a', '1'), ('b', '0')]:
        assert (dest / 'private' / tid / 'wrong/artifacts/work/result.json').read_text() == value
        assert not (dest / 'tasks' / tid / 'environment/wrong').exists()


def test_exposure_reads_table_once_per_check(tickets, operator, monkeypatch):
    source = Path('data.csv')
    source.write_text('id,split,input,label\na,dev,public,blue\n' + ''.join(
        f'x{i},test,private{i},red\n' for i in range(100)))
    tasks = operator('connect', '--table', 'data.csv', '--per-case')['draft']['tasks']
    case = trial._cases(tickets, tasks)('a')
    monkeypatch.setattr(trial, 'read', lambda root: [case])
    reads = []
    original = input_table.read

    def count(*args):
        reads.append(True)
        return original(*args)

    monkeypatch.setattr(input_table, 'read', count)
    trial.check_exam(tickets, tasks)
    assert len(reads) == 1
    source.write_text(source.read_text().replace('private99', 'public'))
    with pytest.raises(trial.ConfigError, match='EXAM_EXPOSED'):
        trial.check_exam(tickets, tasks)
    assert len(reads) == 2
