"""Which projects use a shared exam group: one JSON line per (group, project path)."""
from datetime import datetime, timezone
import json

from .project_paths import ConfigError
from .task_catalog import BANK_GROUPS, bank_group

RECORD = 'usage.jsonl'


def _uses(bank) -> list[dict]:
    try:
        text = (bank / RECORD).read_text(encoding='utf-8')
    except FileNotFoundError:
        return []
    return [json.loads(line) for line in text.splitlines() if line.strip()]


def record_use(project) -> None:
    """Count this project once for its exam group, however often setup is run."""
    path = str(project.path)
    if any(row['group'] == project.exam_group and row['project_path'] == path
           for row in _uses(project.task_bank)):
        return
    row = {'group': project.exam_group, 'project': project.name, 'project_path': path,
           'time': datetime.now(timezone.utc).isoformat()}
    with (project.task_bank / RECORD).open('a', encoding='utf-8') as f:
        f.write(json.dumps(row) + '\n')


def list_groups(site):
    """The shared exam groups, their size and how many projects used each."""
    if site.task_bank is None:
        raise ConfigError(f'{site.path}: task_bank is not set')
    uses = _uses(site.task_bank)
    return {'groups': [{'id': group, 'tasks': len(bank_group(group)[1]),
                        'uses': sum(row['group'] == group for row in uses)} for group in BANK_GROUPS]}
