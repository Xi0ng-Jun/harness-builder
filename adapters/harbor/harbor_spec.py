"""Harbor task specification parser, capability gate, and reward validator.

Stdlib-only Python 3 module backing adapters/harbor/{prepare,score}.
Refuses live internet, multi-container compose topologies, privileged containers,
non-replayable external state, and unlocked container images with structured codes.
"""
from __future__ import annotations

from dataclasses import dataclass
import hashlib
import json
import math
import os
from pathlib import Path, PurePosixPath
import re
import sys
import tomllib

IDENT_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
SHA256_ID_RE = re.compile(r"^sha256:[0-9a-f]{64}$")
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
class ResolvedHarborTask:
    task_id: str
    split: str
    group: str
    docker_image: str
    image_id: str
    platform: str
    workdir: str
    user: str
    cpus: float
    memory_mb: int
    timeout_sec: int
    env: dict[str, str]
    verifier_argv: list[str]
    artifacts: list[str]
    dockerfile_sha256: str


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


def _validate_container_workdir(workdir: str, task_id: str) -> str:
    p = PurePosixPath(workdir)
    if not workdir.startswith("/") or ".." in p.parts or str(p) == "/":
        raise HarborRefusalError(
            "HARBOR_REFUSED_INVALID_WORKDIR",
            f"workdir {workdir!r} must be a non-root clean absolute container path",
            task_id=task_id,
            field="environment.workdir",
        )
    return str(p)


def _check_no_symlinks(root: Path, task_id: str) -> None:
    if root.is_symlink():
        raise HarborRefusalError(
            "HARBOR_REFUSED_NON_REPLAYABLE",
            f"task directory {root} is a symbolic link",
            task_id=task_id,
        )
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


def validate_artifact_relpath(raw_artifact: str, workdir: str, task_id: str) -> str:
    """Normalize a Harbor artifact path into a safe workspace-relative path."""
    wpath = PurePosixPath(workdir)
    apath = PurePosixPath(raw_artifact)
    if raw_artifact.startswith("/"):
        try:
            rel = apath.relative_to(wpath)
        except ValueError as exc:
            raise HarborRefusalError(
                "HARBOR_REFUSED_INVALID_ARTIFACT",
                f"artifact {raw_artifact!r} lies outside container workdir {workdir!r}",
                task_id=task_id,
                field="artifacts",
            ) from exc
    else:
        rel = apath
    if not rel.parts or rel == PurePosixPath(".") or ".." in rel.parts:
        raise HarborRefusalError(
            "HARBOR_REFUSED_INVALID_ARTIFACT",
            f"artifact {raw_artifact!r} must resolve to a non-escaping relative path inside workdir",
            task_id=task_id,
            field="artifacts",
        )
    return rel.as_posix()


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
        raise HarborRefusalError(
            "HARBOR_REFUSED_INVALID_LAYOUT",
            f"no Harbor task.toml found in {source}",
        )
    return found


def _resolve_locked_image(
    task_id: str,
    docker_image: str,
    dockerfile_path: Path | None,
    locks: dict[str, dict[str, object]],
) -> tuple[str, str, str, str]:
    dockerfile_sha = file_sha256(dockerfile_path) if (dockerfile_path and dockerfile_path.is_file()) else ""
    lock_entry = locks.get(task_id) or (locks.get(docker_image) if docker_image else None)

    if lock_entry is not None:
        img_tag = str(lock_entry.get("docker_image") or docker_image or f"local/harbor-{task_id}:locked")
        image_id = str(lock_entry.get("image_id") or "")
        platform = str(lock_entry.get("platform") or "linux/amd64")
        if not SHA256_ID_RE.match(image_id):
            raise HarborRefusalError(
                "HARBOR_REFUSED_IMAGE_UNLOCKED",
                f"images.lock.json entry for {task_id!r} lacks immutable sha256:<64hex> image_id",
                task_id=task_id,
                field="images.lock.json",
            )
        locked_df_sha = str(lock_entry.get("dockerfile_sha256") or "")
        if dockerfile_sha and locked_df_sha != dockerfile_sha:
            raise HarborRefusalError(
                "HARBOR_REFUSED_IMAGE_UNLOCKED",
                f"Dockerfile SHA-256 mismatch for {task_id!r}: got {dockerfile_sha}, lock pins {locked_df_sha}",
                task_id=task_id,
                field="environment/Dockerfile",
            )
        return img_tag, image_id, platform, dockerfile_sha

    if docker_image and "@sha256:" in docker_image and not dockerfile_sha:
        digest = "sha256:" + docker_image.split("@sha256:", 1)[1]
        if SHA256_ID_RE.match(digest):
            return docker_image, digest, "linux/amd64", ""

    raise HarborRefusalError(
        "HARBOR_REFUSED_IMAGE_UNLOCKED",
        f"task {task_id!r} requires a prebuilt image lock entry in images.lock.json "
        "(offline runtime never runs docker build or docker pull)",
        task_id=task_id,
        field="environment.docker_image",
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
    ver_sec = spec.get("verifier") if isinstance(spec.get("verifier"), dict) else {}
    ver_env = ver_sec.get("environment") if isinstance(ver_sec.get("environment"), dict) else {}

    if _is_truthy(spec.get("steps")):
        raise HarborRefusalError(
            "HARBOR_REFUSED_NON_REPLAYABLE",
            "multi-step interactive Harbor tasks ([[steps]]) are not replayable in single-trial isolation",
            task_id=task_id,
            field="steps",
        )
    for sec_name, sec in (("task", spec), ("metadata", meta), ("environment", env_sec), ("verifier", ver_sec)):
        if sec.get("replayable") is False:
            raise HarborRefusalError(
                "HARBOR_REFUSED_NON_REPLAYABLE",
                f"[{sec_name}] replayable = false explicitly marks non-replayable state",
                task_id=task_id,
                field=f"{sec_name}.replayable",
            )
        for bad_state in ("external_state", "stateful_external", "live_judge", "webhook_url", "shared_state"):
            if _is_truthy(sec.get(bad_state)):
                raise HarborRefusalError(
                    "HARBOR_REFUSED_NON_REPLAYABLE",
                    f"[{sec_name}] {bad_state} requires non-replayable external state",
                    task_id=task_id,
                    field=f"{sec_name}.{bad_state}",
                )

    os_name = str(env_sec.get("os", "linux")).lower()
    if os_name != "linux":
        raise HarborRefusalError(
            "HARBOR_REFUSED_NON_REPLAYABLE",
            f"[environment] os = {os_name!r}; only Linux container tasks are supported",
            task_id=task_id,
            field="environment.os",
        )

    for sec_name, sec in (
        ("environment", env_sec),
        ("agent", agent_sec),
        ("verifier", ver_sec),
        ("verifier.environment", ver_env),
    ):
        for net_key in ("allow_internet", "allowed_hosts", "mcp_servers"):
            if _is_truthy(sec.get(net_key)):
                raise HarborRefusalError(
                    "HARBOR_REFUSED_INTERNET",
                    f"[{sec_name}] {net_key} requires live internet or external network hosts",
                    task_id=task_id,
                    field=f"{sec_name}.{net_key}",
                )
        net_mode = sec.get("network_mode")
        if net_mode is not None and str(net_mode) not in ("none", "no-network"):
            raise HarborRefusalError(
                "HARBOR_REFUSED_INTERNET",
                f"[{sec_name}] network_mode = {net_mode!r} requires network access",
                task_id=task_id,
                field=f"{sec_name}.network_mode",
            )
        for comp_key in ("compose_file", "docker_compose", "services", "sidecars", "extra_hosts"):
            if _is_truthy(sec.get(comp_key)):
                raise HarborRefusalError(
                    "HARBOR_REFUSED_COMPOSE",
                    f"[{sec_name}] {comp_key} declares extra compose services or sidecars",
                    task_id=task_id,
                    field=f"{sec_name}.{comp_key}",
                )
        for priv_key in ("privileged", "docker_socket", "cap_add", "devices"):
            if _is_truthy(sec.get(priv_key)):
                raise HarborRefusalError(
                    "HARBOR_REFUSED_PRIVILEGED",
                    f"[{sec_name}] {priv_key} requires privileged container capabilities",
                    task_id=task_id,
                    field=f"{sec_name}.{priv_key}",
                )
        for host_ns in ("pid_mode", "ipc_mode"):
            if str(sec.get(host_ns, "")) == "host":
                raise HarborRefusalError(
                    "HARBOR_REFUSED_PRIVILEGED",
                    f"[{sec_name}] {host_ns} = 'host' escapes container namespace isolation",
                    task_id=task_id,
                    field=f"{sec_name}.{host_ns}",
                )
        for mnt_key in ("volumes", "mounts"):
            if _is_truthy(sec.get(mnt_key)):
                raise HarborRefusalError(
                    "HARBOR_REFUSED_NON_REPLAYABLE",
                    f"[{sec_name}] {mnt_key} requests arbitrary host bind mounts",
                    task_id=task_id,
                    field=f"{sec_name}.{mnt_key}",
                )

    instr_path = task_dir / "instruction.md"
    if not instr_path.is_file() or not instr_path.read_text(encoding="utf-8").strip():
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_LAYOUT", "missing or empty instruction.md", task_id=task_id)
    tests_dir = task_dir / "tests"
    if not tests_dir.is_dir():
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_LAYOUT", "missing tests/ directory", task_id=task_id)

    workdir = _validate_container_workdir(str(env_sec.get("workdir", "/workspace")), task_id)
    user = str(ver_env.get("user") or env_sec.get("user") or "1000:1000").strip() or "1000:1000"

    raw_img = str(ver_env.get("docker_image") or env_sec.get("docker_image") or "").strip()
    df_path = task_dir / "environment" / "Dockerfile"
    docker_image, image_id, platform, df_sha = _resolve_locked_image(
        task_id, raw_img, df_path if df_path.is_file() else None, locks
    )

    ver_cmd = ver_sec.get("command")
    if isinstance(ver_cmd, list) and ver_cmd and all(isinstance(x, str) and x for x in ver_cmd):
        verifier_argv = list(ver_cmd)
    elif (tests_dir / "test.sh").is_file():
        verifier_argv = ["/bin/sh", "/tests/test.sh"]
    elif (tests_dir / "test_outputs.py").is_file():
        verifier_argv = ["pytest", "-q", "/tests/test_outputs.py"]
    else:
        raise HarborRefusalError(
            "HARBOR_REFUSED_INVALID_LAYOUT",
            "tests/ must provide test.sh, test_outputs.py, or [verifier].command argv",
            task_id=task_id,
            field="tests",
        )

    env_vars: dict[str, str] = {}
    for raw_env in (env_sec.get("env"), ver_env.get("env")):
        if isinstance(raw_env, dict):
            for k, v in raw_env.items():
                env_vars[str(k)] = str(v)

    artifacts: list[str] = []
    if isinstance(spec.get("artifacts"), list):
        for item in spec["artifacts"]:
            if isinstance(item, str) and item.strip():
                artifacts.append(validate_artifact_relpath(item.strip(), workdir, task_id))

    split = str(meta.get("split", "practice"))
    if split not in ("practice", "reserved"):
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_SPLIT", f"invalid split {split!r}", task_id=task_id)
    group_raw = str(meta.get("group") or meta.get("category") or task_id)
    group = re.sub(r"[^A-Za-z0-9._-]+", "-", group_raw).strip("-") or task_id

    cpus = float(env_sec.get("cpus", 2.0))
    memory_mb = int(env_sec.get("memory_mb", 2048))
    timeout_sec = int(ver_sec.get("timeout_sec", 120))
    if cpus <= 0 or memory_mb <= 0 or timeout_sec <= 0:
        raise HarborRefusalError("HARBOR_REFUSED_INVALID_LIMITS", "cpus, memory_mb, timeout_sec must be positive", task_id=task_id)

    return ResolvedHarborTask(
        task_id=task_id,
        split=split,
        group=group,
        docker_image=docker_image,
        image_id=image_id,
        platform=platform,
        workdir=workdir,
        user=user,
        cpus=cpus,
        memory_mb=memory_mb,
        timeout_sec=timeout_sec,
        env=dict(sorted(env_vars.items())),
        verifier_argv=verifier_argv,
        artifacts=artifacts,
        dockerfile_sha256=df_sha,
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
    del exit_code  # reward file is authoritative in Harbor; missing file is an infra error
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
