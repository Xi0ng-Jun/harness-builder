"""A task's declared outputs: where they are in the container and in a product folder.

A product folder (a run's ``HB_OUT``, or a folder the developer builds for ``hb score``)
holds each declared output under ``artifacts/`` at its container path without the leading
slash: ``/work/out/answer.txt`` is ``artifacts/work/out/answer.txt``. Nothing else in the
folder is scored.
"""
import json
from pathlib import Path, PurePosixPath
import shutil
import stat


def declared(entries):
    """Container path of each declared output -> its path inside ``artifacts/``.

    ``entries`` is Harbor's ``artifacts`` list: an absolute path, or a table with
    ``source`` and optionally ``destination`` and ``exclude``. Harbor's ``destination``
    only says where Harbor keeps its own download, so it does not matter here.
    """
    if not isinstance(entries, list) or not entries:
        raise ValueError('the task declares no artifacts, so there is nothing to score')
    result = {}
    for entry in entries:
        source = entry.get('source') if isinstance(entry, dict) else entry
        if isinstance(entry, dict) and entry.get('service') not in (None, 'main'):
            raise ValueError(f'artifact {source!r} comes from another service: not supported')
        path = PurePosixPath(source) if isinstance(source, str) else None
        if (path is None or str(path) != source or path.anchor != '/' or len(path.parts) < 2
                or '..' in path.parts or '\0' in source or path.parts[1] == 'logs'):
            raise ValueError(f'unsupported artifact path: {source!r}')
        for other in map(PurePosixPath, result):
            if path == other or path in other.parents or other in path.parents:
                raise ValueError(f'artifact paths overlap: {source!r} and {str(other)!r}')
        result[source] = source.lstrip('/')
    return result


def _copy_regular(src, dst):
    # The trial has stopped before collection: no solver can race these checks.
    try:
        mode = src.lstat().st_mode
    except FileNotFoundError:
        return False
    if stat.S_ISREG(mode):
        shutil.copyfile(src, dst)
    elif stat.S_ISDIR(mode):
        dst.mkdir()
        for child in src.iterdir():
            _copy_regular(child, dst / child.name)
    else:
        return False
    return True


def collect(trial: Path, out: Path, entries):
    """Copy what Harbor downloaded for each declared output into ``out/artifacts``.

    Returns container path -> path relative to ``out`` (None when Harbor did not get it).
    Harbor's manifest says where under the trial folder it put each download.
    """
    paths = declared(entries)
    dest = out / 'artifacts'
    dest.mkdir()  # fresh host-owned folder, never merged into an earlier product
    result = dict.fromkeys(paths)
    downloads = trial / 'artifacts'
    manifest = downloads / 'manifest.json'
    if downloads != downloads.resolve() or manifest.is_symlink() or not manifest.is_file():
        return result
    if manifest.stat().st_size > 1024 * 1024:
        raise ValueError('oversized Harbor artifact manifest')
    rows = json.loads(manifest.read_bytes())
    if not isinstance(rows, list):
        raise ValueError('invalid Harbor artifact manifest')
    for row in rows:
        if not isinstance(row, dict) or row.get('status') != 'ok':
            continue
        source, where = row.get('source'), row.get('destination')
        if source not in paths or result[source] or row.get('service') not in (None, 'main'):
            continue
        src = trial / where if isinstance(where, str) else downloads
        if downloads not in src.parents or src.resolve() != src:
            continue  # not a plain path inside Harbor's download folder
        target = dest / paths[source]
        target.parent.mkdir(parents=True, exist_ok=True)
        if _copy_regular(src, target):
            result[source] = f'artifacts/{paths[source]}'
    return result
