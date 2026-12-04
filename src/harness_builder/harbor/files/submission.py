"""Snapshot the declared outputs of a product folder that may be live and is not trusted."""
from contextlib import contextmanager
import os
import shutil
import stat

if __package__:
    from .artifacts import declared
else:
    from artifacts import declared


@contextmanager
def opened(name, flags, parent=None):
    fd = os.open(name, flags | os.O_NOFOLLOW | os.O_NONBLOCK, dir_fd=parent)
    try:
        yield fd
    finally:
        os.close(fd)


def copy_entry(parent, name, dst):
    with opened(name, os.O_RDONLY, parent) as fd:
        info = os.fstat(fd)
        if stat.S_ISDIR(info.st_mode):
            dst.mkdir()
            for child in os.listdir(fd):
                copy_entry(fd, child, dst / child)
        elif stat.S_ISREG(info.st_mode) and info.st_nlink == 1:
            with os.fdopen(fd, 'rb', closefd=False) as src, dst.open('xb') as out:
                shutil.copyfileobj(src, out)
        else:
            raise ValueError('unsafe file in submission')


def copy_path(parent, parts, dst):
    """Copy ``parts[0]/parts[1]/...`` below the open folder ``parent``; False if it is absent."""
    name, rest = parts[0], parts[1:]
    if name not in os.listdir(parent):
        return False
    if rest:
        with opened(name, os.O_RDONLY | os.O_DIRECTORY, parent) as fd:  # a link here is an error
            return copy_path(fd, rest, dst)
    dst.parent.mkdir(parents=True, exist_ok=True)
    copy_entry(parent, name, dst)
    return True


def snapshot(product, dest, entries):
    """Copy each declared output found in ``product/artifacts`` to ``dest``.

    Returns container path -> path of the copy relative to ``dest``, or None when the
    product does not have that output. Anything else in the product is left alone.
    """
    paths = declared(entries)
    dest.mkdir(mode=0o700)
    result = dict.fromkeys(paths)
    with opened(product, os.O_RDONLY | os.O_DIRECTORY) as root:
        for source, rel in paths.items():
            if copy_path(root, ('artifacts', *rel.split('/')), dest / rel):
                result[source] = rel
    return result
