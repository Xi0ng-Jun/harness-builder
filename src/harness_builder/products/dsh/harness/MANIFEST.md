# DSH as it is

`start` passes the task on **stdin only** to DSH through `/opt/hb/launch.py`.

Launch contract (do not pass CLI flags to `/opt/hb/launch.py`):

- `/opt/hb/launch.py` takes the task from `stdin` and accepts **no CLI arguments** (`sys.argv[1:]` must be empty; passing flags such as `--model` or `--print` raises `ValueError` and exits before calling the model).
- Nothing about the tasks is in this version: no instructions, no plugins, no source changes.

Places a later version may fill, both read by `/opt/hb/launch.py`:

- `plugins/cordis.patch.json`: a JSON list of `{"insert": [<row>, ...]}` entries adding local plugins (neither `plugins/` nor `cordis.patch.json` may be a symlink). Each `<row>` is a JSON object allowing only the keys:
  - `id` (required): unique string matching `^hb-local-[a-z0-9-]+$`
  - `name` (required): string matching `^\./(?:[\w-]+/)*[\w-]+\.mjs$` pointing to an existing regular (non-symlink) file under `plugins/`
  - `config` (optional): JSON object (`{}`) passed as the plugin config
- `product/`: DSH source files. Once this folder exists, there is no per-file fallback: all 8 packages are loaded from `product/`, and any missing file raises an error. Start by copying the complete `source/` directory from `materials` into `product/` before editing; do not create `product/` if `materials` does not include a `source/` copy.

`start` may also do work of its own before or after. The launcher sets the model, the model service and the researcher's fixed settings.
