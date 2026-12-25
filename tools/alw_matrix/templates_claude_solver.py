"""Offline Harbor Claude Code solver templates (network_mode=none + loopback Unix socket bridge + stock defaults)."""

CLAUDE_RUN_PY = '''#!/usr/bin/env python3
"""One official ALW Harbor task, run by Claude Code inside an offline container via Unix socket bridge."""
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

    with tempfile.TemporaryDirectory(dir="/tmp", prefix="hb-alw-cc-") as directory:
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
            "timed_out": agent.get("timed_out") if agent else None,
            "elapsed_seconds": agent.get("seconds") if agent else None,
            "submission_source": source,
            "submission_present": (out / "submission/layout.gds").is_file()}


def configure(s, task, harness, out, bridge, meta, name):
    fixed = out / "hb"
    fixed.mkdir()
    dump(fixed / "fixed.json", {"agent_seconds": meta["agent_seconds"], "model": meta["model"],
                                "settings": meta["settings"], "real_claude": "/opt/claude-code/bin/claude"})
    overlay = fixed / "compose.yaml"
    main = {"network_mode": "none", "labels": {"hb.run": name}, "volumes": [
        f"{c.HERE / 'container'}:/opt/harness/bin:ro", f"{harness}:/opt/hb-harness:ro",
        f"{fixed / 'fixed.json'}:/opt/hb/fixed.json:ro", f"{bridge}:/opt/hb-bridge:ro"],
        "build": {"args": {"ALW_BASE_IMAGE": s["agent_image"]}}}
    dump(overlay, {"services": {"main": main}})
    job = {"job_name": name, "jobs_dir": str(out / "harbor"), "n_attempts": 1,
           "n_concurrent_trials": 1, "retry": {"max_retries": 0}, "verifier": {"disable": True},
           "environment": {"type": "docker", "delete": True, "extra_docker_compose": [str(overlay)]},
           "agents": [{"import_path": "claude_agent:ClaudeAgent", "model_name": meta["model"],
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
    if settings.get("reasoning_effort") != "max":
        c.die(f"Claude solver requires reasoning_effort=max; got {settings}")
    if "max_output_tokens" in settings and not settings["max_output_tokens"].isdigit():
        c.die(f"Claude solver max_output_tokens must be integer digits; got {settings}")
    task_seconds = float(c.task_toml(s, task)["agent"]["timeout_sec"])
    limit = float(os.environ["HB_SECONDS"]) if "HB_SECONDS" in os.environ else None
    if limit is not None and not math.isfinite(limit):
        c.die("HB_SECONDS must be finite")
    seconds = task_seconds if limit is None else min(task_seconds, limit - s["reserve_seconds"])
    meta = {"task": task, "model": model, "settings": settings, "agent_image": s["agent_image"],
            "run_limit_seconds": limit, "task_agent_seconds": task_seconds, "agent_seconds": seconds,
            "reserve_seconds": s["reserve_seconds"], "stop_grace_seconds": s["stop_grace_seconds"],
            "status": "running", "isolation_passed": False, "agent_started": False,
            "submission_present": False, "transport": "harbor:claude_agent:ClaudeAgent", "network_mode": "none"}
    if seconds < 60:
        dump(out / "meta.json", dict(meta, status="refused", refused="time limit too short"))
        c.die(f"at least {s['reserve_seconds']} + 60 seconds required")
    dump(out / "meta.json", meta)
    name = f"hb-claude-{os.getpid()}-{int(time.time())}"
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

CLAUDE_AGENT_PY = '''"""Custom Harbor agent launching Claude Code inside an offline ALW task container."""
from pathlib import Path
from tempfile import TemporaryDirectory

from harbor.agents.base import BaseAgent


class ClaudeAgent(BaseAgent):
    @staticmethod
    def name() -> str:
        return "claude-code-offline"

    def version(self):
        return None

    async def setup(self, environment):
        from isolation import audit
        audit(self.logs_dir)
        result = await environment.exec("test -x /opt/hb-harness/start && "
                                        "test -r /opt/harness/bin/entry.py && "
                                        "test -x /opt/harness/bin/claude && "
                                        "test -x /opt/claude-code/bin/claude")
        if result.return_code:
            raise RuntimeError("Claude harness, guard or product missing in task environment")

    async def run(self, instruction, environment, context):
        with TemporaryDirectory() as directory:
            prompt = Path(directory) / "instruction"
            prompt.write_bytes(instruction.encode("utf-8"))
            await environment.upload_file(prompt, "/tmp/hb-task-instruction")
        result = await environment.exec("exec python3 -B /opt/harness/bin/entry.py "
                                        "< /tmp/hb-task-instruction", cwd="/alb-workspace")
        if result.return_code:
            raise RuntimeError(f"Claude transport failed (entry exit {result.return_code}): "
                               f"{(result.stdout or '')[-1000:]}")
        context.metadata = {"transport": self.name(), "record": "hb/run.json",
                            "product_stream": "hb/claude.jsonl"}
'''

CLAUDE_ENTRY_PY = '''#!/usr/bin/env python3
"""Supervise Claude Code solver inside Harbor's offline ALW task container."""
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

MODEL_SLOTS = ("ANTHROPIC_MODEL", "ANTHROPIC_SMALL_FAST_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL",
               "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL",
               "CLAUDE_CODE_SUBAGENT_MODEL", "CLAUDE_CODE_AUTO_MODE_MODEL",
               "CLAUDE_CODE_BG_CLASSIFIER_MODEL")


def write_record(logs: Path, record: dict):
    tmp = logs / "run.tmp"
    tmp.write_text(json.dumps(record, indent=2) + "\\n")
    tmp.replace(logs / "run.json")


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
        raise OSError(ctypes.get_errno(), "cannot supervise Claude descendants")
    logs.mkdir(parents=True, exist_ok=True)
    seconds = float(fixed["agent_seconds"])
    model = fixed["model"]
    settings = fixed.get("settings") or {}
    record = {"started": False, "agent_seconds": seconds, "seconds": 0,
              "settings": settings, "timed_out": False, "returncode": None}
    write_record(logs, record)
    with Server(("127.0.0.1", 0), Handler) as proxy, tempfile.TemporaryDirectory() as tmp:
        proxy.target = str(bridge / "gateway.sock")
        threading.Thread(target=proxy.serve_forever, daemon=True).start()
        local_url = f"http://127.0.0.1:{proxy.server_address[1]}"
        key = (bridge / "credential").read_text()
        claude_cfg = logs / "claude-config"
        claude_cfg.mkdir(parents=True, exist_ok=True)
        env = {k: v for k, v in os.environ.items()
               if not k.startswith(("HB_", "ANTHROPIC_", "CLAUDE_CODE_"))}
        for slot in MODEL_SLOTS:
            env[slot] = model
        env.update(
            PATH=f"/opt/harness/bin:{env.get('PATH', '/usr/bin:/bin')}",
            HB_HARNESS=str(harness),
            HB_CLAUDE="/opt/harness/bin/claude",
            HB_AGENT_SECONDS=str(seconds),
            HB_LOG_DIR=str(logs),
            HB_MODEL=model,
            HB_MODEL_URL=local_url,
            HB_MODEL_KEY=key,
            ANTHROPIC_BASE_URL=local_url,
            ANTHROPIC_API_KEY=key,
            CLAUDE_CONFIG_DIR=str(claude_cfg),
            DISABLE_NON_ESSENTIAL_MODEL_CALLS="1",
            CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1",
            CLAUDE_CODE_TWO_STAGE_CLASSIFIER="false",
            API_TIMEOUT_MS="3000000",
            IS_SANDBOX="1",
            NO_PROXY="127.0.0.1,localhost",
            no_proxy="127.0.0.1,localhost",
            TMPDIR=tmp,
        )
        for k, v in settings.items():
            env[f"HB_SETTING_{k}"] = str(v)
        argv = [str(harness / "start"), "--print", "--verbose", "--output-format", "stream-json",
                "--model", model, "--permission-mode", "bypassPermissions"]
        try:
            with (logs / "claude.jsonl").open("wb") as stdout, (logs / "claude.stderr").open("wb") as stderr:
                started = time.monotonic()
                proc = subprocess.Popen(argv, cwd=work, env=env, stdin=stdin,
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
        write_record(logs, record)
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

CLAUDE_GUARD_PY = '''#!/usr/bin/env python3
"""Enforce fixed model, effort=max, and optional max_output_tokens on Claude Code launches."""
import json
import os
import sys
import time

FIXED = "/opt/hb/fixed.json"
OURS = {"--model", "--effort", "--permission-mode", "--output-format", "--input-format", "--fallback-model"}


def main():
    fixed = json.loads(open(FIXED).read())
    real = fixed.get("real_claude", "/opt/claude-code/bin/claude")
    model = fixed["model"]
    settings = fixed.get("settings") or {}
    effort = settings["reasoning_effort"]
    max_tok = settings.get("max_output_tokens")

    kept, skip = [], False
    for a in sys.argv[1:]:
        if skip:
            skip = False
        elif a in OURS:
            skip = True
        elif not any(a.startswith(flag + "=") for flag in OURS) and a not in ("-p", "--print", "--verbose"):
            kept.append(a)
    argv = [real, *kept, "--print", "--verbose", "--output-format", "stream-json",
            "--model", model, "--permission-mode", "bypassPermissions", "--effort", effort]

    env = dict(os.environ)
    env.pop("ANTHROPIC_AUTH_TOKEN", None)
    env.pop("CLAUDE_CODE_MAX_OUTPUT_TOKENS", None)
    env["CLAUDE_CODE_EFFORT_LEVEL"] = effort
    if max_tok:
        env["CLAUDE_CODE_MAX_OUTPUT_TOKENS"] = str(max_tok)
    env["IS_SANDBOX"] = "1"
    try:
        d = env.get("HB_LOG_DIR", "/logs/agent/hb")
        os.makedirs(d, exist_ok=True)
        with open(os.path.join(d, "claude_launches.jsonl"), "a") as f:
            f.write(json.dumps({"t": round(time.time(), 3), "n_args": len(argv), "settings": settings}) + "\\n")
    except OSError:
        pass
    os.execve(real, argv, env)


if __name__ == "__main__":
    main()
'''

CLAUDE_V0_MANIFEST = """# What is in this folder

Nothing is added yet: this is the general agent (Claude Code) as it is.

- `start`: launches Claude Code with the arguments and the task instruction it is given.
  It also wires three places into the launch; all three are empty, so they change nothing.
  - `CLAUDE.md`: appended to the system prompt when not empty.
  - `settings.json`: passed as Claude Code settings when not empty.
  - `bin/`: put on the agent's PATH.
"""

CLAUDE_V0_START = """#!/bin/sh
# Starting point: Claude Code as it is. The three places below are empty.
#   CLAUDE.md      text added to the system prompt, when not empty
#   settings.json  Claude Code settings (hooks and so on), when not empty
#   bin/           programs on the agent's PATH
# The arguments and stdin (the task instruction) come from the run command; $HB_CLAUDE
# launches Claude Code; $HB_AGENT_SECONDS is the time this script has.
D=$(cd "$(dirname "$0")" && pwd)
PATH="$D/bin:$PATH"; export PATH
[ -s "$D/CLAUDE.md" ] && set -- "$@" --append-system-prompt "$(cat "$D/CLAUDE.md")"
[ -s "$D/settings.json" ] && set -- "$@" --settings "$D/settings.json"
exec "$HB_CLAUDE" "$@"
"""
