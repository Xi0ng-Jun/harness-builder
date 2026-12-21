"""Access check: try a scenario's commands and the developer sandbox once, in a fixed order.

For a researcher who has just written a scenario directory, before any development:

1. ``enter``        a command in a practice task's environment;
2. ``score_empty``  official scoring of an empty product;
3. ``run_initial``  the initial harness (v0) on that task, scored, invalid-run condition applied;
4. ``score_again``  the product of step 3 scored a second time;
5. ``sandbox``      a probe in the developer sandbox in place of the agent (probe.py).

Each step says whether it went through and which facts were seen (exit codes, the score
read, model use, the request parameters that reached the model). Nothing is judged beyond
that: a low score is not a failure, and two different scores for the same product are
reported, not failed, since some official scorings are not deterministic. A step that does
not go through does not stop the steps that do not depend on it.

Records are kept under ``check/cNNNN/`` of the state directory and model use in a pool of
its own; neither is shown to the developer agent. No development session is started, so
materials can still be added afterwards.
"""
from __future__ import annotations

import dataclasses
import json
import shutil
import tempfile
from pathlib import Path

from .develop import DevSession, copy_practice_tasks
from .gateway import secret_envs
from .harness_repo import remove_tree
from .runs import Runner, RunRefused
from .sandbox import install_bin
from .scenario import ScenarioError
from .state import State, exclusive

AREA = "check"
POOL = "check"
PROBE_NAME = "hb_probe.py"
PROBE_SECONDS = 300  # implementation detail: how long the probe in the sandbox may take


class CheckRefused(Exception):
    pass


def _went_through(result: dict) -> bool:
    return result["exit_code"] == 0 and not result["timed_out"]


def _enter(state: State, runner: Runner, task: str, command: list[str], root: Path):
    work = root / "work"
    work.mkdir(parents=True, exist_ok=True)
    rec = runner.enter(task, command, work)
    return _went_through(rec["enter_result"]), {
        "enter": rec["enter"], "command": command, **_brief(rec["enter_result"])}


def _brief(result: dict) -> dict:
    return {"exit_code": result["exit_code"], "timed_out": result["timed_out"],
            "seconds": result["seconds"]}


def _score(state: State, runner: Runner, task: str, product: Path, *, require_value=False):
    rec = runner.score(task, product)
    value = state.scenario.score_value(runner.score_dir(rec["score"]) / "score")
    facts = {"score_id": rec["score"], **_brief(rec["score_result"]), "score": value}
    if require_value and value is None:
        return False, {**facts, "error": "no finite score at the configured output location"}
    return _went_through(rec["score_result"]), facts


def _run(state: State, runner: Runner, task: str, seconds):
    rec = runner.run(task, "v0", seconds=seconds)
    usage = rec["usage"] or {}
    facts = {"run": rec["run"], "run_seconds": rec["run_seconds"],
             "run_command": _brief(rec["run_result"]),
             "score_command": _brief(rec["score_result"]),
             "invalid": {k: rec["invalid"][k] for k in ("verdict", "reason")
                         if k in rec["invalid"]},
             "score": state.scenario.score_value(runner.run_dir(rec["run"]) / "score"),
             "solver_settings": rec["solver_settings"],
             "model": {k: usage.get(k) for k in ("requests", "successful_responses", "upstream_errors",
                                                 "refused", "response_models", "request_params")}}
    ok = (_went_through(rec["run_result"]) and _went_through(rec["score_result"])
          and rec["invalid"]["verdict"] in ("valid", "no_condition")
          and (runner.gateway is None or usage.get("requests", 0) >= 1))
    imported = state.ledger.last('baseline_imported')
    if imported and usage.get('response_models') != imported['data']['response_models']:
        return False, dict(facts, error='Solver response model differs from imported baseline')
    return ok, facts


def sandbox_probe(state: State, gateway, sandbox, root: Path) -> tuple[bool, dict]:
    """Run probe.py in ``sandbox`` with the mounts a development session would get."""
    scenario = state.scenario
    box = root / "sandbox"
    lay = dataclasses.replace(
        DevSession(state, gateway, sandbox).layout(), bin=box / "bin", brief=box / "BRIEF.md",
        requests=box / "ops" / "requests", responses=box / "ops" / "responses",
        tasks=box / "tasks", workspace=box / "workspace")
    install_bin(lay.bin)
    shutil.copy(Path(__file__).with_name("probe.py"), lay.bin / PROBE_NAME)
    copy_practice_tasks(scenario, lay.tasks)
    for d in (lay.requests, lay.responses, lay.records, lay.workspace, lay.materials):
        d.mkdir(parents=True, exist_ok=True)
    lay.brief.write_text("access check: no agent is started\n")
    model = scenario.models["developer"]
    (lay.workspace / "probe-input.json").write_text(json.dumps(
        {"host_paths": [str(scenario.root), str(state.root)], "other_model": model + "-other"}))
    sock_dir = None
    if sandbox.needs_socket:
        sock_dir = Path(tempfile.mkdtemp(prefix="hb-sock-"))
        gateway.start_unix(sock_dir / "model.sock")
        lay.socket_dir = sock_dir
    key = gateway.issue(f"{AREA}/{root.name}/sandbox", POOL, model, upstream="developer")
    try:
        out = sandbox.run(lay, ["sh", "-c", f'exec "$HB_PYTHON" "$HB_BIN/{PROBE_NAME}"'],
                          {"HB_MODEL_KEY": key, "HB_MODEL": model}, gateway.url, box / "logs",
                          PROBE_SECONDS, hidden_env=secret_envs(scenario.models))
    finally:
        usage = gateway.close(key)
        if sock_dir is not None:
            gateway.stop_unix()
            remove_tree(sock_dir)
    facts = {"sandbox": out["detail"], **_brief({**out["result"].to_dict()}),
             "model_requests_forwarded": usage["requests"]}
    try:
        found = json.loads((lay.workspace / "probe.json").read_text())
    except (OSError, ValueError):
        return False, {**facts, "error": "the probe left no result; see sandbox/logs"}
    if sandbox.kind == 'trusted-native':
        ok = (_went_through(out['result'].to_dict()) and found['tasks'] == sorted(scenario.practice)
              and found['other_model']['status'] == 403 and usage['requests'] == 0)
        return ok, {**facts, **found, 'backend': sandbox.kind, 'isolation': False, 'network': 'host'}
    ok = (_went_through(out["result"].to_dict())
          and found["tasks"] == sorted(scenario.practice)
          and not found["host_paths_present"]
          and found["connect"].startswith("failed") and found["resolve"].startswith("failed")
          and all(v.startswith("refused") for v in found["writes"].values())
          and found["other_model"]["status"] == 403 and usage["requests"] == 0)
    return ok, {**facts, **found}


def run(state: State, gateway, *, task: str | None = None, seconds: float | None = None,
        enter_command: list[str] | None = None, sandbox=None, fail_fast: bool = False) -> dict:
    """Go through the steps; return {"check", "task", "steps": [...], "ok"}.

    ``sandbox`` is the sandbox to probe (step 5), or None to leave that step out.
    """
    with exclusive(state.root, "access check"):
        if state.revalidate:
            state.revalidate()
        scenario, ledger = state.scenario, state.ledger
        task = scenario.practice[0] if task is None else task
        if task not in scenario.practice:
            raise CheckRefused(f"task {task!r} is not a practice task")
        command = list(enter_command or ["true"])
        cid = f"c{len(ledger.entries('check_started')) + 1:04d}"
        root = state.root / AREA / cid
        runner = Runner(state, f"{AREA}/{cid}", [task], gateway=gateway, pool=POOL)
        try:
            runner.run_limit(seconds)
        except RunRefused as e:
            raise CheckRefused(str(e)) from None
        root.mkdir(parents=True)
        ledger.append("check_started", check=cid, task=task, seconds=seconds,
                      enter_command=command, sandbox=getattr(sandbox, "kind", None))
        steps: list[dict] = []

        def step(name: str, do) -> dict:
            # In fail-fast mode omit unattempted steps from both the report and the ledger.
            if fail_fast and steps and not steps[-1]["ok"]:
                return {}
            try:
                ok, facts = do()
            except (RunRefused, ScenarioError, OSError) as e:
                ok, facts = False, {"error": repr(e)}
            steps.append(ledger.append("check_step", check=cid, step=name, ok=ok,
                                       facts=facts)["data"])
            return facts

        step("enter", lambda: _enter(state, runner, task, command, root))
        empty = root / "empty"
        empty.mkdir()
        step("score_empty", lambda: _score(state, runner, task, empty, require_value=fail_fast))
        first = step("run_initial", lambda: _run(state, runner, task, seconds))

        def again():
            if "run" not in first:
                return False, {"error": "step run_initial left no run to score again"}
            ok, facts = _score(state, runner, task, runner.run_dir(first["run"]) / "out")
            return ok, {**facts, "first_score": first["score"],
                        "same_score": facts["score"] == first["score"]}
        step("score_again", again)
        if sandbox is not None:
            if sandbox.kind == 'trusted-native':
                step('workspace', lambda: sandbox_probe(state, gateway, sandbox, root))
            else:
                step("sandbox", lambda: sandbox_probe(state, gateway, sandbox, root))
        ok = all(s["ok"] for s in steps)
        ledger.append("check_finished", check=cid, ok=ok)
        return {"check": cid, "task": task, "ok": ok,
                "steps": [{"step": s["step"], "ok": s["ok"], **s["facts"]} for s in steps]}
