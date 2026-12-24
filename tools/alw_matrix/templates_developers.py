"""Offline Docker developer container wrapper for Go hb-host --scenario runs (Claude Code & DSH)."""

DEV_CONTAINER_PY = '''#!/usr/bin/env python3
"""Run one Go hb-host developer session inside an offline SKY130 container as host uid:gid."""
from contextlib import contextmanager
import json
import os
from pathlib import Path
import re
import signal
import socket
import socketserver
import subprocess
import sys
import tempfile
import threading
from uuid import uuid4

import common as c
from container.forward import pump

MODEL_SLOTS = ("ANTHROPIC_MODEL", "ANTHROPIC_SMALL_FAST_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL",
               "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL",
               "CLAUDE_CODE_SUBAGENT_MODEL", "CLAUDE_CODE_AUTO_MODE_MODEL",
               "CLAUDE_CODE_BG_CLASSIFIER_MODEL")
EDA_PATH = "/opt/analog-layout/python/bin:/opt/analog-layout/tools/bin:/opt/analog-layout/agent/bin"


def gateway_port(url: str) -> int:
    m = re.fullmatch(r"http://(?:127\\.0\\.0\\.1|localhost|host\\.docker\\.internal):(\\d{1,5})/?", url)
    if not m or not 1 <= int(m[1]) <= 65535:
        raise ValueError(f"expected local HB gateway URL, got {url!r}")
    return int(m[1])


@contextmanager
def bridge_for(port: int, key: str):
    class Handler(socketserver.BaseRequestHandler):
        def handle(self):
            with socket.create_connection(("127.0.0.1", port), timeout=10) as upstream:
                upstream.settimeout(None)
                reader = threading.Thread(target=pump, args=(upstream, self.request), daemon=True)
                reader.start()
                pump(self.request, upstream)
                reader.join()

    class Relay(socketserver.ThreadingUnixStreamServer):
        daemon_threads = True

    with tempfile.TemporaryDirectory(dir="/tmp", prefix="hb-alw-dev-") as directory:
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


INNER_BOOT = r"""
import json, os, re, shutil, socket, stat, subprocess, sys, tempfile, threading, time
from pathlib import Path
sys.path.insert(0, "/opt/hb-container")
from forward import Server, Handler

def copy_checked_tree(src: Path, dst: Path) -> None:
    if src.is_symlink() or not src.is_dir():
        sys.exit(f"researcher overlay {src} must be a real directory")
    for root, dirs, files in os.walk(src, followlinks=False):
        rp = Path(root)
        for name in [*dirs, *files]:
            p = rp / name
            st = p.lstat()
            if stat.S_ISLNK(st.st_mode) or (not stat.S_ISDIR(st.st_mode) and not stat.S_ISREG(st.st_mode)):
                sys.exit(f"unsafe link or special file in researcher overlay: {p}")
    shutil.copytree(src, dst, dirs_exist_ok=True, symlinks=False)

bridge = Path("/opt/hb-bridge")
key = (bridge / "credential").read_text()
proxy = Server(("127.0.0.1", 0), Handler)
proxy.target = str(bridge / "gateway.sock")
threading.Thread(target=proxy.serve_forever, daemon=True).start()
local_url = f"http://127.0.0.1:{proxy.server_address[1]}"

ws = Path(os.environ["HB_WORKSPACE"])
run_cwd = Path.cwd()
is_worker = bool(os.environ.get("HB_WORKER"))
home_root = (run_cwd / "home") if is_worker else (ws / ".home")
home_root.mkdir(parents=True, exist_ok=True)
(ws / "sessions").mkdir(parents=True, exist_ok=True)
stamp = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
product = os.environ["HB_DEV_PRODUCT"]
model = os.environ["HB_MODEL"]
effort = os.environ["HB_DEV_EFFORT"]
rdir = Path(os.environ["HB_RESEARCHER"]) if os.environ.get("HB_RESEARCHER") else None
env = dict(os.environ, HOME=str(home_root), HB_MODEL_URL=local_url, HB_MODEL_KEY=key,
           NO_PROXY="127.0.0.1,localhost", no_proxy="127.0.0.1,localhost")

if product == "claude-code":
    cfg_dir = home_root / ".claude"
    cfg_dir.mkdir(parents=True, exist_ok=True)
    for slot in __MODEL_SLOTS__:
        env[slot] = model
    env.update(
        CLAUDE_CONFIG_DIR=str(cfg_dir),
        ANTHROPIC_BASE_URL=local_url,
        ANTHROPIC_API_KEY=key,
        CLAUDE_CODE_EFFORT_LEVEL=effort,
        DISABLE_NON_ESSENTIAL_MODEL_CALLS="1",
        CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC="1",
        CLAUDE_CODE_TWO_STAGE_CLASSIFIER="false",
        API_TIMEOUT_MS="3000000",
    )
    env.pop("ANTHROPIC_AUTH_TOKEN", None)
    env.pop("CLAUDE_CODE_MAX_OUTPUT_TOKENS", None)
    if os.environ.get("HB_DEV_MAX_OUTPUT_TOKENS"):
        env["CLAUDE_CODE_MAX_OUTPUT_TOKENS"] = os.environ["HB_DEV_MAX_OUTPUT_TOKENS"]
    argv = ["/opt/claude-code/bin/claude", "--print", "--verbose", "--output-format", "stream-json",
            "--model", model, "--permission-mode", "bypassPermissions", "--effort", effort]
    if rdir and rdir.is_dir():
        if (rdir / ".claude").exists():
            copy_checked_tree(rdir / ".claude", cfg_dir)
        if (rdir / "skills").exists():
            copy_checked_tree(rdir / "skills", cfg_dir / "skills")
        cmd_md = rdir / "CLAUDE.md"
        if cmd_md.exists():
            if cmd_md.is_symlink() or not cmd_md.is_file():
                sys.exit("researcher CLAUDE.md must be an ordinary file")
            txt = cmd_md.read_text(encoding="utf-8")
            if txt:
                argv += ["--append-system-prompt", txt]
        settings_json = rdir / "settings.json"
        if settings_json.exists():
            if settings_json.is_symlink() or not settings_json.is_file():
                sys.exit("researcher settings.json must be an ordinary file")
            argv += ["--settings", str(settings_json)]
    out_path = (run_cwd / "claude-worker.jsonl") if is_worker else (ws / "sessions" / f"{stamp}-claude.jsonl")
elif product == "dsh":
    dsh_home = home_root / ".dsh"
    dsh_home.mkdir(parents=True, exist_ok=True)
    overlay = dsh_home / f"route-{stamp}.yml"
    overlay.write_text(json.dumps([
        {"id": "session-title-llm", "disabled": True},
        {"id": "session-log-deepseek", "disabled": True},
        {"id": "plugin-package-inventory-deepseek", "disabled": True},
        {"id": "agent-default-model", "config": {
            "provider": "deepseek-official", "model": model, "reasoningEffort": effort}},
        {"id": "llm-deepseek", "config": {
            "baseURL": local_url, "apiKeyEnv": "HB_MODEL_KEY", "reasoningEffort": effort}},
    ]), encoding="utf-8")
    for k in list(env):
        if k.startswith(("DSH_", "DEEPSEEK_")):
            env.pop(k, None)
    env.update(DSH_HOME=str(dsh_home), DSH_TELEMETRY_DISABLED="1", DEEPSEEK_BASE_URL=local_url)
    plugins = []
    source = "/opt/hb-dsh-stock"
    if rdir and rdir.is_dir():
        patch = rdir / "plugins/cordis.patch.json"
        if patch.is_file():
            plugins = ["--patch", str(patch)]
        if (rdir / "product").is_dir():
            source = str(rdir)
    env["HB_HARNESS"] = source
    argv = ["/opt/hb-dsh/bin/dsh-from-snapshot", "headless", *plugins, "--patch", str(overlay),
            "--json", "--permission-mode", "danger-full-access", "--approval-policy", "never", "-"]
    out_path = (run_cwd / "dsh-worker.ndjson") if is_worker else (ws / "sessions" / f"{stamp}-dsh.ndjson")
else:
    sys.exit(f"unsupported developer product: {product}")

custom_start = None
if rdir and (rdir / "start").exists():
    st_path = rdir / "start"
    st_mode = st_path.lstat().st_mode
    if not stat.S_ISLNK(st_mode) and stat.S_ISREG(st_mode) and (st_mode & 0o111):
        custom_start = st_path

try:
    with tempfile.TemporaryDirectory(prefix="hb-inner-bin-") as inner_bin:
        ibin = Path(inner_bin)
        (ibin / "base.json").write_text(json.dumps(argv), encoding="utf-8")
        env["HB_BIN"] = str(ibin)
        launch_argv = [str(custom_start)] if custom_start else argv
        with open(os.environ["HB_BRIEF"], "rb") as brief, out_path.open("wb") as out:
            rc = subprocess.run(launch_argv, cwd=str(run_cwd), env=env, stdin=brief, stdout=out).returncode
finally:
    proxy.shutdown()
sys.exit(rc)
""".replace("__MODEL_SLOTS__", repr(MODEL_SLOTS))


def main():
    s = c.site()
    dev = s["developer_container"]
    port = gateway_port(c.need("HB_MODEL_URL"))
    key = c.need("HB_MODEL_KEY")
    ws = Path(c.need("HB_WORKSPACE")).resolve()
    ops = Path(c.need("HB_OPS")).resolve()
    brief = Path(c.need("HB_BRIEF")).resolve()
    tasks = Path(c.need("HB_TASKS")).resolve()
    materials = Path(c.need("HB_MATERIALS")).resolve()
    records = Path(c.need("HB_RECORDS")).resolve()
    versions = Path(c.need("HB_VERSIONS")).resolve()
    records.mkdir(parents=True, exist_ok=True)
    versions.mkdir(parents=True, exist_ok=True)
    (ops / "requests").mkdir(parents=True, exist_ok=True)
    (ops / "responses").mkdir(parents=True, exist_ok=True)

    hb_bin = Path(s["hb_host"]).resolve(strict=True)
    uid_gid = f"{os.getuid()}:{os.getgid()}"
    cname = f"hb-dev-{uuid4().hex[:16]}"

    with bridge_for(port, key) as bridge:
        if materials.is_dir():
            mat_src = materials
        else:
            mat_src = bridge / "empty-materials"
            mat_src.mkdir(parents=True, exist_ok=True)

        # For main sessions brief.parent is sessions/sNNNN (outside ws) and must be
        # mounted ro BEFORE ops/requests is mounted rw on top of it. For `hb worker`,
        # brief.parent is ws/research/workers/worker-XXXX (already inside rw ws), so
        # we must NOT mount brief.parent ro or the worker could not write result.md.
        run_cwd = Path.cwd().resolve()
        mounts = [(ws, ws, "rw")]
        if not brief.parent.is_relative_to(ws):
            mounts.append((brief.parent, brief.parent, "ro"))
        root_brief = os.environ.get("HB_ROOT_BRIEF")
        if root_brief:
            rb_path = Path(root_brief).resolve()
            if rb_path.is_file() and not rb_path.is_relative_to(ws) and (
                brief.parent.is_relative_to(ws) or not rb_path.is_relative_to(brief.parent)
            ):
                mounts.append((rb_path, rb_path, "ro"))
        mounts += [
            (ops / "requests", ops / "requests", "rw"),
            (ops / "responses", ops / "responses", "ro"),
            (tasks, tasks, "ro"),
            (mat_src, materials, "ro"),
            (records, records, "ro"),
            (versions, versions, "ro"),
            (hb_bin, Path("/usr/local/bin/hb"), "ro"),
            (hb_bin, Path("/usr/local/bin/hb-base"), "ro"),
            (c.HERE / "container", Path("/opt/hb-container"), "ro"),
        ]
        if hb_bin != Path("/usr/local/bin/hb"):
            mounts.append((hb_bin, hb_bin, "ro"))
        if dev["product"] == "dsh":
            stock = Path(dev["dsh_stock"]).resolve(strict=True)
            mounts.append((stock, Path("/opt/hb-dsh-stock"), "ro"))
        researchers = os.environ.get("HB_RESEARCHERS")
        if researchers:
            rpath = Path(researchers).resolve()
            rpath.mkdir(parents=True, exist_ok=True)
            mounts.append((rpath, rpath, "ro"))
        all_mounts = [*mounts, (bridge, Path("/opt/hb-bridge"), "ro")]

        proc = None

        def on_stop(_sig, _frame):
            subprocess.run(["docker", "rm", "-f", cname], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

        signal.signal(signal.SIGTERM, on_stop)
        signal.signal(signal.SIGINT, on_stop)

        argv = ["docker", "run", "--rm", "--init", "--name", cname, "--network", "none",
                "--user", uid_gid, "--cpus", str(dev["cpus"]), "--memory", str(dev["memory"]),
                "-w", str(run_cwd), "--entrypoint", dev["python"]]
        for src, dst, mode in all_mounts:
            opt = f"type=bind,src={src},dst={dst}" + (",readonly" if mode == "ro" else "")
            argv += ["--mount", opt]
        pass_env = {
            "PATH": f"/usr/local/bin:/usr/bin:/bin:{EDA_PATH}",
            "PYTHONPATH": "/opt/analog-layout/pdks/sky130/python",
            "HB_DEV_PRODUCT": dev["product"],
            "HB_DEV_EFFORT": dev["effort"],
            "HB_MODEL": c.need("HB_MODEL"),
            "HB_OPS": str(ops),
            "HB_BRIEF": str(brief),
            "HB_WORKSPACE": str(ws),
            "HB_TASKS": str(tasks),
            "HB_MATERIALS": str(materials),
            "HB_RECORDS": str(records),
            "HB_VERSIONS": str(versions),
            "HB_SANDBOX": "container",
        }
        if dev.get("max_output_tokens"):
            pass_env["HB_DEV_MAX_OUTPUT_TOKENS"] = str(dev["max_output_tokens"])
        for opt_var in ("HB_RESEARCHERS", "HB_RESEARCHER", "HB_DISABLED_TOOL", "HB_WORKER", "HB_ROOT_BRIEF"):
            if os.environ.get(opt_var):
                pass_env[opt_var] = os.environ[opt_var]
        for k, v in pass_env.items():
            argv += ["-e", f"{k}={v}"]
        argv += [dev["image"], "-B", "-c", INNER_BOOT]
        try:
            proc = subprocess.Popen(argv, stdin=subprocess.DEVNULL, env=c.host_env())
            rc = proc.wait()
        finally:
            subprocess.run(["docker", "rm", "-f", cname], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    sys.exit(rc)


if __name__ == "__main__":
    main()
'''
