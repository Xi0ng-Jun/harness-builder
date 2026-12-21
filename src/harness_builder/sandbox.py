"""Native developer workspace layout and process launcher. No OS isolation."""
from __future__ import annotations

import os
import shutil
import subprocess
import uuid
from dataclasses import dataclass
from pathlib import Path

from .harness_repo import remove_tree
from .runtime import PRODUCT_MOUNT
from .scenario import CommandResult, call

PACKAGE = Path(__file__).parent
FORWARD_PORT = 8790  # inside the container's own network namespace; nothing else uses it

HB_WRAPPER = """#!/bin/sh
exec "${HB_PYTHON:-python3}" "$(dirname "$0")/hb_client.py" "$@"
"""

HB_START = """#!/bin/sh
# Start of every sandbox session: put hb on PATH, start the model forwarder if the
# model exit is a socket, then run the developer agent's command.
if [ -z "$HB_PYTHON" ]; then HB_PYTHON=$(command -v python3); export HB_PYTHON; fi
PATH="$HB_BIN:$PATH"; export PATH
if [ -n "$HB_MODEL_SOCKET" ]; then
  "$HB_PYTHON" "$HB_BIN/hb_forward.py" "$HB_MODEL_SOCKET" "$HB_FORWARD_PORT" &
  i=0
  while [ $i -lt 100 ]; do
    "$HB_PYTHON" -c "import socket,sys; socket.create_connection(('127.0.0.1', int(sys.argv[1])), 1)" "$HB_FORWARD_PORT" 2>/dev/null && break
    i=$((i+1)); sleep 0.1
  done
fi
exec "$@"
"""


@dataclass
class Layout:
    """Host-side directories of one session."""
    bin: Path          # hb, hb_client.py, hb_forward.py, hb-start
    brief: Path        # the initial instructions (a file)
    requests: Path
    responses: Path
    materials: Path
    tasks: Path        # one subdirectory per practice task
    records: Path      # the dev area: runs/, scores/, enters/
    versions: Path
    workspace: Path
    socket_dir: Path | None = None
    researchers: Path | None = None


def install_bin(bin_dir: Path, *, developer: Path | None = None) -> None:
    bin_dir.mkdir(parents=True, exist_ok=True)
    for name, text in (("hb", HB_WRAPPER), ("hb-start", HB_START)):
        (bin_dir / name).write_text(text)
        (bin_dir / name).chmod(0o755)
    shutil.copy(PACKAGE / "client.py", bin_dir / "hb_client.py")
    shutil.copy(PACKAGE / "forward.py", bin_dir / "hb_forward.py")
    # Frozen adapters keep read-only directory modes across session restarts.
    target = bin_dir / "developer"
    if target.is_symlink():
        raise ValueError('Developer adapter directory cannot be a link')
    remove_tree(target)
    if target.exists():
        raise OSError(f'Cannot replace previous developer adapter: {target}')
    if developer is not None:
        shutil.copytree(developer, target,
                        ignore=shutil.ignore_patterns("__pycache__", "*.pyc", "*.pyo"))


class LocalSandbox:
    kind = "local"
    needs_socket = False

    def __init__(self, python: str | None = None, *, product_runtime: Path | None = None):
        import sys
        self.python = python or sys.executable
        self.product_runtime = product_runtime

    def view(self, lay: Layout) -> dict:
        return {"brief": str(lay.brief), "workspace": str(lay.workspace),
                "materials": str(lay.materials), "tasks": str(lay.tasks),
                "records": str(lay.records), "versions": str(lay.versions),
                "ops": str(lay.requests.parent), "bin": str(lay.bin)}

    def run(self, lay: Layout, command: list[str], env: dict, model_url: str,
            logs: Path, timeout: float | None, hidden_env: tuple[str, ...] = ()) -> dict:
        v = self.view(lay)
        full = self.environment(hidden_env)
        full.update(env)
        full.update({"HB_" + k.upper(): val for k, val in v.items()})
        full.update(HB_MODEL_URL=model_url, HB_PYTHON=self.python, HB_SANDBOX=self.kind)
        if self.product_runtime is not None:
            home = lay.workspace / ".home"
            home.mkdir(exist_ok=True)
            full.update(HOME=str(home), HB_DEVELOPER_RUNTIME=str(self.product_runtime))
        r = call(["sh", str(lay.bin / "hb-start"), *command], cwd=lay.workspace, env=full,
                 logs=logs, name="agent", timeout=timeout)
        return {"result": r, "detail": {"kind": self.kind}}

    def environment(self, hidden_env):
        return {k: val for k, val in os.environ.items()
                if not k.startswith('HB_') and k not in hidden_env}


class NativeWorkspace(LocalSandbox):
    kind = 'trusted-native'

    def environment(self, hidden_env):
        from .portable import environment
        return environment()
