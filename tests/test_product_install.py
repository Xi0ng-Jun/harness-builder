"""Tests for `hb-host product install` (fake docker, proxy safety, rollback, atomic replace)."""
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tomllib

import pytest

from harness_builder import cli, product_install, runtime
from harness_builder.project_paths import ConfigError


FAKE_DOCKER = f"""#!{sys.executable}
import json
import os
from pathlib import Path
import sys

state_dir = Path(os.environ["FAKE_DOCKER_STATE"])
log_path = state_dir / "calls.jsonl"
argv = sys.argv[1:]
captured_env = {{k: os.environ[k] for k in sorted(os.environ)
                 if k.startswith(("http", "HTTP", "https", "HTTPS", "no_", "NO_", "NODE_", "npm_"))}}
with log_path.open("a") as f:
    f.write(json.dumps({{"argv": argv, "env": captured_env}}) + "\\n")

cmd = argv[0]
if cmd == "image" and argv[1] == "inspect":
    if os.environ.get("FAKE_IMAGE_PRESENT", "1") == "1":
        print("sha256:fake-node-24")
        raise SystemExit(0)
    raise SystemExit(1)

if cmd == "pull":
    if os.environ.get("FAKE_PULL_FAIL") == "1":
        print("pull failed for " + (os.environ.get("https_proxy") or "direct"), file=sys.stderr)
        raise SystemExit(1)
    print("Pulled", argv[1])
    raise SystemExit(0)

if cmd != "run":
    raise SystemExit(2)

# Parse mounts and entrypoint from docker run argv
mounts = {{}}
env_flags = []
i = 1
entrypoint = None
while i < len(argv):
    a = argv[i]
    if a == "-v":
        src, dst, *rest = argv[i + 1].split(":")
        mounts[dst] = (Path(src), rest[0] if rest else "rw")
        i += 2
    elif a == "-e":
        env_flags.append(argv[i + 1])
        i += 2
    elif a == "--entrypoint":
        entrypoint = argv[i + 1]
        i += 2
    elif a in ("--network", "--user"):
        i += 2
    elif a == "--rm":
        i += 1
    else:
        break

image = argv[i]
rest = argv[i + 1:]

if entrypoint == "sh" and rest[:1] == ["-ec"] and "/out" in mounts:
    out_dir = mounts["/out"][0]
    script = rest[1]
    (state_dir / "install_script.sh").write_text(script)
    if os.environ.get("FAKE_INSTALL_FAIL") == "1":
        print("npm ERR! network via " + os.environ.get("https_proxy", ""), file=sys.stderr)
        raise SystemExit(1)
    print("installing via " + os.environ.get("https_proxy", "direct"))
    (out_dir / "bin").mkdir(parents=True, exist_ok=True)
    if "@openai/codex@" in script:
        codex = out_dir / "bin/codex"
        codex.write_text("#!/bin/sh\\necho \\"codex-cli 0.169.0\\"\\n")
        codex.chmod(0o755)
        rg = out_dir / "bin/rg"
        rg.write_text("#!/bin/sh\\necho ripgrep\\n")
        rg.chmod(0o755)
        (out_dir / "package.json").write_text('{{"name":"@openai/codex","version":"0.169.0"}}')
    else:
        node = out_dir / "bin/node"
        node.write_text("#!/bin/sh\\necho v24.20.0\\n")
        node.chmod(0o755)
        if "@anthropic-ai/claude-code@" in script:
            entry = out_dir / "bin/claude"
            entry.write_text("#!/bin/sh\\nD=$(CDPATH= cd -- \\"$(dirname -- \\"$0\\")/..\\" && pwd)\\n"
                             "PATH=\\"$D/bin:$PATH\\"\\nexport PATH\\n"
                             "echo \\"claude 2.1.302\\"\\n")
            entry.chmod(0o755)
        elif "@deepseek-ai/dsh@" in script:
            assert "/install" in mounts and mounts["/install"][1] == "ro"
            install_src = mounts["/install"][0]
            for fname in ("layout.mjs", "run.mjs", "prepare.mjs", "source-lock.json"):
                assert (install_src / fname).is_file(), fname
                (out_dir / fname).write_bytes((install_src / fname).read_bytes())
            (out_dir / "runtime").mkdir()
            (out_dir / "runtime/package.json").write_text('{{"name":"@deepseek-ai/dsh","version":"0.2.2-rc.3"}}')
            (out_dir / "source").mkdir()
            (out_dir / "source/LICENSE").write_text("Apache-2.0")
            dsh = out_dir / "bin/dsh"
            dsh.write_text("#!/bin/sh\\necho 0.2.2-rc.3\\n")
            dsh.chmod(0o755)
            snap = out_dir / "bin/dsh-from-snapshot"
            snap.write_text("#!/bin/sh\\necho 0.2.2-rc.3\\n")
            snap.chmod(0o755)
    raise SystemExit(0)

# Offline self-check container
prod_mount, prod_mode = mounts["/opt/hb/product"]
assert prod_mode == "ro"
if entrypoint == "/opt/hb/product/bin/dsh-from-snapshot":
    if os.environ.get("FAKE_SNAPSHOT_CHECK_FAIL") == "1":
        print("snapshot load error", file=sys.stderr)
        raise SystemExit(1)
    assert "/hb-check-harness/product" in mounts and mounts["/hb-check-harness/product"][1] == "ro"
    print("0.2.2-rc.3")
    raise SystemExit(0)

if os.environ.get("FAKE_SELFCHECK_FAIL") == "1":
    print("node not found", file=sys.stderr)
    raise SystemExit(127)
if os.environ.get("FAKE_SELFCHECK_EMPTY") == "1":
    raise SystemExit(0)

if entrypoint.endswith("/claude"):
    print("2.1.302 (Claude Code)")
elif entrypoint.endswith("/codex"):
    print("codex-cli 0.169.0")
else:
    print("0.2.2-rc.3")
"""


def _setup_fake_docker(tmp_path: Path, **extra_env) -> tuple[Path, dict[str, str]]:
    state = tmp_path / "docker-state"
    state.mkdir(parents=True, exist_ok=True)
    bindir = tmp_path / "bin"
    bindir.mkdir(parents=True, exist_ok=True)
    docker = bindir / "docker"
    docker.write_text(FAKE_DOCKER)
    docker.chmod(0o755)
    env = {
        "PATH": f"{bindir}:{os.defpath}",
        "FAKE_DOCKER_STATE": str(state),
        **extra_env,
    }
    return state, env


def test_install_rejects_unknown_product(tmp_path):
    with pytest.raises(ConfigError) as exc:
        product_install.install("aider", tmp_path / "aider")
    msg = str(exc.value)
    assert "claude-code" in msg and "dsh" in msg and "codex" in msg
    assert "path" in msg and "adapter" in msg and "site.toml" in msg


@pytest.mark.parametrize("bad", ["bad:dir", "bad$dir", "nested/a:b", "nested/$HOME"])
def test_install_rejects_colon_and_dollar_in_dest(tmp_path, bad):
    with pytest.raises(ConfigError, match="':' or '\\$'"):
        product_install.install("claude-code", tmp_path / bad)


def test_install_rejects_resolved_dest_with_colon_or_dollar(tmp_path):
    target = tmp_path / "real:dir"
    target.mkdir()
    link = tmp_path / "parent-link"
    link.symlink_to(target)
    with pytest.raises(ConfigError, match="':' or '\\$'"):
        product_install.install("claude-code", link / "claude-code")


def test_install_rejects_symlink_file_and_nonempty_dest(tmp_path):
    dangling = tmp_path / "dangling"
    dangling.symlink_to(tmp_path / "missing")
    with pytest.raises(ConfigError, match="symbolic link"):
        product_install.install("claude-code", dangling)

    regular = tmp_path / "file"
    regular.write_text("x")
    with pytest.raises(ConfigError, match="file"):
        product_install.install("claude-code", regular)

    nonempty = tmp_path / "nonempty"
    nonempty.mkdir()
    (nonempty / "keep.txt").write_text("keep")
    with pytest.raises(ConfigError, match="not empty"):
        product_install.install("claude-code", nonempty)
    assert (nonempty / "keep.txt").read_text() == "keep"


def test_claude_code_install_proxy_env_and_self_check(tmp_path):
    state, env = _setup_fake_docker(
        tmp_path,
        http_proxy="http://alice:s3cret@proxy.internal:8080",
        https_proxy="https://alice:s3cret@proxy.internal:8080",
        no_proxy="localhost,127.0.0.1",
        NODE_TLS_REJECT_UNAUTHORIZED="0",
        NODE_USE_ENV_PROXY="1",
    )
    dest = tmp_path / "runtimes" / "claude-code"
    logs = []

    class Stream:
        def write(self, s):
            logs.append(s)

        def flush(self):
            pass

    res = product_install.install("claude-code", dest, env=env, stream=Stream())
    assert res["product"] == "claude-code"
    assert res["dest"] == str(dest)
    assert res["version"] == "2.1.302 (Claude Code)"
    assert '[products.claude-code]\npath = "' in res["site_toml"]
    assert runtime.problem(dest, runtime.built_in("claude-code")) is None
    assert not [p for p in dest.parent.iterdir() if p.name.startswith(".hb-install-")]

    # Proxy secrets scrubbed from streamed logs
    streamed = "".join(logs)
    assert "s3cret" not in streamed and "alice" not in streamed

    calls = [json.loads(line) for line in (state / "calls.jsonl").read_text().splitlines()]
    assert calls[0]["argv"] == ["image", "inspect", "--format", "{{.Id}}", product_install.NODE_IMAGE]
    install_call, check_call = calls[1], calls[2]

    # Install container flags
    argv = install_call["argv"]
    assert argv[:6] == ["run", "--rm", "--network", "host", "--user", f"{os.getuid()}:{os.getgid()}"]
    assert "-e" in argv
    assert "HOME=/tmp/hb-home" in argv
    assert "npm_config_cache=/tmp/hb-npm-cache" in argv
    # Proxy vars passed ONLY as `-e VAR`, never `-e VAR=VALUE`, and NODE_USE_ENV_PROXY excluded
    joined_argv = "\n".join(argv)
    assert "s3cret" not in joined_argv and "proxy.internal" not in joined_argv
    assert "NODE_USE_ENV_PROXY" not in argv
    assert "NODE_TLS_REJECT_UNAUTHORIZED" in argv
    assert "npm_config_strict_ssl" in argv
    assert install_call["env"]["npm_config_strict_ssl"] == "false"

    # Install script verifies node version, claude package, node copy, relative wrapper, chmod
    script = (state / "install_script.sh").read_text()
    assert 'test "$(node -v)" = "v24.20.0"' in script
    assert "@anthropic-ai/claude-code@2.1.302" in script
    assert "cp /usr/local/bin/node /out/bin/node" in script
    assert 'PATH="\\$D/bin:\\$PATH"' in script
    assert "chmod -R a+rX /out" in script

    # Offline node-stripped self-check container flags
    c_argv = check_call["argv"]
    assert "--network" in c_argv and c_argv[c_argv.index("--network") + 1] == "none"
    assert "PATH=/usr/bin:/bin" in c_argv
    assert "HOME=/tmp" in c_argv
    assert any(a.endswith(":/opt/hb/product:ro") for a in c_argv)
    assert "--entrypoint" in c_argv and c_argv[c_argv.index("--entrypoint") + 1] == "/opt/hb/product/bin/claude"


def test_dsh_install_assets_sri_and_dual_self_check(tmp_path):
    empty_dest = tmp_path / "dsh-empty"
    empty_dest.mkdir()
    state, env = _setup_fake_docker(tmp_path, FAKE_IMAGE_PRESENT="0")

    res = product_install.install("dsh", empty_dest, env=env)
    assert res["product"] == "dsh"
    assert res["source_dir"] == str(empty_dest / "source")
    assert (empty_dest / "bin/dsh").is_file()
    assert (empty_dest / "bin/dsh-from-snapshot").is_file()
    assert (empty_dest / "source/LICENSE").is_file()
    assert runtime.problem(empty_dest, runtime.built_in("dsh")) is None

    calls = [json.loads(line) for line in (state / "calls.jsonl").read_text().splitlines()]
    assert calls[1]["argv"] == ["pull", product_install.NODE_IMAGE]
    install_call, vc_call, snap_call = calls[2], calls[3], calls[4]

    assert any(a.endswith(":/install:ro") for a in install_call["argv"])
    script = (state / "install_script.sh").read_text()
    assert "@deepseek-ai/dsh@0.2.2-rc.3" in script
    assert product_install.DSH_SRI in script
    assert "/out/prepare.mjs --npm /out/runtime /out/source" in script
    assert "/opt/hb-dsh" not in script

    assert vc_call["argv"][vc_call["argv"].index("--entrypoint") + 1] == "/opt/hb/product/bin/dsh"
    s_argv = snap_call["argv"]
    assert s_argv[s_argv.index("--entrypoint") + 1] == "/opt/hb/product/bin/dsh-from-snapshot"
    assert "HB_HARNESS=/hb-check-harness" in s_argv
    assert "PATH=/usr/bin:/bin" in s_argv
    assert any(a.endswith(":/hb-check-harness/product:ro") for a in s_argv)


def test_install_rollback_on_self_check_or_pull_failure(tmp_path):
    dest = tmp_path / "should-not-exist"
    _, env = _setup_fake_docker(tmp_path, FAKE_SELFCHECK_FAIL="1")
    with pytest.raises(ConfigError, match="offline self-check"):
        product_install.install("claude-code", dest, env=env)
    assert not dest.exists()
    assert not [p for p in tmp_path.iterdir() if p.name.startswith(".hb-install-")]

    _, env_empty = _setup_fake_docker(tmp_path / "e", FAKE_SELFCHECK_EMPTY="1")
    with pytest.raises(ConfigError, match="no output"):
        product_install.install("claude-code", dest, env=env_empty)
    assert not dest.exists()

    _, env_snap = _setup_fake_docker(tmp_path / "s", FAKE_SNAPSHOT_CHECK_FAIL="1")
    with pytest.raises(ConfigError, match="snapshot self-check"):
        product_install.install("dsh", dest, env=env_snap)
    assert not dest.exists()

    _, env_pull = _setup_fake_docker(
        tmp_path / "p",
        FAKE_IMAGE_PRESENT="0",
        FAKE_PULL_FAIL="1",
        https_proxy="http://bob:pw99@corp.proxy:3128",
    )
    with pytest.raises(ConfigError) as exc:
        product_install.install("claude-code", dest, env=env_pull)
    msg = str(exc.value)
    assert f"docker pull {product_install.NODE_IMAGE}" in msg and "docker load" in msg
    assert "pw99" not in msg and "corp.proxy" not in msg


def test_cli_product_install_json_and_text(tmp_path, monkeypatch, capsys):
    _, env = _setup_fake_docker(tmp_path)
    monkeypatch.setenv("PATH", env["PATH"])
    monkeypatch.setenv("FAKE_DOCKER_STATE", env["FAKE_DOCKER_STATE"])
    monkeypatch.chdir(tmp_path)  # no project.toml here

    dest = tmp_path / "dsh-rt"
    assert cli.main(["--json", "product", "install", "dsh", str(dest)]) == 0
    captured = capsys.readouterr()
    payload = json.loads(captured.out)
    assert payload["product"] == "dsh"
    assert payload["dest"] == str(dest)
    assert payload["source_dir"] == str(dest / "source")
    assert f'[products.dsh]\npath = "{dest}"' == payload["site_toml"]

    dest2 = tmp_path / "cc-rt"
    assert cli.main(["product", "install", "claude-code", str(dest2)]) == 0
    out = capsys.readouterr().out
    assert f"installed claude-code (2.1.302 (Claude Code)) to {dest2}" in out
    assert f'[products.claude-code]\npath = "{dest2}"' in out


def _extract_wrapper_block(install_script: str, out_rel: str) -> str:
    pattern = re.compile(
        rf"^cat > /out/{re.escape(out_rel)} <<'?(?P<tag>[A-Za-z_]+)'?\n.*?^(?P=tag)$",
        re.MULTILINE | re.DOTALL,
    )
    match = pattern.search(install_script)
    assert match is not None, f"missing heredoc for /out/{out_rel}"
    return match.group(0)


def test_generated_wrappers_work_via_direct_symlink_without_usr_local_bin(tmp_path):
    prod = tmp_path / "product"
    (prod / "bin").mkdir(parents=True)
    node = prod / "bin/node"
    node.write_text('#!/bin/sh\nprintf "NODE:%s:%s\\n" "$1" "${2:-}"\n')
    node.chmod(0o755)

    cc_block = _extract_wrapper_block(product_install._claude_code_script(), "bin/claude")
    dsh_block = _extract_wrapper_block(product_install._dsh_script(), "bin/dsh")
    snap_block = _extract_wrapper_block(product_install._dsh_script(), "bin/dsh-from-snapshot")

    materialize = "\n".join(
        [
            "set -eu",
            'target="lib/node_modules/@anthropic-ai/claude-code/cli.js"',
            'exec_prefix=\'"$D/bin/node" \'',
            'bin_rel="bin/dsh.js"',
            cc_block.replace("/out/", f"{prod}/"),
            dsh_block.replace("/out/", f"{prod}/"),
            snap_block.replace("/out/", f"{prod}/"),
        ]
    )
    subprocess.run(["/bin/sh", "-eu", "-c", materialize], check=True)

    sym_dir = tmp_path / "usr-local-bin"
    sym_dir.mkdir()
    minimal_env = {"PATH": "/bin", "HB_HARNESS": str(tmp_path / "harness")}

    expected = {
        "claude": (prod / "lib/node_modules/@anthropic-ai/claude-code/cli.js", "--version"),
        "dsh": (prod / "runtime/bin/dsh.js", "--version"),
        "dsh-from-snapshot": (prod / "run.mjs", str(prod / "runtime")),
    }
    for name, (entry, arg2) in expected.items():
        wrapper = prod / "bin" / name
        wrapper.chmod(0o755)
        subprocess.run(["/bin/sh", "-n", str(wrapper)], check=True)

        link = sym_dir / name
        link.symlink_to(wrapper)
        proc = subprocess.run(
            [str(link), "--version"],
            env=minimal_env,
            capture_output=True,
            text=True,
            check=True,
        )
        assert proc.stdout.strip() == f"NODE:{entry}:{arg2}"

    rel_proc = subprocess.run(
        ["./bin/dsh", "--version"],
        cwd=prod,
        env=minimal_env,
        capture_output=True,
        text=True,
        check=True,
    )
    assert rel_proc.stdout.strip() == f"NODE:{prod / 'runtime/bin/dsh.js'}:--version"

    elf_prod = tmp_path / "elf-product"
    elf_target = elf_prod / "lib/node_modules/@anthropic-ai/claude-code/bin/claude.exe"
    elf_target.parent.mkdir(parents=True)
    (elf_prod / "bin").mkdir()
    shutil.copyfile("/bin/echo", elf_target)
    elf_target.chmod(0o755)
    subprocess.run(
        [
            "/bin/sh",
            "-eu",
            "-c",
            "\n".join(
                [
                    "set -eu",
                    'target="lib/node_modules/@anthropic-ai/claude-code/bin/claude.exe"',
                    'exec_prefix=""',
                    cc_block.replace("/out/", f"{elf_prod}/"),
                ]
            ),
        ],
        check=True,
    )
    elf_wrapper = elf_prod / "bin/claude"
    elf_wrapper.chmod(0o755)
    subprocess.run(["/bin/sh", "-n", str(elf_wrapper)], check=True)
    elf_link = sym_dir / "claude-elf"
    elf_link.symlink_to(elf_wrapper)
    elf_proc = subprocess.run(
        [str(elf_link), "hello", "--version"],
        env=minimal_env,
        capture_output=True,
        text=True,
        check=True,
    )
    assert elf_proc.stdout.strip() == "hello --version"


@pytest.mark.parametrize("kind", ["elf", "js"])
def test_claude_code_script_handles_elf_and_js_targets(tmp_path, kind):
    real_node = shutil.which("node") or shutil.which("node", path="/usr/bin:/bin")
    assert real_node is not None, "node binary required for _claude_code_script regression test"

    out_dir = tmp_path / "product-out"
    out_dir.mkdir()
    hb_home = tmp_path / "hb-home"
    hb_cache = tmp_path / "hb-npm-cache"
    fake_bin = tmp_path / "fake-bin"
    fake_bin.mkdir()

    node_shim = fake_bin / "node"
    node_shim.write_text(
        "#!/bin/sh\n"
        'if [ "${1:-}" = "-v" ]; then\n'
        f'  printf "%s\\n" "{product_install.NODE_VERSION}"\n'
        "  exit 0\n"
        "fi\n"
        f'exec "{real_node}" "$@"\n'
    )
    node_shim.chmod(0o755)

    fake_npm = fake_bin / "npm"
    fake_npm.write_text(
        f"#!{sys.executable}\n"
        "import os, shutil, sys\n"
        "from pathlib import Path\n"
        "argv = sys.argv[1:]\n"
        "prefix = Path(argv[argv.index('--prefix') + 1])\n"
        f"assert argv[-1] == {product_install.CLAUDE_CODE_PACKAGE!r}, argv\n"
        "pkg_dir = prefix / 'lib/node_modules/@anthropic-ai/claude-code'\n"
        "(prefix / 'bin').mkdir(parents=True, exist_ok=True)\n"
        f"if {kind!r} == 'elf':\n"
        "    target = pkg_dir / 'bin/claude.exe'\n"
        "    target.parent.mkdir(parents=True, exist_ok=True)\n"
        "    shutil.copyfile('/bin/echo', target)\n"
        "    target.chmod(0o644)\n"
        "    (prefix / 'bin/claude').symlink_to('../lib/node_modules/@anthropic-ai/claude-code/bin/claude.exe')\n"
        "else:\n"
        "    target = pkg_dir / 'cli.js'\n"
        "    target.parent.mkdir(parents=True, exist_ok=True)\n"
        "    target.write_text('console.log(\"JS_CLI:\" + JSON.stringify(process.argv.slice(2)));\\n')\n"
        "    target.chmod(0o644)\n"
        "    (prefix / 'bin/claude').symlink_to('../lib/node_modules/@anthropic-ai/claude-code/cli.js')\n"
    )
    fake_npm.chmod(0o755)

    script = product_install._claude_code_script()
    script = script.replace("/usr/local/bin/node", real_node)
    script = script.replace("/tmp/hb-home", str(hb_home))
    script = script.replace("/tmp/hb-npm-cache", str(hb_cache))
    script = re.sub(r'/out(?=/|"|\'|\s|$)', str(out_dir), script)
    assert "/out" not in script and "/tmp/hb-" not in script and "/usr/local/bin/node" not in script

    subprocess.run(
        ["/bin/sh", "-eu", "-c", script],
        env={
            "PATH": f"{fake_bin}:{Path(real_node).parent}:/usr/bin:/bin",
            "HOME": str(hb_home),
            "npm_config_cache": str(hb_cache),
        },
        check=True,
    )

    assert not hb_home.exists() and not hb_cache.exists()
    wrapper = out_dir / "bin/claude"
    assert wrapper.is_file() and not wrapper.is_symlink()
    assert stat.S_IMODE(wrapper.stat().st_mode) == 0o755
    subprocess.run(["/bin/sh", "-n", str(wrapper)], check=True)
    assert runtime.problem(out_dir, runtime.built_in("claude-code")) is None

    wrapper_text = wrapper.read_text()
    sym = tmp_path / "sym" / "claude"
    sym.parent.mkdir()
    sym.symlink_to(wrapper)

    if kind == "elf":
        target = out_dir / "lib/node_modules/@anthropic-ai/claude-code/bin/claude.exe"
        assert not (out_dir / "bin/node").exists()
        assert stat.S_IMODE(target.stat().st_mode) & 0o111 == 0o111
        assert "bin/node" not in wrapper_text
        assert 'exec "$D/lib/node_modules/@anthropic-ai/claude-code/bin/claude.exe" "$@"' in wrapper_text
        proc = subprocess.run(
            [str(sym), "hello", "arg with spaces"],
            env={"PATH": "/bin"},
            capture_output=True,
            text=True,
            check=True,
        )
        assert proc.stdout == "hello arg with spaces\n"
    else:
        node_bin = out_dir / "bin/node"
        assert node_bin.is_file()
        assert stat.S_IMODE(node_bin.stat().st_mode) == 0o755
        assert 'exec "$D/bin/node" "$D/lib/node_modules/@anthropic-ai/claude-code/cli.js" "$@"' in wrapper_text
        proc = subprocess.run(
            [str(sym), "--version", "arg with spaces"],
            env={"PATH": "/bin"},
            capture_output=True,
            text=True,
            check=True,
        )
        assert proc.stdout.strip() == 'JS_CLI:["--version","arg with spaces"]'


def test_site_toml_escapes_special_chars_in_dest_path(tmp_path):
    _, env = _setup_fake_docker(tmp_path)
    dest = tmp_path / 'dir"with\\chars'
    res = product_install.install("claude-code", dest, env=env)
    parsed = tomllib.loads(res["site_toml"])
    assert parsed["products"]["claude-code"]["path"] == str(dest)


def test_codex_install_no_node_and_offline_self_check(tmp_path, monkeypatch, capsys):
    state, env = _setup_fake_docker(tmp_path)
    dest = tmp_path / "runtimes" / "codex"
    res = product_install.install("codex", dest, env=env)
    assert res["product"] == "codex"
    assert res["package"] == product_install.CODEX_PACKAGE
    assert res["version"] == "codex-cli 0.169.0"
    assert '[products.codex]\npath = "' in res["site_toml"]
    assert (dest / "bin/codex").is_file()
    assert (dest / "bin/rg").is_file()
    assert (dest / "package.json").is_file()
    assert not (dest / "bin/node").exists()
    assert runtime.problem(dest, runtime.built_in("codex")) is None

    calls = [json.loads(line) for line in (state / "calls.jsonl").read_text().splitlines()]
    install_call, check_call = calls[1], calls[2]
    assert product_install.CODEX_PACKAGE in (state / "install_script.sh").read_text()
    assert "cp /usr/local/bin/node" not in (state / "install_script.sh").read_text()
    c_argv = check_call["argv"]
    assert "--network" in c_argv and c_argv[c_argv.index("--network") + 1] == "none"
    assert c_argv[c_argv.index("--entrypoint") + 1] == "/opt/hb/product/bin/codex"
    assert c_argv[-1] == "--version"
    assert "PATH=/usr/bin:/bin" in c_argv

    # Also test CLI dispatch for `hb-host product install codex`
    monkeypatch.setenv("PATH", env["PATH"])
    monkeypatch.setenv("FAKE_DOCKER_STATE", env["FAKE_DOCKER_STATE"])
    monkeypatch.chdir(tmp_path)
    dest2 = tmp_path / "codex-cli"
    assert cli.main(["--json", "product", "install", "codex", str(dest2)]) == 0
    payload = json.loads(capsys.readouterr().out)
    assert payload["product"] == "codex" and payload["version"] == "codex-cli 0.169.0"


@pytest.mark.parametrize("layout", ["modern", "legacy"])
def test_codex_script_extracts_binary_and_rg_without_node(tmp_path, layout):
    arch = os.uname().machine
    if arch in ("x86_64", "amd64"):
        triple = "x86_64-unknown-linux-musl"
    elif arch in ("aarch64", "arm64"):
        triple = "aarch64-unknown-linux-musl"
    else:
        pytest.skip(f"unsupported arch {arch}")

    out_dir = tmp_path / "product-out"
    out_dir.mkdir()
    hb_home = tmp_path / "hb-home"
    hb_cache = tmp_path / "hb-npm-cache"
    hb_npm = tmp_path / "hb-npm"
    fake_bin = tmp_path / "fake-bin"
    fake_bin.mkdir()

    node_shim = fake_bin / "node"
    node_shim.write_text(
        "#!/bin/sh\n"
        'if [ "${1:-}" = "-v" ]; then\n'
        f'  printf "%s\\n" "{product_install.NODE_VERSION}"\n'
        "  exit 0\n"
        "fi\n"
        "exit 1\n"
    )
    node_shim.chmod(0o755)

    fake_npm = fake_bin / "npm"
    fake_npm.write_text(
        f"#!{sys.executable}\n"
        "import shutil, sys\n"
        "from pathlib import Path\n"
        "argv = sys.argv[1:]\n"
        "prefix = Path(argv[argv.index('--prefix') + 1])\n"
        f"assert argv[-1] == {product_install.CODEX_PACKAGE!r}, argv\n"
        "pkg_dir = prefix / 'lib/node_modules/@openai/codex'\n"
        "pkg_dir.mkdir(parents=True, exist_ok=True)\n"
        "(pkg_dir / 'package.json').write_text('{\"name\":\"@openai/codex\",\"version\":\"0.169.0\"}')\n"
        f"vendor = pkg_dir / 'node_modules/@openai/codex-linux-x64/vendor/{triple}'\n"
        f"if {layout!r} == 'modern':\n"
        "    codex_bin = vendor / 'bin/codex'\n"
        "    rg_bin = vendor / 'codex-path/rg'\n"
        "else:\n"
        "    codex_bin = vendor / 'codex/codex'\n"
        "    rg_bin = vendor / 'path/rg'\n"
        "codex_bin.parent.mkdir(parents=True, exist_ok=True)\n"
        "rg_bin.parent.mkdir(parents=True, exist_ok=True)\n"
        "shutil.copyfile('/bin/echo', codex_bin)\n"
        "shutil.copyfile('/bin/echo', rg_bin)\n"
    )
    fake_npm.chmod(0o755)

    script = product_install._codex_script()
    script = script.replace("/tmp/hb-home", str(hb_home))
    script = script.replace("/tmp/hb-npm-cache", str(hb_cache))
    script = script.replace("/tmp/hb-npm", str(hb_npm))
    script = re.sub(r'/out(?=/|"|\'|\s|$)', str(out_dir), script)
    assert "/out" not in script and "/tmp/hb-" not in script

    subprocess.run(
        ["/bin/sh", "-eu", "-c", script],
        env={
            "PATH": f"{fake_bin}:/usr/bin:/bin",
            "HOME": str(hb_home),
            "npm_config_cache": str(hb_cache),
        },
        check=True,
    )

    assert not hb_home.exists() and not hb_cache.exists() and not hb_npm.exists()
    assert not (out_dir / "bin/node").exists()
    assert (out_dir / "package.json").is_file()
    for name in ("codex", "rg"):
        p = out_dir / "bin" / name
        assert p.is_file() and stat.S_IMODE(p.stat().st_mode) == 0o755
    assert runtime.problem(out_dir, runtime.built_in("codex")) is None
