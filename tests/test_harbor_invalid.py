import json
from pathlib import Path
import shutil
import subprocess
import sys

import pytest

from harness_builder.harbor.files import invalid
from harness_builder.products.claude_code import launch


@pytest.fixture
def evidence():
    rules = json.loads(Path(launch.__file__).with_name('product.json').read_bytes())['settings']
    meta = dict(isolation_passed=True, agent_started=True, elapsed_seconds=4, model='unit',
                settings=dict(reasoning_effort='high', max_output_tokens='100'))
    params = dict(model='unit', output_config={'effort': 'high'}, max_tokens=100)
    usage = dict(requests=2, wait_seconds=2, request_params=[dict(requests=2, params=params)])
    return meta, usage, rules


def test_exact_threshold_valid(evidence):
    assert invalid.issue(*evidence, .5, False) is None


@pytest.mark.parametrize('bad,reason', [('slow','wait'), ('none','no model'), ('second','effort'),
                                       ('string','max_tokens'), ('count','accounting'), ('overflow','model')])
def test_bad_evidence(evidence, bad, reason):
    meta, usage, _ = evidence
    group, = usage['request_params']
    if bad == 'slow':
        meta['timed_out'] = True
        usage['wait_seconds'] += .001
    elif bad == 'none':
        usage['requests'] = 0
    elif bad == 'second':
        group['requests'] -= 1
        usage['request_params'].append(dict(requests=1, params=dict(group['params'], output_config={'effort': 'low'})))
    elif bad == 'string':
        group['params']['max_tokens'] = '100'
    elif bad == 'count':
        group['requests'] -= 1
    else:
        group['params'] = None
    assert reason in invalid.issue(*evidence, .5, False)


@pytest.mark.parametrize('failed', [None, 'isolation_passed', 'agent_started'])
def test_model_free_skips_only_model_rules(evidence, failed):
    meta, _, rules = evidence
    if failed:
        meta[failed] = False
    assert bool(invalid.issue(meta, {}, rules, .5, True)) == bool(failed)


@pytest.mark.parametrize('rc', [0, 10, 3])
def test_taskset_check_exit_status(tmp_path, evidence, rc):
    meta, usage, rules = evidence
    shutil.copyfile(invalid.__file__, tmp_path / 'invalid.py')
    (tmp_path / 'site.json').write_text(json.dumps(dict(gateway_wait_share_max=.5, invalid_script='check.py')))
    (tmp_path / 'product.json').write_text(json.dumps(dict(settings=rules)))
    (tmp_path / 'check.py').write_text(f'print("taskset result"); raise SystemExit({rc})')
    run = tmp_path / 'run'; (run / 'out').mkdir(parents=True)
    (run / 'out/meta.json').write_text(json.dumps(meta))
    (run / 'usage.json').write_text(json.dumps(usage))
    proc = subprocess.run([sys.executable, '-B', str(tmp_path / 'invalid.py')], env={'HB_RUN': str(run)},
                          capture_output=True, timeout=5)
    assert proc.returncode == rc and proc.stdout == b'taskset result\n'


def test_wait_share_only_checked_when_timed_out_and_configured(evidence):
    meta, usage, rules = evidence
    usage['wait_seconds'] = 100
    assert invalid.issue(meta, usage, rules, .5, False) is None
    meta['timed_out'] = False
    assert invalid.issue(meta, usage, rules, .5, False) is None
    meta['timed_out'] = True
    assert 'wait' in invalid.issue(meta, usage, rules, .5, False)
    assert invalid.issue(meta, usage, rules, None, False) is None
    del meta['elapsed_seconds']
    assert invalid.issue(meta, usage, rules, None, False) is None


@pytest.mark.parametrize('bad_share', [-0.1, 1.1, True, '0.5'])
def test_invalid_share_still_rejected_when_not_timed_out(evidence, bad_share):
    meta, usage, rules = evidence
    meta['timed_out'] = False
    with pytest.raises(ValueError, match='gateway_wait_share_max'):
        invalid.issue(meta, usage, rules, bad_share, False)


def test_main_accepts_omitted_gateway_wait_share_max(tmp_path, evidence):
    meta, usage, rules = evidence
    meta['timed_out'] = True
    usage['wait_seconds'] = 99
    shutil.copyfile(invalid.__file__, tmp_path / 'invalid.py')
    (tmp_path / 'site.json').write_text(json.dumps({}))
    (tmp_path / 'product.json').write_text(json.dumps(dict(settings=rules)))
    run = tmp_path / 'run'
    (run / 'out').mkdir(parents=True)
    (run / 'out/meta.json').write_text(json.dumps(meta))
    (run / 'usage.json').write_text(json.dumps(usage))
    proc = subprocess.run([sys.executable, '-B', str(tmp_path / 'invalid.py')],
                          env={'HB_RUN': str(run)}, capture_output=True, timeout=5)
    assert proc.returncode == 0, proc.stderr.decode()


def test_upstream_failure_invalidation_cases(evidence):
    meta, usage, rules = evidence
    assert invalid.issue({**meta}, {**usage, 'successful_responses': 0, 'upstream_errors': 1},
                         rules, .5, False) == 'upstream errors and no successful model response'
    # Non-429 4xx-only runs (upstream_errors == 0 or omitted) stay valid so broken harnesses score 0
    assert invalid.issue({**meta}, {**usage, 'successful_responses': 0, 'upstream_errors': 0},
                         rules, .5, False) is None
    assert invalid.issue({**meta}, {**usage, 'successful_responses': 0}, rules, .5, False) is None
    # At least one successful response with upstream errors stays valid
    assert invalid.issue({**meta}, {**usage, 'successful_responses': 1, 'upstream_errors': 2},
                         rules, .5, False) is None
    # Omitted successful_responses stays backward-compatible
    assert invalid.issue({**meta}, {**usage, 'upstream_errors': 1}, rules, .5, False) is None
    # requests <= 0 takes precedence over successful_responses == 0 + upstream_errors
    assert invalid.issue({**meta}, {**usage, 'requests': 0, 'successful_responses': 0,
                                    'upstream_errors': 1}, rules, .5, False) == 'no model requests recorded'
    # Upstream failure is checked before gateway_wait_share_max on timeout
    timed_out_meta = {**meta, 'timed_out': True}
    slow_usage = {**usage, 'wait_seconds': 99, 'successful_responses': 0, 'upstream_errors': 1}
    assert invalid.issue(timed_out_meta, slow_usage, rules, .5, False) == (
        'upstream errors and no successful model response')
    # no_model=True skips model checks even with failing/malformed usage
    assert invalid.issue({**meta}, {**usage, 'successful_responses': -1, 'upstream_errors': 1},
                         rules, .5, True) is None


@pytest.mark.parametrize('bad_ok', [-1, True, False, 1.0, '0', []])
def test_malformed_successful_responses_rejected(evidence, bad_ok):
    meta, usage, rules = evidence
    assert invalid.issue(meta, {**usage, 'successful_responses': bad_ok},
                         rules, .5, False) == 'incomplete request accounting'


def test_main_exits_10_on_upstream_errors_with_no_success(tmp_path, evidence):
    meta, usage, rules = evidence
    usage = {**usage, 'successful_responses': 0, 'upstream_errors': 2}
    shutil.copyfile(invalid.__file__, tmp_path / 'invalid.py')
    (tmp_path / 'site.json').write_text(json.dumps({}))
    (tmp_path / 'product.json').write_text(json.dumps(dict(settings=rules)))
    run = tmp_path / 'run'
    (run / 'out').mkdir(parents=True)
    (run / 'out/meta.json').write_text(json.dumps(meta))
    (run / 'usage.json').write_text(json.dumps(usage))
    proc = subprocess.run([sys.executable, '-B', str(tmp_path / 'invalid.py')],
                          env={'HB_RUN': str(run)}, capture_output=True, timeout=5)
    assert proc.returncode == 10
    assert proc.stdout.decode().strip() == 'upstream errors and no successful model response'
