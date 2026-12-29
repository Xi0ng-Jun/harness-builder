"""Harbor task specification parser, capability gate, 0700 scratch helpers, and inspect parser.

Stdlib-only Python 3 module backing adapters/harbor/{prepare,score}.
Never imported by adapters/harbor/official (which uses pinned official harbor==0.24.0 directly).
"""
from __future__ import annotations

import sys

sys.dont_write_bytecode = True

from dataclasses import dataclass
import hashlib
import json
import math
import os
from pathlib import Path, PurePosixPath
import re
import secrets
import shlex
import shutil
import stat
import tomllib

os.umask(0o077)

IDENT_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
SHA256_ID_RE = re.compile(r"^sha256:[0-9a-f]{64}$")
ENV_TEMPLATE_RE = re.compile(r"\$\{([^}:]+)(?::-(.*))?\}")
COMPOSE_CANDIDATES = (
    "docker-compose.yaml",
    "docker-compose.yml",
    "compose.yaml",
    "compose.yml",
    "environment/docker-compose.yaml",
    "environment/docker-compose.yml",
    "environment/compose.yaml",
    "environment/compose.yml",
    "tests/docker-compose.yaml",
    "tests/docker-compose.yml",
)


class HarborRefusalError(RuntimeError):
    """Structured refusal when a Harbor task requires unsupported capabilities."""

    def __init__(self, code: str, reason: str, *, task_id: str = "", field: str = "") -> None:
        super().__init__(f"{code}: {reason}")
        self.code = code
        self.reason = reason
        self.task_id = task_id
        self.field = field

    def to_dict(self) -> dict[str, str]:
        out = {"code": self.code, "reason": self.reason}
        if self.task_id:
            out["task_id"] = self.task_id
        if self.field:
            out["field"] = self.field
        return out


@dataclass(frozen=True)
class DockerfileInfo:
    workdir: str
    user: str
    entrypoint: list[str]
    cmd: list[str]
    env: dict[str, str]
    copy_targets: list[tuple[str, str]]


@dataclass(frozen=True)
class ResolvedHarborTask:
    task_id: str
    split: str
    group: str
    docker_image: str
    image_id: str
    platform: str
    workdir: str
    dockerfile_workdir: str
    user: str
    entrypoint: list[str]
    dockerfile_entrypoint: list[str]
    environment_mode: str
    network_mode: str
    cpus: float
    memory_mb: int
    timeout_sec: int
    env: dict[str, str]
    verifier_argv: list[str]
    artifacts: list[str]
    artifact_targets: dict[str, str]
    dockerfile_sha256: str
    agent_docker_image: str
    agent_image_id: str
    agent_platform: str
    agent_workdir: str
    agent_user: str
    agent_env: dict[str, str]
    agent_dockerfile_sha256: str
    non_workspace_env_files: list[str]


def reject_duplicate_keys(pairs: list[tuple[str, object]]) -> dict[str, object]:
    out: dict[str, object] = {}
    for k, v in pairs:
        if k in out:
            raise ValueError(f"duplicate JSON key: {k!r}")
        out[k] = v
    return out


def strict_json_loads(raw: str) -> dict[str, object]:
    val = json.loads(raw, object_pairs_hook=reject_duplicate_keys)
    if not isinstance(val, dict):
        raise ValueError("expected a JSON object")
    _check_finite(val)
    return val


def _check_finite(v: object) -> None:
    if isinstance(v, float) and not math.isfinite(v):
        raise ValueError(f"non-finite float: {v}")
    if isinstance(v, list):
        for item in v:
            _check_finite(item)
    elif isinstance(v, dict):
        for item in v.values():
            _check_finite(item)


def file_sha256(path: Path) -> str:
    h = hashlib.sha256()
    with path.open("rb") as fh:
        for chunk in iter(lambda: fh.read(65536), b""):
            h.update(chunk)
    return h.hexdigest()


def ensure_grader_scratch_root() -> Path:
    """Return a grader-exclusive 0700 scratch directory owned by the current UID."""
    os.umask(0o077)
    uid = os.getuid()
    raw = os.environ.get("HB_GRADER_SCRATCH", "").strip()
    root = Path(raw) if raw else Path(os.environ.get("TMPDIR") or "/tmp") / f"hbharbor-uid{uid}"
    if root.is_symlink():
        raise RuntimeError(f"refusing symlink grader scratch root {root}")
    root.mkdir(mode=0o700, parents=True, exist_ok=True)
    st = os.lstat(root)
    if not stat.S_ISDIR(st.st_mode):
        raise RuntimeError(f"grader scratch root {root} is not a directory")
    if st.st_uid != uid:
        raise RuntimeError(f"grader scratch root {root} owned by uid {st.st_uid}, expected {uid}")
    if stat.S_IMODE(st.st_mode) != 0o700:
        os.chmod(root, 0o700)
        st = os.lstat(root)
    if (stat.S_IMODE(st.st_mode) & 0o077) != 0:
        raise RuntimeError(f"grader scratch root {root} failed 0700 isolation check")
    return root


def alloc_grader_run_dir(prefix: str = "run_") -> Path:
    root = ensure_grader_scratch_root()
    for _ in range(16):
        cand = root / f"{prefix}{secrets.token_hex(8)}"
        try:
            cand.mkdir(mode=0o700, parents=False, exist_ok=False)
            os.chmod(cand, 0o700)
            return cand
        except FileExistsError:
            continue
    raise RuntimeError("unable to allocate isolated 0700 Harbor scratch subdirectory")


def tighten_tree_0700(root: Path) -> None:
    """Enforce 0700 on directories and 0600 on files across a grader scratch tree."""
    if root.is_symlink():
        raise RuntimeError(f"refusing symlink in grader scratch: {root}")
    if root.is_dir():
        os.chmod(root, 0o700)
        for cur, dirs, files in os.walk(root, followlinks=False):
            for d in dirs:
                dp = Path(cur) / d
                if dp.is_symlink():
                    raise RuntimeError(f"refusing symlink directory in grader scratch: {dp}")
                os.chmod(dp, 0o700)
            for f in files:
                fp = Path(cur) / f
                if fp.is_symlink():
                    raise RuntimeError(f"refusing symlink file in grader scratch: {fp}")
                os.chmod(fp, 0o600)
    elif root.is_file():
        os.chmod(root, 0o600)


def stage_tree_0700(
    src: Path,
    dst: Path,
    *,
    skip_root_names: set[str] | None = None,
) -> list[str]:
    """Copy a directory tree into 0700 subdirs + 0600 staged files; return executable relpaths."""
    exec_relpaths: list[str] = []
    dst.mkdir(mode=0o700, parents=True, exist_ok=True)
    os.chmod(dst, 0o700)
    for cur, dirs, files in os.walk(src, followlinks=False):
        rel = Path(cur).relative_to(src)
        dirs[:] = [
            d for d in dirs
            if d != "__pycache__" and not (rel == Path(".") and skip_root_names and d in skip_root_names)
        ]
        tdir = dst / rel
        tdir.mkdir(mode=0o700, parents=True, exist_ok=True)
        os.chmod(tdir, 0o700)
        for fname in files:
            if rel == Path(".") and skip_root_names and fname in skip_root_names:
                continue
            sp = Path(cur) / fname
            if sp.is_symlink() or not sp.is_file():
                raise HarborRefusalError("HARBOR_REFUSED_NON_REPLAYABLE", f"non-regular entry {sp}")
            dp = tdir / fname
            shutil.copyfile(sp, dp)
            os.chmod(dp, 0o600)
            if sp.stat().st_mode & 0o111:
                rel_file = (rel / fname).as_posix() if rel != Path(".") else fname
                exec_relpaths.append(rel_file)
    return sorted(exec_relpaths)


def _parse_df_argv(raw: str) -> list[str]:
    if raw.startswith("["):
        parsed = json.loads(raw)
        if isinstance(parsed, list):
            return [str(x) for x in parsed]
    return ["/bin/sh", "-c", raw]


def inspect_dockerfile(df_path: Path | None) -> DockerfileInfo:
    if df_path is None or not df_path.is_file():
        return DockerfileInfo(workdir="", user="", entrypoint=[], cmd=[], env={}, copy_targets=[])
    logical: list[str] = []
    buf = ""
    for raw in df_path.read_text(encoding="utf-8").splitlines():
        s = raw.strip()
        if (not s or s.startswith("#")) and not buf:
            continue
        if raw.rstrip().endswith("\\"):
            buf += raw.rstrip()[:-1] + " "
            continue
        buf += raw
        logical.append(buf.strip())
        buf = ""
    if buf.strip():
        logical.append(buf.strip())

    workdir, user = "", ""
    entrypoint: list[str] = []
    cmd: list[str] = []
    env: dict[str, str] = {}
    copies: list[tuple[str, str]] = []
    for line in logical:
        if not line or line.startswith("#"):
            continue
        parts = line.split(None, 1)
        if len(parts) != 2:
            continue
        instr, val = parts[0].upper(), parts[1].strip()
        if instr == "FROM":
            workdir, user, entrypoint, cmd, env, copies = "", "", [], [], {}, []
        elif instr == "WORKDIR":
            workdir = str(PurePosixPath(val)) if val.startswith("/") else str(PurePosixPath(workdir or "/") / val)
        elif instr == "USER":
            user = val.strip()
        elif instr == "ENTRYPOINT":
            entrypoint = _parse_df_argv(val)
        elif instr == "CMD":
            cmd = _parse_df_argv(val)
        elif instr == "ENV":
            if "=" in val:
                for tok in shlex.split(val):
                    if "=" in tok:
                        k, v = tok.split("=", 1)
                        env[k] = v
            else:
                kv = val.split(None, 1)
                if len(kv) == 2:
                    env[kv[0]] = kv[1]
        elif instr == "COPY":
            toks = [t for t in shlex.split(val) if not t.startswith("--")]
            if len(toks) >= 2:
                dst_raw, srcs = toks[-1], toks[:-1]
                dst_base = dst_raw if dst_raw.startswith("/") else str(PurePosixPath(workdir or "/") / dst_raw)
                multi = len(srcs) > 1 or dst_raw.endswith("/")
                for s in srcs:
                    clean_s = PurePosixPath(s).as_posix().lstrip("./")
                    target = str(PurePosixPath(dst_base) / PurePosixPath(s).name) if multi else str(PurePosixPath(dst_base))
                    copies.append((clean_s, target))
    return DockerfileInfo(workdir=workdir, user=user, entrypoint=entrypoint, cmd=cmd, env=env, copy_targets=copies)


def _resolve_env_templates(raw_env: dict[str, str], task_id: str) -> dict[str, str]:
    out: dict[str, str] = {}
    for key, value in raw_env.items():
        m = ENV_TEMPLATE_RE.fullmatch(value)
        if m:
            var_name, default = m.group(1), m.group(2)
            if var_name in os.environ:
                out[key] = os.environ[var_name]
            elif default is not None:
                out[key] = default
            else:
                raise HarborRefusalError(
                    "HARBOR_REFUSED_NON_REPLAYABLE",
                    f"env var template {value!r} requires unset host environment variable {var_name!r}",
                    task_id=task_id,
                    field=f"env.{key}",
                )
        else:
            out[key] = value
    return out


def _is_truthy(val: object) -> bool:
    if val is None or val is False:
        return False
    if val is True:
        return True
    if isinstance(val, (int, float)):
        return val != 0
    if isinstance(val, (str, list, dict)):
        return len(val) > 0
    return True


def _validate_container_workdir(workdir: str, task_id: str, *, allow_root: bool = False) -> str:
    p = PurePosixPath(workdir)
    if not workdir.startswith("/") or ".." in p.parts or (str(p) == "/" and not allow_root):
        raise HarborRefusalError(
            "HARBOR_REFUSED_INVALID_WORKDIR",
            f"workdir {workdir!r} must be a clean absolute container path",
            task_id=task_id,
            field="environment.workdir",
        )
    return str(p)


def _check_no_symlinks(root: Path, task_id: str) -> None:
    if root.is_symlink():
        raise HarborRefusalError("HARBOR_REFUSED_NON_REPLAYABLE", f"task directory {root} is a symbolic link", task_id=task_id)
    for cur, dirs, files in os.walk(root, followlinks=False):
        for name in [*dirs, *files]:
            cand = Path(cur) / name
            if cand.is_symlink():
                rel = cand.relative_to(root).as_posix()
                raise HarborRefusalError(
                    "HARBOR_REFUSED_NON_REPLAYABLE",
                    f"symbolic link {rel!r} is not allowed in Harbor task input",
                    task_id=task_id,
                    field=rel,
                )


def validate_artifact_relpath(raw_artifact: str, workdir: str, task_id: str) -> tuple[str, str]:
    """Normalize a Harbor artifact path into (workspace_relpath, container_abspath)."""
    wpath = PurePosixPath(workdir)
    apath = PurePosixPath(raw_artifact)
    if ".." in apath.parts:
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_ARTIFACT", f"artifact {raw_artifact!r} contains '..'", task_id=task_id, field="artifacts")
    if raw_artifact.startswith("/"):
        container_abs = str(apath)
        try:
            rel = apath.relative_to(wpath)
        except ValueError as exc:
            raise HarborRefusalError(
                "HARBOR_REFUSED_INVALID_ARTIFACT",
                f"artifact {raw_artifact!r} lies outside agent workdir {workdir!r}",
                task_id=task_id,
                field="artifacts",
            ) from exc
    else:
        rel = apath
        container_abs = str(wpath / rel)
    if not rel.parts or rel == PurePosixPath(".") or ".." in rel.parts:
        raise HarborRefusalError(
            "HARBOR_REFUSED_INVALID_ARTIFACT",
            f"artifact {raw_artifact!r} must resolve to a file/subpath inside workdir",
            task_id=task_id,
            field="artifacts",
        )
    return rel.as_posix(), container_abs


def load_image_locks(source: Path) -> dict[str, dict[str, object]]:
    """Load optional images.lock.json from source or its parent directory."""
    locks: dict[str, dict[str, object]] = {}
    for candidate in (source / "images.lock.json", source.parent / "images.lock.json"):
        if candidate.is_file():
            doc = strict_json_loads(candidate.read_text(encoding="utf-8"))
            images = doc.get("images")
            if isinstance(images, dict):
                for key, entry in images.items():
                    if isinstance(entry, dict):
                        locks[key] = entry
            break
    return locks


def discover_harbor_tasks(source: Path) -> list[Path]:
    """Discover one Harbor task directory or sorted child task directories."""
    if (source / "task.toml").is_file():
        return [source]
    found = sorted(
        p for p in source.iterdir()
        if p.is_dir() and not p.name.startswith(".") and (p / "task.toml").is_file()
    )
    if not found:
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_LAYOUT", f"no Harbor task.toml found in {source}")
    return found


def _resolve_single_image_lock(
    *,
    task_id: str,
    raw_docker_image: str,
    dockerfile_path: Path | None,
    lock_entry: dict[str, object] | None,
    tag_key: str,
    id_key: str,
    platform_key: str,
    df_sha_key: str,
    field_label: str,
) -> tuple[str, str, str, str]:
    dockerfile_sha = file_sha256(dockerfile_path) if (dockerfile_path and dockerfile_path.is_file()) else ""
    if lock_entry is not None and (lock_entry.get(id_key) or lock_entry.get("image_id")):
        img_tag = str(lock_entry.get(tag_key) or raw_docker_image or lock_entry.get("docker_image") or f"local/harbor-{task_id}:locked")
        image_id = str(lock_entry.get(id_key) or "")
        platform = str(lock_entry.get(platform_key) or lock_entry.get("platform") or "linux/amd64")
        if not SHA256_ID_RE.match(image_id):
            raise HarborRefusalError(
                "HARBOR_REFUSED_IMAGE_UNLOCKED",
                f"images.lock.json entry for {task_id!r} ({id_key}) lacks immutable sha256:<64hex>",
                task_id=task_id,
                field="images.lock.json",
            )
        locked_df_sha = str(lock_entry.get(df_sha_key) or "")
        if dockerfile_sha and locked_df_sha != dockerfile_sha:
            raise HarborRefusalError(
                "HARBOR_REFUSED_IMAGE_UNLOCKED",
                f"Dockerfile SHA-256 mismatch for {task_id!r} ({field_label}): got {dockerfile_sha}, lock pins {locked_df_sha}",
                task_id=task_id,
                field=field_label,
            )
        return img_tag, image_id, platform, dockerfile_sha

    if raw_docker_image and "@sha256:" in raw_docker_image and not dockerfile_sha:
        digest = "sha256:" + raw_docker_image.split("@sha256:", 1)[1]
        if SHA256_ID_RE.match(digest):
            return raw_docker_image, digest, "linux/amd64", ""

    raise HarborRefusalError(
        "HARBOR_REFUSED_IMAGE_UNLOCKED",
        f"task {task_id!r} ({field_label}) requires a prebuilt image lock entry in images.lock.json",
        task_id=task_id,
        field=field_label,
    )


def parse_and_validate_task(
    task_dir: Path,
    locks: dict[str, dict[str, object]] | None = None,
) -> ResolvedHarborTask:
    locks = locks if locks is not None else load_image_locks(task_dir)
    task_id = task_dir.name
    if not IDENT_RE.match(task_id):
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_ID", f"invalid Harbor task id {task_id!r}", task_id=task_id)
    _check_no_symlinks(task_dir, task_id)

    for rel in COMPOSE_CANDIDATES:
        if (task_dir / rel).exists():
            raise HarborRefusalError(
                "HARBOR_REFUSED_COMPOSE",
                f"multi-service compose file {rel!r} is unsupported; only single-container offline tasks are supported",
                task_id=task_id,
                field=rel,
            )

    toml_path = task_dir / "task.toml"
    if not toml_path.is_file():
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_LAYOUT", "missing task.toml", task_id=task_id)
    try:
        spec = tomllib.loads(toml_path.read_text(encoding="utf-8"))
    except (UnicodeDecodeError, tomllib.TOMLDecodeError) as exc:
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_TOML", f"task.toml parse error: {exc}", task_id=task_id) from exc

    meta = spec.get("metadata") if isinstance(spec.get("metadata"), dict) else {}
    env_sec = spec.get("environment") if isinstance(spec.get("environment"), dict) else {}
    agent_sec = spec.get("agent") if isinstance(spec.get("agent"), dict) else {}
    sol_sec = spec.get("solution") if isinstance(spec.get("solution"), dict) else {}
    ver_sec = spec.get("verifier") if isinstance(spec.get("verifier"), dict) else {}
    has_ver_env_table = isinstance(ver_sec.get("environment"), dict)
    ver_env = ver_sec.get("environment") if has_ver_env_table else {}
    assert isinstance(ver_env, dict)

    if _is_truthy(spec.get("steps")):
        raise HarborRefusalError("HARBOR_REFUSED_NON_REPLAYABLE", "multi-step [[steps]] tasks are unsupported", task_id=task_id, field="steps")
    if _is_truthy(ver_sec.get("collect")):
        raise HarborRefusalError("HARBOR_REFUSED_COMPOSE", "[[verifier.collect]] hooks are unsupported", task_id=task_id, field="verifier.collect")

    for sec_name, sec in (("task", spec), ("metadata", meta), ("environment", env_sec), ("verifier", ver_sec)):
        if sec.get("replayable") is False:
            raise HarborRefusalError("HARBOR_REFUSED_NON_REPLAYABLE", f"[{sec_name}] replayable = false", task_id=task_id, field=f"{sec_name}.replayable")
        for bad_state in ("external_state", "stateful_external", "live_judge", "webhook_url", "shared_state"):
            if _is_truthy(sec.get(bad_state)):
                raise HarborRefusalError("HARBOR_REFUSED_NON_REPLAYABLE", f"[{sec_name}] {bad_state} requires external state", task_id=task_id, field=f"{sec_name}.{bad_state}")

    for os_field, os_raw in (("environment.os", env_sec.get("os", "linux")), ("verifier.environment.os", ver_env.get("os", "linux"))):
        if str(os_raw).lower() != "linux":
            raise HarborRefusalError("HARBOR_REFUSED_NON_REPLAYABLE", f"{os_field} = {os_raw!r}; only Linux is supported", task_id=task_id, field=os_field)

    for sec_name, sec in (("environment", env_sec), ("agent", agent_sec), ("verifier", ver_sec), ("verifier.environment", ver_env)):
        for net_key in ("allow_internet", "allowed_hosts", "mcp_servers"):
            if _is_truthy(sec.get(net_key)):
                raise HarborRefusalError("HARBOR_REFUSED_INTERNET", f"[{sec_name}] {net_key} requires network access", task_id=task_id, field=f"{sec_name}.{net_key}")
        net_mode = sec.get("network_mode")
        if net_mode is not None and str(net_mode) not in ("none", "no-network"):
            raise HarborRefusalError("HARBOR_REFUSED_INTERNET", f"[{sec_name}] network_mode = {net_mode!r} requires network access", task_id=task_id, field=f"{sec_name}.network_mode")
        for comp_key in ("compose_file", "docker_compose", "services", "sidecars", "extra_hosts"):
            if _is_truthy(sec.get(comp_key)):
                raise HarborRefusalError("HARBOR_REFUSED_COMPOSE", f"[{sec_name}] {comp_key} requires multi-service compose", task_id=task_id, field=f"{sec_name}.{comp_key}")
        for priv_key in ("privileged", "docker_socket", "cap_add", "devices"):
            if _is_truthy(sec.get(priv_key)):
                raise HarborRefusalError("HARBOR_REFUSED_PRIVILEGED", f"[{sec_name}] {priv_key} requires privileged container", task_id=task_id, field=f"{sec_name}.{priv_key}")
        for host_ns in ("pid_mode", "ipc_mode"):
            if str(sec.get(host_ns, "")) == "host":
                raise HarborRefusalError("HARBOR_REFUSED_PRIVILEGED", f"[{sec_name}] {host_ns} = 'host'", task_id=task_id, field=f"{sec_name}.{host_ns}")
        for mnt_key in ("volumes", "mounts"):
            if _is_truthy(sec.get(mnt_key)):
                raise HarborRefusalError("HARBOR_REFUSED_NON_REPLAYABLE", f"[{sec_name}] {mnt_key} requests host bind mounts", task_id=task_id, field=f"{sec_name}.{mnt_key}")

    instr_path = task_dir / "instruction.md"
    if not instr_path.is_file() or not instr_path.read_text(encoding="utf-8").strip():
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_LAYOUT", "missing or empty instruction.md", task_id=task_id)
    tests_dir = task_dir / "tests"
    if not tests_dir.is_dir():
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_LAYOUT", "missing tests/ directory", task_id=task_id)

    raw_mode = ver_sec.get("environment_mode")
    if raw_mode is not None and str(raw_mode) not in ("shared", "separate"):
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_LAYOUT", f"invalid verifier.environment_mode {raw_mode!r}", task_id=task_id)
    if raw_mode == "shared" and has_ver_env_table:
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_LAYOUT", "verifier.environment_mode='shared' conflicts with [verifier.environment]", task_id=task_id)
    environment_mode = str(raw_mode) if raw_mode is not None else ("separate" if has_ver_env_table else "shared")

    env_df_path = task_dir / "environment" / "Dockerfile"
    ver_df_path = task_dir / "tests" / "Dockerfile"
    agent_df = inspect_dockerfile(env_df_path if env_df_path.is_file() else None)
    has_separate_ver_df = environment_mode == "separate" and ver_df_path.is_file()
    ver_df = inspect_dockerfile(ver_df_path) if has_separate_ver_df else agent_df

    raw_agent_img = str(env_sec.get("docker_image") or "").strip()
    raw_ver_img = str(ver_env.get("docker_image") or "").strip()
    lock_entry = locks.get(task_id) or (locks.get(raw_agent_img) if raw_agent_img else None)

    agent_img, agent_img_id, agent_plat, agent_df_sha = _resolve_single_image_lock(
        task_id=task_id,
        raw_docker_image=raw_agent_img,
        dockerfile_path=env_df_path if env_df_path.is_file() else None,
        lock_entry=lock_entry,
        tag_key="docker_image",
        id_key="image_id",
        platform_key="platform",
        df_sha_key="dockerfile_sha256",
        field_label="environment/Dockerfile",
    )
    if has_separate_ver_df or raw_ver_img or (environment_mode == "separate" and lock_entry and lock_entry.get("verifier_image_id")):
        ver_img, ver_img_id, ver_plat, ver_df_sha = _resolve_single_image_lock(
            task_id=task_id,
            raw_docker_image=raw_ver_img,
            dockerfile_path=ver_df_path if has_separate_ver_df else None,
            lock_entry=lock_entry if (lock_entry and lock_entry.get("verifier_image_id")) else None,
            tag_key="verifier_docker_image",
            id_key="verifier_image_id",
            platform_key="verifier_platform",
            df_sha_key="verifier_dockerfile_sha256",
            field_label="tests/Dockerfile",
        )
    else:
        ver_img, ver_img_id, ver_plat, ver_df_sha = agent_img, agent_img_id, agent_plat, agent_df_sha

    if env_sec.get("workdir") is not None:
        agent_workdir = _validate_container_workdir(str(env_sec["workdir"]), task_id)
    elif agent_df.workdir:
        agent_workdir = _validate_container_workdir(agent_df.workdir, task_id, allow_root=True)
    else:
        agent_workdir = "/"

    if environment_mode == "separate":
        raw_ver_wd = ver_env.get("workdir")
    else:
        raw_ver_wd = env_sec.get("workdir")
    if raw_ver_wd is not None:
        ver_workdir = _validate_container_workdir(str(raw_ver_wd), task_id)
    elif ver_df.workdir:
        ver_workdir = _validate_container_workdir(ver_df.workdir, task_id, allow_root=True)
    else:
        ver_workdir = "/"

    agent_user = str(agent_sec.get("user") or env_sec.get("user") or agent_df.user or "").strip()
    if environment_mode == "separate":
        ver_user = str(ver_sec.get("user") or ver_env.get("user") or ver_df.user or "").strip()
    else:
        ver_user = str(ver_sec.get("user") or ver_env.get("user") or env_sec.get("user") or ver_df.user or "").strip()

    raw_ep_override = ver_env.get("entrypoint") if environment_mode == "separate" else env_sec.get("entrypoint")
    if isinstance(raw_ep_override, list):
        ver_entrypoint = [str(x) for x in raw_ep_override]
    elif isinstance(raw_ep_override, str):
        ver_entrypoint = [raw_ep_override] if raw_ep_override else []
    else:
        ver_entrypoint = list(ver_df.entrypoint)

    non_ws_files: list[str] = []
    wpath = PurePosixPath(agent_workdir)
    for src_rel, dst_abs in agent_df.copy_targets:
        dpath = PurePosixPath(dst_abs)
        in_ws = (agent_workdir != "/") and (dpath == wpath or wpath in dpath.parents)
        if not in_ws:
            non_ws_files.append(src_rel)

    ver_cmd = ver_sec.get("command")
    if isinstance(ver_cmd, list) and ver_cmd and all(isinstance(x, str) and x for x in ver_cmd):
        verifier_argv = list(ver_cmd)
    elif (tests_dir / "test.sh").is_file():
        verifier_argv = ["/tests/test.sh"]
    elif (tests_dir / "test_outputs.py").is_file():
        verifier_argv = ["pytest", "-q", "/tests/test_outputs.py"]
    else:
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_LAYOUT", "tests/ must provide test.sh", task_id=task_id, field="tests")

    ver_env_raw: dict[str, str] = {}
    base_env_table = ver_env.get("env") if environment_mode == "separate" else env_sec.get("env")
    for tbl in (base_env_table, ver_sec.get("env")):
        if isinstance(tbl, dict):
            for k, v in tbl.items():
                ver_env_raw[str(k)] = str(v)
    ver_env_vars = _resolve_env_templates(ver_env_raw, task_id)

    agent_env_raw: dict[str, str] = {}
    for tbl in (env_sec.get("env"), sol_sec.get("env")):
        if isinstance(tbl, dict):
            for k, v in tbl.items():
                agent_env_raw[str(k)] = str(v)
    agent_env_vars = _resolve_env_templates(agent_env_raw, task_id)

    artifacts: list[str] = []
    artifact_targets: dict[str, str] = {}
    if isinstance(spec.get("artifacts"), list):
        for item in spec["artifacts"]:
            raw_src = item.get("source") if isinstance(item, dict) else item
            if isinstance(item, dict) and item.get("service") not in (None, "main"):
                raise HarborRefusalError("HARBOR_REFUSED_COMPOSE", "sidecar service artifacts are unsupported", task_id=task_id, field="artifacts")
            if isinstance(raw_src, str) and raw_src.strip():
                rel_a, abs_a = validate_artifact_relpath(raw_src.strip(), agent_workdir, task_id)
                artifacts.append(rel_a)
                artifact_targets[rel_a] = abs_a

    split = str(meta.get("split", "practice"))
    if split not in ("practice", "reserved"):
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_SPLIT", f"invalid split {split!r}", task_id=task_id)
    group_raw = str(meta.get("group") or meta.get("category") or task_id)
    group = re.sub(r"[^A-Za-z0-9._-]+", "-", group_raw).strip("-") or task_id

    eff_env_tbl = ver_env if (environment_mode == "separate" and has_ver_env_table) else env_sec
    cpus = float(eff_env_tbl.get("cpus") or env_sec.get("cpus") or 2.0)
    memory_mb = int(eff_env_tbl.get("memory_mb") or env_sec.get("memory_mb") or 2048)
    timeout_sec = int(float(ver_sec.get("timeout_sec", 120)))
    if cpus <= 0 or memory_mb <= 0 or timeout_sec <= 0:
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_LIMITS", "cpus, memory_mb, timeout_sec must be positive", task_id=task_id)

    return ResolvedHarborTask(
        task_id=task_id,
        split=split,
        group=group,
        docker_image=ver_img,
        image_id=ver_img_id,
        platform=ver_plat,
        workdir=ver_workdir,
        dockerfile_workdir=ver_df.workdir,
        user=ver_user,
        entrypoint=ver_entrypoint,
        dockerfile_entrypoint=list(ver_df.entrypoint),
        environment_mode=environment_mode,
        network_mode="none",
        cpus=cpus,
        memory_mb=memory_mb,
        timeout_sec=timeout_sec,
        env=dict(sorted(ver_env_vars.items())),
        verifier_argv=verifier_argv,
        artifacts=artifacts,
        artifact_targets=artifact_targets,
        dockerfile_sha256=ver_df_sha,
        agent_docker_image=agent_img,
        agent_image_id=agent_img_id,
        agent_platform=agent_plat,
        agent_workdir=agent_workdir,
        agent_user=agent_user,
        agent_env=dict(sorted(agent_env_vars.items())),
        agent_dockerfile_sha256=agent_df_sha,
        non_workspace_env_files=sorted(set(non_ws_files)),
    )



def extract_submission_artifacts(ws_root: Path, rel_artifacts: list[str]) -> dict[str, str | None]:
    """Extract SHA-256 digests of declared Harbor workspace artifacts."""
    out: dict[str, str | None] = {}
    for rel in rel_artifacts:
        if ".." in PurePosixPath(rel).parts or rel.startswith("/"):
            raise ValueError(f"escaping artifact path: {rel!r}")
        target = ws_root / rel
        if target.is_symlink():
            raise ValueError(f"refusing symlink artifact: {rel!r}")
        out[rel] = file_sha256(target) if target.is_file() else None
    return out


def parse_verifier_reward(logs_dir: Path, exit_code: int = 0) -> tuple[float, dict[str, object]]:
    """Map official Harbor /logs/verifier/reward.{txt,json} outputs into [0.0, 1.0]."""
    del exit_code
    txt_path = logs_dir / "reward.txt"
    json_path = logs_dir / "reward.json"
    if not txt_path.is_file() and not json_path.is_file():
        raise RuntimeError(
            "HARBOR_REWARD_MISSING: official verifier wrote neither /logs/verifier/reward.txt "
            "nor /logs/verifier/reward.json"
        )

    txt_val: float | None = None
    json_val: float | None = None
    metrics: dict[str, object] = {}

    if txt_path.is_file():
        raw = txt_path.read_text(encoding="utf-8").strip()
        try:
            txt_val = float(raw)
        except ValueError as exc:
            raise RuntimeError(f"HARBOR_REWARD_INVALID: non-numeric reward.txt {raw!r}") from exc
        if not math.isfinite(txt_val) or txt_val < 0.0 or txt_val > 1.0:
            raise RuntimeError(f"HARBOR_REWARD_INVALID: reward.txt {txt_val} outside [0.0, 1.0]")

    if json_path.is_file():
        doc = strict_json_loads(json_path.read_text(encoding="utf-8"))
        raw_r = doc.get("reward")
        if isinstance(raw_r, bool) or not isinstance(raw_r, (int, float)):
            raise RuntimeError("HARBOR_REWARD_INVALID: reward.json must contain numeric 'reward'")
        json_val = float(raw_r)
        if not math.isfinite(json_val) or json_val < 0.0 or json_val > 1.0:
            raise RuntimeError(f"HARBOR_REWARD_INVALID: reward.json {json_val} outside [0.0, 1.0]")
        for k, v in doc.items():
            if k != "reward" and (isinstance(v, (str, bool, int)) or (isinstance(v, float) and math.isfinite(v))):
                metrics[k] = v

    if txt_val is not None and json_val is not None and abs(txt_val - json_val) > 1e-6:
        raise RuntimeError(f"HARBOR_REWARD_CONFLICT: reward.txt ({txt_val}) != reward.json ({json_val})")

    chosen = json_val if json_val is not None else txt_val
    assert chosen is not None
    return round(chosen, 6), metrics


def parse_docker_inspect_execution(
    raw_inspect_stdout: str,
    *,
    container_name: str,
) -> tuple[dict[str, object], dict[str, object]]:
    """Build Execution record strictly from real `docker inspect` JSON output."""
    parsed = json.loads(raw_inspect_stdout)
    if not isinstance(parsed, list) or not parsed or not isinstance(parsed[0], dict):
        raise RuntimeError("HARBOR_INSPECT_INVALID: docker inspect did not return container JSON array")
    doc = parsed[0]
    cfg = doc.get("Config")
    host_cfg = doc.get("HostConfig")
    state = doc.get("State")
    image_id = str(doc.get("Image") or "")
    if not isinstance(cfg, dict) or not SHA256_ID_RE.match(image_id):
        raise RuntimeError(f"HARBOR_INSPECT_INVALID: missing Config or sha256 Image in docker inspect ({image_id!r})")

    raw_wd = str(cfg.get("WorkingDir") or "")
    eff_cwd = raw_wd if raw_wd else "/"
    raw_ep = cfg.get("Entrypoint") or []
    if not isinstance(raw_ep, list):
        raise RuntimeError("HARBOR_INSPECT_INVALID: Config.Entrypoint must be list or null")
    eff_ep = shlex.join([str(x) for x in raw_ep]) if raw_ep else ""
    raw_cmd = cfg.get("Cmd") or []
    eff_argv = [str(x) for x in raw_cmd] if isinstance(raw_cmd, list) else []
    eff_user = str(cfg.get("User") or "")
    eff_env: dict[str, str] = {}
    for item in cfg.get("Env") or []:
        if isinstance(item, str) and "=" in item:
            k, v = item.split("=", 1)
            eff_env[k] = v

    eff_net = str(host_cfg.get("NetworkMode") or "") if isinstance(host_cfg, dict) else ""
    if not isinstance(state, dict) or "ExitCode" not in state:
        raise RuntimeError("HARBOR_INSPECT_INVALID: missing State.ExitCode in docker inspect")
    exit_code = int(state["ExitCode"])

    eff_mounts: list[dict[str, object]] = []
    for m in doc.get("Mounts") or []:
        if isinstance(m, dict):
            eff_mounts.append({
                "source": str(m.get("Source") or ""),
                "target": str(m.get("Destination") or ""),
                "read_only": not bool(m.get("RW", True)),
            })

    service: dict[str, object] = {
        "name": "harbor-verifier",
        "container": container_name,
        "argv": eff_argv,
        "cwd": eff_cwd,
        "env": eff_env,
        "image_id": image_id,
        "exit_code": exit_code,
    }
    if eff_ep:
        service["entrypoint"] = eff_ep
    if eff_mounts:
        service["mounts"] = eff_mounts

    execution: dict[str, object] = {
        "cwd": eff_cwd,
        "env": eff_env,
        "image_id": image_id,
        "services": [service],
    }
    if eff_ep:
        execution["entrypoint"] = eff_ep
    if eff_mounts:
        execution["mounts"] = eff_mounts

    inspect_meta: dict[str, object] = {
        "effective_image": image_id,
        "effective_workdir": eff_cwd,
        "effective_user": eff_user,
        "effective_entrypoint": eff_ep,
        "effective_network_mode": eff_net,
    }
    return execution, inspect_meta
