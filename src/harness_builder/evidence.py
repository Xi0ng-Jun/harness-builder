"""Comparable practice evidence, independent of the host UI and developer method."""
from __future__ import annotations

from collections import Counter, defaultdict
from difflib import unified_diff
import stat
from statistics import fmean

from . import predictions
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


def _exclusion(row):
    if row.get('area') != 'dev' or row.get('pool') not in ('dev', 'baseline'):
        return 'outside_practice'
    if row.get('status') != 'finished':
        return row['status'] if row.get('status') in ('started', 'aborted') else 'unfinished'
    if row.get('shortened'):
        return 'shortened'
    if not row.get('model_allowed', True):
        return 'different_settings'
    if row.get('invalid', {}).get('verdict') not in ('valid', 'no_condition'):
        return 'invalid'
    if not row.get('condition_id') or not row.get('harness_hash'):
        return 'unverified_identity'
    return None


def eligible(row):
    return _exclusion(row) is None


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


def misses_without_rerun(entries, practice, version):
    """Latest missed observation per task without a later scored run of this snapshot."""
    misses = {}
    for row in predictions.history(entries, practice, with_records=True):
        if row['prediction']['outcome'] == 'missed':
            misses.setdefault(row['task'], row)
    if not misses:
        return []

    version_hash = next((e['data']['hash'] for e in entries if e['kind'] == 'harness_saved'
                         and e['data']['version'] == version), None)
    starts = {}
    for event in entries:
        data = event['data']
        if (event['kind'] not in ('run_started', 'run_finished') or data.get('area') != 'dev'
                or data.get('pool') != 'dev' or data.get('version') != version
                or data.get('harness_hash') != version_hash or data.get('task') not in misses):
            continue
        task = data['task']
        key = (task, data['run'])
        if event['kind'] == 'run_started':
            starts[key] = event['seq']
        # An overlapping run could not have been started in response to this observation.
        elif (starts.get(key, -1) > misses[task]['records'][-1] and data.get('score') is not None
              and eligible(dict(data, status='finished'))):
            del misses[task]
    return [{k: row[k] for k in ('task', 'id', 'version') if k in row} for row in misses.values()]


def review(entries, practice, left, right):
    """Explain practice coverage for two snapshots. Other versions are pointers, never scores."""
    practice = set(practice)
    hashes = {e['data']['version']: e['data']['hash'] for e in entries if e['kind'] == 'harness_saved'}
    rows, excluded, others = [], {}, {}
    conditions = defaultdict(lambda: defaultdict(set))
    for row in history(entries):
        task, version = row['task'], row['version']
        if task not in practice:
            continue
        reason = _exclusion(row)
        if not reason and hashes.get(version) != row['harness_hash']:
            reason = 'version_mismatch'
        if version not in (left, right):
            if not reason:
                others.setdefault(task, {}).setdefault(version, []).append(row['run'])
        elif reason:
            excluded.setdefault(task, {}).setdefault(version, {}).setdefault(reason, []).append(row['run'])
        else:
            conditions[version][task].add(row['condition_id'])
            rows.append(row)

    pair = compare(rows, left, right)
    gaps = {}
    for task in sorted(practice - pair['tasks'].keys()):
        a, b = conditions[left].get(task), conditions[right].get(task)
        if not a or not b:
            gaps[task] = 'missing_both' if not a and not b else 'missing_left' if not a else 'missing_right'
        elif not a.intersection(b):
            gaps[task] = 'condition_mismatch'
        elif hashes[left] == hashes[right]:
            gaps[task] = 'same_snapshot'
        else:
            gaps[task] = 'ambiguous'

    # Strictly opposite observed differences are possible; ties alone do not qualify.
    crossing = [t for t, p in pair['tasks'].items() if p['left']['min'] < p['right']['max']
                and p['right']['min'] < p['left']['max']]
    return {**pair, 'practice_total': len(practice), 'right_tested': sorted(conditions[right]),
            'unverified': list(gaps), 'gaps': gaps, 'excluded': excluded, 'ranges_cross': crossing,
            'misses_without_rerun': misses_without_rerun(entries, practice, right),
            'other_version_runs': {t: others[t] for t in gaps if t not in conditions[right] and t in others}}


def summary(review):
    """Small automatic feedback; use compare for per-task sources and exclusions."""
    result = {k: review[k] for k in ('left', 'right', 'practice_total', 'common', 'delta')}
    excluded = Counter()
    for by_version in review['excluded'].values():
        for reasons in by_version.values():
            excluded.update({k: len(v) for k, v in reasons.items()})
    cells = review['tasks'].values()
    result.update(right_tested=len(review['right_tested']), other_versions_only=len(review['other_version_runs']),
                  gaps=dict(Counter(review['gaps'].values())), excluded_runs=dict(excluded),
                  single_each=sum(p['left']['count'] == p['right']['count'] == 1 for p in cells),
                  missing_scores=sum(p[side]['missing'] for p in cells for side in ('left', 'right')))
    for key in ('regressions', 'ranges_cross', 'misses_without_rerun'):
        if key == 'misses_without_rerun' and not review.get(key):
            continue
        result[key] = review[key][:5]
        if len(review[key]) > 5:
            result[key + '_total'] = len(review[key])
    return result
