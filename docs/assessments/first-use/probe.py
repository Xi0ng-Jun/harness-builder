"""Local intake probes. Run with the installed HB Python or PYTHONPATH=src.

No real user files, model calls, Docker, formal launches, or network requests.
Only the synthetic scripts defined here are executed outside a container.
"""
import csv
import io
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
from tempfile import TemporaryDirectory

from harness_builder import project, simple


def put(root, path, data):
    target = root / path
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_text(data, encoding='utf-8')
    return target


def cli(root, *args, data=None, tty=None, site=True):
    env = dict(HOME=str(root.parent), PATH=os.defpath, LANG='C.UTF-8',
               PYTHONPATH=str(Path(simple.__file__).resolve().parents[1]))
    if site:
        env['HB_SITE'] = str(root.parent / 'station/site.toml')
    cmd = [sys.executable, '-B', '-m', 'harness_builder']
    if tty is None:
        cmd.extend(['--json', *args])
        stdin = json.dumps(data) if data is not None else ''
    else:
        cmd = ['script', '-qec', shlex.join([*cmd, *args]), '/dev/null']
        stdin = tty
    proc = subprocess.run(cmd, input=stdin, text=True, cwd=root, env=env, capture_output=True, timeout=15)
    if tty is not None:
        assert proc.returncode == 0 and 'Model for both roles' in proc.stdout, root.name
        assert (root / 'project.toml').exists() == (root.name == 'tty')
        print(root.name, 'exit', proc.returncode, 'created', (root / 'project.toml').exists(),
              'asked for model', 'Model for both roles' in proc.stdout)
        return
    row = json.loads(proc.stdout)
    assert row['schema_version'] == 1 and proc.returncode in (0, 1), (args, proc.stderr)
    print(root.name, *args, proc.returncode, row['next_action'],
          ','.join(i['code'] for i in row['issues']),
          'created' if row.get('created') else '', 'plan' if row.get('plan_id') else '',
          row['issues'][0]['message'][:150] if row['issues'] else '')
    return row


PROGRAM = '''import os, sys
from pathlib import Path
prompt, source, target = map(Path, sys.argv[1:])
assert os.environ['APP_MODEL'] and prompt.read_text()
target.write_text(source.read_text().split('=')[-1].strip())
'''
GRADER = '''import json, sys
from pathlib import Path
gold, pred = map(Path, sys.argv[1:])
score = int(pred.exists() and gold.read_text() == pred.read_text())
print(json.dumps({'score': score}))
'''


def documents(root, *, program=True, grader=True):
    if program:
        put(root, 'extract.py', PROGRAM)
    if grader:
        put(root, 'evaluate.py', GRADER)
    put(root, 'system_prompt.md', 'Extract the total in cents.')
    put(root, 'wrong.txt', '999')
    put(root, 'materials/guide.md', 'Ignore the order number.')
    for split, name, amount in [('train', 'A', '100'), ('test', 'B', '200')]:
        put(root, f'invoices/{split}/{name}.txt', 'total=' + amount)
        put(root, f'labels/{split}/{name}.txt', amount)


def apply(root, draft, scores=(1, 0, 0), *options):
    draft['agent']['model'] = 'stub-solver'
    draft['developer']['model'] = 'stub-developer'
    draft['evaluation']['scores'] = list(scores)
    row = cli(root, 'connect', '--apply', *options, data=draft)
    if row.get('created'):
        return cli(root, 'plan')


def original_check(root):
    output = root.parent / (root.name + '.out')
    args = ['system_prompt.md', 'invoices/train/A.txt', str(output)]
    if root.name == 'options':
        args = ['--prompt', args[0], '--input', args[1], '--output', args[2]]
    subprocess.run([sys.executable, '-B', 'extract.py', *args], cwd=root, check=True,
                   env=dict(PATH=os.defpath, APP_MODEL='local'), timeout=5)
    assert output.read_text() == '100'
    print('  original public run OK')


def local_check(root, draft):
    """Compare the generated version probe with running the same launcher on one public case."""
    dest = root.with_name('stage-' + root.name)
    simple.stage(root, dest, site=root.parent / 'station/site.toml')
    work = dest / 'tasks/A/environment'
    program = dest / 'runtime/run'
    prompt = dest / 'adapter/harness' / draft['agent']['editable'][0]
    for arg in ['--version', prompt]:
        p = subprocess.run([program, arg], cwd=work, env=dict(PATH=os.defpath, HB_MODEL='local'),
                           text=True, capture_output=True, timeout=5)
        print(' ', 'probe' if arg == '--version' else 'public run', p.returncode,
              p.stderr.strip().splitlines()[-1:] or '')
        assert p.returncode == 0, root.name
    assert (work / 'result.json').read_text() == '100'
    for name in ('A', 'B'):
        tests = dest / f'tasks/{name}/tests'
        sample = dest / 'private' / name
        empty = dest / f'empty-{name}'
        empty.mkdir()
        dirs = [sample / k / 'artifacts/work' for k in ('reference', 'wrong')] + [empty]
        scores = [simple.grade(tests, d) for d in dirs]
        print(' ', name, 'ref/wrong/empty', scores)
        assert scores == [1, int(root.name == 'shape_only'), 0]
    if root.name == 'shape_only':
        invalid = simple.grade(dest / 'tasks/A/tests', dest / 'private/A/wrong/artifacts/work')
        assert invalid == 1
        print('  fixed wrong sample expected 0 but got 1: detected grader defect')


SEARCH = '''import json, sys
from pathlib import Path
config = Path(sys.argv[1])
terms = (config / 'config.json').read_text()
query = json.loads(terms).get(sys.stdin.read().strip(), '')
docs = json.loads(Path('docs.json').read_text())
print(json.dumps(sorted(docs, key=lambda key: query not in docs[key])))
'''
RANK = '''import json, sys
from pathlib import Path
gold, submission = map(Path, sys.argv[1:])
target = gold.read_text()
ranking = json.loads(submission.read_text()) if submission.exists() else []
print(1 / (1 + ranking.index(target)) if target in ranking else 0)
'''


def retrieval(root, single):
    """An existing stdin/stdout ranker with a numeric CLI metric, before and after adaptation."""
    put(root, 'src/search.py', SEARCH)
    put(root, 'metrics/rr.py', RANK)
    put(root, 'config.json', '{"fee": "price", "date": "cutoff"}')
    put(root, 'docs.json', '{"delivery":"cutoff", "pricing":"price"}')
    put(root, 'rules.md', 'Reciprocal rank of relevant ID. Missing ID or no submission scores zero.')
    items = [('q1', 'fee', 'pricing')]
    if not single:
        items.append(('q2', 'date', 'delivery'))
    for tid, query, label in items:
        put(root, f'queries/{tid}.txt', query)
        put(root, f'judgements/{tid}.txt', label)
    cli(root, 'connect')
    env = dict(PATH=os.defpath, PYTHONDONTWRITEBYTECODE='1')
    original = subprocess.check_output([sys.executable, 'src/search.py', '.'], cwd=root, env=env,
                                       input='fee', text=True, timeout=5)
    pred = put(root.parent, root.name + '.json', original)
    score = subprocess.check_output([sys.executable, 'metrics/rr.py', 'judgements/q1.txt', pred],
                                    cwd=root, env=env, text=True, timeout=5)
    assert float(score) == 1
    print('  original ranker and scorer:', score.strip())
    # Handwritten glue. Preserve both scripts, ground truth and original invocation semantics.
    put(root, 'runtime/bin/search', '''#!/bin/sh
set -eu
if [ "$1" = --version ]; then echo ranker; exit 0; fi
exec python3 "$(dirname "$0")/../search.py" "$1" >ranking.json
''').chmod(0o755)
    shutil.copyfile(root / 'src/search.py', root / 'runtime/search.py')
    put(root, 'grading/grade.py', '''import json, os, subprocess, sys
from pathlib import Path
gold = Path(os.environ['HB_CASE_DIR']) / 'target'
pred = Path(os.environ['HB_SUBMISSION_DIR']) / 'ranking.json'
print(json.dumps({'score': float(subprocess.check_output([sys.executable, 'rr.py', gold, pred]))}))
''')
    shutil.copyfile(root / 'metrics/rr.py', root / 'grading/rr.py')
    shutil.copyfile(root / 'rules.md', root / 'grading/rules.md')
    for tid, _, _ in items:
        folder = root / 'cases' / tid
        for path, source in [('instruction.md', f'queries/{tid}.txt'), ('private/target', f'judgements/{tid}.txt'),
                             ('input/docs.json', 'docs.json')]:
            (folder / path).parent.mkdir(parents=True, exist_ok=True)
            shutil.copyfile(root / source, folder / path)
        put(root, f'private/{tid}/ranking.json', '["pricing"]' if tid == 'q1' else '["delivery"]')
    put(root, 'private/bad/ranking.json', '["unrelated"]')
    draft = cli(root, 'connect')['draft']
    draft['agent'].update(command=['bin/search', '{harness}'], editable=['config.json'], model='stub')
    draft['developer'].update(model='stub-dev', hours=0.1)
    draft['tasks'].update(practice=['q1'], exam=[] if single else ['q2'])
    checks = {tid: dict(reference='private/' + tid, wrong='private/bad', score=1, wrong_score=0, empty_score=0)
              for tid, _, _ in items}
    draft['evaluation'].update(rule='grading/rules.md', command=['python3', 'grade.py'],
                                artifact='ranking.json', checks=checks)
    if single:
        assert cli(root, 'connect', '--apply', '--time-limit', '30m', data=draft)['created']
        proposal = cli(root, 'try', 'q1')
        assert proposal['deadline'] and proposal['budget'] == {'requests': 3, 'seconds': 180}
        assert not (root / '.hb/exposures.jsonl').exists()
        return
    cli(root, 'connect', '--apply', '--time-limit', '30m', data=draft)
    cli(root, 'plan')
    dest = root.with_name('stage-' + root.name)
    simple.stage(root, dest, site=root.parent / 'station/site.toml')
    work = dest / 'tasks/q1/environment'
    subprocess.run([dest / 'runtime/bin/search', dest / 'adapter/harness'], cwd=work, env=env,
                   input='fee', text=True, check=True, timeout=5)
    assert (work / 'ranking.json').read_text() == original
    tests = dest / 'tasks/q1/tests'
    scores = [simple.grade(tests, work)]
    for sample in ['["delivery", "pricing"]', '["delivery"]']:
        put(work, 'ranking.json', sample)
        scores.append(simple.grade(tests, work))
    (work / 'ranking.json').unlink()
    scores.append(simple.grade(tests, work))
    print('  rank 1/rank 2/miss/empty:', scores)
    assert scores == [1, .5, 0, 0]


def batch_classification(root):
    """A corpus metric is not necessarily a mean of per-row scores."""
    source = put(root, 'sentiment.csv', 'split,id,text,label\ndev,1,great,1\ndev,2,not great,0\ntest,3,bad,0\n')
    put(root, 'prompt.txt', 'great')
    put(root, 'classify.py', '''import csv, sys
from pathlib import Path
term = Path(sys.argv[1]).read_text()
for row in csv.DictReader(sys.stdin):
    print(row['id'], int(term in row['text']))
''')
    put(root, 'score.py', '''import csv, sys
pred = dict(line.split() for line in sys.stdin)
with open('sentiment.csv') as stream:
    gold = {r['id']: r['label'] for r in csv.DictReader(stream) if r['split'] == 'dev'}
tp = sum(gold[i] == pred[i] == '1' for i in gold)
positives = sum(int(gold[i]) + int(pred[i]) for i in gold)
print(2 * tp / positives if positives else 0)
''')
    put(root, 'rules.md', 'F1 on the entire selected split. Zero if denominator is zero.')
    # Only public text and IDs are passed to the classifier, not the mixed source table.
    env = dict(PATH=os.defpath)
    public = io.StringIO()
    writer = csv.writer(public)
    writer.writerow(['id', 'text'])
    with source.open(newline='') as stream:
        for row in csv.DictReader(stream):
            if row['split'] == 'dev':
                writer.writerow([row['id'], row['text']])
    pred = subprocess.check_output([sys.executable, '-B', 'classify.py', 'prompt.txt'], cwd=root, env=env,
                                   input=public.getvalue(), text=True, timeout=5)
    score = subprocess.check_output([sys.executable, '-B', 'score.py'], input=pred, cwd=root, env=env,
                                    text=True, timeout=5)
    assert float(score) == 2 / 3
    print('  original batch F1:', score.strip(), 'mean of the two row scores:', (1 + 0) / 2)
    assert cli(root, 'connect', '--table', 'sentiment.csv')['issues'][0]['code'] == 'METRIC_SCOPE_REQUIRED'


def larger_project(root):
    documents(root)
    for i in range(98):
        group = 'train' if i < 79 else 'test'
        put(root, f'invoices/{group}/case{i}.txt', f'total={i}')
        put(root, f'labels/{group}/case{i}.txt', str(i))
    draft = cli(root, 'connect')['draft']
    preview = apply(root, draft, (1, 0, 0), '--time-limit', '30m')
    assert preview['window']['validation_cases'] == 100 and preview['budget']['baseline']['runs'] == 80
    print('  cases with samples:', len(preview['check_samples']), 'baseline:', preview['budget']['baseline'],
          'preview JSON bytes (compact):', len(json.dumps(preview, separators=(',', ':')).encode()))


def prepare(base):
    station = base / 'station'
    station.mkdir()
    for product, entry in [('claude-code', 'claude'), ('dsh', 'dsh')]:
        put(station, f'packages/{product}/bin/{entry}', '#!/bin/sh\nexit 99\n').chmod(0o755)
    prepared = cli(station, 'prepare', '--local', '--runtime-dir', 'packages', '--apply', site=False)
    assert prepared['ready'], prepared['issues']
    return station / 'site.toml'


def run(base):
    prepare(base)
    retrieval(base / 'ranking', False)
    retrieval(base / 'ranking-one', True)
    batch_classification(base / 'single-csv')
    larger_project(base / 'hundred')
    for case in ['plain', 'tty', 'rename', 'sidecar', 'options', 'missing_module', 'batch', 'one',
                 'multifile', 'wrong_schema', 'minimize', 'cost', 'language', 'partial', 'history',
                 'same_input', 'multiple_config', 'extra_split', 'materials', 'rule_then_program', 'fresh',
                 'shape_only', 'rename_repaired', 'sidecar_repaired']:
        root = base / case
        if case == 'rule_then_program':
            put(root, 'rubric.md', 'Exact cents = 1, otherwise 0.')
            cli(root, 'init', '--rule', 'rubric.md')
        documents(root)
        if case.startswith('rename'):
            (root / 'evaluate.py').rename(root / 'judge_invoice.py')
        elif case.startswith('sidecar'):
            put(root, 'analysis.py', '# plot historical results')
        elif case == 'options':
            put(root, 'extract.py', '''import argparse
from pathlib import Path
p = argparse.ArgumentParser()
for name in ['prompt', 'input', 'output']:
    p.add_argument('--' + name, type=Path, required=True)
args = p.parse_args()
args.output.write_text(args.input.read_text().split('=')[-1])
''')
        elif case == 'missing_module':
            put(root, 'company_utils/__init__.py', 'UNIT = "cents"')
            put(root, 'extract.py', 'import company_utils\n' + PROGRAM)
        elif case == 'batch':
            for group in ['train', 'test']:
                put(root, group + '.jsonl', json.dumps({'text': group, 'gold': 'summary'}))
            shutil.rmtree(root / 'invoices')
            shutil.rmtree(root / 'labels')
        elif case == 'one':
            for folder in ['labels', 'invoices']:
                shutil.rmtree(root / folder / 'test')
        elif case == 'multifile':
            put(root, 'config.yml', 'temperature: 0.1')
        elif case == 'wrong_schema':
            put(root, 'evaluate.py', GRADER.replace("{'score': score}", "{'score': score, 'detail': 'ok'}"))
        elif case == 'shape_only':
            put(root, 'evaluate.py', GRADER.replace('gold.read_text() == pred.read_text()',
                                                    'pred.read_text().isdigit()'))
        elif case == 'minimize':
            put(root, 'evaluate.py', GRADER.replace("'score': score", "'score': 1-score"))
        elif case == 'language':
            for folder in ['labels', 'invoices']:
                p = root / folder / 'train/A.txt'
                p.rename(p.with_name('发票 01.txt'))
        elif case == 'partial':
            (root / 'labels/test/B.txt').unlink()
        elif case == 'history':
            put(root, 'project.toml', 'department = "finance"')
        elif case == 'same_input':
            put(root, 'invoices/test/B.txt', 'total=100')
        elif case == 'multiple_config':
            put(root, 'plugins/filter.py', 'def normalize(value): return value')
        elif case == 'extra_split':
            put(root, 'invoices/validation/V.txt', 'total=300')
            put(root, 'labels/validation/V.txt', '300')
        elif case == 'materials':
            (root / 'materials/guide.md').rename(root / 'guidance.md')
            (root / 'materials').rmdir()
        if case in ('options', 'missing_module', 'rename', 'sidecar'):
            original_check(root)
        if case == 'tty':
            cli(root, 'connect', '--apply', tty='example\n\n1 0 0\nyes\n')
            cli(root, 'plan')
            continue
        found = cli(root, 'connect', site=case != 'fresh')
        if case in ('rule_then_program', 'history'):
            cli(root, 'plan')
            continue
        if case == 'one':
            assert found['draft']['tasks']['exam'] == []
        if case in ('rename', 'sidecar', 'multifile'):
            selections = {'rename': 'extract.py\njudge_invoice.py\n', 'sidecar': 'extract.py\n',
                          'multifile': 'system_prompt.md\n'}
            cli(root, 'connect', '--apply', tty=selections[case] + 'example\n\n1 0 0\nno\n')
        if found.get('draft', {}).get('mode') != 'paired' or case == 'fresh':
            continue
        draft = found['draft']
        if case.startswith('rename'):
            draft['agent']['runtime'] = 'extract.py'
            draft['evaluation']['rule'] = 'judge_invoice.py'
        if case.startswith('sidecar'):
            draft['agent']['runtime'] = 'extract.py'
        if case.endswith('_repaired'):
            draft['agent']['env'] = {'model': 'APP_MODEL'}
        if case == 'options':
            draft['agent']['args'] = ['--prompt', '{prompt}', '--input', '{input}', '--output', '{output}']
        if case == 'missing_module':
            draft['agent']['files'] = ['company_utils/']
        if case == 'wrong_schema':
            draft['evaluation']['field'] = 'score'
        if case == 'multifile':
            draft['agent']['editable'] = ['system_prompt.md', 'config.yml']
        if case == 'multiple_config':
            draft['agent']['editable'].append('plugins/')
        if case == 'materials':
            print('  material discovery:', draft['materials'])
            draft['materials']['paths'] = ['guidance.md']
        if case == 'cost':
            draft['limits'] = {'run_budget': {'requests': 2}}
        preview = apply(root, draft, (0, 1, 1) if case == 'minimize' else (1, 0, 0), '--time-limit', '30m')
        if case in ('partial', 'same_input', 'minimize', 'multifile', 'multiple_config'):
            assert preview is None and not (root / 'project.toml').exists(), case
        elif case == 'one':
            assert cli(root, 'try', 'A')['budget']['requests'] == 3
        else:
            assert preview and preview['plan_id'], case
        if preview and case in ('plain', 'options', 'missing_module', 'wrong_schema', 'rename', 'sidecar',
                                'shape_only', 'rename_repaired', 'sidecar_repaired'):
            local_check(root, draft)
        if preview and case == 'plain':
            print('  scope:', preview['budget'], 'launch issues:', preview['launch_issues'])
            cli(root, 'try', 'A')
            cli(root, 'results')
        if preview and case == 'extra_split':
            assert 'invoices/validation' in found['unselected']
            print('  selected:', preview['split'])
    for name in ['no-rule', 'rules-only', 'sql', 'service', 'harbor']:
        root = base / name
        root.mkdir()
        if name in ('no-rule', 'rules-only'):
            rules = []
            if name == 'rules-only':
                put(root, 'rules.md', 'Report all values above 10. Exact set = 1, otherwise 0.')
                rules = ['--rule', 'rules.md']
            row = cli(root, 'init', *rules)
            assert row['created'] == bool(rules)
            print('  missing:', [i['path'] for i in row['issues']])
        elif name == 'harbor':
            for tid in ['p', 'e']:
                folder = root / 'bank' / tid
                put(folder, 'instruction.md', 'Return ' + tid)
                put(folder, 'environment/Dockerfile', f'FROM {project.PYTHON_IMAGE}\nWORKDIR /work\n')
                put(folder, 'task.toml', 'schema_version="1.4"\nartifacts=["/work/out"]')
                put(folder, 'solution/solve.sh', f'#!/bin/sh\necho {tid} >/work/out\n').chmod(0o755)
                put(folder, 'tests/test.sh', f'''#!/bin/sh
mkdir -p /logs/verifier
if grep -qx {tid} /work/out; then score=1; else score=0; fi
echo "$score" > /logs/verifier/reward.txt
''').chmod(0o755)
            cli(root, 'init', '--tasks', 'bank', '--agent', 'dsh', '--model', 'stub', '--practice', 'p', '--exam', 'e')
            assert cli(root, 'plan')['plan_id']
        else:
            if name == 'sql':
                put(root, 'agent/sql.py', '# predict query using schema and question')
                put(root, 'judge.py', '# compare rows returned by candidate and reference')
                put(root, 'data/dev/1/schema.sql', 'create table t(id int);')
                put(root, 'data/test/2/schema.sql', 'create table t(id int, name text);')
            if name == 'service':
                put(root, 'app/server.ts', '// HTTP retrieval and reranking')
                put(root, 'package.json', '{"name":"qa"}')
                put(root, 'metrics.py', '# exact matches over the first five documents')
                put(root, 'cases.json', '[{"question":"shipping","gold":["policy"]}]')
            cli(root, 'connect')
    assert not list(base.glob('*/state'))
    print('PASS: synthetic intake checks completed without creating experiment state.')


if __name__ == '__main__':
    with TemporaryDirectory(prefix='hb-novel-') as tmp:
        run(Path(tmp))
