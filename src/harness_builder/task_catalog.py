"""Expand packaged split metadata, never benchmark contents or executable hooks."""
from hashlib import sha256
from pathlib import Path
import re
import tomllib

from .project_paths import ConfigError


# Only explicitly released exam groups are available in the bank. In particular,
# the proposed ADB split is not implicitly released by installing its metadata.
BANK_GROUPS = {'alw/reserve': ('alw', 'reserve')}


def _manifest(name):
    if not isinstance(name, str) or not re.fullmatch(r'[a-z0-9]+(?:-[a-z0-9]+)*', name):
        raise ConfigError('tasks.taskset: expected a packaged task set name')
    manifest = Path(__file__).with_name('tasksets') / (name + '.toml')
    if not manifest.is_file():
        raise ConfigError('tasks.taskset: unknown packaged task set')
    raw = manifest.read_bytes()
    data = tomllib.loads(raw.decode())
    return data, sha256(raw).hexdigest()


def proposal(name):
    """The line setup and tasks check print for a task set whose split is only proposed."""
    return (f'note: the split of task set {name} is a proposal that has not been confirmed '
            f'(status = "proposed" in tasksets/{name}.toml)')


def bank_group(selection):
    if not isinstance(selection, str) or selection not in BANK_GROUPS:
        raise ConfigError('tasks.exam_group: unknown built-in exam group; see hb-host tasks list')
    name, key = BANK_GROUPS[selection]
    data, digest = _manifest(name)
    return name, data['sets'][key], data, digest


def expand(tasks):
    """(the [tasks] table with the set's lists, reference kind, manifest hash, status)."""
    data, digest = _manifest(tasks['taskset'])
    if 'groups' in tasks:
        raise ConfigError('tasks.groups: cannot override named task set groups')
    expanded = {**data.get('options', {}), **tasks}
    expanded.pop('taskset')
    for side in ('practice', 'exam'):
        selector = tasks.get(side)
        members = data['sets'][side]
        if selector == side:
            expanded[side] = members
        elif (not isinstance(selector, list) or not selector or
              any(not isinstance(x, str) or x not in members for x in selector)):
            raise ConfigError(f'tasks.{side}: use "{side}" or an explicit subset of that split')
    expanded['groups'] = {tid: data['groups'][tid] for side in ('practice', 'exam') for tid in expanded[side]}
    return expanded, data['reference'], digest, data['status']
