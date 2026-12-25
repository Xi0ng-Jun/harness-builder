"""Offline Docker Solver templates for CVDP (Claude Code & DSH, network=none + Unix socket bridge)."""

SOLVER_RUN_PY = '''#!/usr/bin/env python3
"""Run one CVDP task inside an offline Docker container via Unix socket bridge (Claude Code or DSH)."""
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
from uuid import uuid4

import common as c
from container.forward import pump
from isolation import audit_container

CHECKS = ("network_none", "not_privileged", "required_mounts_readonly", "only_expected_mounts")


def dump(path: Path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, indent=2) + "\\n", encoding="utf-8")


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

    with tempfile.TemporaryDirectory(dir="/tmp", prefix="hb-cvdp-sol-") as directory:
        path = Path(directory)
        cred = path / "credential"
        cred.touch(mode=0o600)
        cred.write_text(key, encoding="utf-8")
        with Relay(str(path / "gateway.sock"), Handler) as server:
            threading.Thread(target=server.serve_forever, daemon=True).start()
            try:
                yield path
            finally:
                server.shutdown()


def read_record(path: Path):
    try:
        if path == path.resolve() and path.is_file() and path.stat().st_size <= 65536:
            return json.loads(path.read_text(encoding="utf-8"))
    except (OSError, RuntimeError, ValueError):
        pass
    return None


def main():
    s, task = c.site(), c.need("HB_TASK")
    solver = s["solver_product"]
    troot = c.task_root(s, task)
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
        c.die(f"{solver} solver requires reasoning_effort=max; got {settings}")
    if solver == "dsh" and settings != {"reasoning_effort": "max"}:
        c.die(f"DSH solver requires exactly reasoning_effort=max; got {settings}")
    if "max_output_tokens" in settings and not settings["max_output_tokens"].isdigit():
        c.die(f"max_output_tokens must be integer digits; got {settings}")

    task_seconds = float(s["task_agent_seconds"])
    limit = float(os.environ["HB_SECONDS"]) if "HB_SECONDS" in os.environ else None
    if limit is not None and not math.isfinite(limit):
        c.die("HB_SECONDS must be finite")
    seconds = task_seconds if limit is None else min(task_seconds, limit - float(s["reserve_seconds"]))
    meta = {
        "task": task, "solver": solver, "model": model, "settings": settings,
        "agent_image": s["agent_image"], "run_limit_seconds": limit,
        "task_agent_seconds": task_seconds, "agent_seconds": seconds,
        "reserve_seconds": s["reserve_seconds"], "stop_grace_seconds": s["stop_grace_seconds"],
        "status": "running", "isolation_passed": False, "agent_started": False,
        "submission_present": False, "transport": f"docker:{solver}", "network_mode": "none",
    }
    if seconds < 30:
        dump(out / "meta.json", dict(meta, status="refused", refused="time limit too short"))
        c.die(f"at least {s['reserve_seconds']} + 30 seconds required")
    dump(out / "meta.json", meta)

    work_code = out / "workspace/code"
    logs_hb = out / "logs/agent/hb"
    fixed_dir = out / "hb"
    work_code.mkdir(parents=True, exist_ok=True)
    logs_hb.mkdir(parents=True, exist_ok=True)
    fixed_dir.mkdir(parents=True, exist_ok=True)
    c.copy_regular_tree(troot / "public/code", work_code)
    (work_code / "prompt.json").write_bytes((troot / "public/prompt.json").read_bytes())
    (fixed_dir / "instruction.txt").write_bytes((troot / "public/instruction.md").read_bytes())
    if solver == "dsh" and (c.HERE / "container/launch.py").is_file():
        shutil.copyfile(c.HERE / "container/launch.py", fixed_dir / "launch.py")
        (fixed_dir / "launch.py").chmod(0o755)
    dump(fixed_dir / "fixed.json", {
        "agent_seconds": seconds, "model": model, "settings": settings,
        "real_claude": "/opt/claude-code/bin/claude",
    })

    cname = f"hb-cvdp-{solver}-{uuid4().hex[:14]}"
    uid_gid = f"{os.getuid()}:{os.getgid()}"
    started = time.monotonic()
    stopped = None
    proc = None

    def on_signal(signum, _frame):
        nonlocal stopped
        stopped = signum
        subprocess.Popen(["docker", "rm", "-f", cname], stdin=subprocess.DEVNULL,
                         stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, env=c.host_env())

    signal.signal(signal.SIGTERM, on_signal)
    signal.signal(signal.SIGINT, on_signal)
    rc = None
    hard_wall = seconds + float(s["stop_grace_seconds"]) + 15.0
    try:
        with bridge_for(port, model_key) as bridge:
            ro_mounts = {
                "/opt/harness/bin": (c.HERE / "container").resolve(),
                "/opt/hb-harness": harness,
                "/opt/hb": fixed_dir.resolve(),
                "/opt/hb-bridge": bridge.resolve(),
            }
            rw_mounts = {
                "/code": work_code.resolve(),
                "/logs/agent/hb": logs_hb.resolve(),
            }
            argv = [
                "docker", "run", "--rm", "--init", "--name", cname,
                "--network", "none", "--user", uid_gid,
                "--cpus", str(s["solver_cpus"]), "--memory", str(s["solver_memory"]),
                "--label", f"hb.run={cname}",
                "-w", "/code",
                "-e", "PATH=/venv/bin:/usr/local/bin:/usr/bin:/bin",
            ]
            for dst, src in ro_mounts.items():
                argv += ["--mount", f"type=bind,src={src},dst={dst},readonly"]
            for dst, src in rw_mounts.items():
                argv += ["--mount", f"type=bind,src={src},dst={dst}"]
            argv += [s["agent_image"], "python3", "-B", "/opt/harness/bin/entry.py"]
            env = c.host_env({"PYTHONDONTWRITEBYTECODE": "1"})
            proc = subprocess.Popen(argv, env=env, stdin=subprocess.DEVNULL,
                                    stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
            deadline_audit = time.monotonic() + 20.0
            audited = False
            while time.monotonic() < deadline_audit and proc.poll() is None and stopped is None:
                insp = subprocess.run(["docker", "inspect", "--format", "{{.State.Running}}", cname],
                                      capture_output=True, text=True, env=env)
                if insp.returncode == 0 and insp.stdout.strip() == "true":
                    audit_container(cname, ro_mounts, rw_mounts, fixed_dir / "isolation.json", env)
                    (logs_hb / ".isolation_ok").write_text("ok\\n", encoding="utf-8")
                    audited = True
                    break
                time.sleep(0.05)
            if not audited and stopped is None:
                subprocess.run(["docker", "rm", "-f", cname], stdout=subprocess.DEVNULL,
                               stderr=subprocess.DEVNULL, env=env)
            try:
                rc = proc.wait(timeout=hard_wall)
            except subprocess.TimeoutExpired:
                subprocess.run(["docker", "rm", "-f", cname], stdout=subprocess.DEVNULL,
                               stderr=subprocess.DEVNULL, env=env)
                rc = 124
    finally:
        if stopped is not None:
            subprocess.Popen([sys.executable, "-B", str(c.HERE / "common.py"), "cleanup",
                              f"hb.run={cname}", str(out)], env=c.host_env(), start_new_session=True,
                             stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        else:
            c.remove_containers(f"hb.run={cname}")
            c.chown_back(s, out)
        sub_dst = out / "submission/code"
        c.copy_regular_tree(work_code, sub_dst)
        checks = read_record(fixed_dir / "isolation.json") or {}
        ag_rec = read_record(logs_hb / "run.json")
        has_sub = sub_dst.is_dir() and any(p.is_file() for p in sub_dst.rglob("*"))
        meta.update(
            status="stopped" if stopped is not None else "finished",
            container_exit_code=rc,
            stopped_by_signal=stopped,
            wall_seconds=round(time.monotonic() - started, 3),
            isolation_passed=all(checks.get(k) is True for k in CHECKS),
            agent=ag_rec,
            agent_started=bool(ag_rec and ag_rec.get("started")),
            timed_out=ag_rec.get("timed_out") if ag_rec else (rc == 124),
            elapsed_seconds=ag_rec.get("seconds") if ag_rec else None,
            submission_present=has_sub,
        )
        if solver == "dsh":
            meta["dsh_completed"] = bool(ag_rec and ag_rec.get("dsh_completed"))
        meta["seal_sanitized"] = c.sanitize_for_seal(out)
        dump(out / "meta.json", meta)
    return 0 if rc == 0 and meta["agent_started"] and meta["isolation_passed"] and stopped is None else 1


if __name__ == "__main__":
    sys.exit(main())
'''


CLAUDE_ENTRY_PY = '''#!/usr/bin/env python3
"""Supervise Claude Code solver inside offline CVDP container."""
import ctypes
import json
import os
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
    tmp.write_text(json.dumps(record, indent=2) + "\\n", encoding="utf-8")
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


def stop(sig):
    for pid in descendants():
        try:
            os.kill(pid, sig)
        except ProcessLookupError:
            pass


def wait_isolation_gate(logs: Path, timeout: float = 15.0):
    gate = logs / ".isolation_ok"
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if gate.is_file():
            return
        time.sleep(0.05)
    raise RuntimeError("isolation gate timed out")


def run(fixed: dict, harness: Path, logs: Path, work: Path, bridge: Path, instruction_file: Path):
    if ctypes.CDLL(None, use_errno=True).prctl(36, 1, 0, 0, 0) != 0:
        raise OSError(ctypes.get_errno(), "cannot supervise Claude descendants")
    logs.mkdir(parents=True, exist_ok=True)
    wait_isolation_gate(logs)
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
        key = (bridge / "credential").read_text(encoding="utf-8")
        claude_cfg = logs / "claude-config"
        claude_cfg.mkdir(parents=True, exist_ok=True)
        env = {k: v for k, v in os.environ.items()
               if not k.startswith(("HB_", "ANTHROPIC_", "CLAUDE_CODE_"))}
        for slot in MODEL_SLOTS:
            env[slot] = model
        env.update(
            PATH="/opt/harness/bin:/venv/bin:/usr/local/bin:/usr/bin:/bin",
            HOME=str(logs),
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
            with instruction_file.open("rb") as stdin, (logs / "claude.jsonl").open("wb") as stdout, (logs / "claude.stderr").open("wb") as stderr:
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
    return 0


if __name__ == "__main__":
    sys.exit(run(json.loads(Path("/opt/hb/fixed.json").read_text(encoding="utf-8")),
                 Path("/opt/hb-harness"), Path("/logs/agent/hb"), Path("/code"),
                 Path("/opt/hb-bridge"), Path("/opt/hb/instruction.txt")))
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
    fixed = json.loads(open(FIXED, encoding="utf-8").read())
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
        with open(os.path.join(d, "claude_launches.jsonl"), "a", encoding="utf-8") as f:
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
D=$(cd "$(dirname "$0")" && pwd)
PATH="$D/bin:$PATH"; export PATH
[ -s "$D/CLAUDE.md" ] && set -- "$@" --append-system-prompt "$(cat "$D/CLAUDE.md")"
[ -s "$D/settings.json" ] && set -- "$@" --settings "$D/settings.json"
exec "$HB_CLAUDE" "$@"
"""


DSH_ENTRY_PY = '''#!/usr/bin/env python3
"""Supervise DSH solver inside offline CVDP container."""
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
    tmp.write_text(json.dumps(record, indent=2) + "\\n", encoding="utf-8")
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


def stop(sig):
    for pid in descendants():
        try:
            os.kill(pid, sig)
        except ProcessLookupError:
            pass


def wait_isolation_gate(logs: Path, timeout: float = 15.0):
    gate = logs / ".isolation_ok"
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if gate.is_file():
            return
        time.sleep(0.05)
    raise RuntimeError("isolation gate timed out")


def run(fixed: dict, harness: Path, logs: Path, work: Path, bridge: Path, instruction_file: Path):
    if ctypes.CDLL(None, use_errno=True).prctl(36, 1, 0, 0, 0) != 0:
        raise OSError(ctypes.get_errno(), "cannot supervise DSH descendants")
    logs.mkdir(parents=True, exist_ok=True)
    wait_isolation_gate(logs)
    seconds = float(fixed["agent_seconds"])
    record = {"started": False, "agent_seconds": seconds, "seconds": 0,
              "dsh_completed": False, "timed_out": False, "returncode": None}
    write_record(logs, record)
    with Server(("127.0.0.1", 0), Handler) as proxy, tempfile.TemporaryDirectory() as tmp:
        proxy.target = str(bridge / "gateway.sock")
        threading.Thread(target=proxy.serve_forever, daemon=True).start()
        env = dict(
            os.environ,
            PATH="/opt/harness/bin:/venv/bin:/usr/local/bin:/usr/bin:/bin",
            HOME=str(logs),
            HB_HARNESS=str(harness),
            HB_AGENT_SECONDS=str(seconds),
            HB_MODEL_URL=f"http://127.0.0.1:{proxy.server_address[1]}",
            HB_MODEL=fixed["model"],
            HB_MODEL_KEY=(bridge / "credential").read_text(encoding="utf-8"),
            HB_SETTING_REASONING_EFFORT="max",
            HB_SETTING_reasoning_effort="max",
            NO_PROXY="127.0.0.1,localhost",
            no_proxy="127.0.0.1,localhost",
            TMPDIR=tmp,
        )
        try:
            with instruction_file.open("rb") as stdin, (logs / "dsh.ndjson").open("wb") as stdout, (logs / "dsh.stderr").open("wb") as stderr:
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
        for path in Path(tmp).glob("cvdp-dsh-*/sessions/**/*.jsonl"):
            if path.resolve() == path and path.is_file():
                dest = logs / "sessions" / path.relative_to(tmp)
                dest.parent.mkdir(parents=True, exist_ok=True)
                shutil.copyfile(path, dest)
    return 0


if __name__ == "__main__":
    sys.exit(run(json.loads(Path("/opt/hb/fixed.json").read_text(encoding="utf-8")),
                 Path("/opt/hb-harness"), Path("/logs/agent/hb"), Path("/code"),
                 Path("/opt/hb-bridge"), Path("/opt/hb/instruction.txt")))
'''

DSH_LAUNCH_PY = '''#!/usr/bin/env python3
"""Exec pinned DSH (or dsh-from-snapshot) with reasoningEffort=max and auxiliary traffic disabled."""
import json
import os
import re
import tempfile
from pathlib import Path
from urllib.parse import urlsplit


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
    harness_dir = os.environ.get("HB_HARNESS", "")
    use_snap = bool(harness_dir and (Path(harness_dir) / "product").is_dir())
    product_bin = "/opt/hb-dsh/bin/" + ("dsh-from-snapshot" if use_snap else "dsh")
    home = Path(tempfile.mkdtemp(prefix="cvdp-dsh-"))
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
    argv = [product_bin, "headless", *plugin_args(harness_dir), "--patch", str(overlay), "--json",
            "--permission-mode", "danger-full-access", "--approval-policy", "never", "-"]
    os.execve(product_bin, argv, env)


if __name__ == "__main__":
    launch()
'''
