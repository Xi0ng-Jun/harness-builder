#!/usr/bin/env python3
"""Build and lock the container images of a Harbor task dataset.

This is the standalone image preparation + locking step for Harbor datasets
such as adapters/harbor/testdata/upstream. It is deliberately separate from
acceptance: acceptance (TestHarborContainer) only compares live Docker image
IDs against the approved images.lock.json and never builds, pulls or rewrites
the lock.

Usage:
  python3 -B tools/prepare_harbor_images.py --source adapters/harbor/testdata/upstream
  python3 -B tools/prepare_harbor_images.py --source adapters/harbor/testdata/upstream --apply
  python3 -B tools/prepare_harbor_images.py --source DIR --no-build --apply
"""
from __future__ import annotations

import argparse
import hashlib
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
from dataclasses import dataclass
from pathlib import Path

SHA256_ID_RE = re.compile(r"^sha256:[0-9a-f]{64}$")
WORKER_VERIFIER_SHA256 = "ebb0e01607d82b2de1fab059f6603e1b1c09786b2093ae8e7d362681ab9a0413"
STARTUP_DOCKERFILE_SHA256 = "da848742cf1e9225a223def27d46817135628bd2e81b0a6801d457b846d8d2e1"
STARTUP_SCRIPT_SHA256 = "38296cc29ab4abac6b971ceae3717bb1e9b7b3f644ff1230bfa8b04abdbf4421"


def fail(msg: str) -> "None":
    print(f"error: {msg}", file=sys.stderr)
    raise SystemExit(1)


def sha256_file(path: Path) -> str:
    h = hashlib.sha256()
    h.update(path.read_bytes())
    return h.hexdigest()


def docker_bin() -> str:
    found = shutil.which("docker")
    if not found:
        fail("docker CLI not found on PATH; install Docker before preparing images")
    return found


def run_docker(docker: str, *args: str) -> str:
    proc = subprocess.run([docker, *args], capture_output=True, text=True)
    if proc.returncode != 0:
        detail = (proc.stderr or proc.stdout).strip()
        fail(f"docker {' '.join(args)} failed: {detail}")
    return proc.stdout.strip()


def inspect_image(docker: str, ref: str) -> tuple[str, str]:
    # Docker can omit Variant entirely, which makes even {{if .Variant}} fail.
    try:
        docs = json.loads(run_docker(docker, "image", "inspect", ref))
    except json.JSONDecodeError:
        fail(f"docker image inspect returned invalid JSON for {ref!r}")
    if not isinstance(docs, list) or len(docs) != 1 or not isinstance(docs[0], dict):
        fail(f"expected one inspected image for {ref!r}")
    doc = docs[0]
    image_id = doc.get("Id")
    if not isinstance(image_id, str) or not SHA256_ID_RE.fullmatch(image_id):
        fail(f"docker image {ref!r} has an invalid image ID")
    parts = [doc.get("Os"), doc.get("Architecture")]
    variant = doc.get("Variant")
    if variant not in (None, ""):
        parts.append(variant)
    if not all(isinstance(p, str) and re.fullmatch(r"[a-z0-9._-]+", p) for p in parts):
        fail(f"docker image {ref!r} has a missing or invalid platform")
    return image_id, "/".join(parts)


def task_dirs(source: Path) -> list[Path]:
    if (source / "task.toml").is_file():
        return [source]
    found = sorted(
        p for p in source.iterdir()
        if p.is_dir() and not p.name.startswith(".") and (p / "task.toml").is_file()
    )
    if not found:
        fail(f"no Harbor task.toml found under {source}")
    return found


def load_lock(path: Path) -> dict[str, dict]:
    if not path.is_file():
        return {}
    doc = json.loads(path.read_text(encoding="utf-8"))
    images = doc.get("images")
    return images if isinstance(images, dict) else {}


def build_image(docker: str, tag: str, dockerfile: Path, no_build: bool, *, offline: bool = False) -> None:
    if no_build:
        return
    # A private tar extraction can turn Git 100755 into 0700. The upstream
    # chmod +x restores execute, not read access for a non-owner interpreter.
    if sha256_file(dockerfile) == STARTUP_DOCKERFILE_SHA256:
        script = dockerfile.parent / "entrypoint.sh"
        if script.is_symlink() or not script.is_file() or sha256_file(script) != STARTUP_SCRIPT_SHA256:
            fail("unexpected upstream entrypoint.sh; check the source digest")
        with tempfile.TemporaryDirectory(prefix="hb-startup-") as tmp:
            context = Path(tmp)
            shutil.copyfile(dockerfile, context / "Dockerfile")
            shutil.copyfile(script, context / script.name)
            (context / script.name).chmod(0o755)
            return run_build(docker, tag, context / "Dockerfile", offline)
    run_build(docker, tag, dockerfile, offline)


def run_build(docker: str, tag: str, dockerfile: Path, offline: bool) -> None:
    cmd = [docker, "build"]
    if offline:
        cmd.append("--network=none")
    cmd.extend(["-t", tag, "-f", str(dockerfile), str(dockerfile.parent)])
    proc = subprocess.run(cmd, capture_output=True, text=True)
    if proc.returncode != 0:
        fail(f"docker build {tag} from {dockerfile} failed: {(proc.stderr or proc.stdout).strip()}")


@dataclass
class OfflineVerifier:
    source: Path
    wheelhouse: Path
    recipe: bytes
    wheels: dict[str, str]

    @classmethod
    def plan(cls, tasks: list[Path], wheelhouse: Path) -> OfflineVerifier:
        verifiers = [t / "tests/Dockerfile" for t in tasks if (t / "tests/Dockerfile").is_file()]
        if len(verifiers) != 1 or verifiers[0].parent.parent.name != "secure-python-worker":
            fail("--verifier-wheelhouse requires secure-python-worker as the only separate verifier")
        source = verifiers[0]
        raw = source.read_bytes()
        if hashlib.sha256(raw).hexdigest() != WORKER_VERIFIER_SHA256:
            fail("unsupported secure-python-worker verifier Dockerfile; check upstream digest")
        if wheelhouse.is_symlink() or not wheelhouse.is_dir():
            fail("expected a local wheelhouse directory")
        wheels = {}
        for path in sorted(wheelhouse.iterdir()):
            if path.is_symlink() or not path.is_file() or path.suffix != ".whl":
                fail(f"expected only regular .whl files in wheelhouse, got {path.name!r}")
            wheels[path.name] = sha256_file(path)
        if not any(name.lower().startswith("harbor_rewardkit-") for name in wheels):
            fail("wheelhouse lacks a harbor-rewardkit wheel")
        # Only change pip's package source. The original requirement and scoring files are unchanged.
        recipe = raw.replace(b"RUN pip install ",
                             b"RUN --mount=type=bind,source=wheelhouse,target=/wheels,readonly "
                             b"pip install --no-index --find-links=/wheels ", 1)
        return cls(source, wheelhouse, recipe, wheels)

    def metadata(self) -> dict:
        return {"dockerfile_sha256": hashlib.sha256(self.recipe).hexdigest(), "wheels": self.wheels}

    def build(self, docker: str, tag: str) -> None:
        with tempfile.TemporaryDirectory(prefix="hb-verifier-") as tmp:
            context = Path(tmp)
            (context / "Dockerfile").write_bytes(self.recipe)
            for name in ("test.sh", "check.py"):
                shutil.copy2(self.source.parent / name, context / name)
            (context / "wheelhouse").mkdir()
            for name, digest in self.wheels.items():
                dest = context / "wheelhouse" / name
                shutil.copyfile(self.wheelhouse / name, dest)
                if sha256_file(dest) != digest:
                    fail(f"wheel changed after planning: {name}")
            build_image(docker, tag, context / "Dockerfile", False, offline=True)


def image_tags(task_id: str, existing: dict, namespace: str) -> tuple[str, str]:
    if namespace:
        return f"local/{namespace}/{task_id}:locked", f"local/{namespace}/{task_id}-verifier:locked"
    return (str(existing.get("docker_image") or f"local/harbor-{task_id}:locked"),
            str(existing.get("verifier_docker_image") or f"local/harbor-{task_id}-verifier:locked"))


def lock_task(docker: str, task_dir: Path, existing: dict, no_build: bool, namespace: str,
              offline: OfflineVerifier | None = None) -> tuple[str, dict]:
    task_id = task_dir.name
    entry: dict[str, object] = {}
    env_df = task_dir / "environment" / "Dockerfile"
    ver_df = task_dir / "tests" / "Dockerfile"

    tag, vtag = image_tags(task_id, existing, namespace)
    if env_df.is_file():
        build_image(docker, tag, env_df, no_build)
        image_id, platform = inspect_image(docker, tag)
        entry.update({
            "docker_image": tag,
            "image_id": image_id,
            "platform": platform,
            "dockerfile_sha256": sha256_file(env_df),
        })
    elif existing.get("image_id"):
        # Digest-pinned prebuilt image without a Dockerfile: only verify it.
        image_id = str(existing["image_id"])
        if not SHA256_ID_RE.match(image_id):
            fail(f"task {task_id}: existing image_id is not sha256:<64hex>")
        entry.update({
            "docker_image": str(existing.get("docker_image") or image_id),
            "image_id": image_id,
            "platform": str(existing.get("platform") or "linux/amd64"),
        })
        if existing.get("dockerfile_sha256"):
            entry["dockerfile_sha256"] = existing["dockerfile_sha256"]
    else:
        fail(f"task {task_id}: no environment/Dockerfile and no locked image_id")

    if ver_df.is_file():
        if offline:
            if offline.source != ver_df or sha256_file(ver_df) != WORKER_VERIFIER_SHA256:
                fail("verifier Dockerfile changed after planning")
            offline.build(docker, vtag)
            entry["verifier_offline_build"] = offline.metadata()
        else:
            build_image(docker, vtag, ver_df, no_build)
        vid, vplat = inspect_image(docker, vtag)
        entry.update({
            "verifier_docker_image": vtag,
            "verifier_image_id": vid,
            "verifier_platform": vplat,
            "verifier_dockerfile_sha256": WORKER_VERIFIER_SHA256 if offline else sha256_file(ver_df),
        })
    return task_id, entry


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--source", required=True, help="Harbor dataset directory (contains task dirs or one task.toml)")
    parser.add_argument("--apply", action="store_true", help="write the refreshed images.lock.json next to the dataset")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--no-build", action="store_true", help="do not build; only inspect and lock already-loaded images")
    mode.add_argument("--verifier-wheelhouse", type=Path, help="build the upstream secure-python-worker verifier offline using local wheels")
    parser.add_argument("--namespace", default="", help="dedicated local image tag prefix for an isolated acceptance run")
    args = parser.parse_args()
    if args.namespace and not re.fullmatch(r"[a-z0-9]+(?:-[a-z0-9]+)*", args.namespace):
        parser.error("--namespace must be a lowercase slug")

    source = Path(args.source).resolve()
    lock_path = source / "images.lock.json"
    existing_images = load_lock(lock_path)
    tasks = task_dirs(source)
    offline = OfflineVerifier.plan(tasks, args.verifier_wheelhouse) if args.verifier_wheelhouse else None
    if not args.apply:
        actions = []
        for task in tasks:
            existing = existing_images.get(task.name, {})
            tags = image_tags(task.name, existing, args.namespace)
            for folder, tag in zip(("environment", "tests"), tags):
                df = task / folder / "Dockerfile"
                if df.is_file():
                    actions.append({"action": "inspect" if args.no_build else "build+inspect",
                                    "dockerfile": str(df), "tag": tag})
                    if offline and df == offline.source:
                        actions[-1]["verifier_offline_build"] = offline.metadata()
                elif folder == "environment":
                    actions.append({"action": "verify-pin", "task": task.name, "image_id": existing.get("image_id")})
        print(json.dumps({"preview": True, "lock": str(lock_path), "actions": actions}, indent=2))
        return 0
    docker = docker_bin()

    images: dict[str, dict] = {}
    for task_dir in tasks:
        task_id, entry = lock_task(docker, task_dir, existing_images.get(task_dir.name, {}),
                                   args.no_build, args.namespace, offline)
        images[task_id] = entry

    doc = {"schema": 1, "images": images}
    rendered = json.dumps(doc, indent=2, sort_keys=False) + "\n"
    tmp = lock_path.with_name(f".images.lock.{os.getpid()}.tmp")
    tmp.write_text(rendered, encoding="utf-8")
    os.chmod(tmp, 0o644)
    os.replace(tmp, lock_path)
    print(f"locked {len(images)} Harbor image set(s) into {lock_path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
