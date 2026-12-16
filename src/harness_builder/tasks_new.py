"""hb-host tasks new: scaffold a Harbor task skeleton."""
from __future__ import annotations

from pathlib import Path

from . import project, task_toml
from .project_paths import ConfigError

TASK_TOML = '''schema_version = "1.4"
# 交卷文件路径（容器内绝对路径）；可改为本题实际输出路径或添加多个文件
artifacts = ["/work/answer"]

[environment]
workdir = "/work"

# 如需限制单题时长可取消下面注释；未写时沿用项目 [solver] hours_per_task
# [agent]
# timeout_sec = 1800
'''

DOCKERFILE = f'''FROM {project.PYTHON_IMAGE}
WORKDIR /work

# TODO: 用 COPY 把公开输入放进 /work（与 instruction.md 一致），并安装运行依赖。
# 注意：不要把 solution/ 或 tests/ 放进镜像；镜像须保留 python3，且运行时容器完全断网。
'''

SOLVE_SH = '''#!/usr/bin/env bash
set -eu

# TODO: 在此编写参考解，生成 task.toml artifacts 声明的交卷文件（默认 /work/answer）。
# 未填写前故意返回非零，防止空骨架误通过 hb-host tasks check --run。
exit 1
'''

TEST_SH = '''#!/usr/bin/env bash
set -eu
mkdir -p /logs/verifier
reward=0

# TODO: 校验交卷文件并更新 reward（例如用 cmp -s 逐字节比对 /work/answer 与预期答案）：
# if printf '%s\\n' '25' | cmp -s - /work/answer; then reward=1; fi

printf '%s\\n' "$reward" > /logs/verifier/reward.txt
'''

SKELETON = (
    ('instruction.md', '', 0o644),
    ('task.toml', TASK_TOML, 0o644),
    ('environment/Dockerfile', DOCKERFILE, 0o644),
    ('solution/solve.sh', SOLVE_SH, 0o755),
    ('tests/test.sh', TEST_SH, 0o755),
)


def create(task_id: str, *, tasks_dir: str | Path | None = None) -> dict:
    """Create a Harbor task skeleton under ``tasks_dir`` or ``project.toml`` ``[tasks] path``."""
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
        if mode == 0o755:
            dest.chmod(mode)
        files.append(rel)
    return {
        'task': task_id,
        'folder': str(target),
        'files': files,
        'defaults': defaults_str,
    }
