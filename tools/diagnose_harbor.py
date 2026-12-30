"""Local diagnostics for the four public Harbor fixtures, never a conformance proof."""

import argparse
import contextlib
import io
import json
import os
from pathlib import Path
import re
import runpy
import subprocess
import sys
from unittest.mock import patch


ADAPTER = Path(__file__).resolve().parents[1] / "adapters/harbor"
sys.path.insert(0, str(ADAPTER))
from docker_upload import upload_private  # noqa: E402
import verifier_policy as policy  # noqa: E402

SOURCE = ADAPTER / "testdata/upstream"
TASKS = ("hello-workdir", "hello-user", "environment-env-single", "secure-python-worker")


def docker(*args):
    result = subprocess.run(["docker", *args], capture_output=True, text=True, timeout=30)
    if result.returncode:
        raise RuntimeError(f"docker {args[0]}: {result.stderr.strip()[-1500:]}")
    return result.stdout.strip()


def verify_lock(approved):
    raw = (SOURCE / "images.lock.json").read_bytes()
    if raw != approved.read_bytes():
        raise ValueError("image lock differs from previous acceptance")
    images = json.loads(raw)["images"]
    if set(images) != set(TASKS) or {p.parent.name for p in SOURCE.glob("*/task.toml")} != set(TASKS):
        raise ValueError("expected exactly the four public Harbor fixtures")
    for task, entry in images.items():
        for prefix in (("", "verifier_") if task == "secure-python-worker" else ("",)):
            image = entry[prefix + "image_id"]
            if not re.fullmatch(r"sha256:[0-9a-f]{64}", image):
                raise ValueError(f"missing pin: {task} {prefix}")
            if docker("image", "inspect", "--format", "{{.Id}}", entry[prefix + "docker_image"]) != image:
                raise ValueError(f"image changed: {task} {prefix}")
    return images


def probe(out, image):
    # Same private modes, upload flags and capability set as the verifier.
    logs = out / "logs"
    (logs / "verifier").mkdir(parents=True, mode=0o700, exist_ok=True)
    tests = out / "tests"
    tests.mkdir(mode=0o700, exist_ok=True)
    (tests / "test.sh").write_text("#!/bin/sh\nexit 0\n")
    script = """id
stat -c '%u:%g mode=%a %n' /logs /logs/verifier /tests /tests/test.sh
if test -w /logs/verifier; then echo logs_writable=yes; else echo logs_writable=no; fi
if chmod u+x /tests/test.sh && /tests/test.sh; then echo script_ready=yes; else echo script_ready=no; fi"""
    cid = docker("create", "--pull=never", "--network", "none", "--cap-drop", "ALL",
                 "--security-opt", "no-new-privileges", "--cpus", "1", "--memory", "256m",
                 "--pids-limit", "64", "--workdir", "/custom-workdir", image, "/bin/sh", "-c", script)
    if not re.fullmatch(r"[0-9a-f]{64}", cid):
        raise ValueError("invalid probe container ID")
    try:
        upload_private("docker", cid, logs, "/logs")
        upload_private("docker", cid, tests, "/tests")
        report = docker("start", "-a", cid)
        print(report)
        return "logs_writable=yes" in report and "script_ready=yes" in report
    finally:
        docker("rm", "-f", cid)


def probe_worker(entry):
    image = entry["verifier_image_id"]
    wheels = entry.get("verifier_offline_build", {}).get("wheels", {})
    if wheels and wheels.get("harbor_rewardkit-0.2.4-py3-none-any.whl") != "ff715e9f921e448d5b9e607433a87c1ebb7914191c8334330eecfb99f1b15c59":
        raise RuntimeError("unreviewed RewardKit wheel in approved lock")
    print("=== RewardKit worker isolation probe ===", image, policy.CAPS)
    script = '''
import json
from importlib.metadata import version
from pathlib import Path
from rewardkit import Worker
if version("harbor-rewardkit") != "0.2.4":
    raise RuntimeError("unexpected RewardKit version")
src = Path("/app/probe.py")
src.write_text("""import os, json
from pathlib import Path
status = dict(line.split(':', 1) for line in Path('/proc/self/status').read_text().splitlines())
print(json.dumps(dict(nonroot=os.getuid()!=0 and os.getgid()!=0,
    no_caps=all(int(status[k],16)==0 for k in ('CapEff','CapPrm','CapAmb')),
    no_new_privs=int(status['NoNewPrivs'])==1, private=not os.access('/tests',os.R_OK)
    and not os.access('/logs/verifier',os.W_OK))))
""")
result = Worker().run("python3 probe.py", files=[src])
if result.returncode or json.loads(result.stdout) != dict(nonroot=True, no_caps=True, no_new_privs=True, private=True):
    raise RuntimeError("unexpected worker isolation status")
print("REWARDKIT_WORKER_ISOLATION_PASS")
'''
    caps = [arg for cap in policy.CAPS for arg in ("--cap-add", cap)]
    cid = docker("create", "--pull=never", "--network", "none", "--cap-drop", "ALL", *caps,
                 "--security-opt", "no-new-privileges", "--cpus", "1", "--memory", "512m",
                 "--pids-limit", "256", image, "python", "-I", "-c", script)
    if not re.fullmatch(r"[0-9a-f]{64}", cid):
        raise ValueError("invalid worker probe container ID")
    try:
        policy.verify_worker_container("docker", cid, image)
        report = docker("start", "-a", cid)
        if "REWARDKIT_WORKER_ISOLATION_PASS" not in report.splitlines():
            raise RuntimeError("worker probe did not complete")
        print(report)
    finally:
        docker("rm", "-f", cid)


def invoke(op, **fields):
    # Call main directly so that a CalledProcessError retains Docker's stderr.
    program = "official" if op == "oracle" else op
    request = json.dumps(dict(schema=1, op=op, **fields))
    stdout = io.StringIO()
    run = subprocess.run

    def traced(cmd, *args, **kwargs):
        result = run(cmd, *args, **kwargs)
        if isinstance(cmd, list) and Path(cmd[0]).name == "docker" and result.returncode:
            print(f"docker {cmd[1]} rc={result.returncode}: {(result.stderr or '')[-1500:]}", file=sys.stderr)
        return result

    with patch.object(sys, "stdin", io.StringIO(request)), contextlib.redirect_stdout(stdout), \
            patch.object(subprocess, "run", traced):
        runpy.run_path(str(ADAPTER / program))["main"]()
    return json.loads(stdout.getvalue())


def references(out):
    data = out / "data"
    data.mkdir(mode=0o700)
    invoke("prepare", source=str(SOURCE), dest=str(data))
    failed = []
    for task in TASKS:
        for op in ("score", "oracle"):
            name = f"{task}/{op}"
            print(f"=== {name} ===", flush=True)
            dest = out / name
            try:
                result = invoke(op, task_id=task, base=str(data / "tasks" / task / "workspace"),
                                submission=str(data / "checks" / task / "reference"),
                                private=str(data / "private" / task), output=str(dest))
                print("reference score:", result["score"])
                if result["score"] == 1:
                    continue
            except Exception as exc:
                print(type(exc).__name__, str(exc)[-1500:])
                if getattr(exc, "stderr", None):
                    print("Docker stderr:", exc.stderr[-1500:])
            failed.append(name)
            for log in dest.glob("*.log"):
                if log.is_file() and not log.is_symlink():
                    print(log.name, log.read_text(errors="replace")[-1500:])
    print("DIAGNOSTIC_ONLY failed:", failed)
    return int(bool(failed))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--approved-lock", required=True, type=Path)
    parser.add_argument("--out", required=True, type=Path)
    parser.add_argument("--allow-rewardkit-worker", action="store_true")
    args = parser.parse_args()
    if os.geteuid() == 0 or os.getenv("DOCKER_HOST") or os.getenv("DOCKER_CONTEXT"):
        parser.error("requires a non-root account and the default local Docker daemon")
    approved = args.approved_lock.resolve(strict=True)
    os.umask(0o077)
    out = args.out.resolve()
    out.mkdir(mode=0o700)
    (out / "home").mkdir(mode=0o700)
    os.chdir(ADAPTER)
    path = os.environ["PATH"]
    os.environ.clear()
    os.environ.update(PATH=path, HOME=str(out / "home"), TMPDIR=str(out), LANG="C.UTF-8",
                      HARBOR_PYTHON=sys.executable, PYTHONDONTWRITEBYTECODE="1")
    if not Path("/var/run/docker.sock").is_socket() or docker("context", "show") != "default":
        parser.error("default local Docker daemon required")
    images = verify_lock(approved)
    if args.allow_rewardkit_worker:
        if ADAPTER != out.parent / "run/adapters/harbor":
            parser.error("approval is only allowed in the isolated run_harbor_live.sh copy")
        entry = images["secure-python-worker"]
        probe_worker(entry)
        with policy.APPROVAL.open("x") as approval:
            approval.write(entry["verifier_image_id"] + "\n")
    print(f"=== private upload probe (host {os.getuid()}:{os.getgid()}) ===")
    if not probe(out, images["hello-workdir"]["image_id"]):
        print("Private upload probe failed; skipping grading")
        return 1
    return references(out)


if __name__ == "__main__":
    raise SystemExit(main())
