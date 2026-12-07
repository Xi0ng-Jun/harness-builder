"""Classify a completed attempt (0 valid, 10 invalid, other: judge error)."""
import json
import math
import os
from pathlib import Path
import subprocess
import sys


HERE = Path(__file__).resolve().parent


def number(value):
    return type(value) in (int, float) and math.isfinite(value) and value >= 0


def issue(meta, usage, rules, share, no_model):
    if meta.get('isolation_passed') is not True:
        return 'task environment did not pass isolation checks'
    if meta.get('agent_started') is not True:
        return 'solver did not start'
    if no_model:
        return None
    requests = usage.get('requests')
    if type(requests) is not int or requests <= 0:
        return 'no model requests recorded'
    ok = usage.get('successful_responses')
    if ok is not None:
        if type(ok) is not int or ok < 0:
            return 'incomplete request accounting'
        if ok == 0 and usage.get('upstream_errors'):
            return 'upstream errors and no successful model response'
    if share is not None:
        if not number(share) or share > 1:
            raise ValueError('invalid gateway_wait_share_max')
        if meta.get('timed_out') is True:
            elapsed, wait = meta.get('elapsed_seconds'), usage.get('wait_seconds')
            if not number(elapsed) or not number(wait):
                return 'missing or malformed gateway timing evidence'
            if wait > elapsed * share:
                return 'model wait exceeded configured share of solver time'
    expected = {'model': meta['model']}
    for key, value in meta['settings'].items():
        rule = rules[key]
        expected[rule['request_path']] = int(value) if rule.get('type') == 'positive_integer' else value
    count = 0
    for group in usage.get('request_params', []):
        n = group.get('requests')
        if type(n) is not int or n <= 0:
            return 'incomplete request accounting'
        count += n
        for path, target in expected.items():
            value = group.get('params')
            for key in path.split('.'):
                value = value.get(key) if isinstance(value, dict) else None
            if type(value) is not type(target) or value != target:
                return f'gateway did not observe the configured {path}'
    if count != requests:
        return 'incomplete request accounting'
    return None


def load(path):
    value = json.loads(path.read_bytes())
    if not isinstance(value, dict):
        raise ValueError('expected a JSON object')
    return value


def main():
    run = Path(os.environ['HB_RUN'])
    site = load(HERE / 'site.json')
    no_model = os.environ.get('HB_NO_MODEL') == '1'
    try:
        meta = load(run / 'out/meta.json')
    except FileNotFoundError:
        meta = {}
    try:
        usage = {} if no_model else load(run / 'usage.json')
    except FileNotFoundError:
        usage = {}
    reason = issue(meta, usage, load(HERE / 'product.json')['settings'], site.get('gateway_wait_share_max'), no_model)
    if reason:
        print(reason)
        return 10
    if 'invalid_script' in site:
        rel = Path(site['invalid_script'])
        script = HERE / rel
        if rel.is_absolute() or script.resolve(strict=True) != script or not script.is_file():
            raise ValueError('invalid_script must be a staged regular file')
        rc = subprocess.run([sys.executable, '-B', str(script)], stdin=subprocess.DEVNULL).returncode
        return rc if rc >= 0 else 1
    return 0


if __name__ == '__main__':
    sys.exit(main())
