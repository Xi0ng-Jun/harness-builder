"""Tests for `hb-host export DIR` (Stage 3)."""
import json
import os
import stat
from pathlib import Path

import pytest

from harness_builder import cli, delivery, harness_repo, scenario
from harness_builder.harness_repo import HarnessError, make_read_only, tree_hash


def _passed_state(open_stub_state, designate, make_harness, make_gateway, tmp_path):
    state = open_stub_state()
    gw = make_gateway()
    src = make_harness("correct", model_calls=1)
    # Add an extra non-executable file and a nested directory to verify permissions & tree_hash.
    sub = src / "helpers"
    sub.mkdir()
    (sub / "helper.py").write_text("VALUE = 42\n", encoding="utf-8")
    (sub / "run_helper.sh").write_text("#!/bin/sh\necho ok\n", encoding="utf-8")
    (sub / "run_helper.sh").chmod(0o755)
    meta = designate(state, src)
    chk = delivery.check(state, gw)
    assert chk["outcome"] == "passed"
    return state, meta, chk


def test_export_happy_path_json_permissions_and_readme(
    open_stub_state, designate, make_harness, make_gateway, tmp_path, capsys
):
    state, meta, chk = _passed_state(
        open_stub_state, designate, make_harness, make_gateway, tmp_path
    )
    out_dir = tmp_path / "exported"
    # Pre-create empty dir to verify empty existing dir is allowed.
    out_dir.mkdir()
    before_entries = state.ledger.entries()
    (state.root / "busy.lock").unlink(missing_ok=True)

    capsys.readouterr()
    code = cli.main(["--state", str(state.root), "--json", "export", str(out_dir)])
    captured = capsys.readouterr()
    assert code == 0, captured.err
    payload = json.loads(captured.out)

    assert payload["export"] == str(out_dir.resolve())
    assert payload["harness"] == str((out_dir / "harness").resolve())
    assert payload["readme"] == str((out_dir / "README.md").resolve())
    assert payload["version"] == meta["version"]
    assert payload["hash"] == meta["hash"]
    assert payload["seq"] == delivery.accepted(state)["seq"]
    assert payload["files"] >= 4

    # State remained read-only: no new ledger entries and no busy.lock created.
    assert state.ledger.entries() == before_entries
    assert not (state.root / "busy.lock").exists()

    # Exported harness is user-writable, preserves 0o111, and matches delivery tree_hash.
    hdir = out_dir / "harness"
    assert tree_hash(hdir) == meta["hash"]
    assert (hdir.stat().st_mode & 0o777) == 0o755
    assert ((hdir / "helpers").stat().st_mode & 0o777) == 0o755
    assert ((hdir / "start").stat().st_mode & 0o777) == 0o755
    assert ((hdir / "helpers" / "run_helper.sh").stat().st_mode & 0o777) == 0o755
    assert ((hdir / "helpers" / "helper.py").stat().st_mode & 0o777) == 0o644
    assert ((hdir / "MANIFEST.md").stat().st_mode & 0o777) == 0o644

    # README.md contents (Chinese)
    readme = (out_dir / "README.md").read_text(encoding="utf-8")
    for token in (
        meta["version"],
        meta["hash"],
        chk["manifest_sha256"],
        f"#{payload['seq']}",
        str(state.root),
        "[solver]",
        f'harness = "{hdir.resolve()}"',
        "MANIFEST.md",
        "tree_hash",
        "stub-solver",
    ):
        assert token in readme, token


def test_export_plain_text_and_project_stale_exemption(
    open_stub_state, designate, make_harness, make_gateway, tmp_path, monkeypatch, capsys
):
    state, meta, _ = _passed_state(
        open_stub_state, designate, make_harness, make_gateway, tmp_path
    )
    # Simulate a project dir whose project.toml points to state.root, with NO scenario built.
    proj = tmp_path / "proj"
    proj.mkdir()
    (proj / "tasks" / "p1").mkdir(parents=True)
    (proj / "tasks" / "e1").mkdir(parents=True)
    (proj / "materials").mkdir()
    (proj / "project.toml").write_text(
        f'''name = "proj"
state = "{state.root}"
[tasks]
path = "tasks"
practice = ["p1"]
exam = ["e1"]
[materials]
paths = ["materials"]
[solver]
product = "dsh"
model = "m1"
hours_per_task = 1
settings = {{ reasoning_effort = "high" }}
[developer]
product = "claude-code"
model = "m2"
hours = 1
requests = 10
[limits]
score_seconds = 60
enter_seconds = 60
parallel_runs = 1
run_budget = {{ requests = 10 }}
[exam]
repeats = 1
aggregate = "mean"
failure_score = 0
invalid_reruns = 0
uses = 1
without_model = false
''',
        encoding="utf-8",
    )
    monkeypatch.chdir(proj)
    dest = tmp_path / "plain-export"
    capsys.readouterr()
    code = cli.main(["export", str(dest)])
    out = capsys.readouterr().out
    assert code == 0
    assert meta["version"] in out and meta["hash"][:12] in out
    assert all(len(line) <= 100 for line in out.splitlines())


def test_export_errors_and_no_directory_creation_on_invalid_state(
    open_stub_state, designate, make_harness, make_gateway, tmp_path, capsys
):
    # Missing state dir must not create ledger/ or harness/ dirs inside it.
    missing_state = tmp_path / "does-not-exist"
    dest = tmp_path / "out-missing"
    assert cli.main(["--state", str(missing_state), "export", str(dest)]) == 1
    assert "ledger.jsonl" in capsys.readouterr().err
    assert not missing_state.exists()
    assert not dest.exists()

    # State with no accepted delivery.
    empty_state = open_stub_state()
    assert cli.main(["--state", str(empty_state.root), "export", str(dest)]) == 1
    assert "deliver" in capsys.readouterr().err
    assert not dest.exists()

    # Passed state: test target rejections and tampered repo rollback.
    state, meta, _ = _passed_state(
        open_stub_state, designate, make_harness, make_gateway, tmp_path
    )
    # 1. Existing non-empty directory
    non_empty = tmp_path / "non-empty"
    non_empty.mkdir()
    (non_empty / "keep.txt").write_text("keep")
    assert cli.main(["--state", str(state.root), "export", str(non_empty)]) == 1
    assert "非空" in capsys.readouterr().err
    assert (non_empty / "keep.txt").read_text() == "keep"

    # 2. Existing file target
    file_target = tmp_path / "file.txt"
    file_target.write_text("hi")
    assert cli.main(["--state", str(state.root), "export", str(file_target)]) == 1
    assert "不是目录" in capsys.readouterr().err

    # 3. Symlink target
    real_empty = tmp_path / "real-empty"
    real_empty.mkdir()
    link_target = tmp_path / "link-out"
    link_target.symlink_to(real_empty)
    assert cli.main(["--state", str(state.root), "export", str(link_target)]) == 1
    assert "符号链接" in capsys.readouterr().err

    # 4. Overlapping state dir
    assert cli.main(["--state", str(state.root), "export", str(state.root / "sub")]) == 1
    assert "重叠" in capsys.readouterr().err

    # 5. Tampered repo version fails and cleans up nothing created.
    stored = state.repo.path(meta["version"]) / "settings.json"
    os.chmod(stored.parent, 0o755)
    os.chmod(stored, 0o644)
    stored.write_text('{"answer": "tampered"}\n')
    make_read_only(stored.parent)
    tamper_out = tmp_path / "tamper-out"
    assert cli.main(["--state", str(state.root), "export", str(tamper_out)]) == 1
    assert "哈希" in capsys.readouterr().err
    assert not tamper_out.exists()


def test_export_cleans_up_on_copy_failure(
    open_stub_state, designate, make_harness, make_gateway, tmp_path, monkeypatch
):
    state, _, _ = _passed_state(
        open_stub_state, designate, make_harness, make_gateway, tmp_path
    )
    dest = tmp_path / "fail-clean"
    monkeypatch.setattr(
        delivery,
        "_export_readme",
        lambda **kw: (_ for _ in ()).throw(OSError("disk full")),
    )
    with pytest.raises(OSError, match="disk full"):
        delivery.export_accepted(state.root, dest)
    assert not dest.exists()
