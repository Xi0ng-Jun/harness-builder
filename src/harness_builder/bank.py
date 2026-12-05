"""Local bank accounting. Only setup can publish a use; listing never walks tasks."""
from contextlib import contextmanager
from datetime import datetime, timezone
import fcntl
import json
import os
from pathlib import Path
import stat
from tempfile import NamedTemporaryFile
from uuid import uuid4

from .project_paths import ConfigError, plain_path, publish, vacant
from .task_catalog import BANK_GROUPS, bank_group

LEDGER = '.hb-usage.json'


@contextmanager
def _locked(bank, *, write):
    if bank is None:
        raise ConfigError('site.toml task_bank: configure a private local task bank directory')
    bank = plain_path(Path.cwd(), bank, 'task bank')
    fd = os.open(bank, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX if write else fcntl.LOCK_SH)
        yield bank, fd
    finally:
        os.close(fd)


def _published(row):
    # Match a unique receipt, not merely the presence of some scenario directory.
    marker = Path(row['project_path']).parent / 'scenario' / ('.hb-use-' + row['receipt'])
    try:
        plain_path(Path.cwd(), marker, 'bank publication receipt')
        info = marker.lstat()
    except (FileNotFoundError, NotADirectoryError):
        return False
    return stat.S_ISREG(info.st_mode) and info.st_nlink == 1 and info.st_size == 0


def _uses(bank):
    path = bank / LEDGER
    try:
        info = path.lstat()
    except FileNotFoundError:
        return []
    if not stat.S_ISREG(info.st_mode) or info.st_nlink != 1:
        raise ConfigError('task bank: unsafe usage ledger')
    try:
        rows = json.loads(path.read_bytes())
        if not isinstance(rows, list):
            raise ValueError
        keys = set()
        for row in rows:
            if (not isinstance(row, dict) or set(row) - {'group', 'project', 'project_path', 'time', 'receipt'}
                    or not all(isinstance(row[k], str) and row[k] for k in ('group', 'project', 'project_path', 'time'))
                    or not Path(row['project_path']).is_absolute() or '..' in Path(row['project_path']).parts):
                raise ValueError
            key = row['group'], row['project_path']
            if key in keys:
                raise ValueError
            keys.add(key)
            if 'receipt' in row and (not isinstance(row['receipt'], str) or len(row['receipt']) != 32
                                     or any(c not in '0123456789abcdef' for c in row['receipt'])):
                raise ValueError
    except (ValueError, KeyError, TypeError, RecursionError):
        raise ConfigError('task bank: invalid usage ledger; restore it before continuing') from None
    result = []
    for row in rows:
        if 'receipt' in row and not _published(row):
            continue  # Unpublished intent, e.g. process died before rename.
        row.pop('receipt', None)
        result.append(row)
    return result


def _save(bank, fd, rows):
    # Replace rather than truncate: readers can see only complete versions.
    with NamedTemporaryFile(dir=bank, prefix='.hb-usage-', delete=False, mode='w', encoding='utf-8') as tmp:
        try:
            json.dump(rows, tmp, indent=2)
            tmp.write('\n')
            tmp.flush()
            os.fsync(tmp.fileno())
            os.replace(tmp.name, bank / LEDGER)
            os.fsync(fd)
        finally:
            Path(tmp.name).unlink(missing_ok=True)


def publish_use(project, stage):
    """Under the bank lock, publish exactly once and count the project/group once."""
    with _locked(project.task_bank, write=True) as (bank, fd):
        vacant(project.scenario, 'setup')
        rows = _uses(bank)
        group, config = project.exam_group, str(project.path)
        if any(row['group'] == group and row['project_path'] == config for row in rows):
            publish(stage, project.scenario, 'setup')
            return
        row = {'group': group, 'project': project.name, 'project_path': config,
               'time': datetime.now(timezone.utc).isoformat()}
        receipt = uuid4().hex
        (stage / ('.hb-use-' + receipt)).touch(mode=0o600, exist_ok=False)
        _save(bank, fd, [*rows, dict(row, receipt=receipt)])
        # The no-replace rename is the commit point. An interrupted final ledger
        # rewrite leaves a recoverable intent, not an unaccounted published use.
        try:
            publish(stage, project.scenario, 'setup')
        except (OSError, ConfigError):
            _save(bank, fd, rows)
            raise
        try:
            _save(bank, fd, [*rows, row])
        except OSError:
            # Publication has already committed. The durable intent plus receipt
            # still records this use; do not report the successful setup as failed.
            return 'Published; keep the scenario receipt until the next bank ledger checkpoint.'
        return None


def list_groups(site):
    """Return catalog sizes and distinct successful project counts, not inventory or private paths."""
    with _locked(site.task_bank, write=False) as (bank, _fd):
        uses = _uses(bank)
        return {'groups': [{'id': group, 'tasks': len(bank_group(group)[1]),
                            'uses': sum(row['group'] == group for row in uses)} for group in BANK_GROUPS]}
