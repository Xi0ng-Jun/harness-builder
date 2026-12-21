"""The report: raw facts only, each taken from the ledger (method-design section 10).

``build`` reads nothing but ledger entries, plus the delivered folder's manifest,
whose hash is on the ledger. Every figure carries the sequence numbers of the
entries it comes from (``record`` / ``records``), so it can be looked up in
``ledger/ledger.jsonl``. The only derived numbers are counts, sums of usage, and
the exam aggregates, which the exam itself recorded. Nothing is judged here.
"""
from __future__ import annotations

import hashlib
import json
from pathlib import Path

from . import baseline, check, delivery, display, evidence, exam, predictions
from .gateway import TOKEN_COUNTERS
from .harness_repo import HarnessError, tree_hash
from .ledger import now
from .materials import Materials
from .scenario import DELIVERED, WITHOUT_MODEL
from .state import State

DEV_AREA = "dev"
COUNTERS = ("requests", *TOKEN_COUNTERS, "total_tokens")


def _count(entries: list[dict]) -> dict:
    return {"count": len(entries), "records": [e["seq"] for e in entries]}


def _usage(entries: list[dict]) -> dict:
    """Model use summed over the entries that carry a usage record."""
    total, seqs = dict.fromkeys(COUNTERS, 0), []
    for e in entries:
        u = e["data"].get("usage")
        if u:
            for k in COUNTERS:
                total[k] += u.get(k, 0)
            seqs.append(e["seq"])
    return {**total, "records": seqs}


def _scenario(entries: list[dict], split: dict) -> dict:
    last = entries[-1]
    config = last["data"]["config"]
    return {"record": last["seq"], "path": last["data"]["path"], "hash": last["data"]["hash"],
            "split_record": split["seq"], "split_hash": split["data"]["hash"],
            "practice_tasks": split["data"]["split"]["practice"],
            "exam_tasks": split["data"]["split"]["exam"],
            "solver_model": config["models"]["solver"],
            "developer_model": config["models"]["developer"],
            "limits": config["limits"], "solver_settings": config.get("solver_settings", {}),
            "exam": config.get("exam")}


def _scenario_changes(entries: list[dict]) -> list[dict]:
    """What differed each time the scenario directory was found changed."""
    out = []
    for before, after in zip(entries, entries[1:]):
        a, b = before["data"]["config"], after["data"]["config"]
        la, lb = a.get("limits") or {}, b.get("limits") or {}
        out.append({"record": after["seq"], "time": after["time"],
                    # an empty list: only files other than scenario.json changed
                    "config_keys": sorted(k for k in set(a) | set(b) if a.get(k) != b.get(k)),
                    "limits": {k: {"before": la.get(k), "after": lb.get(k)}
                               for k in sorted(set(la) | set(lb)) if la.get(k) != lb.get(k)}})
    return out


def _delivery(state: State, named: list[dict], checks: list[dict]) -> dict:
    out = {"designations": [{"record": e["seq"], "time": e["time"], **e["data"]} for e in named],
           "checks": [{"record": e["seq"], "time": e["time"], **e["data"]} for e in checks],
           "delivered": None}
    passed = delivery.accepted(state)
    if passed is None:
        return out
    manifest = folder_matches = None
    try:
        folder = state.repo.path(passed["version"])
        folder_matches = tree_hash(folder) == passed["hash"]
        manifest = (folder / delivery.MANIFEST_NAME).read_bytes()
    except (HarnessError, OSError):
        pass
    out["delivered"] = {
        "record": passed["seq"], "version": passed["version"], "hash": passed["hash"],
        "folder_matches_hash": folder_matches,
        "manifest": None if manifest is None else manifest.decode(errors="replace"),
        "manifest_sha256": passed["manifest_sha256"],
        "manifest_matches_hash": manifest is not None and hashlib.sha256(
            manifest).hexdigest() == passed["manifest_sha256"]}
    return out


def _format_score(v) -> str:
    if v is None:
        return "—"
    if isinstance(v, float):
        return str(round(v, 6))
    return str(v)


def _format_delta(delta: float | None, *, approx: bool = False) -> str:
    if delta is None:
        return "—"
    val = round(float(delta), 6)
    if val == 0.0:
        text = "0"
    elif val > 0:
        text = f"+{val}"
    else:
        text = f"{val}"
    return f"{text}*" if approx else text


def comparison_headers(exam_data: dict) -> list[str]:
    agg_name = (exam_data.get("settings") or {}).get("aggregate", "—")
    tasks = exam_data.get("tasks") or []
    return ["对象", "版本", "模型", f"汇总（{agg_name}）", "相对基线", *tasks, "耗时", "请求数", "Token"]


def build_exam_comparison(
    start: dict,
    exam_runs: list[dict],
    end: dict | None,
    run_entries: dict[tuple[str, str], dict],
) -> dict:
    """Build comparison rows for one exam without opening State, Scenario, or locks."""
    objects = start.get("objects") or []
    tasks = start.get("tasks") or []
    settings = start.get("settings") or {}
    repeats = settings.get("repeats", 1)
    agg_name = settings.get("aggregate", "mean")
    agg_fn = exam.AGGREGATE.get(agg_name)
    failure_score = settings.get("failure_score", 0)
    results = (end.get("data") or {}).get("results") if end else None

    preferred = (DELIVERED, "baseline", WITHOUT_MODEL)
    by_name = {o["name"]: o for o in objects}
    ordered = [n for n in preferred if n in by_name]
    ordered.extend(o["name"] for o in objects if o["name"] not in preferred)

    if "baseline" in by_name:
        baseline_name = "baseline"
    else:
        others = [o["name"] for o in objects if o["name"] not in (DELIVERED, WITHOUT_MODEL)]
        baseline_name = others[0] if len(others) == 1 else None

    attempts: dict[tuple[int, str, str], list[dict]] = {}
    for d in exam_runs:
        attempts.setdefault((d["repeat"], d["task"], d["object"]), []).append(d)

    rows = []
    for name in ordered:
        obj = by_name[name]
        seconds_sum = 0.0
        finished_runs = 0
        requests_sum = 0
        tokens_sum = 0
        usage_runs = 0
        task_scores: dict[str, float | None] = {}
        for task in tasks:
            vals = []
            for repeat in range(1, repeats + 1):
                slot_runs = attempts.get((repeat, task, name), [])
                for d in slot_runs:
                    finished = run_entries.get((d.get("area"), d.get("run")))
                    if finished is not None:
                        fdata = finished.get("data") or {}
                        sec = (fdata.get("run_result") or {}).get("seconds")
                        if sec is not None:
                            seconds_sum += sec
                            finished_runs += 1
                        u = fdata.get("usage")
                        if u is not None:
                            usage_runs += 1
                            requests_sum += u.get("requests", 0)
                            tokens_sum += u.get("total_tokens", 0)
                if slot_runs:
                    last = slot_runs[-1]
                    if last["outcome"] == "scored":
                        vals.append(last["score"])
                    elif last["outcome"] == "no_score":
                        vals.append(failure_score)
            task_scores[task] = agg_fn(vals) if (vals and agg_fn is not None) else None

        if results is not None and name in results:
            res = results[name]
            agg = res.get("aggregate")
            has_missing = bool(res.get("no_score", 0) or len(res.get("without_valid_run") or ()))
        else:
            agg = None
            has_missing = False

        rows.append({
            "object": name,
            "version": obj.get("version"),
            "model": obj.get("model", True),
            "aggregate": agg,
            "delta": None,
            "delta_approx": False,
            "delta_text": "—",
            "tasks": task_scores,
            "seconds": round(seconds_sum, 3) if finished_runs > 0 else None,
            "finished_runs": finished_runs,
            "requests": requests_sum if usage_runs > 0 else None,
            "total_tokens": tokens_sum if usage_runs > 0 else None,
            "usage_runs": usage_runs,
            "_has_missing": has_missing,
        })

    base_row = next((r for r in rows if r["object"] == baseline_name), None) if baseline_name else None
    base_agg = base_row["aggregate"] if (results is not None and base_row is not None) else None
    base_missing = base_row["_has_missing"] if base_row is not None else False
    for row in rows:
        has_missing = row.pop("_has_missing")
        if (
            results is None
            or baseline_name is None
            or row["object"] == baseline_name
            or row["aggregate"] is None
            or base_agg is None
        ):
            continue
        delta = round(float(row["aggregate"]) - float(base_agg), 6)
        if delta == 0.0:
            delta = 0.0
        approx = bool(has_missing or base_missing)
        row["delta"] = delta
        row["delta_approx"] = approx
        row["delta_text"] = _format_delta(delta, approx=approx)

    return {"baseline": baseline_name, "rows": rows}


def _exam(sitting: dict, run_entries: dict) -> dict:
    start, end = sitting["start"]["data"], sitting["end"]
    failure_score = start["settings"]["failure_score"]
    attempts = {}
    for e in sitting["runs"]:
        d = e["data"]
        attempts.setdefault((d["repeat"], d["task"], d["object"]), []).append(e)
    scores: dict = {}
    costs = {o["name"]: {"seconds": 0.0, **dict.fromkeys(COUNTERS, 0), "runs": 0}
             for o in start["objects"]}
    upstream_errors = {o["name"]: 0 for o in start["objects"]}
    sent: dict = {o["name"]: {} for o in start["objects"]}  # parameter group -> requests
    slots = exam.slots(start)
    completed = 0
    for slot in slots:
        repeat, task, name = slot
        rows = []
        for e in attempts.get(slot, []):
            d = e["data"]
            finished = run_entries.get((d["area"], d["run"]))
            usage = (finished["data"].get("usage") or {}) if finished else {}
            seconds = finished["data"]["run_result"]["seconds"] if finished else None
            err = usage.get("upstream_errors")
            if type(err) is int:
                upstream_errors[name] += err
            rows.append({"attempt": d["attempt"], "outcome": d["outcome"], "score": d["score"],
                         "run": f"{d['area']}/runs/{d['run']}", "record": e["seq"],
                         "run_record": finished["seq"] if finished else None,
                         "run_seconds": seconds,
                         "upstream_errors": err,
                         "usage": {k: usage[k] for k in COUNTERS if k in usage}})
            cost = costs[name]
            cost["runs"] += 1
            cost["seconds"] = round(cost["seconds"] + (seconds or 0), 3)
            for k in COUNTERS:
                cost[k] += usage.get(k, 0)
            for g in usage.get("request_params", []):
                key = json.dumps(g["params"], sort_keys=True)
                sent[name][key] = sent[name].get(key, 0) + g["requests"]
        last = rows[-1]["outcome"] if rows else None
        if rows and (last != 'invalid' or len(rows) > start['settings']['invalid_reruns']):
            completed += 1
        counts = (rows[-1]["score"] if last == "scored"
                  else failure_score if last == "no_score" else None)
        scores.setdefault(name, {}).setdefault(task, []).append(
            {"repeat": repeat, "counts": counts, "attempts": rows})
    return {"exam": start["exam"], "record": sitting["start"]["seq"],
            "progress": dict(finished=completed, total=len(slots), attempts=len(sitting['runs'])),
            "time": sitting["start"]["time"],
            "status": "unfinished" if end is None else end["kind"].removeprefix("exam_"),
            "objects": start["objects"], "tasks": start["tasks"], "settings": start["settings"],
            "limits": start["limits"], "solver_model": start["solver_model"],
            "solver_settings": start["solver_settings"], "scores": scores,
            "results": end["data"]["results"] if end else None,
            "results_record": end["seq"] if end else None,
            "changed_since_start": end["data"]["changed_since_start"] if end else None,
            "costs": costs,
            "upstream_errors": upstream_errors,
            "comparison": build_exam_comparison(
                start, [e["data"] for e in sitting["runs"]], end, run_entries
            ),
            # what the runs of each object asked the model for besides the conversation
            # (params null: further groups counted together by the model exit)
            "request_params": {name: [{"params": json.loads(k), "requests": n}
                                      for k, n in sorted(groups.items(),
                                                         key=lambda kv: (-kv[1], kv[0]))]
                               for name, groups in sent.items()}}


def build(state: State) -> dict:
    ledger = state.ledger
    entries = ledger.entries()
    kinds: dict[str, list[dict]] = {}
    for e in entries:
        kinds.setdefault(e["kind"], []).append(e)

    def of(kind: str, area: str | None = None) -> list[dict]:
        return [e for e in kinds.get(kind, []) if area is None or e["data"].get("area") == area]

    def asked(kind: str, wanted: bool) -> list[dict]:
        """Runs in the developer's records folder: its own (False) or the baseline's (True)."""
        return [e for e in of(kind, DEV_AREA)
                if (e["data"].get("pool") == baseline.POOL) == wanted]

    runs = of("run_finished")
    dev_runs, base_runs = asked("run_finished", False), asked("run_finished", True)
    reused = [e for e in base_runs if e['data'].get('imported')]
    base_runs = [e for e in base_runs if not e['data'].get('imported')]
    developer, dev_run_use = _usage(of("dev_session_finished")), _usage(
        dev_runs + asked("run_aborted", False))
    sessions = of("dev_session_finished")
    research = {}
    practice = set(of('split_locked')[0]['data']['split']['practice'])
    if observed := predictions.history(entries, practice, with_records=True):
        research['predictions'] = []
        for row in observed:
            prediction = row.pop('prediction')
            expect = prediction['expect']
            bounds = {k: expect[k] for k in ('min', 'max', 'metric', 'revises') if k in expect}
            if 'alternatives' in expect:
                bounds['alternatives'] = [{k: c[k] for k in ('min', 'max') if k in c} for c in expect['alternatives']]
                bounds['matches'] = prediction['matches']
            research['predictions'].append({**row, **bounds, 'outcome': prediction['outcome'],
                                            'actual': prediction['actual'], 'reason': prediction.get('reason')})
        if named := of('delivery_designated'):
            last = named[-1]
            version = last['data']['version']
            gaps = evidence.misses_without_rerun(entries[:last['seq']], practice, version)
            research['last_nomination'] = dict(version=version, record=last['seq'], misses_without_rerun=gaps)
    if shared := of('experience_saved'):
        research['experience'] = _count(shared)
    if reviews := of('experience_reviewed'):
        research['experience_reviews'] = [dict(record=e['seq'], **{k: e['data'][k] for k in
                                          ('material', 'hash', 'decision', 'sources')}) for e in reviews]
    if saved := of('researcher_saved'):
        selections, fallbacks = of('researcher_selected'), of('delivery_fallback')
        finished = {e['data']['session']: e for e in sessions}
        launches = []
        for start in of('dev_session_started'):
            info = start['data']
            if 'researcher' not in info:
                continue
            row = dict(session=info['session'], researcher=info['researcher'], records=[start['seq']])
            if end := finished.get(info['session']):
                data = end['data']
                row['records'].append(end['seq'])
                row.update(rolled_back=data.get('rolled_back', False), seconds=data['seconds'],
                           exit_code=data.get('agent_result', {}).get('exit_code'),
                           requests=(data.get('usage') or {}).get('requests'))
            launches.append(row)
        research['researcher'] = dict(
            sessions=launches,
            selected=selections[-1]['data']['version'] if selections else 'r0',
            versions=_count(saved), selections=_count(selections),
            fallback=fallbacks[-1]['data']['version'] if fallbacks else None)
    return {
        "generated": now(),
        "ledger": {"entries": len(entries), "last_hash": entries[-1]["hash"] if entries else "",
                   "problems": ledger.verify()},
        "materials_problems": Materials(state.root / "materials", ledger, create=False).verify(),
        "scenario": _scenario(of("scenario"), of("split_locked")[0]),
        "exams": [_exam(s, {(e["data"]["area"], e["data"]["run"]): e for e in runs})
                  for s in exam.sittings(ledger)],
        "exams_refused": [{"record": e["seq"], "time": e["time"], "reason": e["data"]["reason"]}
                          for e in of("exam_refused")],
        "costs": {
            "development": {
                "developer_agent": developer, "runs": dev_run_use,
                "total": {k: developer[k] + dev_run_use[k] for k in COUNTERS}},
            "baseline": _usage(base_runs + asked("run_aborted", True)),
            "delivery_trials": _usage(of("run_finished", delivery.TRIAL_AREA)),
            "access_checks": _usage([e for e in runs if e["data"]["area"].startswith(
                check.AREA + "/")])},
        "development": {
            **research,
            "sessions": {**_count(sessions), "seconds": round(
                sum(e["data"]["seconds"] for e in sessions), 3)},
            "baseline_runs": _count(base_runs),
            "reused_baseline": _count(reused),
            "runs": _count(dev_runs),
            "runs_refused": _count(of("run_refused", DEV_AREA)),
            "runs_aborted": _count(asked("run_aborted", False)),
            "scorings": _count(of("score_finished", DEV_AREA)),
            "environment_commands": _count(of("enter_finished", DEV_AREA)),
            "materials_added": _count(of("material_added")),
            "scenario_changes": _scenario_changes(of("scenario")),
            "stops_requested": _count(of("stop_requested")),
            "invalid_runs": [{"record": e["seq"], "run": f"{e['data']['area']}/runs/"
                              f"{e['data']['run']}", "task": e["data"]["task"],
                              "reason": e["data"]["invalid"].get("reason", "")}
                             for e in runs if e["data"]["invalid"]["verdict"] == "invalid"],
            "invalid_checks_failed": _count(
                [e for e in runs if e["data"]["invalid"]["verdict"] == "check_error"])},
        "delivery": _delivery(state, of("delivery_designated"), of("delivery_checked")),
    }


def _refs(seqs) -> str:
    seqs = [] if seqs is None else [seqs] if isinstance(seqs, int) else list(seqs)
    if not seqs:
        return ""
    shown = ", ".join(f"#{n}" for n in seqs[:8]) + (f", ... (共 {len(seqs)} 条)"
                                                    if len(seqs) > 8 else "")
    return f" [{shown}]"


def _number(v) -> str:
    return "-" if v is None else json.dumps(v)


def _usage_text(u: dict) -> str:
    return ", ".join(f"{k} {u.get(k, 0)}" for k in COUNTERS)


def _md_cell(value) -> str:
    return str(value).replace("\n", " ").replace("|", "\\|")


def _md_table(headers: list[str], rows: list[list[str]]) -> list[str]:
    lines = [
        "| " + " | ".join(_md_cell(h) for h in headers) + " |",
        "| " + " | ".join("---" for _ in headers) + " |",
    ]
    for row in rows:
        lines.append("| " + " | ".join(_md_cell(c) for c in row) + " |")
    return lines


_EXAM_STATUS_ZH = {"unfinished": "未完成", "finished": "已完成", "closed": "已按现状关闭"}
_OUTCOME_ZH = {"scored": "已得分", "no_score": "无正式分", "invalid": "无效"}
_DELIV_ZH = {"passed": "通过", "failed": "未通过", "invalid": "无效"}


def render(r: dict) -> str:
    """The report in Chinese Markdown. ``[#n]`` names the ledger entry a figure comes from."""
    sc, dev, costs, deliv = r["scenario"], r["development"], r["costs"], r["delivery"]
    out = [
        "# 报告",
        "",
        f"生成时间（UTC）：{r['generated']}。各项数字后的 `[#序号]` 表示它在总账本中的记录序号。",
        "",
        "## 对比汇总",
        "",
    ]
    if not r["exams"]:
        out += ["尚未进行考试。", ""]
    else:
        latest = r["exams"][-1]
        if len(r["exams"]) > 1:
            out += [f"最新考试：{latest['exam']}。", ""]
        if latest["status"] == "unfinished":
            out += ["考试未完成（暂无最终汇总）。", ""]
        comp = latest.get("comparison") or build_exam_comparison(
            {
                "objects": latest["objects"],
                "tasks": latest["tasks"],
                "settings": latest["settings"],
            },
            [],
            {"data": {"results": latest["results"]}} if latest["results"] is not None else None,
            {},
        )
        headers = comparison_headers(latest)
        table_rows = []
        for row in comp["rows"]:
            task_cells = [_format_score(row["tasks"].get(t)) for t in latest.get("tasks", [])]
            dur_str = (
                display.duration_text(row["seconds"], none_text="—")
                if row["finished_runs"] > 0
                else "—"
            )
            req_str = str(row["requests"]) if row["usage_runs"] > 0 else "—"
            tok_str = str(row["total_tokens"]) if row["usage_runs"] > 0 else "—"
            table_rows.append([
                row["object"],
                row["version"] or "—",
                "允许" if row["model"] else "禁用",
                _format_score(row["aggregate"]),
                row["delta_text"],
                *task_cells,
                dur_str,
                req_str,
                tok_str,
            ])
        out += _md_table(headers, table_rows)
        out.append("")
        if comp["baseline"] is None:
            out += ["本次考试没有基线对象。", ""]
        if any(row.get("delta_approx") for row in comp["rows"]):
            out += ["注：带 * 的差值表示参与对比的一方存在无正式分或无效缺失的运行。", ""]
        err_totals = latest.get("upstream_errors") or {}
        if any(type(v) is int and v > 0 for v in err_totals.values()):
            parts = [f"{row['object']} {err_totals[row['object']]}"
                     for row in comp["rows"] if row["object"] in err_totals]
            for k, v in err_totals.items():
                if all(row["object"] != k for row in comp["rows"]):
                    parts.append(f"{k} {v}")
            out += [f"注：本次考试上游错误合计：{'，'.join(parts)}。", ""]

    out += [
        "## 详细记录",
        "",
        "### 概览",
        "",
        f"- 场景目录：{sc['path']}（哈希 {sc['hash']}）{_refs(sc['record'])}",
        f"- 划分哈希：{sc['split_hash']}{_refs(sc['split_record'])}；"
        f"练习题 {len(sc['practice_tasks'])} 道，考试题 {len(sc['exam_tasks'])} 道",
        f"- 做题模型：{sc['solver_model']}；开发模型：{sc['developer_model']}",
        f"- 固定设置：{json.dumps(sc['solver_settings'], sort_keys=True, ensure_ascii=False)}",
        f"- 限额：{json.dumps(sc['limits'], sort_keys=True, ensure_ascii=False)}",
        f"- 考试设置：{json.dumps(sc['exam'], sort_keys=True, ensure_ascii=False)}",
        f"- 总账本：{r['ledger']['entries']} 条记录；发现问题：{r['ledger']['problems'] or '无'}",
        f"- 参考资料：发现问题：{r['materials_problems'] or '无'}",
        "",
        "### 成绩明细",
        "",
    ]
    if not r["exams"]:
        out += ["尚未进行考试。", ""]
    for x in r["exams"]:
        status_zh = _EXAM_STATUS_ZH.get(x["status"], x["status"])
        out += [
            f"#### 考试 {x['exam']}（{status_zh}）{_refs(x['record'])}",
            "",
            f"考试设置：{json.dumps(x['settings'], sort_keys=True, ensure_ascii=False)}",
            f"固定设置：{json.dumps(x['solver_settings'], sort_keys=True, ensure_ascii=False)}",
            "",
        ]
        for o in x["objects"]:
            out += [
                f"- {o['name']}：外挂 {o['version']}，哈希 {o['hash']}"
                + ("" if o.get("model", True) else "；已禁用模型调用")
            ]
        out += ["", "每次运行的正式分数（对象、题目、轮次、尝试）：", ""]
        for name, tasks in x["scores"].items():
            for task, repeats in tasks.items():
                for rep in repeats:
                    for a in rep["attempts"]:
                        outcome_zh = _OUTCOME_ZH.get(a["outcome"], a["outcome"])
                        err_val = a.get("upstream_errors")
                        err_str = "—" if err_val is None else str(err_val)
                        out.append(
                            f"- {name} / {task} / 第 {rep['repeat']} 次 / 尝试 {a['attempt']}："
                            f"{outcome_zh}（{a['outcome']}），分数 {_number(a['score'])}，"
                            f"{a['run']}，上游错误 {err_str}{_refs(a['record'])}"
                        )
                    if not rep["attempts"]:
                        out.append(f"- {name} / {task} / 第 {rep['repeat']} 次：未运行")
        out += [
            "",
            "各对象发往模型的请求参数（除对话内容外的全部字段；被拒绝的请求不计入）：",
            "",
        ]
        for name, groups in x.get("request_params", {}).items():
            if not groups:
                out.append(f"- {name}：未向模型发出请求")
            for g in groups:
                what = ("其他参数" if g["params"] is None
                        else json.dumps(g["params"], sort_keys=True, ensure_ascii=False))
                out.append(f"- {name}：{g['requests']} 次请求，参数 {what}")
        out.append("")
        if x["results"] is None:
            out += ["考试未完成；暂无汇总分数。", ""]
        else:
            out += [
                f"汇总（按 {x['settings']['aggregate']} 计算有效分数；"
                f"无正式分的运行记 {_number(x['settings']['failure_score'])} 分；"
                f"无效运行不计入）{_refs(x['results_record'])}：",
                "",
            ]
            for name, res in x["results"].items():
                line = (
                    f"- {name}：{_number(res['aggregate'])}（共 {res['counted']} 次有效运行，"
                    f"其中 {res['no_score']} 次无正式分"
                )
                if res["without_valid_run"]:
                    line += f"；无有效运行：{json.dumps(res['without_valid_run'], ensure_ascii=False)}"
                line += "）"
                out.append(line)
            out.append("")
            if x["changed_since_start"]:
                out += [f"考试期间发生变化的外挂目录：{x['changed_since_start']}", ""]
    for e in r["exams_refused"]:
        out.append(f"- 考试被拒绝 {e['time']}：{e['reason']}{_refs(e['record'])}")
    if r["exams_refused"]:
        out.append("")

    agent, asked = costs["development"]["developer_agent"], costs["development"]["runs"]
    out += [
        "### 花费明细",
        "",
        f"- 开发前基线运行：{_usage_text(costs['baseline'])}{_refs(costs['baseline']['records'])}",
        f"- 开发阶段，开发 agent：{_usage_text(agent)}{_refs(agent['records'])}",
        f"- 开发阶段，发起的运行：{_usage_text(asked)}{_refs(asked['records'])}",
        f"- 开发阶段总计：{_usage_text(costs['development']['total'])}",
        f"- 开发耗时：{dev['sessions']['seconds']} 秒，共 {dev['sessions']['count']} 次会话"
        f"{_refs(dev['sessions']['records'])}",
        f"- 交付试跑：{_usage_text(costs['delivery_trials'])}"
        f"{_refs(costs['delivery_trials']['records'])}",
        f"- 接入检查运行：{_usage_text(costs['access_checks'])}"
        f"{_refs(costs['access_checks']['records'])}",
    ]
    for x in r["exams"]:
        for name, tasks in x["scores"].items():
            for task, repeats in tasks.items():
                for rep in repeats:
                    for a in rep["attempts"]:
                        out.append(
                            f"- 考试 {x['exam']}，{name} / {task} / 第 {rep['repeat']} 次 / "
                            f"尝试 {a['attempt']}：{_number(a['run_seconds'])} 秒，"
                            f"{_usage_text(a['usage'])}{_refs(a['run_record'])}"
                        )
            c = x["costs"][name]
            out.append(
                f"- 考试 {x['exam']}，{name}，全部 {c['runs']} 次运行：{c['seconds']} 秒，"
                f"{_usage_text(c)}"
            )
    out.append("")

    out += ["### 开发过程", ""]
    if observed := dev.get('predictions'):
        labels = {'met': '符合', 'missed': '偏离', 'unknown': '无法判断'}
        out.append('实验前的预测与观察（最近 5 条，完整记录见 JSON；不是评分或因果判定）：')
        out.append('')
        for row in observed[:5]:
            kind = '产物评分' if row['kind'] == 'score' else '缩时试跑' if row.get('shortened') else '做题运行'
            link = f"，修正 {row['revises']}" if 'revises' in row else ''
            label = labels[row['outcome']]
            if 'matches' in row:
                matches = row['matches']
                label = ('无有效读数' if matches is None else '均未命中' if not matches
                         else '命中 ' + '、'.join(map(str, matches)))
                label = f"{1 + len(row['alternatives'])} 个预测区间（0 为原预测）：{label}"
            out.append(f"- {row['id']}（{kind}{link}）：{label}{_refs(row['records'])}")
        nomination = dev.get('last_nomination', {})
        if gaps := nomination.get('misses_without_rerun'):
            examples = '、'.join(f"{row['task']} ({row['id']})" for row in gaps[:5])
            out.append(f"- 截至最后提名{_refs(nomination['record'])}，{nomination['version']} 在预测偏离后"
                       f"未再完整试跑并取得有效分数的练习有 {len(gaps)} 道：{examples}。")
        out.append('')
    if shared := dev.get('experience'):
        out.append(f"- 待审阅的研究经验：{shared['count']} 份{_refs(shared['records'])}，用 `hb-host experience` 查看。")
    if reviews := dev.get('experience_reviews'):
        out.append('- 材料适用性判断（开发者自述，最近 5 条，不代表实际使用或效果）：')
        for row in reviews[-5:]:
            refs = '、'.join(s['id'] for s in row['sources']) or '未引用练习'
            out.append(f"  - {row['material']}：{row['decision']}（{refs}）{_refs(row['record'])}")
    if research := dev.get('researcher'):
        out.append(f"- 开发 Agent 选定版本：{research['selected']}；已保存 "
                   f"{research['versions']['count']} 个版本{_refs(research['versions']['records'])}；"
                   f"超时保底：{research['fallback'] or '未指定'}")
        for row in research.get('sessions', [])[-5:]:
            state = '未记录结束' if 'exit_code' not in row else '已回退' if row['rolled_back'] else '已结束'
            out.append(f"- 会话 {row['session']} 使用 {row['researcher']} 启动：{state}"
                       f"（开发请求 {row.get('requests') if row.get('requests') is not None else '未知'}）"
                       f"{_refs(row['records'])}")
    for label, key in (
        ("开发前基线运行次数", "baseline_runs"),
        ("开发运行次数", "runs"),
        ("被拒绝的运行次数", "runs_refused"),
        ("中止的运行次数", "runs_aborted"),
        ("单独判卷次数", "scorings"),
        ("环境命令次数", "environment_commands"),
        ("添加参考资料次数", "materials_added"),
        ("请求停止次数", "stops_requested"),
        ("无效判定本身出错的运行次数", "invalid_checks_failed"),
    ):
        out.append(f"- {label}：{dev[key]['count']}{_refs(dev[key]['records'])}")
    out.append(f"- 场景目录变更次数：{len(dev['scenario_changes'])}")
    for c in dev["scenario_changes"]:
        what = (f"配置键 {c['config_keys']}" if c["config_keys"]
                else "除配置外的其他文件")
        limits = "".join(f"；{k}: {_number(v['before'])} -> {_number(v['after'])}"
                         for k, v in c["limits"].items())
        out.append(f"  - {c['time']}：{what}{limits}{_refs(c['record'])}")
    out.append(f"- 无效运行次数：{len(dev['invalid_runs'])}")
    for i in dev["invalid_runs"]:
        out.append(f"  - {i['run']} (task {i['task']})：{i['reason']}{_refs(i['record'])}")
    out.append("")

    out += ["### 交付外挂", ""]
    for d in deliv["designations"]:
        out.append(f"- 提名交付 {d['time']}：{d['version']}，哈希 {d['hash']}{_refs(d['record'])}")
    for c in deliv["checks"]:
        outcome_zh = _DELIV_ZH.get(c["outcome"], c["outcome"])
        out.append(
            f"- 交付检查 {c['time']}：{c['version']} {outcome_zh}（{c['outcome']}）"
            + (f"（{'; '.join(c['problems'])}）" if c["problems"] else "")
            + f"{_refs(c['record'])}"
        )
    d = deliv["delivered"]
    if d is None:
        out += [
            "",
            "已提名但尚无版本通过交付检查。" if deliv["designations"] else "尚未交付任何版本。",
            "",
        ]
    else:
        out += [
            "",
            f"已交付：{d['version']}，哈希 {d['hash']}{_refs(d['record'])}",
            f"存储目录与记录哈希一致：{_number(d['folder_matches_hash'])}；"
            f"MANIFEST 与记录哈希一致：{_number(d['manifest_matches_hash'])}",
            "",
            "交付时的 MANIFEST.md：",
            "",
            "~~~~",
            (d["manifest"] or "").rstrip("\n"),
            "~~~~",
            "",
        ]
    return "\n".join(out)


def write(state: State) -> tuple[Path, Path]:
    """Write ``report/report.json`` and ``report/report.md`` in the state directory."""
    r = build(state)
    d = state.root / "report"
    d.mkdir(exist_ok=True)
    (d / "report.json").write_text(json.dumps(r, indent=1))
    (d / "report.md").write_text(render(r))
    return d / "report.json", d / "report.md"
