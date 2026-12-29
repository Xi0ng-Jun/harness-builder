"""Transport private staging files into a stopped Docker container."""

from pathlib import Path, PurePosixPath
import subprocess
import tarfile
import tempfile


def _add(archive: tarfile.TarFile, source: Path, name: PurePosixPath) -> None:
    info = archive.gettarinfo(str(source), arcname=name.as_posix())
    if info is None or not (info.isdir() or info.isfile()):
        raise ValueError(f"unsupported private upload member: {name}")
    # With Config.User unset, Docker preserves archive owners. A capability-
    # restricted uid 0 cannot access private files carrying the host uid.
    info.uid = info.gid = 0
    info.uname = info.gname = ""
    info.mode = 0o700 if info.isdir() else 0o600
    if info.isdir():
        archive.addfile(info)
        for child in sorted(source.iterdir()):
            _add(archive, child, name / child.name)
    else:
        with source.open("rb") as data:
            archive.addfile(info, data)


def upload_private(docker: str, cid: str, source: Path, destination: str, *, contents_only: bool = False) -> None:
    target = PurePosixPath(destination)
    if target.anchor != "/" or ".." in target.parts or "\x00" in destination:
        raise ValueError(f"invalid container destination: {destination!r}")
    relative = target.relative_to("/")
    if source.is_symlink() or (not contents_only and not relative.parts):
        raise ValueError(f"invalid private upload to {destination!r}")
    with tempfile.TemporaryFile(dir=source.parent) as stream:
        with tarfile.open(fileobj=stream, mode="w") as archive:
            if contents_only:
                # Leave the image's workdir (possibly /) and its ownership intact.
                for child in sorted(source.iterdir()):
                    _add(archive, child, relative / child.name)
            else:
                _add(archive, source, relative)
            if not archive.members:
                return
        stream.seek(0)
        # Keep -a: Docker maps archive entries to Config.User when configured.
        result = subprocess.run([docker, "cp", "-a", "-", f"{cid}:/"], stdin=stream,
                                capture_output=True, text=True, errors="replace", timeout=60)
        if result.returncode:
            raise RuntimeError(f"docker cp to {destination} failed: {result.stderr.strip()[-1500:]}")
