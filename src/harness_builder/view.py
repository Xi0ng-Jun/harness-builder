"""A point-in-time, read-only view of one development. No State, Ledger or locks."""
from __future__ import annotations

import difflib
import hashlib
import html
import json
import math
import os
import re
import stat
import tempfile
from collections import defaultdict
from datetime import datetime, timezone
from pathlib import Path

from . import display, evidence, report

MISSING = "缺失（missing）"
DASH = "—"
POOL_NAMES = {"baseline": "基线", "developer": "开发 agent", "dev": "开发运行",
              "delivery": "交付检查", "check": "接入检查", "exam": "考试", "side": "旁测"}


def _e(value) -> str:
    return html.escape(str(value) if value is not None else DASH)


def _table(headers, rows, num=(), nowrap=(), wide=(), mid=()) -> str:
    """Cells are plain text, including cells assembled from several records; only _Raw passes through."""
    def cell(tag, i, v):
        name = 'num' if i in num else 'nw' if i in nowrap else 'wide' if i in wide else 'mid' if i in mid else ''
        cls = f' class="{name}"' if name else ''
        return f'<{tag}{cls}>{v if isinstance(v, _Raw) else _e(v)}</{tag}>'
    head = "".join(cell('th', i, v) for i, v in enumerate(headers))
    body = "".join("<tr>" + "".join(cell('td', i, v) for i, v in enumerate(row)) + "</tr>" for row in rows)
    return f'<div class="scroll"><table><thead><tr>{head}</tr></thead><tbody>{body}</tbody></table></div>'


def _path(root: Path, *parts) -> Path:
    """State records name relative paths. Never follow a link supplied by a harness."""
    path = root
    for name in parts:
        rel = Path(name)
        if rel.is_absolute() or ".." in rel.parts:
            raise ValueError(f"不安全的路径：{name}")
        for part in rel.parts:
            path = path / part
            if path.is_symlink():
                raise ValueError(f"不读取符号链接：{path}")
    return path


def _json_lines(path: Path):
    if not stat.S_ISREG(path.stat().st_mode):
        raise ValueError(f"不是普通文件：{path}")
    with path.open("rb") as f:
        for number, line in enumerate(f, 1):
            if not line.strip():
                continue
            try:
                obj = json.loads(line)
            except ValueError:
                if not line.endswith(b'\n'):  # Only an unterminated tail may still be mid-write.
                    return
                raise ValueError(f"{path}:{number}: 无法读取 JSON") from None
            if not isinstance(obj, dict):
                raise ValueError(f"{path}:{number}: 不是 JSON 对象")
            yield obj


def _elapsed(timestamp, now: datetime):
    try:
        return max(0, int((now - datetime.fromisoformat(timestamp)).total_seconds()))
    except (ValueError, TypeError, OverflowError):
        return None


def _lock_text(root):
    try:
        path = _path(root, "busy.lock")
        if not stat.S_ISREG(path.stat().st_mode):
            return "无法读取 busy.lock"
        text = path.read_text(encoding="utf-8").strip()
        if not text:
            return "busy.lock 为空"
        data = json.loads(text)
        pid = data["pid"]
        exists = "无法确认此 PID 是否存在"
        if type(pid) is int and pid > 0:
            try:
                os.kill(pid, 0)  # existence only, sends no signal
                exists = "此 PID 在本机存在"
            except ProcessLookupError:
                exists = "此 PID 在本机不存在"
            except PermissionError:
                exists = "此 PID 在本机存在（无权限）"
            except (OverflowError, OSError):
                pass
        return f"busy.lock 写的是 {data['what']}，pid {pid}；{exists}"
    except FileNotFoundError:
        return f"busy.lock：{MISSING}"
    except (ValueError, KeyError, TypeError, OSError):
        return "无法读取 busy.lock 的内容"


# Identity fields for matching overlapping operations (r0001 alone is not unique).
OPERATIONS = {"run": ("运行", "run"), "score": ("判卷", "score"), "enter": ("环境命令", "enter"),
              "dev_session": ("开发会话", "session"), "op": ("操作请求", "id"),
              "check": ("接入检查", "check"), "exam": ("考试", "exam"),
              "delivery": ("交付检查", "designation")}


def _pending(entries):
    pending = {}
    for e in entries:
        op, _, action = e['kind'].rpartition('_')
        if op not in OPERATIONS:
            continue
        d = e['data']
        key = (op, d.get('area') if op in ('run', 'score', 'enter') else None,
               d.get(OPERATIONS[op][1]))
        if action in ('started', 'request', 'frozen'):
            pending[key] = e
        elif action in ('finished', 'aborted', 'done', 'closed', 'checked'):
            pending.pop(key, None)
    return pending


def _costs(entries):
    buckets = defaultdict(list)
    for e in entries:
        d = e['data']
        if e['kind'] == 'dev_session_finished':
            pool = 'developer'
        elif e['kind'] in ('run_aborted', 'run_finished'):
            area = d.get('area', 'dev')
            pool = d.get('pool') or ('delivery' if area == 'dev/trial' else area.split('/')[0])
        else:
            continue
        buckets[pool].append(e)
    return {p: report._usage(buckets[p]) for p in dict.fromkeys([*POOL_NAMES, *buckets])}


def _live_usage(root, entries, session):
    """Count requests for this session's credentials, not others at the same UTC second.

    Only owners not yet settled on the ledger are added to the budget estimate.
    The session total also includes its already finished runs.
    """
    owners = {"developer/" + session['data']['session']}
    settled = set()
    for e in entries:
        d = e['data']
        if (e['seq'] >= session['seq'] and e['kind'] in ('run_started', 'run_finished', 'run_aborted')
                and d.get('area') == 'dev' and d.get('pool', 'dev') == 'dev'):
            owner = f"dev/runs/{d['run']}"
            owners.add(owner)
            if e['kind'] != 'run_started':
                settled.add(owner)
    extra = dict.fromkeys(report.COUNTERS, 0)
    requests = 0
    try:
        for row in _json_lines(_path(root, 'model-requests.jsonl')):
            if row.get('owner') not in owners or row.get('pool', 'dev') != 'dev':
                continue
            requests += row.get('requests', 0)
            if row['owner'] not in settled:
                for k in extra:
                    extra[k] += row.get(k, 0)
    except (ValueError, OSError):
        return None, {}
    return requests, extra


def _latest(entries, event):
    """Most recent state of each run/scoring, retaining original insertion order."""
    return {(e['data']['area'], e['data'][event]): e for e in entries
            if e['kind'] in (event + '_started', event + '_aborted', event + '_finished')}


def _score(root, spec, area, folder, ident):
    """(text, number or None). Same finite-number rule as Scenario.score_value, without a scenario."""
    try:
        path = _path(root, area, folder, ident, 'score', spec['file'])
        if not stat.S_ISREG(path.stat().st_mode):
            return '无法读取分数', None
        text = path.read_text(encoding='utf-8')
        if 'key' in spec:
            value = json.loads(text)
            for key in spec['key'].split('.'):
                value = value[key]
            if not isinstance(value, (int, float)):
                return '无法读取分数', None
        else:
            value = text.strip()
        score = float(value)
        if math.isfinite(score):
            return str(score), score
    except FileNotFoundError:
        return f'分数文件{MISSING}', None
    except (ValueError, KeyError, OSError, TypeError, OverflowError, RecursionError):
        pass
    return '无法读取分数', None


def _result(root, spec, e, kind):
    """(text, number or None, state). The number is set only for a finished, valid, scored record."""
    d = e['data']
    if e['kind'].endswith('_started'):
        return '正在进行', None, 'running'
    if e['kind'].endswith('_aborted'):
        return '已中止：' + str(d.get('error', DASH)), None, 'aborted'
    value, number = _score(root, spec, d['area'], kind + 's', d[kind])
    state = 'scored' if number is not None else 'noscore'
    invalid = d.get('invalid') or {}
    if invalid.get('verdict') == 'invalid':
        value += '（无效：' + str(invalid.get('reason', DASH)) + '）'
        number, state = None, 'invalid'
    elif invalid.get('verdict') == 'check_error':
        value += '（无效判定出错）'
        number, state = None, 'invalid'
    result = d.get('score_result') or {}
    if result.get('timed_out') or result.get('exit_code', 0) != 0:
        value += '（判卷超时）' if result.get('timed_out') else f"（判卷退出码：{result.get('exit_code')}）"
    return value, number, state


# ---------------------------------------------------------------------------------------------
# Derived facts. Everything below reads the entries already loaded; nothing interprets a score.

def _dev_state(root, entries, config, costs, now):
    pending = _pending(entries)
    sessions = [e for (op, _, _), e in pending.items() if op == 'dev_session']
    finished = [e['data'] for e in entries if e['kind'] == 'dev_session_finished']
    finished_seconds = round(sum(d.get('seconds', 0) for d in finished), 3)
    seconds = finished_seconds
    used = {k: costs['developer'][k] + costs['dev'][k] for k in report.COUNTERS}
    live = None
    if sessions:
        current = sessions[-1]  # the development pool is exclusive; older unmatched starts may be stale
        seconds += _elapsed(current['time'], now) or 0
        requests, extra = _live_usage(root, entries, current)
        for k, n in extra.items():
            used[k] += n
        live = (current['data']['session'], MISSING if requests is None else requests)
    limits = config.get('limits', {})
    caps = limits.get('dev_budget') or {}
    usage = [('开发时间（秒）', seconds, limits.get('dev_seconds')),
             *((k, used.get(k, 0), caps.get(k)) for k in dict.fromkeys(['requests', *caps]))]
    return {'pending': pending, 'sessions': sessions, 'finished': finished,
            'finished_seconds': finished_seconds, 'live': live, 'usage': usage}


def _delivery_state(entries):
    """Mirrors delivery.accepted_from_ledger on the entries already read."""
    named = checked = None
    for e in entries:
        if e['kind'] == 'delivery_designated':
            named = e
        elif e['kind'] == 'delivery_checked':
            checked = e
    out = {'named': named, 'checked': None, 'accepted': None}
    if named is not None and checked is not None and checked['seq'] >= named['seq']:
        out['checked'] = checked
        d = checked['data']
        if d.get('outcome') == 'passed' and d.get('version') == named['data'].get('version'):
            out['accepted'] = d
    return out


def _sittings(entries):
    sittings, side, run_entries = {}, [], {}
    for e in entries:
        kind, d = e['kind'], e['data']
        xid = d.get('exam')
        if kind == 'exam_started':
            sittings[xid] = {'id': xid, 'start': d, 'rows': [], 'end': None}
        elif kind == 'exam_run' and xid in sittings:
            sittings[xid]['rows'].append(d)
        elif kind in ('exam_finished', 'exam_closed') and xid in sittings:
            sittings[xid]['end'] = e
        elif kind == 'side_run':
            side.append(d)
        elif kind == 'run_finished' and d.get('area') and d.get('run'):
            run_entries[(d['area'], d['run'])] = e
    for s in sittings.values():
        s['comp'] = report.build_exam_comparison(s['start'], s['rows'], s['end'], run_entries)
        end = s['end']
        s['status'] = '尚未结束' if not end else '已结束' if end['kind'] == 'exam_finished' else '已按现状关闭'
    return list(sittings.values()), side, run_entries


def _practice_cells(root, tasks, spec, runs):
    """(task, version) -> [(label, text, number or None, state)] of the practice runs."""
    cells = defaultdict(list)
    for (area, ident), e in runs.items():
        d = e['data']
        if d['task'] not in tasks or area.split('/')[0] in ('exam', 'side'):
            continue
        baseline = d.get('pool') == 'baseline'
        version = 'v0' if baseline else d['version']
        label = f'基线 baseline · {ident}' if baseline else ident if area == 'dev' else f'{area}/{ident}'
        text, number, status = _result(root, spec, e, 'run')
        if area != 'dev' or d.get('pool', 'dev') not in ('baseline', 'dev'):
            number = None
        elif d.get('condition_id'):
            number = None
            if evidence.eligible(dict(d, status=e['kind'][4:])):
                number = d.get('score')
                if number is None:
                    number = d['failure_score']
                    text += f' (按缺分规则计 {number})'
            elif d.get('shortened'):
                text += ' (缩短时限，不计入比较)'
        cells[d['task'], version].append((label, text, number, status))
    return cells


def _mean(values):
    return sum(values) / len(values) if values else None


def _cell_mean(items):
    return _mean([n for _, _, n, _ in items if n is not None])


def _version_means(tasks, names, cells):
    """version -> (mean over the tasks it has a valid score on, how many tasks that is)."""
    out = {}
    for v in names:
        per_task = [m for t in tasks if (m := _cell_mean(cells.get((t, v), []))) is not None]
        if per_task:
            out[v] = (_mean(per_task), len(per_task))
    return out


def _scale(values):
    """Scores of 0..1 are drawn on 0..1; anything else on its own range."""
    if not values:
        return 0.0, 1.0
    lo, hi = min(values), max(values)
    if 0 <= lo and hi <= 1:
        return 0.0, 1.0
    lo = min(lo, 0.0)
    return (lo, hi) if hi > lo else (lo, lo + 1.0)


def _when(timestamp) -> str:
    """UTC timestamps as written by the ledger, without the repeated offset; anything else as it is."""
    if isinstance(timestamp, str) and re.fullmatch(r'\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\+00:00', timestamp):
        return timestamp[:10] + ' ' + timestamp[11:19]
    return DASH if timestamp is None else str(timestamp)


def _num(value) -> str:
    return f'{round(value, 3):g}' if isinstance(value, float) else str(value)


def _compact(n) -> str:
    """For headline figures only; tables keep the exact number."""
    if not isinstance(n, (int, float)):
        return str(n)
    for size, unit in ((1e9, 'B'), (1e6, 'M'), (1e4, 'K')):
        if abs(n) >= size:
            return f'{n / (size if unit != "K" else 1e3):.1f}{unit}'
    return f'{n:,}' if isinstance(n, int) else _num(n)


# ---------------------------------------------------------------------------------------------
# Markup. Data values are escaped where they enter; _Raw marks markup assembled here.

class _Raw(str):
    """Markup built in this module from escaped parts."""


def _pill(text, tone='', tip=None) -> str:
    extra = f' title="{_e(tip)}"' if tip else ''
    return f'<span class="pill {tone}"{extra}>{_e(text)}</span>'


def _meter(ratio, tone=None) -> str:
    if ratio is None:
        return ''
    if tone is None:
        tone = 'bad' if ratio >= 1 else 'warn' if ratio >= 0.8 else ''
    return f'<span class="meter {tone}"><i style="width:{min(1.0, max(0.0, ratio)):.1%}"></i></span>'


def _tile(label, value, sub='', extra='') -> str:
    return (f'<div class="tile"><div class="tlabel">{_e(label)}</div><div class="tvalue">{value}</div>'
            f'{extra}<div class="tsub">{sub}</div></div>')


def _delta_pill(row) -> str:
    delta = row.get('delta')
    if delta is None:
        return ''
    tone, icon = ('good', '▲') if delta > 0 else ('bad', '▼') if delta < 0 else ('', '＝')
    return _pill(f'{icon} {row["delta_text"]} 相对基线', tone)


OBJECT_NAMES = {report.DELIVERED: '交付版', report.WITHOUT_MODEL: '交付版 · 禁用模型', 'baseline': '基线'}


def _status(dev, delivery, sittings, names):
    """One line for the top of the page, from the records alone."""
    ops = {op for (op, _, _) in dev['pending']}
    if 'exam' in ops:
        return '考试进行中', 'live'
    if 'dev_session' in ops:
        return '开发会话进行中', 'live'
    if ops:
        return '有操作进行中', 'live'
    if sittings:
        last = sittings[-1]
        return f'考试 {last["id"]} {last["status"]}', 'good' if last['end'] else 'warn'
    if delivery['accepted']:
        return f'已交付 {delivery["accepted"].get("version")}，尚未考试', 'good'
    if delivery['named']:
        return f'已提名 {delivery["named"]["data"].get("version")}，尚未通过交付检查', 'warn'
    if dev['finished'] or len(names) > 1:
        return '开发过，尚未提名交付', ''
    return '尚未开始开发', ''


def _header(root, entries, config, split, now, status):
    name = root.parent.name if root.name == 'state' and root.parent.name else root.name
    models = config.get('models') or {}
    chips = [_pill(status[0], status[1])]
    for label, key in (('做题模型', 'solver'), ('开发模型', 'developer')):
        if models.get(key):
            chips.append(_pill(f'{label} {models[key]}'))
    if split:
        chips.append(_pill(f'练习题 {len(split.get("practice", []))} 道 · 考题 {len(split.get("exam", []))} 道'))
    return (f'<header class="top"><div class="eyebrow">开发进展 · 只读快照</div><h1>{_e(name)}</h1>'
            f'<div class="chips">{"".join(chips)}</div>'
            f'<p class="meta">状态目录：<code>{_e(root)}</code><br>'
            f'生成时间（UTC）：{_e(_when(now.isoformat(timespec="seconds")))}。总记录：{len(entries)} 条；'
            f'最后一条（UTC）：{_e(_when(entries[-1]["time"]) if entries else None)}。</p></header>')


def _tiles(dev, delivery, sittings, names, runs, scorings):
    # 1. exam
    if not sittings:
        exam_tile = _tile('考试结果', DASH, '尚未开始考试')
    else:
        s = sittings[-1]
        rows = s['comp']['rows']
        lead = next((r for r in rows if r['object'] == report.DELIVERED), rows[0] if rows else None)
        base = next((r for r in rows if r['object'] == s['comp']['baseline']), None)
        if lead is None or lead['aggregate'] is None:
            exam_tile = _tile('考试结果', DASH, f'考试 {_e(s["id"])} {_e(s["status"])}；汇总分在考试结束时记录')
        else:
            sub = f'{_e(OBJECT_NAMES.get(lead["object"], lead["object"]))} {_e(lead["version"])} 的汇总分'
            if base is not None and base is not lead:
                sub += (f' · 基线 {_e(base["version"])}：'
                        f'{_e(report._format_score(base["aggregate"]))}')
            sub += f' · {_e(s["id"])} {_e(s["status"])}'
            exam_tile = _tile('考试结果', _e(report._format_score(lead['aggregate'])), sub,
                              f'<div class="trow">{_delta_pill(lead)}</div>')
    # 2. delivery
    if delivery['accepted']:
        d = delivery['accepted']
        delivery_tile = _tile('交付版本', _e(d.get('version')),
                              f'哈希 <code>{_e(str(d.get("hash") or DASH)[:_VERSION_HASH_CHARS])}</code>',
                              f'<div class="trow">{_pill("✓ 交付检查通过", "good")}</div>')
    elif delivery['named']:
        version = delivery['named']['data'].get('version')
        checked = delivery['checked']
        if checked is None:
            note = _pill('已提名，尚未做交付检查', 'warn')
        else:
            note = _pill(f'✕ 交付检查：{checked["data"].get("outcome")}', 'bad')
        delivery_tile = _tile('交付版本', _e(version), '最后提名的版本；通过交付检查后才算交付',
                              f'<div class="trow">{note}</div>')
    else:
        delivery_tile = _tile('交付版本', DASH, '尚未提名交付版本')
    # 3. development budget
    meters = []
    for label, value, cap in dev['usage'][:2]:
        if label.startswith('开发时间'):
            text = display.duration_text(value, none_text=DASH)
            text += ' / ' + (display.duration_text(cap, none_text=DASH) if cap is not None else '不限')
            label = '时间'
        else:
            text = f'{_compact(value)} / ' + (_compact(cap) if cap is not None else '不限')
            label = '请求' if label == 'requests' else label
        meters.append(f'<div class="mrow"><span>{_e(label)}</span><span class="mval">{_e(text)}</span>'
                      f'{_meter(value / cap if cap else None) or _meter(0.0)}</div>')
    count = len(dev['finished']) + len(dev['sessions'])
    usage_tile = (f'<div class="tile"><div class="tlabel">开发用量</div><div class="mlist">{"".join(meters)}</div>'
                  f'<div class="tsub">开发会话 {count} 次'
                  + ('，其中 1 次按记录仍在进行' if dev['sessions'] else '') + '</div></div>')
    # 4. size
    dev_runs = [e for (area, _), e in runs.items() if area == 'dev']
    baseline_runs = sum(e['data'].get('pool') == 'baseline' for e in dev_runs)
    size_tile = _tile('保存的版本', str(len(names)),
                      f'练习运行 {len(dev_runs)} 次（其中基线 {baseline_runs} 次）· 单独判卷 {len(scorings)} 次')
    return f'<div class="tiles">{exam_tile}{delivery_tile}{usage_tile}{size_tile}</div>'


def _overview(root, entries, dev, delivery, sittings, names, runs, scorings, now, ledger_missing):
    out = ['<section id="overview">', _tiles(dev, delivery, sittings, names, runs, scorings)]
    rows = []
    for (op, area, ident), e in dev['pending'].items():
        d = e['data']
        args = d.get('args') or {}
        label = OPERATIONS[op][0] + (f"：{d.get('op')}" if op == 'op' else '')
        rows.append((label, f'{area}/{ident}' if area else ident, d.get('task', args.get('task')),
                     d.get('version', args.get('version')), _when(e['time']), _elapsed(e['time'], now)))
    out.append('<h2>现在</h2>')
    out.append(f'<p class="lead">{_e(_lock_text(root))}。这里只读文件文字，不测试锁；PID 存在不代表仍持有锁。</p>')
    if ledger_missing:
        out.append(f'<p class="note warn">ledger/ledger.jsonl：{MISSING}</p>')
    out.append('<h3>正在进行</h3>')
    if rows:
        out.append('<div class="live">' + _table(['操作', '标识', '题目', '版本', '开始（UTC）', '距今（秒）'], rows, num=(5,), nowrap=(0, 3, 4))
                   + '</div><p class="hint">这些操作只记录了开始、尚未记录结束；进程若已中断，它们会一直留在这里。</p>')
    else:
        out.append('<p class="hint">没有只记录了开始、尚未记录结束的操作。</p>')
    count = len(dev['finished']) + len(dev['sessions'])
    out.append('<h3>开发用量</h3>'
               f'<p class="hint">开发会话：{count} 次；已结束 {len(dev["finished"])} 次，共 {_e(dev["finished_seconds"])} 秒。'
               f'材料添加：{sum(e["kind"] == "material_added" for e in entries)} 次。</p>')
    if dev['live']:
        out.append(f'<p class="hint">当前会话 {_e(dev["live"][0])} 至今的请求数：{_e(dev["live"][1])}。'
                   '下表的用时包含本次会话的估算时间；用量包含已入账用量和请求日志中尚未结算的部分。</p>')
    usage = []
    for label, value, cap in dev['usage']:
        share = _Raw(f'<span class="share">{value / cap:.1%}</span>{_meter(value / cap)}') if cap else DASH
        usage.append((label, value, '不限' if cap is None else cap, share))
    out += [_table(['开发用量', '已用', '上限', '已用比例'], usage, num=(1, 2)), '</section>']
    return ''.join(out)


def _trend(names, means, total, delivered) -> str:
    """Mean practice score of each version in save order: one series, so no legend."""
    points = [(i, v, *means[v]) for i, v in enumerate(names) if v in means]
    if len(points) < 2:
        return '<p class="hint">有练习分数的版本不足两个，暂不画走势。</p>'
    lo, hi = _scale([p[2] for p in points])
    width, height, left, right, top, bottom = 760, 230, 46, 26, 26, 36
    span = max(1, len(names) - 1)

    def x(i):
        return left + (width - left - right) * i / span

    def y(value):
        return top + (height - top - bottom) * (1 - (value - lo) / (hi - lo))

    out = [f'<div class="chartbox"><svg class="chart" viewBox="0 0 {width} {height}" role="img" '
           'aria-label="各版本练习平均分走势，数据同下方热力格">']
    for tick in (lo, (lo + hi) / 2, hi):
        out.append(f'<line class="ch-grid" x1="{left}" x2="{width - right}" y1="{y(tick):.1f}" y2="{y(tick):.1f}"/>'
                   f'<text class="ch-axis" x="{left - 8}" y="{y(tick) + 4:.1f}" text-anchor="end">{_e(_num(float(tick)))}</text>')
    step = max(1, math.ceil(len(names) / 14))
    for i, v in enumerate(names):
        if i % step == 0 or i == len(names) - 1 and i % step > step // 2:
            out.append(f'<text class="ch-axis" x="{x(i):.1f}" y="{height - 12}" text-anchor="middle">{_e(v)}</text>')
    out.append('<polyline class="ch-line" points="'
               + ' '.join(f'{x(i):.1f},{y(m):.1f}' for i, _, m, _ in points) + '"/>')
    best = max(points, key=lambda p: p[2])
    for i, v, m, n in points:
        tip = f'{v} · 练习平均 {_num(float(m))} · 有分数的题 {n}/{total}'
        part = ' part' if n < total else ''
        out.append(f'<g data-tip="{_e(tip)}"><title>{_e(tip)}</title>'
                   f'<circle class="ch-hit" cx="{x(i):.1f}" cy="{y(m):.1f}" r="13"/>'
                   f'<circle class="ch-dot{part}" cx="{x(i):.1f}" cy="{y(m):.1f}" r="5"/></g>')
        labels = ([_num(float(m))] if (i, v) == best[:2] else []) + (['交付'] if v == delivered else [])
        if labels:
            anchor = 'end' if x(i) > width - 70 else 'start' if x(i) < left + 30 else 'middle'
            out.append(f'<text class="ch-lab" x="{x(i):.1f}" y="{y(m) - 12:.1f}" text-anchor="{anchor}">'
                       f'{_e(" · ".join(reversed(labels)))}</text>')
    out.append('</svg></div>')
    return ''.join(out)


def _practice(tasks, names, cells, means, scorings_rows, delivered, history=()):
    out = ['<section id="practice"><h2>练习题</h2>',
           '<p class="lead">开发 agent 能看到的只有这些练习题的分数。考题不在这里。</p>']
    values = [m for t in tasks for v in names if (m := _cell_mean(cells.get((t, v), []))) is not None]
    if history:
        rows = []
        for version in names:
            if version == 'v0':
                continue
            pair = evidence.compare(history, 'v0', version)
            delta = pair['delta']
            scores = f"{pair['left_mean']:.2f} → {pair['right_mean']:.2f}" if delta is not None else '不可比较'
            regressions = ', '.join(f"{tid} {pair['tasks'][tid]['delta']:+.2f}" for tid in pair['regressions'])
            rows.append((version, f"共同覆盖 {pair['common']}/{len(tasks)}", scores,
                         f'{delta:+.2f}' if delta is not None else DASH, regressions or DASH,
                         ', '.join(sorted(set(tasks) - pair['tasks'].keys())) or DASH))
        if rows:
            out.extend(['<h3>与初始版本同条件比较</h3>', _table(
                ['版本', '练习题', '共同题均分', '变化', '退步', '未验证'], rows)])
        if any(not r.get('condition_id') for r in history):
            out.append('<p class="hint">历史运行缺少条件记录，仅展示原始成绩，不计入同条件比较。</p>')
    if not tasks:
        out.append('<p class="hint">记录里没有练习题划分。</p>')
    elif not any(cells.values()):
        out.append('<p class="hint">尚无练习运行。</p>')
    if values:
        out += ['<h3>各版本练习平均分</h3><div class="card">', _trend(names, means, len(tasks), delivered),
                '<p class="hint">横轴是版本的保存顺序，不是派生关系。纵轴是该版本在有分数的练习题上的平均分；'
                '空心点表示它只在部分练习题上有分数。</p></div>']
    if tasks and any(cells.values()):
        lo, hi = _scale(values)
        head = ''.join(f'<th><a href="#ver-{_e(v)}">{_e(v)}</a>{"<i class=dot></i>" if v == delivered else ""}</th>'
                       for v in names)
        body = []
        for task in tasks:
            tds = []
            for v in names:
                items = cells.get((task, v), [])
                tip = '\n'.join(f'{label}：{text}' for label, text, _, _ in items)
                mean = _cell_mean(items)
                if mean is not None:
                    level = min(4, int((mean - lo) / (hi - lo) * 5))
                    count = f'<small>×{len(items)}</small>' if len(items) > 1 else ''
                    tds.append(f'<td><span class="hc h{level}" data-tip="{_e(tip)}" title="{_e(tip)}">'
                               f'{_e(_num(float(mean)))}{count}</span></td>')
                elif items:
                    word = {'running': '进行中', 'aborted': '中止', 'invalid': '无效'}.get(items[-1][3], '无分')
                    tds.append(f'<td><span class="hc flag" data-tip="{_e(tip)}" title="{_e(tip)}">{word}</span></td>')
                else:
                    tds.append('<td><span class="hc none">·</span></td>')
            body.append(f'<tr><th scope="row">{_e(task)}</th>{"".join(tds)}</tr>')
        out += ['<h3>题目 × 版本</h3><div class="scroll"><table class="heat"><thead><tr><th>题目</th>', head,
                '</tr></thead><tbody>', ''.join(body), '</tbody></table></div>',
                f'<p class="hint legend">分数低 <span class="hc h0"></span><span class="hc h1"></span>'
                f'<span class="hc h2"></span><span class="hc h3"></span><span class="hc h4"></span> 高'
                f'（{_e(_num(float(lo)))} – {_e(_num(float(hi)))}）。格内是该版本在该题上有效运行分数的平均，'
                '×n 是运行次数；“无效”“中止”“无分”的运行不计入平均。'
                + ('带圆点的列是交付版本。' if delivered in names else '') + '</p>']
        rows = ([task, *('\n'.join(f'{label}：{text}' for label, text, _, _ in cells.get((task, v), [])) or DASH
                         for v in names)] for task in tasks)
        out += ['<details class="fold"><summary>逐次运行明细</summary>',
                _table(['题目 / 版本', *names], rows, nowrap=(0,), mid=range(1, len(names) + 1)), '</details>']
    out += ['<h3>单独判卷</h3>',
            '<p class="hint">这些分数来自对产物目录的单独判卷，不是某个已保存版本的实跑结果。</p>',
            _table(['标识', '记录时间（UTC）', '题目', '来源', '分数'], scorings_rows, nowrap=(0, 1)) if scorings_rows
            else '<p class="hint">尚无单独判卷。</p>', '</section>']
    return ''.join(out)


def _exam_cards(sitting) -> str:
    start, comp = sitting['start'], sitting['comp']
    tasks = start.get('tasks') or []
    lo, hi = _scale([s for r in comp['rows'] for s in r['tasks'].values() if s is not None])
    cards = []
    for row in comp['rows']:
        name = row['object']
        bars = []
        for task in tasks:
            score = row['tasks'].get(task)
            ratio = None if score is None else (score - lo) / (hi - lo)
            tip = f'{name} · {task}：{report._format_score(score)}'
            bars.append(f'<div class="mrow" data-tip="{_e(tip)}" title="{_e(tip)}"><span class="mname">{_e(task)}</span>'
                        f'<span class="mval">{_e(report._format_score(score))}</span>'
                        f'{_meter(ratio, "" if name == report.DELIVERED else "muted") or _meter(0.0)}</div>')
        cost = []
        if row['finished_runs'] > 0:
            cost.append('耗时 ' + display.duration_text(row['seconds'], none_text=DASH))
        if row['usage_runs'] > 0:
            cost.append(f'请求 {_compact(row["requests"])} · Token {_compact(row["total_tokens"])}')
        lead = ' main' if name == report.DELIVERED else ''
        cards.append(
            f'<div class="obj{lead}"><div class="oname">{_e(OBJECT_NAMES.get(name, name))}</div>'
            f'<div class="tvalue">{_e(report._format_score(row["aggregate"]))}</div>'
            f'<div class="trow">{_delta_pill(row) or _pill("作为基线" if name == comp["baseline"] else "无差值")}</div>'
            f'<div class="mlist">{"".join(bars)}</div><div class="ofoot"><div class="ohead">'
            f'{_pill(name, "mono") if name in OBJECT_NAMES else ""}{_pill(row["version"])}'
            f'{_pill("模型允许" if row["model"] else "模型禁用", "" if row["model"] else "warn")}</div>'
            f'<div class="tsub">{_e(" · ".join(cost) or "尚无已结束的运行")}</div></div></div>')
    return f'<div class="objs">{"".join(cards)}</div>'


def _exams(sittings, side, run_entries):
    out = ['<section id="exam"><h2>考试</h2>',
           '<p class="lead">在保留考题上对交付版和对比对象同条件运行；汇总分是考试结束时记录的官方数字。</p>']
    if not sittings:
        out.append('<p class="hint">尚未开始考试。</p>')
    for sitting in sittings:
        start, comp = sitting['start'], sitting['comp']
        settings = start.get('settings') or {}
        out.append(f'<h3>{_e(sitting["id"])} · {sitting["status"]}</h3>'
                   f'<p class="hint">汇总方式 {_e(settings.get("aggregate", DASH))}，每题重复 {_e(settings.get("repeats", DASH))} 次；'
                   '每题的条形是该对象在该题上各次分数按同一方式汇总的结果。</p>')
        out.append(_exam_cards(sitting))
        cells = defaultdict(list)
        for d in sitting['rows']:
            value = d.get('score')
            finished = run_entries.get((d.get('area'), d.get('run')))
            err_n = (((finished or {}).get('data') or {}).get('usage') or {}).get('upstream_errors')
            err_part = f' · 上游错误 {err_n}' if type(err_n) is int and err_n > 0 else ''
            cells[d['object'], d['task']].append(f"第 {d['repeat']} 次 / 尝试 {d['attempt']}："
                                               f"{value if value is not None else DASH}（{d['outcome']}）{err_part}")
        rows = []
        for crow in comp['rows']:
            name = crow['object']
            scores = ['\n'.join(cells[name, task]) or '尚无记录' for task in start['tasks']]
            dur = (display.duration_text(crow['seconds'], none_text=DASH)
                   if crow['finished_runs'] > 0 else DASH)
            reqs = crow['requests'] if crow['usage_runs'] > 0 else DASH
            toks = crow['total_tokens'] if crow['usage_runs'] > 0 else DASH
            rows.append([name, crow['version'], '允许' if crow['model'] else '禁用',
                         crow['aggregate'], crow['delta_text'], *scores, dur, reqs, toks])
        headers = report.comparison_headers(start)
        out.append('<h4>完整明细</h4>' + _table(headers, rows, num=(3, 4, len(headers) - 2, len(headers) - 1),
                                              nowrap=(0, 1, 2, len(headers) - 3),
                                              wide=tuple(range(5, len(headers) - 3))))
        if comp['baseline'] is None:
            out.append('<p class="hint">本次考试没有基线对象。</p>')
        if any(crow.get('delta_approx') for crow in comp['rows']):
            out.append('<p class="hint">注：带 * 的差值表示参与对比的一方存在无正式分或无效缺失的运行。</p>')
    if side:
        rows = [(d.get('version'), d.get('task'), d.get('attempt'), d.get('run'),
                 '允许' if d.get('model_allowed', True) else '禁用', d.get('outcome'), d.get('score')) for d in side]
        out += ['<h3>旁测（side_run，不是考试）</h3>', _table(['版本', '题目', '尝试', '运行', '模型', '结果', '分数'], rows)]
    out.append('</section>')
    return ''.join(out)


def _cost_section(costs):
    out = ['<section id="costs"><h2>花费</h2>',
           '<p class="lead">只计总记录中已结算的请求和 token，不重复计入请求日志。</p>']
    charts = []
    for key, title in (('requests', '请求数'), ('total_tokens', 'Token 总数')):
        top = max((u[key] for u in costs.values()), default=0)
        if not top:
            continue
        bars = []
        for pool, u in costs.items():
            if not u[key]:
                continue
            name = POOL_NAMES.get(pool, pool)
            tip = f'{name} · {title}：{u[key]}'
            bars.append(f'<div class="mrow" data-tip="{_e(tip)}" title="{_e(tip)}"><span class="mname">{_e(name)}</span>'
                        f'<span class="mval">{_e(_compact(u[key]))}</span>{_meter(u[key] / top, "")}</div>')
        charts.append(f'<div class="card"><div class="tlabel">{title}（按用途）</div><div class="mlist">{"".join(bars)}</div></div>')
    if charts:
        out.append(f'<div class="pair">{"".join(charts)}</div>')
    rows = [(POOL_NAMES.get(p, p), *(u[k] for k in report.COUNTERS)) for p, u in costs.items()]
    out += [_table(['用途', *report.COUNTERS], rows, num=tuple(range(1, len(report.COUNTERS) + 1))), '</section>']
    return ''.join(out)


def _where(root, entries):
    paths = {}
    for e in entries:
        d = e['data']
        if d.get('area') and d.get('run'):
            paths.setdefault((d['area'], d['run']), {}).update(d)
    rows = []
    for (area, run), d in paths.items():
        text = f'{root}/{area}/runs/{run}'
        try:
            exists = _path(root, area, 'runs', run).is_dir()
        except (OSError, ValueError):
            exists = False
        where = _Raw(f'<code class="path">{_e(text)}</code>'
                     f'<button type="button" class="copy js-only" data-copy="{_e(text)}">复制</button>') \
            if exists else f'{text}：{MISSING}'
        rows.append((d.get('task'), d.get('version'), '允许' if d.get('model_allowed', True) else '禁用', where))
    out = ['<section id="runs"><h2>运行记录</h2><h3>去哪里看</h3>',
           '<p class="lead">用 Harbor 跑题的场景，每次运行的 Harbor 记录在运行目录的 '
           '<code>out/harbor</code> 下，可用 Harbor 查看器浏览：'
           '<code>harbor view &lt;运行目录&gt;/out/harbor</code>。查看器的“summarize”功能会往它打开的'
           '目录里写文件，而运行目录在状态目录内；要用这个功能，先把该目录复制到别处再打开。</p>']
    if rows:
        out += [f'<details class="fold"{" open" if len(rows) <= 40 else ""}><summary>全部运行目录（{len(rows)}）</summary>',
                '<input id="runfilter" class="js-only filter" type="search" placeholder="按题目、版本或路径筛选" '
                'aria-label="筛选运行目录">',
                _table(['题目', '版本', '模型', '运行目录'], rows, nowrap=(1, 2)), '</details>']
    else:
        out.append('<p class="hint">尚无运行。</p>')
    out.append('</section>')
    return ''.join(out)


_SANS = '"Google Sans Flex","Google Sans","Google Sans Text",system-ui,"PingFang SC","Microsoft YaHei",sans-serif'
_MONO = '"Google Sans Mono",ui-monospace,Menlo,Consolas,monospace'
_LIGHT = ('color-scheme:light;--bg:#fff;--surface:#f8f9fa;--surface-2:#f0f4f9;--ink:#1f1f1f;--ink-2:#5f6368;'
          '--line:#e3e3e3;--accent:#0b57d0;--accent-soft:#d3e3fd;--good:#188038;--good-soft:#e6f4ea;'
          '--bad:#d93025;--bad-soft:#fce8e6;--warn:#b06000;--warn-soft:#fef7e0;--track:#e1e3e6;--muted:#9aa0a6;'
          '--h0:#b6d5f8;--h1:#84b9f3;--h2:#338ced;--h3:#1b64be;--h4:#0e3d7e;'
          '--hi-a:#1f1f1f;--hi-b:#1f1f1f;--hi-c:#fff')
_DARK = ('color-scheme:dark;--bg:#131314;--surface:#1e1f20;--surface-2:#282a2c;--ink:#e3e3e3;--ink-2:#9aa0a6;'
         '--line:#37393b;--accent:#a8c7fa;--accent-soft:#1f3760;--good:#81c995;--good-soft:#1b3a26;'
         '--bad:#f28b82;--bad-soft:#4a2320;--warn:#fdd663;--warn-soft:#3d3214;--track:#3c4043;--muted:#80868b;'
         '--h0:#0e3d7e;--h1:#1b64be;--h2:#338ced;--h3:#84b9f3;--h4:#b6d5f8;'
         '--hi-a:#fff;--hi-b:#131314;--hi-c:#131314')
_STYLE = (':root{' + _LIGHT + '}'
          '@media (prefers-color-scheme:dark){:root:not([data-theme=light]){' + _DARK + '}}'
          ':root[data-theme=dark]{' + _DARK + '}'
          'body{--sans:' + _SANS + ';--mono:' + _MONO + '}' + '''
*{box-sizing:border-box}html{scroll-behavior:smooth;scroll-padding-top:28px}
body{margin:0;background:var(--bg);color:var(--ink);font:15px/1.6 var(--sans);-webkit-font-smoothing:antialiased}
code,pre{font-family:var(--mono);font-size:.87em}code{overflow-wrap:anywhere}a{color:inherit}
.shell{display:grid;grid-template-columns:232px minmax(0,1fr);min-height:100vh}
.side{position:sticky;top:0;height:100vh;padding:36px 16px 24px;display:flex;flex-direction:column;gap:28px;
background:var(--surface)}
.brand{padding:0 16px;font-size:17px;letter-spacing:-.01em;white-space:nowrap}.brand small{display:block;color:var(--ink-2);font-size:12.5px}
.nav{display:flex;flex-direction:column;gap:2px;flex:1}
.nav a{padding:9px 16px;border-radius:999px;text-decoration:none;color:var(--ink-2);font-size:14px;white-space:nowrap}
.nav a:hover{background:var(--surface-2);color:var(--ink)}.nav a.on{background:var(--accent-soft);color:var(--ink)}
.btn{font:inherit;font-size:13px;color:var(--ink);background:transparent;border:1px solid var(--line);
border-radius:999px;padding:6px 14px;cursor:pointer}.btn:hover{background:var(--surface-2)}
.js-only{display:none}.js .js-only{display:inline-block}
main{padding:60px clamp(20px,5vw,72px) 120px;max-width:1280px;width:100%}
.eyebrow{color:var(--ink-2);font-size:13.5px}
h1{font-size:clamp(34px,4.8vw,54px);line-height:1.08;font-weight:400;letter-spacing:-.028em;margin:6px 0 18px;
overflow-wrap:anywhere}
h2{font-size:30px;line-height:1.2;font-weight:400;letter-spacing:-.02em;margin:0 0 8px}
h3{font-size:18px;font-weight:500;margin:36px 0 10px}h4{font-size:13.5px;font-weight:500;color:var(--ink-2);margin:22px 0 8px}
section{margin-top:84px}#overview{margin-top:36px}#overview h2{margin-top:64px}
p{margin:.5rem 0}.lead{color:var(--ink-2);max-width:76ch;margin:0 0 18px}.hint,.meta{color:var(--ink-2);font-size:13.5px}
.note.warn{color:var(--warn)}.chips,.trow,.vmeta,.ohead{display:flex;flex-wrap:wrap;gap:6px;align-items:center}
.pill{display:inline-flex;align-items:center;gap:6px;padding:3px 12px;border-radius:999px;font-size:12.5px;
line-height:1.6;background:var(--surface-2);color:var(--ink);overflow-wrap:anywhere}
.pill.good{background:var(--good-soft);color:var(--good)}.pill.bad{background:var(--bad-soft);color:var(--bad)}
.pill.warn{background:var(--warn-soft);color:var(--warn)}.pill.accent{background:var(--accent-soft)}
.pill.mono{font-family:var(--mono);font-size:12px}.obj.main .pill:not(.good):not(.bad):not(.warn){background:var(--bg)}
.pill.live{background:var(--accent-soft)}.pill.live::before{content:"";width:8px;height:8px;border-radius:50%;
background:var(--accent);animation:pulse 1.6s ease-in-out infinite}
@keyframes pulse{50%{opacity:.25}}@media (prefers-reduced-motion:reduce){.pill.live::before{animation:none}}
.tiles{display:grid;grid-template-columns:repeat(auto-fit,minmax(236px,1fr));gap:16px}
.tile,.obj,.card{background:var(--surface);border-radius:24px;padding:24px;min-width:0}
.tile,.obj{display:flex;flex-direction:column;gap:10px}
.tlabel{color:var(--ink-2);font-size:13.5px}.card>.tlabel{margin-bottom:14px}
.tvalue{font-size:52px;line-height:1.05;letter-spacing:-.035em;font-weight:400;overflow-wrap:anywhere}
.tsub{color:var(--ink-2);font-size:13px;margin-top:auto}
.mlist{display:flex;flex-direction:column;gap:12px;margin:4px 0}
.mrow{display:grid;grid-template-columns:minmax(0,1fr) auto;gap:4px 12px;font-size:13.5px;align-items:baseline}
.mrow .meter{grid-column:1/-1}.mname{overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.mval{font-variant-numeric:tabular-nums}
.meter{display:block;height:6px;min-width:72px;border-radius:999px;background:var(--track);overflow:hidden}
.meter i{display:block;height:100%;border-radius:999px;background:var(--accent)}
.meter.warn i{background:var(--warn)}.meter.bad i{background:var(--bad)}.meter.muted i{background:var(--muted)}
.scroll{overflow-x:auto;background:var(--surface);border-radius:20px;padding:6px 10px;margin:8px 0}
table{border-collapse:collapse;width:100%;font-size:14px}
th{text-align:left;font-weight:500;color:var(--ink-2);font-size:12.5px;padding:10px 14px;white-space:nowrap;
border-bottom:1px solid var(--line)}
td{padding:11px 14px;border-bottom:1px solid var(--line);vertical-align:top;white-space:pre-line;overflow-wrap:break-word}
tbody tr:last-child td,tbody tr:last-child th{border-bottom:0}
td.num,th.num{text-align:right;font-variant-numeric:tabular-nums;white-space:nowrap}td.nw{white-space:nowrap}
td.wide{min-width:20em}td.mid{min-width:11em}
td .share{display:inline-block;min-width:4.5em;font-variant-numeric:tabular-nums}td .meter{display:inline-block;
width:min(180px,40%);vertical-align:middle}
.live .scroll{background:var(--accent-soft)}
.pair{display:grid;grid-template-columns:repeat(auto-fit,minmax(280px,1fr));gap:16px;margin-bottom:16px}
.objs{display:grid;grid-template-columns:repeat(auto-fit,minmax(250px,1fr));gap:16px;margin:12px 0 4px}
.obj.main{background:var(--surface-2)}.oname{font-size:17px}.ofoot{margin-top:auto;padding-top:10px;display:flex;flex-direction:column;gap:10px}
.tl{margin:20px 0 0;padding:0 0 0 30px;position:relative}
.tl::before{content:"";position:absolute;left:9px;top:26px;bottom:26px;width:2px;background:var(--line)}
.ver{position:relative;background:var(--surface);border-radius:20px;margin:0 0 8px;scroll-margin-top:72px}
.ver::before{content:"";position:absolute;left:-27px;top:20px;width:10px;height:10px;border-radius:50%;
background:var(--bg);border:2px solid var(--muted)}
.ver.named::before{border-color:var(--accent)}.ver.delivered::before{background:var(--accent);border-color:var(--accent)}
summary{cursor:pointer;list-style:none}summary::-webkit-details-marker{display:none}
.ver>summary{display:grid;grid-template-columns:auto minmax(0,1fr) auto;gap:6px 16px;padding:13px 22px;
align-items:baseline;border-radius:20px}.ver>summary:hover{background:var(--surface-2)}
.vname{font-size:20px;letter-spacing:-.01em;min-width:2.6em}.vnote{overflow-wrap:anywhere}
.vtime{color:var(--ink-2);font-size:12.5px;white-space:nowrap}.vtime::after,.fold>summary::after{content:"⌄";
display:inline-block;margin-left:10px;transition:transform .15s}
details[open]>summary .vtime::after,.fold[open]>summary::after{transform:rotate(180deg)}
.vmeta{grid-column:2/-1}.vbody{padding:0 22px 20px}
.fold{margin:12px 0}.fold>summary{display:inline-block;padding:7px 16px;border:1px solid var(--line);
border-radius:999px;font-size:13.5px}.fold>summary:hover{background:var(--surface-2)}
pre{background:var(--bg);border-radius:14px;padding:14px 16px;margin:8px 0;overflow:auto;line-height:1.55;
max-height:32rem}pre.doc{white-space:pre-wrap;overflow-wrap:anywhere}
.files{list-style:none;margin:0;padding:0}.files>li{margin:14px 0}.fhead{display:flex;flex-wrap:wrap;gap:8px;
align-items:center;font-size:13.5px}.fsize{color:var(--ink-2);font-size:12.5px}
.diff span{display:block;padding:0 6px;border-radius:4px;min-height:1.55em}
.diff .da{background:var(--good-soft)}.diff .dd{background:var(--bad-soft)}.diff .dh{color:var(--ink-2)}
.heat{width:auto}.heat th,.heat td{border:0;padding:2px;text-align:center}.heat tbody th{text-align:left;
padding-right:14px;color:var(--ink);font-size:13.5px}.heat th a{text-decoration:none}.heat th a:hover{text-decoration:underline}
.heat .dot{display:inline-block;width:6px;height:6px;border-radius:50%;background:var(--accent);margin-left:4px;
vertical-align:middle}
.hc{display:block;min-width:54px;padding:9px 8px;border-radius:10px;font-size:14px;font-variant-numeric:tabular-nums;
white-space:nowrap}.hc small{font-size:11px;margin-left:3px;opacity:.85}
.hc.none{color:var(--muted)}.hc.flag{background:var(--surface-2);color:var(--ink-2);font-size:12.5px}
.h0{background:var(--h0);color:var(--hi-a)}.h1{background:var(--h1);color:var(--hi-a)}
.h2{background:var(--h2);color:var(--hi-b)}.h3{background:var(--h3);color:var(--hi-c)}
.h4{background:var(--h4);color:var(--hi-c)}
.legend .hc{display:inline-block;min-width:22px;height:12px;padding:0;border-radius:4px;vertical-align:middle;
margin:0 1px}
.chartbox{overflow-x:auto}.chart{display:block;width:100%;min-width:540px;height:auto;max-height:300px}.ch-grid{stroke:var(--line);stroke-width:1}
.ch-axis{fill:var(--ink-2);font-size:11.5px}.ch-lab{fill:var(--ink);font-size:12.5px}
.ch-line{fill:none;stroke:var(--accent);stroke-width:2;stroke-linejoin:round;stroke-linecap:round}
.ch-dot{fill:var(--accent);stroke:var(--surface);stroke-width:2}.ch-dot.part{fill:var(--surface);stroke:var(--accent)}
.ch-hit{fill:transparent}
.path{font-size:12.5px;display:inline-block;min-width:16em;vertical-align:middle}.copy{font:inherit;font-size:12px;margin-left:8px;padding:1px 10px;border-radius:999px;
border:1px solid var(--line);background:transparent;color:var(--ink-2);cursor:pointer}
.copy:hover{background:var(--surface-2);color:var(--ink)}
.filter{font:inherit;font-size:14px;width:min(100%,24rem);margin:12px 0 4px;padding:8px 16px;border-radius:999px;
border:1px solid var(--line);background:var(--bg);color:var(--ink)}.js .filter{display:block}
.tip{position:fixed;z-index:9;display:none;max-width:22rem;padding:7px 12px;border-radius:12px;background:var(--ink);
color:var(--bg);font-size:12.5px;line-height:1.5;white-space:pre-line;pointer-events:none;overflow-wrap:anywhere}
.foot{margin-top:96px;color:var(--ink-2);font-size:12.5px}
@media (max-width:920px){.shell{display:block}.side{position:sticky;height:auto;flex-direction:row;align-items:center;
gap:8px;padding:8px 12px;overflow-x:auto;z-index:5}.brand small,.side .btn{display:none}.brand{padding:0 8px 0 4px}
.nav{flex-direction:row}.nav a{padding:6px 12px}main{padding-top:32px}html{scroll-padding-top:64px}
.tvalue{font-size:44px}.ver>summary{grid-template-columns:auto minmax(0,1fr)}.vtime{grid-column:2}}
@media print{.side{display:none}.shell{display:block}}''')

_SCRIPT = '''(function(){var d=document,r=d.documentElement;r.classList.add('js');
var m=/[?#&]theme=(dark|light)/.exec(location.href),t=m&&m[1];
try{t=t||localStorage.getItem('hb-view-theme')}catch(e){}if(t)r.setAttribute('data-theme',t);
var b=d.getElementById('theme');if(b)b.onclick=function(){var c=r.getAttribute('data-theme')||
(matchMedia('(prefers-color-scheme:dark)').matches?'dark':'light'),n=c==='dark'?'light':'dark';
r.setAttribute('data-theme',n);try{localStorage.setItem('hb-view-theme',n)}catch(e){}};
var links=[].slice.call(d.querySelectorAll('.nav a'));
if('IntersectionObserver'in window){var io=new IntersectionObserver(function(es){es.forEach(function(e){
if(e.isIntersecting)links.forEach(function(a){a.classList.toggle('on',a.getAttribute('href')==='#'+e.target.id)})})},
{rootMargin:'-15% 0px -75% 0px'});[].forEach.call(d.querySelectorAll('main section[id]'),function(s){io.observe(s)})}
var tip=d.createElement('div');tip.className='tip';d.body.appendChild(tip);
[].forEach.call(d.querySelectorAll('[data-tip]'),function(el){el.removeAttribute('title');
var c=el.querySelector('title');if(c)c.parentNode.removeChild(c)});
function near(e){var el=e.target;while(el&&el.getAttribute){if(el.getAttribute('data-tip'))return el;el=el.parentNode}}
d.addEventListener('mousemove',function(e){var el=near(e);if(!el){tip.style.display='none';return}
tip.textContent=el.getAttribute('data-tip');tip.style.display='block';
var w=tip.offsetWidth,h=tip.offsetHeight,x=e.clientX+14,y=e.clientY+16;
if(x+w>innerWidth-8)x=Math.max(8,e.clientX-w-14);if(y+h>innerHeight-8)y=Math.max(8,e.clientY-h-16);
tip.style.left=x+'px';tip.style.top=y+'px'});
d.addEventListener('click',function(e){var el=e.target;if(!el.classList||!el.classList.contains('copy'))return;
var s=el.getAttribute('data-copy'),done=function(){el.textContent='已复制';setTimeout(function(){el.textContent='复制'},1200)};
if(navigator.clipboard&&navigator.clipboard.writeText){navigator.clipboard.writeText(s).then(done,old)}else old();
function old(){var a=d.createElement('textarea');a.value=s;d.body.appendChild(a);a.select();
try{d.execCommand('copy');done()}catch(x){}d.body.removeChild(a)}});
var f=d.getElementById('runfilter');if(f)f.oninput=function(){var q=f.value.toLowerCase();
[].forEach.call(f.parentNode.querySelectorAll('tbody tr'),function(tr){
tr.style.display=tr.textContent.toLowerCase().indexOf(q)<0?'none':''})};
function jump(){var id=decodeURIComponent(location.hash.slice(1)),el=id&&d.getElementById(id);
if(el&&el.tagName==='DETAILS'){el.open=true;el.scrollIntoView()}}jump();addEventListener('hashchange',jump);
var x=d.getElementById('expand');if(x)x.onclick=function(){var vs=d.querySelectorAll('details.ver'),
open=![].every.call(vs,function(v){return v.open});[].forEach.call(vs,function(v){v.open=open});
x.textContent=open?'全部收起':'全部展开'};})();'''

NAV = (('overview', '概览'), ('versions', '版本'), ('practice', '练习题'), ('exam', '考试'),
       ('costs', '花费'), ('runs', '运行记录'))


def _render(root):
    ledger_missing = False
    try:
        entries = list(_json_lines(_path(root, 'ledger/ledger.jsonl')))
    except FileNotFoundError:
        ledger_missing, entries = True, []
    config, split = {}, {}
    names = set()
    for e in entries:
        kind, d = e['kind'], e['data']
        if kind == 'scenario':
            config = d.get('config', {})
        elif kind == 'split_locked':
            split = d.get('split', {})
        if d.get('version'):
            names.add(d['version'])
    try:
        for p in _path(root, 'harness/versions').iterdir():
            if m := re.fullmatch(r'(v[0-9]+)(?:\.json)?', p.name):
                names.add(m[1])
    except (OSError, ValueError):
        pass
    names = sorted(names, key=lambda v: (len(v), v))  # v2 before v10
    now = datetime.now(timezone.utc)
    costs = _costs(entries)
    spec = config.get('score', {})
    split = split or config.get('split', {})
    tasks = split.get('practice', [])
    runs, scorings = _latest(entries, 'run'), _latest(entries, 'score')
    dev = _dev_state(root, entries, config, costs, now)
    delivery = _delivery_state(entries)
    sittings, side, run_entries = _sittings(entries)
    cells = _practice_cells(root, tasks, spec, runs)
    means = _version_means(tasks, names, cells)
    delivered = (delivery['accepted'] or {}).get('version')
    scoring_rows = [(f'{area}/{ident}', _when(e['time']), e['data'].get('task'), e['data'].get('source'),
                     _result(root, spec, e, 'score')[0]) for (area, ident), e in scorings.items()]
    nav = ''.join(f'<a href="#{i}">{t}</a>' for i, t in NAV)
    parts = ['<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">',
             '<meta name="viewport" content="width=device-width,initial-scale=1">',
             '<title>开发进展</title><style>', _STYLE, '</style></head><body><div class="shell">',
             '<aside class="side"><div class="brand">harness-builder<small>开发进展</small></div>',
             f'<nav class="nav">{nav}</nav>',
             '<button type="button" id="theme" class="btn js-only">切换深浅色</button></aside><main>',
             _header(root, entries, config, split, now, _status(dev, delivery, sittings, names)),
             _overview(root, entries, dev, delivery, sittings, names, runs, scorings, now, ledger_missing),
             _versions(root, entries, names, tasks, cells, means, delivered),
             _practice(tasks, names, cells, means, scoring_rows, delivered, evidence.history(entries)),
             _exams(sittings, side, run_entries), _cost_section(costs), _where(root, entries),
             '<p class="foot">本页是生成时刻的只读快照，由 <code>hb-host view</code> 从状态目录的记录生成；'
             '不含外部资源，可直接离线打开。</p>',
             '</main></div><script>', _SCRIPT, '</script></body></html>']
    return '\n'.join(parts)


def write(state: str | Path, out: str | Path) -> Path:
    root = Path(state).resolve()
    target = Path(out).absolute()
    if (Path(os.path.abspath(target)).is_relative_to(root) or target.parent.resolve().is_relative_to(root)
            or target.resolve().is_relative_to(root)):
        raise ValueError(f'输出文件不能在状态目录内 (inside state directory)：{out}')
    if not root.is_dir():
        raise ValueError(f'状态目录不存在：{root}')
    target = target.resolve()
    if target.exists() and (not target.is_file() or target.stat().st_nlink > 1):
        raise ValueError(f'不能写入特殊文件、目录或硬链接：{out}')
    page = _render(root)
    # Replace the directory entry, never truncate an inode that could also be
    # hard-linked into the state. An interrupted write leaves the old page intact.
    with tempfile.TemporaryDirectory(dir=target.parent) as scratch:
        tmp = Path(scratch) / 'view.html'
        tmp.write_text(page, encoding='utf-8', errors='replace')
        tmp.chmod(0o600)  # The snapshot may include private manifests, scores and file contents.
        os.replace(tmp, target)
    return target


_VERSION_TEXT_BYTES = 64 * 1024  # maximum input per side for difflib (and for the manifest)
_VERSION_DIFF_LINES = 120
_VERSION_TREE_ENTRIES = 4096
_VERSION_COMPARE_CHUNK = 128 * 1024
_VERSION_HASH_CHARS = 12
_VERSION_DIGEST_BYTES = 4 * 1024 * 1024  # larger files are matched by size when choosing a base


def _version_meta(root: Path, name: str) -> dict:
    try:
        path = _path(root, 'harness', 'versions', name + '.json')
        if path.is_file():
            with path.open('rb') as stream:
                raw = stream.read(_VERSION_TEXT_BYTES + 1)
            if len(raw) <= _VERSION_TEXT_BYTES:
                meta = json.loads(raw)
                if isinstance(meta, dict) and meta.get('version') == name:
                    return meta
    except (OSError, ValueError, RecursionError):
        pass
    return {}


def _version_files(folder: Path) -> dict[str, os.stat_result]:
    """Inventory the tree without following any links, including directory links."""
    todo = [folder]
    files = {}
    count = 0
    while todo:
        parent = todo.pop()
        with os.scandir(_path(folder, *parent.relative_to(folder).parts)) as children:
            for entry in children:
                count += 1
                if count > _VERSION_TREE_ENTRIES:
                    raise ValueError('目录过大，未比较')
                info = entry.stat(follow_symlinks=False)
                child = Path(entry.path)
                if stat.S_ISDIR(info.st_mode):
                    todo.append(child)
                else:
                    files[str(child.relative_to(folder))] = info
    return files


def _version_equal(old: Path, new: Path) -> bool:
    # Some product files are large. Compare in chunks; never load these into difflib.
    with old.open('rb') as a, new.open('rb') as b:
        while True:
            chunk = a.read(_VERSION_COMPARE_CHUNK)
            if chunk != b.read(_VERSION_COMPARE_CHUNK):
                return False
            if not chunk:
                return True


def _version_text(path: Path) -> str:
    with path.open('rb') as stream:
        raw = stream.read(_VERSION_TEXT_BYTES + 1)
    if len(raw) > _VERSION_TEXT_BYTES:
        raise ValueError('文件过大')
    if b'\x00' in raw:
        raise ValueError('二进制文件')
    try:
        return raw.decode('utf-8')
    except UnicodeError:
        raise ValueError('二进制文件或非 UTF-8 文本') from None


def _version_patch(before: str, after: str, old_label: str, new_label: str) -> str:
    patch = difflib.unified_diff(before.splitlines(keepends=True), after.splitlines(keepends=True),
                                 fromfile=old_label, tofile=new_label, lineterm='')
    lines = []
    omitted = 0
    for line in patch:
        if len(lines) < _VERSION_DIFF_LINES:
            line = line.removesuffix('\n')
            kind = ('dh' if line.startswith(('+++', '---', '@@')) else
                    'da' if line.startswith('+') else 'dd' if line.startswith('-') else 'dc')
            lines.append(f'<span class="{kind}">{_e(line)}</span>')
        else:
            omitted += 1
    if omitted:
        lines.append(f'<span class="dh">… 已省略 {omitted} 行</span>')
    return '<pre class="diff">' + ''.join(lines) + '</pre>' if lines else ''


def _version_file_change(old: Path, new: Path, rel: str, a, b) -> str:
    """Return an escaped change entry, or nothing for an unchanged file."""
    label, tone = ('新增', 'good') if a is None else ('删除', 'bad') if b is None else ('修改', '')
    sizes = ' → '.join(f'{s.st_size} B' if s is not None else '—' for s in (a, b))
    detail = ''
    try:
        existing = [s for s in (a, b) if s is not None]
        if any(stat.S_ISLNK(s.st_mode) for s in existing):
            # Validate the parent; readlink reads only the link itself (never its referent).
            relpath = Path(rel)
            targets = [os.readlink(_path(folder, *relpath.parent.parts) / relpath.name)
                       if s and stat.S_ISLNK(s.st_mode) else None
                       for folder, s in ((old, a), (new, b))]
            if targets[0] == targets[1]:
                return ''
            detail = '<p class="hint">符号链接（未跟随）: ' + ' → '.join(
                _e(t) if t is not None else '—' for t in targets) + '</p>'
        elif not all(stat.S_ISREG(s.st_mode) for s in existing):
            detail = '<p class="hint">特殊文件，未比较内容</p>'
        else:
            pa = _path(old, *Path(rel).parts) if a else None
            pb = _path(new, *Path(rel).parts) if b else None
            if a and b and a.st_size == b.st_size and _version_equal(pa, pb):
                if bool(a.st_mode & 0o111) == bool(b.st_mode & 0o111):
                    return ''
                detail = '<p class="hint">可执行权限变化</p>'
            elif any(s.st_size > _VERSION_TEXT_BYTES for s in existing):
                detail = '<p class="hint">文件过大，未展开差异</p>'
            else:
                before = _version_text(pa) if pa else ''
                after = _version_text(pb) if pb else ''
                if pb:
                    detail = _version_patch(before, after, f'{old.name}/{rel}' if a else '/dev/null',
                                            f'{new.name}/{rel}')
    except (ValueError, OSError) as exc:
        detail = f'<p class="hint">{_e(str(exc))}</p>'
    return (f'<li><div class="fhead">{_pill(label, tone)}<code>{_e(rel)}</code>'
            f'<span class="fsize">{sizes}</span></div>{detail}</li>')


def _version_diff(old: Path, new: Path) -> str:
    try:
        before, after = _version_files(old), _version_files(new)
    except (OSError, ValueError) as exc:
        return f'<p class="hint">无法比较版本目录：{_e(str(exc))}</p>'
    changes = ''.join(_version_file_change(old, new, rel, before.get(rel), after.get(rel))
                      for rel in sorted(before.keys() | after.keys()))
    return '<ul class="files">' + changes + '</ul>' if changes else '<p class="hint">无文件变化</p>'


def _version_manifest(folder: Path) -> str:
    try:
        manifest = _path(folder, 'MANIFEST.md')
        if manifest.is_file():
            size = manifest.stat().st_size
            try:
                text = _version_text(manifest)
            except ValueError as exc:
                return f'<p class="hint">MANIFEST.md：{_e(str(exc))} ({size} B)</p>'
            return '<h4>MANIFEST.md</h4><pre class="doc">' + _e(text) + '</pre>'
    except (OSError, ValueError):
        pass
    return '<p class="hint">MANIFEST.md 缺失或不可读</p>'


def _version_signature(folder: Path):
    """What each entry is, without its content; None when the tree cannot be inventoried."""
    try:
        out = {}
        for rel, info in _version_files(folder).items():
            if stat.S_ISLNK(info.st_mode):
                relpath = Path(rel)
                out[rel] = ('link', os.readlink(_path(folder, *relpath.parent.parts) / relpath.name))
            elif stat.S_ISREG(info.st_mode):
                out[rel] = ('file', info.st_size, bool(info.st_mode & 0o111))
            else:
                out[rel] = ('special',)
        return out
    except (OSError, ValueError):
        return None


class _Digests(dict):
    """Content hashes, read in chunks and only for files whose size and kind already agree."""
    def of(self, folder: Path, rel: str):  # the caller has checked the size limit
        key = (folder, rel)
        if key not in self:
            try:
                digest = hashlib.sha256()
                with _path(folder, *Path(rel).parts).open('rb') as stream:
                    while chunk := stream.read(_VERSION_COMPARE_CHUNK):
                        digest.update(chunk)
                self[key] = digest.digest()
            except (OSError, ValueError):
                self[key] = object()  # unreadable: equal to nothing
        return self[key]


def _version_distance(old, a, new, b, digests):
    """(how many entries differ between two inventoried versions, whether that is exact)."""
    count, exact = 0, True
    for rel in a.keys() | b.keys():
        x, y = a.get(rel), b.get(rel)
        if x != y:
            count += 1
        elif x[0] == 'file':
            if x[1] > _VERSION_DIGEST_BYTES:
                exact = False  # same size and mode; the content was not read
            elif digests.of(old, rel) != digests.of(new, rel):
                count += 1
    return count, exact


def _version_bases(names, folders):
    """For each version, the earlier version to compare it with.

    The repository numbers versions in the order they were first saved and records no
    parent, so the base is inferred: the earlier version with the fewest differing
    entries, the latest of those on a tie. Returns name -> (base, differing, exact);
    differing is None when the inference was not possible and the base is just the
    previous number. The difference shown on the page is always computed in full.
    """
    signatures = {n: _version_signature(folders[n]) if folders.get(n) else None for n in names}
    digests = _Digests()
    out = {}
    for i, name in enumerate(names[1:], 1):
        best = None
        if signatures[name] is not None:
            for other in names[:i]:
                if signatures[other] is None:
                    continue
                distance, exact = _version_distance(folders[other], signatures[other],
                                                    folders[name], signatures[name], digests)
                if best is None or distance <= best[1]:
                    best = (other, distance, exact)
        out[name] = best or (names[i - 1], None, True)
    return out


def _versions(root: Path, entries: list[dict], names: list[str], tasks, cells, means, delivered) -> str:
    saved, checked, designated = {}, {}, set()
    last = None
    for event in entries:
        data = event.get('data')
        if not isinstance(data, dict) or not isinstance(name := data.get('version'), str):
            continue
        kind = event.get('kind')
        if kind == 'harness_saved':
            saved[name] = {'created': event.get('time'), **data}
        elif kind == 'delivery_designated':
            designated.add(name)
            last = name
        elif kind == 'delivery_checked':
            problems = data.get('problems')
            text = str(data.get('outcome') or '未知')
            if isinstance(problems, list) and problems:
                text += ': ' + '; '.join(map(str, problems))
            checked.setdefault(name, []).append(text)

    folders, metas = {}, {}
    for name in names:
        meta = saved.get(name, {})
        # Only real version identifiers may select state files, even within the root.
        if re.fullmatch(r'v[0-9]+', name):
            if not meta:
                meta = _version_meta(root, name)
            try:
                candidate = _path(root, 'harness', 'versions', name)
                if candidate.is_dir():
                    folders[name] = candidate
            except (ValueError, OSError):
                pass
        metas[name] = meta
    bases = _version_bases(names, folders)

    cards = []
    for i, name in enumerate(names):
        meta, folder = metas[name], folders.get(name)
        chips = [_pill(str(meta.get('hash') or '—')[:_VERSION_HASH_CHARS], 'mono', tip='短哈希')]
        if last == name:
            chips.append(_pill('最后提名', 'accent'))
        elif name in designated:
            chips.append(_pill('曾提名'))
        for text in checked.get(name, []):
            chips.append(_pill('交付检查：' + text, 'good' if text == 'passed' else 'bad'))
        if name == delivered:
            chips.append(_pill('✓ 交付版本', 'good'))
        scored = [(t, m) for t in tasks if (m := _cell_mean(cells.get((t, name), []))) is not None]
        if len(tasks) <= 3:
            chips += [_pill(f'{t} {_num(float(m))}') for t, m in scored]
        elif name in means:
            chips.append(_pill(f'练习平均 {_num(float(means[name][0]))}（{means[name][1]}/{len(tasks)} 题）'))
        body = _version_manifest(folder) if folder else '<p class="hint">版本目录缺失或不可读</p>'
        if i:
            base, distance, exact = bases[name]
            other = folders.get(base)
            if distance is None:
                why = (f'无法按文件内容推断最接近的早期版本（版本目录缺失、过大或不可读），'
                       f'这里退回与上一编号 {base} 比较。系统不记录版本之间的派生关系。')
            else:
                count = f'{distance} 个文件不同' if exact else (
                    f'至少 {distance} 个文件不同；超过 {_VERSION_DIGEST_BYTES // 2**20} MiB 的同大小文件在推断时未读内容')
                why = (f'对比基准 {base}：按文件内容推断的最接近的早期版本（{count}）。'
                       '系统不记录版本之间的派生关系。')
                jumped = base != names[i - 1]
                chips.append(_pill(f'最接近 {base}' + ('（不是上一编号）' if jumped else ''),
                                   'accent' if jumped else '', tip=why))
            body += f'<h4>{_e(base)} → {_e(name)}</h4><p class="hint">{_e(why)}</p>'
            body += _version_diff(other, folder) if other and folder else '<p class="hint">缺少目录，无法比较</p>'
        tone = ' delivered' if name == delivered else ' named' if name in designated else ''
        cards.append(
            f'<details class="ver{tone}" id="ver-{_e(name)}"><summary><span class="vname">{_e(name)}</span>'
            f'<span class="vnote">{_e(meta.get("note") or "—")}</span>'
            f'<span class="vtime">{_e(_when(meta.get("created") or None))}</span>'
            f'<span class="vmeta">{"".join(chips)}</span></summary><div class="vbody">{body}</div></details>')
    return ('<section id="versions"><h2>版本</h2>'
            '<p class="lead">版本号是首次保存的先后顺序，时间为 UTC。系统不记录版本之间的派生关系：'
            '开发 agent 可以接着上一版改，也可以把旧版本拿回来另起一支。'
            '每个版本展开后的差异，是与按文件内容推断的最接近的早期版本相比。</p>'
            + ('<button type="button" id="expand" class="btn js-only">全部展开</button>' if names else
               '<p class="hint">尚无保存的版本。</p>')
            + f'<div class="tl">{"".join(cards)}</div></section>')
