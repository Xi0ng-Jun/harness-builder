# signoff-bot

Standalone Python 3.12 standard-library CLI agent that reads a task description from `stdin`, gathers workspace context, calls an Anthropic Messages-compatible endpoint (`/v1/messages`), writes `<write_file path="...">...</write_file>` outputs safely inside `--workdir`, and optionally runs harness extensions from `--config-dir`.

## Requirements

- Python 3.12+ standard library only (zero third-party dependencies; works offline in `--network none` containers).

## Usage

```sh
signoff-bot --version

signoff-bot \
  --model claude-sonnet-4-5 \
  --base-url http://127.0.0.1:8080 \
  --api-key "$API_KEY" \
  --max-tokens 4096 \
  --config-dir /opt/hb-harness \
  --workdir /workspace \
  --log-dir /logs/agent/hb/signoff-bot \
  < task.txt
```

## `--config-dir` Structure

- `system_prompt.txt`: System prompt sent on every turn.
- `config.json`: Optional JSON settings:
  - `scan_recursive` (`bool`, default `false`): Scan subdirectories when building default workspace context.
  - `max_file_chars` (`int`, default `1500`): Maximum characters read per file in default workspace scan.
  - `max_turns` (`int`, default `8`): Maximum model turns when `plugin.py` registers tools or `post_check`.
- `plugin.py` (optional Python module):
  - `build_context(workdir: Path, task: str) -> str`: Custom initial user message builder.
  - `get_tools(workdir: Path) -> tuple[list[dict], Callable[[str, dict], str]]`: Registers Anthropic-format tool schemas and executor callback.
  - `post_check(workdir: Path, task: str) -> str | None`: Validates deliverables after a non-tool turn; returning a non-empty error string prompts a repair turn if turns remain.

## Diagnostics

When `--log-dir` is provided, `trace.json` is written containing scanned files, turn-by-turn HTTP status/usage, tool calls, `post_check` results, written files, and errors (without `api_key`).
