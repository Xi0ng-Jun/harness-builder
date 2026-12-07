"""Install built-in agent product runtimes (claude-code, dsh, codex) via Docker."""
from __future__ import annotations

import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
from tempfile import TemporaryDirectory
from typing import Mapping, TextIO
from urllib.parse import urlsplit

from . import runtime
from .project_paths import ConfigError

NODE_IMAGE = "node:24.20.0-bookworm-slim"
NODE_VERSION = "v24.20.0"

CLAUDE_CODE_PACKAGE = "@anthropic-ai/claude-code@2.1.302"
CODEX_PACKAGE = "@openai/codex@0.169.0"
DSH_PACKAGE = "@deepseek-ai/dsh@0.2.2-rc.3"
DSH_TGZ = "deepseek-ai-dsh-0.2.2-rc.3.tgz"
DSH_SRI = (
    "S+4oUYVKWuc1SCMMp1mpUa2llxVy0o9gIgp7TDg/Ea7PuvXVkAfnykqSH1/oDXVB+y5VzEm0QIJulo1LIB3qRg=="
)

PROXY_VARS = (
    "http_proxy",
    "https_proxy",
    "HTTP_PROXY",
    "HTTPS_PROXY",
    "no_proxy",
    "NO_PROXY",
    "NODE_TLS_REJECT_UNAUTHORIZED",
    "npm_config_strict_ssl",
)
_SECRET_PROXY_VARS = ("http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY")
_USERINFO_RE = re.compile(r"([A-Za-z][A-Za-z0-9+.-]*://)([^/@\s]+)@")

_CHECK_DSH_TREE_JS = """\
import { readdirSync, readlinkSync, realpathSync, statSync } from 'node:fs'
import { isAbsolute, join, relative } from 'node:path'
const root = realpathSync(process.argv[2]);
if (!statSync(join(root, 'node_modules'), {throwIfNoEntry:false})?.isDirectory())
  throw Error('use npm install --global --prefix NEW_PREFIX, not a hoisted local install');
function walk(dir) {
  for (const entry of readdirSync(dir, {withFileTypes:true})) {
    const p = join(dir, entry.name);
    if (['.git','.npmrc','.env','.credentials.yaml'].includes(entry.name))
      throw Error('unexpected private metadata in package installation: ' + p);
    if (entry.isSymbolicLink()) {
      const rel = relative(root, realpathSync(p));
      if (isAbsolute(readlinkSync(p)) || rel === '..' || rel.startsWith('../'))
        throw Error('nonportable dependency link: ' + p);
    } else if (entry.isDirectory()) walk(p);
    else if (!entry.isFile()) throw Error('unexpected special file: ' + p);
  }
}
walk(root);
"""


def _scrub(text: str, env: Mapping[str, str]) -> str:
    if not text:
        return text
    secrets: list[str] = []
    for k in _SECRET_PROXY_VARS:
        val = env.get(k)
        if not val:
            continue
        secrets.append(val)
        parsed = urlsplit(val)
        if parsed.password:
            secrets.append(parsed.password)
        if parsed.username:
            secrets.append(parsed.username)
    out = text
    for secret in sorted({s for s in secrets if len(s) >= 3}, key=len, reverse=True):
        out = out.replace(secret, "<redacted>")
    return _USERINFO_RE.sub(r"\1***@", out)


def _validate_dest(dest: str | Path) -> Path:
    raw = str(dest)
    if not raw.strip():
        raise ConfigError("destination path cannot be empty")
    if ":" in raw or "$" in raw:
        raise ConfigError(
            f"{raw}: contains ':' or '$', which a Docker Compose mount cannot express; "
            "choose another destination path"
        )
    given = Path(raw).expanduser()
    if ":" in str(given) or "$" in str(given):
        raise ConfigError(
            f"{given}: contains ':' or '$', which a Docker Compose mount cannot express; "
            "choose another destination path"
        )
    if given.is_symlink():
        raise ConfigError(
            f"{given} exists and is a symbolic link to {os.readlink(given)}; "
            "choose a new or empty directory"
        )
    resolved = given.resolve()
    if ":" in str(resolved) or "$" in str(resolved):
        raise ConfigError(
            f"{resolved}: contains ':' or '$', which a Docker Compose mount cannot express; "
            "choose another destination path"
        )
    if resolved.is_symlink():
        raise ConfigError(
            f"{resolved} exists and is a symbolic link; choose a new or empty directory"
        )
    if resolved.exists():
        if not resolved.is_dir():
            raise ConfigError(
                f"{resolved} exists and is a file; choose a new or empty directory"
            )
        if any(resolved.iterdir()):
            raise ConfigError(
                f"{resolved} exists and is not empty; choose a new or empty directory"
            )
    return resolved


def _client_env(env: Mapping[str, str] | None) -> tuple[dict[str, str], list[str]]:
    client = dict(os.environ if env is None else env)
    if client.get("NODE_TLS_REJECT_UNAUTHORIZED") == "0":
        client["npm_config_strict_ssl"] = "false"
    names = [k for k in PROXY_VARS if k in client]
    return client, names


def _run_streamed(
    argv: list[str],
    *,
    env: Mapping[str, str],
    stream: TextIO,
    scrub_env: Mapping[str, str],
) -> tuple[int, str]:
    tail: list[str] = []
    proc = subprocess.Popen(
        argv,
        env=dict(env),
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        errors="replace",
    )
    assert proc.stdout is not None
    for line in proc.stdout:
        clean = _scrub(line, scrub_env)
        stream.write(clean)
        stream.flush()
        tail.append(clean)
        if len(tail) > 40:
            tail.pop(0)
    rc = proc.wait()
    return rc, "".join(tail).strip()


def _run_capture(
    argv: list[str],
    *,
    env: Mapping[str, str],
    scrub_env: Mapping[str, str],
) -> tuple[int, str]:
    proc = subprocess.run(
        argv,
        env=dict(env),
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
        text=True,
        errors="replace",
    )
    return proc.returncode, _scrub(proc.stdout or "", scrub_env)


def _claude_code_script() -> str:
    return f"""\
set -eu
test "$(node -v)" = "{NODE_VERSION}" || {{ echo "unexpected node version: $(node -v) (expected {NODE_VERSION})" >&2; exit 1; }}
mkdir -p /tmp/hb-home /tmp/hb-npm-cache
npm install -g --no-audit --no-fund --prefix /out "{CLAUDE_CODE_PACKAGE}"
mkdir -p /out/bin
target_info=$(node -e 'const fs=require("node:fs"),p=require("node:path");const real=fs.realpathSync("/out/bin/claude");const r=p.relative(fs.realpathSync("/out"),real);if(!r||r==="bin/claude"||r.startsWith("..")||p.isAbsolute(r))process.exit(1);const b=Buffer.alloc(4),fd=fs.openSync(real,"r");let n=0;try{{n=fs.readSync(fd,b,0,4,0)}}finally{{fs.closeSync(fd)}}const elf=n===4&&b[0]===0x7f&&b[1]===0x45&&b[2]===0x4c&&b[3]===0x46;console.log((elf?"elf":"other")+":"+r);')
kind=${{target_info%%:*}}
target=${{target_info#*:}}
rm -f /out/bin/claude
if [ "$kind" = "elf" ]; then
  chmod 0755 "/out/$target"
  exec_prefix=""
else
  cp /usr/local/bin/node /out/bin/node
  chmod 0755 /out/bin/node
  exec_prefix='"$D/bin/node" '
fi
cat > /out/bin/claude <<EOF
#!/bin/sh
set -eu
S=\\$(readlink -f -- "\\$0" 2>/dev/null || printf '%s' "\\$0")
D=\\$(CDPATH= cd -- "\\$(dirname -- "\\$S")/.." && pwd)
PATH="\\$D/bin:\\$PATH"
export PATH
exec ${{exec_prefix}}"\\$D/$target" "\\$@"
EOF
chmod 0755 /out/bin/claude
rm -rf /tmp/hb-home /tmp/hb-npm-cache
chmod -R a+rX /out
"""


def _codex_script() -> str:
    return f"""\
set -eu
test "$(node -v)" = "{NODE_VERSION}" || {{ echo "unexpected node version: $(node -v) (expected {NODE_VERSION})" >&2; exit 1; }}
mkdir -p /tmp/hb-home /tmp/hb-npm-cache /tmp/hb-npm
npm install --global --prefix /tmp/hb-npm --no-audit --no-fund "{CODEX_PACKAGE}"
pkg=/tmp/hb-npm/lib/node_modules/@openai/codex
scope=/tmp/hb-npm/lib/node_modules/@openai
case "$(uname -m)" in
  x86_64|amd64) triple=x86_64-unknown-linux-musl ;;
  aarch64|arm64) triple=aarch64-unknown-linux-musl ;;
  *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac
found=$(find "$scope" -type f \\( -path "*/vendor/$triple/bin/codex" -o -path "*/vendor/$triple/codex/codex" \\))
test -n "$found" || {{ echo "codex binary not found for $triple" >&2; exit 1; }}
count=$(printf '%s\\n' "$found" | wc -l)
test "$count" -eq 1 || {{ echo "expected 1 codex binary for $triple, found $count" >&2; exit 1; }}
mkdir -p /out/bin
cp "$found" /out/bin/codex
rg=$(find "$scope" -type f \\( -path "*/vendor/$triple/codex-path/rg" -o -path "*/vendor/$triple/path/rg" \\) | head -n 1 || true)
if [ -n "$rg" ]; then
  cp "$rg" /out/bin/rg
fi
cp "$pkg/package.json" /out/package.json
chmod 0755 /out/bin/*
rm -rf /tmp/hb-home /tmp/hb-npm-cache /tmp/hb-npm
chmod -R a+rX /out
"""


def _dsh_script() -> str:
    return f"""\
set -eu
test "$(node -v)" = "{NODE_VERSION}" || {{ echo "unexpected node version: $(node -v) (expected {NODE_VERSION})" >&2; exit 1; }}
mkdir -p /tmp/hb-home /tmp/hb-npm-cache /tmp/hb-pack /tmp/hb-npm
npm pack --pack-destination=/tmp/hb-pack "{DSH_PACKAGE}" >/dev/null
tgz="/tmp/hb-pack/{DSH_TGZ}"
node -e 'const fs=require("node:fs"),{{createHash}}=require("node:crypto");if(createHash("sha512").update(fs.readFileSync(process.argv[1])).digest("base64")!=="{DSH_SRI}")process.exit(1)' "$tgz"
npm install --global --prefix=/tmp/hb-npm --no-fund --no-audit "$tgz"
CLI=/tmp/hb-npm/lib/node_modules/@deepseek-ai/dsh
node --input-type=module - "$CLI" <<'JS'
{_CHECK_DSH_TREE_JS.rstrip()}
JS
rm -rf /out/runtime
cp -a "$CLI" /out/runtime
mkdir -p /out/bin
cp /usr/local/bin/node /out/bin/node
chmod 0755 /out/bin/node
cp /install/layout.mjs /install/run.mjs /install/prepare.mjs /install/source-lock.json /out/
bin_rel=$(/out/bin/node -e 'const fs=require("node:fs"),p=require("node:path"),pkg=JSON.parse(fs.readFileSync("/out/runtime/package.json","utf8")),b=typeof pkg.bin==="string"?pkg.bin:pkg.bin.dsh;if(!b)process.exit(1);console.log(p.posix.normalize(b))')
cat > /out/bin/dsh <<EOF
#!/bin/sh
set -eu
S=\\$(readlink -f -- "\\$0" 2>/dev/null || printf '%s' "\\$0")
D=\\$(CDPATH= cd -- "\\$(dirname -- "\\$S")/.." && pwd)
PATH="\\$D/bin:\\$PATH"
export PATH
exec "\\$D/bin/node" "\\$D/runtime/$bin_rel" "\\$@"
EOF
cat > /out/bin/dsh-from-snapshot <<'EOF'
#!/bin/sh
set -eu
: "${{HB_HARNESS:?absolute saved harness directory required}}"
case "$HB_HARNESS" in /*) ;; *) echo 'HB_HARNESS must be absolute' >&2; exit 64;; esac
S=$(readlink -f -- "$0" 2>/dev/null || printf '%s' "$0")
D=$(CDPATH= cd -- "$(dirname -- "$S")/.." && pwd)
PATH="$D/bin:$PATH"
export PATH
exec "$D/bin/node" "$D/run.mjs" "$D/runtime" "$@"
EOF
chmod 0755 /out/bin/dsh /out/bin/dsh-from-snapshot
/out/bin/node /out/prepare.mjs --npm /out/runtime /out/source
rm -rf /tmp/hb-home /tmp/hb-npm-cache /tmp/hb-pack /tmp/hb-npm
chmod -R a+rX /out
"""


def install(
    name: str,
    dest: str | Path,
    *,
    docker: str = "docker",
    env: Mapping[str, str] | None = None,
    stream: TextIO | None = None,
) -> dict:
    """Install built-in product ``name`` into ``dest`` using an isolated Node container."""
    if name not in runtime.BUILT_IN:
        raise ConfigError(
            f"unknown built-in product {name!r}; built-in products: {', '.join(runtime.BUILT_IN)}; "
            f"for another product, prepare its runtime folder yourself and set [products.{name}] "
            'path = "<runtime folder>" and adapter = "<product description folder>" in site.toml'
        )
    dest_path = _validate_dest(dest)
    client_env, proxy_names = _client_env(env)
    out_stream = sys.stderr if stream is None else stream

    docker_bin = shutil.which(docker, path=client_env.get("PATH"))
    if not docker_bin:
        raise ConfigError(
            f"{docker} not found on PATH; install Docker and put {docker} on PATH"
        )

    inspect = subprocess.run(
        [docker_bin, "image", "inspect", "--format", "{{.Id}}", NODE_IMAGE],
        env=client_env,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.DEVNULL,
        stderr=subprocess.DEVNULL,
    )
    if inspect.returncode != 0:
        rc, tail = _run_streamed(
            [docker_bin, "pull", NODE_IMAGE],
            env=client_env,
            stream=out_stream,
            scrub_env=client_env,
        )
        if rc != 0:
            detail = f"\n{tail}" if tail else ""
            raise ConfigError(
                f"Docker image {NODE_IMAGE} is not available locally and 'docker pull {NODE_IMAGE}' "
                f"failed; run 'docker pull {NODE_IMAGE}' or 'docker load' first{detail}"
            )

    where = runtime.built_in(name)
    desc = runtime.descriptor(where)
    uid, gid = os.getuid(), os.getgid()
    dest_path.parent.mkdir(parents=True, exist_ok=True)

    with TemporaryDirectory(prefix=".hb-install-", dir=dest_path.parent) as scratch:
        stage = Path(scratch) / "product"
        stage.mkdir(mode=0o755)

        argv = [
            docker_bin,
            "run",
            "--rm",
            "--network",
            "host",
            "--user",
            f"{uid}:{gid}",
            "-e",
            "HOME=/tmp/hb-home",
            "-e",
            "npm_config_cache=/tmp/hb-npm-cache",
        ]
        for k in proxy_names:
            argv += ["-e", k]
        argv += ["-v", f"{stage}:/out"]
        if name == "dsh":
            argv += ["-v", f"{where / 'install'}:/install:ro"]
            script = _dsh_script()
            package_spec = DSH_PACKAGE
        elif name == "codex":
            script = _codex_script()
            package_spec = CODEX_PACKAGE
        else:
            script = _claude_code_script()
            package_spec = CLAUDE_CODE_PACKAGE
        argv += ["--entrypoint", "sh", NODE_IMAGE, "-ec", script]

        rc, tail = _run_streamed(argv, env=client_env, stream=out_stream, scrub_env=client_env)
        if rc != 0:
            detail = f"\n{tail}" if tail else ""
            raise ConfigError(f"installing {name} ({package_spec}) failed with exit code {rc}{detail}")

        prob = runtime.problem(stage, where)
        if prob:
            raise ConfigError(f"installed {name} is incomplete: {prob}")

        vc = desc["version_command"]
        vc_argv = [
            docker_bin,
            "run",
            "--rm",
            "--network",
            "none",
            "--user",
            f"{uid}:{gid}",
            "-e",
            "HOME=/tmp",
            "-e",
            "PATH=/usr/bin:/bin",
            "-v",
            f"{stage}:{runtime.PRODUCT_MOUNT}:ro",
            "--entrypoint",
            vc[0],
            NODE_IMAGE,
            *vc[1:],
        ]
        rc, vc_out = _run_capture(vc_argv, env=client_env, scrub_env=client_env)
        if rc != 0 or not vc_out.strip():
            raise ConfigError(
                f"installed {name} failed offline self-check ({' '.join(vc)} exited {rc}): "
                f"{vc_out.strip() or 'no output'}"
            )
        version_text = vc_out.strip().splitlines()[-1].strip()

        if name == "dsh":
            source_dir = stage / "source"
            if not source_dir.is_dir():
                raise ConfigError("installed dsh is missing exported source/ directory")
            snap_argv = [
                docker_bin,
                "run",
                "--rm",
                "--network",
                "none",
                "--user",
                f"{uid}:{gid}",
                "-e",
                "HOME=/tmp",
                "-e",
                "PATH=/usr/bin:/bin",
                "-e",
                "HB_HARNESS=/hb-check-harness",
                "-v",
                f"{stage}:{runtime.PRODUCT_MOUNT}:ro",
                "-v",
                f"{source_dir}:/hb-check-harness/product:ro",
                "--entrypoint",
                f"{runtime.PRODUCT_MOUNT}/bin/dsh-from-snapshot",
                NODE_IMAGE,
                "--version",
            ]
            rc2, out2 = _run_capture(snap_argv, env=client_env, scrub_env=client_env)
            if rc2 != 0 or not out2.strip():
                raise ConfigError(
                    f"installed dsh failed snapshot self-check (dsh-from-snapshot --version exited {rc2}): "
                    f"{out2.strip() or 'no output'}"
                )

        stage.chmod(0o755)
        os.replace(stage, dest_path)

    payload = {
        "product": name,
        "package": package_spec,
        "dest": str(dest_path),
        "executable": str(dest_path / runtime.executable(where)),
        "version": version_text,
        "site_toml": f"[products.{name}]\npath = {json.dumps(str(dest_path))}",
    }
    if name == "dsh":
        payload["source_dir"] = str(dest_path / "source")
    return payload
