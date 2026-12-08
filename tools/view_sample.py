"""Render `hb-host view` on a made-up state directory, to look at the page without a server run.

    PYTHONPATH=src python3 tools/view_sample.py OUT.html [--stage full|live|empty]

The state is written with the real Ledger and HarnessRepo, so the record formats are the
ones the page reads in production, but its content is invented: thirteen versions (one
branch goes back to an earlier version), two practice tasks, aborted and invalid runs,
a passed delivery check and one exam of three objects. `live` stops in the middle of the
development session; `empty` is a project that has only been set up.
"""
from __future__ import annotations

import argparse
import json
import os
import stat
import tempfile
from datetime import datetime, timedelta, timezone
from pathlib import Path

from harness_builder import harness_repo, ledger, view

PRACTICE = ["drc-waiver-check", "timing-slack-summary"]
EXAM = ["lvs-mismatch-triage", "antenna-violation-report"]
MODEL = "deepseek-v4-1-flash"
CONFIG = {
    "models": {"solver": MODEL, "developer": MODEL},
    "limits": {"run_seconds": 1800, "score_seconds": 60, "enter_seconds": 60,
               "run_budget": {"requests": 10}, "dev_budget": {"requests": 300},
               "dev_seconds": 3600, "parallel_runs": 1},
    "score": {"file": "score.json", "key": "score"},
    "split": {"practice": PRACTICE, "exam": EXAM},
    "solver_settings": {"reasoning_effort": "high"},
    "exam": {"compare": {"baseline": "harness"}, "repeats": 2, "aggregate": "mean",
             "failure_score": 0, "invalid_reruns": 1, "uses": 1, "without_model": True},
}

START = """#!/bin/sh
# Start command of the solving agent. The task arrives on stdin.
exec python3 -B /opt/hb/launch.py
"""
MANIFEST = """# Harness manifest

This folder adapts the general agent to one-shot sign-off tasks.

## `start` (executable)

Hands the task to the product's own launcher. Without it nothing runs.
"""


class Story:
    def __init__(self, root: Path):
        self.root = root
        self.time = datetime(2026, 12, 7, 10, 40, tzinfo=timezone.utc)
        ledger.now = harness_repo.now = self.now  # both stamp their records with this clock
        self.ledger = ledger.Ledger(root / "ledger")
        self.repo = harness_repo.HarnessRepo(root / "harness", self.ledger)
        self.work = root.parent / "workspace"
        self.work.mkdir()
        self.counters: dict[str, int] = {}
        self.ops = 0

    def now(self) -> str:
        return self.time.isoformat(timespec="seconds")

    def wait(self, seconds: float) -> None:
        self.time += timedelta(seconds=seconds)

    def log(self, kind: str, **data) -> dict:
        self.wait(1)
        return self.ledger.append(kind, **data)

    def save(self, files: dict[str, str], note: str) -> str:
        folder = Path(tempfile.mkdtemp(dir=self.work)) / "harness"
        for rel, text in files.items():
            path = folder / rel
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)
            if rel == "start" or rel.endswith(".py"):
                path.chmod(path.stat().st_mode | stat.S_IXUSR)
        self.wait(20)
        return self.repo.save(folder, note=note)["version"]

    def _next(self, area: str, prefix: str) -> str:
        key = f"{area}/{prefix}"
        self.counters[key] = self.counters.get(key, 0) + 1
        return f"{prefix}{self.counters[key]:04d}"

    def run(self, task: str, version: str, score=None, *, area="dev", pool="dev", seconds=140.0,
            requests=3, tokens=24000, invalid=None, abort=None, model=True, errors=0,
            finish=True, op=True) -> str:
        run = self._next(area, "r")
        folder = self.root / area / "runs" / run
        (folder / "score").mkdir(parents=True)
        base = {"area": area, "pool": pool, "run": run, "task": task, "version": version,
                "harness_hash": self.repo.get(version)["hash"], "run_seconds": 1800,
                "solver_settings": CONFIG["solver_settings"], "model_allowed": model}
        rid = None
        if op and area == "dev" and pool == "dev":
            self.ops += 1
            rid = f"op{self.ops:04d}"
            self.log("op_request", id=rid, op="run", args={"task": task})
        self.log("run_started", **base)
        if not finish:
            return run
        self.wait(seconds)
        usage = {"requests": requests, "input_tokens": int(tokens * 0.5), "output_tokens": int(tokens * 0.02),
                 "cache_read_tokens": int(tokens * 0.48), "cache_write_tokens": 0, "total_tokens": tokens,
                 "upstream_errors": errors, "successful_responses": requests}
        if abort:
            self.log("run_aborted", **base, error=abort, usage=usage)
        else:
            if score is not None:
                (folder / "score" / "score.json").write_text(json.dumps({"score": score}))
            verdict = {"verdict": "invalid", "reason": invalid} if invalid else {"verdict": "valid"}
            self.log("run_finished", **base, invalid=verdict, usage=usage,
                     run_result={"seconds": seconds, "exit_code": 0, "timed_out": False, "error": None},
                     score_result={"seconds": 4.2, "exit_code": 0, "timed_out": False, "error": None})
        if rid:
            self.log("op_done", id=rid, op="run", ok=not abort)
        return run

    def score(self, task: str, value: float, source: str) -> None:
        ident = self._next("dev", "s")
        folder = self.root / "dev" / "scores" / ident / "score"
        folder.mkdir(parents=True)
        base = {"area": "dev", "score": ident, "task": task, "source": source, "product_hash": "0" * 64}
        self.log("score_started", **base)
        self.wait(5)
        (folder / "score.json").write_text(json.dumps({"score": value}))
        self.log("score_finished", **base,
                 score_result={"seconds": 4.0, "exit_code": 0, "timed_out": False, "error": None})


def build(root: Path, stage: str) -> None:
    s = Story(root)
    s.log("split_locked", hash="9aca1099" + "0" * 56, split={"practice": PRACTICE, "exam": EXAM})
    s.log("scenario", path=str(root.parent / "scenario"), hash="e60c7fa9" + "0" * 56, config=CONFIG)
    files = {"start": START, "MANIFEST.md": MANIFEST}
    v0 = s.save(files, "initial harness")
    if stage == "empty":
        view_time(s)
        return
    s.log("material_added", material="0001-signoff-notes", hash="1" * 64, note="", source="materials")
    for task, value in zip(PRACTICE, (0.25, 0.0)):
        run = s.run(task, v0, value, pool="baseline", requests=2, tokens=23000, op=False)
        s.log("baseline_run", area="dev", run=run, task=task, version=v0, repeat=1, attempt=1, invalid="valid")
    s.log("dev_session_started", session="s0001", sandbox="container", remaining_seconds=3600)
    s.wait(240)

    prompt = "Read the whole task before answering.\nWrite the answer file exactly where the task says.\n"
    files = {**files, "prompts/system.md": prompt,
             "MANIFEST.md": MANIFEST + "\n## `prompts/system.md`\n\nGeneral working rules, from the sign-off notes.\n"}
    v1 = s.save(files, "from workspace harness")
    s.run(PRACTICE[0], v1, 0.0, invalid="no model requests recorded", requests=0, tokens=0)
    files = {**files, "start": START.replace("exec python3", "export HB_PROMPT=\"$HB_HARNESS/prompts/system.md\"\nexec python3")}
    v2 = s.save(files, "from workspace harness")
    s.run(PRACTICE[0], v2, 0.5)
    files = {**files, "prompts/system.md": prompt + "Before finishing, re-open the answer file and check every field.\n"}
    v3_files = dict(files)
    v3 = s.save(files, "from workspace harness")
    s.run(PRACTICE[0], v3, 0.5)
    s.run(PRACTICE[1], v3, 0.25)
    s.score(PRACTICE[1], 0.5, "/work/tries/timing-by-hand")

    # A large rewrite that did not work out.
    files = {**files, "tools/report.py": "#!/usr/bin/env python3\n" + "".join(
        f"def step_{i}(rows):\n    return [r for r in rows if r]\n\n" for i in range(12)),
        "start": files["start"].replace("exec python3", "export HB_TOOLS=\"$HB_HARNESS/tools\"\nexec python3"),
        "MANIFEST.md": files["MANIFEST.md"] + "\n## `tools/report.py`\n\nParses reports for the agent.\n"}
    v4 = s.save(files, "from workspace harness")
    s.run(PRACTICE[0], v4, abort="RuntimeError('harbor exited with code 1')", seconds=45, requests=1, tokens=6000)
    files = {**files, "tools/report.py": files["tools/report.py"].replace("if r]", "if r and r.strip()]")}
    v5 = s.save(files, "from workspace harness")
    s.run(PRACTICE[0], v5, 0.25)

    # Back to v3 and on from there: v6 is closest to v3, not to v5.
    files = {**v3_files, "prompts/checklist.md": "- units stated\n- every violation listed once\n- waivers cited by id\n",
             "MANIFEST.md": v3_files["MANIFEST.md"] + "\n## `prompts/checklist.md`\n\nWhat to verify before finishing; "
             "added after r0006 lost points on missing units.\n"}
    v6_files = dict(files)
    v6 = s.save(files, "from workspace harness")
    s.run(PRACTICE[0], v6, 0.75)
    s.run(PRACTICE[1], v6, 0.5)
    if stage == "live":
        s.run(PRACTICE[1], v6, finish=False)
        s.wait(95)
        (root / "busy.lock").write_text(json.dumps({"what": "development session", "pid": os.getpid()}))
        rows = [{"pool": "dev", "owner": "developer/s0001", "requests": 96, "input_tokens": 7400000,
                 "output_tokens": 150000, "total_tokens": 7550000},
                {"pool": "dev", "owner": "dev/runs/r0011", "requests": 2, "input_tokens": 9000,
                 "output_tokens": 300, "total_tokens": 9300}]
        (root / "model-requests.jsonl").write_text("".join(json.dumps(r) + "\n" for r in rows))
        view_time(s)
        return
    files = {**files, "prompts/system.md": files["prompts/system.md"] + "Keep the answer short.\n"}
    v7 = s.save(files, "from workspace harness")
    s.run(PRACTICE[1], v7, 0.5)
    # Another branch from v6.
    files = {**v6_files, "tools/units.py": "#!/usr/bin/env python3\nimport sys\nprint(sys.stdin.read().replace(' ps', 'ps'))\n",
             "MANIFEST.md": v6_files["MANIFEST.md"] + "\n## `tools/units.py`\n\nNormalises units in a report.\n"}
    v8 = s.save(files, "from workspace harness")
    s.run(PRACTICE[0], v8, 0.75)
    s.run(PRACTICE[1], v8, 0.75)
    s.score(PRACTICE[0], 1.0, "/work/tries/drc-fixed")
    files = {**files, "prompts/checklist.md": files["prompts/checklist.md"] + "- slack sign matches the report\n"}
    v9 = s.save(files, "from workspace harness")
    s.run(PRACTICE[0], v9, 1.0)
    s.run(PRACTICE[1], v9, 0.5)
    files = {**files, "prompts/system.md": files["prompts/system.md"] + "Use tools/units.py on every timing report.\n"}
    v10 = s.save(files, "from workspace harness")
    s.run(PRACTICE[0], v10, 1.0)
    s.log("delivery_designated", version=v10, hash=s.repo.get(v10)["hash"])
    files = {**files, "prompts/checklist.md": files["prompts/checklist.md"] + "- worst path named\n"}
    v11 = s.save(files, "from workspace harness")
    s.run(PRACTICE[1], v11, 0.75)
    s.run(PRACTICE[0], v11, 1.0)
    files = {**files, "MANIFEST.md": files["MANIFEST.md"] + "\n## Order of work\n\nRead, run tools, fill the checklist.\n",
             "prompts/system.md": files["prompts/system.md"] + "Work in this order: read, tools, checklist.\n"}
    v12 = s.save(files, "from workspace harness")
    s.run(PRACTICE[0], v12, 1.0)
    s.run(PRACTICE[1], v12, 0.0, invalid="no successful model response; 3 upstream errors",
          requests=3, tokens=0, errors=3)
    s.run(PRACTICE[1], v12, 1.0)
    s.log("delivery_designated", version=v12, hash=s.repo.get(v12)["hash"])
    s.wait(60)
    s.log("dev_session_finished", session="s0001", seconds=3467.411, exit_code=0,
          usage={"pool": "dev", "requests": 224, "input_tokens": 18224997, "output_tokens": 371261,
                 "cache_read_tokens": 1534080, "cache_write_tokens": 0, "total_tokens": 20130338})

    digest = s.repo.get(v12)["hash"]
    s.log("delivery_frozen", designation=1, version=v12, hash=digest, manifest_sha256="2" * 64)
    trial = s.run(PRACTICE[0], v12, 1.0, area="dev/trial", pool="delivery")
    s.log("delivery_checked", designation=1, version=v12, hash=digest, manifest_sha256="2" * 64,
          area="dev/trial", run=trial, task=PRACTICE[0], outcome="passed", problems=[])

    area = "exam/x0001"
    objects = [{"name": "delivered", "version": v12, "hash": digest},
               {"name": "delivered-without-model", "version": v12, "hash": digest, "model": False},
               {"name": "baseline", "version": v0, "hash": s.repo.get(v0)["hash"]}]
    settings = {k: CONFIG["exam"][k] for k in ("repeats", "aggregate", "failure_score", "invalid_reruns")}
    s.log("exam_started", exam="x0001", objects=objects, tasks=EXAM, settings=settings)
    plan = {("delivered", EXAM[0]): [(1.0,), (0.75,)], ("delivered", EXAM[1]): [(None, 0.5), (0.75,)],
            ("delivered-without-model", EXAM[0]): [(0.0,), (0.0,)],
            ("delivered-without-model", EXAM[1]): [(0.0,), (0.0,)],
            ("baseline", EXAM[0]): [(0.5,), (0.25,)], ("baseline", EXAM[1]): [(0.0,), (0.25,)]}
    totals = {}
    for (name, task), repeats in plan.items():
        obj = next(o for o in objects if o["name"] == name)
        for repeat, attempts in enumerate(repeats, 1):
            for attempt, value in enumerate(attempts, 1):
                model = obj.get("model", True)
                run = s.run(task, obj["version"], value if value is not None else 0.0, area=area, pool="exam",
                            model=model, requests=3 if model else 0, tokens=26000 if model else 0,
                            invalid=None if value is not None else "no successful model response; 2 upstream errors",
                            errors=0 if value is not None else 2)
                s.log("exam_run", exam="x0001", object=name, task=task, repeat=repeat, attempt=attempt,
                      area=area, run=run, version=obj["version"],
                      outcome="scored" if value is not None else "invalid", score=value)
            totals.setdefault(name, []).append(attempts[-1])
    results = {name: {"aggregate": sum(v) / len(v), "counted": len(v), "no_score": 0, "without_valid_run": []}
               for name, v in totals.items()}
    s.log("exam_finished", exam="x0001", results=results, changed_since_start=[])
    view_time(s)


def view_time(s: Story) -> None:
    """Let the page be 'generated' shortly after the last record instead of at today's date."""
    stamp = s.time + timedelta(seconds=30)

    class Clock(datetime):
        @classmethod
        def now(cls, tz=None):
            return stamp

    view.datetime = Clock


def main() -> None:
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("out")
    parser.add_argument("--stage", choices=("full", "live", "empty"), default="full")
    ns = parser.parse_args()
    with tempfile.TemporaryDirectory() as scratch:
        root = Path(scratch) / "signoff-demo" / "state"
        root.mkdir(parents=True)
        build(root, ns.stage)
        print(view.write(root, ns.out))


if __name__ == "__main__":
    main()
