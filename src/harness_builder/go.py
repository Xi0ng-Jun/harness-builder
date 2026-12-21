"""Unattended workflow orchestration: check -> baseline -> develop -> deliver -> exam -> report.

Resumes from the ledger so interrupted runs skip completed steps. Holds ``go.lock``
for the whole orchestration while each step holds ``busy.lock``.
"""
from __future__ import annotations

import json
import os
import signal
import subprocess
import sys
import time
from pathlib import Path

from . import baseline, check, delivery, exam, report
from .develop import DevSession, add_materials, make_sandbox
from .portable import NATIVE_BINARY as WORKFLOW_BINARY
from .state import GO_NAME, Busy, State, exclusive, holder

GO_LOCK = GO_NAME
LOG_NAME = "go.log"
TARGETS = ("baseline", "develop", "deliver", "exam")
DETACH_TIMEOUT = 30.0
VALUE_OPTS = frozenset({"--site", "--scenario", "--state", "--until", "--sandbox", "--materials",
                        "--accept-plan"})


def _on_term(signum, frame):
    signal.signal(signal.SIGTERM, signal.SIG_IGN)
    raise KeyboardInterrupt


def _delivery_state(state: State) -> tuple[str, dict | None, list[dict]]:
    """Return (status, last_designation_entry, checks_for_that_designation)."""
    named = state.ledger.last("delivery_designated")
    if named is None:
        return "none", None, []
    mine = [
        e["data"]
        for e in state.ledger.entries("delivery_checked")
        if e["data"].get("designation") == named["seq"]
    ]
    if delivery.accepted(state) is not None:
        return "accepted", named, mine
    if mine and mine[-1]["outcome"] == "failed":
        return "failed", named, mine
    return "pending", named, mine


def _use_fallback(ledger, progress):
    fallback = ledger.last('delivery_fallback')
    named = ledger.last('delivery_designated')
    if not fallback or (named and named['seq'] > fallback['seq']):
        return False
    ledger.append('delivery_designated', **fallback['data'], fallback=fallback['seq'])
    _note(progress, 'Development expired; using designated fallback ' + fallback['data']['version'])
    return True


def _note(progress, msg: str) -> None:
    if progress is not None:
        progress(msg)
    else:
        print(msg, file=sys.stderr, flush=True)


def run(
    state: State,
    gateway,
    *,
    target: str = "deliver",
    sandbox: str = "local",
    materials: tuple[Path | str, ...] | list[Path | str] = (),
    progress=None,
) -> tuple[int, dict]:
    """Execute the unattended pipeline up to ``target``; return ``(exit_code, result)``."""
    if target not in TARGETS:
        raise ValueError(f"unknown target {target!r}; expected one of {TARGETS}")
    if sandbox not in ('trusted-native', 'local'):
        raise ValueError(f"unknown sandbox {sandbox!r}")

    try:
        previous = signal.signal(signal.SIGTERM, _on_term)
    except ValueError:  # not in the main thread
        previous = None

    try:
        with exclusive(state.root, "go", name=GO_LOCK):
            held = holder(state.root)
            if held is not None:
                raise Busy(f"the state directory is in use: {json.dumps(held)}")

            ledger = state.ledger
            steps: list[dict] = []

            def finish(
                reached: bool,
                stopped_at: str | None = None,
                reason: str | None = None,
            ) -> tuple[int, dict]:
                ledger.append('workflow_finished', target=target, reached=reached, stopped_at=stopped_at,
                              reason=reason)
                if reached and target != "exam":
                    open_sits = [s for s in exam.sittings(ledger) if s["end"] is None]
                    if open_sits:
                        xid = open_sits[-1]["start"]["data"]["exam"]
                        _note(
                            progress,
                            f"hb-host go: exam {xid} is unfinished; run 'hb-host go --exam' to "
                            "continue it or 'hb-host exam --close' to end it",
                        )
                        steps.append(
                            {
                                "step": "exam",
                                "skipped": True,
                                "result": {"exam": xid, "status": "unfinished"},
                            }
                        )
                json_path, text_path = report.write(state)
                from . import results
                output = results.publish(state, state.root.parent / 'output')
                if not output and delivery.accepted(state):
                    _note(progress, 'Delivery retained. Export failed; retry with hb-host export DIR.')
                payload = {
                    'output': str(output) if output else None,
                    "target": target,
                    "reached": reached,
                    "stopped_at": stopped_at,
                    "reason": reason,
                    "steps": steps,
                    "report": {"json": str(json_path), "text": str(text_path)},
                }
                return (0 if reached else 1), payload

            if WORKFLOW_BINARY:
                from .workflow_native import execute
                return execute(WORKFLOW_BINARY, state, gateway, target, sandbox, materials,
                               progress, steps, finish)

            # 1. Access check
            last_check = ledger.last("check_finished")
            if (
                ledger.last("dev_session_started") is not None
                or ledger.last("exam_started") is not None
                or (last_check is not None and last_check["data"].get("ok") is True)
            ):
                steps.append(
                    {
                        "step": "check",
                        "skipped": True,
                        "result": last_check["data"] if last_check else None,
                    }
                )
            else:
                _note(progress, "hb-host go: running access check...")
                check_box = (
                    make_sandbox(state.scenario, sandbox) if state.scenario.developer.get('backend') else None
                )
                chk_res = check.run(state, gateway, sandbox=check_box, fail_fast=False)
                steps.append({"step": "check", "skipped": False, "result": chk_res})
                if not chk_res["ok"]:
                    return finish(False, "check", f"access check {chk_res['check']} failed")

            # 2. Baseline
            if (
                ledger.last("dev_session_started") is not None
                or ledger.last("exam_started") is not None
            ):
                steps.append({"step": "baseline", "skipped": True, "result": None})
            elif imported := ledger.last('baseline_imported'):
                runs = imported['data']['runs']
                _note(progress, f'hb-host go: reusing {len(runs)} approved baseline runs')
                steps.append({'step': 'baseline', 'skipped': True, 'result': {'reused': len(runs)}})
            else:
                _note(progress, "hb-host go: running baseline...")
                base_res = baseline.run(state, gateway)
                steps.append({"step": "baseline", "skipped": False, "result": base_res})
                if base_res["without_valid_run"]:
                    missing = ", ".join(
                        f"{m['task']}#{m['repeat']}" for m in base_res["without_valid_run"]
                    )
                    _note(
                        progress,
                        f"hb-host go: warning: baseline left without valid run: {missing}",
                    )
            if target == "baseline":
                return finish(True)

            # 3. Develop & Deliver loop
            if ledger.last("exam_started") is not None or delivery.accepted(state) is not None:
                accepted = delivery.accepted(state)
                steps.append({"step": "develop", "skipped": True, "result": None})
                if target in ("deliver", "exam"):
                    steps.append({"step": "deliver", "skipped": True, "result": accepted})
            else:
                add_materials(state, materials, note='frozen plan')
                sessions: list[dict] = []
                checks: list[dict] = []
                reruns = state.scenario.exam_settings["invalid_reruns"]
                dev_sandbox = None
                stop_info: tuple[str, str] | None = None

                while True:
                    dstate, named, mine = _delivery_state(state)
                    if dstate == "accepted":
                        break
                    if dstate == "pending":
                        if target == "develop":
                            break
                        invalid_count = sum(row['outcome'] == 'invalid' for row in mine)
                        if invalid_count >= 1 + reruns:
                            stop_info = ('deliver', f"delivery check {named['data']['version']} returned invalid "
                                                    f"{invalid_count} time(s)")
                            break
                        _note(
                            progress,
                            f"hb-host go: checking delivery {named['data']['version']}...",
                        )
                        deliv_res = delivery.check(state, gateway)
                        checks.append(deliv_res)
                        if deliv_res["outcome"] == "passed":
                            break
                        if deliv_res["outcome"] == "invalid":
                            continue
                        # outcome == "failed": loop back to development
                        _note(
                            progress,
                            f"hb-host go: delivery {deliv_res['version']} failed check; "
                            "returning to development",
                        )
                        continue

                    lim = state.scenario.limits
                    if lim["dev_seconds"] is None and not lim["dev_budget"]:
                        stop_info = (
                            "develop",
                            "development has neither dev_seconds nor dev_budget limits",
                        )
                        break
                    if dev_sandbox is None:
                        dev_sandbox = make_sandbox(state.scenario, sandbox)
                    session = DevSession(state, gateway, dev_sandbox)
                    why = session.exhausted()
                    if why is not None:
                        if state.scenario.developer.get('method') == 'research-v2':
                            if _use_fallback(ledger, progress):
                                continue
                            why += '; no eligible nomination or fallback, exam not started'
                        stop_info = ("develop", why)
                        break
                    _note(progress, "hb-host go: starting development session...")
                    rec = session.run()
                    sessions.append(rec)
                    if state.scenario.developer.get('method') == 'research-v2':
                        if _delivery_state(state)[0] == 'pending':
                            continue
                        if rec.get('rolled_back'):
                            _note(progress, 'Developer revision failed; returning to r0.')
                            continue
                        if rec['agent_result']['timed_out'] and _use_fallback(ledger, progress):
                            continue
                    if rec["agent_result"]["timed_out"]:
                        stop_info = (
                            "develop",
                            f"development session {rec['session']} timed out" +
                            ('; no eligible nomination or fallback, exam not started'
                             if state.scenario.developer.get('method') == 'research-v2' else ''),
                        )
                        break
                    if (rec.get("usage") or {}).get("requests", 0) == 0:
                        stop_info = (
                            "develop",
                            f"development session {rec['session']} made zero model requests",
                        )
                        break

                named_last = ledger.last("delivery_designated")
                steps.append(
                    {
                        "step": "develop",
                        "skipped": len(sessions) == 0,
                        "result": {
                            "sessions": sessions,
                            "designated": named_last["data"] if named_last else None,
                        },
                    }
                )
                if target in ("deliver", "exam"):
                    steps.append(
                        {
                            "step": "deliver",
                            "skipped": len(checks) == 0,
                            "result": checks[-1] if checks else delivery.accepted(state),
                        }
                    )
                if stop_info is not None:
                    return finish(False, stop_info[0], stop_info[1])

            if target in ("develop", "deliver"):
                return finish(True)

            # 4. Exam (once only)
            from . import results
            results.publish(state, state.root.parent / 'output')
            all_sittings = exam.sittings(ledger)
            open_sits = [s for s in all_sittings if s["end"] is None]
            ended = [s for s in all_sittings if s["end"] is not None]
            if ended and not open_sits:
                steps.append(
                    {"step": "exam", "skipped": True, "result": ended[-1]["end"]["data"]}
                )
            else:
                _note(progress, "hb-host go: running final exam...")
                exam_res = exam.run(state, gateway)
                steps.append({"step": "exam", "skipped": False, "result": exam_res})
            return finish(True)
    finally:
        if previous is not None:
            signal.signal(signal.SIGTERM, previous)


def _strip_detach_and_json(raw_argv: list[str]) -> list[str]:
    out: list[str] = []
    skip_val = False
    for tok in raw_argv:
        if skip_val:
            out.append(tok)
            skip_val = False
            continue
        if tok in VALUE_OPTS:
            out.append(tok)
            skip_val = True
            continue
        if tok == "--detach" or (len(tok) >= 3 and "--json".startswith(tok)):
            continue
        out.append(tok)
    return out


def _child_env() -> dict[str, str]:
    env = os.environ.copy()
    pkg_root = str(Path(__file__).resolve().parent.parent)
    if "PYTHONPATH" in env or "site-packages" not in Path(pkg_root).parts:
        existing = [p for p in env.get("PYTHONPATH", "").split(os.pathsep) if p]
        resolved = [str(Path(p).resolve()) for p in existing]
        if pkg_root not in resolved:
            resolved.insert(0, pkg_root)
        env["PYTHONPATH"] = os.pathsep.join(resolved)
    return env


def _log_tail(log_path: Path, max_lines: int = 20) -> str:
    try:
        lines = log_path.read_text(encoding="utf-8", errors="replace").splitlines()
    except OSError:
        return ""
    return "\n".join(lines[-max_lines:])


def detach(
    state_root: Path,
    raw_argv: list[str],
    *,
    target: str,
    timeout: float = DETACH_TIMEOUT,
) -> tuple[int, dict | None]:
    """Spawn ``hb-host go`` in a detached session, wait for lock or exit, return (code, payload)."""
    for lock_name in (GO_LOCK, "busy.lock"):
        held = holder(state_root, lock_name)
        if held is not None:
            raise Busy(f"the state directory is in use: {json.dumps(held)}")

    child_argv = _strip_detach_and_json(raw_argv)
    log_path = state_root / LOG_NAME
    with open(log_path, "a", encoding="utf-8") as log_file:
        proc = subprocess.Popen(
            [sys.executable, "-m", "harness_builder", *child_argv],
            stdin=subprocess.DEVNULL,
            stdout=log_file,
            stderr=subprocess.STDOUT,
            start_new_session=True,
            env=_child_env(),
        )

    lock_path = state_root / GO_LOCK
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        try:
            text = lock_path.read_text(encoding="utf-8").strip()
            if text:
                data = json.loads(text)
                if data.get("pid") == proc.pid:
                    return 0, {
                        "detached": True,
                        "pid": proc.pid,
                        "log": str(log_path),
                        "target": target,
                    }
        except (OSError, ValueError):
            pass
        rc = proc.poll()
        if rc is not None:
            if rc == 0:
                return 0, {
                    "detached": True,
                    "pid": proc.pid,
                    "log": str(log_path),
                    "target": target,
                }
            tail = _log_tail(log_path)
            if tail:
                print(tail, file=sys.stderr)
            print(
                f"hb-host: detached go exited with status {rc} (see {log_path})",
                file=sys.stderr,
            )
            return 1, None
        time.sleep(0.05)

    rc = proc.poll()
    if rc == 0:
        return 0, {"detached": True, "pid": proc.pid, "log": str(log_path), "target": target}
    tail = _log_tail(log_path)
    if tail:
        print(tail, file=sys.stderr)
    print(f"hb-host: timed out waiting for detached go to start (see {log_path})", file=sys.stderr)
    return 1, None
