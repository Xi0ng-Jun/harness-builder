"""Optional, prospective observations on practice runs and artifact probes."""
from __future__ import annotations

import json
import math
import re


def _number(value):
    try:
        return type(value) in (float, int) and math.isfinite(value)
    except OverflowError:
        return False


def _interval(expect, *, primary=False):
    allowed = {'why', 'min', 'max'}
    if primary:
        allowed.update(('metric', 'revises', 'alternatives'))
    if (not isinstance(expect, dict) or set(expect) - allowed
            or not isinstance(expect.get('why'), str) or not expect['why'].strip()
            or len(expect['why']) > 500):
        raise ValueError('Use why (1..500 characters), min and/or max; metric, revises and alternatives only at top level')
    bounds = {'min', 'max'} & expect.keys()
    if (not bounds or not all(_number(expect[k]) for k in bounds)
            or len(bounds) == 2 and expect['min'] > expect['max']):
        raise ValueError('Provide finite numeric min and/or max, with min <= max')


def validate(expect, ledger, practice):
    _interval(expect, primary=True)
    if 'alternatives' in expect:
        choices = expect['alternatives']
        if not isinstance(choices, list) or not 1 <= len(choices) <= 4:
            raise ValueError('Provide 1 to 4 alternative intervals on the same metric')
        for choice in choices:
            _interval(choice)
    if 'metric' in expect:
        name = expect['metric']
        if (not isinstance(name, str) or len(name) > 128
                or not re.fullmatch(r'[\w-]+(?:\.[\w-]+)*', name)):
            raise ValueError('metric must be a dotted key in the public scoring JSON')
    if 'revises' in expect:
        prior = expect['revises']
        if (not isinstance(prior, str) or not re.fullmatch('[rs][0-9]+', prior)
                or not any(r['id'] == prior and r['status'] == 'finished'
                           for r in history(ledger.entries(), practice))):
            raise ValueError('revises must name a completed practice prediction from hb predictions')


def _measure(scenario, folder, record, expect):
    if 'metric' not in expect:
        # Frozen runs already have the user's score. Never substitute the missing-score penalty.
        return record['score'] if 'run' in record and 'score' in record else scenario.score_value(folder)
    path = folder / scenario.config['score']['file']
    if path.resolve() != path.absolute() or not path.is_file():
        return None
    value = json.loads(path.read_bytes())
    for key in expect['metric'].split('.'):
        if not isinstance(value, dict):
            return None
        value = value.get(key)
    return value


def _unknown(expect, reason):
    result = dict(expect=expect, actual=None, outcome='unknown', reason=reason)
    if 'alternatives' in expect:
        result['matches'] = None
    return result


def observe(scenario, folder, record):
    expect = record['prediction']['expect']
    if 'run' in record and record['invalid']['verdict'] not in ('valid', 'no_condition'):
        return _unknown(expect, 'invalid_run')
    result = record['score_result']
    if result['timed_out'] or result['exit_code'] != 0:
        return _unknown(expect, 'scoring_failed')
    try:
        actual = _measure(scenario, folder, record, expect)
    except (OSError, ValueError, OverflowError, RecursionError):
        actual = None
    if not _number(actual):
        return _unknown(expect, 'no_measurement')
    choices = [expect, *expect.get('alternatives', [])]
    matches = [i for i, c in enumerate(choices) if c.get('min', -math.inf) <= actual <= c.get('max', math.inf)]
    observed = dict(expect=expect, actual=actual, outcome='met' if 0 in matches else 'missed')
    if len(choices) > 1:
        observed['matches'] = matches
    return observed


def history(entries, practice, *, with_records=False):
    """Newest event first. Only starts with a prediction can have a result or be revised."""
    rows = {}
    for event in entries:
        kind, _, status = event['kind'].partition('_')
        data = event['data']
        if (kind not in ('run', 'score') or status not in ('started', 'aborted', 'finished')
                or data.get('area') != 'dev' or data.get('task') not in practice
                or (kind == 'run' and data.get('pool') != 'dev') or 'prediction' not in data):
            continue
        ident = data[kind]
        if status != 'started' and ident not in rows:
            continue
        prediction = data['prediction']
        if status != 'finished':
            prediction = _unknown(prediction['expect'], 'aborted' if status == 'aborted' else 'no_result_yet')
        fields = ('version', 'harness_hash', 'condition_id', 'shortened') if kind == 'run' else ('product_hash',)
        previous = rows.pop(ident, {})
        rows[ident] = dict(id=ident, kind=kind, task=data['task'], status=status, prediction=prediction,
                           **{k: data[k] for k in fields if k in data})
        if with_records:
            rows[ident]['records'] = previous.get('records', []) + [event['seq']]
    return list(reversed(rows.values()))


def recent(entries, practice):
    # Developer-authored text belongs in explicit inspection, not the trusted startup brief.
    return [dict(id=r['id'], task=r['task'], outcome=r['prediction']['outcome'])
            for r in history(entries, practice)[:5]]
