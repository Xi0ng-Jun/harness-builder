# Tiny Native Example

This minimal paired project uses the built-in Go portable runtime and the
built-in `weighted-strings-v1` scorer. It needs neither Docker nor Python.

It contains one practice case (`example-practice`) and one held-out exam case
(`example-exam`). Do not put `answers/` or `wrong.json` inside `inputs/`.

## Quickstart

1. Register a local site:
   `hb-host prepare --local --apply`
2. Preview the auto-discovered draft:
   `hb-host --json connect --agent portable`
3. Save the confirmed draft as `project.toml`:
   `hb-host --json connect --apply < draft.json`
4. Validate samples offline (no model calls):
   `HB_TRUSTED_NATIVE=1 hb-host plan --test`
5. Read-only task structure check:
   `hb-host tasks check`
