"""Offline Harbor DSH solver templates (network_mode=none + loopback Unix socket bridge)."""

DSH_RUN_PY = '''#!/usr/bin/env python3
"""One official ALW Harbor task, run by DSH inside an offline container via Unix socket bridge."""
from contextlib import contextmanager
import json
import math
import os
from pathlib import Path
import re
import shutil
import signal
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
import time

import common as c
from container.forward import pump

CHECKS = ("network_none", "not_privileged", "required_mounts_readonly", "only_expected_mounts")


def dump(path: Path, value):
    path.write_text(json.dumps(value, indent=2) + "\\n")


def gateway_port(url: str) -> int:
    m = re.fullmatch(r"http://(?:127\\.0\\.0\\.1|localhost|host\\.docker\\.internal):(\\d{1,5})/?", url)
    if not m or not 1 <= int(m[1]) <= 65535:
        raise ValueError(f"expected local HB gateway URL, got {url!r}")
    return int(m[1])


@contextmanager
def bridge_for(port: int | None, key: str):
    no_model_body = b'{"type":"error","error":{"type":"permission_error","message":"HB_NO_MODEL=1"}}'
    no_model_resp = (
        b"HTTP/1.1 403 Forbidden\\r\\n"
        b"Content-Type: application/json\\r\\n"
        + f"Content-Length: {len(no_model_body)}\\r\\n".encode("ascii")
        + b"Connection: close\\r\\n\\r\\n"
        + no_model_body
    )

    class Handler(socketserver.BaseRequestHandler):
        def handle(self):
            if port is None:
                self.request.settimeout(2.0)
                buf = b""
                try:
                    while b"\\r\\n\\r\\n" not in buf and len(buf) < 65536:
                        chunk = self.request.recv(16384)
                        if not chunk:
                            break
                        buf += chunk
                except OSError:
                    pass
                try:
                    self.request.sendall(no_model_resp)
                except OSError:
                    pass
                return
            with socket.create_connection(("127.0.0.1", port), timeout=10) as upstream:
                upstream.settimeout(None)
                reader = threading.Thread(target=pump, args=(upstream, self.request), daemon=True)
                reader.start()
                pump(self.request, upstream)
                reader.join()

    class Relay(socketserver.ThreadingUnixStreamServer):
        daemon_threads = True

    with tempfile.TemporaryDirectory(dir="/tmp", prefix="hb-alw-dsh-") as directory:
        path = Path(directory)
        cred = path / "credential"
        cred.touch(mode=0o600)
        cred.write_text(key)
        with Relay(str(path / "gateway.sock"), Handler) as server:
            threading.Thread(target=server.serve_forever, daemon=True).start()
            try:
                yield path
            finally:
                server.shutdown()


def read_record(path: Path):
    try:
        if path == path.resolve() and path.is_file() and path.stat().st_size <= 65536:
            return json.loads(path.read_bytes())
    except (OSError, RuntimeError, ValueError):
        pass
    return None


def copy_submission(src: Path, dst: Path) -> bool:
    if src != src.resolve() or not src.is_dir():
        return False
    shutil.copytree(src, dst, ignore=lambda d, ns: [n for n in ns if (p := Path(d) / n).is_symlink()
                                                    or not (p.is_dir() or p.is_file())])
    return True


def collect(out: Path, name: str) -> dict:
    agent, source = None, None
    root = out / "harbor" / name
    for trial in sorted(root.iterdir()) if root.is_dir() else ():
        if not trial.is_dir() or trial.is_symlink():
            continue
        logs = trial / "agent/hb"
        rec = read_record(logs / "run.json")
        if isinstance(rec, dict):
            agent = rec
        artifacts = trial / "artifacts"
        manifest = read_record(artifacts / "manifest.json")
        official = (isinstance(manifest, list) and any(isinstance(e, dict) and
                    e.get("source") == "/alb-workspace/submission" and e.get("status") == "ok"
                    for e in manifest))
        folders = (artifacts / "submission", logs / "workspace/submission")
        for folder in (folders if official else reversed(folders)):
            if copy_submission(folder, out / "submission"):
                source = str(folder.relative_to(out))
                break
        if agent or source:
            break
    checks = read_record(out / "hb/isolation.json") or {}
    return {"isolation_passed": all(checks.get(k) is True for k in CHECKS),
            "agent": agent, "agent_started": bool(agent and agent.get("started")),
            "dsh_completed": bool(agent and agent.get("dsh_completed")),
            "timed_out": agent.get("timed_out") if agent else None,
            "elapsed_seconds": agent.get("seconds") if agent else None,
            "submission_source": source,
            "submission_present": (out / "submission/layout.gds").is_file()}


def configure(s, task, harness, out, bridge, meta, name):
    fixed = out / "hb"
    fixed.mkdir()
    dump(fixed / "fixed.json", {k: meta[k] for k in ("agent_seconds", "model", "settings")})
    overlay = fixed / "compose.yaml"
    main = {"network_mode": "none", "labels": {"hb.run": name}, "volumes": [
        f"{c.HERE / 'container'}:/opt/harness/bin:ro", f"{harness}:/opt/hb-harness:ro",
        f"{fixed / 'fixed.json'}:/opt/hb/fixed.json:ro", f"{bridge}:/opt/hb-bridge:ro"],
        "build": {"args": {"ALW_BASE_IMAGE": s["agent_image"]}}}
    dump(overlay, {"services": {"main": main}})
    job = {"job_name": name, "jobs_dir": str(out / "harbor"), "n_attempts": 1,
           "n_concurrent_trials": 1, "retry": {"max_retries": 0}, "verifier": {"disable": True},
           "environment": {"type": "docker", "delete": True, "extra_docker_compose": [str(overlay)]},
           "agents": [{"import_path": "dsh_agent:DSHAgent", "model_name": meta["model"],
                       "override_timeout_sec": meta["agent_seconds"] + float(s["stop_grace_seconds"])}],
           "tasks": [{"path": str(c.task_dir(s, task))}]}
    cfg = fixed / "harbor_job.json"
    dump(cfg, job)
    return cfg


def main():
    s, task = c.site(), c.need("HB_TASK")
    out = Path(c.need("HB_OUT")).resolve()
    harness = Path(c.need("HB_HARNESS")).resolve()
    no_model_offline = os.environ.get("HB_NO_MODEL") == "1" and not os.environ.get("HB_MODEL_URL")
    if no_model_offline:
        model = os.environ.get("HB_MODEL") or "no-model"
        port = None
        model_key = os.environ.get("HB_MODEL_KEY") or "no-model"
    else:
        model = c.need("HB_MODEL")
        port = gateway_port(c.need("HB_MODEL_URL"))
        model_key = c.need("HB_MODEL_KEY")
    settings = {k.removeprefix("HB_SETTING_"): v for k, v in os.environ.items() if k.startswith("HB_SETTING_")}
    if settings != {"reasoning_effort": "max"}:
        c.die("DSH solver requires exactly HB_SETTING_reasoning_effort=max")
    task_seconds = float(c.task_toml(s, task)["agent"]["timeout_sec"])
    limit = float(os.environ["HB_SECONDS"]) if "HB_SECONDS" in os.environ else None
    if limit is not None and not math.isfinite(limit):
        c.die("HB_SECONDS must be finite")
    seconds = task_seconds if limit is None else min(task_seconds, limit - s["reserve_seconds"])
    meta = {"task": task, "model": model, "settings": settings, "agent_image": s["agent_image"],
            "run_limit_seconds": limit, "task_agent_seconds": task_seconds, "agent_seconds": seconds,
            "reserve_seconds": s["reserve_seconds"], "stop_grace_seconds": s["stop_grace_seconds"],
            "status": "running", "isolation_passed": False, "agent_started": False, "dsh_completed": False,
            "submission_present": False, "transport": "harbor:dsh_agent:DSHAgent", "network_mode": "none"}
    if seconds < 60:
        dump(out / "meta.json", dict(meta, status="refused", refused="time limit too short"))
        c.die(f"at least {s['reserve_seconds']} + 60 seconds required")
    dump(out / "meta.json", meta)
    name = f"hb-dsh-{os.getpid()}-{int(time.time())}"
    started = time.monotonic()
    stopped = None
    proc = None

    def on_signal(signum, _frame):
        nonlocal stopped
        stopped = signum
        if proc and proc.poll() is None:
            proc.terminate()

    signal.signal(signal.SIGTERM, on_signal)
    signal.signal(signal.SIGINT, on_signal)
    rc = None
    try:
        with bridge_for(port, model_key) as bridge:
            cfg = configure(s, task, harness, out, bridge, meta, name)
            env = c.host_env({"HARBOR_TELEMETRY": "0", "PYTHONPATH": str(c.HERE), "PYTHONDONTWRITEBYTECODE": "1"})
            proc = subprocess.Popen([s["harbor"], "run", "--config", str(cfg)], env=env, stdin=subprocess.DEVNULL)
            while stopped is None and rc is None:
                try:
                    rc = proc.wait(timeout=1)
                except subprocess.TimeoutExpired:
                    pass
    finally:
        if stopped is not None:
            subprocess.Popen([sys.executable, "-B", str(c.HERE / "common.py"), "cleanup",
                              f"hb.run={name}", str(out)], env=c.host_env(), start_new_session=True,
                             stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        else:
            c.remove_containers(f"hb.run={name}")
            c.chown_back(s, out)
        meta.update(status="stopped" if stopped is not None else "finished",
                    harbor_exit_code=rc, stopped_by_signal=stopped,
                    harbor_seconds=round(time.monotonic() - started, 3))
        meta.update(collect(out, name))
        meta["seal_sanitized"] = c.sanitize_for_seal(out)
        dump(out / "meta.json", meta)
    return 0 if rc == 0 and meta["agent_started"] and stopped is None else 1


if __name__ == "__main__":
    sys.exit(main())
'''

DSH_AGENT_PY = '''"""Custom Harbor agent launching DSH inside an offline ALW task container."""
from pathlib import Path
from tempfile import TemporaryDirectory

from harbor.agents.base import BaseAgent


class DSHAgent(BaseAgent):
    @staticmethod
    def name() -> str:
        return "deepseek-harness"

    def version(self):
        return None

    async def setup(self, environment):
        from isolation import audit
        audit(self.logs_dir)
        result = await environment.exec("test -x /opt/hb-harness/start && "
                                        "test -r /opt/harness/bin/entry.py && "
                                        "test -r /opt/harness/bin/launch.py && "
                                        "test -x /opt/hb-dsh/bin/dsh-from-snapshot")
        if result.return_code:
            raise RuntimeError("DSH harness, launcher or product missing in task environment")

    async def run(self, instruction, environment, context):
        with TemporaryDirectory() as directory:
            prompt = Path(directory) / "instruction"
            prompt.write_bytes(instruction.encode("utf-8"))
            await environment.upload_file(prompt, "/tmp/hb-task-instruction")
        result = await environment.exec("exec python3 -B /opt/harness/bin/entry.py "
                                        "< /tmp/hb-task-instruction", cwd="/alb-workspace")
        if result.return_code:
            raise RuntimeError(f"DSH transport failed (entry exit {result.return_code}): "
                               f"{(result.stdout or '')[-1000:]}")
        context.metadata = {"transport": self.name(), "record": "hb/run.json",
                            "product_stream": "hb/dsh.ndjson"}
'''

DSH_ENTRY_PY = '''#!/usr/bin/env python3
"""Supervise DSH solver inside Harbor's offline ALW task container."""
import ctypes
import json
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path

from forward import Server, Handler


def write_record(logs: Path, record: dict):
    tmp = logs / "run.tmp"
    tmp.write_text(json.dumps(record, indent=2) + "\\n")
    tmp.replace(logs / "run.json")


def final_kind(stream: Path):
    try:
        with stream.open("rb") as f:
            size = f.seek(0, os.SEEK_END)
            f.seek(max(0, size - 1024 * 1024))
            lines = f.read().rstrip().rsplit(b"\\n", 1)
        event = json.loads(lines[-1])
        reason = event["reason"]["kind"]
        if event["type"] == "final" and isinstance(reason, str):
            return reason
    except (OSError, ValueError, TypeError, KeyError, IndexError):
        pass
    return None


def descendants():
    parents = {}
    for p in Path("/proc").glob("[0-9]*/stat"):
        try:
            pid = int(p.parent.name)
            ppid = int(p.read_text().rsplit(")", 1)[1].split()[1])
            parents.setdefault(ppid, []).append(pid)
        except (OSError, ValueError, IndexError, UnicodeError):
            continue
    pending = [os.getpid()]
    while pending:
        children = parents.get(pending.pop(), [])
        pending.extend(children)
        yield from children


def copy_regular_tree(src: Path, dst: Path):
    import stat
    mode = src.lstat().st_mode
    if stat.S_ISDIR(mode):
        dst.mkdir(exist_ok=True)
        for child in src.iterdir():
            copy_regular_tree(child, dst / child.name)
    elif stat.S_ISREG(mode):
        shutil.copyfile(src, dst)


def stop(sig):
    for pid in descendants():
        try:
            os.kill(pid, sig)
        except ProcessLookupError:
            pass


def run(fixed, harness: Path, logs: Path, work: Path, bridge: Path, stdin):
    if ctypes.CDLL(None, use_errno=True).prctl(36, 1, 0, 0, 0) != 0:
        raise OSError(ctypes.get_errno(), "cannot supervise DSH descendants")
    logs.mkdir(parents=True, exist_ok=True)
    seconds = float(fixed["agent_seconds"])
    record = {"started": False, "agent_seconds": seconds, "seconds": 0,
              "dsh_completed": False, "timed_out": False, "returncode": None}
    write_record(logs, record)
    with Server(("127.0.0.1", 0), Handler) as proxy, tempfile.TemporaryDirectory() as tmp:
        proxy.target = str(bridge / "gateway.sock")
        threading.Thread(target=proxy.serve_forever, daemon=True).start()
        env = dict(os.environ, HB_HARNESS=str(harness), HB_AGENT_SECONDS=str(seconds),
                   HB_MODEL_URL=f"http://127.0.0.1:{proxy.server_address[1]}",
                   HB_MODEL=fixed["model"], HB_MODEL_KEY=(bridge / "credential").read_text(),
                   HB_SETTING_REASONING_EFFORT="max", HB_SETTING_reasoning_effort="max",
                   NO_PROXY="127.0.0.1,localhost", no_proxy="127.0.0.1,localhost", TMPDIR=tmp)
        try:
            with (logs / "dsh.ndjson").open("wb") as stdout, (logs / "dsh.stderr").open("wb") as stderr:
                started = time.monotonic()
                proc = subprocess.Popen([str(harness / "start")], cwd=work, env=env, stdin=stdin,
                                        stdout=stdout, stderr=stderr, start_new_session=True)
                record.update(started=True, started_unix=time.time())
                write_record(logs, record)
                try:
                    proc.wait(timeout=seconds)
                except subprocess.TimeoutExpired:
                    record["timed_out"] = True
                    stop(signal.SIGTERM)
                    try:
                        proc.wait(timeout=5)
                    except subprocess.TimeoutExpired:
                        pass
                finally:
                    stop(signal.SIGKILL)
                    record.update(returncode=proc.wait(), seconds=round(time.monotonic() - started, 3))
        finally:
            proxy.shutdown()
        kind = final_kind(logs / "dsh.ndjson")
        record.update(final_reason_kind=kind,
                      dsh_completed=(record["returncode"] == 0 and not record["timed_out"] and kind == "completed"))
        write_record(logs, record)
        for path in Path(tmp).glob("alw-dsh-*/sessions/**/*.jsonl"):
            if path.resolve() == path and path.is_file():
                dest = logs / "sessions" / path.relative_to(tmp)
                dest.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(path, dest)
    try:
        copy_regular_tree(work, logs / "workspace")
    except (shutil.Error, OSError) as e:
        record["workspace_copy_error"] = str(e)[:1000]
    write_record(logs, record)
    return 0


if __name__ == "__main__":
    sys.exit(run(json.loads(Path("/opt/hb/fixed.json").read_text()), Path("/opt/hb-harness"),
                 Path("/logs/agent/hb"), Path("/alb-workspace"), Path("/opt/hb-bridge"), sys.stdin.buffer))
'''

DSH_LAUNCH_PY = '''#!/usr/bin/env python3
"""Exec pinned DSH from snapshot with reasoningEffort=max and auxiliary traffic disabled."""
import json
import os
import re
import sys
import tempfile
from pathlib import Path
from urllib.parse import urlsplit

PRODUCT = "/opt/hb-dsh/bin/dsh-from-snapshot"


def required(name: str) -> str:
    value = os.environ.get(name, "")
    if not value.strip() or value != value.strip() or any(ord(c) < 32 for c in value):
        raise ValueError(f"missing or malformed {name}")
    return value


def plugin_args(harness: str):
    if not harness:
        return []
    root = Path(harness).resolve(strict=True) / "plugins"
    patch = root / "cordis.patch.json"
    if root.is_symlink() or patch.is_symlink():
        raise ValueError("plugin directory/patch must not be symlinks")
    if not patch.exists():
        return []
    if not patch.is_file():
        raise ValueError("expected a regular plugins/cordis.patch.json")
    patches = json.loads(patch.read_text(encoding="utf-8"))
    if not isinstance(patches, list):
        raise ValueError("expected a JSON Cordis patch list")
    ids = set()
    for item in patches:
        if not isinstance(item, dict) or set(item) != {"insert"} or not isinstance(item["insert"], list):
            raise ValueError("local patches may only insert plugin rows")
        for row in item["insert"]:
            if not isinstance(row, dict) or set(row) - {"name", "id", "config"}:
                raise ValueError("invalid local plugin row")
            ident, name = row.get("id"), row.get("name")
            if not isinstance(ident, str) or not re.fullmatch(r"hb-local-[a-z0-9-]+", ident) or ident in ids:
                raise ValueError("expected unique hb-local-* row id")
            ids.add(ident)
            if not isinstance(name, str) or not re.fullmatch(r"\\./(?:[\\w-]+/)*[\\w-]+\\.mjs", name):
                raise ValueError("plugin entry must be a relative ./name.mjs under plugins/")
            entry = root / name
            if entry.resolve(strict=True) != entry or not entry.is_file():
                raise ValueError("plugin entry must be a regular, non-symlink file")
            if not isinstance(row.get("config", {}), dict):
                raise ValueError("expected a plugin config object")
    return ["--patch", str(patch)]


def launch():
    model = required("HB_MODEL")
    key = required("HB_MODEL_KEY")
    base = required("HB_MODEL_URL")
    url = urlsplit(base)
    if (url.scheme not in ("http", "https") or not url.hostname or url.username is not None
            or url.password is not None or url.path not in ("", "/") or url.query or url.fragment):
        raise ValueError("HB_MODEL_URL must be an HTTP(S) gateway origin")
    effort = os.environ.get("HB_SETTING_reasoning_effort") or os.environ.get("HB_SETTING_REASONING_EFFORT")
    if effort != "max":
        raise ValueError("reasoning_effort must be max")
    home = Path(tempfile.mkdtemp(prefix="alw-dsh-"))
    overlay = home / "route.yml"
    overlay.write_text(json.dumps([
        {"id": "session-title-llm", "disabled": True},
        {"id": "session-log-deepseek", "disabled": True},
        {"id": "plugin-package-inventory-deepseek", "disabled": True},
        {"id": "agent-default-model", "config": {
            "provider": "deepseek-official", "model": model, "reasoningEffort": "max"}},
        {"id": "llm-deepseek", "config": {
            "baseURL": base, "apiKeyEnv": "HB_MODEL_KEY", "reasoningEffort": "max"}},
    ]), encoding="utf-8")
    env = {k: v for k, v in os.environ.items() if not k.startswith(("DSH_", "DEEPSEEK_"))}
    env.update(DSH_HOME=str(home), DSH_TELEMETRY_DISABLED="1", HB_MODEL_KEY=key, DEEPSEEK_BASE_URL=base)
    argv = [PRODUCT, "headless", *plugin_args(env.get("HB_HARNESS", "")), "--patch", str(overlay), "--json",
            "--permission-mode", "danger-full-access", "--approval-policy", "never", "-"]
    os.execve(PRODUCT, argv, env)


if __name__ == "__main__":
    launch()
'''
