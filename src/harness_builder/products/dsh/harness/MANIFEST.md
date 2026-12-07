# DSH as it is

`start` passes the task (stdin) to DSH through the launcher at `/opt/hb/launch.py`. Nothing about the tasks is in this version: no instructions, no plugins, no source changes.

Places a later version may fill, both read by the launcher:

- `plugins/cordis.patch.json`: a list of `{"insert": [...]}` entries adding local plugins. Each row has an `id` starting with `hb-local-` and a `name` of the form `./file.mjs`, a file under `plugins/`.
- `product/`: DSH source files. Once this folder exists, there is no per-file fallback: all 8 packages are loaded from `product/`, and any missing file raises an error. Start by copying the complete `source/` directory from `materials` into `product/` before editing; do not create `product/` if `materials` does not include a `source/` copy.

`start` may also do work of its own before or after. The launcher sets the model, the model service and the researcher's fixed settings.
