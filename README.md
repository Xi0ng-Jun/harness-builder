# Harness Builder first-use lab

Standalone synthetic support-ticket exercise for product revision `743c2bb`. This branch is a distribution kit, not a development branch. Clone into a fresh directory. Use Bash, Python 3.12+, and an existing Claude Code runtime. The model service is read from the environment by the host; never put a key in the command arguments.

```bash
bash setup.sh /path/to/runtimes MODEL_NAME
source ./enter.sh manual
```

In a second terminal, from the same checkout, run `source ./enter.sh delegated`. The two arms have separate business inputs and share the installation, site and clock. Setup does not start the clock or call a model.

When both operators are ready, run `lab-time start` once. Use `lab-time` to check the remaining time. Prefix foreground validation and execution with `lab-time` instead of `hb-host`. This limits those commands only, not the operator agent or detached processes. Do not use background execution. No exam is authorized.

The manual operator starts with the files in `manual/`; `MANUAL.md` contains optional outside assistance. The delegated operator starts in `delegated/` with the brief in `DELEGATE.txt`. Do not use the other arm's work or the help directory for the delegated run.
