"""Prepare and probe solver-only bind identities for the four public Harbor fixtures."""

import argparse
import hashlib
import io
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import subprocess
import tarfile
import tempfile

from diagnose_harbor import SOURCE, docker, verify_lock
from prepare_harbor_images import STARTUP_SCRIPT_SHA256

ENTRY = "/usr/local/bin/harbor-env-test-entrypoint"


def check_entrypoint(archive):
    # Inspect the container's mode, not a docker cp destination affected by umask.
    with tarfile.open(fileobj=io.BytesIO(archive)) as tar:
        member, = tar.getmembers()
        if not member.isfile() or member.size != 152 or member.mode & ~0o777:
            raise ValueError("unexpected entrypoint metadata")
        if hashlib.sha256(tar.extractfile(member).read()).hexdigest() != STARTUP_SCRIPT_SHA256:
            raise ValueError("locked image entrypoint differs from upstream")
        print(f"{ENTRY} owner={member.uid}:{member.gid} mode={member.mode:o}")
        return (member.mode & 0o555) != 0o555


def startup_mount(image, directory):
    cid = docker("create", "--pull=never", "--network=none", image)
    if not re.fullmatch(r"[0-9a-f]{64}", cid):
        raise ValueError("invalid staging container id")
    try:
        data = subprocess.run(["docker", "cp", f"{cid}:{ENTRY}", "-"], capture_output=True,
                              timeout=30, check=True).stdout
        if not check_entrypoint(data):
            return None
    finally:
        docker("rm", "-f", cid)
    script = SOURCE / "environment-env-single/environment/entrypoint.sh"
    raw = script.read_bytes()
    if hashlib.sha256(raw).hexdigest() != STARTUP_SCRIPT_SHA256:
        raise ValueError("upstream script changed")
    path = directory / STARTUP_SCRIPT_SHA256
    with path.open("xb") as stream:
        stream.write(raw)
    path.chmod(0o500)
    print(f"Solver only: read-only identical entrypoint sha256:{path.name}")
    return path


def align_accounts(passwd: str, group: str, uid: int, gid: int) -> tuple[str, str]:
    if min(uid, gid) <= 0:
        raise ValueError("requires a non-root uid and gid")
    users = [line.split(":") for line in passwd.splitlines()]
    groups = [line.split(":") for line in group.splitlines()]
    user, = [row for row in users if row[0] == "agent"]
    primary, = [row for row in groups if row[0] == "agent"]
    if user[3] != primary[2] or min(int(user[2]), int(user[3])) <= 0:
        raise ValueError("expected agent with a private non-root primary group")
    if any(row != user and (int(row[2]) == uid or row[3] == primary[2]) for row in users):
        raise ValueError("agent uid collision or shared primary group")
    if any(row != primary and int(row[2]) == gid for row in groups):
        raise ValueError("agent gid collision")
    user[2:4] = [str(uid), str(gid)]
    primary[2] = str(gid)
    return tuple("".join(":".join(row) + "\n" for row in rows) for rows in (users, groups))


def agent_image(base, directory):
    # Never start this container. Copy only the two account databases from
    # the approved image, adjust agent's numeric identity, and seal a new ID.
    cid = docker("create", "--pull=never", "--network=none", base)
    if not re.fullmatch(r"[0-9a-f]{64}", cid):
        raise ValueError("invalid staging container id")
    try:
        paths = [directory / name for name in ("passwd", "group")]
        for path in paths:
            docker("cp", f"{cid}:/etc/{path.name}", str(path))
            if path.is_symlink() or not path.is_file():
                raise ValueError("unexpected account file type")
        originals = [p.read_text() for p in paths]
        aligned = align_accounts(*originals, os.getuid(), os.getgid())
        if tuple(originals) == aligned:
            return base
        for path, data in zip(paths, aligned):
            path.write_text(data)
            path.chmod(0o644)  # Standard image account files inside a private temp dir.
            docker("cp", str(path), f"{cid}:/etc/{path.name}")
        changes = set(docker("diff", cid).splitlines())
        if not changes or changes - {"C /etc", "C /etc/passwd", "C /etc/group"}:
            raise ValueError(f"unexpected solver image delta: {sorted(changes)}")
        tag = f"local/hb-accept-agent-{os.getuid()}:{secrets.token_hex(8)}"
        image = docker("commit", cid, tag)
        if not re.fullmatch(r"sha256:[0-9a-f]{64}", image) or docker("image", "inspect", "--format", "{{.Id}}", tag) != image:
            raise ValueError("failed to pin derived solver image")
        print(f"Derived solver only: {tag} {image} from {base}; delta={sorted(changes)}")
        return image
    finally:
        docker("rm", "-f", cid)


def probe(image, user, directory, *, expected=None, startup=False, mount=None):
    # The parent is private; only the two disposable probe directories are mounted.
    script = '''set -eu
printf 'uid=%s gid=%s ' "$(id -u)" "$(id -g)"
if test -x /hb/bin/hb-host && test -w /work; then echo bind=ok; else echo bind=denied; fi
if test -n "$1"; then
    test "$(id -u):$(id -g)" = "$1"
    if test "$2" = agent; then test "$(whoami)" = agent; fi
    test -x /hb/bin/hb-host
    if test -n "${HARBOR_STARTUP_ENV_TEST:-}"; then
        test "$(cat /tmp/harbor-startup-env)" = single-container-injected
    fi
    echo ok > /work/probe
fi'''
    args = ["--entrypoint", "/bin/sh", image]
    if startup:
        args = ["--env", "HARBOR_STARTUP_ENV_TEST=single-container-injected",
                "--tmpfs=/tmp:rw,nosuid,nodev,mode=1777,size=64m", "--entrypoint", ENTRY, image, "/bin/sh"]
        if mount:
            args[:0] = ["--mount", f"type=bind,src={mount},dst={ENTRY},readonly"]
    (directory / "work/probe").unlink(missing_ok=True)
    report = docker("run", "--rm", "--pull=never", "--network=none", "--read-only", "--cap-drop=ALL",
                    "--security-opt=no-new-privileges", "--cpus=1", "--memory=256m", "--pids-limit=64",
                    "--user", user, "--workdir", "/work",
                    "--mount", f"type=bind,src={directory}/bin,dst=/hb/bin,readonly",
                    "--mount", f"type=bind,src={directory}/work,dst=/work", *args, "-c", script, "probe", expected or "", user)
    print(f"{image[:19]} user={user} {report}")
    if expected and ("bind=ok" not in report or (directory / "work/probe").read_text() != "ok\n"):
        raise RuntimeError("solver bind probe failed")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--approved-lock", type=Path, required=True)
    parser.add_argument("--host-bin", type=Path, required=True)
    parser.add_argument("--out", type=Path, required=True)
    parser.add_argument("--align-solver-user", action="store_true", required=True)
    args = parser.parse_args()
    if min(os.getuid(), os.getgid()) == 0 or os.getenv("DOCKER_HOST") or os.getenv("DOCKER_CONTEXT") or docker("context", "show") != "default":
        parser.error("requires non-root local Docker")
    os.umask(0o077)
    images = verify_lock(args.approved_lock)
    owner = f"{os.getuid()}:{os.getgid()}"
    base = images["hello-user"]["image_id"]
    startup = images["environment-env-single"]["image_id"]
    mount = startup_mount(startup, args.out.parent)
    with tempfile.TemporaryDirectory(dir=args.out.parent) as tmp:
        directory = Path(tmp)
        (directory / "bin").mkdir(mode=0o700)
        (directory / "work").mkdir(mode=0o700)
        binary = directory / "bin/hb-host"
        shutil.copyfile(args.host_bin, binary)
        binary.chmod(0o700)
        print(f"=== Original solver bind probe (host {owner}) ===")
        probe(images["hello-workdir"]["image_id"], "1000:1000", directory)
        probe(base, "agent", directory)
        aligned = agent_image(base, directory)
        print("=== Planned solver bind probe ===")
        for task, pin in images.items():
            if task == "hello-user":
                probe(aligned, "agent", directory, expected=owner)
            else:
                probe(pin["image_id"], owner, directory, expected=owner,
                      startup=task == "environment-env-single", mount=mount)
    with args.out.open("x") as stream:
        json.dump(dict(base_image=base, solver_image=aligned, owner=owner,
                       startup_image=startup if mount else ""), stream, indent=2)
    print("HARBOR_SOLVER_BIND_PASS")


if __name__ == "__main__":
    main()
