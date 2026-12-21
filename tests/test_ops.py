"""Step 4: the request channel refuses what it must and records everything."""
import json

import pytest

from harness_builder.materials import Materials
from harness_builder import method
from harness_builder.ops import OpsServer
from harness_builder.runs import Runner


@pytest.fixture
def server(open_stub_state, tmp_path):
    state = open_stub_state()
    materials = Materials(state.root / "materials", state.ledger)
    ws = tmp_path / "ws"
    ws.mkdir()
    s = OpsServer(runner=Runner(state, "dev", state.scenario.practice),
                  materials=materials, requests=tmp_path / "ops" / "requests",
                  responses=tmp_path / "ops" / "responses", workspace=ws,
                  view={"records": "/records", "materials": "/materials"}, parallel_runs=1)
    s.requests.mkdir(parents=True)
    s.responses.mkdir(parents=True)
    return s


def request(server, op, args=None, rid="r-1", raw=None):
    (server.requests / f"{rid}.json").write_text(
        raw if raw is not None else json.dumps({"op": op, "args": args or {}}))
    server.poll_once()
    for t in server._threads:
        t.join()
    return json.loads((server.responses / f"{rid}.json").read_text())


@pytest.mark.parametrize("op,args,message", [
    ("run", {"task": "e1"}, "not a practice task"),
    ("enter", {"task": "e2", "command": ["ls"]}, "not a practice task"),
    ("score", {"task": "p1", "product": "../outside"}, "leaves the workspace"),
    ("score", {"task": "p1", "product": "/etc"}, "relative"),
    ("run", {"task": "p1", "version": "v7"}, "no harness version"),
    ("run", {"task": "p1", "version": "v0", "harness": "harness"}, "not both"),
    ("run", {"task": "p1", "version": "v0", "seconds": 61}, "more than the limit"),
    ("run", {"task": "p1", "version": "v0", "seconds": 0}, "positive"),
    ("run", {"task": "p1", "version": "v0", "seconds": "10"}, "positive"),
    ("deliver", {"version": "v0"}, "MANIFEST"),
    ("ask", {"question": "?", "why": "?", "assumption": "x"}, "unknown operation"),
    ("format_disk", {}, "unknown operation"),
])
def test_refusals_are_replied_and_recorded(server, op, args, message):
    if op == "deliver":  # v0 of the stub has a manifest; take it away in a new version
        folder = server.workspace / "bare"
        folder.mkdir()
        (folder / "start").write_text("#!/bin/sh\n")
        args = {"harness": "bare"}
    reply = request(server, op, args)
    assert reply["ok"] is False and message in reply["error"]
    done = server.ledger.last("op_done")["data"]
    assert done["ok"] is False and done["op"] == op


def test_malformed_requests(server):
    reply = request(server, None, raw="not json")
    assert reply["ok"] is False and "not JSON" in reply["error"]
    (server.requests / "bad name!.json").write_text("{}")
    server.poll_once()
    for t in server._threads:
        t.join()
    assert server.ledger.last("op_refused")["data"]["error"] == "bad request id"


def test_research_tools_are_host_gated_and_private(server, make_harness):
    assert not request(server, 'history', {'task':'p1'})['ok']
    assert not request(server, 'restore', {'version':'v0', 'to':'other'})['ok']
    assert not server.ledger.entries('run_started')
    server.tools = frozenset(('history', 'diff', 'compare', 'restore'))
    server.ledger.append('evaluation_frozen', evaluation_id='fixed')
    server.ledger.append('plan_accepted', inputs={'products': {'solver': {'runtime':'test'}}})
    server.ledger.append('run_finished', area='exam/x1', task='e1', run='r0001', version='v0', secret='hidden')
    folder = make_harness('correct')
    (folder / 'blob').write_bytes(b'\0binary-secret')
    version = server.state.repo.save(folder)['version']
    server.runner.run('p1', 'v0')
    server.runner.run('p1', version)
    first = request(server, 'history', {'task':'p1','limit':1})['result']
    assert first['next_offset'] == 1 and first['rows'][0]['path'].startswith('/records/')
    second = request(server, 'history', {'task':'p1','version':version})['result']
    assert len(second['rows']) == 1 and second['rows'][0]['version'] == version
    assert request(server, 'history', {'task':'e1'})['error'] == request(server, 'history', {'task':'unknown'})['error']
    args = {'left':'v0', 'right':version}
    pair = request(server, 'compare', args)['result']
    assert pair['common'] == 1
    assert 'gaps' not in pair
    diff = request(server, 'diff', args)['result']
    text = json.dumps([first, second, pair, diff])
    assert 'blob' in text and 'binary-secret' not in text and 'hidden' not in text
    assert str(server.state.root) not in text and 'exam/x1' not in text
    assert len(server.ledger.entries('run_started')) == 2


def test_v2_review_follows_exact_snapshot_across_operations(server, make_harness):
    import shutil
    server.tools = method.load('research-v2')['tools']
    server.ledger.append('evaluation_frozen', evaluation_id='fixed')
    server.ledger.append('plan_accepted', inputs={'products': {'solver': {'runtime': 'test'}}})
    server.runner.run('p1', 'v0')
    server.runner.run('p2', 'v0')
    server.ledger.append('run_finished', area='exam/x1', pool='exam', task='e1', run='r0001', secret='hidden')
    folder = server.workspace / 'harness'
    shutil.copytree(make_harness('correct'), folder)
    saved = request(server, 'save')['result']
    assert saved['version'] == 'v1' and saved['practice_review']['right_tested'] == 0
    run = request(server, 'run', {'task': 'p1'})['result']
    assert run['practice_review']['common'] == 1 and run['practice_review']['delta'] == 1
    batch = request(server, 'run-many', {'version': 'v1', 'tasks': ['p2']}, rid='batch')['result']
    assert batch['practice_review']['common'] == 2
    fallback = request(server, 'fallback', {'version': 'v1'})['result']
    assert fallback['practice_review'] == batch['practice_review']
    assert 'practice_review' not in server.ledger.last('delivery_fallback')['data']
    (folder / 'MANIFEST.md').write_text('new claims, same solver code')
    result = request(server, 'deliver')['result']
    assert result['version'] == 'v2' and result['common'] == 0
    assert result['practice_review']['other_versions_only'] == 2
    assert result['practice_review']['delta'] is None
    detail = request(server, 'compare', {'left': 'v0', 'right': 'v2'})['result']
    assert detail['other_version_runs']['p1']['v1'] == [run['record']['run']]
    assert detail['gaps'] == {'p1': 'missing_right', 'p2': 'missing_right', 'p3': 'missing_both'}
    assert 'hidden' not in str(detail) and 'exam/x1' not in str(detail)
    assert server.ledger.last('delivery_designated')['data']['version'] == 'v2'
    assert len(server.ledger.entries('run_started')) == 4


def test_restore_cannot_overwrite_or_escape(server, tmp_path):
    server.tools = frozenset(('restore',))
    ws = server.workspace
    (ws / 'link').symlink_to(tmp_path)
    (ws / 'harness').mkdir()
    for target in ['../copy', 'link/copy', 'harness', 'harness/nested', '/tmp/outside']:
        assert not request(server, 'restore', {'version':'v0','to':target})['ok']
    args = {'version':'v0', 'to':'candidates/units'}
    assert request(server, 'restore', args)['ok']
    copy = ws / 'candidates/units'
    assert server.state.repo.save(copy)['version'] == 'v0'
    (copy / 'settings.json').write_text('changed')
    assert server.state.repo.verify('v0') and not request(server, 'restore', args)['ok']
    assert len(server.ledger.entries('version_restored')) == 1


def test_run_from_workspace_folder_makes_a_version(server):
    harness = server.workspace / "harness"
    import shutil
    shutil.copytree(server.state.repo.path("v0"), harness)
    for p in [harness, *harness.iterdir()]:
        p.chmod(0o755)
    (harness / "settings.json").write_text('{"answer": "correct"}')
    reply = request(server, "run", {"task": "p3", "harness": "harness"})
    assert reply["ok"], reply
    assert reply["result"]["record"]["version"] == "v1"
    assert json.loads(reply["result"]["score_output"]["score.json"])["score"] == 1.0
    assert reply["result"]["run_dir"] == "/records/runs/r0001"
    reply = request(server, "deliver", {"version": "v1"}, rid="r-2")
    assert reply["ok"] and server.ledger.last("delivery_designated")["data"]["version"] == "v1"


def test_run_with_a_shorter_time_limit(server):
    reply = request(server, "run", {"task": "p1", "version": "v0", "seconds": 20})
    assert reply["ok"], reply
    assert reply["result"]["record"]["run_seconds"] == 20
    assert server.ledger.last("op_request")["data"]["args"]["seconds"] == 20
    reply = request(server, "run", {"task": "p1", "harness": "nowhere", "seconds": 600},
                    rid="r-2")
    assert reply["ok"] is False and "more than the limit" in reply["error"]
    assert len(server.state.repo.versions()) == 1  # refused before any version was stored


def test_status_shows_fixed_settings_and_delivery_checks(server, designate, make_harness):
    from harness_builder import delivery
    designate(server.state, make_harness("crash"))
    assert delivery.check(server.state, None)["outcome"] == "failed"
    status = request(server, "status")["result"]
    assert status["run_seconds"] == 60
    assert status["solver_settings"] == {"thinking": "high", "max_output_tokens": "4096"}
    (check,) = status["delivery_checks"]
    assert check["outcome"] == "failed" and "exit code 3" in check["problems"][0]
    assert check["run_dir"] == "/records/trial/runs/r0001"
    assert (server.state.root / "dev" / "trial" / "runs" / "r0001" / "record.json").is_file()
