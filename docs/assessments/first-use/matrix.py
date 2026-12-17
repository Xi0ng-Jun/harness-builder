"""Replay onboarding paths 2-6. Only bundled synthetic graders run on the host."""
import argparse
from contextlib import redirect_stdout
from io import StringIO
import os
from pathlib import Path
import shutil
import sys
from tempfile import TemporaryDirectory
import tomllib

ROOT = Path(__file__).resolve().parents[3]
sys.path.insert(0, str(ROOT / 'src'))

import probe
from harness_builder import project, simple, task_toml, tasks_check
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
    raw = root.with_name('raw')
    probe.documents(raw, program=False)
    missing = probe.cli(raw, 'connect')
    assert 'PROGRAM_INPUT_REQUIRED' in {i['code'] for i in missing['issues']}
    assert not missing['ready'] and not (raw / 'project.toml').exists()
    # A different, already packaged benchmark. No automatic conversion is implied.
    root.mkdir()
    tasks = Path(project.__file__).parent / 'examples/tiny/tasks'
    shutil.copytree(tasks, root / 'tasks')
    created = probe.cli(root, 'init', '--tasks', 'tasks', '--agent', 'dsh', '--model', 'example',
                        '--practice', 'example-practice', '--exam', 'example-exam')
    assert created['created'] and not created['issues']
    row = preview(root)
    assert row['solver'] == 'dsh' and row['scoring']['rule'] == 'task_verifiers'
    assert row['tasks'] == {'practice': 1, 'exam': 1}
    return 'NEEDS PROGRAM: raw files; PLAN: separate Harbor example + DSH (stub runtime)'


def alw(root, site, repo):
    if not (repo / 'tasks').is_dir():
        raise ValueError('--alw should point to an AnalogLayoutWorld checkout containing tasks/')
    # Use the packaged split and a disposable v1 project. Never run external code.
    root.mkdir()
    data = tomllib.loads(project.PROJECT_EXAMPLE.format(name='layout', practice='"practice"', exam='"exam"'))
    data['tasks'].update(taskset='alw', path=str(repo.resolve() / 'tasks'))
    data['materials']['paths'] = []
    data['solver']['model'] = data['developer']['model'] = 'example'
    path = probe.put(root, 'project.toml', task_toml.dump_toml(data))
    config = project.load_project(path, site_path=site)
    rows = tasks_check.read(config)
    assert [len(config.split[s]) for s in ('practice', 'exam')] == [12, 14]
    bad = [r for r in rows if r['problems']]
    assert len(rows) == 26 and not bad, bad[:1]
    row = probe.cli(root, 'plan')
    if not row['plan_id']:
        issue = row['issues'][0]
        assert not row['ready'] and issue['code'] == 'IMAGE_NOT_PINNED', issue
        return f"BLOCKED: 26/26 static only; plan: {issue['code']} {issue['message']}"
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
    parser.add_argument('--exercises', type=Path, help='also create unsolved manual, operator and rule folders in a NEW directory')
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
