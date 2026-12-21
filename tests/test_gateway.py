"""Step 3: the model exit meters per credential, holds each key to its model, enforces caps."""
import http.client
import json
import socket
import threading
import time
import urllib.parse

import pytest
from stub_model import ANTHROPIC_COUNTED, OPENAI_COUNTED, RESPONSES_COUNTED

from harness_builder import scenario as sc
from harness_builder.gateway import TOKEN_COUNTERS, Gateway, GatewayError, Usage, _UsageReader, expand_env
from harness_builder.runs import Runner, RunRefused

TOKENS = ("input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens")


def call(gw, key, model="stub-solver", path="/v1/messages", stream=False, method="POST",
         auth="x-api-key", raw_body=None, extra_headers=None):
    u = urllib.parse.urlsplit(gw.url)
    conn = http.client.HTTPConnection(u.hostname, u.port, timeout=10)
    headers = {"content-type": "application/json", **(extra_headers or {})}
    if auth == "x-api-key":
        headers["x-api-key"] = key
    else:
        headers["authorization"] = "Bearer " + key
    body = None
    if method == "POST":
        body = raw_body if raw_body is not None else json.dumps(
            {"model": model, "stream": stream, "messages": [{"role": "user", "content": "x"}]})
    conn.request(method, path, body=body, headers=headers)
    r = conn.getresponse()
    data = r.read()
    conn.close()
    return r.status, data


def usage_of(gw, key):
    return gw.close(key)


def test_reset_only_ignored_while_waiting_for_new_request(monkeypatch):
    from http.server import BaseHTTPRequestHandler
    from harness_builder.gateway import _Handler

    handler = object.__new__(_Handler)
    def reset(self):
        raise ConnectionResetError
    monkeypatch.setattr(BaseHTTPRequestHandler, 'handle_one_request', reset)
    handler.raw_requestline = b'previous request'
    handler.handle_one_request()
    assert handler.close_connection

    def mid_request(self):
        self.raw_requestline = b'POST / HTTP/1.1'
        raise ConnectionResetError
    monkeypatch.setattr(BaseHTTPRequestHandler, 'handle_one_request', mid_request)
    with pytest.raises(ConnectionResetError):
        handler.handle_one_request()


# --- forwarding and metering ---------------------------------------------------------------

def test_deadline_refuses_forwarding_while_workers_stop(make_gateway, monkeypatch):
    gw = make_gateway()
    key = gw.issue('worker', 'dev', 'stub-solver')
    monkeypatch.setattr('harness_builder.window.remaining_seconds', lambda: 0)
    status, data = call(gw, key)
    assert status == 403 and b'project time expired' in data
    assert gw.close(key)['requests'] == 0


def test_forwards_with_the_upstream_key_only(make_gateway, stub_model):
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    status, data = call(gw, key)
    assert status == 200 and json.loads(data)["content"][0]["text"] == "ok"
    got = stub_model.received[-1]
    assert got["headers"]["x-api-key"] == stub_model.key
    assert "authorization" not in got["headers"]
    assert got["body"]["model"] == "stub-solver"
    assert key not in json.dumps(got)


@pytest.mark.parametrize("path,stream,counted", [
    ("/v1/messages", False, ANTHROPIC_COUNTED),
    ("/v1/messages", True, ANTHROPIC_COUNTED),
    ("/v1/chat/completions", False, OPENAI_COUNTED),
    ("/v1/chat/completions", True, OPENAI_COUNTED),
    ("/v1/responses", False, RESPONSES_COUNTED),
    ("/v1/responses", True, RESPONSES_COUNTED),
], ids=["anthropic", "anthropic-sse", "openai", "openai-sse", "responses", "responses-sse"])
def test_usage_is_counted_per_credential(make_gateway, path, stream, counted):
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    other = gw.issue("run-2", "dev", "stub-solver")
    for _ in range(2):
        status, data = call(gw, key, path=path, stream=stream)
        assert status == 200
        if stream:
            assert b"data:" in data
    u = usage_of(gw, key)
    assert u["requests"] == 2 and u["upstream_errors"] == 0 and u["successful_responses"] == 2
    for k in TOKENS:
        assert u[k] == 2 * counted[k], k
    assert u["total_tokens"] == 2 * sum(counted.values())
    assert u["response_models"] == ["stub-solver"]
    assert u["owner"] == "run-1" and u["model"] == "stub-solver"
    other_u = usage_of(gw, other)
    assert other_u["requests"] == 0 and other_u["successful_responses"] == 0
    pool_u = gw.pool_usage("dev")
    assert pool_u["requests"] == 2 and pool_u["successful_responses"] == 2


def test_bearer_auth_is_accepted(make_gateway):
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    assert call(gw, key, auth="bearer")[0] == 200


def test_get_requests_pass_without_model(make_gateway):
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    assert call(gw, key, method="GET", path="/v1/models")[0] == 200
    assert usage_of(gw, key)["requests"] == 1


def test_response_model_is_recorded(make_gateway, stub_model):
    stub_model.reply_model = "something-else"
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    call(gw, key)
    assert usage_of(gw, key)["response_models"] == ["something-else"]


# --- what a request asks for ---------------------------------------------------------------

def test_request_parameters_are_recorded_and_not_changed(make_gateway, stub_model, tmp_path):
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")

    def post(headers=None, **fields):
        body = {"model": "stub-solver", "system": "be brief", "tools": [{"name": "t"}],
                "messages": [{"role": "user", "content": "x"}], **fields}
        return call(gw, key, raw_body=json.dumps(body), extra_headers=headers)[0]

    thinking = {"type": "enabled", "budget_tokens": 1000}
    for _ in range(2):
        assert post(max_tokens=64000, thinking=thinking) == 200
    assert post(max_tokens=16, headers={"anthropic-beta": "some-beta"}) == 200
    assert post(max_tokens=16, stop_sequences=["x" * 1000]) == 200
    assert call(gw, key, model="bigger-model")[0] == 403  # refused: logged, not counted
    assert stub_model.received[0]["body"]["thinking"] == thinking  # passed on as it came
    assert stub_model.received[0]["body"]["system"] == "be brief"

    groups = usage_of(gw, key)["request_params"]
    assert groups[0] == {"requests": 2, "params": {
        "max_tokens": 64000, "model": "stub-solver", "thinking": thinking}}
    long_value = len(json.dumps(["x" * 1000]))
    assert sorted(json.dumps(g, sort_keys=True) for g in groups[1:]) == sorted(
        json.dumps(g, sort_keys=True) for g in (
            {"requests": 1, "params": {"max_tokens": 16, "model": "stub-solver",
                                       "anthropic-beta (header)": "some-beta"}},
            {"requests": 1, "params": {"max_tokens": 16, "model": "stub-solver",
                                       "stop_sequences": {"omitted_chars": long_value}}}))
    lines = [json.loads(l) for l in (tmp_path / "requests.jsonl").read_text().splitlines()]
    assert [l["params"].get("max_tokens") for l in lines] == [64000, 64000, 16, 16, None]
    assert lines[-1]["params"]["model"] == "bigger-model" and "refused" in lines[-1]
    assert all("request_params" not in l and "messages" not in l["params"] for l in lines)
    assert gw.pool_usage("dev")["request_params"] == groups


def test_many_different_parameter_groups_are_counted_together(make_gateway):
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    for n in range(40):
        body = {"model": "stub-solver", "max_tokens": n + 1, "messages": []}
        assert call(gw, key, raw_body=json.dumps(body))[0] == 200
    groups = usage_of(gw, key)["request_params"]
    assert len(groups) == 33 and sum(g["requests"] for g in groups) == 40
    assert groups[0] == {"params": None, "requests": 8}


# --- refusals ------------------------------------------------------------------------------

@pytest.mark.parametrize("kw", [{"model": "bigger-model"}, {"raw_body": "{}"},
                                {"raw_body": "not json"}],
                         ids=["other model", "no model", "not json"])
def test_other_models_are_refused_and_not_forwarded(make_gateway, stub_model, kw):
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    status, data = call(gw, key, **kw)
    assert status == 403 and b"not allowed" in data
    assert stub_model.received == []
    u = usage_of(gw, key)
    assert u["requests"] == 0 and u["successful_responses"] == 0 and u["refused"] == {"model": 1}


def test_unknown_and_revoked_keys_are_refused(make_gateway, stub_model):
    gw = make_gateway()
    assert call(gw, "hb-made-up")[0] == 401
    key = gw.issue("run-1", "dev", "stub-solver")
    assert call(gw, key)[0] == 200
    gw.close(key)
    assert call(gw, key)[0] == 401
    assert len(stub_model.received) == 1


def test_credential_cap(make_gateway, stub_model):
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver", caps={"requests": 2})
    assert [call(gw, key)[0] for _ in range(3)] == [200, 200, 403]
    assert len(stub_model.received) == 2
    u = usage_of(gw, key)
    assert u["requests"] == 2 and u["refused"] == {"budget": 1}


def test_pool_cap_stops_every_key_in_the_pool(make_gateway):
    gw = make_gateway()
    per_call = sum(ANTHROPIC_COUNTED.values())
    gw.set_pool_caps("dev", {"total_tokens": per_call + 1})
    a = gw.issue("dev-agent", "dev", "stub-developer")
    b = gw.issue("run-1", "dev", "stub-solver")
    c = gw.issue("exam-1", "exam", "stub-solver")
    assert call(gw, a, model="stub-developer")[0] == 200
    assert gw.pool_exceeded("dev") == []
    assert call(gw, b)[0] == 200
    assert gw.pool_exceeded("dev")
    assert call(gw, a, model="stub-developer")[0] == 403
    assert call(gw, b)[0] == 403
    assert call(gw, c)[0] == 200
    assert gw.pool_exceeded("exam") == []
    assert gw.pool_usage("dev")["total_tokens"] == 2 * per_call


def test_pool_usage_survives_a_restart(make_gateway, tmp_path):
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    for _ in range(3):
        call(gw, key)
    before = gw.pool_usage("dev")
    gw.stop()
    again = make_gateway()
    assert again.pool_usage("dev") == {**before, "wait_seconds": 0.0, "seconds": 0.0,
                                       "response_models": []}
    again.set_pool_caps("dev", {"requests": 3})
    assert again.pool_exceeded("dev")
    lines = [json.loads(l) for l in (tmp_path / "requests.jsonl").read_text().splitlines()]
    assert len(lines) == 3 and all(l["owner"] == "run-1" and l["status"] == 200 for l in lines)


def _call_in_background(gw, key, stub_model):
    result = []
    t = threading.Thread(target=lambda: result.append(call(gw, key)[0]))
    t.start()
    deadline = time.monotonic() + 5
    while not stub_model.received and time.monotonic() < deadline:
        time.sleep(0.01)
    return t, result


def test_closing_a_key_waits_for_its_request_in_flight(make_gateway, stub_model):
    stub_model.delay = 1
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    t, result = _call_in_background(gw, key, stub_model)
    u = gw.close(key)
    t.join()
    assert result == [200]
    assert u["requests"] == 1 and u["in_flight_at_close"] == 0
    assert u["input_tokens"] == ANTHROPIC_COUNTED["input_tokens"]


def test_closing_a_key_reports_requests_still_in_flight(make_gateway, stub_model):
    stub_model.delay = 2
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    t, _ = _call_in_background(gw, key, stub_model)
    u = gw.close(key, wait=0.1)
    assert u["in_flight_at_close"] == 1 and u["requests"] == 0
    t.join()
    assert gw.wait_idle(timeout=5)
    assert gw.pool_usage("dev")["requests"] == 1  # counted in the pool once it finished


# --- upstream trouble ----------------------------------------------------------------------

def test_upstream_error_is_relayed_and_counted(make_gateway, stub_model):
    stub_model.fail_status = 500
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    assert call(gw, key)[0] == 500
    u = usage_of(gw, key)
    assert u["upstream_errors"] == 1 and u["successful_responses"] == 0


def test_unreachable_upstream_gives_502(tmp_path):
    # the port stays bound (not listening) for the whole test, so nothing else can take it
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        port = s.getsockname()[1]
        gw = Gateway(upstream_url=f"http://127.0.0.1:{port}", upstream_key="k").start()
        try:
            key = gw.issue("run-1", "dev", "stub-solver")
            assert call(gw, key)[0] == 502
            u = usage_of(gw, key)
            assert u["upstream_errors"] == 1 and u["successful_responses"] == 0
        finally:
            gw.stop()


@pytest.mark.parametrize("status,exp_err", [(400, 0), (429, 1), (500, 1)])
def test_non_2xx_statuses_do_not_count_successful_responses(make_gateway, stub_model, status, exp_err):
    stub_model.fail_status = status
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    assert call(gw, key)[0] == status
    u = usage_of(gw, key)
    assert u["requests"] == 1 and u["successful_responses"] == 0 and u["upstream_errors"] == exp_err


def test_sse_client_disconnect_still_counts_successful_response(make_gateway):
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    u = urllib.parse.urlsplit(gw.url)
    conn = http.client.HTTPConnection(u.hostname, u.port, timeout=10)
    body = json.dumps({"model": "stub-solver", "stream": True,
                       "messages": [{"role": "user", "content": "x"}]})
    conn.request("POST", "/v1/messages", body=body,
                 headers={"content-type": "application/json", "x-api-key": key})
    resp = conn.getresponse()
    assert resp.status == 200
    resp.read1(16)
    conn.close()  # client disconnects early; gateway drains upstream to EOF
    used = usage_of(gw, key)
    assert used["requests"] == 1 and used["successful_responses"] == 1 and used["upstream_errors"] == 0


def _start_raw_server(raw_reply: bytes):
    srv = socket.socket()
    srv.bind(("127.0.0.1", 0))
    srv.listen(4)
    port = srv.getsockname()[1]

    def serve():
        while True:
            try:
                conn, _ = srv.accept()
            except OSError:
                break
            with conn:
                conn.settimeout(2)
                try:
                    buf = b""
                    while b"\r\n\r\n" not in buf:
                        chunk = conn.recv(4096)
                        if not chunk:
                            break
                        buf += chunk
                    conn.sendall(raw_reply)
                except OSError:
                    pass

    t = threading.Thread(target=serve, daemon=True)
    t.start()
    return srv, port, t


@pytest.mark.parametrize("status,stream", [
    (200, False),
    (200, True),
    (429, False),
    (429, True),
    (500, False),
    (500, True),
])
def test_truncated_upstream_body_single_counts_error_and_zero_success(status, stream):
    if stream:
        raw = (f"HTTP/1.1 {status} Err\r\nContent-Type: text/event-stream\r\n"
               "Transfer-Encoding: chunked\r\n\r\n5\r\ndata:\r\n").encode()
    else:
        raw = (f"HTTP/1.1 {status} Err\r\nContent-Type: application/json\r\n"
               "Content-Length: 100\r\n\r\n{{\"partial\":").encode()
    srv, port, t = _start_raw_server(raw)
    try:
        gw = Gateway(upstream_url=f"http://127.0.0.1:{port}", upstream_key="k").start()
        try:
            key = gw.issue("run-1", "dev", "stub-solver")
            u = urllib.parse.urlsplit(gw.url)
            conn = http.client.HTTPConnection(u.hostname, u.port, timeout=10)
            body = json.dumps({"model": "stub-solver", "stream": stream,
                               "messages": [{"role": "user", "content": "x"}]})
            conn.request("POST", "/v1/messages", body=body,
                         headers={"content-type": "application/json", "x-api-key": key})
            resp = conn.getresponse()
            try:
                resp.read()
            except http.client.HTTPException:
                pass
            conn.close()
            used = usage_of(gw, key)
            assert used["requests"] == 1
            assert used["successful_responses"] == 0
            assert used["upstream_errors"] == 1
        finally:
            gw.stop()
    finally:
        srv.close()
        t.join(timeout=2)


def test_usage_add_to_dict_and_load_log_legacy_compatibility(tmp_path):
    a = Usage(requests=2, upstream_errors=1, successful_responses=1, input_tokens=10)
    b = Usage(requests=1, upstream_errors=0, successful_responses=1, input_tokens=5)
    a.add(b)
    d = a.to_dict()
    assert d["requests"] == 3 and d["upstream_errors"] == 1 and d["successful_responses"] == 2
    assert d["input_tokens"] == 15

    log_path = tmp_path / "requests.jsonl"
    log_path.write_text(
        json.dumps({"pool": "dev", "requests": 2, "upstream_errors": 1, "input_tokens": 20}) + "\n"
        + json.dumps({"pool": "dev", "requests": 3, "upstream_errors": 0,
                      "successful_responses": 2, "input_tokens": 30}) + "\n"
    )
    gw = Gateway(upstream_url="http://127.0.0.1:1", upstream_key="k", log_path=log_path)
    pool = gw.pool_usage("dev")
    assert pool["requests"] == 5 and pool["upstream_errors"] == 1 and pool["successful_responses"] == 2
    assert pool["input_tokens"] == 50


# --- configuration -------------------------------------------------------------------------

def test_gateway_from_scenario(stub_dir, stub_model):
    s = sc.load(stub_dir)
    with pytest.raises(GatewayError, match="STUB_UPSTREAM_KEY"):
        Gateway.from_scenario(s, env={})
    env = {"STUB_UPSTREAM_KEY": stub_model.key, "STUB_UPSTREAM_URL": stub_model.url}
    gw = Gateway.from_scenario(s, env=env).start()
    try:
        key = gw.issue("run-1", "dev", "stub-solver")
        assert call(gw, key)[0] == 200
    finally:
        gw.stop()


def test_expand_env():
    assert expand_env("${A}/x", {"A": "a"}) == "a/x"
    assert expand_env("${B:-http://h:1}", {}) == "http://h:1"
    with pytest.raises(GatewayError):
        expand_env("${C}", {})


def test_upstream_key_is_hidden_from_scenario_commands(stub_dir, tmp_path, monkeypatch):
    monkeypatch.setenv("STUB_UPSTREAM_KEY", "s3cret")
    s = sc.load(stub_dir)
    r = s.enter("p1", ["sh", "-c", 'echo "${STUB_UPSTREAM_KEY:-unset}"'], tmp_path / "w",
                tmp_path / "logs")
    assert r.stdout.read_text().strip() == "unset"


# --- runs through the gateway --------------------------------------------------------------

@pytest.fixture
def state(open_stub_state):
    return open_stub_state()


def agent_log(runner, record):
    return (runner.run_dir(record["run"]) / "out" / "agent.log").read_text()


def test_each_run_gets_its_own_metered_key(state, make_gateway, make_harness):
    gw = make_gateway()
    v = state.repo.save(make_harness("correct", model_calls=2))["version"]
    runner = Runner(state, "dev", state.scenario.practice, gateway=gw)
    r1, r2 = runner.run("p1", v), runner.run("p2", v)
    for r in (r1, r2):
        u = r["usage"]
        assert u["requests"] == 2 and u["model"] == "stub-solver"
        assert u["input_tokens"] == 2 * ANTHROPIC_COUNTED["input_tokens"]
        assert u["caps"] == {"requests": 5}
        assert json.loads((runner.run_dir(r["run"]) / "usage.json").read_text()) == u
        assert agent_log(runner, r).count("-> 200") == 2
        assert r["invalid"]["verdict"] == "valid"
    assert r1["usage"]["owner"] != r2["usage"]["owner"]
    assert state.ledger.last("run_finished")["data"]["usage"] == r2["usage"]
    assert gw.pool_usage("dev")["requests"] == 4
    assert all(not c.open for c in gw._creds.values())


def test_solver_asking_for_another_model_is_refused(state, make_gateway, make_harness):
    gw = make_gateway()
    v = state.repo.save(make_harness("correct", model_calls=2, model="bigger-model"))["version"]
    r = Runner(state, "dev", state.scenario.practice, gateway=gw).run("p1", v)
    assert r["usage"]["requests"] == 0 and r["usage"]["refused"] == {"model": 2}


def test_run_budget_caps_one_run(state, make_gateway, make_harness):
    gw = make_gateway()
    v = state.repo.save(make_harness("correct", model_calls=7))["version"]
    r = Runner(state, "dev", state.scenario.practice, gateway=gw).run("p1", v)
    assert r["usage"]["requests"] == 5 and r["usage"]["refused"] == {"budget": 2}


def test_dev_budget_refuses_calls_then_runs(state, make_gateway, make_harness):
    gw = make_gateway()
    gw.set_pool_caps("dev", {"requests": 3})
    v = state.repo.save(make_harness("correct", model_calls=2))["version"]
    runner = Runner(state, "dev", state.scenario.practice, gateway=gw)
    assert runner.run("p1", v)["usage"]["requests"] == 2
    second = runner.run("p2", v)["usage"]
    assert second["requests"] == 1 and second["refused"] == {"budget": 1}
    with pytest.raises(RunRefused, match="budget"):
        runner.run("p3", v)
    refused = state.ledger.last("run_refused")["data"]
    assert refused["task"] == "p3" and "requests 3 >= 3" in refused["reason"]
    assert len(state.ledger.entries("run_started")) == 2


@pytest.mark.parametrize("upstream_url,req_path,expected", [
    ("http://h:1/v1", "/v1/messages", "/v1/messages"),
    ("http://h:1/v1/", "/v1/messages?stream=true", "/v1/messages?stream=true"),
    ("http://h:1/api/v1", "/v1/messages", "/api/v1/messages"),
    ("http://h:1/api/v1", "/api/v1/chat/completions", "/api/v1/chat/completions"),
    ("http://h:1", "/v1/messages", "/v1/messages"),
    ("http://h:1/", "/v1/messages", "/v1/messages"),
    ("http://h:1/v1", "/v1beta/messages", "/v1/v1beta/messages"),
    ("http://h:1/v1", "/v1", "/v1"),
    ("http://h:1/api/v1", "v1/models?limit=5", "/api/v1/models?limit=5"),
    ("http://h:1/v1", "/v1/responses", "/v1/responses"),
    ("http://h:1/api/v1", "/v1/responses", "/api/v1/responses"),
])
def test_target_deduplicates_overlapping_path_segments(upstream_url, req_path, expected):
    gw = Gateway(upstream_url=upstream_url, upstream_key="k")
    assert gw._target(req_path) == expected


def test_forwarding_with_v1_base_url_does_not_duplicate_v1(stub_model):
    gw = Gateway(upstream_url=stub_model.url + "/v1", upstream_key=stub_model.key).start()
    try:
        key = gw.issue("run-1", "dev", "stub-solver")
        status, _ = call(gw, key, path="/v1/messages")
        assert status == 200
        assert stub_model.received[-1]["path"] == "/v1/messages"
    finally:
        gw.stop()


def test_upstream_settings_fallback_and_secret_envs():
    from harness_builder.gateway import secret_envs, upstream_settings

    base = {
        "upstream_url": "https://sol.example/v1",
        "upstream_key_env": "SOL_KEY",
        "upstream_auth_header": "authorization",
        "upstream_auth_prefix": "Bearer ",
    }
    assert upstream_settings(base, "solver") == {
        "url": "https://sol.example/v1",
        "key_env": "SOL_KEY",
        "auth_header": "authorization",
        "auth_prefix": "Bearer ",
    }
    # Without developer overrides, developer inherits solver settings.
    assert upstream_settings(base, "developer") == upstream_settings(base, "solver")
    assert secret_envs(base) == ("SOL_KEY",)

    # URL and key_env fall back independently; auth header/prefix fall back as a pair.
    only_header = {**base, "developer_upstream_auth_header": "x-api-key"}
    assert upstream_settings(only_header, "developer") == {
        "url": "https://sol.example/v1",
        "key_env": "SOL_KEY",
        "auth_header": "x-api-key",
        "auth_prefix": "",
    }
    only_prefix = {**base, "developer_upstream_auth_prefix": "Token "}
    assert upstream_settings(only_prefix, "developer") == {
        "url": "https://sol.example/v1",
        "key_env": "SOL_KEY",
        "auth_header": "x-api-key",
        "auth_prefix": "Token ",
    }
    both = {
        **base,
        "developer_upstream_url": "https://dev.example/v1",
        "developer_upstream_key_env": "DEV_KEY",
    }
    assert upstream_settings(both, "developer") == {
        "url": "https://dev.example/v1",
        "key_env": "DEV_KEY",
        "auth_header": "authorization",
        "auth_prefix": "Bearer ",
    }
    assert secret_envs(both) == ("SOL_KEY", "DEV_KEY")


def test_dual_upstream_routing_by_role_even_with_same_model(tmp_path):
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

    def make_upstream(name, expected_header, expected_val, fail_with=None):
        class H(BaseHTTPRequestHandler):
            def do_POST(self):
                req = json.loads(self.rfile.read(int(self.headers["content-length"])))
                self.server.received.append((self.path, {k.lower(): v for k, v in self.headers.items()}, req))
                if fail_with is not None:
                    status, payload = fail_with
                else:
                    assert self.headers.get(expected_header) == expected_val
                    status = 200
                    payload = {
                        "model": req["model"],
                        "content": [{"type": "text", "text": name}],
                        "usage": {"input_tokens": 1, "output_tokens": 1},
                    }
                body = json.dumps(payload).encode()
                self.send_response(status)
                self.send_header("content-type", "application/json")
                self.send_header("content-length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def log_message(self, *args):
                pass
        s = ThreadingHTTPServer(("127.0.0.1", 0), H)
        s.received = []
        threading.Thread(target=s.serve_forever, daemon=True).start()
        return s

    sol_srv = make_upstream("from-solver", "authorization", "Bearer sol-secret")
    dev_srv = make_upstream("from-developer", "x-api-key", "dev-secret-longer")
    log_path = tmp_path / "requests.jsonl"
    models = {
        "solver": "shared-model",
        "developer": "shared-model",
        "upstream_url": f"http://127.0.0.1:{sol_srv.server_port}",
        "upstream_key_env": "SOL_KEY",
        "upstream_auth_header": "authorization",
        "upstream_auth_prefix": "Bearer ",
        "developer_upstream_url": f"http://127.0.0.1:{dev_srv.server_port}",
        "developer_upstream_key_env": "DEV_KEY",
        "developer_upstream_auth_header": "x-api-key",
        "developer_upstream_auth_prefix": "",
    }
    env = {"SOL_KEY": "sol-secret", "DEV_KEY": "dev-secret-longer"}
    try:
        gw = Gateway.from_models(models, env=env, log_path=log_path).start()
        try:
            sol_key = gw.issue("run-1", "dev", "shared-model")
            dev_key = gw.issue("developer/s0001", "dev", "shared-model", upstream="developer")

            st_s, data_s = call(gw, sol_key, model="shared-model")
            st_d, data_d = call(gw, dev_key, model="shared-model")
            assert st_s == 200 and json.loads(data_s)["content"][0]["text"] == "from-solver"
            assert st_d == 200 and json.loads(data_d)["content"][0]["text"] == "from-developer"
            assert len(sol_srv.received) == 1 and len(dev_srv.received) == 1

            assert gw.ask("shared-model", upstream="solver")[0] == 200
            assert gw.ask("shared-model", upstream="developer")[0] == 200
            assert len(sol_srv.received) == 2 and len(dev_srv.received) == 2

            assert gw._sanitize("leaked sol-secret and dev-secret-longer") == "leaked *** and ***"

            sol_close = gw.close(sol_key)
            dev_close = gw.close(dev_key)
            assert "upstream" not in sol_close
            assert dev_close["upstream"] == "developer"
        finally:
            gw.stop()
    finally:
        sol_srv.shutdown()
        dev_srv.shutdown()

    entries = [json.loads(line) for line in log_path.read_text().splitlines()]
    assert "upstream" not in entries[0]
    assert entries[1]["upstream"] == "developer"


def test_usage_reader_responses_edge_cases():
    assert "reasoning_tokens" not in TOKEN_COUNTERS

    # response.incomplete SSE event with cached_tokens and reasoning_tokens (not double-counted)
    sse = _UsageReader(sse=True)
    sse.feed(
        b'data: {"type":"response.created","response":{"model":"gpt-5-codex","usage":null}}\n\n'
        b'data: {"type":"response.incomplete","response":{"model":"gpt-5-codex","usage":'
        b'{"input_tokens":20,"input_tokens_details":{"cached_tokens":7},'
        b'"output_tokens":11,"output_tokens_details":{"reasoning_tokens":6}}}}\n\n'
        b'data: [DONE]\n\n'
    )
    sse.close()
    assert sse.model == "gpt-5-codex"
    assert sse.counts == {"input_tokens": 13, "output_tokens": 11,
                          "cache_read_tokens": 7, "cache_write_tokens": 0}

    # response.failed SSE event + clamped cached_tokens > input_tokens
    failed = _UsageReader(sse=True)
    failed.feed(
        b'data: {"type":"response.failed","response":{"model":"gpt-5-codex","usage":'
        b'{"input_tokens":3,"input_tokens_details":{"cached_tokens":9},"output_tokens":2}}}\n\n'
    )
    failed.close()
    assert failed.counts == {"input_tokens": 0, "output_tokens": 2,
                             "cache_read_tokens": 9, "cache_write_tokens": 0}

    # Non-streamed Responses envelope without details dicts still detected via object="response"
    whole = _UsageReader(sse=False)
    whole.feed(json.dumps({
        "object": "response", "model": "gpt-5-codex",
        "usage": {"input_tokens": 12, "output_tokens": 4},
    }).encode())
    whole.close()
    assert whole.counts == {"input_tokens": 12, "output_tokens": 4,
                            "cache_read_tokens": 0, "cache_write_tokens": 0}

    # Anthropic usage without details stays untouched
    anth = _UsageReader(sse=False)
    anth.feed(json.dumps({
        "type": "message", "model": "claude-x",
        "usage": {"input_tokens": 10, "output_tokens": 5, "cache_read_input_tokens": 3},
    }).encode())
    anth.close()
    assert anth.counts == {"input_tokens": 10, "output_tokens": 5,
                           "cache_read_tokens": 3, "cache_write_tokens": 0}


def test_responses_varying_input_and_client_metadata_collapse_into_one_param_group(make_gateway):
    gw = make_gateway()
    key = gw.issue("run-1", "dev", "stub-solver")
    for n in range(40):
        body = {
            "model": "stub-solver",
            "input": [{"role": "user", "content": f"turn {n}"}],
            "instructions": f"inst {n}",
            "previous_response_id": f"resp_{n}",
            "conversation": f"conv_{n}",
            "prompt_cache_key": f"cache-{n}",
            "client_metadata": {
                "turn_id": f"turn-{n}",
                "x-codex-turn-metadata": json.dumps({
                    "turn_id": f"turn-{n}", "window_number": n, "pad": "z" * (420 + n),
                }),
            },
            "reasoning": {"effort": "high", "summary": "auto"},
            "store": False,
            "stream": False,
            "include": ["reasoning.encrypted_content"],
        }
        status, _ = call(gw, key, path="/v1/responses", raw_body=json.dumps(body))
        assert status == 200
    groups = usage_of(gw, key)["request_params"]
    assert len(groups) == 1
    assert groups[0] == {
        "requests": 40,
        "params": {
            "include": ["reasoning.encrypted_content"],
            "model": "stub-solver",
            "reasoning": {"effort": "high", "summary": "auto"},
            "store": False,
            "stream": False,
        },
    }


def test_gateway_ask_supports_messages_and_responses(make_gateway, stub_model):
    gw = make_gateway()
    st1, _ = gw.ask("stub-solver", api="messages")
    st2, _ = gw.ask("stub-solver", api="responses")
    assert st1 == 200 and st2 == 200
    msg_req, resp_req = stub_model.received[-2:]
    assert msg_req["path"] == "/v1/messages"
    assert msg_req["headers"]["anthropic-version"] == "2023-06-01"
    assert msg_req["body"] == {"model": "stub-solver", "max_tokens": 1,
                               "messages": [{"role": "user", "content": "hi"}]}
    assert resp_req["path"] == "/v1/responses"
    assert "anthropic-version" not in resp_req["headers"]
    assert resp_req["headers"]["x-api-key"] == stub_model.key
    assert resp_req["body"] == {"model": "stub-solver", "input": "hi",
                                "max_output_tokens": 16, "store": False}
    with pytest.raises(ValueError, match="unknown API format"):
        gw.ask("stub-solver", api="chat")
