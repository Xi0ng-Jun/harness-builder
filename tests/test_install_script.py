from __future__ import annotations

import os
from pathlib import Path
import shutil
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
    assert "--wheel" in res.stdout
    assert "--ref" in res.stdout
    assert "--uninstall" in res.stdout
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
