"""User-facing experiment summary and idempotent publication of accepted deliveries."""
from __future__ import annotations

import json
from pathlib import Path

from . import delivery, evidence, report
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
    imported = state.ledger.last('baseline_imported')
    program = delivery.program_usage(state.ledger, path / 'harness') if output else None
    return {'schema_version': 1, 'experiment': identity, 'stage': stage, 'candidate': candidate,
            **({'program': program} if program else {}),
            'baseline_import': imported['data'] if imported else None,
            'last_activity': {k: entries[-1][k] for k in ('seq', 'time', 'kind')},
            'remaining_after_settled_usage': balance, 'practice': pair, 'output': output,
            'next_action': action, 'delivery': data['delivery'], 'costs': data['costs'],
            'exams': exams, 'invalid': data['development']['invalid_runs']}


def describe(result):
    lines = [f"Stage: {result['stage']}; candidate: {result['candidate'] or 'none'}",
             f"Development usage: {result['costs']['development']['total']}",
             f"Remaining after settled usage: {result['remaining_after_settled_usage']}"]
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
    lines.append('Next: ' + ('hb-host export DIR' if result['next_action'] == 'export' else result['next_action']))
    return '\n'.join(lines)
