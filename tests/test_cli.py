"""Step 5: the host-side command line takes a scenario and a state directory through
development, delivery check, exam and report."""
import json
import os
import shutil
import subprocess
import sys
import time
from pathlib import Path

import pytest

import harness_builder
from harness_builder import cli, display
from harness_builder.ledger import Ledger
from harness_builder.state import holder
from project_support import approved

HERE = Path(__file__).parent
SRC = str(Path(harness_builder.__file__).parent.parent)


@pytest.fixture
def host(stub_dir, tmp_path, stub_model, monkeypatch, capsys):
    """host(*args) -> (exit status, stdout, stderr) of one `hb-host` command on the stub."""
    monkeypatch.setenv("STUB_UPSTREAM_KEY", stub_model.key)
    monkeypatch.setenv("STUB_UPSTREAM_URL", stub_model.url)

    def host(*args):
        capsys.readouterr()
        code = cli.main(["--scenario", str(stub_dir), "--state", str(host.state),
                         *approved(stub_dir, args, host.state)])
        out = capsys.readouterr()
        return code, out.out, out.err
    host.state = tmp_path / "state"
    host.scenario = stub_dir
    return host


def test_whole_course_from_the_command_line(host, tmp_path):
    notes = tmp_path / "notes"
    notes.mkdir()
    (notes / "README.md").write_text("Answers are JSON objects.\n")
    assert host("exam")[0] == 1 and host("deliver")[0] == 1  # nothing delivered yet
    host.state = tmp_path / 'with-materials'
    (host.state / 'workspace').mkdir(parents=True)
    shutil.copy(HERE / 'stub_developer.py', host.state / 'workspace' / 'stub_developer.py')
    code, _, err = host("develop", "--sandbox", "local", "--materials", str(notes))
    log = json.loads((host.state / "workspace" / "dev-log.json").read_text())
    assert code == 0 and all(s["ok"] for s in log), err + json.dumps(
        [s for s in log if not s["ok"]], indent=1)[:3000]

    code, out, _ = host("--json", "status")
    status = json.loads(out)
    assert code == 0 and status["in_use"] is None
    assert status["development"]["runs"]["count"] == 3
    assert status["development"]["materials_added"]["count"] == 1
    code, _, err = host("add-material", str(notes))  # development has started
    assert code == 1 and "no longer accepted" in err
    assert status["delivery"]["delivered"] is None and status["exams"] == []

    code, out, _ = host("--json", "deliver")
    assert code == 0 and json.loads(out)["outcome"] == "passed"
    code, out, _ = host("--json", "exam")
    results = json.loads(out)["results"]
    assert code == 0 and results["delivered"]["aggregate"] == 1.0
    assert results["general"]["aggregate"] == 0.0
    code, _, err = host("exam")
    assert code == 1 and "already on record" in err

    code, out, err = host("report")
    assert code == 0 and "## 对比汇总" in out and "- delivered：1.0（共 6 次有效运行" in out and "report.md" in err
    assert (host.state / "report" / "report.json").is_file()
    code, out, _ = host("--json", "verify")
    assert code == 0 and json.loads(out) == {"ledger": [], "materials": [],
                                             "harness_versions": []}

    # after the exam nothing goes into this development any more
    for args in (("develop", "--sandbox", "local"), ("deliver",)):
        code, _, err = host(*args)
        assert code == 1 and "exam has been started" in err, args
    assert host("add-material", str(notes))[0] == 1
    ledger = Ledger(host.state / "ledger")
    assert len(ledger.entries("dev_session_started")) == 1
    assert len(ledger.entries("material_added")) == 1


def test_materials_are_given_before_development_only(host, tmp_path, edit_config):
    edit_config(lambda c: c["developer"].update(command=["true"]))
    notes = tmp_path / "notes"
    notes.mkdir()
    (notes / "a.md").write_text("first")
    for _ in range(2):
        assert host("develop", "--sandbox", "local", "--materials", str(notes))[0] == 0
    ledger = Ledger(host.state / "ledger")
    assert len(ledger.entries("material_added")) == 1
    assert len(ledger.entries("dev_session_finished")) == 2
    (notes / "a.md").write_text("changed")
    code, _, err = host("add-material", str(notes), "--note", "second thoughts")
    assert code == 1 and "no longer accepted" in err
    # a folder not given before is refused and no session is started for it
    code, _, err = host("develop", "--sandbox", "local", "--materials", str(notes))
    assert code == 1 and "no longer accepted" in err
    assert host("develop", "--sandbox", "local", "--materials", str(tmp_path / "nope"))[0] == 1
    assert len(ledger.entries("material_added")) == 1
    assert len(ledger.entries("dev_session_started")) == 2


def test_limits_are_shown_changed_and_recorded(host):
    code, out, _ = host("--json", "limits")
    assert code == 0 and json.loads(out)["run_seconds"] == 60
    code, out, _ = host("--json", "limits", "run_seconds=30", 'dev_budget={"total_tokens": 1000}',
                        "dev_seconds=null")
    changed = json.loads(out)
    assert code == 0 and changed["changed"] == {
        "run_seconds": {"before": 60, "after": 30},
        "dev_budget": {"before": None, "after": {"total_tokens": 1000}},
        "dev_seconds": {"before": 600, "after": None}}
    config = json.loads((host.scenario / "scenario.json").read_text())
    assert config["limits"]["run_seconds"] == 30 and config["limits"]["dev_seconds"] is None
    last = Ledger(host.state / "ledger").last("scenario")
    assert last["seq"] == changed["record"] and last["data"]["config"] == config

    before = (host.scenario / "scenario.json").read_text()
    for bad in ("run_seconds=0", "speed=3", "run_seconds", "run_seconds=soon",
                'run_budget={"dollars": 5}'):
        code, _, err = host("limits", bad)
        assert code == 1 and err, bad
    assert (host.scenario / "scenario.json").read_text() == before
    assert host("limits", "run_seconds=30")[0] == 0  # no change: nothing new on record
    assert len(Ledger(host.state / "ledger").entries("scenario")) == 2


def test_verify_reports_what_was_changed(host, tmp_path):
    f = tmp_path / "paper.txt"
    f.write_text("a paper")
    assert host("add-material", str(f))[0] == 0
    stored = host.state / "materials" / "0001-paper.txt" / "paper.txt"
    os.chmod(stored.parent, 0o755)
    os.chmod(stored, 0o644)
    stored.write_text("another paper")
    code, out, _ = host("--json", "verify")
    assert code == 1 and "0001-paper.txt: changed" in json.loads(out)["materials"][0]
    lines = (host.state / "ledger" / "ledger.jsonl").read_text().splitlines()
    (host.state / "ledger" / "ledger.jsonl").write_text("\n".join(lines[:-1]) + "\n")
    code, _, err = host("verify")
    assert code == 1 and "ledger" in err
    assert host("status")[0] == 1  # nothing works on a ledger that does not verify


def test_stop_ends_a_running_session(host, edit_config):
    assert host("stop")[0] == 1  # nothing is running
    edit_config(lambda c: c["developer"].update(command=["sleep", "60"]))
    env = dict(os.environ, PYTHONPATH=SRC)
    argv = [sys.executable, "-m", "harness_builder", "--scenario", str(host.scenario),
            "--state", str(host.state), *approved(host.scenario, ['develop', '--sandbox', 'local'])]
    p = subprocess.Popen(argv, env=env, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                         text=True)
    try:
        deadline = time.monotonic() + 30
        while ((holder(host.state) or {}).get('what') != 'development session'
               and p.poll() is None and time.monotonic() < deadline):
            time.sleep(0.1)
        assert holder(host.state) == {"what": "development session", "pid": p.pid}, \
            p.stderr.read() if p.poll() is not None else "not started"
        code, _, err = host("develop", "--sandbox", "local")
        assert code == 1 and "in use" in err  # one session at a time
        assert host("deliver")[0] == 1 and host("exam")[0] == 1
        assert host("stop")[0] == 0
        assert p.wait(timeout=30) == 1
    finally:
        if p.poll() is None:
            p.kill()
        err = p.stderr.read()
    assert "stopped" in err and holder(host.state) is None
    ledger = Ledger(host.state / "ledger")
    assert ledger.last("stop_requested")["data"]["pid"] == p.pid
    assert "KeyboardInterrupt" in ledger.last("dev_session_finished")["data"]["error"]
    assert ledger.verify() == []


def test_module_entry_and_usage_errors(host):
    p = subprocess.run([sys.executable, "-m", "harness_builder", "--help"],
                       env=dict(os.environ, PYTHONPATH=SRC), capture_output=True, text=True)
    assert p.returncode == 0 and "hb-host" in p.stdout and "develop" in p.stdout
    with pytest.raises(SystemExit) as e:
        cli.main(["--scenario", "x", "--state", "y", "no-such-command"])
    assert e.value.code == 2
    assert cli.main(["--scenario", str(host.scenario / "nope"), "--state", str(host.state),
                     "status"]) == 1
    # the state directory may not be inside the scenario directory
    assert cli.main(["--scenario", str(host.scenario), "--state",
                     str(host.scenario / "state"), "status"]) == 1


def test_scenario_and_state_given_through_links(host, tmp_path, edit_config):
    """Explicit --scenario and --state are used as their real paths, as in a project."""
    edit_config(lambda c: c["developer"].update(command=["true"]))
    # Like the generic score.py: refuse a product or output folder reached through a link.
    score = host.scenario / "score.py"
    score.write_text('import os, sys\nif any(os.path.realpath(os.environ[k]) != os.environ[k] '
                     'for k in ("HB_PRODUCT", "HB_OUT")):\n    sys.exit("not a real path")\n'
                     + score.read_text())
    links = tmp_path / "links"
    links.mkdir()
    (links / "scenario").symlink_to(host.scenario)
    (links / "data").symlink_to(tmp_path)  # the state does not exist yet
    code = cli.main(["--scenario", str(links / "scenario"), "--state", str(links / "data/state"),
                     *approved(host.scenario, ['baseline', '--task', 'p1'])])
    assert code == 0 and host.state.is_dir()
    ledger = Ledger(host.state / "ledger")
    assert ledger.last('evaluation_frozen')['data']['source'] == str(host.scenario.resolve())
    assert ledger.last('scenario')['data']['path'] == str(host.state / 'frozen/scenario')
    run = ledger.last("run_finished")["data"]
    assert run["score_result"]["exit_code"] == 0


def test_duration_formatting_and_limits_plain_text(host):
    assert display.duration_text(0) == "0s"
    assert display.duration_text(12.5) == "12.5s"
    assert display.duration_text(60) == "60s"
    assert display.duration_text(61) == "1m"
    assert display.duration_text(3600) == "1h 0m"
    assert display.duration_text(5400) == "1h 30m"
    assert display.duration_text(None) == "-"
    assert display.duration_text(None, none_text="unlimited") == "unlimited"

    code, out, _ = host("limits")
    assert code == 0
    assert "run_seconds:    60s" in out
    assert "dev_seconds:    10m" in out
    assert "dev_budget:     unlimited" in out
    assert all(len(line) <= 100 for line in out.splitlines())

    code, out, _ = host("limits", "dev_seconds=5400", "parallel_runs=3")
    assert code == 0
    assert "dev_seconds: 10m -> 1h 30m" in out
    assert "parallel_runs: 2 -> 3" in out
    assert "recorded: #" in out
    assert all(len(line) <= 100 for line in out.splitlines())

    code, out, _ = host("limits", "parallel_runs=3")
    assert code == 0 and out.splitlines()[0] == "no changes"
    assert all(len(line) <= 100 for line in out.splitlines())


def test_status_plain_text_fresh_baseline_and_problems(host, tmp_path):
    code, out, _ = host("status")
    lines = out.splitlines()
    assert code == 0 and len(lines) <= 25
    assert all(len(line) <= 100 for line in lines)
    assert 'Not started' in out and not host.state.exists()

    f = tmp_path / "note.txt"
    f.write_text("hello")
    code, mat_out, _ = host("add-material", str(f), "--note", "first note")
    assert code == 0 and "material 0001-note.txt:" in mat_out and "note:     first note" in mat_out
    assert all(len(line) <= 100 for line in mat_out.splitlines())
    assert host("baseline", "--task", "p1")[0] == 0
    code, out, _ = host("status")
    lines = out.splitlines()
    assert code == 0 and len(lines) <= 25
    assert all(len(line) <= 100 for line in lines)
    assert "0 run(s) (1 baseline)" in out
    assert "in use:      no" in out
    assert "0 session(s), time 0s / 10m, requests 0 / unlimited" in out
    assert "1 version(s) saved, last designated: none" in out
    assert "delivery:    none" in out
    assert "exams:       none" in out

    stored = host.state / "materials" / "0001-note.txt" / "note.txt"
    os.chmod(stored.parent, 0o755)
    os.chmod(stored, 0o644)
    stored.write_text("tampered")
    code, prob_out, _ = host("status")
    prob_lines = prob_out.splitlines()
    assert code == 0 and prob_lines[0].startswith("PROBLEM materials:")
    assert len(prob_lines) <= 25 and all(len(line) <= 100 for line in prob_lines)

    code, ver_out, _ = host("verify")
    assert code == 1 and ver_out.startswith("PROBLEM materials:")
    assert all(len(line) <= 100 for line in ver_out.splitlines())

    from harness_builder import display
    sample = {
        "ledger": {"problems": []},
        "materials_problems": [],
        "development": {
            "sessions": {"count": 1, "seconds": 10},
            "runs": {"count": 10},
            "baseline_runs": {"count": 1},
            "invalid_runs": [
                {"run": "dev/runs/r0002", "task": "p1", "reason": "no model requests recorded"},
                {"run": "dev/runs/r0003", "task": "p1", "reason": "no model requests recorded"},
            ],
        },
        "scenario": {"limits": {"dev_seconds": 600, "dev_budget": {"requests": 100}}},
        "costs": {"development": {"total": {"requests": 5}}},
        "delivery": {"designations": [], "checks": [], "delivered": None},
        "exams": [],
        "exams_refused": [],
    }
    st_invalid = display.status_text(sample, in_use=None, versions=2, state_root=tmp_path)
    assert "10 run(s) (1 baseline), 2 invalid, 2 version(s) saved" in st_invalid
    assert all(len(line) <= 100 for line in st_invalid.splitlines())
    sample["development"]["invalid_runs"] = []
    st_clean = display.status_text(sample, in_use=None, versions=2, state_root=tmp_path)
    assert "10 run(s) (1 baseline), 2 version(s) saved" in st_clean
    assert "invalid" not in st_clean


def test_plain_text_course_and_json_parity(host, tmp_path):
    notes = tmp_path / "notes"
    notes.mkdir()
    (notes / "README.md").write_text("Answers are JSON objects.\n")
    (host.state / "workspace").mkdir(parents=True)
    shutil.copy(HERE / "stub_developer.py", host.state / "workspace" / "stub_developer.py")

    code, dev_out, _ = host("develop", "--sandbox", "local", "--materials", str(notes))
    assert code == 0 and "session s0001 (local):" in dev_out and "exit=0" in dev_out
    assert str(host.state / "sessions" / "s0001") in dev_out
    assert all(len(line) <= 100 for line in dev_out.splitlines())

    code, deliv_out, _ = host("deliver")
    assert code == 0 and "deliver v1: passed" in deliv_out and "hash:" in deliv_out
    assert all(len(line) <= 100 for line in deliv_out.splitlines())

    code, exam_out, _ = host("exam")
    assert code == 0 and "exam x0001 (finished):" in exam_out
    assert "delivered: agg" in exam_out and "counted=6, no_score=0, empty=0" in exam_out
    assert "report: hb-host report" in exam_out
    assert all(len(line) <= 100 for line in exam_out.splitlines())

    code, st_out, _ = host("status")
    st_lines = st_out.splitlines()
    assert code == 0 and len(st_lines) <= 25
    assert all(len(line) <= 100 for line in st_lines)
    assert "last designated: v1" in st_out
    assert "accepted: v1" in st_out
    assert "exam x0001 (finished):" in st_out

    code, ver_out, _ = host("verify")
    assert code == 0 and ver_out.strip() == "ok: ledger, materials, and harness versions verified"

    code, st_json, _ = host("--json", "status")
    assert code == 0 and json.loads(st_json)["delivery"]["delivered"]["version"] == "v1"
    code, ver_json, _ = host("--json", "verify")
    assert code == 0 and json.loads(ver_json) == {"ledger": [], "materials": [],
                                                  "harness_versions": []}


def test_deliver_failure_and_exam_close_plain_text(host, edit_config):
    edit_config(lambda c: c["developer"].update(command=["true"]))
    assert host("develop", "--sandbox", "local")[0] == 0
    bad = host.state / "bad_harness"
    bad.mkdir()
    (bad / "start").write_text("#!/bin/sh\nexit 0\n")
    (bad / "start").chmod(0o755)
    from harness_builder.state import open_state
    from harness_builder import scenario as sc
    st = open_state(host.state, sc.load(host.scenario))
    meta = st.repo.save(bad, note="missing manifest")
    st.ledger.append("delivery_designated", version=meta["version"], hash=meta["hash"])

    code, out, _ = host("deliver")
    assert code == 1
    assert f"deliver {meta['version']}: failed" in out
    assert "reason:" in out and "MANIFEST.md" in out
    assert "records: none (failed before trial)" in out
    assert all(len(line) <= 100 for line in out.splitlines())

    (bad / "MANIFEST.md").write_text("notes\n")
    (bad / "start").write_text("#!/bin/sh\nexit 2\n")
    meta2 = st.repo.save(bad, note="broken start")
    st.ledger.append("delivery_designated", version=meta2["version"], hash=meta2["hash"])
    code, out, _ = host("deliver")
    assert code == 1
    assert f"deliver {meta2['version']}: failed" in out
    assert str(host.state / "dev" / "trial" / "runs") in out
    assert all(len(line) <= 100 for line in out.splitlines())

    # Test exam --close formatting directly via display.exam_text
    closed = display.exam_text(
        {
            "exam": "x0001",
            "results": {
                "delivered": {"aggregate": 0.5, "counted": 2, "no_score": 1,
                              "without_valid_run": [{"task": "e1", "repeat": 2}]}
            },
            "changed_since_start": ["delivered"],
        },
        closed=True,
    )
    assert "exam x0001 (closed):" in closed
    assert "delivered: aggregate=0.5, counted=2, no_score=1, empty=1" in closed
    assert "warning: changed since start: delivered" in closed
    assert "report: hb-host report" in closed
    assert all(len(line) <= 100 for line in closed.splitlines())
