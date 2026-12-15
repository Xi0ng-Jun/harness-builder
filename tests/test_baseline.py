"""The baseline: v0 on the practice tasks before development, in the developer's records."""
import json
from project_support import approved

import pytest

from harness_builder import baseline, cli, report
from harness_builder.ledger import Ledger
from harness_builder.materials import Materials
from harness_builder.ops import OpsServer
from harness_builder.runs import Runner

PRACTICE = ["p1", "p2", "p3"]


def set_v0(stub_dir, **settings):
    """What the stub's initial harness does; must be called before the state is opened."""
    (stub_dir / "harness" / "settings.json").write_text(json.dumps(settings))


def baseline_runs(state):
    return [e["data"] for e in state.ledger.entries("baseline_run")]


def test_v0_runs_every_practice_task_into_the_developers_records(stub_dir, open_stub_state,
                                                                make_gateway):
    set_v0(stub_dir, answer="wrong", model_calls=1)
    state, gw = open_stub_state(), make_gateway()
    done = baseline.run(state, gw)
    assert done["without_valid_run"] == []
    by_run = lambda rows: sorted(rows, key=lambda r: r["run"])  # two run at a time: any order
    assert by_run(done["runs"]) == by_run(baseline_runs(state))
    assert sorted(r["task"] for r in done["runs"]) == PRACTICE
    assert all(r["version"] == "v0" and r["repeat"] == 1 and r["attempt"] == 1
               and r["invalid"] == "valid" and r["area"] == "dev" for r in done["runs"])
    assert "score" not in done["runs"][0]  # nothing here reads a score

    records = [e["data"] for e in state.ledger.entries("run_finished")]
    assert len(records) == 3 and {r["pool"] for r in records} == {"baseline"}
    for r in records:  # the same form as a run the developer agent asked for
        d = state.root / "dev" / "runs" / r["run"]
        assert (d / "record.json").is_file() and (d / "out" / "agent.log").is_file()
        assert (d / "score" / "score.json").is_file() and (d / "usage.json").is_file()
        assert r["run_seconds"] == 60 and r["model_allowed"] is True
    # model use is kept apart from the development budget
    assert gw.pool_usage("baseline")["requests"] == 3 and gw.pool_usage("dev")["requests"] == 0

    baseline.run(state, gw)  # nothing left to run
    assert len(baseline_runs(state)) == 3
    again = baseline.run(state, gw, tasks=["p2"], repeats=2)  # one more of p2
    assert [(r["task"], r["repeat"]) for r in again["runs"]] == [("p2", 1), ("p2", 2)]
    assert len(baseline_runs(state)) == 4
    assert state.ledger.verify() == []


def test_invalid_runs_are_done_again(stub_dir, open_stub_state, make_gateway, tmp_path):
    markers = tmp_path / "markers"
    markers.mkdir()
    set_v0(stub_dir, answer="correct", unreachable_once=str(markers))
    state = open_stub_state()
    done = baseline.run(state, make_gateway(), tasks=["p1", "p3"])
    assert [(r["task"], r["attempt"], r["invalid"]) for r in sorted(
        done["runs"], key=lambda r: (r["task"], r["attempt"]))] == [
        ("p1", 1, "invalid"), ("p1", 2, "valid"), ("p3", 1, "invalid"), ("p3", 2, "valid")]
    assert done["without_valid_run"] == []


def test_a_task_that_stays_invalid_is_reported(stub_dir, open_stub_state, make_gateway):
    set_v0(stub_dir, answer="unreachable")
    state = open_stub_state()
    done = baseline.run(state, make_gateway(), tasks=["p1"])
    assert [r["invalid"] for r in done["runs"]] == ["invalid", "invalid"]  # invalid_reruns is 1
    assert done["without_valid_run"] == [{"task": "p1", "repeat": 1}]
    baseline.run(state, make_gateway(), tasks=["p1"])  # not tried a third time
    assert len(baseline_runs(state)) == 2


@pytest.mark.parametrize("kw,message", [({"tasks": ["e1"]}, "practice tasks"),
                                        ({"tasks": ["p1", "p1"]}, "each once"),
                                        ({"repeats": 0}, "positive"),
                                        ({"repeats": 1.5}, "positive")])
def test_bad_requests_are_refused(open_stub_state, kw, message):
    state = open_stub_state()
    with pytest.raises(baseline.BaselineRefused, match=message):
        baseline.run(state, None, **kw)
    assert not state.ledger.entries("run_started")


def test_no_baseline_once_development_has_started(open_stub_state):
    state = open_stub_state()
    baseline.run(state, None, tasks=["p1"])
    state.ledger.append("dev_session_started", session="s0001")
    with pytest.raises(baseline.BaselineRefused, match="development has started"):
        baseline.run(state, None, tasks=["p2"])
    assert len(baseline_runs(state)) == 1


def test_developer_is_told_and_the_report_keeps_them_apart(open_stub_state, make_harness,
                                                          tmp_path):
    state = open_stub_state()
    baseline.run(state, None)
    runner = Runner(state, "dev", state.scenario.practice)
    runner.run("p1", state.repo.save(make_harness("correct"))["version"])  # the developer's own
    ws = tmp_path / "ws"
    ws.mkdir()
    server = OpsServer(runner=runner, materials=Materials(state.root / "materials", state.ledger),
                       requests=tmp_path / "ops" / "requests",
                       responses=tmp_path / "ops" / "responses", workspace=ws,
                       view={"records": "/records", "materials": "/materials"}, parallel_runs=1)
    listed = server._op_status({})["baseline_runs"]
    assert sorted(b["task"] for b in listed) == PRACTICE
    assert sorted(b["run_dir"] for b in listed) == [f"/records/runs/r000{n}" for n in (1, 2, 3)]
    assert all(b["invalid"] == "valid" for b in listed)

    r = report.build(state)
    assert r["development"]["baseline_runs"]["count"] == 3
    assert r["development"]["runs"]["count"] == 1
    assert len(r["costs"]["baseline"]["records"]) == 0  # no gateway here: no usage on record
    text = report.render(r)
    assert "- 开发前基线运行次数：3" in text
    assert "- 开发前基线运行：" in text


def test_baseline_from_the_command_line(stub_dir, tmp_path, stub_model, monkeypatch, capsys,
                                        edit_config):
    monkeypatch.setenv("STUB_UPSTREAM_KEY", stub_model.key)
    monkeypatch.setenv("STUB_UPSTREAM_URL", stub_model.url)
    set_v0(stub_dir, answer="wrong", model_calls=1)
    edit_config(lambda c: c["developer"].update(command=["true"]))
    base = ["--scenario", str(stub_dir), "--state", str(tmp_path / "state")]
    assert cli.main(base + approved(stub_dir, ["--json", "baseline", "--task", "p1", "--task", "p3"])) == 0
    shown = json.loads(capsys.readouterr().out)
    assert sorted(r["task"] for r in shown["runs"]) == ["p1", "p3"]
    assert cli.main(base + approved(stub_dir, ["baseline", "--task", "e1"])) == 1
    assert cli.main(base + approved(stub_dir, ["develop", "--sandbox", "local"])) == 0
    capsys.readouterr()
    assert cli.main(base + approved(stub_dir, ["baseline"])) == 1
    assert "development has started" in capsys.readouterr().err
    ledger = Ledger(tmp_path / "state" / "ledger")
    assert len(ledger.entries("baseline_run")) == 2
    costs = json.loads((tmp_path / "state" / "report" / "report.json").read_text())["costs"] \
        if cli.main(base + ["report"]) == 0 else None
    assert costs["baseline"]["requests"] == 2 and costs["development"]["runs"]["requests"] == 0


def test_baseline_plain_text_output(stub_dir, tmp_path, stub_model, monkeypatch, capsys):
    monkeypatch.setenv("STUB_UPSTREAM_KEY", stub_model.key)
    monkeypatch.setenv("STUB_UPSTREAM_URL", stub_model.url)
    set_v0(stub_dir, answer="wrong", model_calls=1)
    state = tmp_path / "st"
    base = ["--scenario", str(stub_dir), "--state", str(state)]
    assert cli.main(base + approved(stub_dir, ["baseline", "--task", "p1", "--task", "p3"])) == 0
    out = capsys.readouterr().out
    assert "baseline: 2 run(s), 0 task(s) without a valid run" in out
    assert "p1: r000" in out and "(valid)" in out
    assert "p3: r000" in out
    assert str(state / "dev" / "runs") in out
    assert all(len(line) <= 100 for line in out.splitlines())

    state2 = tmp_path / "st2"
    set_v0(stub_dir, answer="unreachable")
    assert cli.main(["--scenario", str(stub_dir), "--state", str(state2),
                     *approved(stub_dir, ["baseline", "--task", "p1"])]) == 1
    fail_out = capsys.readouterr().out
    assert "1 task(s) without a valid run" in fail_out
    assert "(invalid)" in fail_out
    assert "without valid run: p1#1" in fail_out
    assert all(len(line) <= 100 for line in fail_out.splitlines())
