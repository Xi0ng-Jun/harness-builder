"""Offline state viewer. To render the rich fixture without pytest, pass an output path:

    PYTHONPATH=src ../../.venv/bin/python tests/test_view.py var/view-sample.html
"""
import fcntl
import hashlib
import html
import json
import os
import re
import shutil
import stat
import sys
import tempfile
from html.parser import HTMLParser
from pathlib import Path

import pytest

from harness_builder import baseline, cli, delivery, exam, scenario
from harness_builder.runs import Runner
from harness_builder.state import exclusive, open_state

STUB = Path(__file__).parent / "stub_scenario"
PAYLOAD = "<script>alert(1)</script>"


def make_course(tmp):
    """Exercise the actual storage formats, scorer and exam, without a model or Docker."""
    stub = tmp / "scenario"
    shutil.copytree(STUB, stub, ignore=shutil.ignore_patterns("__pycache__"))
    config_path = stub / "scenario.json"
    cfg = json.loads(config_path.read_text())
    cfg["limits"]["dev_budget"] = {"requests": 41}
    cfg["exam"]["repeats"] = 1
    cfg["split"]["exam"] = ["e1"]
    cfg["tasks"] = [t for t in cfg["tasks"] if t["id"] in (*cfg["split"]["practice"], "e1")]
    config_path.write_text(json.dumps(cfg))
    state = open_state(tmp / "state", scenario.load(stub))
    baseline.run(state, None, tasks=["p1"])

    runner = Runner(state, "dev", state.scenario.practice)
    folder = tmp / "candidate"
    shutil.copytree(stub / "harness", folder)
    state.ledger.append("dev_session_started", session="s0001", remaining_seconds=600)
    for mode, note in [("none", "First attempt"), ("correct", f"Review note: {PAYLOAD}")]:
        (folder / "settings.json").write_text(json.dumps({"answer": mode}) + "\n")
        manifest = f"Manifest: {mode} solver\n"
        if mode == "correct":
            manifest += f"Manifest example: {PAYLOAD}\n"
        (folder / "MANIFEST.md").write_text(manifest)
        (folder / "changes.txt").write_text("First draft\n" if mode == "none" else
                                            f"Check all answer fields\nFile example: {PAYLOAD}\n")
        meta = state.repo.save(folder, note=note)
        runner.run("p1", meta["version"])
        state.ledger.append("delivery_designated", version=meta["version"], hash=meta["hash"])

    product = tmp / "partial-product"
    product.mkdir()
    (product / "answer.json").write_text('{"color": "red"}')  # only 1/2 fields of p1
    runner.score("p1", product)
    state.ledger.append("dev_session_finished", session="s0001", seconds=73,
                        usage={"pool": "dev", "requests": 7, "input_tokens": 210,
                               "output_tokens": 42, "total_tokens": 252})
    assert delivery.check(state, None)["outcome"] == "passed"
    scores = exam.run(state, None)["results"]
    assert {name: data["aggregate"] for name, data in scores.items()} == {"delivered": 1, "general": 0}
    return state


def snapshot(root):
    """Ignore access time, but detect additions, renames, rewrites and metadata changes."""
    result = {}
    for path in [root, *root.rglob("*")]:
        info = path.lstat()
        digest = (hashlib.sha256(path.read_bytes()).hexdigest() if stat.S_ISREG(info.st_mode)
                  else str(path.readlink()) if path.is_symlink() else None)
        result[path.relative_to(root)] = (info.st_mode, info.st_size, info.st_mtime_ns, digest)
    return result


def render(root, out):
    before = snapshot(root)
    assert cli.main(["--state", str(root), "view", "--out", str(out)]) == 0
    assert snapshot(root) == before
    return out.read_text(encoding="utf-8")


class TableRows(HTMLParser):
    """Extract visible table cells without depending on CSS, whitespace or inline markup."""
    def __init__(self, page):
        super().__init__()
        self.rows = []
        self.cell = None
        self.feed(page)

    def handle_starttag(self, tag, attrs):
        if tag == "tr":
            self.rows.append([])
        elif tag in ("td", "th"):
            self.cell = []

    def handle_data(self, data):
        if self.cell is not None:
            self.cell.append(data)

    def handle_endtag(self, tag):
        if tag in ("td", "th"):
            self.rows[-1].append(" ".join(" ".join(self.cell).split()))
            self.cell = None


def version_cards(page):
    """Version name -> the text of its card, markup removed and entities decoded."""
    cards = {}
    for chunk in page.split('<details class="ver')[1:]:
        name = re.search(r'id="ver-(v[0-9]+)"', chunk)[1]
        cards[name] = html.unescape(re.sub(r"<[^>]+>", " ", chunk.split("</details>")[0]))
    return cards


def test_view_complete_course(tmp_path):
    state = make_course(tmp_path)
    assert (state.root / "busy.lock").exists()  # include even this metadata in the snapshot
    page = render(state.root, tmp_path / "page.html")
    for title in ("现在", "版本", "练习题", "考试", "花费", "去哪里看"):
        assert title in page
    for anchor in ("overview", "versions", "practice", "exam", "costs", "runs"):
        assert f'href="#{anchor}"' in page and f'<section id="{anchor}">' in page
    # All three attacker-controlled sources are shown as text, not markup.
    assert PAYLOAD not in page
    decoded = html.unescape(page)
    for prefix in ("Review note: ", "Manifest example: ", "File example: "):
        assert prefix + PAYLOAD in decoded
    assert "+Check all answer fields" in decoded and "-First draft" in decoded
    assert '<span class="da">' in page and '<span class="dd">' in page  # the diff is coloured by line
    rows = TableRows(page).rows
    cards = version_cards(page)
    assert list(cards) == ["v0", "v1", "v2"]
    for version, nomination in (("v0", None), ("v1", "曾提名"), ("v2", "最后提名")):
        assert [n for n in ("曾提名", "最后提名") if n in cards[version]] == [n for n in (nomination,) if n]
    assert "交付检查：passed" in cards["v2"] and "交付版本" in cards["v2"] and "交付版本" not in cards["v1"]
    assert "initial harness" in cards["v0"] and "First attempt" in cards["v1"]
    # The summary tiles answer the first questions without reading a table.
    tiles = html.unescape(re.sub(r"<[^>]+>", " ", page.split('<div class="tiles">')[1].split("<h2>")[0]))
    for text in ("考试结果", "+1.0 相对基线", "交付版本", "交付检查通过", "开发用量", "保存的版本"):
        assert text in tiles
    # Each practice score belongs in the right version's column. The partial product
    # has no harness version; 0.5 must never be presented as a run score.
    matrix_row = next(c for c in rows if c and c[0] == "p1" and any("基线" in v for v in c))
    assert len(matrix_row) == 4
    for cell, score in zip(matrix_row[1:], (0, 0, 1)):
        assert re.search(rf"(?<![\w.]){score}(?:\.0+)?(?![\w.])", cell)
    assert "0.5" not in " ".join(matrix_row)
    assert "单独判卷" in page and any("p1" in r and "0.5" in " ".join(r) for r in rows)
    for term in ("delivered", "general", "x0001", "harbor view", "dev/runs/r0003"):
        assert term in decoded
    for name, version, score, delta in (("delivered", "v2", 1, "+1.0"), ("general", "v0", 0, "—")):
        row = next(r for r in rows if r[:2] == [name, version])
        assert float(row[3]) == score and row[4] == delta and "scored" in " ".join(row)
    requests = next(r for r in rows if r[0] == "requests")
    assert requests[1:3] == ["7", "41"]
    seconds = next(r for r in rows if r[0] == "开发时间（秒）")
    assert float(seconds[1]) == 73 and int(seconds[2]) == 600
    costs = next(r for r in rows if r[0] == "开发 agent")
    assert costs[1] == "7" and costs[-1] == "252"
    assert not re.search(r'(?:src|href)\s*=\s*["\'](?:https?:)?//', page, re.I)
    assert "@import" not in page and "url(" not in page  # nothing is fetched, fonts included


def test_view_live_partial_ledger(open_stub_state, tmp_path, monkeypatch):
    state = open_stub_state()
    state.ledger.append("dev_session_started", session="s0042")
    state.ledger.append("op_request", id="pending-probe", op="run", args={"task": "p2"})
    state.ledger.append("run_started", area="dev", pool="dev", run="r0042", task="p2", version="v0")
    usage = [dict(pool="dev", owner="developer/s0042", requests=1),
             dict(pool="dev", owner="dev/runs/r0042", requests=1),
             dict(pool="baseline", owner="dev/runs/r0020", requests=18)]
    (state.root / "model-requests.jsonl").write_text("".join(json.dumps(row) + "\n" for row in usage))
    with state.ledger.path.open("ab") as stream:
        stream.write(b'{"seq":999,"kind":"run_finished"')  # writer has not finished this line
    monkeypatch.chdir(tmp_path)
    with exclusive(state.root, "development session"):
        before = snapshot(state.root)
        with monkeypatch.context() as m:
            m.setattr(fcntl, "flock", lambda *a: pytest.fail("view tested or acquired a lock"))
            # Even an explicit --scenario must not be opened. --out defaults outside state.
            assert cli.main(["--scenario", str(tmp_path / "absent"),
                             "--state", str(state.root), "view"]) == 0
        assert snapshot(state.root) == before
    page = (tmp_path / "hb-view.html").read_text()
    for term in ("正在进行", "initial harness", "development session", f"pid {os.getpid()}",
                 "不测试锁", "此 PID 在本机存在"):
        assert term in page
    rows = TableRows(page).rows
    assert any("pending-probe" in r and "p2" in r for r in rows)
    assert any("dev/r0042" in r and "p2" in r and "v0" in r for r in rows)
    assert any(r[:2] == ["requests", "2"] for r in rows)


def _save(state, tmp_path, name, files):
    folder = tmp_path / "drafts" / name
    folder.mkdir(parents=True)
    for rel, text in files.items():
        (folder / rel).write_text(text)
    return state.repo.save(folder)["version"]


def test_version_is_compared_with_the_closest_earlier_version(open_stub_state, tmp_path, monkeypatch):
    """Numbers are the order of saving. A version taken up again from an older one is not
    shown as a rewrite of the version saved just before it."""
    state = open_stub_state()
    notes = "".join(f"rule {i}\n" for i in range(30))
    line = _save(state, tmp_path, "a", {"start": "run\n", "notes.md": notes})
    other = _save(state, tmp_path, "b", {"start": "something else\n", "tool.py": "x = 1\n", "more.txt": "y\n"})
    again = _save(state, tmp_path, "c", {"start": "run\n", "notes.md": notes + "rule 30\n"})
    assert (line, other, again) == ("v1", "v2", "v3")
    page = render(state.root, tmp_path / "branch.html")
    card = version_cards(page)["v3"]
    assert "v1 → v3" in card and "v2 → v3" not in card
    assert "最接近 v1（不是上一编号）" in card and "1 个文件不同" in card
    assert "系统不记录版本之间的派生关系" in card
    assert "+rule 30" in card and "tool.py" not in card

    # When the folders cannot be inventoried the page says so and falls back to the number.
    from harness_builder import view
    monkeypatch.setattr(view, "_VERSION_TREE_ENTRIES", 1)
    card = version_cards(render(state.root, tmp_path / "large.html"))["v3"]
    assert "v2 → v3" in card and "退回与上一编号 v2" in card and "目录过大，未比较" in card


def test_missing_and_unreadable_scores_are_not_zero(open_stub_state, tmp_path):
    state = open_stub_state()
    for i in (1, 2):
        run = f"r{i:04}"
        base = dict(area="dev", pool="dev", run=run, task=f"p{i}", version="v0")
        state.ledger.append("run_started", **base)
        state.ledger.append("run_finished", **base, run_result={"seconds": 1, "exit_code": 0},
                            score_result={"exit_code": 0, "timed_out": False},
                            usage=None, invalid={"verdict": "valid"})
        score = state.root / "dev" / "runs" / run / "score"
        score.mkdir(parents=True)
        if i == 2:
            (score / "score.json").write_text("not JSON")
    rows = TableRows(render(state.root, tmp_path / "scores.html")).rows
    for task, status in (("p1", "缺失"), ("p2", "无法读取分数")):
        assert any(r and r[0] == task and status in " ".join(r[1:]) for r in rows)


def test_view_refuses_output_inside_state_even_via_symlink(open_stub_state, tmp_path):
    root = open_stub_state().root
    alias = tmp_path / "alias"
    alias.symlink_to(root, target_is_directory=True)
    before = snapshot(root)
    for out in (root / "nested" / "page.html", alias / "ledger" / "head.json"):
        assert cli.main(["--state", str(root), "view", "--out", str(out)]) == 1
        assert snapshot(root) == before


def test_complete_corrupt_record_is_not_reported_as_a_snapshot(open_stub_state, tmp_path):
    root = open_stub_state().root
    with (root / 'ledger/ledger.jsonl').open('ab') as stream:
        stream.write(b'broken record\n')
    out = tmp_path / 'view.html'
    out.write_text('previous snapshot')
    assert cli.main(['--state', str(root), 'view', '--out', str(out)]) == 1
    assert out.read_text() == 'previous snapshot'


def test_existing_command_still_requires_scenario(tmp_path, capsys):
    with pytest.raises(SystemExit) as exc:
        cli.main(["--state", str(tmp_path / "state"), "status"])
    assert exc.value.code == 2 and "--scenario" in capsys.readouterr().err
    assert not (tmp_path / "state").exists()


def test_view_exam_comparison_columns_and_cost_joining(
    open_stub_state, edit_config, designate, make_harness, make_gateway, tmp_path
):
    edit_config(lambda c: c["exam"].update(without_model=True, repeats=1))
    state = open_stub_state()
    gw = make_gateway()
    designate(state, make_harness("correct", model_calls=1, needs_model=True))
    assert delivery.check(state, gw)["outcome"] == "passed"
    exam.run(state, gw)

    page = render(state.root, tmp_path / "view.html")
    rows = TableRows(page).rows
    header = next(r for r in rows if r and r[0] == "对象")
    assert header == [
        "对象", "版本", "模型", "汇总（mean）", "相对基线", "e1", "e2", "e3", "耗时", "请求数", "Token"
    ]

    by_obj = {r[0]: r for r in rows if r and r[0] in ("delivered", "general", "delivered-without-model")}
    assert by_obj["delivered"][3:5] == ["1.0", "+1.0"]
    assert by_obj["delivered"][-2:] == ["3", str(gw.pool_usage("exam")["total_tokens"])]
    assert by_obj["delivered-without-model"][2:5] == ["禁用", "0.0", "0"]
    assert by_obj["delivered-without-model"][-2:] == ["0", "0"]
    assert by_obj["general"][3:5] == ["0.0", "—"]
    assert by_obj["general"][-2:] == ["0", "0"]
    assert "上游错误" not in page


def test_view_exam_shows_nonzero_upstream_errors_inline(open_stub_state, tmp_path):
    state = open_stub_state()
    state.ledger.append("exam_started", exam="x0001",
                        objects=[{"name": "delivered", "version": "v1", "hash": "h1"}],
                        tasks=["e1", "e2"],
                        settings={"repeats": 1, "aggregate": "mean", "failure_score": 0})
    for run_id, task, err_n in (("r0001", "e1", 2), ("r0002", "e2", 0)):
        state.ledger.append("run_finished", area="exam/x0001", pool="exam", run=run_id,
                            task=task, version="v1", run_result={"seconds": 1.0, "exit_code": 0},
                            score_result={"exit_code": 0, "timed_out": False},
                            usage={"requests": 3, "total_tokens": 100, "upstream_errors": err_n},
                            invalid={"verdict": "valid"})
        state.ledger.append("exam_run", exam="x0001", object="delivered", task=task,
                            repeat=1, attempt=1, area="exam/x0001", run=run_id,
                            outcome="scored", score=1.0)
    state.ledger.append("exam_finished", exam="x0001",
                        results={"delivered": {"aggregate": 1.0, "counted": 2,
                                               "no_score": 0, "without_valid_run": []}},
                        changed_since_start=[])
    page = render(state.root, tmp_path / "view-err.html")
    rows = TableRows(page).rows
    header = next(r for r in rows if r and r[0] == "对象")
    assert header == ["对象", "版本", "模型", "汇总（mean）", "相对基线", "e1", "e2", "耗时", "请求数", "Token"]
    delivered_row = next(r for r in rows if r and r[0] == "delivered")
    assert "第 1 次 / 尝试 1：1.0（scored） · 上游错误 2" == delivered_row[5]
    assert "第 1 次 / 尝试 1：1.0（scored）" == delivered_row[6]
    assert "上游错误 0" not in page


if __name__ == "__main__":
    if len(sys.argv) != 2:
        raise SystemExit(f"Usage: {sys.argv[0]} OUTPUT.html")
    output = Path(sys.argv[1]).resolve()
    output.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory() as scratch:
        render(make_course(Path(scratch)).root, output)
