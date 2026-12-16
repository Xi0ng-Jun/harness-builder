"""Comparable practice evidence, independent of the host UI and developer method."""
from __future__ import annotations

from collections import defaultdict
from difflib import unified_diff
import stat
from statistics import fmean

from .evaluation import digest


def diff(old, new, *, limit=64000):
    from .view import _version_files, _version_equal, _version_text
    before, after = _version_files(old), _version_files(new)
    changes = []
    for name in sorted(before.keys() | after.keys()):
        a, b = before.get(name), after.get(name)
        row = {'file': name, 'before': a.st_size if a else None, 'after': b.st_size if b else None}
        if all(not s or stat.S_ISREG(s.st_mode) for s in (a, b)):
            if a and b and a.st_mode & 0o111 == b.st_mode & 0o111 and _version_equal(old / name, new / name):
                continue
            try:
                left = _version_text(old / name) if a else ''
                right = _version_text(new / name) if b else ''
                row['patch'] = '\n'.join(unified_diff(left.splitlines(), right.splitlines(),
                                                       fromfile=name, tofile=name, lineterm=''))
            except ValueError:
                row['binary_or_large'] = True
        size = len(str(row).encode())
        if size > limit:
            return {'changes': changes, 'truncated': True}
        limit -= size
        changes.append(row)
    return {'changes': changes, 'truncated': False}


def conditions(state, seconds):
    frozen = state.ledger.last('evaluation_frozen')
    accepted = state.ledger.last('plan_accepted')
    if not frozen or not accepted:
        return {}
    scene = state.scenario
    inputs = accepted['data']['inputs']
    identity = {'evaluation': frozen['data']['evaluation_id'],
                'solver': inputs.get('products', {}).get('solver', inputs.get('scenario_files')),
                'model': scene.models['solver'], 'settings': scene.solver_settings,
                'seconds': seconds, 'budget': scene.limits['run_budget']}
    return {'condition_id': digest(identity), 'shortened': seconds != scene.limits['run_seconds'],
            'failure_score': scene.exam_settings['failure_score']}


def history(entries):
    latest = {}
    for entry in entries:
        row = entry['data']
        if (entry['kind'] in ('run_started', 'run_aborted', 'run_finished') and
                row.get('area') == 'dev' and row.get('pool') in ('dev', 'baseline')):
            latest[row['area'], row['run']] = dict(row, status=entry['kind'][4:])
    return list(latest.values())


def paired_means(left, right):
    common = sorted(left.keys() & right.keys())
    a = fmean(left[t] for t in common) if common else None
    b = fmean(right[t] for t in common) if common else None
    return {'common': len(common), 'left_mean': a, 'right_mean': b, 'delta': b - a if common else None}


def eligible(row):
    return (row.get('area') == 'dev' and row.get('pool') in ('dev', 'baseline') and
            row.get('condition_id') and row.get('harness_hash') and row.get('status') == 'finished'
            and row.get('model_allowed', True) and not row.get('shortened')
            and row.get('invalid', {}).get('verdict') in ('valid', 'no_condition'))


def _cell(rows):
    scores = [r['score'] if r.get('score') is not None else r['failure_score'] for r in rows]
    return {'count': len(rows), 'mean': fmean(scores), 'min': min(scores), 'max': max(scores),
            'missing': sum(r.get('score') is None for r in rows),
            'sources': [{'area': r['area'], 'run': r['run']} for r in rows]}


def compare(rows, left, right):
    groups = defaultdict(lambda: defaultdict(list))
    tasks = set()
    for row in rows:
        if row.get('version') not in (left, right) or row.get('area') != 'dev':
            continue
        tasks.add(row['task'])
        if eligible(row):
            key = (row['condition_id'], row['version'], row['harness_hash'])
            groups[row['task']][key].append(row)
    pairs, a, b = {}, {}, {}
    for task, by_key in sorted(groups.items()):
        # Never pool unrelated settings or choose a favourable pair from ambiguous history.
        matches = [(x, y) for x in by_key for y in by_key
                   if x[1] == left and y[1] == right and x[0] == y[0] and x[2] != y[2]]
        if len(matches) != 1:
            continue
        x, y = matches[0]
        first, second = _cell(by_key[x]), _cell(by_key[y])
        a[task], b[task] = first['mean'], second['mean']
        pairs[task] = {'left': first, 'right': second, 'delta': b[task] - a[task], 'condition_id': x[0]}
    return {**paired_means(a, b), 'left': left, 'right': right, 'tasks': pairs,
            'unverified': sorted(tasks - set(pairs)),
            'regressions': [t for t in pairs if b[t] < a[t]]}
