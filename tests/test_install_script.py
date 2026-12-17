from __future__ import annotations

import os
from pathlib import Path
import shutil
import stat
import subprocess
import sys

import pytest

ROOT = Path(__file__).resolve().parent.parent
INSTALL_SH = ROOT / "install.sh"


@pytest.fixture(scope="module")
def built_wheel(tmp_path_factory: pytest.TempPathFactory) -> Path:
    build_root = tmp_path_factory.mktemp("hb_wheel_build")
    pkg_src = build_root / "pkg_src"
    pkg_src.mkdir()
    shutil.copy2(ROOT / "pyproject.toml", pkg_src / "pyproject.toml")
    shutil.copytree(ROOT / 'skills', pkg_src / 'skills')
    shutil.copytree(
        ROOT / "src",
        pkg_src / "src",
        ignore=shutil.ignore_patterns("__pycache__", "*.pyc"),
    )
    wheel_dir = build_root / "wheels"
    wheel_dir.mkdir()
    subprocess.run(
        [
            sys.executable,
            "-m",
            "pip",
            "wheel",
            "--no-index",
            "--no-deps",
            "--no-build-isolation",
            "-w",
            str(wheel_dir),
            str(pkg_src),
        ],
        check=True,
        env={**os.environ, "PIP_DISABLE_PIP_VERSION_CHECK": "1"},
    )
    wheels = sorted(wheel_dir.glob("*.whl"))
    assert len(wheels) == 1
    return wheels[0]


def _isolated_env(
    tmp_path: Path,
    *,
    hb_python: str | None = None,
    include_bin_in_path: bool = False,
) -> tuple[dict[str, str], Path, Path, Path]:
    hb_home = tmp_path / "hb-home"
    hb_bin = tmp_path / "hb-bin"
    fake_home = tmp_path / "home"
    fake_home.mkdir(parents=True, exist_ok=True)

    path_parts = [
        p
        for p in os.environ.get("PATH", "/usr/bin:/bin").split(os.pathsep)
        if p and Path(p).resolve() != hb_bin.resolve()
    ]
    if include_bin_in_path:
        path_parts.insert(0, str(hb_bin))

    env = dict(os.environ)
    env.pop("HB_SITE", None)
    env.update(
        {
            "HOME": str(fake_home),
            "HB_HOME": str(hb_home),
            "HB_BIN_DIR": str(hb_bin),
            "HB_PYTHON": hb_python or sys.executable,
            "PATH": os.pathsep.join(path_parts),
            "PIP_NO_INDEX": "1",
            "PIP_DISABLE_PIP_VERSION_CHECK": "1",
        }
    )
    return env, hb_home, hb_bin, fake_home


def test_install_script_is_executable_and_prints_chinese_help(tmp_path: Path) -> None:
    assert os.access(INSTALL_SH, os.X_OK)
    env, _, _, _ = _isolated_env(tmp_path)
    res = subprocess.run(
        [str(INSTALL_SH), "--help"],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert res.returncode == 0
    assert "--local" in res.stdout
    assert "--remote" in res.stdout
    assert "--wheel" in res.stdout
    assert "--ref" in res.stdout
    assert "--uninstall" in res.stdout
    assert "main" in res.stdout
    assert "feat/hb-product" not in res.stdout
    assert "一键安装" in res.stdout


def test_install_script_rejects_unknown_flag_and_missing_value(tmp_path: Path) -> None:
    env, _, _, _ = _isolated_env(tmp_path)
    bad_flag = subprocess.run(
        [str(INSTALL_SH), "--no-such-flag"],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert bad_flag.returncode == 2
    assert "未知参数" in bad_flag.stderr

    missing_val = subprocess.run(
        [str(INSTALL_SH), "--wheel"],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert missing_val.returncode == 2
    assert "--wheel" in missing_val.stderr


def test_program_install_reuses_existing_tools_and_ships_guide(tmp_path, built_wheel):
    import json
    from project_support import make_runtime
    env, _, hb_bin, home = _isolated_env(tmp_path, include_bin_in_path=True)
    hb_bin.mkdir(parents=True, exist_ok=True)
    env.update(LAB_URL='https://example.invalid', LAB_TOKEN='private-canary')
    for name, script in [('docker', 'case "$1" in info|compose|image) exit 0;; *) exit 9;; esac'),
                         ('harbor', 'echo 0.24.0')]:
        binary = hb_bin / name
        binary.write_text('#!/bin/sh\n' + script + '\n')
        binary.chmod(0o755)
    packages = home / 'previous runtimes'
    make_runtime(packages / 'claude-code', 'claude-code')

    def run(*args):
        proc = subprocess.run(args, cwd=tmp_path, env=env, text=True, capture_output=True, timeout=60)
        assert proc.returncode == 0, (proc.stdout, proc.stderr)
        assert 'private-canary' not in proc.stdout + proc.stderr
        return proc.stdout

    options = ['--runtime-dir', packages, '--url-env', 'LAB_URL', '--key-env', 'LAB_TOKEN', '--auth', 'bearer']
    before = list(home.rglob('*'))
    check = json.loads(run(INSTALL_SH, '--check', *options))
    assert check['runtimes'] == {'claude-code': True, 'dsh': False}
    assert check['new_site_defaults'] == {'LAB_URL': True, 'LAB_TOKEN': True}
    assert list(home.rglob('*')) == before and not (hb_bin / 'hb-host').exists()
    output = run(INSTALL_SH, '--program', '--wheel', built_wheel, '--model', 'my-model', *options)
    assert 'my-model' in output and str(packages) in output
    cli = hb_bin / 'hb-host'
    after = json.loads(run(INSTALL_SH, '--check'))
    assert after['installed'] == str(cli) and after['site']
    inventory = json.loads(run(cli, '--json', 'start', '--discover'))
    assert inventory['default_model'] == 'my-model' and inventory['products']['claude-code'] == 'available'
    assert inventory['model_service']['solver']['key_env'] == 'LAB_TOKEN'
    assert 'hb-host --json' in run(cli, 'guide')
    run(cli, 'new', 'support', '--example', 'tickets')
    assert (tmp_path / 'support/answers/holdout/H01.json').is_file()
    assert (tmp_path / 'support/notes/经验.txt').is_file()
    assert not (tmp_path / 'support/project.toml').exists()


def test_install_and_uninstall_preserve_other_installations(tmp_path, built_wheel):
    env, home, folder, _ = _isolated_env(tmp_path)
    folder.mkdir()
    previous = folder / 'hb-host'
    previous.write_text('previous installation')
    package = home / 'runtimes/claude-code/entry'
    package.parent.mkdir(parents=True)
    package.write_text('existing runtime')
    result = subprocess.run([INSTALL_SH, '--wheel', built_wheel], env=env, capture_output=True, text=True)
    assert result.returncode and 'HB_BIN_DIR' in result.stderr
    subprocess.run([INSTALL_SH, '--uninstall'], env=env, check=True)
    assert previous.read_text() == 'previous installation'
    assert package.read_text() == 'existing runtime'


def test_install_script_wheel_install_cli_and_uninstall(
    tmp_path: Path, built_wheel: Path
) -> None:
    env, hb_home, hb_bin, _ = _isolated_env(tmp_path, include_bin_in_path=False)

    install_res = subprocess.run(
        [str(INSTALL_SH), "--wheel", str(built_wheel)],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert install_res.returncode == 0, install_res.stderr
    assert "export PATH=" in install_res.stdout
    assert str(hb_bin) in install_res.stdout

    symlink = hb_bin / "hb-host"
    target = hb_home / "venv" / "bin" / "hb-host"
    assert symlink.is_symlink()
    assert symlink.resolve() == target.resolve()

    help_res = subprocess.run(
        [str(symlink), "--help"],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert help_res.returncode == 0
    assert "hb-host" in help_res.stdout

    work_dir = tmp_path / "work"
    work_dir.mkdir()
    new_res = subprocess.run(
        [str(symlink), "new", "tiny-test", "--example", "tiny"],
        cwd=work_dir,
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert new_res.returncode == 0, new_res.stderr

    scenario = work_dir / "tiny-test"
    assert (scenario / "project.toml").is_file()
    assert (scenario / "site.toml").is_file()
    for task_name in ("example-practice", "example-exam"):
        task_dir = scenario / "tasks" / task_name
        assert task_dir.is_dir()
        assert os.access(task_dir / "solution" / "solve.sh", os.X_OK)
        assert os.access(task_dir / "tests" / "test.sh", os.X_OK)

    uninstall_res = subprocess.run(
        [str(INSTALL_SH), "--uninstall"],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert uninstall_res.returncode == 0, uninstall_res.stderr
    assert not symlink.exists()
    assert not symlink.is_symlink()
    assert not hb_home.exists()

    # Uninstall should be idempotent when already clean.
    uninstall_again = subprocess.run(
        [str(INSTALL_SH), "--uninstall"],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert uninstall_again.returncode == 0


def test_install_script_rejects_python_below_3_12(
    tmp_path: Path, built_wheel: Path
) -> None:
    stub_py = tmp_path / "python311_stub.sh"
    stub_py.write_text("#!/bin/sh\necho 3.11\nexit 1\n", encoding="utf-8")
    stub_py.chmod(0o755)

    env, hb_home, hb_bin, _ = _isolated_env(tmp_path, hb_python=str(stub_py))
    res = subprocess.run(
        [str(INSTALL_SH), "--wheel", str(built_wheel)],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert res.returncode != 0
    assert "3.12" in res.stderr
    assert not (hb_home / "venv").exists()
    assert not (hb_bin / "hb-host").exists()


def test_install_script_missing_local_wheel_fails_without_venv(tmp_path: Path) -> None:
    env, hb_home, hb_bin, _ = _isolated_env(tmp_path)
    missing_wheel = tmp_path / "does-not-exist.whl"
    res = subprocess.run(
        [str(INSTALL_SH), "--wheel", str(missing_wheel)],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert res.returncode != 0
    assert not (hb_home / "venv").exists()
    assert not (hb_bin / "hb-host").exists()


def test_install_script_relative_hb_home_and_hb_bin_dir(
    tmp_path: Path, built_wheel: Path
) -> None:
    env, _, _, _ = _isolated_env(tmp_path)
    env["HB_HOME"] = "./rel-home"
    env["HB_BIN_DIR"] = "./rel-bin"

    install_res = subprocess.run(
        [str(INSTALL_SH), "--wheel", str(built_wheel)],
        cwd=tmp_path,
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert install_res.returncode == 0, install_res.stderr

    symlink = tmp_path / "rel-bin" / "hb-host"
    target = tmp_path / "rel-home" / "venv" / "bin" / "hb-host"
    assert symlink.is_symlink()
    assert Path(os.readlink(symlink)).is_absolute()
    assert symlink.resolve() == target.resolve()

    help_res = subprocess.run(
        [str(symlink), "--help"],
        cwd=tmp_path,
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert help_res.returncode == 0, help_res.stderr

    uninstall_res = subprocess.run(
        [str(INSTALL_SH), "--uninstall"],
        cwd=tmp_path,
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert uninstall_res.returncode == 0, uninstall_res.stderr
    assert not symlink.exists()
    assert not symlink.is_symlink()
    assert not (tmp_path / "rel-home").exists()


def test_install_script_exported_cdpath_with_relative_wheel(
    tmp_path: Path, built_wheel: Path
) -> None:
    env, hb_home, hb_bin, _ = _isolated_env(tmp_path)
    rel_dir = tmp_path / "rel"
    rel_dir.mkdir()
    rel_wheel = rel_dir / built_wheel.name
    shutil.copy2(built_wheel, rel_wheel)
    env["CDPATH"] = f"/tmp:{tmp_path}"

    res = subprocess.run(
        [str(INSTALL_SH), "--wheel", f"rel/{built_wheel.name}"],
        cwd=tmp_path,
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert res.returncode == 0, res.stderr

    symlink = hb_bin / "hb-host"
    assert symlink.is_symlink()
    assert symlink.resolve() == (hb_home / "venv" / "bin" / "hb-host").resolve()

    help_res = subprocess.run(
        [str(symlink), "--help"],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert help_res.returncode == 0, help_res.stderr


def test_install_script_rejects_malformed_python_version_string(
    tmp_path: Path, built_wheel: Path
) -> None:
    stub_py = tmp_path / "python_malformed_stub.sh"
    stub_py.write_text("#!/bin/sh\necho '3.'\nexit 0\n", encoding="utf-8")
    stub_py.chmod(0o755)

    env, hb_home, hb_bin, _ = _isolated_env(tmp_path, hb_python=str(stub_py))
    res = subprocess.run(
        [str(INSTALL_SH), "--wheel", str(built_wheel)],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert res.returncode != 0
    assert "Illegal number" not in res.stderr
    assert "3.12" in res.stderr
    assert not (hb_home / "venv").exists()
    assert not (hb_bin / "hb-host").exists()



def _copy_checkout(dst: Path) -> Path:
    dst.mkdir(parents=True, exist_ok=True)
    shutil.copy2(INSTALL_SH, dst / "install.sh")
    (dst / "install.sh").chmod(0o755)
    shutil.copy2(ROOT / "pyproject.toml", dst / "pyproject.toml")
    if (ROOT / "README.md").is_file():
        shutil.copy2(ROOT / "README.md", dst / "README.md")
    shutil.copytree(
        ROOT / "src",
        dst / "src",
        ignore=shutil.ignore_patterns("__pycache__", "*.pyc", "*.egg-info"),
    )
    return dst


def _set_readonly(tree: Path, readonly: bool) -> None:
    if readonly:
        for root, _dirs, files in os.walk(tree, topdown=False):
            for name in files:
                p = Path(root) / name
                p.chmod(p.stat().st_mode & ~0o222)
            r = Path(root)
            r.chmod(r.stat().st_mode & ~0o222)
    else:
        for root, _dirs, files in os.walk(tree, topdown=True):
            r = Path(root)
            r.chmod(r.stat().st_mode | stat.S_IWUSR | stat.S_IRUSR | stat.S_IXUSR)
            for name in files:
                p = Path(root) / name
                p.chmod(p.stat().st_mode | stat.S_IWUSR | stat.S_IRUSR)


def _snapshot_tree(tree: Path) -> set[str]:
    items: set[str] = set()
    for root, dirs, files in os.walk(tree):
        rel_root = Path(root).relative_to(tree)
        for d in dirs:
            items.add(str(rel_root / d))
        for f in files:
            items.add(str(rel_root / f))
    return items


def _env_with_failing_network_tools(tmp_path: Path, env: dict[str, str]) -> dict[str, str]:
    fake_bin = tmp_path / "fake-net-bin"
    fake_bin.mkdir(parents=True, exist_ok=True)
    for tool in ("curl", "git"):
        stub = fake_bin / tool
        stub.write_text("#!/bin/sh\nexit 22\n", encoding="utf-8")
        stub.chmod(0o755)
    patched = dict(env)
    patched["PATH"] = f"{fake_bin}{os.pathsep}{env['PATH']}"
    return patched


def test_install_script_auto_local_readonly_checkout(tmp_path: Path) -> None:
    repo_ro = _copy_checkout(tmp_path / "repo_ro")
    before = _snapshot_tree(repo_ro)
    _set_readonly(repo_ro, True)
    try:
        env, hb_home, hb_bin, _ = _isolated_env(tmp_path)
        res = subprocess.run(
            [str(repo_ro / "install.sh")],
            cwd=repo_ro,
            capture_output=True,
            text=True,
            env=env,
            check=False,
        )
        assert res.returncode == 0, res.stderr
        assert f"正在从本地源码目录安装: {repo_ro.resolve()}" in res.stdout

        symlink = hb_bin / "hb-host"
        assert symlink.is_symlink()
        assert symlink.resolve() == (hb_home / "venv" / "bin" / "hb-host").resolve()

        help_res = subprocess.run(
            [str(symlink), "--help"],
            capture_output=True,
            text=True,
            env=env,
            check=False,
        )
        assert help_res.returncode == 0, help_res.stderr

        work_dir = tmp_path / "work"
        work_dir.mkdir()
        new_res = subprocess.run(
            [str(symlink), "new", "tiny-test", "--example", "tiny"],
            cwd=work_dir,
            capture_output=True,
            text=True,
            env=env,
            check=False,
        )
        assert new_res.returncode == 0, new_res.stderr
        for task_name in ("example-practice", "example-exam"):
            task_dir = work_dir / "tiny-test" / "tasks" / task_name
            assert os.access(task_dir / "solution" / "solve.sh", os.X_OK)
            assert os.access(task_dir / "tests" / "test.sh", os.X_OK)

        assert _snapshot_tree(repo_ro) == before
    finally:
        _set_readonly(repo_ro, False)


def test_install_script_piped_stdin_does_not_autodetect_local_checkout(
    tmp_path: Path, built_wheel: Path
) -> None:
    repo_copy = _copy_checkout(tmp_path / "repo_copy")
    script_text = INSTALL_SH.read_text(encoding="utf-8")

    env_wheel, hb_home_w, hb_bin_w, _ = _isolated_env(tmp_path / "w")
    res_wheel = subprocess.run(
        ["/bin/sh", "-s", "--", "--wheel", str(built_wheel)],
        input=script_text,
        cwd=repo_copy,
        capture_output=True,
        text=True,
        env=env_wheel,
        check=False,
    )
    assert res_wheel.returncode == 0, res_wheel.stderr
    assert "正在从本地源码目录安装" not in res_wheel.stdout
    assert (hb_bin_w / "hb-host").is_symlink()
    assert (hb_home_w / "venv" / "bin" / "hb-host").is_file()

    env_net, hb_home_n, hb_bin_n, _ = _isolated_env(tmp_path / "n")
    env_net = _env_with_failing_network_tools(tmp_path / "n", env_net)
    res_piped = subprocess.run(
        ["/bin/sh"],
        input=script_text,
        cwd=repo_copy,
        capture_output=True,
        text=True,
        env=env_net,
        check=False,
    )
    assert res_piped.returncode != 0
    assert "正在从本地源码目录安装" not in res_piped.stdout
    assert not (hb_bin_n / "hb-host").exists()
    assert (hb_home_n / "venv").exists()


def test_install_script_local_flag_relative_path_with_spaces_and_defaults(
    tmp_path: Path,
) -> None:
    spaced_repo = _copy_checkout(tmp_path / "my local checkout")
    before = _snapshot_tree(spaced_repo)

    env1, hb_home1, hb_bin1, _ = _isolated_env(tmp_path / "case1")
    env1["CDPATH"] = f"/tmp:{tmp_path}"
    res1 = subprocess.run(
        [str(INSTALL_SH), "--local", "./my local checkout"],
        cwd=tmp_path,
        capture_output=True,
        text=True,
        env=env1,
        check=False,
    )
    assert res1.returncode == 0, res1.stderr
    assert f"正在从本地源码目录安装: {spaced_repo.resolve()}" in res1.stdout
    assert (hb_bin1 / "hb-host").is_symlink()
    assert (hb_home1 / "venv" / "bin" / "hb-host").is_file()
    assert _snapshot_tree(spaced_repo) == before

    # --local at end of args defaults to SCRIPT_DIR even when cwd is outside repo.
    env2, _, hb_bin2, _ = _isolated_env(tmp_path / "case2")
    outside_cwd = tmp_path / "outside"
    outside_cwd.mkdir()
    res2 = subprocess.run(
        [str(spaced_repo / "install.sh"), "--local"],
        cwd=outside_cwd,
        capture_output=True,
        text=True,
        env=env2,
        check=False,
    )
    assert res2.returncode == 0, res2.stderr
    assert f"正在从本地源码目录安装: {spaced_repo.resolve()}" in res2.stdout
    assert (hb_bin2 / "hb-host").is_symlink()

    # --local followed by another flag must not swallow that flag.
    res_help = subprocess.run(
        [str(spaced_repo / "install.sh"), "--local", "--help"],
        cwd=outside_cwd,
        capture_output=True,
        text=True,
        env=env2,
        check=False,
    )
    assert res_help.returncode == 0
    assert "一键安装" in res_help.stdout

    # Missing or invalid local source dir must fail before creating venv.
    env_bad, hb_home_bad, hb_bin_bad, _ = _isolated_env(tmp_path / "case_bad")
    empty_dir = tmp_path / "empty_dir"
    empty_dir.mkdir()
    for bad_target in (tmp_path / "does-not-exist", empty_dir):
        res_bad = subprocess.run(
            [str(INSTALL_SH), "--local", str(bad_target)],
            capture_output=True,
            text=True,
            env=env_bad,
            check=False,
        )
        assert res_bad.returncode != 0
        assert not (hb_home_bad / "venv").exists()
        assert not (hb_bin_bad / "hb-host").exists()


def test_install_script_remote_flag_and_hb_ref_env_skip_local_autodetect(
    tmp_path: Path,
) -> None:
    repo_copy = _copy_checkout(tmp_path / "repo_copy")

    for label, args, extra_env in (
        ("remote", ["--remote"], {}),
        ("hb_ref_env", [], {"HB_REF": "v0.1.0"}),
    ):
        env, _, hb_bin, _ = _isolated_env(tmp_path / label)
        env = _env_with_failing_network_tools(tmp_path / label, env)
        env.update(extra_env)
        res = subprocess.run(
            [str(repo_copy / "install.sh"), *args],
            cwd=repo_copy,
            capture_output=True,
            text=True,
            env=env,
            check=False,
        )
        assert res.returncode != 0
        assert "正在从本地源码目录安装" not in res.stdout
        assert not (hb_bin / "hb-host").exists()


@pytest.mark.parametrize(
    ("args_template", "extra_env_template"),
    [
        (["--local", "--wheel", "{wheel}"], {}),
        (["--local", "--remote"], {}),
        (["--local", "--ref", "main"], {}),
        (["--wheel", "{wheel}", "--remote"], {}),
        (["--local"], {"HB_WHEEL": "{wheel}"}),
        (["--remote"], {"HB_WHEEL": "{wheel}"}),
    ],
)
def test_install_script_conflicting_source_flags(
    tmp_path: Path,
    built_wheel: Path,
    args_template: list[str],
    extra_env_template: dict[str, str],
) -> None:
    env, hb_home, hb_bin, _ = _isolated_env(tmp_path)
    args = [item.format(wheel=str(built_wheel)) for item in args_template]
    for k, v in extra_env_template.items():
        env[k] = v.format(wheel=str(built_wheel))

    res = subprocess.run(
        [str(INSTALL_SH), *args],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert res.returncode == 2
    assert "不能与" in res.stderr
    assert not (hb_home / "venv").exists()
    assert not (hb_bin / "hb-host").exists()
