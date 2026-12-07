"""The access check tries a scenario's commands and the developer sandbox once and says
which steps went through; it leaves development untouched."""
import json

import pytest
from test_develop import IMAGE, container_python

from harness_builder import check, cli, report
from harness_builder.materials import Materials
from harness_builder.sandbox import ContainerSandbox, LocalSandbox

SETTINGS = {"thinking": "high", "max_output_tokens": "4096"}


@pytest.fixture
def general_calls_model(stub_dir):
    """The stub's initial harness as a general agent would be: it answers and calls the model."""
    (stub_dir / "harness" / "settings.json").write_text(
        json.dumps({"answer": "correct", "model_calls": 1}))


def by_step(result):
    return {s["step"]: s for s in result["steps"]}


def test_all_steps_go_through_and_report_what_was_seen(general_calls_model, open_stub_state,
                                                       make_gateway, tmp_path):
    state, gw = open_stub_state(), make_gateway()
    r = check.run(state, gw, enter_command=["cat", "task.json"])
    assert r["ok"] is True and r["check"] == "c0001" and r["task"] == "p1"
    assert [s["step"] for s in r["steps"]] == ["enter", "score_empty", "run_initial",
                                               "score_again"]
    s = by_step(r)
    assert s["enter"]["exit_code"] == 0 and s["enter"]["command"] == ["cat", "task.json"]
    assert s["score_empty"]["score"] == 0.0
    first = s["run_initial"]
    assert first["score"] == 1.0 and first["run_seconds"] == 60
    assert first["invalid"] == {"verdict": "valid"} and first["solver_settings"] == SETTINGS
    assert first["model"]["requests"] == 1 and first["model"]["successful_responses"] == 1
    assert first["model"]["upstream_errors"] == 0
    assert first["model"]["response_models"] == ["stub-solver"]
    assert first["model"]["request_params"] == [
        {"requests": 1, "params": {"max_tokens": 16, "model": "stub-solver"}}]
    assert s["score_again"]["same_score"] is True and s["score_again"]["first_score"] == 1.0

    # on record, apart from development, in a pool of its own
    kinds = [e["kind"] for e in state.ledger.entries()]
    assert kinds.count("check_step") == 4 and kinds[-1] == "check_finished"
    assert state.ledger.last("check_finished")["data"] == {"check": "c0001", "ok": True}
    assert (state.root / "check" / "c0001" / "runs" / "r0001" / "record.json").is_file()
    assert not (state.root / "dev").exists() and not (state.root / "workspace").exists()
    assert gw.pool_usage("check")["requests"] == 1 and gw.pool_usage("dev")["requests"] == 0
    assert report.build(state)["costs"]["access_checks"]["requests"] == 1
    # no development has started: materials are still accepted
    note = tmp_path / "note.md"
    note.write_text("x")
    assert Materials(state.root / "materials", state.ledger).add(note)["material"] == "0001-note.md"
    assert check.run(state, gw, seconds=30)["check"] == "c0002"
    assert state.ledger.verify() == []


def test_a_step_that_fails_is_reported_and_the_others_are_still_done(open_stub_state,
                                                                    make_gateway):
    state, gw = open_stub_state(), make_gateway()  # the stub's own v0 never calls the model
    r = check.run(state, gw, task="p2", enter_command=["false"])
    s = by_step(r)
    assert r["ok"] is False
    assert s["enter"]["ok"] is False and s["enter"]["exit_code"] == 1
    assert s["score_empty"]["ok"] is True
    assert s["run_initial"]["ok"] is False and s["run_initial"]["model"]["requests"] == 0
    assert s["run_initial"]["run_command"]["exit_code"] == 0
    assert s["score_again"]["ok"] is True and s["score_again"]["same_score"] is True


def test_fail_fast_missing_empty_score_never_starts_paid_run(stub_dir, general_calls_model,
                                                            open_stub_state, make_gateway):
    config = stub_dir / 'scenario.json'
    data = json.loads(config.read_text())
    data['score'] = {'file': 'does-not-exist.json', 'key': 'value'}
    config.write_text(json.dumps(data))
    state, gw = open_stub_state(), make_gateway()
    result = check.run(state, gw, fail_fast=True)
    assert not result['ok'] and list(by_step(result)) == ['enter', 'score_empty']
    empty = by_step(result)['score_empty']
    assert empty['exit_code'] == 0 and empty['score'] is None and not empty['ok']
    assert gw.pool_usage('check')['requests'] == 0


def test_a_crashing_initial_harness_fails_the_run_step(stub_dir, open_stub_state, make_gateway):
    (stub_dir / "harness" / "settings.json").write_text(
        json.dumps({"answer": "crash", "model_calls": 1}))
    r = check.run(open_stub_state(), make_gateway())
    s = by_step(r)
    assert s["run_initial"]["ok"] is False and s["run_initial"]["run_command"]["exit_code"] == 3
    assert s["run_initial"]["score"] == 0.0 and s["score_again"]["ok"] is True


@pytest.mark.parametrize("kw,message", [({"task": "e1"}, "not a practice task"),
                                        ({"seconds": 61}, "more than the limit"),
                                        ({"seconds": 0}, "positive")])
def test_bad_requests_are_refused_before_anything_is_done(open_stub_state, make_gateway, kw,
                                                          message):
    state = open_stub_state()
    with pytest.raises(check.CheckRefused, match=message):
        check.run(state, make_gateway(), **kw)
    assert not state.ledger.entries("check_started") and not (state.root / "check").exists()


def test_probe_reports_what_the_sandbox_shows(general_calls_model, open_stub_state,
                                              make_gateway, stub_model):
    """Without isolation (a local process) the step must fail, and say what it saw."""
    state, gw = open_stub_state(), make_gateway()
    r = check.run(state, gw, sandbox=LocalSandbox())
    probe = by_step(r)["sandbox"]
    assert r["ok"] is False and probe["ok"] is False
    assert probe["tasks"] == ["p1", "p2", "p3"]
    assert sorted(probe["host_paths_present"]) == sorted([str(state.scenario.root),
                                                          str(state.root)])
    assert probe["other_model"]["status"] == 403 and "not allowed" in probe["other_model"]["reply"]
    assert probe["model_requests_forwarded"] == 0
    assert len(stub_model.received) == 1  # only the run of step 3 reached the model
    assert set(probe["writes"]) == {"HB_MATERIALS", "HB_TASKS", "HB_RECORDS", "HB_VERSIONS"}
    assert probe["writes"]["HB_TASKS"].startswith("refused")
    assert state.ledger.last("dev_session_started") is None


def test_probe_goes_through_in_a_container(general_calls_model, open_stub_state, make_gateway):
    python, reason = container_python()
    if python is None:
        pytest.skip(reason)
    state, gw = open_stub_state(), make_gateway()
    r = check.run(state, gw, sandbox=ContainerSandbox(IMAGE, python=python, memory="2g", cpus=2))
    probe = by_step(r)["sandbox"]
    assert probe["ok"] is True, json.dumps(probe, indent=1)
    assert probe["host_paths_present"] == [] and probe["connect"].startswith("failed")
    assert all(v.startswith("refused") for v in probe["writes"].values())
    assert r["ok"] is True


def test_check_from_the_command_line(general_calls_model, stub_dir, tmp_path, stub_model,
                                     monkeypatch, capsys):
    monkeypatch.setenv("STUB_UPSTREAM_KEY", stub_model.key)
    monkeypatch.setenv("STUB_UPSTREAM_URL", stub_model.url)
    base = ["--scenario", str(stub_dir), "--state", str(tmp_path / "state"), "--json", "check",
            "--sandbox", "none"]
    assert cli.main(base + ["--seconds", "30", "--enter-command", "cat", "task.json"]) == 0
    shown = json.loads(capsys.readouterr().out)
    assert shown["ok"] is True and by_step(shown)["run_initial"]["run_seconds"] == 30.0
    assert cli.main(base + ["--enter-command", "false"]) == 1
    assert json.loads(capsys.readouterr().out)["ok"] is False
    before = len(stub_model.received)
    assert cli.main(base + ["--fail-fast", "--enter-command", "false"]) == 1
    stopped = json.loads(capsys.readouterr().out)
    assert not stopped["ok"] and list(by_step(stopped)) == ["enter"]
    assert len(stub_model.received) == before
    assert cli.main(base + ["--task", "e1"]) == 1
    assert "not a practice task" in capsys.readouterr().err


def test_check_text(general_calls_model, stub_dir, tmp_path, stub_model, monkeypatch, capsys):
    monkeypatch.setenv("STUB_UPSTREAM_KEY", stub_model.key)
    monkeypatch.setenv("STUB_UPSTREAM_URL", stub_model.url)
    state = tmp_path / "st"
    base = ["--scenario", str(stub_dir), "--state", str(state), "check", "--sandbox", "none"]

    assert cli.main(base + ["--enter-command", "cat", "task.json"]) == 0
    ok_out = capsys.readouterr().out
    assert "check c0001 (p1): ok" in ok_out
    for step in ("enter", "score_empty", "run_initial", "score_again"):
        assert step in ok_out
    assert "scores equal" in ok_out
    assert "requests=1, refused=0" in ok_out
    assert "models=stub-solver" in ok_out
    assert "params=1x " in ok_out
    assert str(state / "check" / "c0001") in ok_out
    assert "first look:" not in ok_out
    assert all(len(line) <= 100 for line in ok_out.splitlines())

    assert cli.main(base + ["--enter-command", "false"]) == 1
    fail_out = capsys.readouterr().out
    assert "check c0002 (p1): FAILED" in fail_out
    assert "FAILED  enter" in fail_out
    assert "first look:" in fail_out
    assert str(state / "check" / "c0002" / "enters" / "e0001" / "enter.stderr") in fail_out
    assert all(len(line) <= 100 for line in fail_out.splitlines())

    state2 = tmp_path / "st2"
    (stub_dir / "harness" / "settings.json").write_text(
        json.dumps({"answer": "crash", "model_calls": 1}))
    assert cli.main(["--scenario", str(stub_dir), "--state", str(state2),
                     "check", "--sandbox", "none"]) == 1
    crash_out = capsys.readouterr().out
    assert "FAILED  run_initial" in crash_out
    assert str(state2 / "check" / "c0001" / "runs" / "r0001" / "run.stderr") in crash_out
    assert all(len(line) <= 100 for line in crash_out.splitlines())

    from harness_builder import display
    long_out = display.check_text(
        {
            "check": "c0004",
            "task": "p1",
            "ok": False,
            "steps": [
                {
                    "step": "run_initial",
                    "ok": False,
                    "run": "r0001",
                    "score": None,
                    "invalid": {"verdict": "valid"},
                    "run_command": {"exit_code": 0, "timed_out": False, "seconds": 65},
                    "score_command": {"exit_code": 0, "timed_out": False, "seconds": 1},
                    "model": {
                        "requests": 0,
                        "refused": {"budget": 2},
                        "response_models": ["model-alpha-1", "model-beta-2", "model-gamma-3", "model-delta-4"],
                        "request_params": [{
                            "requests": 2,
                            "params": {
                                "max_tokens": 16384,
                                "model": "claude-opus-4-5-20251101",
                                "thinking": {"type": "enabled", "budget_tokens": 10000},
                            },
                        }],
                    },
                },
            ],
        },
        state_root=state,
    )
    assert "refused=2 (budget=2)" in long_out
    assert "usage.json" in long_out
    assert all(len(line) <= 100 for line in long_out.splitlines())


def test_check_reports_zero_successful_responses_on_upstream_500(
    general_calls_model, open_stub_state, make_gateway, stub_model
):
    stub_model.fail_status = 500
    state, gw = open_stub_state(), make_gateway()
    r = check.run(state, gw)
    first = by_step(r)["run_initial"]
    assert first["model"]["requests"] == 1
    assert first["model"]["successful_responses"] == 0
    assert first["model"]["upstream_errors"] == 1


def test_check_sandbox_probe_uses_developer_upstream_and_hides_dev_secret(
        stub_dir, edit_config, general_calls_model, open_stub_state, stub_model, monkeypatch):
    from harness_builder.gateway import Gateway

    monkeypatch.setenv("STUB_UPSTREAM_KEY", stub_model.key)
    monkeypatch.setenv("STUB_DEV_KEY", "dev-secret-check")
    edit_config(lambda c: c["models"].update(
        developer_upstream_url="http://127.0.0.1:9",
        developer_upstream_key_env="STUB_DEV_KEY",
    ))
    state = open_stub_state()
    with Gateway.from_scenario(state.scenario, log_path=state.root / "model-requests.jsonl") as gw:
        r = check.run(state, gw, sandbox=LocalSandbox())
    probe = by_step(r)["sandbox"]
    assert probe["other_model"]["status"] == 403
    assert probe["model_requests_forwarded"] == 0
    assert by_step(r)["run_initial"]["ok"] is True  # solver run still hit stub_model
