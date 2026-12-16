"""User-facing experiment summary and idempotent publication of accepted deliveries."""
from __future__ import annotations

import json
from pathlib import Path
from statistics import fmean
import time

from . import delivery, evidence, report, window
from .harness_repo import HarnessError, tree_hash
from .state import GO_NAME, holder


def _identity(state):
    entry = state.ledger.last('evaluation_frozen') or state.ledger.last('split_locked')
    return entry['hash']


def _matches(path, identity, passed):
    try:
        if path.is_symlink() or path.parent.is_symlink() or not path.is_dir():
            return False
        for name in ('harness', 'README.md', 'report.json', 'delivery.json'):
            if (path / name).is_symlink() or not (path / name).exists():
                return False
        receipt = json.loads((path / 'delivery.json').read_bytes())
        return (receipt == {'experiment': identity, 'hash': passed['hash'], 'version': passed['version']}
                and tree_hash(path / 'harness') == passed['hash'])
    except (OSError, ValueError, HarnessError):
        return False


def publish(state, output: Path):
    passed = delivery.accepted(state)
    if not passed:
        return None
    identity = _identity(state)
    path = output / identity[:16]
    if output.is_symlink() or path.is_symlink():
        return None
    try:
        if not path.exists():
            delivery.export_accepted(state.root, path)
            receipt = {'experiment': identity, 'hash': passed['hash'], 'version': passed['version']}
            with (path / 'report.json').open('x', encoding='utf-8') as stream:
                json.dump(report.build(state), stream, ensure_ascii=False, indent=2)
            with (path / 'delivery.json').open('x', encoding='utf-8') as stream:
                json.dump(receipt, stream)
        if not _matches(path, identity, passed):
            return None
        end = state.ledger.last('exam_finished') or state.ledger.last('exam_closed')
        if end:
            extra = path / f"exam-{end['seq']}.json"
            if not extra.exists():
                with extra.open('x', encoding='utf-8') as stream:
                    json.dump(report.build(state), stream, ensure_ascii=False, indent=2)
        return path
    except (OSError, ValueError, delivery.DeliveryError, HarnessError):
        return None


def _baseline(rows, tasks):
    cells = {}
    for task in tasks:
        matching = [r for r in rows if r['task'] == task and r['pool'] == 'baseline'
                    and r.get('version') == 'v0' and evidence.eligible(r)]
        if matching and len({(r['condition_id'], r['harness_hash']) for r in matching}) == 1:
            cells[task] = evidence._cell(matching)
    means = [cell['mean'] for cell in cells.values()]
    return {'total': len(tasks), 'covered': len(cells), 'tasks': cells,
            'mean': fmean(means) if means else None,
            'missing_scores': sum(c['missing'] for c in cells.values()),
            'unverified': sorted(set(tasks) - cells.keys())}


def _outcome(entries, busy, stage, balance):
    events = {e['kind']: e for e in entries}
    launch = events.get('experiment_started', {}).get('data')
    accepted = events.get('plan_accepted', {}).get('data', {})
    end = launch['deadline'] if launch else accepted.get('inputs', {}).get('deadline')
    left = max(0, int(end - time.time())) if end else None
    completed = entries[-1]['data'] if entries[-1]['kind'] == 'workflow_finished' else {}
    session = events.get('dev_session_finished', {}).get('data', {})
    timed_out = session.get('agent_result', {}).get('timed_out')
    code = reason = None
    if not busy and stage not in ('delivered', 'examined', 'exam_incomplete'):
        if completed.get('reason'):
            reason = completed['reason']
            code = 'DEVELOPMENT_TIMEOUT' if completed['stopped_at'] == 'develop' and timed_out else 'RUN_STOPPED'
        elif timed_out:
            code, reason = 'DEVELOPMENT_TIMEOUT', 'Development session timed out.'
        elif left == 0:
            code, reason = 'TIME_LIMIT', 'The approved experiment window has ended.'
        elif session.get('error') or events.get('stop_requested'):
            code, reason = 'INTERRUPTED', 'The run was interrupted.'
        elif stage == 'delivery_failed':
            code, reason = 'DELIVERY_FAILED', 'The nominated version did not pass the delivery check.'
        elif events.get('check_finished', {}).get('data', {}).get('ok') is False:
            code, reason = 'CHECK_FAILED', 'Access check failed before development.'
    exhausted = left == 0 or (stage not in ('nominated', 'delivered', 'examined') and 0 in balance.values())
    return {'id': launch['experiment']['id'] if launch else None,
            'deadline': window.check(end) if end else None, 'remaining_seconds': left,
            'code': code, 'reason': reason, 'budget_exhausted': exhausted,
            'activity': busy.get('what') if busy else None}


def summary(state, data=None):
    data = report.build(state) if data is None else data
    entries = state.ledger.entries()
    identity = _identity(state)
    done = data['delivery']['delivered']
    nominations = data['delivery']['designations']
    checks = data['delivery']['checks']
    candidate = done['version'] if done else nominations[-1]['version'] if nominations else None
    exams = data['exams']
    busy = holder(state.root) or holder(state.root, GO_NAME)
    path = state.root.parent / 'output' / identity[:16]
    output = str(path) if done and _matches(path, identity, done) else None
    if exams:
        stage = 'examined' if exams[-1]['status'] == 'finished' else 'exam_incomplete'
    elif done:
        stage = 'delivered'
    elif busy:
        stage = 'running'
    elif nominations:
        last = nominations[-1]['record']
        stage = 'delivery_failed' if any(c.get('designation') == last for c in checks) else 'nominated'
    else:
        stage = 'not_nominated'
    limits = data['scenario']['limits']
    spent = data['costs']['development']['total']
    caps = {'seconds': limits['dev_seconds'], **(limits['dev_budget'] or {})}
    used = dict(spent, seconds=data['development']['sessions']['seconds'])
    balance = {k: max(0, v - used.get(k, 0)) if v is not None else None for k, v in caps.items()}
    rows = evidence.history(entries)
    pair = evidence.compare(rows, 'v0', candidate) if candidate else None
    tasks = data['scenario']['practice_tasks']
    if pair:
        pair['total'] = len(tasks)
        pair['unverified'] = sorted(set(tasks) - pair['tasks'].keys())
    action = {'delivered': 'review_delivery', 'examined': 'review_exam', 'exam_incomplete': 'review_exam',
              'running': 'status', 'nominated': 'deliver'}.get(stage, 'go')
    if done and not output:
        action = 'export'
    if not state.ledger.last('evaluation_frozen') and not done:
        action = 'review_history'
    outcome = _outcome(entries, busy, stage, balance)
    if not busy and not done and not exams and action != 'review_history':
        if outcome['budget_exhausted']:
            action = 'review_budget'
        elif outcome['id']:
            action = 'resume'
    counts = data['development']
    imported = state.ledger.last('baseline_imported')
    program = delivery.program_usage(state.ledger, path / 'harness') if output else None
    return {'schema_version': 1, 'experiment': identity, 'stage': stage, 'candidate': candidate,
            **({'program': program} if program else {}),
            'baseline_import': imported['data'] if imported else None,
            'baseline': _baseline(rows, tasks), 'outcome': outcome,
            'development_runs': counts['runs']['count'], 'scorings': counts['scorings']['count'],
            'last_activity': {k: entries[-1][k] for k in ('seq', 'time', 'kind')},
            'remaining_after_settled_usage': balance, 'practice': pair, 'output': output,
            'next_action': action, 'delivery': data['delivery'], 'costs': data['costs'],
            'exams': exams, 'invalid': data['development']['invalid_runs']}


def describe(result):
    outcome, baseline = result['outcome'], result['baseline']
    lines = []
    if outcome['id']:
        lines.append(f"Experiment {outcome['id']} | stop time: {outcome['deadline']} (UTC)")
        if outcome['activity']:
            lines.append(f"Remaining in this window: {outcome['remaining_seconds']}s")
    lines.append(f"Stage: {result['stage']}; candidate: {result['candidate'] or 'none'}")
    if outcome['activity']:
        lines.append(f"Running: {outcome['activity']}")
    if outcome['reason']:
        lines.append(f"Stopped: {outcome['reason']}")
    mean = 'not measured' if baseline['mean'] is None else f"{baseline['mean']:.6g}"
    lines.append(f"Baseline: {mean} ({baseline['covered']}/{baseline['total']} practice tasks)")
    if baseline['tasks']:
        sample = list(baseline['tasks'].items())[:12]
        lines.append('  ' + ', '.join(f"{k}: {v['mean']:.6g}" for k, v in sample) +
                     (' ...' if len(sample) < baseline['covered'] else ''))
    if baseline['missing_scores']:
        lines.append(f"Missing scores counted at the configured failure score: {baseline['missing_scores']}")
    lines.append(f"Development runs: {result['development_runs']}; separate grading calls: {result['scorings']}")
    if not result['delivery']['delivered'] and result['stage'] != 'running':
        lines.append('No accepted delivery. Keep the original version; no improvement established.')
    if not result['exams']:
        lines.append('Exam: not run.')
    used = result['costs']['development']['total']
    remaining = result['remaining_after_settled_usage']
    lines.append(f"Development usage: {used['requests']} requests, {used['total_tokens']} tokens")
    lines.append('Development left after settled usage: ' + ', '.join(
        f'{value:g} {key}' for key, value in remaining.items() if value is not None))
    if imported := result.get('baseline_import'):
        lines.append(f"Reused baseline: {len(imported['runs'])} v0 runs (excluded from current costs)")
    if pair := result['practice']:
        lines.append(f"Practice: {pair['common']}/{pair['total']} shared tasks")
        if pair['delta'] is not None:
            lines.append(f"Mean: {pair['left_mean']:.2f} -> {pair['right_mean']:.2f} ({pair['delta']:+.2f})")
        for tid in pair['regressions']:
            lines.append(f"Regression: {tid} {pair['tasks'][tid]['delta']:+.2f}")
        lines.append('Unverified: ' + (', '.join(pair['unverified']) or 'none'))
    if result['output']:
        lines.append(f"Delivery: {result['output']}/harness")
        if program := result.get('program'):
            if '{harness}' in program.get('args', []):
                lines.append(f"{program['entry']}: use {program['harness']} for the configuration folder; restore it to roll back.")
            elif program.get('mode') == 'paired':
                prompt = Path(program['harness']) / program['editable'][0]
                lines.append(f"{program['entry']}: use {prompt} as the prompt. Restore the original path to roll back.")
            elif program['harness_args']:
                lines.append(f"{program['entry']}: replace {{harness}} in argv positions {program['harness_args']} "
                             f"with {program['harness']}. Roll back by restoring the original arguments.")
            lines.append(f"Integration: {result['output']}/README.md")
    if result['exams']:
        lines.append(f"Exam: {result['exams'][-1]['results']}")
    action = result['next_action']
    selector = f" --experiment {outcome['id']}" if outcome['id'] else ''
    next_step = {'export': 'hb-host export DIR' + selector, 'resume': f"hb-host optimize --resume {outcome['id']}",
                 'status': 'hb-host results' + (f" {outcome['id']}" if outcome['id'] else ''),
                 'review_delivery': 'Review the delivery and its practice coverage before adopting it.',
                 'review_exam': 'Review the exam results with hb-host report.',
                 'review_budget': 'Review the budget and case coverage before authorizing a new experiment.'}
    lines.append('Next: ' + next_step.get(action, action))
    return '\n'.join(lines)
