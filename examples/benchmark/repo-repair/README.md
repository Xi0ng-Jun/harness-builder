# Repo-Repair Benchmark Example (Patch Replay, Hidden Suite, Executable Bits)

`examples/benchmark/repo-repair` is a self-contained multi-turn repository repair
benchmark demonstrating Harness Builder's `kind = "patch"` submission capture/replay,
executable-bit preservation on CLI wrappers, hidden test grading, and an independent
`official` conformance oracle running per-test isolated subprocesses in a fresh temp directory.

## Key Properties

- **Patch capture & executable bits (`submission.kind = "patch"`)**: Each task workspace is a Python + shell repository (`bin/<tool>`, `src/<module>.py`, `tests/test_public.py`). In `csv-ledger-cli`, fixing the repository requires restoring `+x` on `bin/ledger-report` as well as repairing `src/ledger.py`; in `kv-store-cli`, modifying `bin/kvctl` must preserve its `0755` mode across `Capture` and `Apply`.
- **Hidden test suite (`private/<task_id>/hidden_suite.py`)**: 4 unit/CLI integration tests per task (`score = passed / total` in `[0, 1]`, `pass_at = 1.0`).
- **Independent `official` oracle (`adapters/repo-repair/official`)**: Copies the replayed tree into a fresh `/tmp/hbreporepair_<hex>` sandbox (normalized via narrow pre-declared `[conformance] temp_prefixes = ["/tmp/hbreporepair_"]`), discovers `test_*` methods via Python `ast`, and runs each test method in its own clean subprocess without importing `./score`.

## Typical Workflow

```sh
# 1. Seal an immutable pack
HB_TRUSTED_NATIVE=1 hb-host bench prepare \
  --adapter adapters/repo-repair \
  --source data \
  --out packs/repo-repair \
  --allow-dynamic \
  --require-disjoint-groups

# 2. Run dual-path conformance check (reference=1.0, wrong=0.5, nop=0.25, replay)
HB_TRUSTED_NATIVE=1 hb-host bench check \
  --pack packs/repo-repair \
  --conformance all

# 3. Preview benchmark plan or frozen paired comparison
hb-host plan
hb-host --state states/compare compare plan --spec comparisons.toml
```
