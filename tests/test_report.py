"""Step 5: the stand-in developer's delivery goes through the trial and the exam, and every
number in the report is found in the records."""
import json
import statistics

import pytest
from test_develop import run_stub_developer

from harness_builder import delivery, exam, report
from harness_builder.runs import Runner
from harness_builder.sandbox import LocalSandbox

REFERENCE_KEYS = ("record", "run_record", "results_record", "split_record")


def referenced(obj):
    """Every ledger sequence number the report points to."""
    if isinstance(obj, dict):
        for k, v in obj.items():
            if k in REFERENCE_KEYS and v is not None:
                yield v
            elif k == "records":
                yield from v
            else:
                yield from referenced(v)
    elif isinstance(obj, list):
        for v in obj:
            yield from referenced(v)


@pytest.fixture
def course(open_stub_state, make_gateway, tmp_path):
    """The whole course once: development by the stand-in developer, check, exam."""
    state, gw = open_stub_state(), make_gateway()
    session, record, log, err = run_stub_developer(state, gw, LocalSandbox(), tmp_path)
    assert record["agent_result"]["exit_code"] == 0, err[-3000:]
    assert delivery.check(state, gw)["outcome"] == "passed"
    exam.run(state, gw)
    return state, gw


def test_every_number_in_the_report_is_in_the_records(course):
    state, gw = course
    r = report.build(state)
    entries = state.ledger.entries()
    refs = list(referenced(r))
    assert refs and all(isinstance(n, int) and 0 <= n < len(entries) for n in refs)
    assert r["ledger"] == {"entries": len(entries), "last_hash": entries[-1]["hash"],
                           "problems": []}
    assert r["materials_problems"] == []

    # scores: per object, task and repeat, as the official scoring wrote them
    (x,) = r["exams"]
    assert x["exam"] == "x0001" and x["status"] == "finished"
    assert [o["name"] for o in x["objects"]] == ["delivered", "general"]
    counted = {"delivered": [], "general": []}
    for name, tasks in x["scores"].items():
        assert sorted(tasks) == ["e1", "e2", "e3"]
        for task, repeats in tasks.items():
            assert [rep["repeat"] for rep in repeats] == [1, 2]
            for rep in repeats:
                (a,) = rep["attempts"]
                on_ledger = entries[a["record"]]
                assert on_ledger["kind"] == "exam_run"
                assert on_ledger["data"]["score"] == a["score"] == rep["counts"]
                assert (on_ledger["data"]["object"], on_ledger["data"]["task"],
                        on_ledger["data"]["repeat"]) == (name, task, rep["repeat"])
                raw = json.loads((state.root / a["run"] / "score" / "score.json").read_text())
                assert raw["score"] == a["score"]
                run = entries[a["run_record"]]
                assert run["kind"] == "run_finished"
                assert f"{run['data']['area']}/runs/{run['data']['run']}" == a["run"]
                assert a["run_seconds"] == run["data"]["run_result"]["seconds"]
                assert a["usage"]["requests"] == run["data"]["usage"]["requests"]
                counted[name].append(raw["score"])
    # the aggregate: as the exam recorded it, and as recomputed here from the raw scores
    finished = entries[x["results_record"]]
    assert finished["kind"] == "exam_finished" and finished["data"]["results"] == x["results"]
    for name in counted:
        assert len(counted[name]) == x["results"][name]["counted"] == 6
        assert x["results"][name]["aggregate"] == statistics.fmean(counted[name])
    assert x["results"]["delivered"]["aggregate"] == 1.0
    assert x["results"]["general"]["aggregate"] == 0.0
    assert x["upstream_errors"] == {"delivered": 0, "general": 0}
    assert x["scores"]["delivered"]["e1"][0]["attempts"][0]["upstream_errors"] == 0

    # costs
    dev = r["costs"]["development"]
    assert dev["developer_agent"]["requests"] == 1 and dev["runs"]["requests"] == 3
    assert dev["total"]["requests"] == gw.pool_usage("dev")["requests"] == 4
    assert dev["total"]["total_tokens"] == gw.pool_usage("dev")["total_tokens"] > 0
    assert all(entries[n]["kind"] == "run_finished" for n in dev["runs"]["records"])
    assert r["costs"]["delivery_trials"]["requests"] == gw.pool_usage("delivery")["requests"] == 1
    assert x["costs"]["delivered"]["runs"] == 6 and x["costs"]["delivered"]["requests"] == 6
    assert x["costs"]["general"]["runs"] == 6 and x["costs"]["general"]["requests"] == 0
    assert gw.pool_usage("exam")["requests"] == 6

    # the development process
    d = r["development"]
    assert {k: d[k]["count"] for k in ("sessions", "runs", "runs_refused", "runs_aborted",
                                       "scorings", "environment_commands",
                                       "materials_added")} == {
        "sessions": 1, "runs": 3, "runs_refused": 0, "runs_aborted": 0, "scorings": 2,
        "environment_commands": 1, "materials_added": 1}
    assert d["sessions"]["seconds"] == entries[d["sessions"]["records"][0]]["data"]["seconds"]
    assert d["scenario_changes"] == [] and d["invalid_runs"] == []

    # the delivered harness
    got = r["delivery"]["delivered"]
    named = state.ledger.last("delivery_designated")["data"]
    assert (got["version"], got["hash"]) == (named["version"], named["hash"])
    assert got["manifest"] == (state.repo.path(named["version"]) / "MANIFEST.md").read_text()
    assert "settings.json now says `correct`" in got["manifest"]
    assert got["folder_matches_hash"] is True and got["manifest_matches_hash"] is True
    assert entries[got["record"]]["kind"] == "delivery_checked"
    assert r["scenario"]["solver_settings"] == {"thinking": "high", "max_output_tokens": "4096"}
    assert r["scenario"]["exam"] == state.scenario.config["exam"]


def test_report_is_written_as_text_and_json(course):
    state, _ = course
    json_path, text_path = report.write(state)
    assert json_path == state.root / "report" / "report.json"
    r = json.loads(json_path.read_text())
    assert r["exams"][0]["results"]["delivered"]["aggregate"] == 1.0
    text = text_path.read_text()
    for part in ("## 对比汇总", "## 详细记录", "### 概览", "### 成绩明细", "### 花费明细",
                 "### 开发过程", "### 交付外挂", "相对基线", "+1.0",
                 "- delivered：1.0（共 6 次有效运行", "- general：0.0（共 6 次有效运行",
                 "delivered / e2 / 第 2 次 / 尝试 1：已得分（scored），分数 1.0",
                 r["delivery"]["delivered"]["hash"], "交付时的 MANIFEST.md：",
                 "settings.json now says `correct`", '"thinking": "high"'):
        assert part in text, part
    assert text.index("## 对比汇总") < text.index("## 详细记录")
    report.write(state)  # writing again only replaces the two files
    assert state.ledger.verify() == []


def test_report_before_anything_was_delivered(open_stub_state):
    state = open_stub_state()
    r = report.build(state)
    assert r["exams"] == [] and r["delivery"]["delivered"] is None
    assert r["development"]["runs"] == {"count": 0, "records": []}
    text = report.render(r)
    assert "尚未进行考试。" in text and "尚未交付任何版本。" in text


def test_report_lists_limit_changes_invalid_runs_and_refused_exams(
        open_stub_state, edit_config, make_harness):
    state = open_stub_state()
    v = state.repo.save(make_harness("unreachable"))["version"]
    Runner(state, "dev", state.scenario.practice).run("p2", v)
    edit_config(lambda c: c["limits"].update(run_seconds=30, dev_budget={"requests": 9}))
    state = open_stub_state()
    with pytest.raises(exam.ExamRefused):
        exam.run(state, None)
    r = report.build(state)
    (change,) = r["development"]["scenario_changes"]
    assert change["config_keys"] == ["limits"]
    assert change["limits"] == {"run_seconds": {"before": 60, "after": 30},
                                "dev_budget": {"before": None, "after": {"requests": 9}}}
    assert state.ledger.entries()[change["record"]]["kind"] == "scenario"
    (invalid,) = r["development"]["invalid_runs"]
    assert invalid["run"] == "dev/runs/r0001" and invalid["task"] == "p2"
    assert invalid["reason"] == "the model service was unreachable during the run"
    (refused,) = r["exams_refused"]
    assert "delivery check" in refused["reason"]
    text = report.render(r)
    assert "run_seconds: 60 -> 30" in text and "考试被拒绝" in text
    assert "dev/runs/r0001 (task p2)：the model service was unreachable" in text


def test_unfinished_exam_is_reported_without_an_aggregate(open_stub_state, designate,
                                                          make_harness, monkeypatch):
    state = open_stub_state()
    designate(state, make_harness("correct"))
    delivery.check(state, None)
    real, calls = Runner.run, []

    def stops_at_the_second(self, task, version, **kw):
        calls.append(task)
        if len(calls) == 2:
            raise RuntimeError("program stopped")
        return real(self, task, version, **kw)
    monkeypatch.setattr(Runner, "run", stops_at_the_second)
    with pytest.raises(RuntimeError):
        exam.run(state, None)
    (x,) = report.build(state)["exams"]
    assert x["status"] == "unfinished" and x["results"] is None
    text = report.render(report.build(state))
    assert "考试未完成；暂无汇总分数。" in text and "未运行" in text


def test_comparison_table_deltas_partial_missing_and_no_baseline():
    start = {
        "exam": "x0002",
        "objects": [
            {"name": "baseline", "version": "v0", "hash": "h0"},
            {"name": "delivered", "version": "v1", "hash": "h1"},
            {"name": "delivered-without-model", "version": "v1", "hash": "h1", "model": False},
            {"name": "extra", "version": "v2", "hash": "h2"},
        ],
        "tasks": ["t1", "t2"],
        "settings": {"repeats": 1, "aggregate": "mean", "failure_score": 0},
    }
    exam_runs = [
        {"object": "baseline", "task": "t1", "repeat": 1, "attempt": 1, "area": "exam/x0002",
         "run": "r0001", "outcome": "scored", "score": 0.5},
        {"object": "baseline", "task": "t2", "repeat": 1, "attempt": 1, "area": "exam/x0002",
         "run": "r0002", "outcome": "scored", "score": 0.5},
        {"object": "delivered", "task": "t1", "repeat": 1, "attempt": 1, "area": "exam/x0002",
         "run": "r0003", "outcome": "scored", "score": 1.0},
        {"object": "delivered", "task": "t2", "repeat": 1, "attempt": 1, "area": "exam/x0002",
         "run": "r0004", "outcome": "no_score", "score": None},
        {"object": "delivered-without-model", "task": "t1", "repeat": 1, "attempt": 1,
         "area": "exam/x0002", "run": "r0005", "outcome": "scored", "score": 0.5},
        {"object": "delivered-without-model", "task": "t2", "repeat": 1, "attempt": 1,
         "area": "exam/x0002", "run": "r0006", "outcome": "scored", "score": 0.5},
        {"object": "extra", "task": "t1", "repeat": 1, "attempt": 1, "area": "exam/x0002",
         "run": "r0007", "outcome": "scored", "score": 0.25},
        {"object": "extra", "task": "t2", "repeat": 1, "attempt": 1, "area": "exam/x0002",
         "run": "r0008", "outcome": "scored", "score": 0.25},
    ]
    end = {
        "kind": "exam_finished",
        "data": {
            "results": {
                "baseline": {"aggregate": 0.5, "counted": 2, "no_score": 0, "without_valid_run": []},
                "delivered": {"aggregate": 0.5, "counted": 2, "no_score": 1, "without_valid_run": []},
                "delivered-without-model": {"aggregate": 0.5, "counted": 2, "no_score": 0, "without_valid_run": []},
                "extra": {"aggregate": 0.25, "counted": 2, "no_score": 0, "without_valid_run": []},
            }
        },
    }
    run_entries = {
        ("exam/x0002", "r0001"): {"data": {"run_result": {"seconds": 10.0}, "usage": None}},
        ("exam/x0002", "r0002"): {"data": {"run_result": {"seconds": 5.0}, "usage": None}},
        ("exam/x0002", "r0003"): {"data": {"run_result": {"seconds": 4.0},
                                           "usage": {"requests": 2, "total_tokens": 100}}},
        ("exam/x0002", "r0005"): {"data": {"run_result": {"seconds": 2.0},
                                           "usage": {"requests": 0, "total_tokens": 0}}},
    }
    comp = report.build_exam_comparison(start, exam_runs, end, run_entries)
    assert comp["baseline"] == "baseline"
    # Preferred order: delivered, baseline, delivered-without-model, extra
    assert [r["object"] for r in comp["rows"]] == [
        "delivered", "baseline", "delivered-without-model", "extra"
    ]
    by_obj = {r["object"]: r for r in comp["rows"]}
    # delivered had no_score=1 -> delta 0*
    assert by_obj["delivered"]["delta_text"] == "0*"
    assert by_obj["delivered"]["delta_approx"] is True
    assert by_obj["delivered"]["requests"] == 2 and by_obj["delivered"]["total_tokens"] == 100
    # baseline had usage=None -> usage_runs == 0 (None -> "—"), finished_runs == 2 (15s)
    assert by_obj["baseline"]["delta_text"] == "—"
    assert by_obj["baseline"]["usage_runs"] == 0 and by_obj["baseline"]["seconds"] == 15.0
    # delivered-without-model had usage dict with requests=0 -> usage_runs == 1 ("0")
    assert by_obj["delivered-without-model"]["delta_text"] == "0"
    assert by_obj["delivered-without-model"]["usage_runs"] == 1
    assert by_obj["delivered-without-model"]["requests"] == 0
    # extra scored 0.25 vs 0.5 -> -0.25
    assert by_obj["extra"]["delta_text"] == "-0.25"

    # Without baseline (compare = {}) -> baseline is None, all deltas "—"
    no_base_start = {**start, "objects": [{"name": "delivered", "version": "v1", "hash": "h1"}]}
    no_base_end = {"kind": "exam_finished", "data": {"results": {
        "delivered": {"aggregate": 1.0, "counted": 2, "no_score": 0, "without_valid_run": []}
    }}}
    comp_nb = report.build_exam_comparison(no_base_start, exam_runs[:2], no_base_end, run_entries)
    assert comp_nb["baseline"] is None
    assert comp_nb["rows"][0]["delta_text"] == "—"

    # Verify render outputs "最新考试：x0002" when 2 exams exist and "本次考试没有基线对象" when no baseline.
    fake_report = {
        "generated": "2026-12-07T00:00:00+00:00",
        "ledger": {"entries": 1, "problems": []},
        "materials_problems": [],
        "scenario": {
            "path": "/sc", "hash": "h", "record": 0, "split_hash": "sh", "split_record": 0,
            "practice_tasks": ["p1"], "exam_tasks": ["t1", "t2"],
            "solver_model": "m1", "developer_model": "m2",
            "solver_settings": {}, "limits": {}, "exam": {},
        },
        "exams": [
            {"exam": "x0001", "record": 1, "status": "finished",
             "objects": no_base_start["objects"], "tasks": ["t1", "t2"],
             "settings": start["settings"], "solver_settings": {},
             "scores": {}, "results": no_base_end["data"]["results"], "results_record": 2,
             "changed_since_start": [], "costs": {"delivered": {"runs": 0, "seconds": 0}},
             "request_params": {}, "comparison": comp_nb},
            {"exam": "x0002", "record": 3, "status": "finished",
             "objects": no_base_start["objects"], "tasks": ["t1", "t2"],
             "settings": start["settings"], "solver_settings": {},
             "scores": {}, "results": no_base_end["data"]["results"], "results_record": 4,
             "changed_since_start": [], "costs": {"delivered": {"runs": 0, "seconds": 0}},
             "request_params": {}, "comparison": comp_nb},
        ],
        "exams_refused": [],
        "costs": {
            "baseline": {"requests": 0, "total_tokens": 0, "records": []},
            "development": {"developer_agent": {"requests": 0, "total_tokens": 0, "records": []},
                            "runs": {"requests": 0, "total_tokens": 0, "records": []},
                            "total": {"requests": 0, "total_tokens": 0}},
            "delivery_trials": {"requests": 0, "total_tokens": 0, "records": []},
            "access_checks": {"requests": 0, "total_tokens": 0, "records": []},
        },
        "development": {
            "sessions": {"count": 0, "records": [], "seconds": 0},
            "baseline_runs": {"count": 0, "records": []},
            "runs": {"count": 0, "records": []},
            "runs_refused": {"count": 0, "records": []},
            "runs_aborted": {"count": 0, "records": []},
            "scorings": {"count": 0, "records": []},
            "environment_commands": {"count": 0, "records": []},
            "materials_added": {"count": 0, "records": []},
            "stops_requested": {"count": 0, "records": []},
            "invalid_checks_failed": {"count": 0, "records": []},
            "scenario_changes": [],
            "invalid_runs": [],
        },
        "delivery": {"designations": [], "checks": [], "delivered": None},
    }
    rendered = report.render(fake_report)
    assert "最新考试：x0002" in rendered
    assert "本次考试没有基线对象" in rendered
    assert "注：本次考试上游错误合计" not in rendered


def test_report_upstream_errors_conditional_summary_and_per_run_lines(open_stub_state, designate, make_harness):
    state = open_stub_state()
    designate(state, make_harness("correct"))
    delivery.check(state, None)
    exam.run(state, None)
    # Rewrite usage on one delivered run_finished ledger-derived report via build + render
    r = report.build(state)
    assert "注：本次考试上游错误合计" not in report.render(r)
    x = r["exams"][0]
    x["upstream_errors"] = {"delivered": 3, "general": 0}
    x["scores"]["delivered"]["e1"][0]["attempts"][0]["upstream_errors"] = 3
    x["scores"]["general"]["e1"][0]["attempts"][0]["upstream_errors"] = None
    rendered = report.render(r)
    assert "注：本次考试上游错误合计：delivered 3，general 0。" in rendered
    assert "delivered / e1 / 第 1 次 / 尝试 1：已得分（scored），分数 1.0，" in rendered
    assert "，上游错误 3" in rendered
    assert "，上游错误 —" in rendered
