# signoff-bot Harness Manifest

This directory (`$HB_HARNESS`, mounted read-only at `/opt/hb-harness` during solver runs) controls the behavior of `signoff-bot`.

## Files

1. `start` (`0755` executable)
   - Entrypoint run by `hb-host` with the task prompt on `stdin` and `cwd` set to the task `workdir`.
   - Must invoke `exec python3 -B /opt/hb/launch.py`.

2. `system_prompt.txt`
   - System prompt text passed to the model on every turn.

3. `config.json`
   - Optional JSON configuration object:
     - `scan_recursive` (`bool`, default `false`): When `false`, only top-level regular files in `workdir` are scanned; set `true` to scan subdirectories recursively.
     - `max_file_chars` (`int`, default `1500`): Character cap per scanned file when using the default workspace scanner.
     - `max_turns` (`int`, default `8`): Maximum model turns allowed when `plugin.py` provides tools or `post_check`. Without tools or `post_check`, `signoff-bot` executes a single turn.

4. `plugin.py` (optional)
   - Dynamically loaded by `signoff-bot` if present in `--config-dir`. May define any subset of these hooks:
     - `build_context(workdir: Path, task: str) -> str`
       Overrides how the initial user prompt is constructed from `workdir` and `task`.
     - `get_tools(workdir: Path) -> tuple[list[dict], Callable[[str, dict], str]]`
       Returns `(tools_schema, execute_tool_fn)` where `tools_schema` is a list of Anthropic tool definitions (`{"name": ..., "description": ..., "input_schema": ...}`) and `execute_tool_fn(name, tool_input)` returns a string result (exceptions are caught and returned as `is_error: True` `tool_result` blocks).
     - `post_check(workdir: Path, task: str) -> str | None`
       Called when a turn finishes without `tool_use` (after applying any `<write_file>` blocks). Returning a non-empty string sends that error back to the model for repair if turns remain.

## Immutable Launcher Contract (`/opt/hb/launch.py`)

- `launch.py` reads `model` and `settings` (`max_output_tokens`, default `4096`) strictly from `/opt/hb/fixed.json` and rejects unknown or invalid settings.
- `launch.py` reads `HB_MODEL_URL` and `HB_MODEL_KEY` from the container environment and ignores any CLI arguments passed by `start`.
- Neither `start` nor `plugin.py` can alter `model`, `max_tokens`, the gateway URL, or the gateway API key.
