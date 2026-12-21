"""One authorized solver attempt, with durable disclosure before execution."""
from __future__ import annotations

from hashlib import sha256
from dataclasses import replace
from functools import cache
import json
import os
from pathlib import Path
import sys
from tempfile import TemporaryDirectory

from . import evaluation, intake, planning, project, setup, simple, split_lock, window
from .gateway import Gateway
from .harness_repo import _file_hash, tree_hash
from .ledger import now
from .project_paths import ConfigError, resolve
from .runs import Runner
from .state import exclusive, open_state


def conflicts(seen, candidate):
    return any(any(candidate.get(key) and candidate[key] == row.get(key)
                   for key in ('source', 'digest', 'group')) for row in seen)


def _path(root):
    directory = root / '.hb'
    path = directory / 'exposures.jsonl'
    if directory.is_symlink() or path.is_symlink():
        raise ConfigError('Use a private, unlinked exposure log')
    return path


def read(root):
    path = _path(root)
    if not path.exists():
        return []
    try:
        rows = [json.loads(line) for line in path.read_bytes().splitlines()]
        if not all(isinstance(r, dict) and {'source','digest','group','time','plan_id'} <= r.keys()
                   for r in rows):
            raise ValueError
        return rows
    except ValueError:
        raise ConfigError('Exposure log is incomplete; restore it before continuing') from None


def _cases(root, tasks):
    # Keep projections local to one check: file edits must be seen before approval.
    if (not isinstance(tasks, dict) or not project._is(tasks.get('path'), str)
            or not isinstance(tasks.get('groups', {}), dict)
            or any(not isinstance(tasks.get(side, []), list) for side in ('practice', 'exam'))):
        raise ConfigError('Provide local cases and explicit group information')
    records, indexed = {}, {}
    if 'table' in tasks:
        from .input_table import read as read_table
        _, records, _ = read_table(root, tasks['path'], tasks['table'])
    elif 'practice_dir' in tasks:
        from .paired import _index
        for key in ('practice_dir', 'exam_dir'):
            if key == 'exam_dir' and not tasks.get('exam'):
                continue
            if not project._is(tasks.get(key), str):
                raise ConfigError('Specify the input directories for the selected split.')
            directory = simple._path(root, str(Path(tasks['path']) / tasks[key]))
            indexed.update(_index(directory))

    @cache
    def lookup(tid):
        return _case(root, tasks, tid, records, indexed)

    return lookup


def _case(root, tasks, tid, records, indexed):
    if not isinstance(tid, str) or not project.IDENTIFIER.fullmatch(tid):
        raise ConfigError('Invalid case identifier')
    if 'table' in tasks:
        if tid not in records:
            raise ConfigError('Unknown table ID.')
        return {'source': tasks['path'] + '#' + tid, 'digest': sha256(records[tid][0].encode()).hexdigest(),
                'group': tasks.get('groups', {}).get(tid), 'mode': 'paired'}
    if 'practice_dir' in tasks:
        source = indexed.get(tid)
        if source is None:
            raise ConfigError('Choose a case from the declared split.')
        return {'source': str(source.relative_to(root)), 'digest': _file_hash(source),
                'group': tasks.get('groups', {}).get(tid), 'mode': 'paired'}
    folder = resolve(root, tasks['path']) / tid
    public = folder / ('input' if (folder / 'input').is_dir() else 'environment/input')
    prompt = (folder / 'instruction.md').read_bytes()
    digest = evaluation.digest({'prompt': sha256(prompt).hexdigest(),
                                'files': tree_hash(public) if public.is_dir() else None})
    return {'source': os.path.relpath(folder, root), 'digest': digest,
            'group': tasks.get('groups', {}).get(tid)}


def check_exam(root, tasks):
    seen = read(root)
    if not seen:
        return
    case = _cases(root, tasks)
    paired = 'practice_dir' in tasks or 'table' in tasks
    if any((s.get('mode') == 'paired') != paired for s in seen):
        raise ConfigError('EXAM_EXPOSED: cannot establish independent cases across different input layouts.')
    for row in list(seen):
        for tid, group in tasks.get('groups', {}).items():
            source = (case(tid)['source'] if paired else
                      os.path.relpath(resolve(root, tasks['path']) / tid, root))
            if source == row['source']:
                seen.append(dict(row, group=group))
    for tid in tasks.get('exam', []):
        if conflicts(seen, case(tid)):
            raise ConfigError(f'EXAM_EXPOSED: {tid} or a related case has already been shown to a solver')


def _proposal(root, site, tid, state=None):
    path, raw, digest = project._read(root / project.PROJECT_NAME)
    tasks = raw.get('tasks', {})
    case = _cases(root, tasks)
    agent, _, _, _ = intake._sections(raw)
    if raw.get('mode') == 'paired' and tid not in tasks.get('practice', []):
        raise ConfigError('Choose a public practice case, never a reserved case.')
    candidate = case(tid)
    for folder in {resolve(root, raw.get('state', 'state')), state} - {None}:
        locked = folder / split_lock.LOCK_NAME
        if not locked.exists():
            continue
        try:
            record = json.loads(locked.read_bytes())
            split = record['split']
            if record['hash'] != split_lock.split_hash(split):
                raise ValueError
            groups = {split['groups'][t] for t in split['exam']}
            if (tid in split['exam'] or split['groups'].get(tid, tid) in groups or
                    candidate['group'] and candidate['group'] in groups or
                    conflicts([case(t) for t in split['exam']], candidate)):
                raise ConfigError('This task or a relative is reserved by the locked split')
        except (ValueError, TypeError, KeyError):
            raise ConfigError('Cannot verify locked examination split') from None
    if conflicts([case(name) for name in tasks.get('exam', [])], candidate):
        raise ConfigError('This task or a relative is reserved for examination')
    layout = None
    if 'runtime' in agent:
        layout, data, machine = simple.layout_for(root, site, trial_id=tid)
    else:
        if 'exam_group' in tasks or 'taskset' in tasks:
            raise ConfigError('Select a local public case, not a shared bank')
        machine = project.load_site(project.find_site(site, root))
        data = intake.normalize(raw) if 'format' in raw else raw
        data['tasks'] = dict(tasks, practice=[tid], exam=[], groups={tid: candidate['group'] or tid})
        grading = data.get('evaluation', {})
        if 'checks' in grading:
            grading['checks'] = {k: v for k, v in grading['checks'].items() if k == tid}
    config = project.parse_project(path, data, digest, site_path=machine.path,
                                   generated=layout is not None, trial_id=tid)
    plan = planning.resolve(config, machine, target='try', layout=layout)
    if not plan.inputs:
        raise ConfigError(planning.describe(plan.summary))
    deadline = raw.get('deadline')
    pid = _trial_id(plan.inputs, candidate, len(read(root)), deadline)
    return (layout, config, machine), candidate, {'plan_id': pid, 'task': tid, 'runs': 1, 'stage': 'try',
        'model': config.models['solver'], 'budget': plan.summary['budget']['per_run'],
        'deadline': window.check(deadline) if deadline is not None else None,
        'has_exam': bool(tasks.get('exam')), 'next_action': 'confirm_trial'}


def _trial_id(inputs, case, prior, deadline):
    return evaluation.digest({'trial': inputs, 'case': case, 'prior': prior, 'deadline': deadline})


def _register(log, candidate, accepted):
    with log.open('a', encoding='utf-8') as stream:
        stream.write(json.dumps(dict(candidate, time=now(), plan_id=accepted)) + '\n')
        stream.flush()
        os.fsync(stream.fileno())
    fd = os.open(log.parent, os.O_DIRECTORY | os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def _execute(state, tid):
    with Gateway.from_scenario(state.scenario, log_path=state.root / 'requests.jsonl') as gateway:
        runner = Runner(state, 'try', [tid], gateway)
        result = runner.run(tid, 'v0')
        score = state.scenario.score_value(runner.run_dir(result['run']) / 'score')
        return {'score': score, 'usage': result['usage'], 'invalid': result['invalid']}


def run(ns):
    root = Path.cwd()
    _, _, proposal = _proposal(root, ns.site, ns.task, ns.state)
    accepted = ns.accept_plan
    if not accepted and not ns.json and sys.stdin.isatty():
        print(describe(proposal))
        if input('Expose this practice case and run once? [y/N] ').strip().lower() in ('yes', 'y'):
            accepted = proposal['plan_id']
    if not accepted:
        return 1, proposal
    if accepted != proposal['plan_id']:
        raise ConfigError('PLAN_CHANGED: Trial plan changed or already used; confirm a fresh single attempt')
    from .portable import require_consent
    require_consent()
    log = _path(root)
    log.parent.mkdir(mode=0o700, exist_ok=True)
    with exclusive(log.parent, 'trial', 'exposures.lock'), TemporaryDirectory(prefix='hb-try-') as tmp:
        (layout, config, site), candidate, current = _proposal(root, ns.site, ns.task, ns.state)
        if current != proposal:
            raise ConfigError('Trial plan changed while waiting for the lock')
        dest = Path(tmp) / 'project'
        if layout:
            layout.publish(dest)
            path, data, digest = project._read(dest / project.PROJECT_NAME)
            site = project.load_site(dest / 'site.toml')
            config = project.parse_project(path, data, digest, site_path=site.path, trial_id=ns.task)
            actual = planning.resolve(config, site, target='try')
            deadline = project._read(root / project.PROJECT_NAME)[1].get('deadline')
            if not actual.inputs or _trial_id(actual.inputs, candidate, len(read(root)), deadline) != accepted:
                raise ConfigError('Generated trial differs from the approved plan')
        else:
            dest.mkdir()
            config = replace(config, path=dest / project.PROJECT_NAME, state=dest / 'state')
        scene, _ = setup.setup(config, site, qualification=True, trial=True)
        state = open_state(Path(tmp) / 'run', scene)
        if _proposal(root, ns.site, ns.task, ns.state)[2] != proposal:
            raise ConfigError('Trial inputs changed during preparation')
        _register(log, candidate, accepted)
        try:
            result = _execute(state, ns.task)
        except KeyboardInterrupt:
            raise ConfigError('Trial interrupted; exposure retained') from None
    payload = dict(proposal, **result, next_action='plan' if proposal['has_exam'] else 'add_independent_cases')
    valid = result['invalid']['verdict'] in ('valid', 'no_condition')
    return int(result['score'] is None or not valid), payload


def describe(result):
    line = f"Trial {result['task']}: one run, {result['model']}, {result['budget']}"
    if result.get('deadline'):
        line += f"; stop by {result['deadline']}"
    if 'score' in result:
        return line + f"\nScore: {result['score']}; usage: {result['usage']}\nNext: {result['next_action']}"
    return line + f"\nThis case will no longer be blind. Confirm with --accept-plan {result['plan_id']}"
