#!/usr/bin/env python3
"""Stateful offline fake Docker CLI shim for Harbor adapter conformance & security tests.

Implements `docker image inspect`, `docker create`, `docker cp`, `docker start -a`,
`docker inspect`, and `docker rm -f` using isolated Linux user/mount/network namespaces
(`unshare -Urmn` + `chroot`) and enforces mid-grading `0700`/`0600` (`mode & 0o077 == 0`)
permissions across all grader scratch directories.
"""
from __future__ import annotations

import sys

sys.dont_write_bytecode = True

import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import re
import secrets
import shlex
import shutil
import stat
import subprocess
import tarfile

os.umask(0o077)

TESTDATA_DIR = Path(__file__).resolve().parent
DEFAULT_PATH = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

REWARDKIT_RUNNER_PY = """import importlib.util, json, os, shutil, subprocess, sys, tempfile
from pathlib import Path

class WorkerError(RuntimeError):
    pass

class Worker:
    def run(self, cmd: str, *, files=(), stdin: bytes = b"", timeout: int = 10):
        with tempfile.TemporaryDirectory() as td:
            tpath = Path(td)
            for f in files:
                fp = Path(f)
                if not fp.is_file():
                    raise WorkerError(f"missing worker input file: {fp}")
                shutil.copyfile(fp, tpath / fp.name)
            try:
                return subprocess.run(
                    ["/bin/sh", "-c", cmd],
                    cwd=str(tpath),
                    input=stdin,
                    capture_output=True,
                    timeout=timeout,
                    env={"PATH": "/usr/bin:/bin", "HOME": str(tpath), "TMPDIR": str(tpath)},
                    check=False,
                )
            except subprocess.TimeoutExpired as exc:
                raise WorkerError(f"worker timed out: {exc}") from exc

_CRITERIA = []
def criterion(fn):
    _CRITERIA.append(fn)
    return fn

def _main(argv):
    tests_dir = Path(argv[0])
    ws = Path("/app")
    if "--workspace" in argv:
        ws = Path(argv[argv.index("--workspace") + 1])
    mod_file = tests_dir / "check.py"
    sys.modules["rewardkit"] = sys.modules[__name__]
    spec = importlib.util.spec_from_file_location("rk_check", mod_file)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    if not _CRITERIA:
        raise RuntimeError("no @criterion functions registered")
    passed = sum(1 for fn in _CRITERIA if bool(fn(ws)))
    reward = round(passed / len(_CRITERIA), 6)
    logs = Path("/logs/verifier")
    logs.mkdir(parents=True, exist_ok=True)
    (logs / "reward.txt").write_text(f"{reward}\\n", encoding="utf-8")
    raise SystemExit(0 if passed == len(_CRITERIA) else 1)

if __name__ == "__main__":
    _main(sys.argv[1:])
"""


def _iter_dockerfile_instructions(df_path: Path) -> list[tuple[str, str]]:
    if not df_path.is_file():
        return []
    logical_lines: list[str] = []
    buf = ""
    for raw in df_path.read_text(encoding="utf-8").splitlines():
        stripped = raw.strip()
        if not stripped or stripped.startswith("#"):
            if not buf:
                continue
        if raw.rstrip().endswith("\\"):
            buf += raw.rstrip()[:-1] + " "
            continue
        buf += raw
        logical_lines.append(buf.strip())
        buf = ""
    if buf.strip():
        logical_lines.append(buf.strip())
    out: list[tuple[str, str]] = []
    for line in logical_lines:
        if not line or line.startswith("#"):
            continue
        parts = line.split(None, 1)
        if len(parts) == 2:
            out.append((parts[0].upper(), parts[1].strip()))
    return out


def _parse_cmd_or_ep(raw: str) -> list[str]:
    if raw.startswith("["):
        parsed = json.loads(raw)
        if isinstance(parsed, list):
            return [str(x) for x in parsed]
    return ["/bin/sh", "-c", raw]


def _build_image_spec(
    image_id: str,
    docker_image: str,
    platform: str,
    df_path: Path | None,
) -> dict[str, object]:
    workdir = ""
    user = ""
    entrypoint: list[str] = []
    cmd: list[str] = []
    env: dict[str, str] = {"PATH": DEFAULT_PATH}
    seed_dirs: list[str] = []
    seed_files: list[list[str]] = []
    has_rewardkit = False

    if df_path and df_path.is_file():
        ctx_dir = df_path.parent
        for instr, val in _iter_dockerfile_instructions(df_path):
            if instr == "FROM":
                workdir, user, entrypoint, cmd = "", "", [], []
                env = {"PATH": DEFAULT_PATH}
                seed_dirs, seed_files, has_rewardkit = [], [], False
            elif instr == "WORKDIR":
                if val.startswith("/"):
                    workdir = str(PurePosixPath(val))
                else:
                    workdir = str(PurePosixPath(workdir or "/") / val)
                seed_dirs.append(workdir)
            elif instr == "USER":
                user = val.strip()
            elif instr == "ENTRYPOINT":
                entrypoint = _parse_cmd_or_ep(val)
            elif instr == "CMD":
                cmd = _parse_cmd_or_ep(val)
            elif instr == "ENV":
                if "=" in val:
                    for tok in shlex.split(val):
                        if "=" in tok:
                            k, v = tok.split("=", 1)
                            env[k] = v
                else:
                    parts = val.split(None, 1)
                    if len(parts) == 2:
                        env[parts[0]] = parts[1]
            elif instr == "COPY":
                toks = [t for t in shlex.split(val) if not t.startswith("--")]
                if len(toks) >= 2:
                    dst_raw = toks[-1]
                    srcs = toks[:-1]
                    dst_base = dst_raw if dst_raw.startswith("/") else str(PurePosixPath(workdir or "/") / dst_raw)
                    multi = len(srcs) > 1 or dst_raw.endswith("/")
                    for s in srcs:
                        sp = (ctx_dir / s).resolve()
                        if sp.is_file():
                            target = str(PurePosixPath(dst_base) / sp.name) if multi else str(PurePosixPath(dst_base))
                            seed_files.append([str(sp), target])
            elif instr == "RUN":
                if "harbor-rewardkit" in val or "rewardkit" in val:
                    has_rewardkit = True
                for m in re.finditer(r"mkdir\s+-p\s+([^\s;&|]+)", val):
                    d = m.group(1).strip("'\"")
                    if d.startswith("/"):
                        seed_dirs.append(str(PurePosixPath(d)))

    return {
        "Id": image_id,
        "RepoTags": [docker_image] if docker_image else [],
        "Platform": platform or "linux/amd64",
        "Config": {
            "WorkingDir": workdir,
            "User": user,
            "Entrypoint": entrypoint,
            "Cmd": cmd,
            "Env": [f"{k}={v}" for k, v in env.items()],
            "Image": image_id,
        },
        "_seed_dirs": seed_dirs,
        "_seed_files": seed_files,
        "_has_rewardkit": has_rewardkit,
    }


def _load_image_catalog() -> dict[str, dict[str, object]]:
    catalog: dict[str, dict[str, object]] = {}
    lock_dirs: list[Path] = []
    extra_dirs = os.environ.get("FAKE_DOCKER_LOCK_DIRS", "").strip()
    if extra_dirs:
        for raw in extra_dirs.split(":"):
            if raw.strip():
                lock_dirs.append(Path(raw.strip()))
    lock_dirs.extend([TESTDATA_DIR / "upstream", TESTDATA_DIR / "hello-container"])

    for ldir in lock_dirs:
        lock_file = ldir / "images.lock.json"
        if not lock_file.is_file():
            continue
        doc = json.loads(lock_file.read_text(encoding="utf-8"))
        images = doc.get("images") if isinstance(doc, dict) else None
        if not isinstance(images, dict):
            continue
        for task_name, entry in images.items():
            if not isinstance(entry, dict):
                continue
            tdir = ldir if (ldir / "task.toml").is_file() else (ldir / task_name)
            env_df = tdir / "environment" / "Dockerfile"
            img_id = str(entry.get("image_id") or "")
            img_tag = str(entry.get("docker_image") or "")
            plat = str(entry.get("platform") or "linux/amd64")
            if img_id:
                spec = _build_image_spec(img_id, img_tag, plat, env_df if env_df.is_file() else None)
                catalog[img_id] = spec
                if img_tag:
                    catalog[img_tag] = spec
            ver_id = str(entry.get("verifier_image_id") or "")
            ver_tag = str(entry.get("verifier_docker_image") or "")
            ver_plat = str(entry.get("verifier_platform") or plat)
            ver_df = tdir / "tests" / "Dockerfile"
            if ver_id:
                vspec = _build_image_spec(ver_id, ver_tag, ver_plat, ver_df if ver_df.is_file() else None)
                catalog[ver_id] = vspec
                if ver_tag:
                    catalog[ver_tag] = vspec

    custom_file = os.environ.get("FAKE_DOCKER_IMAGES_FILE", "").strip()
    if custom_file and Path(custom_file).is_file():
        cdoc = json.loads(Path(custom_file).read_text(encoding="utf-8"))
        if isinstance(cdoc, dict):
            for k, v in cdoc.items():
                if isinstance(v, dict):
                    catalog[k] = v
    return catalog


def _state_root() -> Path:
    raw = os.environ.get("FAKE_DOCKER_STATE_DIR", "").strip()
    root = Path(raw) if raw else Path(f"/tmp/hbfakedocker-uid{os.getuid()}")
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    os.chmod(root, 0o700)
    (root / "containers").mkdir(mode=0o700, exist_ok=True)
    (root / "names").mkdir(mode=0o700, exist_ok=True)
    return root


def _record_and_check_tree(root: Path, op: str, records: list[dict[str, object]], violations: list[str]) -> None:
    if not root.exists() and not root.is_symlink():
        return
    uid = os.getuid()
    targets = [root]
    if root.is_dir() and not root.is_symlink():
        for cur, dirs, files in os.walk(root, followlinks=False):
            for name in [*dirs, *files]:
                targets.append(Path(cur) / name)
    for p in targets:
        try:
            st = os.lstat(p)
        except FileNotFoundError:
            continue
        if st.st_uid != uid:
            continue
        imode = stat.S_IMODE(st.st_mode)
        bad_bits = imode & 0o077
        records.append({
            "op": op,
            "path": str(p),
            "mode": oct(imode),
            "group_other_bits": bad_bits,
            "is_dir": stat.S_ISDIR(st.st_mode),
        })
        if bad_bits != 0:
            violations.append(f"{p} mode={oct(imode)}")


def _audit_scratch_permissions(op: str, extra_host_path: Path | None = None) -> None:
    uid = os.getuid()
    roots: list[Path] = []
    env_scratch = os.environ.get("HB_GRADER_SCRATCH", "").strip()
    if env_scratch:
        roots.append(Path(env_scratch))
    else:
        default_scratch = Path(os.environ.get("TMPDIR") or "/tmp") / f"hbharbor-uid{uid}"
        if default_scratch.exists():
            roots.append(default_scratch)
    if extra_host_path is not None:
        resolved_str = str(extra_host_path)
        if "/hbharbor" in resolved_str or (env_scratch and resolved_str.startswith(env_scratch)):
            roots.append(extra_host_path)
            parent = extra_host_path.parent
            if "/hbharbor" in str(parent):
                roots.append(parent)

    seen: set[str] = set()
    records: list[dict[str, object]] = []
    violations: list[str] = []
    for r in roots:
        key = str(r)
        if key not in seen:
            seen.add(key)
            _record_and_check_tree(r, op, records, violations)

    audit_log = os.environ.get("FAKE_DOCKER_AUDIT_LOG", "").strip()
    if audit_log and records:
        lp = Path(audit_log)
        lp.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        with lp.open("a", encoding="utf-8") as fh:
            for rec in records:
                fh.write(json.dumps(rec, separators=(",", ":")) + "\n")

    if violations and os.environ.get("FAKE_DOCKER_SKIP_PERM_ASSERT") != "1":
        sys.stderr.write(f"FAKE_DOCKER_PERM_VIOLATION ({op}): {'; '.join(violations[:5])}\n")
        raise SystemExit(97)


def _resolve_container_dir(ref: str) -> Path:
    sroot = _state_root()
    direct = sroot / "containers" / ref
    if direct.is_dir():
        return direct
    name_file = sroot / "names" / ref
    if name_file.is_file():
        cid = name_file.read_text(encoding="utf-8").strip()
        cand = sroot / "containers" / cid
        if cand.is_dir():
            return cand
    sys.stderr.write(f"Error: No such container: {ref}\n")
    raise SystemExit(1)


def _copy_into_container_tree(host_src: Path, dst_root: Path, cpath: str, copy_contents: bool) -> None:
    rel = cpath.lstrip("/")
    target = dst_root / rel if rel else dst_root
    if host_src.is_dir():
        if copy_contents:
            target.mkdir(mode=0o700, parents=True, exist_ok=True)
            for item in host_src.iterdir():
                if item.is_dir():
                    shutil.copytree(item, target / item.name, dirs_exist_ok=True)
                else:
                    shutil.copy2(item, target / item.name)
        else:
            dest = (target / host_src.name) if target.is_dir() else target
            dest.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            shutil.copytree(host_src, dest, dirs_exist_ok=True)
    else:
        if cpath.endswith("/") or target.is_dir():
            target.mkdir(mode=0o700, parents=True, exist_ok=True)
            dest_file = target / host_src.name
        else:
            target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            dest_file = target
        shutil.copy2(host_src, dest_file)


def _cmd_image_inspect(args: list[str]) -> int:
    fmt = ""
    refs: list[str] = []
    i = 0
    while i < len(args):
        if args[i] in ("-f", "--format") and i + 1 < len(args):
            fmt = args[i + 1]
            i += 2
        elif args[i].startswith("--format="):
            fmt = args[i].split("=", 1)[1]
            i += 1
        else:
            refs.append(args[i])
            i += 1
    catalog = _load_image_catalog()
    out = []
    for r in refs:
        if r not in catalog:
            sys.stderr.write(f"Error: No such image: {r}\n")
            return 1
        doc = {k: v for k, v in catalog[r].items() if not k.startswith("_")}
        out.append(doc)
    if fmt == "{{.Id}}":
        sys.stdout.write("\n".join(str(d["Id"]) for d in out) + "\n")
    else:
        sys.stdout.write(json.dumps(out, indent=2) + "\n")
    return 0


def _cmd_create(args: list[str]) -> int:
    _audit_scratch_permissions("create")
    name = ""
    platform = ""
    network = "default"
    workdir_opt: str | None = None
    user_opt: str | None = None
    entrypoint_opt: str | None = None
    env_overrides: list[str] = []
    mounts: list[dict[str, object]] = []
    cap_add: list[str] = []
    security_opts: list[str] = []

    val_flags = {"--cpus", "--memory", "--pids-limit", "--security-opt", "--cap-drop", "--pull"}
    i = 0
    while i < len(args):
        tok = args[i]
        if tok == "--":
            i += 1
            break
        if not tok.startswith("-"):
            break
        if tok == "--name" and i + 1 < len(args):
            name = args[i + 1]
            i += 2
        elif tok.startswith("--name="):
            name = tok.split("=", 1)[1]
            i += 1
        elif tok == "--platform" and i + 1 < len(args):
            platform = args[i + 1]
            i += 2
        elif tok.startswith("--platform="):
            platform = tok.split("=", 1)[1]
            i += 1
        elif tok == "--network" and i + 1 < len(args):
            network = args[i + 1]
            i += 2
        elif tok.startswith("--network="):
            network = tok.split("=", 1)[1]
            i += 1
        elif tok in ("-w", "--workdir") and i + 1 < len(args):
            workdir_opt = args[i + 1]
            i += 2
        elif tok.startswith("--workdir="):
            workdir_opt = tok.split("=", 1)[1]
            i += 1
        elif tok in ("-u", "--user") and i + 1 < len(args):
            user_opt = args[i + 1]
            i += 2
        elif tok.startswith("--user="):
            user_opt = tok.split("=", 1)[1]
            i += 1
        elif tok == "--entrypoint" and i + 1 < len(args):
            entrypoint_opt = args[i + 1]
            i += 2
        elif tok.startswith("--entrypoint="):
            entrypoint_opt = tok.split("=", 1)[1]
            i += 1
        elif tok in ("-e", "--env") and i + 1 < len(args):
            env_overrides.append(args[i + 1])
            i += 2
        elif tok.startswith("--env="):
            env_overrides.append(tok.split("=", 1)[1])
            i += 1
        elif tok == "--mount" and i + 1 < len(args):
            kv = dict(p.split("=", 1) for p in args[i + 1].split(",") if "=" in p)
            mounts.append({
                "Type": "bind",
                "Source": kv.get("src", kv.get("source", "")),
                "Destination": kv.get("dst", kv.get("target", "")),
                "RW": "readonly" not in args[i + 1].split(","),
            })
            i += 2
        elif tok in ("--cap-add", "--security-opt") and i + 1 < len(args):
            (cap_add if tok == "--cap-add" else security_opts).append(args[i + 1])
            i += 2
        elif tok in val_flags and i + 1 < len(args):
            i += 2
        elif any(tok.startswith(f + "=") for f in val_flags):
            i += 1
        else:
            i += 1

    if i >= len(args):
        sys.stderr.write("docker create requires IMAGE\n")
        return 1
    image_ref = args[i]
    cmd_args = args[i + 1:]

    catalog = _load_image_catalog()
    if image_ref not in catalog:
        sys.stderr.write(f"Error: No such image: {image_ref}\n")
        return 1
    img = catalog[image_ref]
    img_cfg = dict(img["Config"])  # type: ignore[arg-type]

    env_map: dict[str, str] = {}
    for item in img_cfg.get("Env", []):
        if "=" in item:
            k, v = item.split("=", 1)
            env_map[k] = v
    for item in env_overrides:
        if "=" in item:
            k, v = item.split("=", 1)
            env_map[k] = v

    eff_workdir = workdir_opt if workdir_opt is not None else str(img_cfg.get("WorkingDir") or "")
    eff_user = user_opt if user_opt is not None else str(img_cfg.get("User") or "")
    if entrypoint_opt is not None:
        eff_ep = [entrypoint_opt] if entrypoint_opt != "" else []
    else:
        eff_ep = list(img_cfg.get("Entrypoint") or [])
    eff_cmd = cmd_args if cmd_args else list(img_cfg.get("Cmd") or [])

    cid = secrets.token_hex(32)
    cname = name or f"fake_{cid[:12]}"
    sroot = _state_root()
    cdir = sroot / "containers" / cid
    rootfs = cdir / "rootfs"
    ubin = cdir / "usr_local_bin"
    rootfs.mkdir(mode=0o700, parents=True, exist_ok=False)
    ubin.mkdir(mode=0o700, parents=True, exist_ok=True)
    for base_d in ("proc", "tmp"):
        (rootfs / base_d).mkdir(mode=0o700, parents=True, exist_ok=True)
    if eff_workdir.startswith("/") and eff_workdir != "/":
        (rootfs / eff_workdir.lstrip("/")).mkdir(mode=0o700, parents=True, exist_ok=True)
    for sd in img.get("_seed_dirs", []):  # type: ignore[union-attr]
        if str(sd).startswith("/") and str(sd) != "/":
            (rootfs / str(sd).lstrip("/")).mkdir(mode=0o700, parents=True, exist_ok=True)
    for src_s, dst_s in img.get("_seed_files", []):  # type: ignore[union-attr]
        sp = Path(src_s)
        if sp.is_file():
            if dst_s.startswith("/usr/local/bin/"):
                tp = ubin / PurePosixPath(dst_s).name
            else:
                tp = rootfs / dst_s.lstrip("/")
            tp.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            shutil.copy2(sp, tp)
            os.chmod(tp, 0o700 if (sp.stat().st_mode & 0o111) else 0o600)

    meta = {
        "Id": cid,
        "Name": "/" + cname.lstrip("/"),
        "Image": str(img["Id"]),
        "Platform": platform or str(img.get("Platform") or "linux/amd64"),
        "State": {"Status": "created", "Running": False, "ExitCode": 0},
        "Config": {
            "WorkingDir": eff_workdir,
            "User": eff_user,
            "Entrypoint": eff_ep,
            "Cmd": eff_cmd,
            "Env": [f"{k}={v}" for k, v in env_map.items()],
            "Image": image_ref,
        },
        "HostConfig": {
            "NetworkMode": network, "Privileged": False, "SecurityOpt": security_opts, "CapAdd": cap_add,
            "CapDrop": ["ALL"] if "--cap-drop=ALL" in args[:i] or ("--cap-drop", "ALL") in zip(args[:i], args[1:i]) else [],
        },
        "Mounts": mounts,
        "_has_rewardkit": bool(img.get("_has_rewardkit")),
    }
    (cdir / "meta.json").write_text(json.dumps(meta, indent=2) + "\n", encoding="utf-8")
    (sroot / "names" / cname.lstrip("/")).write_text(cid, encoding="utf-8")
    sys.stdout.write(cid + "\n")
    return 0


def _is_container_spec(spec: str) -> bool:
    return ":" in spec and not spec.startswith("/") and not spec.startswith(".")


def _receive_private_archive(rootfs: Path) -> None:
    with tarfile.open(fileobj=sys.stdin.buffer, mode="r|") as archive:
        for member in archive:
            path = PurePosixPath(member.name)
            if not path.parts or path.is_absolute() or ".." in path.parts or not (member.isdir() or member.isfile()):
                raise ValueError(f"unexpected upload member: {member.name}")
            if (member.uid, member.gid, member.uname, member.gname) != (0, 0, "", ""):
                raise ValueError(f"host ownership in upload: {member.name}")
            if member.mode != (0o700 if member.isdir() else 0o600):
                raise ValueError(f"unexpected upload permissions: {member.name}")
            target = rootfs / path
            if not target.resolve().is_relative_to(rootfs.resolve()):
                raise ValueError(f"invalid destination: {member.name}")
            if member.isdir():
                target.mkdir(mode=0o700, parents=True, exist_ok=True)
            else:
                target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                with archive.extractfile(member) as src, target.open("wb") as dst:
                    shutil.copyfileobj(src, dst)
            target.chmod(member.mode)


def _cmd_cp(args: list[str]) -> int:
    pos = [a for a in args if a == "-" or not a.startswith("-")]
    if len(pos) != 2:
        sys.stderr.write("docker cp requires SRC DST\n")
        return 1
    src_raw, dst_raw = pos[0], pos[1]
    if not _is_container_spec(src_raw) and _is_container_spec(dst_raw):
        copy_contents = src_raw.endswith("/.") or src_raw.endswith("/./")
        host_src = Path(src_raw[:-2] if src_raw.endswith("/.") else src_raw)
        _audit_scratch_permissions("cp_in", extra_host_path=None if src_raw == "-" else host_src)
        cref, cpath = dst_raw.split(":", 1)
        cdir = _resolve_container_dir(cref)
        rootfs = cdir / "rootfs"
        target = rootfs / cpath.lstrip("/")
        if src_raw == "-":
            if cpath != "/" or "-a" not in args:
                raise ValueError("expected archive upload via docker cp -a - CID:/")
            _receive_private_archive(rootfs)
            return 0
        meta = json.loads((cdir / "meta.json").read_text())
        # With no Config.User, archive mode preserves the host uid. Our
        # user namespace maps that uid to root and would hide the failure.
        if "-a" in args and not meta["Config"]["User"] and "ALL" in meta["HostConfig"]["CapDrop"]:
            (cdir / "foreign_upload").write_text(cpath)
        if target != rootfs and not target.parent.is_dir():
            sys.stderr.write(f"docker cp: missing destination parent for {cpath}\n")
            return 1
        # The fake chroot maps the test user to root. Track private uploads
        # that would be root-owned and inaccessible to the configured user.
        if "-a" not in args and "--archive" not in args:
            (cdir / "root_owned_upload").write_text(cpath, encoding="utf-8")
        if cpath.startswith("/usr/local/bin"):
            sub = cpath[len("/usr/local/bin"):] or "/"
            _copy_into_container_tree(host_src, cdir / "usr_local_bin", sub, copy_contents)
        else:
            _copy_into_container_tree(host_src, cdir / "rootfs", cpath, copy_contents)
        return 0

    if _is_container_spec(src_raw) and not _is_container_spec(dst_raw):
        copy_contents = src_raw.endswith("/.")
        cref, cpath_raw = src_raw.split(":", 1)
        cpath = cpath_raw[:-2] if copy_contents else cpath_raw
        host_dst = Path(dst_raw)
        _audit_scratch_permissions("cp_out_pre", extra_host_path=host_dst)
        cdir = _resolve_container_dir(cref)
        csrc = (cdir / "rootfs" / cpath.lstrip("/")) if cpath.lstrip("/") else (cdir / "rootfs")
        if not csrc.exists():
            sys.stderr.write(f"Error: No such container:path: {cref}:{cpath}\n")
            return 1
        if csrc.is_dir():
            if copy_contents:
                host_dst.mkdir(mode=0o700, parents=True, exist_ok=True)
                for item in csrc.iterdir():
                    if item.is_dir():
                        shutil.copytree(item, host_dst / item.name, dirs_exist_ok=True)
                    else:
                        shutil.copyfile(item, host_dst / item.name)
            else:
                target = (host_dst / csrc.name) if host_dst.is_dir() else host_dst
                target.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                shutil.copytree(csrc, target, dirs_exist_ok=True)
        else:
            if dst_raw.endswith("/") or host_dst.is_dir():
                host_dst.mkdir(mode=0o700, parents=True, exist_ok=True)
                shutil.copyfile(csrc, host_dst / csrc.name)
            else:
                host_dst.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
                shutil.copyfile(csrc, host_dst)
        if host_dst.is_dir():
            os.chmod(host_dst, 0o700)
            for cur, dirs, files in os.walk(host_dst, followlinks=False):
                for d in dirs:
                    os.chmod(Path(cur) / d, 0o700)
                for f in files:
                    os.chmod(Path(cur) / f, 0o600)
        elif host_dst.is_file():
            os.chmod(host_dst, 0o600)
        _audit_scratch_permissions("cp_out_post", extra_host_path=host_dst)
        return 0

    sys.stderr.write("docker cp requires one host path and one CONTAINER:PATH\n")
    return 1


def _effective_username(user_spec: str) -> str:
    u = user_spec.strip()
    if u in ("", "0", "root") or u.startswith("0:") or u.startswith("root:"):
        return "root"
    base = u.split(":", 1)[0]
    if base == "1000":
        return "appuser"
    return base


def _cmd_start(args: list[str]) -> int:
    _audit_scratch_permissions("start")
    pos = [a for a in args if not a.startswith("-")]
    if not pos:
        sys.stderr.write("docker start requires CONTAINER\n")
        return 1
    cdir = _resolve_container_dir(pos[-1])
    meta_path = cdir / "meta.json"
    meta = json.loads(meta_path.read_text(encoding="utf-8"))
    rootfs = cdir / "rootfs"
    ubin = cdir / "usr_local_bin"
    cfg = meta["Config"]
    argv = list(cfg.get("Entrypoint") or []) + list(cfg.get("Cmd") or [])
    if not argv:
        argv = ["/bin/true"]
    workdir = str(cfg.get("WorkingDir") or "/")
    uname = _effective_username(str(cfg.get("User") or ""))
    expected = {"CHOWN", "SETUID", "SETGID", "DAC_OVERRIDE"} if meta.get("_has_rewardkit") else set()
    if set(meta["HostConfig"]["CapAdd"]) != expected:
        sys.stderr.write("unexpected capabilities for this verifier image\n")
        return 1
    if (cdir / "foreign_upload").exists():
        sys.stderr.write("Permission denied: private upload owned by host uid with all capabilities dropped\n")
        return 1
    if uname != "root":
        if "/logs/agent" in shlex.join(argv) and not (rootfs / "logs/agent").is_dir():
            sys.stderr.write("mkdir: cannot create directory '/logs': Permission denied\n")
            return 1
        if (cdir / "root_owned_upload").exists():
            path = (cdir / "root_owned_upload").read_text(encoding="utf-8")
            sys.stderr.write(f"private upload to {path} is not owned by {uname}\n")
            return 1

    whoami_p = ubin / "whoami"
    whoami_p.write_text(f"#!/bin/sh\nprintf '%s\\n' {shlex.quote(uname)}\n", encoding="utf-8")
    os.chmod(whoami_p, 0o700)

    if meta.get("_has_rewardkit"):
        rk_p = ubin / "_hb_rewardkit.py"
        rk_p.write_text(REWARDKIT_RUNNER_PY, encoding="utf-8")
        os.chmod(rk_p, 0o600)
    py_p = ubin / "python"
    py_p.write_text(
        "#!/usr/bin/python3 -B\n"
        "import os, sys\n"
        "clean = [a for a in sys.argv[1:] if a not in ('-I', '-B', '-u')]\n"
        "if len(clean) >= 2 and clean[0] == '-m' and clean[1] == 'rewardkit' and os.path.isfile('/usr/local/bin/_hb_rewardkit.py'):\n"
        "    os.execv('/usr/bin/python3', ['/usr/bin/python3', '-B', '/usr/local/bin/_hb_rewardkit.py', *clean[2:]])\n"
        "os.execv('/usr/bin/python3', ['/usr/bin/python3', *sys.argv[1:]])\n",
        encoding="utf-8",
    )
    os.chmod(py_p, 0o700)

    c_env: dict[str, str] = {"HOME": "/root" if uname == "root" else f"/home/{uname}", "USER": uname}
    for kv in cfg.get("Env", []):
        if "=" in kv:
            k, v = kv.split("=", 1)
            c_env[k] = v
    c_env["PATH"] = DEFAULT_PATH

    net_mode = str(meta.get("HostConfig", {}).get("NetworkMode") or "default")
    unshare_flag = "-Urmn" if net_mode in ("none", "no-network") else "-Urm"
    boot_sh = (
        "set -eu\n"
        'ROOTFS="$1"; UBIN="$2"; WDIR="$3"; shift 3\n'
        "for sysd in usr lib lib64 bin sbin etc dev; do\n"
        '  if [ -L "/$sysd" ]; then ln -sfn "$(readlink "/$sysd")" "$ROOTFS/$sysd"\n'
        '  elif [ -d "/$sysd" ]; then mkdir -p "$ROOTFS/$sysd"; mount --rbind "/$sysd" "$ROOTFS/$sysd"; fi\n'
        "done\n"
        'mkdir -p "$ROOTFS/proc" && mount --rbind /proc "$ROOTFS/proc"\n'
        'mount -t tmpfs tmpfs "$ROOTFS/usr/local/bin"\n'
        'for f in "$UBIN"/* "$UBIN"/.*; do\n'
        '  [ -f "$f" ] || continue\n'
        '  cp -p "$f" "$ROOTFS/usr/local/bin/$(basename "$f")"\n'
        '  chmod u+rx "$ROOTFS/usr/local/bin/$(basename "$f")"\n'
        "done\n"
        'mkdir -p "$ROOTFS$WDIR" "$ROOTFS/home/' + uname + '"\n'
        'exec chroot "$ROOTFS" /bin/sh -c \'cd "$1" && shift && exec "$@"\' -- "$WDIR" "$@"\n'
    )
    proc = subprocess.run(
        ["unshare", unshare_flag, "/bin/sh", "-c", boot_sh, "--", str(rootfs), str(ubin), workdir, *argv],
        env=c_env,
        capture_output=True,
        text=True,
        check=False,
    )
    meta["State"] = {"Status": "exited", "Running": False, "ExitCode": proc.returncode}
    meta_path.write_text(json.dumps(meta, indent=2) + "\n", encoding="utf-8")
    if proc.stdout:
        sys.stdout.write(proc.stdout)
    if proc.stderr:
        sys.stderr.write(proc.stderr)
    return proc.returncode


def _cmd_inspect(args: list[str]) -> int:
    _audit_scratch_permissions("inspect")
    pos = [a for a in args if not a.startswith("-")]
    out = []
    for ref in pos:
        cdir = _resolve_container_dir(ref)
        meta = json.loads((cdir / "meta.json").read_text(encoding="utf-8"))
        out.append({k: v for k, v in meta.items() if not k.startswith("_")})
    sys.stdout.write(json.dumps(out, indent=2) + "\n")
    return 0


def _cmd_rm(args: list[str]) -> int:
    _audit_scratch_permissions("rm")
    sroot = _state_root()
    pos = [a for a in args if not a.startswith("-")]
    for ref in pos:
        cdir = _resolve_container_dir(ref)
        meta = json.loads((cdir / "meta.json").read_text(encoding="utf-8"))
        cname = str(meta.get("Name", "")).lstrip("/")
        if cname and (sroot / "names" / cname).exists():
            (sroot / "names" / cname).unlink()
        shutil.rmtree(cdir, ignore_errors=True)
        sys.stdout.write(ref + "\n")
    return 0


def main() -> int:
    args = sys.argv[1:]
    if not args:
        sys.stderr.write("fake_docker: missing subcommand\n")
        return 1
    sub = args[0]
    if sub == "image" and len(args) >= 2 and args[1] == "inspect":
        return _cmd_image_inspect(args[2:])
    if sub == "create":
        return _cmd_create(args[1:])
    if sub == "cp":
        return _cmd_cp(args[1:])
    if sub == "start":
        return _cmd_start(args[1:])
    if sub == "inspect":
        return _cmd_inspect(args[1:])
    if sub == "rm":
        return _cmd_rm(args[1:])
    if sub == "run":
        for idx, tok in enumerate(args[1:]):
            if tok == "--mount" and idx + 2 < len(args):
                kv = dict(p.split("=", 1) for p in args[idx + 2].split(",") if "=" in p)
                if "src" in kv:
                    _audit_scratch_permissions("run", extra_host_path=Path(kv["src"]))
        _audit_scratch_permissions("run")
        sys.stderr.write("FAKE_DOCKER_RUN_FORBIDDEN: bind-mount `docker run` is disallowed; use create/cp/start/inspect/rm\n")
        return 98
    sys.stderr.write(f"fake_docker: unsupported subcommand {sub!r}\n")
    return 1


if __name__ == "__main__":
    raise SystemExit(main())
