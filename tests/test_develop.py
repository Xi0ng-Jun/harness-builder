"""Step 4: the stand-in developer goes through change, run, score, enter, materials,
deliver — once as a local process and once in a network-less container.

The container test needs Docker and an image with python3; it uses $HB_TEST_IMAGE
(default python:3.12-bookworm) and is skipped,
with the reason shown by ``pytest -rs``, when either is missing.
"""
import json
import os
import shutil
import subprocess
from pathlib import Path

import pytest

from harness_builder.develop import DevSession, SessionRefused
from harness_builder.sandbox import ContainerSandbox, LocalSandbox

HERE = Path(__file__).parent
IMAGE = os.environ.get("HB_TEST_IMAGE", "python:3.12-bookworm")
PYTHON_CANDIDATES = ["python3", "/usr/local/bin/python3", "/usr/bin/python3"]


def container_python():
    """Path of a python3 inside IMAGE, or a reason why the container test cannot run."""
    if shutil.which("docker") is None:
        return None, "docker not found"
    p = subprocess.run(["docker", "image", "inspect", IMAGE], stdout=subprocess.DEVNULL,
                       stderr=subprocess.PIPE, text=True)
    if p.returncode != 0:  # absent image, or no access to the docker daemon at all
        return None, f"docker image inspect {IMAGE} failed: {p.stderr.strip()[:300]}"
    probe = " ".join(f'command -v {c} >/dev/null 2>&1 && {{ command -v {c}; exit 0; }};'
                     for c in PYTHON_CANDIDATES) + " exit 1"
    p = subprocess.run(["docker", "run", "--rm", "--network", "none", "--entrypoint", "sh",
                        IMAGE, "-c", probe], stdout=subprocess.PIPE, text=True)
    if p.returncode != 0 or not p.stdout.strip():
        return None, f"no python3 in {IMAGE}"
    return p.stdout.strip().splitlines()[-1], None


def run_stub_developer(state, gateway, sandbox, tmp_path):
    ws = state.root / "workspace"
    ws.mkdir(parents=True, exist_ok=True)
    shutil.copy(HERE / "stub_developer.py", ws / "stub_developer.py")
    session = DevSession(state, gateway, sandbox)
    notes = tmp_path / "notes"
    notes.mkdir()
    (notes / "README.md").write_text("Answers are JSON objects.\n")
    session.materials.add(notes, note="initial materials")
    record = session.run()
    log_path = ws / "dev-log.json"
    log = json.loads(log_path.read_text()) if log_path.exists() else []
    agent_err = (state.root / "sessions" / record["session"] / "agent.stderr").read_text()
    return session, record, log, agent_err


def check_session(state, session, record, log, agent_err):
    failed = [s for s in log if not s["ok"]]
    assert log and not failed, json.dumps(failed, indent=1)[:4000] + agent_err[-2000:]
    assert record["agent_result"]["exit_code"] == 0, agent_err[-3000:]

    kinds = [e["kind"] for e in state.ledger.entries()]
    for k in ("material_added", "dev_session_started", "op_request", "run_finished",
              "score_finished", "enter_finished",
              "delivery_designated", "dev_session_finished"):
        assert k in kinds, k
    assert kinds.count("material_added") == 1  # nothing came in after the start
    assert kinds.count("run_finished") == 3 and kinds.count("score_finished") == 2

    delivered = state.ledger.last("delivery_designated")["data"]
    v = state.repo.path(delivered["version"])
    assert json.loads((v / "settings.json").read_text())["answer"] == "correct"
    assert state.repo.verify(delivered["version"])

    usage = record["usage"]  # the developer agent's own model use
    assert usage["model"] == "stub-developer"
    assert usage["requests"] == 1 and usage["refused"] == {"model": 1}
    runs = [e["data"] for e in state.ledger.entries("run_finished")]
    assert all(r["usage"]["requests"] == 1 for r in runs)  # the solver's call in each run
    assert [r["run_seconds"] for r in runs] == [60, 60, 30]  # the third asked for less
    assert session.gateway.pool_usage("dev")["requests"] == 4
    assert state.ledger.verify() == [] and session.materials.verify() == []


def test_session_in_local_sandbox(open_stub_state, make_gateway, tmp_path):
    state = open_stub_state()
    session, record, log, err = run_stub_developer(state, make_gateway(), LocalSandbox(),
                                                   tmp_path)
    check_session(state, session, record, log, err)
    assert record["kind"] == "local"


def test_session_in_container(open_stub_state, make_gateway, tmp_path):
    python, reason = container_python()
    if python is None:
        pytest.skip(reason)
    state = open_stub_state()
    sandbox = ContainerSandbox(IMAGE, python=python, memory="2g", cpus=2)
    session, record, log, err = run_stub_developer(state, make_gateway(), sandbox, tmp_path)
    check_session(state, session, record, log, err)
    assert record["kind"] == "container" and record["network"] == "none"
    assert any(s["step"] == "no network" and s["ok"] for s in log)


def test_session_refused_when_time_is_used_up(open_stub_state, edit_config, make_gateway):
    edit_config(lambda c: c["limits"].update(dev_seconds=1))
    state = open_stub_state()
    state.ledger.append("dev_session_finished", session="s0000", seconds=5)
    with pytest.raises(SessionRefused, match="time"):
        DevSession(state, make_gateway(), LocalSandbox()).run()


def test_session_refused_when_budget_is_used_up(open_stub_state, edit_config, make_gateway):
    edit_config(lambda c: c["limits"].update(dev_budget={"requests": 1}))
    state = open_stub_state()
    gw = make_gateway()
    key = gw.issue("someone", "dev", "stub-developer")
    import urllib.request
    req = urllib.request.Request(gw.url + "/v1/models", headers={"x-api-key": key})
    urllib.request.urlopen(req).read()
    with pytest.raises(SessionRefused, match="budget"):
        DevSession(state, gw, LocalSandbox()).run()


def test_brief_has_no_unfilled_fields(open_stub_state, make_gateway):
    state = open_stub_state()
    session = DevSession(state, make_gateway(), LocalSandbox())
    lay = session.prepare()
    text = lay.brief.read_text()
    assert "{" not in text and str(lay.workspace) in text and "p1, p2, p3" in text
    assert sorted(p.name for p in lay.tasks.iterdir()) == ["p1", "p2", "p3"]
    assert (lay.workspace / "harness" / "start").is_file()
    assert os.access(lay.workspace / "harness" / "settings.json", os.W_OK)


def test_dev_session_routes_to_separate_developer_upstream_and_hides_both_secrets(
        stub_dir, edit_config, open_stub_state, stub_model, tmp_path, monkeypatch):
    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
    import threading
    from harness_builder.gateway import Gateway

    dev_calls = []

    class DevUpstream(BaseHTTPRequestHandler):
        def do_POST(self):
            req = json.loads(self.rfile.read(int(self.headers["content-length"])))
            dev_calls.append((dict(self.headers), req))
            body = json.dumps({
                "model": req["model"],
                "content": [{"type": "text", "text": "dev-ok"}],
                "usage": {"input_tokens": 2, "output_tokens": 1},
            }).encode()
            self.send_response(200)
            self.send_header("content-type", "application/json")
            self.send_header("content-length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, *args):
            pass

    dev_srv = ThreadingHTTPServer(("127.0.0.1", 0), DevUpstream)
    threading.Thread(target=dev_srv.serve_forever, daemon=True).start()
    try:
        monkeypatch.setenv("STUB_UPSTREAM_KEY", stub_model.key)
        monkeypatch.setenv("STUB_DEV_KEY", "dev-only-secret")
        edit_config(lambda c: c["models"].update(
            developer_upstream_url=f"http://127.0.0.1:{dev_srv.server_port}",
            developer_upstream_key_env="STUB_DEV_KEY",
            developer_upstream_auth_header="authorization",
            developer_upstream_auth_prefix="Bearer ",
        ))
        state = open_stub_state()
        ws = state.root / "workspace"
        ws.mkdir(parents=True, exist_ok=True)
        (ws / "stub_developer.py").write_text(
            "import json, os, urllib.request\n"
            "from pathlib import Path\n"
            "assert 'STUB_UPSTREAM_KEY' not in os.environ and 'STUB_DEV_KEY' not in os.environ\n"
            "req = urllib.request.Request(\n"
            "    os.environ['HB_MODEL_URL'] + '/v1/messages',\n"
            "    data=json.dumps({'model': os.environ['HB_MODEL'], 'messages': [{'role': 'user', 'content': 'hi'}]}).encode(),\n"
            "    headers={'content-type': 'application/json', 'x-api-key': os.environ['HB_MODEL_KEY']},\n"
            ")\n"
            "with urllib.request.urlopen(req) as r:\n"
            "    Path('dev-reply.json').write_bytes(r.read())\n"
        )
        with Gateway.from_scenario(state.scenario, log_path=state.root / "model-requests.jsonl") as gw:
            record = DevSession(state, gw, LocalSandbox()).run()
        assert record["agent_result"]["exit_code"] == 0
        assert json.loads((ws / "dev-reply.json").read_text())["content"][0]["text"] == "dev-ok"
        assert len(dev_calls) == 1
        assert dev_calls[0][0]["authorization"] == "Bearer dev-only-secret"
        assert stub_model.received == []
    finally:
        dev_srv.shutdown()
