"""One development session: prepare the sandbox, serve its requests, record it.

The developer agent gets a fixed brief (no domain content), a writable copy of the
harness in its workspace, and the ``hb`` command. Its model calls go through the
gateway on a key bound to the developer model, in the ``dev`` budget pool shared
with the runs it requests. A session ends when the agent's command exits or the
remaining development time (``limits.dev_seconds`` minus earlier sessions) runs out.

Once an exam has been started in the state directory no further session is
accepted, so nothing of an exam can reach the development it examines (rule 6).
"""
from __future__ import annotations

from hashlib import sha256
import json
import os
import shutil
import tempfile
import time
from pathlib import Path

from .gateway import secret_envs
from .harness_repo import make_read_only, remove_tree, tree_hash
from .materials import Materials
from . import method, runtime
from .ops import OpsServer
from .runs import Runner, result_dict
from .sandbox import ContainerSandbox, Layout, LocalSandbox, install_bin
from .state import State, exclusive

POOL = "dev"


class SessionRefused(Exception):
    pass


def add_materials(
    state: State, folders, *, note: str = "given when development was started"
) -> list[dict]:
    """Register material folders not already in state; refuse non-directories."""
    materials = Materials(state.root / "materials", state.ledger)
    known = {m["hash"] for m in materials.entries()}
    added = []
    for folder in folders:
        if not Path(folder).is_dir():
            raise SessionRefused(f"{folder}: not a directory")
        if tree_hash(folder) not in known:
            entry = materials.add(folder, note=note)
            known.add(entry["hash"])
            added.append(entry)
    return added


def copy_practice_tasks(scenario, dst: Path) -> None:
    """Make ``dst`` the read-only view of the practice tasks: one folder per task."""
    remove_tree(dst)
    dst.mkdir(parents=True)
    for tid in scenario.practice:
        files = scenario.tasks[tid].files
        if files is not None:
            shutil.copytree(files, dst / tid, symlinks=True)
        else:
            (dst / tid).mkdir()
    make_read_only(dst)


def make_sandbox(scenario, kind: str):
    dev = scenario.developer
    product = dev.get("product_runtime")
    if product is not None:
        if "adapter" not in dev:
            raise SessionRefused("this scenario directory was built by an earlier hb-host; "
                                 "run hb-host setup again")
        product = Path(product)
        desc_path = scenario.root / dev["adapter"] / "product.json"
        try:
            desc = json.loads(desc_path.read_bytes())
            prog = runtime.program(desc)
        except (OSError, ValueError, KeyError, TypeError) as e:
            raise SessionRefused(f"invalid developer adapter {desc_path}: {e}") from None
        problem = runtime.runtime_problem(product, prog)
        if problem:
            name = dev.get("product", "developer")
            raise SessionRefused(f"developer product runtime: {problem}; correct "
                                 f"[products.{name}] path in the site file and run setup again")
    if kind == "local":
        return LocalSandbox(python=dev.get("python"), product_runtime=product)
    if kind == "container":
        if not dev.get("image"):
            raise SessionRefused("developer.image is needed for a container sandbox")
        return ContainerSandbox(dev["image"], python=dev.get("python"),
                                memory=dev.get("memory"), cpus=dev.get("cpus"),
                                pids_limit=dev.get("pids_limit"), product_runtime=product)
    raise ValueError(f"unknown sandbox kind {kind!r}")


def _caps(caps: dict) -> str:
    return ", ".join(f"{v} {k}" for k, v in caps.items()) or "no cap"


def _pairs(settings: dict) -> str:
    return ", ".join(f"{k}={v}" for k, v in settings.items()) or "none"


class DevSession:
    def __init__(self, state: State, gateway, sandbox, *, command: list[str] | None = None):
        self.state, self.gateway, self.sandbox = state, gateway, sandbox
        self.scenario = state.scenario
        self.materials = Materials(state.root / "materials", state.ledger)
        adapter = self.scenario.developer.get("adapter")
        self.adapter = self.scenario.root / adapter if adapter else None
        self.command = list(command or self.scenario.developer["command"])

    def layout(self) -> Layout:
        r = self.state.root
        return Layout(bin=r / "sandbox" / "bin", brief=r / "sandbox" / "BRIEF.md",
                      requests=r / "ops" / "requests", responses=r / "ops" / "responses",
                      materials=r / "materials", tasks=r / "sandbox" / "tasks",
                      records=r / "dev", versions=self.state.repo.versions_dir,
                      workspace=r / "workspace")

    def prepare(self) -> Layout:
        lay = self.layout()
        install_bin(lay.bin, developer=self.adapter)
        copy_practice_tasks(self.scenario, lay.tasks)
        for d in (lay.requests, lay.responses, lay.records, lay.workspace):
            d.mkdir(parents=True, exist_ok=True)
        harness = lay.workspace / "harness"
        if not harness.exists():
            shutil.copytree(self.state.repo.path("v0"), harness, symlinks=True)
            for dirpath, _, filenames in os.walk(harness):
                os.chmod(dirpath, 0o755)
                for f in filenames:
                    p = os.path.join(dirpath, f)
                    if not os.path.islink(p):
                        os.chmod(p, os.stat(p).st_mode | 0o200)
        lim = self.scenario.limits
        view = self.sandbox.view(lay)
        frozen = self.state.root / 'frozen/method.json'
        selected = (json.loads(frozen.read_bytes()) if self.state.ledger.last('evaluation_frozen')
                    else method.load(self.scenario.developer.get('method', 'default')))
        if self.scenario.developer.get('method_id', selected['method_id']) != selected['method_id']:
            raise SessionRefused('developer method changed since setup')
        self.tools = selected['tools']
        lay.brief.write_text(selected['templates']['brief.md'].format(
            practice=", ".join(self.scenario.practice),
            run_seconds=lim["run_seconds"] or "unlimited", run_budget=_caps(lim["run_budget"]),
            dev_budget=_caps(lim["dev_budget"]), dev_seconds=lim["dev_seconds"] or "unlimited",
            solver_settings=_pairs(self.scenario.solver_settings), **view))
        return lay

    def time_used(self) -> float:
        return sum(e["data"]["seconds"] for e in self.state.ledger.entries("dev_session_finished"))

    def exhausted(self) -> str | None:
        """Why no further development session may start, or None if time and budget remain."""
        lim = self.scenario.limits
        remaining = None if lim["dev_seconds"] is None else lim["dev_seconds"] - self.time_used()
        if remaining is not None and remaining <= 0:
            return "development time is used up"
        self.gateway.set_pool_caps(POOL, lim["dev_budget"])
        over = self.gateway.pool_exceeded(POOL)
        if over:
            return "development budget is used up: " + "; ".join(over)
        return None

    def run(self) -> dict:
        """One session from start to end; SessionRefused or state.Busy if it may not start."""
        with exclusive(self.state.root, "development session"):
            if self.state.revalidate:
                self.state.revalidate()
            if self.state.ledger.last("exam_started") is not None:
                raise SessionRefused("an exam has been started in this state directory; "
                                     "its development cannot continue")
            return self._run()

    def _run(self) -> dict:
        reason = self.exhausted()
        if reason is not None:
            raise SessionRefused(reason)
        lim, ledger = self.scenario.limits, self.state.ledger
        used = self.time_used()
        remaining = None if lim["dev_seconds"] is None else lim["dev_seconds"] - used
        lay = self.prepare()
        sessions = self.state.root / "sessions"
        sessions.mkdir(exist_ok=True)
        sid = f"s{len(ledger.entries('dev_session_started')) + 1:04d}"
        logs = sessions / sid
        logs.mkdir()
        sock_dir = None
        if self.sandbox.needs_socket:
            sock_dir = Path(tempfile.mkdtemp(prefix="hb-sock-"))
            self.gateway.start_unix(sock_dir / "model.sock")
            lay.socket_dir = sock_dir
        model = self.scenario.models["developer"]
        key = self.gateway.issue(f"developer/{sid}", POOL, model, upstream="developer")
        runner = Runner(self.state, "dev", self.scenario.practice, gateway=self.gateway,
                        pool=POOL)
        t0 = time.monotonic()

        def time_status():
            this = time.monotonic() - t0
            return {"dev_time": {"limit_seconds": lim["dev_seconds"],
                                 "used_seconds": round(used + this, 1),
                                 "remaining_seconds": None if remaining is None
                                 else round(remaining - this, 1)}}

        ops = OpsServer(runner=runner, materials=self.materials,
                        requests=lay.requests, responses=lay.responses,
                        workspace=lay.workspace, view=self.sandbox.view(lay),
                        parallel_runs=lim["parallel_runs"], status_extra=time_status, tools=self.tools)
        ledger.append("dev_session_started", session=sid, sandbox=self.sandbox.kind,
                      brief_sha256=sha256(lay.brief.read_bytes()).hexdigest(),
                      command=self.command, model=model, remaining_seconds=remaining)
        ops.start()
        error = None
        try:
            out = self.sandbox.run(lay, self.command, {"HB_MODEL_KEY": key, "HB_MODEL": model},
                                   self.gateway.url, logs, remaining,
                                   hidden_env=secret_envs(self.scenario.models))
        except BaseException as e:
            error = e
            raise
        finally:
            ops.stop()  # waits for requests still under way
            usage = self.gateway.close(key)
            if sock_dir is not None:
                self.gateway.stop_unix()
                remove_tree(sock_dir)
            if error is not None:
                ledger.append("dev_session_finished", session=sid, error=repr(error),
                              seconds=round(time.monotonic() - t0, 3), usage=usage)
        r = out["result"]
        record = {"session": sid, **out["detail"], "agent_result": result_dict(r),
                  "seconds": r.seconds, "usage": usage}
        (logs / "record.json").write_text(json.dumps(record, indent=1))
        ledger.append("dev_session_finished", **record)
        return record
