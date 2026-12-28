"""Shared CVDP scenario scripts aligned with Go hb-host (network=none + native /code layout)."""

COMMON_PY = '''#!/usr/bin/env python3
"""Shared host helpers for CVDP offline Docker scenario commands."""
from __future__ import annotations

import json
import os
import re
import shutil
import stat
import subprocess
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
HOST_ENV_ALLOW = ("PATH", "HOME", "USER", "LANG", "LC_ALL", "TERM", "TMPDIR", "DOCKER_HOST",
                  "DOCKER_CONFIG", "VIRTUAL_ENV")
_PROXY = re.compile(r"(?i)^.*_proxy$")


def die(msg: str, code: int = 2):
    sys.stderr.write(f"cvdp scenario: {msg}\\n")
    sys.exit(code)


def site() -> dict:
    p = HERE / "site.json"
    if not p.is_file():
        die(f"{p} is missing")
    return json.loads(p.read_text(encoding="utf-8"))


def need(name: str) -> str:
    v = os.environ.get(name)
    if not v:
        die(f"{name} is not set")
    return v


def task_root(s: dict, task: str) -> Path:
    d = Path(s["tasks_root"]) / task
    if not (d / "verifier/plan.json").is_file() or not (d / "public/instruction.md").is_file():
        die(f"materialized task {task!r} missing under {s['tasks_root']}")
    return d


def host_env(extra: dict | None = None) -> dict:
    env = {k: v for k, v in os.environ.items() if k in HOST_ENV_ALLOW and not _PROXY.match(k)}
    env.update(extra or {})
    return env


def copy_regular_tree(src: Path, dst: Path) -> None:
    if not src.exists() or src.is_symlink():
        return
    mode = src.lstat().st_mode
    if stat.S_ISDIR(mode):
        dst.mkdir(parents=True, exist_ok=True)
        for child in src.iterdir():
            copy_regular_tree(child, dst / child.name)
    elif stat.S_ISREG(mode):
        dst.parent.mkdir(parents=True, exist_ok=True)
        shutil.copyfile(src, dst)


def chown_back(s: dict, path: Path) -> None:
    if not Path(path).exists():
        return
    try:
        subprocess.run(
            ["docker", "run", "--rm", "--network", "none", "--entrypoint", "sh",
             "-v", f"{Path(path).resolve()}:/x", s["sim_image"], "-c",
             f"chown -R {os.getuid()}:{os.getgid()} /x; chmod -R u+rwX /x"],
            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL, timeout=120, env=host_env(),
        )
    except (OSError, subprocess.TimeoutExpired):
        pass


def sanitize_for_seal(root: Path) -> dict:
    """Ensure directory contains only directories and single-link regular files for Go seal()."""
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
            if stat.S_ISDIR(st.st_mode):
                try:
                    os.chmod(p, 0o700)
                except OSError:
                    pass
                _walk(p)
            elif stat.S_ISREG(st.st_mode):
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
                        tmp_p.unlink(missing_ok=True)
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
        ids = subprocess.run(
            ["docker", "ps", "-aq", "--filter", f"label={label}"],
            capture_output=True, text=True, timeout=30, env=host_env(),
        ).stdout.split()
        if ids:
            subprocess.run(["docker", "rm", "-f", *ids], stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, timeout=60, env=host_env())
    except (OSError, subprocess.TimeoutExpired):
        pass


if __name__ == "__main__" and sys.argv[1:2] == ["cleanup"]:
    import time
    time.sleep(5)
    remove_containers(sys.argv[2])
    chown_back(site(), Path(sys.argv[3]))
'''


SCORE_PY = '''#!/usr/bin/env python3
"""Official CVDP scoring via isolated --network none Docker verifier containers."""
import json
import os
import re
import shutil
import stat
import subprocess
import sys
from pathlib import Path
from uuid import uuid4

import common as c

PUBLIC = ("verify/metrics.json", "verify/summary.log")
COCOTB_SUMMARY_RE = re.compile(r"TESTS=(\\d+)\\s+PASS=(\\d+)\\s+FAIL=(\\d+)\\s+SKIP=(\\d+)")
PYTEST_PASS_RE = re.compile(r"(\\d+)\\s+passed")
PYTEST_FAIL_RE = re.compile(r"(\\d+)\\s+(?:failed|error)")
COMPILE_ERR_RE = re.compile(
    r"(?:syntax error|Error-\\[|%Error|elaboration failed|iverilog.*failed|CalledProcessError.*iverilog|CalledProcessError.*verilator)",
    re.IGNORECASE,
)
TEST_FAIL_BANNER_RE = re.compile(r"\\bTESTS?\\s+FAILED\\b(?!\\s*[:=]\\s*0\\b)", re.IGNORECASE)
ZERO_TEST_FAIL_RE = re.compile(r"\\b(?:0|no|zero)\\s+tests?\\s+failed\\b", re.IGNORECASE)
COCOTB_FAIL_SUMMARY_RE = re.compile(r"TESTS=\\d+\\s+PASS=\\d+\\s+FAIL=[1-9]\\d*\\s+SKIP=\\d+")
PYTEST_FAIL_SUMMARY_RE = re.compile(r"^=+.*\\b[1-9]\\d*\\s+(?:failed|errors?)\\b.*=+\\s*$")
IVERILOG_ERR_LINE_RE = re.compile(
    r"^(?:[^\\n]+:\\d+:\\s*(?:syntax\\s+error\\b|error:(?!\\s*0\\b)).*|I\\s+give\\s+up\\.\\s*|"
    r".*\\b(?:\\d+\\s+error\\(s\\)\\s+during\\s+elaboration|elaboration\\s+failed|Unable\\s+to\\s+open\\s+input\\s+file)\\b.*)$",
    re.IGNORECASE,
)
HARD_SIM_FAIL_LINE_RE = re.compile(
    r"^\\s*(?:%Error(?:-|\\b).*|\\*\\*\\s*Fatal\\b.*|ASSERT(?:ION)?\\s+FAIL(?:ED|URE)?\\b.*)$"
)
GENERIC_SV_ERROR_LINE_RE = re.compile(
    r"^\\s*(?:ERROR:\\s+(?!0\\b)\\S+.*|\\*\\*\\s*Error\\b.*)$"
)


def detect_log_failure_banner(raw: str) -> str | None:
    lines = [ln.strip() for ln in raw.splitlines() if ln.strip()]
    for ln in lines:
        scrubbed = ZERO_TEST_FAIL_RE.sub("", ln)
        if TEST_FAIL_BANNER_RE.search(scrubbed):
            return redact_log(ln, max_chars=240)
    coco = COCOTB_SUMMARY_RE.findall(raw)
    authoritative_cocotb_pass = (
        bool(coco)
        and sum(int(m[1]) for m in coco) > 0
        and all(int(m[2]) == 0 for m in coco)
    )
    ordered_rxs = [
        COCOTB_FAIL_SUMMARY_RE,
        PYTEST_FAIL_SUMMARY_RE,
        IVERILOG_ERR_LINE_RE,
        HARD_SIM_FAIL_LINE_RE,
    ]
    if not authoritative_cocotb_pass:
        ordered_rxs.append(GENERIC_SV_ERROR_LINE_RE)
    for rx in ordered_rxs:
        for ln in lines:
            if rx.search(ln):
                return redact_log(ln, max_chars=240)
    return None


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


def redact_log(raw: str, max_chars: int = 12000) -> str:
    kept = []
    for line in raw.splitlines():
        s = line.lstrip()
        if s.startswith(">") and "/src/" in line:
            continue
        if re.match(r"^>+\\s+", s):
            continue
        kept.append(line.replace("/src/", "<verifier>/"))
    out = "\\n".join(kept)
    return out[-max_chars:] if len(out) > max_chars else out


def resolve_submission_code(product: Path) -> tuple[Path | None, bool]:
    if product.absolute() != product.resolve() or product.is_symlink():
        c.die("product directory must not be a symbolic link")
    for cand in (product / "submission/code", product / "code"):
        if cand.is_symlink():
            c.die("submission must not be a symbolic link")
        if cand.is_dir():
            has_files = any(p.is_file() for p in cand.rglob("*") if not p.is_symlink())
            return (cand if has_files else None), not has_files
    direct_files = [
        p for p in product.iterdir()
        if p.name not in ("meta.json", "hb", "logs", "submission") and not p.is_symlink()
    ] if product.is_dir() else []
    if direct_files:
        return product, False
    return None, True


def main():
    s = c.site()
    task = c.need("HB_TASK")
    product, out = Path(c.need("HB_PRODUCT")), Path(c.need("HB_OUT"))
    troot = c.task_root(s, task)
    private = os.environ.get("HB_PRIVATE_SCORE")
    root = out if private is None else Path(private)
    if private is not None:
        if (root != root.resolve() or not root.is_dir() or any(root.iterdir())
                or any(root.is_relative_to(p.resolve()) or p.resolve().is_relative_to(root)
                       for p in (product, out))):
            c.die("private score directory must be fresh, absolute and separate")

    sub_code, missing_sub = resolve_submission_code(product)
    verify_dir = root / "verify"
    verify_dir.mkdir(parents=True, exist_ok=True)
    if missing_sub:
        metrics = {
            "task_id": task, "score": 0.0, "strict_functional_score": 0.0,
            "log_failure_banner": None, "compile_ok": 0,
            "passed_tests": 0, "total_tests": 0, "test_pass_rate": 0.0,
            "services_passed": 0, "services_total": 0,
            "failure_kind": "missing_submission", "status": "ok", "evaluation_error": False,
        }
        (verify_dir / "metrics.json").write_text(json.dumps(metrics, indent=2) + "\\n", encoding="utf-8")
        (verify_dir / "summary.log").write_text("No submission files found.\\n", encoding="utf-8")
        if private is not None:
            project(root, out)
        sys.exit(0)

    plan = json.loads((troot / "verifier/plan.json").read_text(encoding="utf-8"))
    services = plan["services"]
    is_heavy = bool(plan.get("heavy"))
    work_code = root / "work/code"
    work_rundir = root / "work/rundir"
    if is_heavy:
        work_code.mkdir(parents=True, exist_ok=True)
    else:
        for std in ("docs", "rtl", "verif", "rundir", "src"):
            (work_code / std).mkdir(parents=True, exist_ok=True)
    (work_rundir / "harness").mkdir(parents=True, exist_ok=True)
    c.copy_regular_tree(sub_code, work_code)
    if is_heavy:
        # Official AgenticRepository mounts /rundir cleanly from harness rundir;
        # never mix solver build clutter under sub_code/rundir into /rundir or /code/rundir.
        if (work_code / "rundir").exists():
            shutil.rmtree(work_code / "rundir")
        (work_code / "rundir").mkdir(parents=True, exist_ok=True)
        if (troot / "public/code/rundir").is_dir():
            c.copy_regular_tree(troot / "public/code/rundir", work_code / "rundir")
    if (troot / "verifier/rundir").is_dir():
        c.copy_regular_tree(troot / "verifier/rundir", work_rundir)

    src_dir = (troot / "verifier/src").resolve(strict=True)
    uid_gid = f"{os.getuid()}:{os.getgid()}"
    per_timeout = max(30, int(s.get("score_seconds", 180)) - 15)
    svc_passed = 0
    timed_out = False
    tool_error = False
    combined_logs = []

    for svc in services:
        cname = f"hb-cvdp-score-{uuid4().hex[:14]}"
        wdir = "/rundir" if is_heavy else (svc.get("workdir") or "/code/rundir")
        home_dir = "/rundir" if (is_heavy or wdir == "/rundir") else "/code/rundir"
        argv = [
            "docker", "run", "--rm", "--init", "--name", cname,
            "--network", "none", "--user", uid_gid,
            "--cpus", str(s["verify_cpus"]), "--memory", str(s["verify_memory"]),
            "--label", f"hb.score={cname}",
            "--mount", f"type=bind,src={work_code.resolve()},dst=/code",
            "--mount", f"type=bind,src={work_rundir.resolve()},dst=/rundir",
            "--mount", f"type=bind,src={src_dir},dst=/src,readonly",
        ]
        if not is_heavy:
            argv += ["--mount", f"type=bind,src={src_dir},dst=/code/src,readonly"]
        argv += [
            "-w", wdir,
            "-e", f"HOME={home_dir}",
            "-e", f"XDG_CACHE_HOME={home_dir}/.cache",
            "-e", "PATH=/venv/bin:/usr/local/bin:/usr/bin:/bin",
        ]
        for k, v in (svc.get("environment") or {}).items():
            argv += ["-e", f"{k}={v}"]
        argv += [s["sim_image"], *svc["argv"]]
        try:
            res = subprocess.run(
                argv, stdin=subprocess.DEVNULL, capture_output=True,
                text=True, errors="replace", timeout=per_timeout, env=c.host_env(),
            )
            rc = res.returncode
            out_txt = (res.stdout or "") + "\\n" + (res.stderr or "")
            if rc in (125, 126, 127):
                tool_error = True
        except subprocess.TimeoutExpired as exc:
            subprocess.run(["docker", "rm", "-f", cname], stdout=subprocess.DEVNULL,
                           stderr=subprocess.DEVNULL, env=c.host_env())
            rc = 124
            timed_out = True
            out_txt = ((exc.stdout or b"").decode("utf-8", "replace")
                       + "\\nTIMEOUT after " + str(per_timeout) + "s\\n")
        combined_logs.append(f"=== service: {svc['name']} (rc={rc}) ===\\n{out_txt}")
        if rc == 0:
            svc_passed += 1

    c.chown_back(s, root)
    full_log = "\\n".join(combined_logs)
    coco = COCOTB_SUMMARY_RE.findall(full_log)
    if coco:
        total_t = sum(int(m[0]) for m in coco)
        pass_t = sum(int(m[1]) for m in coco)
    else:
        pass_t = sum(int(x) for x in PYTEST_PASS_RE.findall(full_log))
        fail_t = sum(int(x) for x in PYTEST_FAIL_RE.findall(full_log))
        total_t = pass_t + fail_t

    all_ok = (svc_passed == len(services)) and len(services) > 0 and not timed_out and not tool_error
    compile_failed = bool(COMPILE_ERR_RE.search(full_log)) and total_t == 0 and not all_ok
    if all_ok:
        fkind = "none"
        if total_t == 0:
            total_t = pass_t = len(services)
    elif timed_out:
        fkind = "verifier_timeout"
    elif compile_failed:
        fkind = "compile_error"
    else:
        fkind = "assertion_or_sim_failure"

    log_failure_banner = detect_log_failure_banner(full_log)
    strict_functional_score = 1.0 if (all_ok and log_failure_banner is None) else 0.0

    metrics = {
        "task_id": task,
        "score": 1.0 if all_ok else 0.0,
        "strict_functional_score": strict_functional_score,
        "log_failure_banner": log_failure_banner,
        "compile_ok": 0 if compile_failed else 1,
        "passed_tests": pass_t,
        "total_tests": total_t,
        "test_pass_rate": round(pass_t / total_t, 4) if total_t > 0 else (1.0 if all_ok else 0.0),
        "services_passed": svc_passed,
        "services_total": len(services),
        "failure_kind": fkind,
        "status": "tool_error" if tool_error else "ok",
        "evaluation_error": bool(tool_error),
    }
    (verify_dir / "metrics.json").write_text(json.dumps(metrics, indent=2) + "\\n", encoding="utf-8")
    (verify_dir / "summary.log").write_text(redact_log(full_log) + "\\n", encoding="utf-8")
    c.sanitize_for_seal(root)
    if private is not None:
        project(root, out)
        c.sanitize_for_seal(out)
    sys.exit(3 if tool_error else 0)


if __name__ == "__main__":
    main()
'''


ENTER_PY = '''#!/usr/bin/env python3
"""Offline CVDP enter command; mounts host static hb-host ro when enterProbe runs --version."""
import os
import signal
import subprocess
import sys
import tempfile
from pathlib import Path

import common as c

s = c.site()
task, work = c.need("HB_TASK"), Path(c.need("HB_WORK")).resolve()
command = sys.argv[1:]
if not command:
    c.die("enter: no command given")
troot = c.task_root(s, task)
name = f"hb-cvdp-enter-{os.getpid()}"
uid_gid = f"{os.getuid()}:{os.getgid()}"

with tempfile.TemporaryDirectory(prefix="hb-cvdp-enter-code-") as tmp_code:
    code_dir = Path(tmp_code) / "code"
    c.copy_regular_tree(troot / "public/code", code_dir)
    code_dir.mkdir(parents=True, exist_ok=True)
    argv = [
        "docker", "run", "--rm", "--init", "--name", name, "--network", "none",
        "--user", uid_gid, "--label", f"hb.enter={name}",
        "--cpus", str(s["solver_cpus"]), "--memory", str(s["solver_memory"]),
        "--mount", f"type=bind,src={code_dir},dst=/code",
        "--mount", f"type=bind,src={work},dst=/workspace/hb",
        "-w", "/workspace/hb",
        "-e", "HOME=/workspace/hb",
        "-e", "PATH=/venv/bin:/usr/local/bin:/usr/bin:/bin",
    ]
    hb_host = s.get("hb_host")
    if hb_host and Path(hb_host).is_file() and Path(command[0]).exists() and Path(command[0]).resolve() == Path(hb_host).resolve():
        argv += ["--mount", f"type=bind,src={Path(hb_host).resolve()},dst={command[0]},readonly"]
    argv += [s["agent_image"], *command]
    proc = subprocess.Popen(argv, stdin=subprocess.DEVNULL, env=c.host_env())

    def stop(_signum, _frame):
        subprocess.Popen(["docker", "rm", "-f", name], stdin=subprocess.DEVNULL,
                         stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                         start_new_session=True, env=c.host_env())

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    rc = proc.wait()
c.chown_back(s, work)
sys.exit(rc)
'''

ISOLATION_PY = '''"""Host-side Docker isolation gate for CVDP solver containers (network_none, ro mounts)."""
import json
from pathlib import Path
import subprocess


def assess(info: dict, expected_ro: dict[str, Path], expected_rw: dict[str, Path]) -> dict:
    mounts = info.get("Mounts") or []
    seen = {m["Destination"]: m for m in mounts}
    ro_ok = all(
        dst in seen and seen[dst]["Type"] == "bind" and seen[dst]["RW"] is False
        and Path(seen[dst]["Source"]).resolve() == src.resolve()
        for dst, src in expected_ro.items()
    )
    rw_ok = all(
        dst in seen and seen[dst]["Type"] == "bind" and seen[dst]["RW"] is True
        and Path(seen[dst]["Source"]).resolve() == src.resolve()
        for dst, src in expected_rw.items()
    )
    allowed = set(expected_ro) | set(expected_rw)
    only_expected = all(m["Destination"] in allowed and m["Type"] == "bind" for m in mounts)
    hcfg = info.get("HostConfig") or {}
    return {
        "network_none": hcfg.get("NetworkMode") == "none",
        "not_privileged": hcfg.get("Privileged") is False,
        "required_mounts_readonly": ro_ok and rw_ok,
        "only_expected_mounts": only_expected,
    }


def audit_container(cname: str, expected_ro: dict[str, Path], expected_rw: dict[str, Path],
                    out_file: Path, env: dict) -> dict:
    raw = subprocess.check_output(["docker", "inspect", cname], text=True, timeout=15, env=env)
    info, = json.loads(raw)
    checks = assess(info, expected_ro, expected_rw)
    out_file.parent.mkdir(parents=True, exist_ok=True)
    out_file.write_text(json.dumps(checks, indent=2) + "\\n", encoding="utf-8")
    if not all(checks.values()):
        raise RuntimeError(f"live solver isolation check failed: {checks}")
    return checks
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
