"""Run approved stage functions for the native workflow controller."""
import json
import os
import subprocess

from . import go, results
from .ledger import LedgerError


def execute(binary, state, gateway, target, sandbox, materials, progress, steps, finish):
    if 'HB_INTAKE_DEADLINE' in os.environ:
        raise LedgerError('Workflow unavailable during intake')
    ledger, scenario = state.ledger, state.scenario
    limits = scenario.limits
    config = dict(ledger=str(ledger.root.absolute()), target=target,
                  bounded=limits['dev_seconds'] is not None or bool(limits['dev_budget']),
                  research=scenario.developer.get('method') == 'research-v2',
                  reruns=scenario.exam_settings['invalid_reruns'])
    sessions, checks = [], []
    box = None

    def step(name, skipped, result):
        steps.append(dict(step=name, skipped=skipped, result=result))

    def note(text):
        go._note(progress, 'hb-host go: ' + text)

    def perform(action):
        nonlocal box
        op = action['op']
        if op == 'check':
            note('running access check...')
            probe = go.make_sandbox(scenario, sandbox) if scenario.developer.get('backend') else None
            row = go.check.run(state, gateway, sandbox=probe, fail_fast=False)
            step('check', False, row)
            return dict(ok=row['ok'], check=row['check'])
        if op == 'skip_check':
            last = ledger.last('check_finished')
            step('check', True, last['data'] if last else None)
        elif op == 'skip_baseline':
            step('baseline', True, None)
        elif op == 'reuse':
            count = action.get('reused', 0)
            note(f'reusing {count} approved baseline runs')
            step('baseline', True, dict(reused=count))
        elif op == 'baseline':
            note('running baseline...')
            row = go.baseline.run(state, gateway)
            step('baseline', False, row)
            if row['without_valid_run']:
                missing = ', '.join(f"{m['task']}#{m['repeat']}" for m in row['without_valid_run'])
                note('warning: baseline left without valid run: ' + missing)
        elif op == 'materials':
            go.add_materials(state, materials, note='frozen plan')
        elif op == 'develop':
            if box is None:
                box = go.make_sandbox(scenario, sandbox)
            session = go.DevSession(state, gateway, box)
            why = session.exhausted()
            if why is not None:
                return dict(exhausted=why)
            note('starting development session...')
            row = session.run()
            sessions.append(row)
            return dict(session=row['session'], timed_out=row['agent_result']['timed_out'],
                        requests=(row.get('usage') or {}).get('requests', 0),
                        rolled_back=bool(row.get('rolled_back')))
        elif op == 'fallback':
            return dict(ok=go._use_fallback(ledger, progress))
        elif op == 'rollback':
            go._note(progress, 'Developer revision failed; returning to r0.')
        elif op == 'delivery':
            note(f"checking delivery {action['version']}...")
            row = go.delivery.check(state, gateway)
            checks.append(row)
            if row['outcome'] == 'failed':
                note(f"delivery {row['version']} failed check; returning to development")
            return dict(outcome=row['outcome'])
        elif op in ('summarize', 'skip_development'):
            named = ledger.last('delivery_designated')
            step('develop', not sessions, None if op == 'skip_development' else
                 dict(sessions=sessions, designated=named['data'] if named else None))
            if target in ('deliver', 'exam'):
                step('deliver', not checks, checks[-1] if checks else go.delivery.accepted(state))
        elif op == 'publish':
            results.publish(state, state.root.parent / 'output')
        elif op == 'skip_exam':
            step('exam', True, go.exam.sittings(ledger)[-1]['end']['data'])
        elif op == 'exam' and target == 'exam':
            note('running final exam...')
            step('exam', False, go.exam.run(state, gateway))
        else:
            raise LedgerError('Unexpected workflow operation')
        return {}

    with subprocess.Popen([binary, '_workflow'], env={}, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                          start_new_session=True) as process:
        reply = config
        while True:
            process.stdin.write(json.dumps(reply, allow_nan=False).encode() + b'\n')
            process.stdin.flush()
            line = process.stdout.readline()
            if not line:
                raise LedgerError('Native workflow stopped before completion; inspect history before resuming')
            action = json.loads(line)
            if action['op'] == 'finish':
                if process.wait() != 0:
                    raise LedgerError('Native workflow failed')
                return finish(not action.get('stopped'), action.get('stopped'), action.get('reason'))
            reply = perform(action)
