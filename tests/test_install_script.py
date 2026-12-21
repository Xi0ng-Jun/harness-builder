from __future__ import annotations

import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import tarfile

import pytest

ROOT = Path(__file__).resolve().parent.parent
INSTALL_SH = ROOT / "install.sh"


def _write_sha256(archive: Path) -> Path:
    digest = hashlib.sha256(archive.read_bytes()).hexdigest()
    sha = archive.with_name(archive.name + ".sha256")
    sha.write_text(f"{digest}  {archive.name}\n", encoding="utf-8")
    return sha


@pytest.fixture(scope="module")
def mock_package(tmp_path_factory: pytest.TempPathFactory) -> Path:
    build_root = tmp_path_factory.mktemp("hb_mock_package")
    top_name = "hb-0.0.1-mock-linux-amd64"
    top = build_root / top_name
    (top / "runtime" / "bin").mkdir(parents=True)
    hb_host = top / "hb-host"
    hb_host.write_text(
        "#!/bin/sh\n"
        'if [ "${1:-}" = "--help" ]; then\n'
        "  echo 'mock hb-host help'\n"
        "  exit 0\n"
        "fi\n"
        'echo "mock hb-host $*"\n',
        encoding="utf-8",
    )
    hb_host.chmod(0o755)
    python = top / "runtime" / "bin" / "python3"
    python.write_text("#!/bin/sh\nexit 0\n", encoding="utf-8")
    python.chmod(0o755)
    (top / "GO-LICENSE").write_text("mock license\n", encoding="utf-8")

    out_dir = build_root / "dist-release"
    out_dir.mkdir()
    archive = out_dir / f"{top_name}.tar.gz"
    with tarfile.open(archive, "w:gz") as tar:
        tar.add(top, arcname=top_name)
    _write_sha256(archive)
    return archive


def _isolated_env(
    tmp_path: Path,
    *,
    hb_home: Path | None = None,
    hb_bin: Path | None = None,
) -> tuple[dict[str, str], Path, Path, Path]:
    hb_home = hb_home or tmp_path / "hb-home"
    hb_bin = hb_bin or tmp_path / "hb-bin"
    fake_home = tmp_path / "home"
    fake_home.mkdir(parents=True, exist_ok=True)
    for name in (".bashrc", ".profile", ".bash_profile", ".zshrc"):
        (fake_home / name).write_text(f"# sentinel {name}\n", encoding="utf-8")

    path_parts = [
        p
        for p in os.environ.get("PATH", "/usr/bin:/bin").split(os.pathsep)
        if p and p != str(hb_bin)
    ]
    env = dict(os.environ)
    for key in ("HB_ARCHIVE", "HB_HOME", "HB_BIN_DIR", "CDPATH"):
        env.pop(key, None)
    env.update(
        {
            "HOME": str(fake_home),
            "HB_HOME": str(hb_home),
            "HB_BIN_DIR": str(hb_bin),
            "PATH": os.pathsep.join(path_parts),
        }
    )
    return env, hb_home, hb_bin, fake_home


def _run(
    env: dict[str, str],
    *args: str | Path,
    cwd: Path | None = None,
    script: Path = INSTALL_SH,
) -> subprocess.CompletedProcess[str]:
    return subprocess.run(
        [str(script), *(str(arg) for arg in args)],
        cwd=cwd,
        env=env,
        capture_output=True,
        text=True,
        check=False,
        timeout=60,
    )


def _shell_configs(fake_home: Path) -> dict[str, str]:
    return {
        name: (fake_home / name).read_text(encoding="utf-8")
        for name in (".bashrc", ".profile", ".bash_profile", ".zshrc")
    }


def test_install_script_is_executable_and_prints_offline_help(tmp_path: Path) -> None:
    assert os.access(INSTALL_SH, os.X_OK)
    env, _, _, _ = _isolated_env(tmp_path)
    res = _run(env, "--help")
    assert res.returncode == 0, res.stderr
    assert "本地离线" in res.stdout
    assert "--archive" in res.stdout
    assert "--uninstall" in res.stdout
    assert "无需 root" in res.stdout
    assert "不修改任何 shell 配置" in res.stdout
    assert "--wheel" not in res.stdout
    assert "--program" not in res.stdout
    assert "docker" not in res.stdout.lower()


def test_install_script_rejects_unknown_flag_and_missing_archive_value(tmp_path: Path) -> None:
    env, hb_home, hb_bin, _ = _isolated_env(tmp_path)
    bad_flag = _run(env, "--no-such-flag")
    assert bad_flag.returncode == 2
    assert "未知参数" in bad_flag.stderr

    missing_val = _run(env, "--archive")
    assert missing_val.returncode == 2
    assert "--archive" in missing_val.stderr

    empty_val = _run(env, "--archive=")
    assert empty_val.returncode == 2
    assert "--archive=" in empty_val.stderr
    assert not hb_home.exists()
    assert not (hb_bin / "hb-host").exists()


@pytest.mark.parametrize(
    "old_flag",
    ["--wheel", "--local", "--remote", "--ref", "--program", "--check"],
)
def test_install_script_removed_legacy_modes_are_rejected(
    tmp_path: Path, old_flag: str
) -> None:
    env, hb_home, hb_bin, _ = _isolated_env(tmp_path)
    res = _run(env, old_flag)
    assert res.returncode == 2
    assert "未知参数" in res.stderr
    assert not hb_home.exists()
    assert not (hb_bin / "hb-host").exists()


def test_install_mock_package_and_uninstall(tmp_path: Path, mock_package: Path) -> None:
    env, hb_home, hb_bin, fake_home = _isolated_env(tmp_path)
    before_configs = _shell_configs(fake_home)

    install = _run(env, "--archive", mock_package)
    assert install.returncode == 0, install.stderr
    assert "export PATH=" in install.stdout
    assert "未修改任何 shell 配置文件" in install.stdout

    link = hb_bin / "hb-host"
    assert link.is_symlink()
    assert Path(os.readlink(link)).is_absolute()
    assert link.resolve() == (hb_home / "hb-host").resolve()
    assert (hb_home / "hb-host").is_file()
    assert os.access(hb_home / "hb-host", os.X_OK)
    assert (hb_home / "runtime" / "bin" / "python3").is_file()
    assert (hb_home / ".hb-install").is_file()

    help_res = subprocess.run(
        [str(link), "--help"],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert help_res.returncode == 0
    assert "mock hb-host help" in help_res.stdout
    assert _shell_configs(fake_home) == before_configs

    uninstall = _run(env, "--uninstall")
    assert uninstall.returncode == 0, uninstall.stderr
    assert not link.exists()
    assert not link.is_symlink()
    assert not hb_home.exists()
    assert _shell_configs(fake_home) == before_configs

    # Uninstall is idempotent once the installation is gone.
    again = _run(env, "--uninstall")
    assert again.returncode == 0, again.stderr
    assert _shell_configs(fake_home) == before_configs


def test_install_defaults_to_script_dist_release_package(
    tmp_path: Path, mock_package: Path
) -> None:
    repo = tmp_path / "offline repo"
    (repo / "dist-release").mkdir(parents=True)
    script = repo / "install.sh"
    shutil.copy2(INSTALL_SH, script)
    script.chmod(0o755)
    shutil.copy2(mock_package, repo / "dist-release" / mock_package.name)
    shutil.copy2(
        mock_package.with_name(mock_package.name + ".sha256"),
        repo / "dist-release" / f"{mock_package.name}.sha256",
    )

    env, hb_home, hb_bin, _ = _isolated_env(tmp_path)
    outside = tmp_path / "outside"
    outside.mkdir()
    res = _run(env, cwd=outside, script=script)
    assert res.returncode == 0, res.stderr
    link = hb_bin / "hb-host"
    assert link.is_symlink()
    assert link.resolve() == (hb_home / "hb-host").resolve()
    assert _run(env, "--uninstall").returncode == 0
    assert not hb_home.exists()
    assert not link.is_symlink()


def test_install_fails_when_checksum_missing_or_wrong(
    tmp_path: Path, mock_package: Path
) -> None:
    env, hb_home, hb_bin, _ = _isolated_env(tmp_path / "missing")
    no_sha = tmp_path / "missing" / "package copy.tar.gz"
    no_sha.parent.mkdir(parents=True, exist_ok=True)
    shutil.copy2(mock_package, no_sha)
    res = _run(env, "--archive", no_sha)
    assert res.returncode != 0
    assert ".sha256" in res.stderr
    assert not hb_home.exists()
    assert not (hb_bin / "hb-host").exists()

    env2, hb_home2, hb_bin2, _ = _isolated_env(tmp_path / "wrong")
    bad_archive = tmp_path / "wrong" / "package copy.tar.gz"
    bad_archive.parent.mkdir(parents=True, exist_ok=True)
    shutil.copy2(mock_package, bad_archive)
    bad_archive.with_name(bad_archive.name + ".sha256").write_text(
        ("0" * 64) + f"  {bad_archive.name}\n",
        encoding="utf-8",
    )
    res2 = _run(env2, "--archive", bad_archive)
    assert res2.returncode != 0
    assert "校验" in res2.stderr
    assert not hb_home2.exists()
    assert not (hb_bin2 / "hb-host").exists()


def test_install_missing_archive_and_invalid_tarball_fail_cleanly(tmp_path: Path) -> None:
    env, hb_home, hb_bin, _ = _isolated_env(tmp_path)
    missing = tmp_path / "does-not-exist.tar.gz"
    res = _run(env, "--archive", missing)
    assert res.returncode != 0
    assert "找不到" in res.stderr
    assert not hb_home.exists()
    assert not (hb_bin / "hb-host").exists()

    env2, hb_home2, hb_bin2, _ = _isolated_env(tmp_path / "invalid")
    invalid = tmp_path / "invalid" / "not-a-package.tar.gz"
    invalid.parent.mkdir(parents=True, exist_ok=True)
    with tarfile.open(invalid, "w:gz") as tar:
        payload = tmp_path / "invalid" / "payload.txt"
        payload.write_text("not a package\n", encoding="utf-8")
        tar.add(payload, arcname="payload.txt")
    _write_sha256(invalid)
    res2 = _run(env2, "--archive", invalid)
    assert res2.returncode != 0
    assert "结构无效" in res2.stderr or "hb-host" in res2.stderr
    assert not hb_home2.exists()
    assert not (hb_bin2 / "hb-host").exists()


def test_install_refuses_to_overwrite_bin_link_or_home(
    tmp_path: Path, mock_package: Path
) -> None:
    env, hb_home, hb_bin, _ = _isolated_env(tmp_path / "bin-conflict")
    hb_bin.mkdir(parents=True)
    previous = hb_bin / "hb-host"
    previous.write_text("previous installation\n", encoding="utf-8")
    res = _run(env, "--archive", mock_package)
    assert res.returncode != 0
    assert "其他安装" in res.stderr or "HB_BIN_DIR" in res.stderr
    assert previous.read_text(encoding="utf-8") == "previous installation\n"
    assert not hb_home.exists()

    env2, hb_home2, hb_bin2, _ = _isolated_env(tmp_path / "home-conflict")
    hb_home2.mkdir(parents=True)
    keep = hb_home2 / "keep.txt"
    keep.write_text("existing data\n", encoding="utf-8")
    res2 = _run(env2, "--archive", mock_package)
    assert res2.returncode != 0
    assert "拒绝覆盖" in res2.stderr
    assert keep.read_text(encoding="utf-8") == "existing data\n"
    assert not (hb_bin2 / "hb-host").exists()


def test_uninstall_preserves_other_installations_and_user_files(tmp_path: Path) -> None:
    env, hb_home, hb_bin, _ = _isolated_env(tmp_path)
    other_home = tmp_path / "other-install"
    other_home.mkdir()
    other_bin = other_home / "hb-host"
    other_bin.write_text("other binary\n", encoding="utf-8")
    hb_bin.mkdir(parents=True)
    link = hb_bin / "hb-host"
    link.symlink_to(other_bin)

    hb_home.mkdir(parents=True)
    sentinel = hb_home / "user-file.txt"
    sentinel.write_text("not managed by this installer\n", encoding="utf-8")

    res = _run(env, "--uninstall")
    assert res.returncode == 0, res.stderr
    assert link.is_symlink()
    assert link.resolve() == other_bin.resolve()
    assert sentinel.read_text(encoding="utf-8") == "not managed by this installer\n"
    assert other_bin.read_text(encoding="utf-8") == "other binary\n"


def test_install_and_uninstall_handle_spaces_and_relative_paths(
    tmp_path: Path, mock_package: Path
) -> None:
    env, hb_home, hb_bin, _ = _isolated_env(
        tmp_path / "case spaces",
        hb_home=tmp_path / "case spaces" / "install home" / "hb home",
        hb_bin=tmp_path / "case spaces" / "bin dir" / "my bin",
    )
    package_dir = tmp_path / "case spaces" / "packages with spaces"
    package_dir.mkdir(parents=True)
    archive = package_dir / "hb mock package.tar.gz"
    shutil.copy2(mock_package, archive)
    shutil.copy2(
        mock_package.with_name(mock_package.name + ".sha256"),
        package_dir / f"{archive.name}.sha256",
    )
    env["HB_ARCHIVE"] = str(archive)
    env["CDPATH"] = f"/tmp:{tmp_path}"

    res = _run(env, cwd=tmp_path)
    assert res.returncode == 0, res.stderr
    link = hb_bin / "hb-host"
    assert link.is_symlink()
    assert Path(os.readlink(link)).is_absolute()
    assert link.resolve() == (hb_home / "hb-host").resolve()
    help_res = subprocess.run(
        [str(link), "--help"],
        capture_output=True,
        text=True,
        env=env,
        check=False,
    )
    assert help_res.returncode == 0
    assert "mock hb-host help" in help_res.stdout

    uninstall = _run(env, "--uninstall", cwd=tmp_path)
    assert uninstall.returncode == 0, uninstall.stderr
    assert not link.is_symlink()
    assert not hb_home.exists()

    rel_root = tmp_path / "relative case"
    rel_root.mkdir()
    env2, _, _, _ = _isolated_env(rel_root)
    env2["HB_HOME"] = "./rel home/hb home"
    env2["HB_BIN_DIR"] = "./rel bin dir"
    env2["CDPATH"] = f"/tmp:{tmp_path}"
    res2 = _run(env2, "--archive", mock_package, cwd=rel_root)
    assert res2.returncode == 0, res2.stderr
    rel_link = rel_root / "rel bin dir" / "hb-host"
    rel_target = rel_root / "rel home" / "hb home" / "hb-host"
    assert rel_link.is_symlink()
    assert Path(os.readlink(rel_link)).is_absolute()
    assert rel_link.resolve() == rel_target.resolve()
    uninstall2 = _run(env2, "--uninstall", cwd=rel_root)
    assert uninstall2.returncode == 0, uninstall2.stderr
    assert not rel_link.is_symlink()
    assert not (rel_root / "rel home" / "hb home").exists()
