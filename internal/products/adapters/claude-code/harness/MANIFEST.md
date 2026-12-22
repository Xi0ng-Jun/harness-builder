# Claude Code as it is

`start` passes the task (stdin) to Claude Code through the launcher `"$HB_HOST" _launch claude-code`. Nothing about the tasks is in this version: no instructions, no tools, no settings.

Places a later version may fill, all read by `start`:

- `CLAUDE.md`: text added to the system prompt.
- `settings.json`: Claude Code settings (hooks and so on).
- `bin/`: programs put on the agent's PATH.

`start` may also pass other Claude Code arguments to the launcher, or do work of its own before or after. The launcher sets the model, the permission mode, the output format and the researcher's fixed settings; arguments for those are dropped.
