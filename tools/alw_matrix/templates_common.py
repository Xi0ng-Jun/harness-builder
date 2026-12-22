"""Shared ALW scenario scripts aligned with Go hb-host (1dac82d)."""

COMMON_PY = '''#!/usr/bin/env python3
"""Shared host helpers for ALW Harbor scenario commands."""
from __future__ import annotations

import json
import os
import re
import subprocess
import sys
import tomllib
from pathlib import Path

HERE = Path(__file__).resolve().parent
NO_PROXY = "localhost,127.0.0.1,::1"
HOST_ENV_ALLOW = ("PATH", "HOME", "USER", "LANG", "LC_ALL", "TERM", "TMPDIR", "DOCKER_HOST",
                  "DOCKER_CONFIG", "VIRTUAL_ENV")
_PROXY = re.compile(r"(?i)^.*_proxy$")


def die(msg: str, code: int = 2):
    sys.stderr.write(f"alw scenario: {msg}\\n")
    sys.exit(code)


def site() -> dict:
    p = HERE / "site.json"
    if not p.is_file():
        die(f"{p} is missing")
    return json.loads(p.read_text())


def need(name: str) -> str:
    v = os.environ.get(name)
    if not v:
        die(f"{name} is not set")
    return v


def task_dir(s: dict, task: str) -> Path:
    d = Path(s["alw_repo"]) / "tasks" / task
    if not (d / "task.toml").is_file():
        die(f"no task {task} under {s['alw_repo']}/tasks")
    return d


def task_toml(s: dict, task: str) -> dict:
    return tomllib.loads((task_dir(s, task) / "task.toml").read_text())


def host_env(extra: dict | None = None) -> dict:
    env = {k: v for k, v in os.environ.items() if k in HOST_ENV_ALLOW and not _PROXY.match(k)}
    env.update(extra or {})
    return env


def chown_back(s: dict, path: Path) -> None:
    try:
        subprocess.run(["docker", "run", "--rm", "--network", "none", "--entrypoint", "sh",
                        "-v", f"{Path(path).resolve()}:/x", s["agent_image"], "-c",
                        f"chown -R {os.getuid()}:{os.getgid()} /x; chmod -R u+rwX /x"],
                       stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                       stderr=subprocess.DEVNULL, timeout=600)
    except (OSError, subprocess.TimeoutExpired):
        pass


def sanitize_for_seal(root: Path) -> dict:
    """Ensure HB_OUT contains only directories and single-link regular files for Go seal()."""
    import shutil
    import stat
    import tempfile

    removed_special, unlinked_hard = 0, 0

    def _walk(cur: Path) -> None:
        nonlocal removed_special, unlinked_hard
        try:
            entries = list(os.scandir(cur))
        except OSError:
            return
        for entry in entries:
            p = Path(entry.path)
            try:
                st = os.lstat(p)
            except OSError:
                continue
            mode = st.st_mode
            if stat.S_ISDIR(mode):
                try:
                    os.chmod(p, 0o700)
                except OSError:
                    pass
                _walk(p)
            elif stat.S_ISREG(mode):
                if st.st_nlink != 1:
                    fd, tmp_name = tempfile.mkstemp(dir=str(cur), prefix=".hb-seal-")
                    os.close(fd)
                    tmp_p = Path(tmp_name)
                    try:
                        shutil.copyfile(p, tmp_p)
                        os.chmod(tmp_p, 0o600)
                        os.replace(tmp_p, p)
                        unlinked_hard += 1
                    except OSError:
                        try:
                            tmp_p.unlink(missing_ok=True)
                        except OSError:
                            pass
            else:
                try:
                    os.unlink(p)
                    removed_special += 1
                except OSError:
                    pass

    if root.exists():
        _walk(root)
    return {"removed_special_or_links": removed_special, "broken_hardlinks": unlinked_hard}


def remove_containers(label: str) -> None:
    try:
        ids = subprocess.run(["docker", "ps", "-aq", "--filter", f"label={label}"],
                             capture_output=True, text=True, timeout=60).stdout.split()
        if ids:
            subprocess.run(["docker", "rm", "-f", *ids], stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, timeout=120)
    except (OSError, subprocess.TimeoutExpired):
        pass


if __name__ == "__main__" and sys.argv[1:2] == ["cleanup"]:
    import time
    time.sleep(15)
    remove_containers(sys.argv[2])
    chown_back(site(), Path(sys.argv[3]))
'''

SCORE_PY = '''#!/usr/bin/env python3
"""Official ALW scoring via alw verify (analoglayoutworld-paper-v1)."""
import os
import shutil
import stat
import subprocess
import sys
from pathlib import Path

import common as c

PUBLIC = ("summary.json", "verifier/evaluation/metrics.json",
          "verifier/evaluation/drc/result.json", "verifier/evaluation/lvs/result.json",
          "verifier/evaluation/area/result.json")


def project(src: Path, dst: Path) -> None:
    for rel in PUBLIC:
        p = src / rel
        if p != p.resolve():
            c.die("unsafe link in verifier outcome")
        if not p.exists():
            continue
        st = p.stat()
        if not stat.S_ISREG(st.st_mode) or st.st_nlink != 1:
            c.die("unsafe file in verifier outcome")
        target = dst / rel
        target.parent.mkdir(parents=True, exist_ok=True)
        with p.open("rb") as source, target.open("xb") as dest:
            shutil.copyfileobj(source, dest)


s = c.site()
task, product, out = c.need("HB_TASK"), Path(c.need("HB_PRODUCT")), Path(c.need("HB_OUT"))
c.task_dir(s, task)
sub = product / "submission"
if sub.absolute() != sub.resolve() or sub.is_symlink():
    c.die("submission must not be a symbolic link")
private = os.environ.get("HB_PRIVATE_SCORE")
root = out if private is None else Path(private)
if private is not None:
    if (root != root.resolve() or not root.is_dir() or any(root.iterdir())
            or any(root.is_relative_to(p.resolve()) or p.resolve().is_relative_to(root)
                   for p in (product, out))):
        c.die("private score directory must be fresh, absolute and separate")
if not sub.is_dir():
    sub = root / "no_submission"
    sub.mkdir()
cmd = [s["alw"], "--repository", s["alw_repo"], "verify", "--task", task,
       "--submission", str(sub), "--out", str(root / "verify"),
       "--cpus", str(s["verify_cpus"]), "--memory", str(s["verify_memory"])]
if private is None:
    rc = subprocess.run(cmd, cwd=s["alw_repo"], stdin=subprocess.DEVNULL).returncode
else:
    with (root / "alw.log").open("xb") as log:
        rc = subprocess.run(cmd, cwd=s["alw_repo"], stdin=subprocess.DEVNULL,
                            stdout=log, stderr=subprocess.STDOUT).returncode
c.chown_back(s, root)
if private is not None:
    project(root / "verify", out / "verify")
sys.exit(0 if rc in (0, 1) else (rc if rc > 0 else 3))
'''

ENTER_PY = '''#!/usr/bin/env python3
"""Offline ALW enter command; mounts host static hb-host ro when enterProbe runs --version."""
import os
import re
import signal
import subprocess
import sys
from pathlib import Path

import common as c

s = c.site()
task, work = c.need("HB_TASK"), Path(c.need("HB_WORK")).resolve()
command = sys.argv[1:]
if not command:
    c.die("enter: no command given")
toml = c.task_toml(s, task)
environment = toml.get("environment") or {}
tag_prefix = s.get("enter_image_prefix", "hb-alw-go-env:")
tag = tag_prefix + re.sub(r"[^a-z0-9_.-]", "-", task.lower())[:100]
build = subprocess.run(["docker", "build", "-q", "-t", tag, "--build-arg",
                        f"ALW_BASE_IMAGE={s['agent_image']}",
                        str(c.task_dir(s, task) / "environment")],
                       stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
                       text=True)
if build.returncode != 0:
    sys.stderr.write(build.stderr[-4000:])
    c.die("enter: building the task environment failed", 125)
name = f"hb-enter-{os.getpid()}"
argv = ["docker", "run", "--rm", "--init", "--name", name, "--network", "none",
        "--label", f"hb.enter={name}", "-v", f"{work}:/alb-workspace/hb", "-w", "/alb-workspace/hb"]
hb_host = s.get("hb_host")
if hb_host and Path(hb_host).is_file() and Path(command[0]).exists() and Path(command[0]).resolve() == Path(hb_host).resolve():
    argv += ["-v", f"{Path(hb_host).resolve()}:{command[0]}:ro"]
if environment.get("cpus"):
    argv += ["--cpus", str(environment["cpus"])]
if environment.get("memory_mb"):
    argv += ["--memory", f"{int(environment['memory_mb'])}m"]
for k, v in (environment.get("env") or {}).items():
    argv += ["-e", f"{k}={v}"]
argv += [tag, *command]
proc = subprocess.Popen(argv, stdin=subprocess.DEVNULL, env=c.host_env())


def stop(_signum, _frame):
    subprocess.Popen(["docker", "rm", "-f", name], stdin=subprocess.DEVNULL,
                     stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, start_new_session=True)


signal.signal(signal.SIGTERM, stop)
signal.signal(signal.SIGINT, stop)
rc = proc.wait()
c.chown_back(s, work)
sys.exit(rc)
'''

ISOLATION_PY = '''"""Host-side Docker isolation gate for Harbor solver containers (network_none, ro mounts)."""
import json
from pathlib import Path
import subprocess


def assess(info, expected, trial):
    mounts = info["Mounts"]
    seen = {m["Destination"]: m for m in mounts}
    required = all(dst in seen and seen[dst]["Type"] == "bind" and seen[dst]["RW"] is False
                   and Path(seen[dst]["Source"]).resolve() == src.resolve()
                   for dst, src in expected.items())
    logs = {f"/logs/{n}": (trial / n).resolve() for n in ("agent", "verifier", "artifacts")}
    other = all(m["Destination"] in expected or
                (m["Destination"] in logs and Path(m["Source"]).resolve().is_relative_to(trial.resolve())
                 and m["Type"] == "bind") for m in mounts)
    return {"network_none": info["HostConfig"]["NetworkMode"] == "none",
            "not_privileged": info["HostConfig"]["Privileged"] is False,
            "required_mounts_readonly": required, "only_expected_mounts": other}


def audit(logs_dir):
    trial = Path(logs_dir).resolve().parent
    job, out = trial.parent, trial.parents[2]
    fixed = out / "hb"
    if job.parent != out / "harbor" or not job.name.startswith(("hb-dsh-", "hb-claude-", "hb-run-")):
        raise ValueError("unexpected Harbor logs layout")
    configured = json.loads((fixed / "compose.yaml").read_text())["services"]["main"]
    expected = {dst: Path(src) for src, dst, mode in (v.rsplit(":", 2) for v in configured["volumes"]) if mode == "ro"}
    ids = subprocess.check_output(["docker", "ps", "-q", "--filter", f"label=hb.run={job.name}"],
                                  text=True, timeout=15).split()
    if len(ids) != 1:
        raise RuntimeError("cannot identify one live solver container")
    info, = json.loads(subprocess.check_output(["docker", "inspect", ids[0]], timeout=15))
    checks = assess(info, expected, trial)
    (fixed / "isolation.json").write_text(json.dumps(checks) + "\\n")
    if not all(checks.values()):
        raise RuntimeError("live solver isolation check failed; see out/hb/isolation.json")
'''

FORWARD_PY = '''"""Inside a network-less container: listen on 127.0.0.1:PORT and relay to Unix socket."""
import socket
import socketserver
import sys
import threading


def pump(src, dst):
    try:
        while True:
            data = src.recv(65536)
            if not data:
                break
            dst.sendall(data)
    except OSError:
        pass
    finally:
        try:
            dst.shutdown(socket.SHUT_WR)
        except OSError:
            pass


class Handler(socketserver.BaseRequestHandler):
    def handle(self):
        up = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        try:
            up.connect(self.server.target)
        except OSError:
            up.close()
            return
        t = threading.Thread(target=pump, args=(up, self.request), daemon=True)
        t.start()
        pump(self.request, up)
        t.join()
        up.close()


class Server(socketserver.ThreadingTCPServer):
    daemon_threads = True
    allow_reuse_address = True


if __name__ == "__main__":
    server = Server(("127.0.0.1", int(sys.argv[2])), Handler)
    server.target = sys.argv[1]
    server.serve_forever()
'''
