"""Delivery (rule 6): freeze the delivered version, with an optional practice trial.

The delivered version is the last one the developer agent named. The check

1. looks at the stored version: it must still match its recorded hash and have an
   executable ``start`` and a non-empty ``MANIFEST.md``;
2. freezes it: the version, its hash and the manifest's hash go on the ledger, and
   from then on the exam accepts only a folder with exactly that hash;
3. unless the approved scenario chose static checks only, runs one practice
   task with a new copy of the folder in a new temporary
   directory outside the state directory, with the scenario's own limits, on a
   budget pool of its own (so it works when the development budget is used up).

The trial passes when the run command and the score command both ended with exit
code 0 inside their time limits. The score itself is not looked at. A trial that
meets the researcher's invalid-run condition is neither passed nor failed; the
check is simply done again. A failed check sends the delivery back: the outcome is
on the ledger, the developer agent sees it in ``hb status`` and finds the trial's
records under ``trial/`` of its records folder, and the exam refuses to start.
"""
from __future__ import annotations

import hashlib
import importlib.metadata
import json
import os
import shutil
import tempfile
from pathlib import Path

from .harness_repo import HarnessError, HarnessRepo, make_read_only, make_user_writable, remove_tree, tree_hash
from .ledger import Ledger, now
from .project_paths import overlap
from .runs import Runner
from .scenario import START_NAME
from .state import State, exclusive

TRIAL_AREA = "dev/trial"  # inside the developer agent's records folder
POOL = "delivery"
MANIFEST_NAME = "MANIFEST.md"


class DeliveryError(Exception):
    """There is nothing to check, or the check may not be made now."""


def accepted_from_ledger(ledger: Ledger) -> dict | None:
    """The passed check of the version delivered last, read from a Ledger."""
    named = ledger.last("delivery_designated")
    checked = ledger.last("delivery_checked")
    if named is None or checked is None or checked["seq"] < named["seq"]:
        return None
    data = checked["data"]
    if data["outcome"] != "passed" or data["version"] != named["data"]["version"]:
        return None
    return {**data, "seq": checked["seq"]}


def accepted(state: State) -> dict | None:
    """The passed check of the version delivered last, or None if there is none."""
    return accepted_from_ledger(state.ledger)


def _package_version() -> str:
    try:
        return importlib.metadata.version("harness-builder")
    except importlib.metadata.PackageNotFoundError:
        return "0.2.0"


def _scenario_solver_info(ledger: Ledger) -> tuple[str | None, str | None]:
    sc_entry = ledger.last("scenario")
    if sc_entry is None:
        return None, None
    data = sc_entry.get("data") or {}
    config = data.get("config") or {}
    solver_model = (config.get("models") or {}).get("solver")
    solver_product = None
    sc_path = data.get("path")
    if sc_path:
        try:
            site_json = json.loads((Path(sc_path) / "site.json").read_bytes())
            if isinstance(site_json, dict) and isinstance(site_json.get("product"), str):
                solver_product = site_json["product"]
        except (OSError, ValueError):
            pass
    return solver_product, solver_model


def program_usage(ledger: Ledger, harness: Path) -> dict | None:
    """Only describe the approved interface, never current source files or raw command arguments."""
    frozen = ledger.last('evaluation_frozen')
    program = frozen and frozen['data'].get('program')
    if not program:
        return None
    return dict(program, harness=str(harness), rollback='restore_original_arguments')


def _export_readme(
    *,
    target: Path,
    harness_dir: Path,
    state_dir: Path,
    passed: dict,
    exported_at: str,
    pkg_version: str,
    solver_product: str | None,
    solver_model: str | None,
    program: dict | None = None,
) -> str:
    lines = [
        "# 已导出的交付外挂（Harness）",
        "",
        "## 版本与校验信息",
        "",
        f"- 外挂版本：`{passed['version']}`",
        f"- 树哈希（SHA-256）：`{passed['hash']}`",
        f"- MANIFEST 哈希（SHA-256）：`{passed.get('manifest_sha256') or '—'}`",
        f"- 交付检查账本序号：`#{passed['seq']}`",
        f"- 来源状态目录：`{state_dir}`",
        f"- 导出时间（UTC）：`{exported_at}`",
        f"- harness-builder 版本：`{pkg_version}`",
    ]
    if solver_product:
        lines.append(f"- 来源做题产品：`{solver_product}`")
    if solver_model:
        lines.append(f"- 来源做题模型：`{solver_model}`")
    if program:
        lines.extend(['', '## 接回原程序', '',
                      f"原程序：`{program['entry']}`，预期输出：`{program['artifact']}`。",
                      '可改范围：' + '、'.join(f'`{p}`' for p in program['editable']) + '。'])
        if '{harness}' in program.get('args', []):
            lines.append(f"保留原命令，把配置目录参数改为 `{harness_dir}`。先用公开案例试跑。")
        elif program.get('mode') == 'paired':
            lines.extend(['', f"保留原程序和输入输出参数，只把提示词路径改为 `{harness_dir / program['editable'][0]}`。",
                          '先在独立工作目录用公开输入试跑。'])
        elif program['harness_args']:
            positions = ', '.join(str(i) for i in program['harness_args'])
            lines.extend(['', f'保留原启动方式，把 `agent.command` 第 {positions} 个参数中的 '
                          f'`{{harness}}` 替换为 `{harness_dir}`（程序名为第 0 个参数）。',
                          '其他参数保持不变。先在独立工作目录用公开输入试跑，题面从标准输入传入。'])
        else:
            lines.append(f'原程序未声明配置参数，请先核对程序如何加载 `{harness_dir}`。')
        lines.extend(['', '回退：恢复原启动参数和配置目录。不要覆盖原配置，也不要直接执行容器内的启动脚本。',
                      '', '`tree_hash` 只覆盖 `harness/`，不包含本说明。', ''])
        return '\n'.join(lines)
    lines += [
        "",
        "## 作为下一轮实验的初始外挂",
        "",
        "在下一轮项目的 `project.toml` 中，在 `[solver]` 下加入 `harness`（也可写相对 `project.toml` 的路径）：",
        "",
        "```toml",
        "[solver]",
        f'harness = "{harness_dir}"',
        "```",
        "",
        "修改后运行 `hb-host setup`；如果之后手动改过该目录内的文件，须重新运行 `hb-host setup`。",
        "",
        "## 单独运行外挂",
        "",
        f"- 入口命令：`{harness_dir / START_NAME}`（已恢复可执行与用户可写权限）",
        f"- 改动说明与接口约定详见：`{harness_dir / MANIFEST_NAME}`",
        "- `harness/start` 单独运行时读取环境变量：`HB_TASK`（题面目录）、`HB_HARNESS`（外挂目录）、`HB_OUT`（产物输出目录）、"
        "`HB_MODEL_URL`、`HB_MODEL_KEY`、`HB_MODEL`（以及可选的 `HB_SECONDS` 和 `HB_SETTING_*`）。",
        "",
        "## 哈希核验说明",
        "",
        f"`tree_hash` 只覆盖 `harness/` 目录内的文件、可执行位与符号链接，不包含本 `README.md`。"
        f"导出时已自检 `tree_hash({harness_dir}) == {passed['hash']}`。",
        "",
    ]
    return "\n".join(lines)


def export_accepted(state_root: str | Path, dest: str | Path) -> dict:
    """Export the delivery-accepted harness and usage README.md to ``dest`` (read-only on state)."""
    state_dir = Path(state_root).expanduser().resolve()
    if not state_dir.is_dir() or not (state_dir / "ledger" / "ledger.jsonl").is_file():
        raise DeliveryError(f"{state_dir}: 状态目录无效或缺少 ledger/ledger.jsonl")
    ledger = Ledger(state_dir / "ledger")
    ledger.check()

    passed = accepted_from_ledger(ledger)
    if passed is None:
        raise DeliveryError("还没有通过验收的交付，先运行 deliver")

    version = passed["version"]
    if not (state_dir / "harness" / "versions").is_dir():
        raise HarnessError(f"{state_dir / 'harness'}: 缺少版本仓库")
    repo = HarnessRepo(state_dir / "harness", ledger)
    meta = repo.get(version)
    if meta.get("hash") != passed["hash"] or not repo.verify(version):
        raise HarnessError(f"存储的交付版本 {version} 与记录哈希不一致，无法导出")

    raw_target = Path(dest).expanduser()
    if raw_target.is_symlink():
        raise DeliveryError(f"{dest}: 导出路径不能是符号链接")
    target = raw_target.resolve()
    if target.is_symlink():
        raise DeliveryError(f"{target}: 导出路径不能是符号链接")
    if overlap(target, state_dir):
        raise DeliveryError(f"{target}: 导出目录不能与状态目录 {state_dir} 重叠")

    existed = target.exists()
    if existed:
        if not target.is_dir():
            raise DeliveryError(f"{target}: 导出路径已存在且不是目录")
        if any(target.iterdir()):
            raise DeliveryError(f"{target}: 导出目录非空，请指定空目录或新目录")
    else:
        target.mkdir(parents=True, exist_ok=True)

    dst_harness = target / "harness"
    dst_readme = target / "README.md"
    try:
        shutil.copytree(repo.path(version), dst_harness, symlinks=True)
        file_count = make_user_writable(dst_harness)
        actual_hash = tree_hash(dst_harness)
        if actual_hash != passed["hash"]:
            raise HarnessError(
                f"导出的外挂哈希 {actual_hash} 与交付记录 {passed['hash']} 不一致"
            )
        exported_at = now()
        solver_product, solver_model = _scenario_solver_info(ledger)
        dst_readme.write_text(
            _export_readme(
                target=target,
                harness_dir=dst_harness,
                state_dir=state_dir,
                passed=passed,
                exported_at=exported_at,
                pkg_version=_package_version(),
                solver_product=solver_product,
                solver_model=solver_model,
                program=program_usage(ledger, dst_harness),
            ),
            encoding="utf-8",
        )
    except BaseException:
        if dst_harness.exists() or dst_harness.is_symlink():
            remove_tree(dst_harness)
        dst_readme.unlink(missing_ok=True)
        if not existed and target.exists():
            remove_tree(target)
        raise

    return {
        "export": str(target),
        "harness": str(dst_harness),
        "readme": str(dst_readme),
        "version": version,
        "hash": passed["hash"],
        "seq": passed["seq"],
        "files": file_count,
    }


def _folder_problems(state: State, version: str) -> tuple[list[str], str | None]:
    problems, manifest_hash = [], None
    try:
        folder = state.repo.path(version)
        if not state.repo.verify(version):
            problems.append("the stored version no longer matches its recorded hash")
    except (HarnessError, OSError) as e:
        return [f"the stored version cannot be read: {e}"], None
    start, manifest = folder / START_NAME, folder / MANIFEST_NAME
    if start.is_symlink() or not start.is_file() or not os.access(start, os.X_OK):
        problems.append(f"{START_NAME} is missing or not executable")
    if manifest.is_symlink() or not manifest.is_file() or not manifest.read_bytes().strip():
        problems.append(f"{MANIFEST_NAME} is missing or empty")
    else:
        manifest_hash = hashlib.sha256(manifest.read_bytes()).hexdigest()
    return problems, manifest_hash


def check(state: State, gateway, task: str | None = None) -> dict:
    """Freeze the nominated version, perform the configured check and return its record."""
    with exclusive(state.root, "delivery check"):
        if state.revalidate:
            state.revalidate()
        ledger, scenario = state.ledger, state.scenario
        if ledger.last("exam_started") is not None:
            raise DeliveryError("an exam has been started in this state directory")
        named = ledger.last("delivery_designated")
        if named is None:
            raise DeliveryError("no version has been delivered")
        task = scenario.practice[0] if task is None else task
        if task not in scenario.practice:
            raise DeliveryError(f"task {task!r} is not a practice task")
        version, digest = named["data"]["version"], named["data"]["hash"]
        base = {"version": version, "hash": digest, "designation": named["seq"]}

        problems, manifest_hash = _folder_problems(state, version)
        if not problems and state.repo.get(version)['hash'] != digest:
            problems.append('the stored version differs from the nomination')
        if scenario.developer.get('delivery_check') == 'static':
            base['mode'] = 'static'
        if problems:
            return ledger.append("delivery_checked", **base, outcome="failed",
                                 problems=problems, task=None, area=None, run=None)["data"]
        ledger.append("delivery_frozen", **base, manifest_sha256=manifest_hash)
        if base.get('mode') == 'static':
            return ledger.append('delivery_checked', **base, outcome='passed', problems=[],
                                 task=None, area=None, run=None, manifest_sha256=manifest_hash)['data']

        checked = dict(base, task=task, area=TRIAL_AREA, manifest_sha256=manifest_hash)

        def completed(record):
            problems = []
            if record['invalid']['verdict'] == 'invalid':
                outcome = 'invalid'
                problems.append('the trial run met the invalid-run condition: '
                                + record['invalid'].get('reason', ''))
            else:
                for name in ('run', 'score'):
                    result = record[name + '_result']
                    if result['timed_out']:
                        problems.append(f'the {name} command ran into its time limit')
                    elif result['exit_code'] != 0:
                        problems.append(f"the {name} command ended with exit code {result['exit_code']}")
                outcome = 'failed' if problems else 'passed'
            checked.update(run=record['run'], outcome=outcome, problems=problems)
            return 'delivery_checked', checked

        fresh = Path(tempfile.mkdtemp(prefix="hb-trial-"))
        try:
            copy = fresh / "harness"
            shutil.copytree(state.repo.path(version), copy, symlinks=True)
            make_read_only(copy)
            runner = Runner(state, TRIAL_AREA, scenario.practice, gateway=gateway, pool=POOL)
            runner.run(task, version, harness=copy, completion=completed)
        finally:
            remove_tree(fresh)
        return checked
