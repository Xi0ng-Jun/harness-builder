"""Create a native file-program case with separate public and private inputs."""
from __future__ import annotations

from pathlib import Path

from . import project, task_toml
from .project_paths import ConfigError

SKELETON = (
    ('instruction.md', '', 0o644),
    ('input/input.txt', '', 0o644),
    ('private/label', '', 0o600),
)


def create(task_id: str, *, tasks_dir: str | Path | None = None) -> dict:
    """Create a case under the project's tasks root or an explicit directory."""
    if not project.IDENTIFIER.fullmatch(task_id):
        raise ConfigError(f'task id {project.show(task_id)}: use letters, digits, ., _, -')
    if task_id == task_toml.DEFAULTS_NAME:
        raise ConfigError(f'task id {project.show(task_id)} is reserved for shared task defaults')
    if tasks_dir is not None:
        if not str(tasks_dir).strip():
            raise ConfigError('--tasks: expected a non-empty folder path')
        tasks_root = Path(tasks_dir).expanduser().resolve()
    else:
        tasks_root = project.tasks_root_of()
    if (tasks_root.exists() or tasks_root.is_symlink()) and not tasks_root.is_dir():
        raise ConfigError(f'{tasks_root}: exists and is not a directory')
    tasks_root.mkdir(parents=True, exist_ok=True)
    defaults_path = tasks_root / task_toml.DEFAULTS_NAME
    defaults_str: str | None = None
    if defaults_path.exists() or defaults_path.is_symlink():
        task_toml.load_defaults(defaults_path)
        defaults_str = str(defaults_path)
    target = tasks_root / task_id
    try:
        target.mkdir()
    except FileExistsError:
        raise ConfigError(f'{target} already exists; choose another task id') from None
    files: list[str] = []
    for rel, content, mode in SKELETON:
        dest = target / rel
        dest.parent.mkdir(parents=True, exist_ok=True)
        dest.write_text(content, encoding='utf-8')
        dest.chmod(mode)
        files.append(rel)
    return {
        'task': task_id,
        'folder': str(target),
        'files': files,
        'defaults': defaults_str,
    }
