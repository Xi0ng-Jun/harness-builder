"""Separate reusable file-project inputs from approved, time-limited runs."""
from pathlib import Path
import os
import re
import shlex
import sys
import time

from . import planning, project, simple, window
from .ledger import Ledger
from .project_paths import ConfigError
from .state import GO_NAME, holder


def _folder():
    root = Path.cwd() / '.hb' / 'experiments'
    if root.parent.is_symlink() or root.is_symlink():
        raise ConfigError('Use a real .hb/experiments directory, not a link.')
    return root


def ids():
    root = _folder()
    return sorted(p.name for p in root.glob('*') if re.fullmatch('[0-9]{6}', p.name))


def location(number):
    if not re.fullmatch('[0-9]{6}', number):
        raise ConfigError('Use a six-digit experiment ID from hb-host results --list.')
    folder = _folder() / number
    state = folder / 'state'
    if any(p.is_symlink() for p in (folder, state, state / 'ledger')):
        raise ConfigError('Refusing linked experiment directory.')
    return state


def select(number):
    history = ids()
    if not number and not history:
        return None
    state = location(number or history[-1])
    if not state.is_dir():
        raise ConfigError('Experiment unavailable. See hb-host results --list.')
    return state


def _saved(state):
    if not (state / 'ledger/ledger.jsonl').is_file():
        raise ConfigError('No approved experiment here. See hb-host results --list.')
    ledger = Ledger(state / 'ledger')
    ledger.check()
    saved = ledger.last('experiment_started')
    if not saved or saved['data']['experiment']['id'] != state.parent.name:
        raise ConfigError('Missing or mismatched experiment approval.')
    return saved['data']


def show_preparation(ns):
    from . import cli
    saved = _saved(ns.state)
    if Ledger(ns.state / 'ledger').last('plan_accepted'):
        return False
    number = saved['experiment']['id']
    busy = holder(ns.state)
    expired = saved['deadline'] <= time.time()
    blocked = (ns.state / 'frozen').exists()
    action = 'status' if busy else 'review_budget' if expired else 'review_history' if blocked else 'resume'
    next_step = {'status': f'hb-host results {number}', 'resume': f'hb-host optimize --resume {number}',
                 'review_budget': 'Window expired. Review before a new experiment.',
                 'review_history': 'Incomplete snapshot. Preserve this experiment and start a new one.'}[action]
    stage = 'preparing' if busy else 'preparation_incomplete'
    cli._emit(ns, dict(stage=stage, ready=False, next_action=action, experiment=saved['experiment'],
                       deadline=window.check(saved['deadline']), in_use=busy),
              lambda: f'Experiment {number}: {stage}. No model run recorded.\nNext: {next_step}')
    return True


def listing():
    rows = []
    for number in reversed(ids()):
        state = location(number)
        if not (state / 'ledger/ledger.jsonl').is_file():
            continue
        saved = _saved(state)
        ledger = Ledger(state / 'ledger')
        last = ledger.last('workflow_finished')
        stage = ('running' if holder(state, GO_NAME) or holder(state) else
                 'delivered' if last and last['data']['reached'] else
                 'expired' if saved['deadline'] <= time.time() else 'stopped')
        rows.append(dict(id=number, stage=stage, deadline=window.check(saved['deadline'])))
    return rows


def _check_remaining(ns):
    if Ledger(ns.state / 'ledger').last('plan_accepted'):
        from . import cli, results
        summary = results.summary(cli._history(ns))
        if summary['delivery']['delivered']:
            raise ConfigError(f'ALREADY_DELIVERED: see hb-host results {ns.resume}.')
        if summary['outcome']['budget_exhausted']:
            raise ConfigError(f'BUDGET_EXHAUSTED: see hb-host results {ns.resume}.')


def _configure(ns):
    if ns.scenario or ns.state:
        raise ConfigError('optimize manages its own state. Use it in the file project directory.')
    if not Path(project.PROJECT_NAME).is_file():
        raise ConfigError('PROJECT_REQUIRED: use hb-host start or connect --apply first.')
    _, data, _ = project._read(project.PROJECT_NAME)
    if data.get('format') != 2 or not isinstance(data.get('agent'), dict) or 'runtime' not in data['agent']:
        raise ConfigError('Native optimization requires a file project. Use hb-host connect.')
    if not isinstance(data.get('tasks'), dict) or not data['tasks'].get('exam'):
        raise ConfigError('SPLIT_REQUIRED: independent reserved cases are required. For one case use plan --test-one.')
    if ns.resume:
        if ns.time_limit or ns.development_time:
            raise ConfigError('Resume keeps the original budget. Omit new limits or start a new experiment.')
        ns.state = select(ns.resume)
        ns.pending_head = None
        if os.path.lexists(ns.state / 'ledger/pending.jsonl'):
            pending = Ledger(ns.state / 'ledger').preview_pending()
            approvals = [e['data'] for e in pending['entries'] if e['kind'] == 'experiment_started']
            if len(approvals) != 1 or approvals[0].get('experiment', {}).get('id') != ns.resume:
                raise ConfigError('Missing or mismatched experiment approval.')
            saved = approvals[0]
            ns.pending_head = pending['head']['hash']
        else:
            saved = _saved(ns.state)
        ns.experiment = saved['experiment']
        if saved['deadline'] <= time.time():
            raise ConfigError('TIME_LIMIT: experiment expired. Review hb-host results before a new optimize.')
        if holder(ns.state, GO_NAME) or holder(ns.state):
            raise ConfigError(f'ALREADY_RUNNING: see hb-host results {ns.resume}.')
        _check_remaining(ns)
        return saved
    history = ids()
    number = f'{int(history[-1]) + 1 if history else 1:06d}'
    ns.state = location(number)
    total = window.duration(ns.time_limit or '30m')
    dev = window.duration(ns.development_time) if ns.development_time else total
    if dev > total:
        raise ConfigError('Development time cannot exceed the optimization window.')
    ns.experiment = dict(id=number, seconds=total, development_seconds=dev)
    return None


def _confirm(plan, saved):
    s = plan.summary
    exp = s['experiment']
    if s.get('warning'):
        print(s['warning'])
    program, budget = s['program'], s['budget']
    print(f"{s['name']} / {exp['id']} | {program['entry']} | editable: {', '.join(program['editable'])}")
    for key, label in [('practice', 'Practice'), ('exam', 'Reserved (no exam)')]:
        tasks = s['split'][key]
        print(f'{label} ({len(tasks)}):', ', '.join(tasks[:10]), '...' if len(tasks) > 10 else '')
    print('Scoring:', s['scoring']['rule'], program.get('score_field', ''), '| higher is better, mean, missing =',
          s['scoring']['failure_score'])
    print('Materials:', ', '.join(m['name'] for m in s['materials']) or 'none')
    print(f"Validated: {len(s['validation']['covered'])}; untested: {s['validation']['untested'] or 'none'}")
    sample = s['validation']['tasks'][0]
    print(f"  {sample['id']} reference / wrong / missing: {sample['reference']} / {sample.get('wrong', '-')} / {sample['nop']}")
    print(f"Developer: {s['developer']} / {s['models']['developer']} ({s['method']}); solver: {s['models']['solver']}")
    if saved:
        print('Resume until', window.check(saved['deadline']), '(UTC); no extra time or requests.')
    else:
        print('New experiment. Total after approval:', planning._limits({'seconds': exp['seconds']}),
              '(includes setup, access check, baseline, development and delivery).')
    print('Development cap for this experiment:', planning._limits(budget['developer']),
          '| per run:', planning._limits(budget['per_run']))
    print('Access check: 1 run; baseline up to', budget['baseline']['max_runs'],
          'runs; delivery up to', budget['delivery_per_nomination']['max_runs'], 'per nomination.')
    print('Plan:', s['plan_id'])
    return input('Authorize these model calls and limits, without an exam? [y/N] ').strip().lower() in ('yes', 'y')


def run(ns, *, validate=False, prepare_only=False):
    from . import cli
    saved = _configure(ns)
    number = ns.experiment['id']
    ns.sandbox, ns.materials, ns.exam, ns.until = 'local', [], False, None
    ns.on_task = None if ns.json else lambda dest, checks, n, tid: print(
        f'Validating {n}/{len(checks)} {tid} (no model calls)', flush=True)
    plan = simple.resolve_plan(Path.cwd(), ns.site, exam=False, test=False, options=ns)
    interactive = not ns.json and sys.stdin.isatty() and not ns.accept_plan
    if (not saved and not ns.accept_plan and plan.inputs and not plan.summary['ready'] and
            (validate or ns.test or (interactive and input(
            'Validate the fixed scorer first (no model calls)? [y/N] ').strip().lower() in ('y', 'yes')))):
        plan = simple.resolve_plan(Path.cwd(), ns.site, exam=False, test=True, options=ns)
    s = plan.summary
    if saved and saved['plan_id'] != s.get('plan_id'):
        raise ConfigError('PLAN_CHANGED: cannot resume changed inputs. Start a new experiment.')
    if ns.accept_plan and ns.accept_plan != s.get('plan_id'):
        raise ConfigError('PLAN_CHANGED: preview optimize again; do not reuse an earlier approval.')
    s['launch_ready'] = s['ready'] and not s.get('launch_issues')
    prefix = ['hb-host', *(['--site', str(ns.site)] if ns.site else []), 'optimize']
    for issue in s['issues']:
        if issue['code'] in ('VALIDATION_REQUIRED', 'VALIDATION_DAMAGED'):
            issue['message'] = 'Validate the fixed scorer with optimize --test before launch.'
    if saved:
        s['resume_until'] = window.check(saved['deadline'])
        s['next_command'] = [*prefix, '--resume', ns.resume]
    elif plan.inputs:
        s['next_command'] = [*prefix, '--time-limit', ns.time_limit or '30m']
        if not s['ready']:
            s['next_command'].append('--test')
        if ns.development_time:
            s['next_command'].extend(['--development-time', ns.development_time])
    if s['ready'] and s.get('launch_issues'):
        s['next_action'] = 'configure_model'
    if prepare_only or not s['launch_ready'] or (not interactive and not ns.accept_plan):
        cli._emit(ns, s, lambda: planning.describe(s))
        return int(not s['launch_ready'])
    if interactive and not _confirm(plan, saved):
        print('Not started. When ready:', shlex.join(s['next_command']))
        return 0
    from .portable import require_consent
    require_consent()
    ns.accept_plan = s['plan_id']
    if saved:
        deadline = saved['deadline']
        if ns.pending_head:
            Ledger(ns.state / 'ledger').recover(ns.pending_head)
            if _saved(ns.state) != saved:
                raise ConfigError('PLAN_CHANGED: experiment approval changed during recovery.')
            _check_remaining(ns)
    else:
        deadline = int(time.time()) + ns.experiment['seconds']
        base = _folder()
        base.parent.mkdir(mode=0o700, exist_ok=True)
        base.mkdir(mode=0o700, exist_ok=True)
        ns.state.parent.mkdir(mode=0o700)
        ns.state.mkdir(mode=0o700)
        Ledger(ns.state / 'ledger').append('experiment_started', experiment=ns.experiment,
                                           plan_id=ns.accept_plan, deadline=deadline)
    ns.cmd, ns.file_program = 'go', True
    ns.project, ns.scenario = plan.project, plan.project.scenario
    ns.detach = not ns.foreground
    ns.stop_at = deadline
    ns._argv = ['--site', str(plan.site.path), 'optimize', '--resume', number,
                '--foreground', '--accept-plan', ns.accept_plan]
    with window.enforce(deadline):
        return cli._go(ns)
