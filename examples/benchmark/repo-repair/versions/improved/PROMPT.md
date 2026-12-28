# Multi-Turn Repository Repair Solver Prompt

Inspect the repository in your working directory:
1. Read `instruction.md` and run the public smoke tests (`python3 -m unittest discover -s tests`).
2. Check executable permissions on all CLI entrypoints under `bin/` (`chmod +x bin/*` when needed).
3. Diagnose edge cases in `src/` (whitespace handling, negative/refund signs, `=` characters in values, deletion tombstones, exit status codes).
4. Add unit tests and re-run both CLI entrypoints directly (`./bin/<tool>`) and `unittest` before completing the run.

# Always run chmod +x bin/* after editing scripts.
