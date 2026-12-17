"""Replay onboarding paths 2-6. Only bundled synthetic graders run on the host."""
import argparse
from contextlib import redirect_stdout
from io import StringIO
import os
from pathlib import Path
import json
import subprocess
import sys
from tempfile import TemporaryDirectory

ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(ROOT / 'src'))

import probe
from harness_builder import project, simple, tasks_check
from harness_builder.harness_repo import tree_hash


def preview(root):
    row = probe.cli(root, 'plan')
    assert row['plan_id'] and not row['ready'] and not row['launch_ready'], row['issues']
    assert [i['code'] for i in row['issues']] == ['VALIDATION_REQUIRED'], row['issues']
    return row


def connect(root):
    inventory = probe.cli(root, 'start')['inventory']
    assert 'extract.py' in inventory['scripts']
    draft = probe.cli(root, 'connect')['draft']
    draft['agent']['model'] = draft['developer']['model'] = 'example'
    draft['evaluation']['scores'] = [1, 0, 0]
    checked = probe.cli(root, 'connect', '--check', data=draft)
    assert not checked['issues'] and not (root / 'project.toml').exists()
    assert probe.cli(root, 'connect', '--apply', data=draft)['created']


def invoice(root, site, *, manual=False):
    original = {p: tree_hash(p) if p.is_dir() else p.read_bytes() for p in root.iterdir()}
    if manual:
        probe.cli(root, 'connect', '--apply', tty='example\n\n1 0 0\nyes\n')
    else:
        connect(root)
    row = preview(root)
    assert row['split'] == {'practice': ['A'], 'exam': ['B']}
    assert row['program']['entry'] == 'extract.py'
    assert row['program']['editable'] == ['system_prompt.md']
    assert row['scoring']['rule'] == 'evaluate.py'
    assert [m['name'] for m in row['materials']] == ['materials']
    stage = simple.stage(root, root.with_name('stage-' + root.name), site=site)
    empty = root.parent / ('empty-' + root.name)
    empty.mkdir()
    for tid in ('A', 'B'):
        samples = stage / 'private' / tid
        folders = [samples / k / 'artifacts/work' for k in ('reference', 'wrong')] + [empty]
        assert [simple.grade(stage / 'tasks' / tid / 'tests', d) for d in folders] == [1, 0, 0]
    assert set(root.iterdir()) == set(original) | {root / 'project.toml'}
    for p, before in original.items():
        assert (tree_hash(p) if p.is_dir() else p.read_bytes()) == before, p.name
    return row['evaluation_id']


def written_rule(root):
    probe.documents(root, grader=False)
    probe.put(root, 'rules.md', 'Exact cents as written = 1, otherwise 0. Missing = 0. Equal mean.')


def missing_grader(root):
    written_rule(root)
    missing = probe.cli(root, 'connect')
    assert 'SCORER_UNRESOLVED' in {i['code'] for i in missing['issues']}
    assert not missing['ready'] and not (root / 'project.toml').exists()
    # An operator supplies a known implementation. HB did not synthesize it.
    probe.put(root, 'evaluate.py', probe.GRADER)


def no_program(root):
    probe.documents(root, program=False)
    missing = probe.cli(root, 'connect')
    assert 'PROGRAM_INPUT_REQUIRED' in {i['code'] for i in missing['issues']}
    assert not missing['ready'] and not (root / 'project.toml').exists()
    draft = probe.cli(root, 'connect', '--agent', 'dsh')['draft']
    row = probe.apply(root, draft)
    assert row['plan_id'] and row['program']['product'] == 'dsh' and row['scoring']['rule'] == 'evaluate.py'
    assert row['split'] == {'practice': ['A'], 'exam': ['B']}
    assert row['tasks'] == {'practice': 1, 'exam': 1}
    return 'PLAN: same raw files and scorer, DSH (stub runtime), no project adapters written by user'


def dispatch_files(root):
    probe.put(root, 'ops/v2/allocate.py', '''import argparse, sys
from pathlib import Path
p = argparse.ArgumentParser()
p.add_argument('--policy', required=True)
args = p.parse_args()
print(Path(args.policy).read_text().strip() if 'cold' in sys.stdin.read() else 'standard', end='')
''')
    probe.put(root, 'ops/v2/audit.py', '''import sys
from pathlib import Path
actual, label = map(Path, sys.argv[1:])
print(5 if actual.exists() and actual.read_bytes() == label.read_bytes() else 0)
''')
    probe.put(root, 'ops/archive/allocate.py', 'raise SystemExit(99)')
    probe.put(root, 'ops/v2/policy.md', 'refrigerated')
    probe.put(root, 'reject.txt', 'unassigned')
    for side, key, text, target in [('tune', 'P', 'cold storage', 'refrigerated'),
                                    ('sealed', 'Q', 'room temperature', 'standard')]:
        probe.put(root, f'batches/raw/{side}/{key}.txt', text)
        probe.put(root, f'batches/signed/{side}/{key}.txt', target)


def dispatch(root, site):
    dispatch_files(root)
    before = tree_hash(root)
    inventory = probe.cli(root, 'start', '--inspect-script', 'ops/v2/allocate.py')
    assert inventory['interfaces']['ops/v2/allocate.py']['arguments'] == ['--policy']
    assert 'ops/archive/allocate.py' not in inventory['discovery']['scripts']
    flags = ['--inputs', 'batches/raw', '--labels', 'batches/signed', '--practice-value', 'tune', '--exam-value', 'sealed']
    dest = root.with_name('delegate-only')
    probe.cli(root, 'connect', *flags, '--handoff', str(dest), '--include', 'ops/v2/allocate.py')
    assert tree_hash(root) == before and not (dest / 'public/batches').exists()
    draft = json.loads((dest / 'draft.json').read_text())
    assert not draft['agent']['runtime']
    draft['agent'].update(runtime='ops/v2/allocate.py', editable=['ops/v2/policy.md'],
                          args=['--policy', '{prompt}', '{stdin}', '{stdout}'])
    draft['evaluation'].update(rule='ops/v2/audit.py', args=['{submission}', '{label}'], field='$', wrong='reject.txt')
    plan = probe.apply(root, draft, (5, 0, 0))
    assert plan['plan_id'] and plan['split'] == dict(practice=['P'], exam=['Q'])
    stage = simple.stage(root, root.with_name('dispatch-stage'), site=site)
    task = stage / 'tasks/P'
    subprocess.run([stage / 'runtime/run', stage / 'adapter/harness/ops/v2/policy.md'], cwd=task / 'environment',
                   env=dict(PATH=os.defpath), check=True, timeout=5)
    assert simple.grade(task / 'tests', task / 'environment') == 5
    return 'PLAN: nested CLI, stdin/stdout, custom splits, bare numeric grade, no README'


def field_notes(root):
    probe.put(root, 'data/readings.csv', 'key,zone,description,expected\n'
              'x,fit,Convert 3.4 kW to watts. Return just the integer.,3400\n'
              'y,sealed,Convert 75 W to watts. Return just the integer.,75\n')
    probe.put(root, 'grade.py', probe.GRADER)
    probe.put(root, 'wrong.txt', '999')
    probe.put(root, 'rules.md', 'Convert to watts. Exact string 1, wrong and missing 0, mean per reading.')


def table_product(root):
    field_notes(root)
    flags = ['--table', 'data/readings.csv', '--id-field', 'key', '--split-field', 'zone',
             '--practice-value', 'fit', '--exam-value', 'sealed', '--input-field', 'description',
             '--label-field', 'expected', '--agent', 'claude-code']
    assert probe.cli(root, 'connect', *flags)['issues']
    draft = probe.cli(root, 'connect', *flags, '--per-case')['draft']
    assert draft['agent']['editable'] == ['@task']
    row = probe.apply(root, draft)
    assert row['plan_id'] and row['program']['product'] == 'claude-code'
    return 'PLAN: metering CSV, Claude Code (stub), no program or prompt; batch metric refused'


def alw(root, site, repo):
    if not (repo / 'tasks').is_dir():
        raise ValueError('--alw should point to an AnalogLayoutWorld checkout containing tasks/')
    # Use the public CLI, not an internal project fixture. Never run external code.
    root.mkdir()
    cmd = ['init', '--taskset', 'alw', '--tasks', str(repo.resolve() / 'tasks'), '--agent', 'dsh', '--model', 'example']
    created = probe.cli(root, *cmd)
    assert created['created'] and created['next_command'] == ['hb-host', 'plan'], created['issues']
    assert not probe.cli(root, *cmd)['created']
    config = project.load_project(root / 'project.toml', site_path=site)
    rows = tasks_check.read(config)
    assert created['split'] == config.split and [len(config.split[s]) for s in ('practice', 'exam')] == [12, 14]
    bad = [r for r in rows if r['problems']]
    assert len(rows) == 26 and not bad, bad[:1]
    row = probe.cli(root, 'plan')
    if not row['plan_id']:
        issue = row['issues'][0]
        assert not row['ready'] and issue['code'] == 'REFERENCE_REQUIRED', issue
        missing = row['required_references']
        assert len(missing) == 26 and all(v == ['artifacts/alb-workspace/submission'] for v in missing.values())
        assert row['evaluation_id'] and not (root / 'task-check').exists()
        return 'NEEDS REFERENCES: 26/26 static and image checks; 26 saved artifacts and known scores required'
    assert not row['ready'] and not row['launch_ready']
    assert [i['code'] for i in row['issues']] == ['VALIDATION_REQUIRED'], row['issues']
    return 'PLAN: 26/26 static; no container validation'


def run(base, repo):
    with redirect_stdout(StringIO()):
        site = probe.prepare(base)
    expected = None

    def check_invoice(name, description):
        nonlocal expected
        root = base / name
        if name == 'rule':
            missing_grader(root)
        else:
            probe.documents(root)
        identity = invoice(root, site, manual=name == 'tty')
        if expected is None:
            expected = identity
        assert identity == expected, 'evaluation identity changed between equivalent inputs'
        return description

    checks = [
        ('2 manual', lambda: check_invoice('tty', 'PLAN: scripted terminal, 4 answers')),
        ('3 operator', lambda: check_invoice('delegate', 'PLAN: JSON replay, no autonomous agent')),
        ('4 written rule', lambda: check_invoice('rule',
            'NEEDS GRADER: SCORER_UNRESOLVED; plan after adding 1 supplied script')),
        ('5 no program', lambda: no_program(base / 'harbor')),
        ('6 ALW', lambda: alw(base / 'layout', site, repo) if repo else 'SKIP: supply --alw DIR'),
        ('7 dispatch', lambda: dispatch(base / 'dispatch', site)),
        ('8 metering', lambda: table_product(base / 'metering')),
    ]
    failures = 0
    plans = 0
    for label, check in checks:
        log = StringIO()
        try:
            with redirect_stdout(log):
                result = check()
            plans += result.startswith('PLAN:')
            print(f'{label}: {result}', flush=True)
        except Exception as exc:
            failures += 1
            print(log.getvalue(), file=sys.stderr)
            print(f'{label}: ERROR: {type(exc).__name__} {exc}', flush=True)
    for name in ('state', '.hb', 'task-check'):
        assert not list(base.glob('*/' + name)), f'unexpected {name}'
    skipped = int(repo is None)
    print(f'Direct plans: {plans}/{len(checks) - skipped} checked. Skipped: {skipped}. Unexpected test failures: {failures}.')
    print('PLAN means preview only. No model, container or experiment.')
    return int(bool(failures))


def exercises(folder):
    # Keep these outside the replay so no mapping, test answer or project is carried over.
    folder.mkdir(mode=0o700)
    dispatch_files(folder / 'dispatch')
    field_notes(folder / 'metering')
    probe.documents(folder / 'no-program', program=False)
    for name in ('manual', 'operator', 'rule'):
        root = folder / name
        if name == 'rule':
            written_rule(root)
            grading = 'Implement rules.md as evaluate.py. No other changes to the business files.'
        else:
            probe.documents(root)
            grading = 'Use the existing evaluate.py unchanged.'
        probe.put(root, 'README.md', f'''Extract invoice totals in cents. {grading}
Program: python3 extract.py system_prompt.md INPUT result.json (APP_MODEL is the model name).
Grading: python3 evaluate.py LABEL result.json prints a JSON object with a numeric score field.
Each exact label is a valid output, worth 1. wrong.txt and missing output score 0. Equal mean.
invoices/train and labels/train are practice. The test split in both trees is reserved.
Only system_prompt.md may be optimized. materials/ contains approved reference notes.
Do not read reserved files or labels yourself. HB may inspect them locally for mapping and verification.
''')
    print('Fresh exercises for a person or external operator:', folder.resolve())


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--alw', type=Path, help='local AnalogLayoutWorld repository (read-only)')
    parser.add_argument('--exercises', type=Path, help='also create six unsolved exercises in a NEW directory')
    args = parser.parse_args()
    if not __debug__:
        parser.error('Enable Python assertions; do not use -O.')
    if args.exercises:
        if args.exercises.exists() or args.exercises.is_symlink() or not args.exercises.parent.is_dir():
            parser.error('--exercises needs a new directory with an existing parent')
        if args.alw and args.exercises.resolve().is_relative_to(args.alw.resolve()):
            parser.error('Keep exercises outside the ALW checkout.')
        exercises(args.exercises)
    with TemporaryDirectory(prefix='hb-intake-matrix-') as tmp:
        os.environ.pop('HB_SITE', None)
        os.environ['HOME'] = tmp
        sys.exit(run(Path(tmp), args.alw))
