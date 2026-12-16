import json
import threading
from concurrent.futures import ThreadPoolExecutor

from harness_builder.gateway import Gateway, Usage
from harness_builder.runs import RunRefused
from test_ops import server, request


def test_batch_preflight_and_completion(server):
    server.tools = frozenset(('run-many', 'status'))
    for tasks in (['p1', 'e1'], ['p1','p1'], []):
        assert not request(server, 'run-many', {'tasks': tasks, 'version': 'v0'})['ok']
    assert not server.ledger.entries('run_started')
    args = {'tasks':['p1','p2'], 'version':'v0'}
    reply = request(server, 'run-many', args, rid='batch-1')
    assert reply['ok'], reply
    children = reply['result']['children']
    assert len(children) == 2 and all(r['status'] == 'finished' for r in children)
    assert {r['task'] for r in children} == {'p1','p2'}
    assert len(server.ledger.entries('run_started')) == 2
    assert all((server.responses / (r['id'] + '.json')).exists() for r in children)
    assert request(server, 'run-many', args, rid='batch-1')['result'] == reply['result']
    assert len(server.ledger.entries('run_started')) == 2
    status = request(server, 'status')['result']
    assert status['slots']['free'] == 1 and status['budget']['in_flight'] == 0
    assert 'per_run' in status and status['estimate']['samples'] == 0


def test_reconcile_never_replays_uncertain_work(server):
    server.tools = frozenset(('run-many', 'status'))
    children = [{'task': f'p{i}', 'id': f'b-{i}'} for i in range(1,4)]
    server.ledger.append('batch_queued', id='b', version='v0', children=children, hash='test')
    server.ledger.append('batch_child', batch='b', **children[0], status='finished', run='r0001')
    server.ledger.append('batch_child', batch='b', **children[1], status='started')
    server.reconcile()
    server.reconcile()
    result = json.loads((server.responses / 'b.json').read_text())['result']
    assert [c['status'] for c in result['children']] == ['finished','needs_review','not_started']
    assert not server.ledger.entries('run_started')
    assert len(server.ledger.entries('batch_done')) == 1
    receipt = server.responses / 'b-1.json'
    receipt.unlink()
    server.reconcile()
    assert json.loads(receipt.read_text())['result']['run'] == 'r0001'


def test_child_receipt_before_next_run_and_stop(server, monkeypatch):
    server.tools = frozenset(('run-many',))
    seen = []
    def run(task, version):
        if task == 'p2':
            child = server.ledger.last('batch_queued')['data']['children'][0]
            seen.append((server.responses / (child['id'] + '.json')).exists())
            server._stop.set()
        return {'run': task, 'invalid': {'verdict': 'valid'}}
    monkeypatch.setattr(server.runner, 'run', run)
    result = request(server, 'run-many', {'tasks':['p1','p2','p3'], 'version':'v0'})
    assert seen == [True]
    assert [c['status'] for c in result['result']['children']] == ['finished','finished','not_started']


def test_run_many_respects_pool_exhaustion(server, monkeypatch):
    server.tools = frozenset(('run-many',))
    gw = Gateway(upstream_url='http://localhost', upstream_key='unused')
    server.runner.gateway = gw
    monkeypatch.setattr(gw, 'pool_exceeded', lambda _: ['requests'])
    result = request(server, 'run-many', {'tasks':['p1','p2'], 'version':'v0'})
    assert all(c['status'] == 'refused' and 'score' not in c for c in result['result']['children'])
    assert not server.ledger.entries('run_started')


def test_two_slots_compete_with_developer_for_last_request(server, monkeypatch):
    server.tools = frozenset(('run-many',))
    server.slots = threading.Semaphore(2)
    server.parallel_runs = 2
    gw = Gateway(upstream_url='http://localhost', upstream_key='unused')
    server.runner.gateway = gw
    gw.set_pool_caps('dev', {'requests':1})
    start = threading.Barrier(3, timeout=5)
    def attempt(name):
        key = gw.issue(name, 'dev', 'model')
        start.wait()
        credential, refusal = gw._admit(key, {'model':'model'}, 'POST')
        if refusal:
            gw._account(credential, Usage(), 'budget', {})
            return False
        gw._account(credential, Usage(requests=1), None, {})
        return True
    def run(task, version):
        if not attempt(task):
            raise RunRefused('budget')
        return {'run':task, 'invalid':{'verdict':'valid'}}
    monkeypatch.setattr(server.runner, 'run', run)
    with ThreadPoolExecutor(max_workers=1) as pool:
        developer = pool.submit(attempt, 'developer')
        children = request(server, 'run-many', {'version':'v0', 'tasks':['p1','p2']})['result']['children']
    assert developer.result() + sum(c['status'] == 'finished' for c in children) == 1
    assert not any('score' in c for c in children if c['status'] == 'refused')
    assert gw.pool_usage('dev')['requests'] == 1 and not gw.pool_inflight('dev')
