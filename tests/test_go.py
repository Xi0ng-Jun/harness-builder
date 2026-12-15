"""Tests for unattended `hb-host go`, resume semantics, `--until`/`--exam`, and `--detach`."""
from __future__ import annotations

import json
import os
import shutil
import signal
import subprocess
import sys
import time
from pathlib import Path

import pytest

import harness_builder
from harness_builder import baseline, cli, display, exam, go
from harness_builder.ledger import Ledger
from harness_builder.state import exclusive, holder, open_state
from harness_builder import scenario as sc
from project_support import approved

HERE = Path(__file__).parent
SRC = str(Path(harness_builder.__file__).parent.parent)


@pytest.fixture
def host(stub_dir, tmp_path, stub_model, monkeypatch, capsys):
    """host(*args) -> (exit status, stdout, stderr) of one `hb-host` command on the stub."""
    (stub_dir / "harness" / "settings.json").write_text(
        json.dumps({"answer": "wrong", "model_calls": 1})
    )
    monkeypatch.setenv("STUB_UPSTREAM_KEY", stub_model.key)
    monkeypatch.setenv("STUB_UPSTREAM_URL", stub_model.url)

    def run_host(*args):
        capsys.readouterr()
        code = cli.main(["--scenario", str(stub_dir), "--state", str(run_host.state),
                         *approved(stub_dir, args, run_host.state)])
        out = capsys.readouterr()
        return code, out.out, out.err

    run_host.state = tmp_path / "state"
    run_host.scenario = stub_dir
    return run_host


def _write_dev_script(path: Path, body: str) -> Path:
    path.write_text(f"#!{sys.executable}\n{body}", encoding="utf-8")
    path.chmod(0o755)
    return path


def _set_dev_script(edit_config, script_path: Path) -> None:
    edit_config(lambda c: c["developer"].update(command=[sys.executable, str(script_path)]))


def test_until_and_exam_are_mutually_exclusive(host):
    with pytest.raises(SystemExit) as exc:
        cli.main(["--scenario", str(host.scenario), "--state", str(host.state),
                  "go", "--until", "deliver", "--exam"])
    assert exc.value.code == 2

    with pytest.raises(SystemExit) as exc2:
        cli.main(["--scenario", str(host.scenario), "--state", str(host.state),
                  "go", "--until", "bogus"])
    assert exc2.value.code == 2


def test_full_pipeline_go_exam_sandbox_local(host, tmp_path):
    notes = tmp_path / "notes"
    notes.mkdir()
    (notes / "README.md").write_text("Answers are JSON objects.\n")
    (host.state / "workspace").mkdir(parents=True)
    shutil.copy(HERE / "stub_developer.py", host.state / "workspace" / "stub_developer.py")

    code, out, _ = host("--json", "go", "--exam", "--sandbox", "local",
                        "--materials", str(notes))
    assert code == 0
    res = json.loads(out)
    assert res["target"] == "exam"
    assert res["reached"] is True
    assert res["stopped_at"] is None
    assert [s["step"] for s in res["steps"]] == ["check", "baseline", "develop", "deliver", "exam"]
    assert all(not s["skipped"] for s in res["steps"])
    # --sandbox local must pass sandbox=None to check.run (no sandbox step in check).
    chk_steps = [s["step"] for s in res["steps"][0]["result"]["steps"]]
    assert "sandbox" not in chk_steps
    assert res["steps"][4]["result"]["results"]["delivered"]["aggregate"] == 1.0
    assert Path(res["report"]["json"]).is_file()
    assert Path(res["report"]["text"]).is_file()
    assert Ledger(host.state / "ledger").verify() == []
    assert holder(host.state, go.GO_LOCK) is None
    assert holder(host.state) is None

    rendered = display.go_text(res, host.state)
    assert "go (target=exam): done" in rendered
    assert all(len(line) <= 100 for line in rendered.splitlines())


def test_default_stops_before_exam_and_until_stages(host, tmp_path, edit_config):
    _set_dev_script(edit_config, tmp_path / 'dev_deliver.py')
    # 1. --until baseline stops after baseline without starting development.
    code, out, _ = host("--json", "go", "--until", "baseline", "--sandbox", "local")
    assert code == 0
    res = json.loads(out)
    assert res["target"] == "baseline" and res["reached"] is True
    assert [s["step"] for s in res["steps"]] == ["check", "baseline"]
    ledger = Ledger(host.state / "ledger")
    assert ledger.last("dev_session_started") is None
    assert ledger.last("exam_started") is None
    assert (host.state / "report" / "report.md").is_file()

    # 2. --until develop runs dev until delivery_designated, skips delivery.check.
    script = _write_dev_script(
        tmp_path / "dev_deliver.py",
        """import json, os, subprocess, urllib.request
body = json.dumps({"model": os.environ["HB_MODEL"], "max_tokens": 8,
                   "messages": [{"role": "user", "content": "hi"}]}).encode()
req = urllib.request.Request(os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages",
                             data=body, headers={"content-type": "application/json",
                                                 "x-api-key": os.environ["HB_MODEL_KEY"]})
urllib.request.urlopen(req, timeout=10).read()
ws = os.environ["HB_WORKSPACE"]
with open(os.path.join(ws, "harness", "settings.json"), "w") as f:
    json.dump({"answer": "correct", "model_calls": 1}, f)
with open(os.path.join(ws, "harness", "MANIFEST.md"), "a") as f:
    f.write("- updated\\n")
subprocess.check_call(["hb", "deliver"])
""",
    )
    _set_dev_script(edit_config, script)
    code, out, _ = host("--json", "go", "--until", "develop", "--sandbox", "local")
    assert code == 0
    res = json.loads(out)
    assert res["target"] == "develop" and res["reached"] is True
    assert [s["step"] for s in res["steps"]] == ["check", "baseline", "develop"]
    assert res["steps"][0]["skipped"] is True and res["steps"][1]["skipped"] is False
    assert ledger.last("delivery_designated") is not None
    assert ledger.last("delivery_checked") is None

    # 3. Default go (target="deliver") runs delivery.check, skips exam (and skips baseline now
    #    that dev_session_started is on record).
    code, out, _ = host("--json", "go", "--sandbox", "local")
    assert code == 0
    res = json.loads(out)
    assert res["target"] == "deliver" and res["reached"] is True
    assert res["steps"][1]["skipped"] is True
    assert res["steps"][3]["step"] == "deliver" and not res["steps"][3]["skipped"]
    assert res["steps"][3]["result"]["outcome"] == "passed"
    assert ledger.last("exam_started") is None


def test_until_develop_exits_1_when_exhausted_without_designation(host, tmp_path, edit_config):
    edit_config(lambda c: c["limits"].update(dev_budget={"requests": 1}))
    script = _write_dev_script(
        tmp_path / "dev_no_deliver.py",
        """import json, os, urllib.request
body = json.dumps({"model": os.environ["HB_MODEL"], "max_tokens": 8,
                   "messages": [{"role": "user", "content": "hi"}]}).encode()
req = urllib.request.Request(os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages",
                             data=body, headers={"content-type": "application/json",
                                                 "x-api-key": os.environ["HB_MODEL_KEY"]})
urllib.request.urlopen(req, timeout=10).read()
""",
    )
    _set_dev_script(edit_config, script)
    code, out, _ = host("--json", "go", "--until", "develop", "--sandbox", "local")
    assert code == 1
    res = json.loads(out)
    assert res["reached"] is False
    assert res["stopped_at"] == "develop"
    assert "budget" in res["reason"]
    assert (host.state / "report" / "report.json").is_file()


def test_auto_relaunch_and_tight_loop_and_unbounded_guards(host, tmp_path, edit_config):
    counter = tmp_path / "count.txt"
    counter.write_text("0")
    # Session 1 exits 0 without delivering; Session 2 exits 2 with requests > 0;
    # Session 3 updates harness & delivers.
    script = _write_dev_script(
        tmp_path / "dev_multi.py",
        f"""import json, os, subprocess, sys, urllib.request
from pathlib import Path
cfile = Path({str(counter)!r})
n = int(cfile.read_text()) + 1
cfile.write_text(str(n))
body = json.dumps({{"model": os.environ["HB_MODEL"], "max_tokens": 8,
                   "messages": [{{"role": "user", "content": "hi"}}]}}).encode()
req = urllib.request.Request(os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages",
                             data=body, headers={{"content-type": "application/json",
                                                 "x-api-key": os.environ["HB_MODEL_KEY"]}})
urllib.request.urlopen(req, timeout=10).read()
if n == 1:
    sys.exit(0)
if n == 2:
    sys.exit(2)
ws = os.environ["HB_WORKSPACE"]
with open(os.path.join(ws, "harness", "settings.json"), "w") as f:
    json.dump({{"answer": "correct", "model_calls": 1}}, f)
with open(os.path.join(ws, "harness", "MANIFEST.md"), "a") as f:
    f.write("- delivered on attempt 3\\n")
subprocess.check_call(["hb", "deliver"])
""",
    )
    _set_dev_script(edit_config, script)
    code, out, _ = host("--json", "go", "--sandbox", "local")
    assert code == 0
    res = json.loads(out)
    assert res["reached"] is True
    assert len(res["steps"][2]["result"]["sessions"]) == 3
    assert res["steps"][3]["result"]["outcome"] == "passed"


def test_tight_loop_zero_requests_timed_out_and_unbounded_guards(host, tmp_path, edit_config):
    # 1. Zero requests exits immediately without relaunch.
    zero_script = _write_dev_script(tmp_path / "dev_zero.py", "import sys\nsys.exit(0)\n")
    _set_dev_script(edit_config, zero_script)
    code, out, _ = host("--json", "go", "--sandbox", "local")
    assert code == 1
    res = json.loads(out)
    assert res["stopped_at"] == "develop" and "zero model requests" in res["reason"]
    assert len(res["steps"][2]["result"]["sessions"]) == 1

    # 2. Unbounded config (dev_seconds=None, dev_budget=None) refuses before starting session.
    host.state = tmp_path / 'unbounded'
    edit_config(lambda c: c["limits"].update(dev_seconds=None, dev_budget=None))
    code, out, _ = host("--json", "go", "--sandbox", "local")
    assert code == 1
    res = json.loads(out)
    assert res["stopped_at"] == "develop" and "neither" in res["reason"]
    assert res["steps"][2]["skipped"] is True

    # 3. Timed-out session stops immediately without relaunch.
    host.state = tmp_path / 'timeout'
    edit_config(lambda c: c["limits"].update(dev_seconds=0.3, dev_budget=None))
    sleep_script = _write_dev_script(tmp_path / "dev_sleep.py", "import time\ntime.sleep(5)\n")
    _set_dev_script(edit_config, sleep_script)
    code, out, _ = host("--json", "go", "--sandbox", "local")
    assert code == 1
    res = json.loads(out)
    assert res["stopped_at"] == "develop" and "timed out" in res["reason"]
    assert len(res["steps"][2]["result"]["sessions"]) == 1


def test_delivery_failure_loops_back_and_ignores_stale_designation(host, tmp_path, edit_config):
    counter = tmp_path / "trial_loop.txt"
    counter.write_text("0")
    # Session 1: delivers broken harness (no MANIFEST -> fails delivery check).
    # Session 2: makes 1 model request and exits WITHOUT calling hb deliver.
    #            Must NOT re-check stale v1! Must relaunch Session 3.
    # Session 3: adds MANIFEST + correct settings, calls hb deliver -> passes!
    script = _write_dev_script(
        tmp_path / "dev_trial_loop.py",
        f"""import json, os, subprocess, urllib.request
from pathlib import Path
cfile = Path({str(counter)!r})
n = int(cfile.read_text()) + 1
cfile.write_text(str(n))
body = json.dumps({{"model": os.environ["HB_MODEL"], "max_tokens": 8,
                   "messages": [{{"role": "user", "content": "hi"}}]}}).encode()
req = urllib.request.Request(os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages",
                             data=body, headers={{"content-type": "application/json",
                                                 "x-api-key": os.environ["HB_MODEL_KEY"]}})
urllib.request.urlopen(req, timeout=10).read()
ws = os.environ["HB_WORKSPACE"]
if n == 1:
    with open(os.path.join(ws, "harness", "MANIFEST.md"), "w") as f:
        f.write("")  # empty manifest fails delivery check
    subprocess.check_call(["hb", "deliver"])
elif n == 3:
    with open(os.path.join(ws, "harness", "settings.json"), "w") as f:
        json.dump({{"answer": "correct", "model_calls": 1}}, f)
    with open(os.path.join(ws, "harness", "MANIFEST.md"), "w") as f:
        f.write("fixed manifest\\n")
    subprocess.check_call(["hb", "deliver"])
""",
    )
    _set_dev_script(edit_config, script)
    code, out, _ = host("--json", "go", "--sandbox", "local")
    assert code == 0
    res = json.loads(out)
    assert res["reached"] is True
    assert len(res["steps"][2]["result"]["sessions"]) == 3
    ledger = Ledger(host.state / "ledger")
    checked = ledger.entries("delivery_checked")
    assert [c["data"]["outcome"] for c in checked] == ["failed", "passed"]
    assert checked[0]["data"]["version"] == "v1"
    assert checked[1]["data"]["version"] == "v2"


def test_delivery_invalid_rerun_cap(host, tmp_path, edit_config):
    # Force invalid only for delivery trial runs (dev/trial).
    (host.scenario / "invalid.py").write_text(
        'import os, sys\n'
        'if "/dev/trial/" in os.environ["HB_RUN"]:\n'
        '    print("forced trial invalid")\n'
        '    sys.exit(10)\n'
    )
    edit_config(lambda c: c["exam"].update(invalid_reruns=1))
    script = _write_dev_script(
        tmp_path / "dev_ok.py",
        """import json, os, subprocess, urllib.request
body = json.dumps({"model": os.environ["HB_MODEL"], "max_tokens": 8,
                   "messages": [{"role": "user", "content": "hi"}]}).encode()
req = urllib.request.Request(os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages",
                             data=body, headers={"content-type": "application/json",
                                                 "x-api-key": os.environ["HB_MODEL_KEY"]})
urllib.request.urlopen(req, timeout=10).read()
ws = os.environ["HB_WORKSPACE"]
with open(os.path.join(ws, "harness", "MANIFEST.md"), "a") as f:
    f.write("- ready\\n")
subprocess.check_call(["hb", "deliver"])
""",
    )
    _set_dev_script(edit_config, script)
    code, out, _ = host("--json", "go", "--sandbox", "local")
    assert code == 1
    res = json.loads(out)
    assert res["stopped_at"] == "deliver" and "invalid" in res["reason"]
    # 1 initial try + 1 invalid_reruns = 2 delivery_checked entries.
    assert len(Ledger(host.state / "ledger").entries("delivery_checked")) == 2
    assert host('--json', 'go', '--sandbox', 'local')[0] == 1
    assert len(Ledger(host.state / 'ledger').entries('delivery_checked')) == 2
    rendered = display.go_text(res, host.state)
    assert "FAILED" in rendered and "stopped at: deliver" in rendered
    assert all(len(line) <= 100 for line in rendered.splitlines())


def test_delivery_invalid_retries_and_passes(host, tmp_path, edit_config):
    marker = tmp_path / "trial_once.flag"
    (host.scenario / "invalid.py").write_text(
        f'import os, sys\nfrom pathlib import Path\n'
        f'm = Path({str(marker)!r})\n'
        'if "/dev/trial/" in os.environ["HB_RUN"] and not m.exists():\n'
        '    m.write_text("1")\n'
        '    print("transient trial invalid")\n'
        '    sys.exit(10)\n'
    )
    edit_config(lambda c: c["exam"].update(invalid_reruns=1))
    script = _write_dev_script(
        tmp_path / "dev_pass.py",
        """import json, os, subprocess, urllib.request
body = json.dumps({"model": os.environ["HB_MODEL"], "max_tokens": 8,
                   "messages": [{"role": "user", "content": "hi"}]}).encode()
req = urllib.request.Request(os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages",
                             data=body, headers={"content-type": "application/json",
                                                 "x-api-key": os.environ["HB_MODEL_KEY"]})
urllib.request.urlopen(req, timeout=10).read()
ws = os.environ["HB_WORKSPACE"]
with open(os.path.join(ws, "harness", "MANIFEST.md"), "a") as f:
    f.write("- ready\\n")
subprocess.check_call(["hb", "deliver"])
""",
    )
    _set_dev_script(edit_config, script)
    code, out, _ = host("--json", "go", "--sandbox", "local")
    assert code == 0
    res = json.loads(out)
    assert res["reached"] is True
    assert [c["data"]["outcome"] for c in Ledger(host.state / "ledger").entries("delivery_checked")] == [
        "invalid", "passed"
    ]


def test_ledger_resume_pending_delivery_open_exam_and_exam_once_only(
    host, tmp_path, edit_config, make_harness, designate
):
    # Allow uses = 2 in config to prove go --exam still runs exam at most once!
    edit_config(lambda c: c["exam"].update(uses=2))
    edit_config(lambda c: c["developer"].update(command=["true"]))
    state = open_state(host.state, sc.load(host.scenario))

    # Simulate check failed once, then check succeeded, baseline done, dev started + designated.
    from harness_builder.gateway import Gateway
    gw = Gateway.from_scenario(state.scenario, log_path=state.root / "model-requests.jsonl")
    # Pre-run check & baseline via go --until baseline
    code, _, _ = host("go", "--until", "baseline", "--sandbox", "local")
    assert code == 0

    # Designate v1 directly without running delivery.check yet (pending designation).
    good = make_harness("correct", model_calls=1)
    (good / "MANIFEST.md").write_text("manual v1\n")
    designate(state, good)

    # Now go (default) must skip check and develop, and run deliver directly!
    # Baseline is called (since dev_session_started is not set) and skips already-done slots.
    before_base = len(Ledger(host.state / "ledger").entries("baseline_run"))
    code, out, _ = host("--json", "go", "--sandbox", "local")
    assert code == 0
    res = json.loads(out)
    assert [s["step"] for s in res["steps"]] == ["check", "baseline", "develop", "deliver"]
    assert res["steps"][0]["skipped"] is True
    assert res["steps"][1]["skipped"] is False
    assert len(Ledger(host.state / "ledger").entries("baseline_run")) == before_base
    assert res["steps"][2]["skipped"] is True
    assert res["steps"][3]["skipped"] is False
    assert res["steps"][3]["result"]["outcome"] == "passed"

    # Simulate an interrupted open exam sitting (1 exam_run, no exam_finished).
    state = open_state(host.state, sc.load(host.scenario))
    start = {
        "exam": "x0001",
        "objects": [{"name": "delivered", "version": "v1",
                     "hash": state.repo.versions()[-1]["hash"]}],
        "tasks": list(state.scenario.exam),
        "settings": state.scenario.config["exam"],
        "limits": state.scenario.limits,
        "solver_model": state.scenario.models["solver"],
        "solver_settings": dict(state.scenario.solver_settings),
        "scenario_hash": state.ledger.last("scenario")["data"]["hash"],
    }
    state.ledger.append("exam_started", **start)

    # Default go (target != "exam") skips exam and prints note to stderr, exits 0.
    code, out, err = host("--json", "go", "--sandbox", "local")
    assert code == 0
    assert "hb-host go --exam" in err and "hb-host exam --close" in err
    res = json.loads(out)
    assert res["steps"][-1] == {"step": "exam", "skipped": True,
                                "result": {"exam": "x0001", "status": "unfinished"}}

    # go --exam continues the open sitting (exam_continued) and finishes it.
    code, out, _ = host("--json", "go", "--exam", "--sandbox", "local")
    assert code == 0
    res = json.loads(out)
    assert res["steps"][-1]["step"] == "exam" and res["steps"][-1]["skipped"] is False
    assert Ledger(host.state / "ledger").last("exam_continued") is not None

    # Second go --exam must skip exam without creating exam_refused (even with uses=2!).
    code, out, _ = host("--json", "go", "--exam", "--sandbox", "local")
    assert code == 0
    res = json.loads(out)
    assert res["steps"][-1]["step"] == "exam" and res["steps"][-1]["skipped"] is True
    ledger = Ledger(host.state / "ledger")
    assert len(exam.sittings(ledger)) == 1
    assert ledger.entries("exam_refused") == []


def test_baseline_without_valid_run_warns_and_continues(host, edit_config):
    (host.scenario / "invalid.py").write_text(
        'import os, sys\n'
        'if "/dev/runs/" in os.environ["HB_RUN"]:\n'
        '    print("always invalid")\n'
        '    sys.exit(10)\n'
    )
    edit_config(lambda c: c["exam"].update(invalid_reruns=0))
    code, out, err = host("--json", "go", "--until", "baseline", "--sandbox", "local")
    assert code == 0
    assert "warning: baseline left without valid run" in err
    res = json.loads(out)
    assert len(res["steps"][1]["result"]["without_valid_run"]) == 3


def test_check_failure_stops_go_and_writes_report(host):
    (host.scenario / "enter.py").write_text("import sys\nsys.exit(3)\n")
    code, out, _ = host("--json", "go", "--sandbox", "local")
    assert code == 1
    res = json.loads(out)
    assert res["reached"] is False and res["stopped_at"] == "check"
    assert Path(res["report"]["text"]).is_file()


def test_go_and_detach_do_not_reuse_stale_setup_to_bypass_preflight(tmp_path, monkeypatch, capsys):
    from tests.test_project_setup import SITE, fill, make_runtime, make_task
    from harness_builder import runtime

    monkeypatch.setenv("HOME", str(tmp_path / "home"))
    monkeypatch.delenv("HB_SITE", raising=False)
    monkeypatch.setenv("DOCKER_HOST", f"unix://{tmp_path / 'no-docker.sock'}")
    monkeypatch.setenv("HB_UPSTREAM_KEY", "k")
    monkeypatch.chdir(tmp_path)
    site = tmp_path / "site.toml"
    site.write_text(SITE)
    assert cli.main(["--site", str(site), "new", "study"]) == 0
    root = tmp_path / "study"
    monkeypatch.chdir(root)
    for name in runtime.BUILT_IN:
        make_runtime(root / "runtimes" / name, name)
    fill(root / "project.toml")
    make_task(root / "tasks", "example-practice", "practice")
    make_task(root / "tasks", "example-exam", "exam")
    assert cli.main(["--site", str(site), "setup"]) == 0
    capsys.readouterr()

    # The current sources fail preflight even though an old setup directory exists.
    cfg = root / "project.toml"
    cfg.write_text(cfg.read_text().replace("score_seconds = 1800", "score_seconds = 900"))
    for extra in ([], ["--detach"]):
        assert cli.main(["--site", str(site), "go", "--sandbox", "local", *extra]) == 1
        assert 'IMAGE_NOT_PINNED' in capsys.readouterr().err
        assert not (root / "state" / "go.log").exists()


def test_busy_and_sigterm_handling(host, tmp_path, edit_config):
    state = open_state(host.state, sc.load(host.scenario))
    # Concurrent standalone busy.lock makes go and go --detach refuse immediately with Busy.
    with exclusive(state.root, "development session"):
        code, _, err = host("go", "--sandbox", "local")
        assert code == 1 and "in use" in err
        code, _, err = host("go", "--detach", "--sandbox", "local")
        assert code == 1 and "in use" in err

    # SIGTERM during go.run propagates KeyboardInterrupt, restores handler, skips report.write.
    prev = signal.getsignal(signal.SIGTERM)
    script = _write_dev_script(
        tmp_path / "dev_term.py",
        f"""import os, signal
os.kill({os.getpid()}, signal.SIGTERM)
""",
    )
    _set_dev_script(edit_config, script)
    code, _, err = host("go", "--sandbox", "local")
    assert code == 1 and "stopped" in err
    assert signal.getsignal(signal.SIGTERM) is prev
    assert not (host.state / "report" / "report.md").exists()
    assert holder(host.state, go.GO_LOCK) is None
    assert holder(host.state) is None


def _wait_for_process_exit(pid: int, timeout: float = 15.0) -> bool:
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            waited, _ = os.waitpid(pid, os.WNOHANG)
            if waited == pid:
                return True
        except ChildProcessError:
            return True
        try:
            os.kill(pid, 0)
        except OSError:
            return True
        time.sleep(0.05)
    return False


def test_detach_status_and_stop_during_dev_session(host, edit_config, monkeypatch):
    # Pre-complete check and baseline so detached go enters sleep dev session quickly.
    edit_config(lambda c: c["developer"].update(command=["sleep", "60"]))
    assert host("go", "--until", "baseline", "--sandbox", "local")[0] == 0
    monkeypatch.chdir(host.state.parent)

    code, out, err = host("--json", "go", "--detach", "--sandbox", "local")
    assert code == 0, err
    info = json.loads(out)
    pid = info["pid"]
    try:
        assert info["detached"] is True and info["target"] == "deliver"
        assert Path(info["log"]) == host.state / "go.log"
        detach_rendered = display.go_detach_text(info)
        assert f"pid {pid}" in detach_rendered
        assert all(len(line) <= 100 for line in detach_rendered.splitlines())

        # Wait until dev session inside detached go acquires busy.lock.
        deadline = time.monotonic() + 15.0
        while (holder(host.state) or {}).get('what') != 'development session' and time.monotonic() < deadline:
            time.sleep(0.05)
        assert holder(host.state, go.GO_LOCK) == {"what": "go", "pid": pid}
        assert holder(host.state) == {"what": "development session", "pid": pid}

        # Second go --detach refuses while go.lock is held.
        c2, _, err2 = host("go", "--detach", "--sandbox", "local")
        assert c2 == 1 and "in use" in err2

        # status JSON and plain text both report active go.
        c_st, st_json, _ = host("--json", "status")
        assert c_st == 0
        st_data = json.loads(st_json)
        assert st_data["go"] == {"what": "go", "pid": pid}
        assert st_data["in_use"] == {"what": "development session", "pid": pid}

        c_txt, st_txt, _ = host("status")
        assert c_txt == 0
        st_lines = st_txt.splitlines()
        assert f"go:          running (pid {pid})" in st_lines
        assert len(st_lines) <= 25
        assert all(len(line) <= 100 for line in st_lines)

        # hb-host stop sends SIGTERM to go PID and records stop_requested(what="go").
        c_stop, stop_out, _ = host("stop")
        assert c_stop == 0 and f"process {pid}" in stop_out
        assert _wait_for_process_exit(pid)
    finally:
        try:
            os.kill(pid, signal.SIGKILL)
        except OSError:
            pass

    assert holder(host.state, go.GO_LOCK) is None
    assert holder(host.state) is None
    assert (host.state / "go.log").is_file()
    assert "stopped" in (host.state / "go.log").read_text()
    ledger = Ledger(host.state / "ledger")
    stop_req = ledger.last("stop_requested")["data"]
    assert stop_req["pid"] == pid and stop_req["what"] == "go"
    assert ledger.verify() == []


def test_detach_stop_between_steps_and_failure_tail(host, edit_config):
    # Pre-pass check first so detached go goes right into baseline.
    assert host("check", "--sandbox", "none")[0] == 0
    # Slow baseline run (1.5s) so go holds go.lock without holding "development session",
    # and the in-flight run finishes cleanly after SIGTERM without launching the rest.
    (host.scenario / "run.py").write_text(
        "import time\ntime.sleep(1.5)\n"
        + (HERE / "stub_scenario" / "run.py").read_text()
    )

    code, out, err = host("--json", "go", "--detach", "--sandbox", "local")
    assert code == 0, err
    pid = json.loads(out)["pid"]
    try:
        deadline = time.monotonic() + 15.0
        while (holder(host.state) or {}).get('what') != 'baseline' and time.monotonic() < deadline:
            time.sleep(0.05)
        assert holder(host.state, go.GO_LOCK) == {"what": "go", "pid": pid}
        assert holder(host.state)["what"] == "baseline"

        # stop targets go.lock even when busy.lock is "baseline", not "development session".
        c_stop, _, _ = host("stop")
        assert c_stop == 0
        assert _wait_for_process_exit(pid)
    finally:
        try:
            os.kill(pid, signal.SIGKILL)
        except OSError:
            pass
    assert holder(host.state, go.GO_LOCK) is None
    assert Ledger(host.state / "ledger").last("stop_requested")["data"]["what"] == "go"

    # Detach when child fails immediately prints tail of go.log and returns 1.
    code, _, err = host("go", "--detach", "--sandbox", "local", "--materials", str(host.state))
    assert code == 1 and "keep them apart" in err
    # Exercise go.detach non-zero child exit path directly:
    code_d, payload_d = go.detach(
        host.state,
        ["--scenario", str(host.scenario / "missing-scenario"), "--state", str(host.state),
         "go", "--sandbox", "local"],
        target="deliver",
    )
    assert code_d == 1 and payload_d is None
    assert (host.state / "go.log").is_file()


def _spawn_go_lock_holder(state_root: Path) -> subprocess.Popen:
    code = (
        "import sys\n"
        "from harness_builder.state import exclusive\n"
        f"with exclusive({str(state_root)!r}, 'go', name='go.lock'):\n"
        "    sys.stdout.write('locked\\n')\n"
        "    sys.stdout.flush()\n"
        "    sys.stdin.readline()\n"
    )
    env = dict(os.environ, PYTHONPATH=SRC)
    proc = subprocess.Popen(
        [sys.executable, "-c", code],
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        text=True,
        env=env,
    )
    line = proc.stdout.readline()
    assert line.strip() == "locked", proc.stderr.read()
    return proc


def test_go_lock_blocks_standalone_commands_and_setup_between_steps(
    host, tmp_path, monkeypatch, capsys
):
    open_state(host.state, sc.load(host.scenario))
    proc = _spawn_go_lock_holder(host.state)
    try:
        assert holder(host.state, go.GO_LOCK) == {"what": "go", "pid": proc.pid}
        assert holder(host.state) is None

        for args in (
            ("develop", "--sandbox", "local"),
            ("baseline",),
            ("check", "--sandbox", "none"),
        ):
            code, _, err = host(*args)
            assert code == 1
            assert "in use" in err and str(proc.pid) in err
        assert holder(host.state) is None
        assert holder(host.state, go.GO_LOCK) == {"what": "go", "pid": proc.pid}
    finally:
        proc.communicate("\n", timeout=10)
    assert proc.returncode == 0
    assert holder(host.state, go.GO_LOCK) is None

    # Also verify hb-host setup refuses when go.lock is held by another PID and busy.lock is unheld.
    from project_support import SITE, fill, make_runtime, make_task
    from harness_builder import runtime

    proj_parent = tmp_path / "proj_parent"
    proj_parent.mkdir()
    monkeypatch.setenv("HOME", str(tmp_path / "home"))
    monkeypatch.delenv("HB_SITE", raising=False)
    monkeypatch.setenv("DOCKER_HOST", f"unix://{tmp_path / 'no-docker.sock'}")
    monkeypatch.setenv("HB_UPSTREAM_KEY", "k")
    monkeypatch.chdir(proj_parent)
    site = proj_parent / "site.toml"
    site.write_text(SITE)
    assert cli.main(["--site", str(site), "new", "study"]) == 0
    root = proj_parent / "study"
    monkeypatch.chdir(root)
    for name in runtime.BUILT_IN:
        make_runtime(root / "runtimes" / name, name)
    fill(root / "project.toml")
    make_task(root / "tasks", "example-practice", "practice")
    make_task(root / "tasks", "example-exam", "exam")
    assert cli.main(["--site", str(site), "setup"]) == 0
    capsys.readouterr()

    before_site = (root / "scenario" / "site.json").read_text()
    cfg = root / "project.toml"
    cfg.write_text(cfg.read_text().replace("score_seconds = 1800", "score_seconds = 900"))
    (root / "state").mkdir(exist_ok=True)
    proc2 = _spawn_go_lock_holder(root / "state")
    try:
        assert holder(root / "state") is None
        assert holder(root / "state", go.GO_LOCK) == {"what": "go", "pid": proc2.pid}
        assert cli.main(["--site", str(site), "setup"]) == 1
        err = capsys.readouterr().err
        assert "in use" in err and "go" in err and str(proc2.pid) in err
        assert (root / "scenario" / "site.json").read_text() == before_site
    finally:
        proc2.communicate("\n", timeout=10)
    assert proc2.returncode == 0
    assert cli.main(["--site", str(site), "setup"]) == 0


def test_go_exam_continues_open_sitting_even_when_prior_sitting_ended(
    host, edit_config, make_harness, designate
):
    edit_config(lambda c: c["exam"].update(uses=3))
    edit_config(lambda c: c["developer"].update(command=["true"]))
    assert host("go", "--until", "baseline", "--sandbox", "local")[0] == 0

    state = open_state(host.state, sc.load(host.scenario))
    good = make_harness("correct", model_calls=1)
    (good / "MANIFEST.md").write_text("manual v1\n")
    designate(state, good)

    # First go --exam runs and finishes x0001.
    code, out, _ = host("--json", "go", "--exam", "--sandbox", "local")
    assert code == 0
    res1 = json.loads(out)
    assert res1["steps"][-1]["step"] == "exam" and res1["steps"][-1]["skipped"] is False
    assert res1["steps"][-1]["result"]["exam"] == "x0001"

    # Simulate an interrupted second sitting x0002 (x0001 ended, x0002 open).
    state = open_state(host.state, sc.load(host.scenario))
    x1_start = state.ledger.last("exam_started")["data"]
    x2_start = {**x1_start, "exam": "x0002"}
    state.ledger.append("exam_started", **x2_start)

    # go --exam must continue x0002 instead of skipping because x0001 ended.
    code, out, _ = host("--json", "go", "--exam", "--sandbox", "local")
    assert code == 0
    res2 = json.loads(out)
    assert res2["steps"][-1]["step"] == "exam"
    assert res2["steps"][-1]["skipped"] is False
    assert res2["steps"][-1]["result"]["exam"] == "x0002"

    ledger = Ledger(host.state / "ledger")
    sittings = exam.sittings(ledger)
    assert len(sittings) == 2
    assert all(s["end"] is not None for s in sittings)
    assert ledger.last("exam_continued")["data"]["exam"] == "x0002"

    # Once x0002 has ended, a subsequent go --exam skips exam cleanly (even with uses=3).
    code, out, _ = host("--json", "go", "--exam", "--sandbox", "local")
    assert code == 0
    res3 = json.loads(out)
    assert res3["steps"][-1]["step"] == "exam" and res3["steps"][-1]["skipped"] is True
    assert res3["steps"][-1]["result"]["exam"] == "x0002"
    assert len(exam.sittings(Ledger(host.state / "ledger"))) == 2
    assert Ledger(host.state / "ledger").entries("exam_refused") == []


def test_abbreviated_json_flag_detached_writes_plain_text_log(host):
    assert go._strip_detach_and_json(["--js", "go", "--until", "baseline", "--detach"]) == [
        "go", "--until", "baseline",
    ]
    assert go._strip_detach_and_json(["--jso", "go", "--materials", "--js", "--detach"]) == [
        "go", "--materials", "--js",
    ]

    code, out, err = host("--js", "go", "--until", "baseline", "--detach", "--sandbox", "local")
    assert code == 0, err
    info = json.loads(out)
    pid = info["pid"]
    try:
        assert info["detached"] is True and info["target"] == "baseline"
        assert _wait_for_process_exit(pid)
    finally:
        try:
            os.kill(pid, signal.SIGKILL)
        except OSError:
            pass
    assert holder(host.state, go.GO_LOCK) is None
    log_text = (host.state / "go.log").read_text(encoding="utf-8")
    assert "go (target=baseline): done" in log_text
    assert not log_text.lstrip().startswith("{")
    with pytest.raises(ValueError):
        json.loads(log_text)


def test_stop_help_mentions_go_and_development_session():
    help_text = cli._parser().format_help()
    assert "stop the running go or development session" in help_text
    assert "stop the running go or development session" in (cli.__doc__ or "")
