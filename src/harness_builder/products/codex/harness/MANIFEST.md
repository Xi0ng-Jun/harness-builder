# Codex as it is

`start` passes the task on **stdin only** to Codex through `/opt/hb/launch.py`.

Launch contract (do not pass CLI flags to `/opt/hb/launch.py`):

- `/opt/hb/launch.py` takes the task from `stdin` and accepts **no CLI arguments** (`sys.argv[1:]` must be empty; passing arguments raises `ValueError` and exits before calling the model).
- Nothing about the tasks is in this version: no instructions, no skills, no extra tools.

Places a later version may fill:

- `codex-home/`: copied into `$CODEX_HOME` (`$HB_LOGS/codex-home`) before Codex starts (`AGENTS.md`, `config.toml`, `skills/`, `prompts/`). Must not be a symbolic link or contain `auth.json`.
- `bin/`: programs put on the agent's `PATH` (prepared by `start`).

`start` may also do work of its own before or after. `/opt/hb/launch.py` sets the model, model provider (`hb` via `HB_MODEL_URL` and `HB_MODEL_KEY`), reasoning effort, and `web_search = "disabled"` via `-c` overrides after copying `codex-home/`, so those fixed settings cannot be changed from the harness.
