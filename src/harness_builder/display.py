"""Plain-text formatting for hb-host command output.

Plain functions only, standard library only, no ANSI colour, lines kept within
100 columns where unbroken tokens permit.
"""
from __future__ import annotations

import json
import textwrap
from pathlib import Path

MAX_WIDTH = 100
LIMIT_ORDER = (
    "run_seconds",
    "score_seconds",
    "enter_seconds",
    "run_budget",
    "dev_budget",
    "dev_seconds",
    "parallel_runs",
)


def duration_text(seconds: float | None, *, none_text: str = "-") -> str:
    """Format a duration in seconds; values over 60s are shown as hours and minutes."""
    if seconds is None:
        return none_text
    if seconds > 60:
        total_minutes = max(1, round(seconds / 60))
        hours, minutes = divmod(total_minutes, 60)
        return f"{hours}h {minutes}m" if hours else f"{minutes}m"
    if seconds >= 1:
        return f"{round(seconds, 1):g}s"
    return f"{round(seconds, 3):g}s"


def _num(value) -> str:
    if value is None:
        return "-"
    if isinstance(value, float):
        return f"{value:g}"
    return str(value)


def study_text(status: dict) -> str:
    state = 'busy' if status['busy'] else 'idle'
    arms = [r['arm'] + (' ' + r['tool'] if 'tool' in r else '') for r in status['rounds']]
    width = max(13, max(map(len, arms), default=0) + 1)
    lines = [f"Study ({state}): {status['finished']}/{status['total']} rounds finished, "
             f"{status['delivered']} delivered",
             f"Round  Pair  {'Arm':<{width}}Last stage    Launched   Selected  Solver  Score   Requests  Seconds"]
    for row, arm in zip(status['rounds'], arms, strict=True):
        launches = ','.join(row['launched']) or '-'
        lines.append(f"{row['name']:<7}{_num(row['pair']):<6}{arm:<{width}}{row['phase']:<14}"
                     f"{launches:<11}{row['selected'] or '-':<10}{row['delivery'] or '-':<8}"
                     f"{_num(row['score']):<8}{_num(row.get('requests')):<10}{_num(row.get('seconds'))}")
    for row in status['rounds']:
        for session in row.get('no_request_sessions', []):
            lines.append(f"{row['name']} {session}: no developer model requests recorded; "
                         f"check rounds/{row['name']}/sessions/{session}/agent.stderr")
        for timeout in row.get('timeouts', []):
            lines.append(f"{row['name']} {timeout['session']}: agent timed out at {timeout['agent_seconds']}s; "
                         f"session including cleanup: {timeout['seconds']}s")
        if row.get('in_flight_at_close'):
            lines.append(f"{row['name']}: {row['in_flight_at_close']} in flight at close; usage may be incomplete")
    for pair in status.get('baseline_comparison', []):
        for key in ('different', 'unavailable'):
            if pair[key]:
                lines.extend(_wrap(f"Pair {pair['pair']} practice baseline scores {key}: " + ', '.join(pair[key])))
    if exam := status['exam']:
        lines.append(f"Exam: {exam['finished']}/{exam['total']} slots finished, {exam['attempts']} attempts")
        if exam.get('baseline_missing'):
            lines.append(f"Baseline missing {len(exam['baseline_missing'])} exam slot(s); no full baseline delta")
    if transfer := status.get('transfer') or status.get('tool_effect'):
        lines.append(f"Complete pairs: {transfer['complete_pairs']}/{transfer['total_pairs']}; "
                     f"mean {transfer['contrast']}: {_num(transfer['mean_delta'])}")
        for pair in transfer['pairs']:
            if pair['reason']:
                lines.append(f"Pair {pair['pair']}: {pair['reason']}")
    lines.append(f"Next: {status['next_action']}")
    return '\n'.join(lines)


def _wrap(text: str, *, indent: str = "", subsequent: str = "  ") -> list[str]:
    if not text:
        return [indent] if indent else [""]
    return textwrap.wrap(
        text,
        width=MAX_WIDTH,
        initial_indent=indent,
        subsequent_indent=subsequent,
        break_long_words=False,
        break_on_hyphens=False,
    )


def _path_lines(label: str, path: Path | str) -> list[str]:
    line = f"{label}: {path}"
    if len(line) <= MAX_WIDTH:
        return [line]
    return [f"{label}:", f"  {path}"]


def _caps_text(caps: dict | None) -> str:
    if not caps:
        return "unlimited"
    return ", ".join(f"{k}={v}" for k, v in caps.items())


def _limit_value(key: str, value) -> str:
    if key.endswith("_seconds"):
        return duration_text(value, none_text="unlimited")
    if key.endswith("_budget"):
        return _caps_text(value)
    return _num(value)


def _format_refused(refused: dict | None) -> str:
    if not refused:
        return "0"
    total = sum(refused.values())
    detail = ", ".join(f"{k}={v}" for k, v in sorted(refused.items()))
    return f"{total} ({detail})"


def _format_request_params(groups: list[dict] | None) -> str:
    if not groups:
        return "-"
    parts = []
    for g in groups:
        params = g.get("params")
        label = "other" if params is None else json.dumps(params, sort_keys=True)
        parts.append(f"{g.get('requests', 0)}x {label}")
    return "; ".join(parts)


def _first_look(step: dict, check_dir: Path, state_root: Path) -> Path:
    name = step["step"]
    cid = check_dir.name
    private_dir = state_root / "private-scoring" / "check" / cid
    if name == "enter":
        if "enter" in step:
            return check_dir / "enters" / step["enter"] / "enter.stderr"
        return check_dir
    if name in ("score_empty", "score_again"):
        if "score_id" in step:
            sid = step["score_id"]
            priv_err = private_dir / "scores" / sid / "error.txt"
            if priv_err.is_file():
                return priv_err
            if step.get("exit_code") != 0 or step.get("timed_out"):
                return check_dir / "scores" / sid / "score.stderr"
            if "error" in step:
                return check_dir / "scores" / sid / "score"
            return check_dir / "scores" / sid / "score.stderr"
        return check_dir
    if name == "run_initial":
        if "run" in step:
            rid = step["run"]
            run_dir = check_dir / "runs" / rid
            run_cmd = step.get("run_command") or {}
            score_cmd = step.get("score_command") or {}
            if run_cmd.get("exit_code") != 0 or run_cmd.get("timed_out"):
                return run_dir / "run.stderr"
            if score_cmd.get("exit_code") != 0 or score_cmd.get("timed_out"):
                priv_err = private_dir / "runs" / rid / "error.txt"
                return priv_err if priv_err.is_file() else (run_dir / "score.stderr")
            verdict = (step.get("invalid") or {}).get("verdict")
            if verdict == "check_error":
                return run_dir / "invalid.stderr"
            if verdict == "invalid":
                return run_dir / "invalid.stdout"
            if (step.get("model") or {}).get("requests", 0) < 1:
                return run_dir / "usage.json"
            return run_dir / "run.stderr"
        return check_dir
    if name == "sandbox":
        agent_err = check_dir / "sandbox" / "logs" / "agent.stderr"
        probe_json = check_dir / "sandbox" / "workspace" / "probe.json"
        if "error" in step or step.get("exit_code") != 0 or step.get("timed_out"):
            return agent_err if agent_err.is_file() else check_dir
        if probe_json.is_file():
            return probe_json
        return agent_err if agent_err.is_file() else check_dir
    return check_dir


def _check_step_lines(step: dict) -> list[str]:
    name = step["step"]
    status = "ok    " if step["ok"] else "FAILED"
    prefix = f"  {status}  {name:<12}"
    cont = " " * 22
    if "error" in step and name not in ("score_empty", "sandbox"):
        return _wrap(f"error: {step['error']}", indent=prefix, subsequent=cont)
    if name == "enter":
        cmd = " ".join(step.get("command", ()))
        if step.get("timed_out"):
            outcome = "timed out"
        elif step.get("exit_code") is None:
            outcome = "could not start"
        else:
            outcome = f"exit={step['exit_code']}"
        body = f"{outcome}, {duration_text(step.get('seconds'))}, cmd={cmd}"
        return _wrap(body, indent=prefix, subsequent=cont)
    if name in ("score_empty", "score_again"):
        if "score_id" not in step:
            return _wrap(f"error: {step.get('error', 'no score record')}", indent=prefix, subsequent=cont)
        parts = [f"score={_num(step.get('score'))}"]
        if name == "score_again":
            if step.get("same_score"):
                parts.append("scores equal")
            else:
                parts.append(f"differs from first ({_num(step.get('first_score'))})")
        if step.get("timed_out"):
            parts.append("timed out")
        elif step.get("exit_code") not in (0, None):
            parts.append(f"exit={step['exit_code']}")
        elif step.get("exit_code") is None:
            parts.append("could not start")
        if "error" in step:
            parts.append(step["error"])
        parts.append(duration_text(step.get("seconds")))
        return _wrap(", ".join(parts), indent=prefix, subsequent=cont)
    if name == "run_initial":
        model = step.get("model") or {}
        run_cmd = step.get("run_command") or {}
        score_cmd = step.get("score_command") or {}
        inv = (step.get("invalid") or {}).get("verdict", "-")
        parts = [
            f"score={_num(step.get('score'))}",
            f"invalid={inv}",
            f"requests={_num(model.get('requests'))}",
            f"refused={_format_refused(model.get('refused'))}",
        ]
        if model.get("upstream_errors"):
            parts.append(f"upstream_errors={model['upstream_errors']}")
        if run_cmd.get("timed_out"):
            parts.append("run timed out")
        elif run_cmd.get("exit_code") not in (0, None):
            parts.append(f"run_exit={run_cmd['exit_code']}")
        if score_cmd.get("timed_out"):
            parts.append("score timed out")
        elif score_cmd.get("exit_code") not in (0, None):
            parts.append(f"score_exit={score_cmd['exit_code']}")
        models = ", ".join(model.get("response_models") or ()) or "-"
        params = _format_request_params(model.get("request_params"))
        lines = _wrap(", ".join(parts), indent=prefix, subsequent=cont)
        lines.extend(_wrap(f"models={models}", indent=cont, subsequent=cont))
        lines.extend(_wrap(f"params={params}", indent=cont, subsequent=cont))
        return lines
    if name == "sandbox":
        if "error" in step:
            return _wrap(f"error: {step['error']}", indent=prefix, subsequent=cont)
        writes_ok = all(str(v).startswith("refused") for v in (step.get("writes") or {}).values())
        net_ok = (
            str(step.get("connect", "")).startswith("failed")
            and str(step.get("resolve", "")).startswith("failed")
        )
        host_paths = step.get("host_paths_present") or []
        other = (step.get("other_model") or {}).get("status", "-")
        parts = [
            f"tasks={len(step.get('tasks') or ())}",
            f"net={'blocked' if net_ok else 'EXPOSED'}",
            f"ro={'ok' if writes_ok else 'WRITABLE'}",
            f"host_paths={len(host_paths)}",
            f"other_model={other}",
            f"forwarded={_num(step.get('model_requests_forwarded'))}",
        ]
        if step.get("timed_out"):
            parts.append("timed out")
        elif step.get("exit_code") not in (0, None):
            parts.append(f"exit={step['exit_code']}")
        return _wrap(", ".join(parts), indent=prefix, subsequent=cont)
    return _wrap("ok" if step["ok"] else "failed", indent=prefix, subsequent=cont)


def check_text(result: dict, state_root: Path) -> str:
    """Format `hb-host check` result."""
    cid = result["check"]
    check_dir = state_root / "check" / cid
    header = f"check {cid} ({result['task']}): {'ok' if result['ok'] else 'FAILED'}"
    lines = _wrap(header, indent="", subsequent="  ")
    first_failed = None
    for step in result["steps"]:
        if not step["ok"] and first_failed is None:
            first_failed = step
        lines.extend(_check_step_lines(step))
    lines.extend(_path_lines("records", check_dir))
    if first_failed is not None:
        lines.extend(_path_lines("first look", _first_look(first_failed, check_dir, state_root)))
    return "\n".join(lines)


def baseline_text(result: dict, state_root: Path) -> str:
    """Format `hb-host baseline` result."""
    runs = result.get("runs", [])
    missing = result.get("without_valid_run", [])
    missing_tasks = sorted({m["task"] for m in missing})
    by_task: dict[str, list[dict]] = {}
    for row in runs:
        by_task.setdefault(row["task"], []).append(row)
    lines = [
        f"baseline: {len(runs)} run(s), {len(missing_tasks)} task(s) without a valid run"
    ]
    for task, task_runs in by_task.items():
        items = ", ".join(f"{r['run']} ({r['invalid']})" for r in task_runs)
        lines.extend(_wrap(items, indent=f"  {task}: ", subsequent="    "))
    if missing:
        detail = ", ".join(f"{m['task']}#{m['repeat']}" for m in missing)
        lines.extend(_wrap(detail, indent="without valid run: ", subsequent="  "))
    lines.extend(_path_lines("records", state_root / "dev" / "runs"))
    return "\n".join(lines)


def material_text(entry: dict, state_root: Path) -> str:
    """Format `hb-host add-material` result."""
    lines = [f"material {entry['material']}: hash {entry['hash'][:12]}"]
    if entry.get("note"):
        lines.extend(_wrap(entry["note"], indent="note:     ", subsequent="          "))
    lines.extend(_path_lines("records", state_root / "materials" / entry["material"]))
    return "\n".join(lines)


def limits_text(payload: dict) -> str:
    """Format `hb-host limits` output (current limits or changes)."""
    lines: list[str] = []
    if "changed" not in payload:
        for k in LIMIT_ORDER:
            if k in payload:
                lines.append(f"{k + ':':<15} {_limit_value(k, payload[k])}")
        return "\n".join(lines)
    changed = payload["changed"]
    if not changed:
        lines.append("no changes")
        for k in LIMIT_ORDER:
            if k in payload["limits"]:
                lines.append(f"{k + ':':<15} {_limit_value(k, payload['limits'][k])}")
        return "\n".join(lines)
    for k, diff in changed.items():
        before = _limit_value(k, diff["before"])
        after = _limit_value(k, diff["after"])
        lines.extend(_wrap(f"{before} -> {after}", indent=f"{k}: ", subsequent="  "))
    lines.append(f"recorded: #{payload['record']}")
    return "\n".join(lines)


def status_text(
    report_data: dict, *, in_use: dict | None, versions: int, state_root: Path,
    go: dict | None = None,
) -> str:
    """Format `hb-host status` on one screen (problems first and prominent)."""
    del state_root
    lines: list[str] = []
    ledger_probs = report_data["ledger"]["problems"]
    mat_probs = report_data["materials_problems"]
    if ledger_probs:
        lines.extend(_wrap("; ".join(ledger_probs), indent="PROBLEM ledger:    ", subsequent="  "))
    if mat_probs:
        lines.extend(_wrap("; ".join(mat_probs), indent="PROBLEM materials: ", subsequent="  "))

    if in_use:
        pid = f" (pid {in_use['pid']})" if in_use.get("pid") is not None else ""
        lines.extend(_wrap(f"{in_use.get('what', 'unknown')}{pid}", indent="in use:      ", subsequent="  "))
    else:
        lines.append("in use:      no")
    if go:
        pid = f" (pid {go['pid']})" if go.get("pid") is not None else ""
        lines.append(f"go:          running{pid}")

    dev = report_data["development"]
    limits = report_data["scenario"]["limits"]
    used_time = duration_text(dev["sessions"]["seconds"])
    lim_time = duration_text(limits.get("dev_seconds"), none_text="unlimited")
    reqs = report_data["costs"]["development"]["total"]["requests"]
    dev_budget = limits.get("dev_budget") or {}
    if "requests" in dev_budget:
        req_str = f"{reqs} / {dev_budget['requests']}"
    elif dev_budget:
        req_str = f"{reqs} (cap {_caps_text(dev_budget)})"
    else:
        req_str = f"{reqs} / unlimited"
    sess_n = dev["sessions"]["count"]
    lines.extend(_wrap(
        f"{sess_n} session(s), time {used_time} / {lim_time}, requests {req_str}",
        indent="settled:     " if dev.get('live') else "development: ",
        subsequent="             ",
    ))
    if live := dev.get('live'):
        left = duration_text(live['remaining_seconds'], none_text='unlimited')
        active = f" ({live['researcher']})" if live['researcher'] else ''
        lines.append(f"live:        {live['session']}{active}, {duration_text(live['seconds'])} elapsed, "
                     f"~{left} left, requests {live['requests'] if live['requests'] is not None else '?'}")
    if research := dev.get('researcher'):
        lines.append(f"researcher:  selected {research['selected']}, {research['versions']['count']} saved, "
                     f"solver fallback: {research['fallback'] or 'none'}")
    if shared := dev.get('experience'):
        lines.append(f"experience:  {shared['count']} snapshot(s) for review (hb-host experience)")

    deliv = report_data["delivery"]
    designations = deliv["designations"]
    last_des = designations[-1]["version"] if designations else "none"
    invalid_n = len(dev.get("invalid_runs") or ())
    invalid_part = f", {invalid_n} invalid" if invalid_n else ""
    reused = dev.get('reused_baseline', {}).get('count', 0)
    reuse_part = f", {reused} reused baseline" if reused else ""
    lines.extend(_wrap(
        f"{dev['runs']['count']} run(s) ({dev['baseline_runs']['count']} baseline{reuse_part}){invalid_part}, "
        f"{versions} version(s) saved, last designated: {last_des}",
        indent="             ",
        subsequent="             ",
    ))

    checks = deliv["checks"]
    delivered = deliv["delivered"]
    if not designations and not checks:
        lines.append("delivery:    none")
    else:
        if not checks:
            lines.append(f"delivery:    designated {last_des} (not checked)")
        else:
            shown = checks[-3:]
            note = f" (showing last {len(shown)} of {len(checks)})" if len(checks) > 3 else ""
            lines.append(f"delivery:    {len(checks)} check(s){note}")
            for c in shown:
                probs = f" ({'; '.join(c['problems'])})" if c.get("problems") else ""
                lines.extend(_wrap(
                    f"{c['version']}: {c['outcome']}{probs}",
                    indent="  ",
                    subsequent="    ",
                ))
        if delivered:
            lines.append(f"  accepted: {delivered['version']} ({delivered['hash'][:12]})")

    exams = report_data["exams"]
    refused = report_data["exams_refused"]
    if not exams and not refused:
        lines.append("exams:       none")
    else:
        for x in exams:
            lines.append(f"exam {x['exam']} ({x['status']}):")
            if progress := x.get('progress'):
                lines.append(f"  {progress['finished']}/{progress['total']} complete, "
                             f"{progress['attempts']} attempt(s)")
            if x["results"] is None:
                lines.append("  unfinished (no final results)")
            else:
                for name, res in x["results"].items():
                    lines.extend(_wrap(
                        f"{name}: agg={_num(res['aggregate'])}, counted={res['counted']}, "
                        f"no_score={res['no_score']}, empty={len(res['without_valid_run'])}",
                        indent="  ",
                        subsequent="    ",
                    ))
        if refused:
            lines.extend(_wrap(
                f"{len(refused)} refused (last: {refused[-1]['reason']})",
                indent="exams refused: ",
                subsequent="  ",
            ))
    return "\n".join(lines)


def deliver_text(record: dict, state_root: Path) -> str:
    """Format `hb-host deliver` result."""
    lines = [
        f"deliver {record['version']}: {record['outcome']}",
        f"hash:    {record['hash']}",
    ]
    if record["outcome"] != "passed":
        if record.get("problems"):
            lines.extend(_wrap("; ".join(record["problems"]), indent="reason:  ", subsequent="         "))
        if record.get("area") and record.get("run"):
            lines.extend(_path_lines("records", state_root / record["area"] / "runs" / record["run"]))
        else:
            lines.append("records: none (failed before trial)")
    elif record.get("area") and record.get("run"):
        lines.extend(_path_lines("records", state_root / record["area"] / "runs" / record["run"]))
    return "\n".join(lines)


def exam_text(record: dict, *, closed: bool = False) -> str:
    """Format `hb-host exam` (or `exam --close`) result."""
    status = "closed" if closed else "finished"
    lines = [f"exam {record['exam']} ({status}):"]
    for name, res in record["results"].items():
        lines.extend(_wrap(
            f"{name}: aggregate={_num(res['aggregate'])}, counted={res['counted']}, "
            f"no_score={res['no_score']}, empty={len(res['without_valid_run'])}",
            indent="  ",
            subsequent="    ",
        ))
    changed = record.get("changed_since_start") or []
    if changed:
        lines.extend(_wrap(", ".join(changed), indent="warning: changed since start: ", subsequent="  "))
    lines.append("report: hb-host report")
    return "\n".join(lines)


def verify_text(problems: dict) -> str:
    """Format `hb-host verify` result."""
    if not any(problems.values()):
        if 'experience_versions' in problems:
            return 'ok: ledger, materials, harness, researcher and experience versions verified'
        if 'researcher_versions' in problems:
            return 'ok: ledger, materials, harness and researcher versions verified'
        return "ok: ledger, materials, and harness versions verified"
    lines: list[str] = []
    for key in ("ledger", "materials", "harness_versions", "researcher_versions", "experience_versions", "baseline_import"):
        items = problems.get(key) or []
        if items:
            for item in items:
                lines.extend(_wrap(item, indent=f"PROBLEM {key}: ", subsequent="  "))
    return "\n".join(lines)


def develop_text(record: dict, state_root: Path) -> str:
    """Format `hb-host develop` session summary."""
    ar = record["agent_result"]
    if ar.get("timed_out"):
        outcome = "timed out"
    elif ar.get("exit_code") is None:
        outcome = "could not start"
    else:
        outcome = f"exit={ar['exit_code']}"
    usage = record.get("usage") or {}
    lines = _wrap(
        f"{outcome}, {duration_text(record.get('seconds'))}, "
        f"requests={usage.get('requests', 0)}, tokens={usage.get('total_tokens', 0)}",
        indent=f"session {record['session']} ({record['kind']}): ",
        subsequent="  ",
    )
    if ar.get("error"):
        lines.extend(_wrap(ar["error"], indent="error:   ", subsequent="         "))
    lines.extend(_path_lines("logs", state_root / "sessions" / record["session"]))
    return "\n".join(lines)


def go_text(result: dict, state_root: Path | None = None) -> str:
    """Format `hb-host go` result."""
    del state_root
    status = "done" if result.get("reached") else "FAILED"
    lines = _wrap(f"go (target={result['target']}): {status}", indent="", subsequent="  ")
    if result.get("stopped_at"):
        lines.append(f"stopped at: {result['stopped_at']}")
    if result.get("reason"):
        lines.extend(_wrap(result["reason"], indent="reason:     ", subsequent="            "))
    for step in result.get("steps", []):
        name = step["step"]
        res = step.get("result")
        if step.get("skipped"):
            summary = "skipped"
            if name == "exam" and isinstance(res, dict) and res.get("status") == "unfinished":
                summary = f"skipped ({res.get('exam', 'exam')} unfinished)"
            elif name == "deliver" and isinstance(res, dict) and res.get("version"):
                summary = f"skipped (accepted {res['version']})"
        elif name == "check" and isinstance(res, dict):
            summary = f"{res.get('check', 'check')}: {'ok' if res.get('ok') else 'FAILED'}"
        elif name == "baseline" and isinstance(res, dict):
            runs = len(res.get("runs") or ())
            miss = len(res.get("without_valid_run") or ())
            summary = f"{runs} run(s), {miss} without valid"
        elif name == "develop" and isinstance(res, dict):
            sess = len(res.get("sessions") or ())
            des = (res.get("designated") or {}).get("version") or "none"
            summary = f"{sess} session(s), last designated={des}"
        elif name == "deliver" and isinstance(res, dict):
            summary = f"{res.get('version', '?')}: {res.get('outcome', '?')}"
        elif name == "exam" and isinstance(res, dict):
            summary = f"{res.get('exam', 'exam')}: finished"
        else:
            summary = "ok"
        lines.extend(_wrap(summary, indent=f"  {name:<10} ", subsequent="             "))
    rep = result.get("report") or {}
    if rep.get("text"):
        lines.extend(_path_lines("report", rep["text"]))
    return "\n".join(lines)


def go_detach_text(result: dict) -> str:
    """Format `hb-host go --detach` result."""
    lines = _wrap(
        f"started in background (pid {result['pid']}, target={result['target']})",
        indent="go:     ",
        subsequent="        ",
    )
    lines.extend(_path_lines("log", result["log"]))
    if exp := result.get('experiment'):
        lines.append(f"Experiment {exp['id']} stops by {result['deadline']}. See hb-host results {exp['id']}.")
    return "\n".join(lines)


def export_text(result: dict) -> str:
    """Format `hb-host export` result."""
    lines = [
        f"exported {result['version']} (hash {result['hash'][:12]}, {result['files']} file(s))",
        *_path_lines("harness", result["harness"]),
        *_path_lines("readme", result["readme"]),
        "next:    set [solver] harness in the next project's project.toml, or see README.md",
    ]
    return "\n".join(lines)


_TASK_NEW_NOTES = {
    "instruction.md": "task prompt (empty: fill before tasks check)",
    "task.toml": "schema_version, artifacts, workdir",
    "environment/Dockerfile": "container image & public inputs",
    "solution/solve.sh": "reference solution (mode 0755)",
    "tests/test.sh": "verifier writing /logs/verifier/reward.txt (mode 0755)",
}


def tasks_new_text(result: dict) -> str:
    """Format `hb-host tasks new` result."""
    tid = result["task"]
    lines = [*_path_lines(f"task {tid}", result["folder"])]
    if result.get("defaults"):
        lines.extend(_path_lines("defaults", f"{result['defaults']} (merged under task.toml)"))
    lines.append("files:")
    for rel in result["files"]:
        note = _TASK_NEW_NOTES.get(rel, "")
        lines.append(f"  {rel:<24}{note}".rstrip())
    lines.extend(_wrap(
        f'add "{tid}" to project.toml [tasks], fill the files, then run hb-host tasks check, '
        f"hb-host setup, and hb-host tasks check --run {tid} --wrong DIR",
        indent="next:    ",
        subsequent="         ",
    ))
    return "\n".join(lines)
