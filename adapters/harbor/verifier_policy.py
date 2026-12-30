"""Operator-approved Docker policy for the reviewed RewardKit worker verifier."""

import hashlib
import json
from pathlib import Path
import re
import subprocess


# This file belongs to the trusted adapter (and its pack hash), NOT the dataset.
APPROVAL = Path(__file__).resolve().with_name("rewardkit-worker.image")
# Worker._copy_in, identity drop and cleanup of the new uid's private scratch.
CAPS = ("CHOWN", "SETGID", "SETUID", "DAC_OVERRIDE")
TESTS = {
    "test.sh": "961852141e572e3ee27b71bb40a052ff7b510e18b1de8d6e3bce57dcf43f8337",
    "check.py": "1a79e9e57d54601d805f48d1c71364a9321b7105ab7798d36bab5538116050db",
}
TASK = "e4edd71492b0ff6dba051ed4d278112c9114f00abb9fae65efbfddc332eaee13"


def worker_profile(task_file: Path, *, separate: bool, image: str) -> bool:
    approved = not APPROVAL.is_symlink() and APPROVAL.is_file() and APPROVAL.read_text().strip() == image
    if hashlib.sha256(task_file.read_bytes()).hexdigest() != TASK:
        if approved:
            raise RuntimeError("HARBOR_WORKER_POLICY: task definition differs from reviewed worker")
        return False
    if not separate or not approved or not re.fullmatch(r"sha256:[0-9a-f]{64}", image):
        raise RuntimeError("HARBOR_WORKER_APPROVAL_REQUIRED: approve the separate verifier image in the adapter")
    return True


def worker_options(tests: Path, uploads: list[tuple[Path, str]]) -> list[str]:
    # Verify the actual staged inputs, not just the task name or a source lock.
    if (set(p.name for p in tests.iterdir()) != TESTS.keys() or any(
            (tests / name).is_symlink() or not (tests / name).is_file()
            or hashlib.sha256((tests / name).read_bytes()).hexdigest() != digest
            for name, digest in TESTS.items())):
        raise RuntimeError("HARBOR_WORKER_POLICY: unapproved verifier scripts")
    if len(uploads) > 1 or any(dst != "/app/solution.py" or src.is_symlink() or not src.is_file()
                               for src, dst in uploads):
        raise RuntimeError("HARBOR_WORKER_POLICY: unexpected artifact")
    return [arg for cap in CAPS for arg in ("--cap-add", cap)]


def verify_worker_container(docker: str, cid: str, image: str) -> None:
    raw = subprocess.run([docker, "inspect", cid], capture_output=True, check=True, timeout=15)
    doc, = json.loads(raw.stdout)
    cfg, host = doc["Config"], doc["HostConfig"]
    caps = {name.upper().removeprefix("CAP_") for name in host["CapAdd"] or []}
    if (doc["Id"] != cid or doc["Image"] != image or doc["State"]["Status"] != "created"
            or cfg.get("User", "") not in ("", "0", "root", "0:0") or cfg.get("Entrypoint") or doc["Mounts"]
            or host["Privileged"] is not False or host["NetworkMode"] != "none"
            or host["CapDrop"] != ["ALL"] or caps != set(CAPS)
            or not any(opt in ("no-new-privileges", "no-new-privileges=true") for opt in host["SecurityOpt"] or [])):
        raise RuntimeError("HARBOR_WORKER_POLICY: unexpected Docker configuration before start")
