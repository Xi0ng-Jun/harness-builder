"""A point-in-time, read-only view of one development. No State, Ledger or locks."""
from __future__ import annotations

import difflib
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

from . import display, report

MISSING = "缺失（missing）"
DASH = "—"
POOL_NAMES = {"baseline": "基线", "developer": "开发 agent", "dev": "开发运行",
              "delivery": "交付检查", "check": "接入检查", "exam": "考试", "side": "旁测"}


def _e(value) -> str:
    return html.escape(str(value) if value is not None else DASH)


def _table(headers, rows) -> str:
    """Cells are always plain text, including cells assembled from several records."""
    head = "".join(f"<th>{_e(v)}</th>" for v in headers)
    body = "".join("<tr>" + "".join(f"<td>{_e(v)}</td>" for v in row) + "</tr>" for row in rows)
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


def _now(root, entries, config, costs, now, ledger_missing):
    pending = _pending(entries)
    sessions = [e for (op, _, _), e in pending.items() if op == 'dev_session']
    finished = [e['data'] for e in entries if e['kind'] == 'dev_session_finished']
    seconds = round(sum(d.get('seconds', 0) for d in finished), 3)
    count = len(finished) + len(sessions)
    out = ['<h2>现在</h2>', f'<p>状态目录：<code>{_e(root)}</code></p>',
           f'<p>生成时间（UTC）：{_e(now.isoformat(timespec="seconds"))}。总记录：{len(entries)} 条；'
           f'最后一条（UTC）：{_e(entries[-1]["time"] if entries else None)}。</p>',
           f'<p>{_e(_lock_text(root))}。这里只读文件文字，不测试锁；PID 存在不代表仍持有锁。</p>',
           f'<p>开发会话：{count} 次；已结束 {len(finished)} 次，共 {_e(seconds)} 秒。'
           f'材料添加：{sum(e["kind"] == "material_added" for e in entries)} 次。</p>']
    if ledger_missing:
        out.append(f'<p>ledger/ledger.jsonl：{MISSING}</p>')
    used = {k: costs['developer'][k] + costs['dev'][k] for k in report.COUNTERS}
    if sessions:
        current = sessions[-1]  # the development pool is exclusive; older unmatched starts may be stale
        seconds += _elapsed(current['time'], now) or 0
        requests, extra = _live_usage(root, entries, current)
        for k, n in extra.items():
            used[k] += n
        n = MISSING if requests is None else requests
        out.append(f'<p>当前会话 {_e(current["data"]["session"])} 至今的请求数：{_e(n)}。'
                   '下表的用时包含本次会话的估算时间；用量包含已入账用量和请求日志中尚未结算的部分。</p>')
    limits = config.get('limits', {})
    caps = limits.get('dev_budget') or {}
    rows = []
    for label, value, cap in [('开发时间（秒）', seconds, limits.get('dev_seconds')),
                              *((k, used.get(k, 0), caps.get(k)) for k in dict.fromkeys(['requests', *caps]))]:
        rows.append((label, value, '不限' if cap is None else cap,
                     f'{value / cap:.1%}' if cap else DASH))
    out += [_table(['开发用量', '已用', '上限', '已用比例'], rows), '<h3>正在进行</h3>']
    rows = []
    for (op, area, ident), e in pending.items():
        d = e['data']
        args = d.get('args') or {}
        age = _elapsed(e['time'], now)
        label = OPERATIONS[op][0] + (f"：{d.get('op')}" if op == 'op' else '')
        rows.append((label, f'{area}/{ident}' if area else ident, d.get('task', args.get('task')),
                     d.get('version', args.get('version')), e['time'], age))
    out.append(_table(['操作', '标识', '题目', '版本', '开始（UTC）', '距今（秒）'], rows) if rows
               else '<p>没有只记录了开始、尚未记录结束的操作。</p>')
    return ''.join(out)


def _latest(entries, event):
    """Most recent state of each run/scoring, retaining original insertion order."""
    return {(e['data']['area'], e['data'][event]): e for e in entries
            if e['kind'] in (event + '_started', event + '_aborted', event + '_finished')}


def _score(root, spec, area, folder, ident):
    # Same finite-number rule as Scenario.score_value, without opening a scenario.
    try:
        path = _path(root, area, folder, ident, 'score', spec['file'])
        if not stat.S_ISREG(path.stat().st_mode):
            return '无法读取分数'
        text = path.read_text(encoding='utf-8')
        if 'key' in spec:
            value = json.loads(text)
            for key in spec['key'].split('.'):
                value = value[key]
            if not isinstance(value, (int, float)):
                return '无法读取分数'
        else:
            value = text.strip()
        score = float(value)
        if math.isfinite(score):
            return str(score)
    except FileNotFoundError:
        return f'分数文件{MISSING}'
    except (ValueError, KeyError, OSError, TypeError, OverflowError, RecursionError):
        pass
    return '无法读取分数'


def _result(root, spec, e, kind):
    d = e['data']
    if e['kind'].endswith('_started'):
        return '正在进行'
    if e['kind'].endswith('_aborted'):
        return '已中止：' + str(d.get('error', DASH))
    value = _score(root, spec, d['area'], kind + 's', d[kind])
    invalid = d.get('invalid') or {}
    if invalid.get('verdict') == 'invalid':
        value += '（无效：' + str(invalid.get('reason', DASH)) + '）'
    elif invalid.get('verdict') == 'check_error':
        value += '（无效判定出错）'
    result = d.get('score_result') or {}
    if result.get('timed_out') or result.get('exit_code', 0) != 0:
        value += '（判卷超时）' if result.get('timed_out') else f"（判卷退出码：{result.get('exit_code')}）"
    return value


def _practice(root, tasks, names, spec, runs, scorings):
    cells = defaultdict(list)
    for (area, ident), e in runs.items():
        d = e['data']
        if d['task'] not in tasks or area.split('/')[0] in ('exam', 'side'):
            continue
        baseline = d.get('pool') == 'baseline'
        version = 'v0' if baseline else d['version']
        label = f'基线 baseline · {ident}' if baseline else ident if area == 'dev' else f'{area}/{ident}'
        value = _result(root, spec, e, 'run')
        cells[d['task'], version].append(f'{label}：{value}')
    rows = ([task, *('\n'.join(cells[task, v]) or DASH for v in names)] for task in tasks)
    out = ['<h2>练习题</h2>', _table(['题目 / 版本', *names], rows), '<h3>单独判卷</h3>',
           '<p>这些分数来自对产物目录的单独判卷，不是某个已保存版本的实跑结果。</p>']
    rows = [(f'{area}/{ident}', e['time'], e['data'].get('task'), e['data'].get('source'),
             _result(root, spec, e, 'score')) for (area, ident), e in scorings.items()]
    out.append(_table(['标识', '记录时间（UTC）', '题目', '来源', '分数'], rows) if rows else '<p>尚无单独判卷。</p>')
    return ''.join(out)


def _exams(entries):
    out = ['<h2>考试</h2>']
    sittings = {}
    side = []
    run_entries = {}
    for e in entries:
        kind, d = e['kind'], e['data']
        xid = d.get('exam')
        if kind == 'exam_started':
            sittings[xid] = {'start': d, 'rows': [], 'end': None}
        elif kind == 'exam_run' and xid in sittings:
            sittings[xid]['rows'].append(d)
        elif kind in ('exam_finished', 'exam_closed') and xid in sittings:
            sittings[xid]['end'] = e
        elif kind == 'side_run':
            side.append(d)
        elif kind == 'run_finished' and d.get('area') and d.get('run'):
            run_entries[(d['area'], d['run'])] = e
    if not sittings:
        out.append('<p>尚未开始考试。</p>')
    for xid, sitting in sittings.items():
        start, end = sitting['start'], sitting['end']
        status = '尚未结束' if not end else '已结束' if end['kind'] == 'exam_finished' else '已按现状关闭'
        out.append(f'<h3>{_e(xid)} · {status}</h3>')
        cells = defaultdict(list)
        for d in sitting['rows']:
            value = d.get('score')
            finished = run_entries.get((d.get('area'), d.get('run')))
            err_n = (((finished or {}).get('data') or {}).get('usage') or {}).get('upstream_errors')
            err_part = f' · 上游错误 {err_n}' if type(err_n) is int and err_n > 0 else ''
            cells[d['object'], d['task']].append(f"第 {d['repeat']} 次 / 尝试 {d['attempt']}："
                                               f"{value if value is not None else DASH}（{d['outcome']}）{err_part}")
        comp = report.build_exam_comparison(start, sitting['rows'], end, run_entries)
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
        out.append(_table(report.comparison_headers(start), rows))
        if comp['baseline'] is None:
            out.append('<p>本次考试没有基线对象。</p>')
        if any(crow.get('delta_approx') for crow in comp['rows']):
            out.append('<p>注：带 * 的差值表示参与对比的一方存在无正式分或无效缺失的运行。</p>')
    if side:
        rows = [(d.get('version'), d.get('task'), d.get('attempt'), d.get('run'),
                 '允许' if d.get('model_allowed', True) else '禁用', d.get('outcome'), d.get('score')) for d in side]
        out += ['<h3>旁测（side_run，不是考试）</h3>', _table(['版本', '题目', '尝试', '运行', '模型', '结果', '分数'], rows)]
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
        rows.append((d.get('task'), d.get('version'), '允许' if d.get('model_allowed', True) else '禁用',
                     text if exists else f'{text}：{MISSING}'))
    return ('<h2>去哪里看</h2><p>用 Harbor 跑题的场景，每次运行的 Harbor 记录在运行目录的 '
            '<code>out/harbor</code> 下，可用 Harbor 查看器浏览：'
            '<code>harbor view &lt;运行目录&gt;/out/harbor</code>。查看器的“summarize”功能会往它打开的'
            '目录里写文件，而运行目录在状态目录内；要用这个功能，先把该目录复制到别处再打开。</p>'
            + (_table(['题目', '版本', '模型', '运行目录'], rows) if rows else '<p>尚无运行。</p>'))


_STYLE = '''body{font:16px/1.6 system-ui,sans-serif;color:#182a35;background:#fafaf7;
max-width:80rem;margin:2rem auto;padding:0 1.3rem}h1,h2,h3{line-height:1.25}h2{margin-top:2.2rem;
border-top:2px solid #368177;padding-top:.6rem}h3{font-size:1.08rem}p{margin:.6rem 0}
table{border-collapse:collapse;min-width:min(100%,36rem);background:white;margin:.4rem 0}
th,td{border:1px solid #d1dad6;text-align:left;vertical-align:top;padding:.35rem .65rem;
white-space:pre-line;overflow-wrap:anywhere}th{background:#e8f1ec}.scroll{overflow-x:auto}
details{border:1px solid #d1dad6;padding:.45rem .8rem;margin:.5rem 0}summary{cursor:pointer}
pre{background:#f0f2ef;padding:.65rem;overflow:auto}code{overflow-wrap:anywhere}'''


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
    costs = _costs(entries)
    rows = [(POOL_NAMES.get(p, p), *(u[k] for k in report.COUNTERS)) for p, u in costs.items()]
    parts = ['<!doctype html><html lang="zh-CN"><head><meta charset="utf-8">',
             '<meta name="viewport" content="width=device-width,initial-scale=1">',
             '<title>开发进展</title><style>', _STYLE, '</style></head><body><main><h1>开发进展</h1>',
             _now(root, entries, config, costs, datetime.now(timezone.utc), ledger_missing),
             _versions(root, entries, names),
             _practice(root, (split or config.get('split', {})).get('practice', []), names,
                       config.get('score', {}), _latest(entries, 'run'), _latest(entries, 'score')),
             _exams(entries), '<h2>花费</h2><p>只计总记录中已结算的请求和 token，不重复计入请求日志。</p>',
             _table(['用途', *report.COUNTERS], rows), _where(root, entries), '</main></body></html>']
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
            lines.append(line.removesuffix('\n'))
        else:
            omitted += 1
    if omitted:
        lines.append(f'… 已省略 {omitted} 行')
    return '<pre>' + _e('\n'.join(lines)) + '</pre>' if lines else ''


def _version_file_change(old: Path, new: Path, rel: str, a, b) -> str:
    """Return an escaped change entry, or nothing for an unchanged file."""
    label = '新增' if a is None else '删除' if b is None else '修改'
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
            detail = '符号链接（未跟随）: ' + ' → '.join(_e(t) if t is not None else '—' for t in targets)
        elif not all(stat.S_ISREG(s.st_mode) for s in existing):
            detail = '特殊文件，未比较内容'
        else:
            pa = _path(old, *Path(rel).parts) if a else None
            pb = _path(new, *Path(rel).parts) if b else None
            if a and b and a.st_size == b.st_size and _version_equal(pa, pb):
                if bool(a.st_mode & 0o111) == bool(b.st_mode & 0o111):
                    return ''
                detail = '可执行权限变化'
            elif any(s.st_size > _VERSION_TEXT_BYTES for s in existing):
                detail = '文件过大，未展开差异'
            else:
                before = _version_text(pa) if pa else ''
                after = _version_text(pb) if pb else ''
                if pb:
                    detail = _version_patch(before, after, f'{old.name}/{rel}' if a else '/dev/null',
                                            f'{new.name}/{rel}')
    except (ValueError, OSError) as exc:
        detail = _e(str(exc))
    return f'<li>{label} <code>{_e(rel)}</code> ({sizes}) {detail}</li>'


def _version_diff(old: Path, new: Path) -> str:
    try:
        before, after = _version_files(old), _version_files(new)
    except (OSError, ValueError) as exc:
        return f'<p>无法比较版本目录：{_e(str(exc))}</p>'
    changes = ''.join(_version_file_change(old, new, rel, before.get(rel), after.get(rel))
                      for rel in sorted(before.keys() | after.keys()))
    return '<ul>' + changes + '</ul>' if changes else '<p>无文件变化</p>'


def _version_manifest(folder: Path) -> str:
    try:
        manifest = _path(folder, 'MANIFEST.md')
        if manifest.is_file():
            size = manifest.stat().st_size
            try:
                text = _version_text(manifest)
            except ValueError as exc:
                return f'<p>MANIFEST.md：{_e(str(exc))} ({size} B)</p>'
            return '<h4>MANIFEST.md</h4><pre>' + _e(text) + '</pre>'
    except (OSError, ValueError):
        pass
    return '<p>MANIFEST.md 缺失或不可读</p>'


def _versions(root: Path, entries: list[dict], names: list[str]) -> str:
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

    rows, details = [], []
    previous = None
    for i, name in enumerate(names):
        folder = None
        meta = saved.get(name, {})
        # Only real version identifiers may select state files, even within the root.
        if re.fullmatch(r'v[0-9]+', name):
            if not meta:
                meta = _version_meta(root, name)
            try:
                candidate = _path(root, 'harness', 'versions', name)
                if candidate.is_dir():
                    folder = candidate
            except (ValueError, OSError):
                pass
        nomination = '最后提名' if last == name else '曾提名' if name in designated else '未提名'
        values = (name, meta.get('created') or '—', meta.get('note') or '—',
                  str(meta.get('hash') or '—')[:_VERSION_HASH_CHARS], nomination,
                  '; '.join(checked.get(name, [])) or '—')
        rows.append('<tr>' + ''.join(f'<td>{_e(v)}</td>' for v in values) + '</tr>')
        body = _version_manifest(folder) if folder else '<p>版本目录缺失或不可读</p>'
        if i:
            body += f'<h4>{_e(names[i - 1])} → {_e(name)}</h4>'
            body += _version_diff(previous, folder) if previous and folder else '<p>缺少目录，无法比较</p>'
        details.append(f'<details><summary>{_e(name)} 详情</summary>{body}</details>')
        previous = folder
    return ('<section id="versions"><h2>版本</h2><table><thead><tr><th>版本</th><th>保存时间（UTC）</th>'
            '<th>说明</th><th>短哈希</th><th>提名</th><th>交付检查</th></tr></thead><tbody>'
            + ''.join(rows) + '</tbody></table>' + ''.join(details) + '</section>')
