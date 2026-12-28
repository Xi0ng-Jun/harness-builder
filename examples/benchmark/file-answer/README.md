# File-Answer Benchmark Example (Docker-Free, Continuous Score)

`examples/benchmark/file-answer` is a self-contained, zero-Docker benchmark project
demonstrating Harness Builder's external Benchmark Adapter protocol (`mode = "benchmark"`)
with continuous scoring in `[0.0, 1.0]` and a strict pass threshold `pass_at = 1.0`.

## Directory Layout

- `adapters/file-answer/`
  - `adapter.toml`: Schema v1 manifest (`kind = "file"`, `paths = ["answer.json"]`, `min = 0.0`, `max = 1.0`, `failure = 0.0`, `pass_at = 1.0`).
  - `prepare`: Validates and copies the task source tree into a clean pack data directory.
  - `score`: Primary continuous scorer evaluating `answer.json` items against `private/<task_id>/rubric.json`.
  - `official`: Independent conformance oracle computing item verdicts via exact `Decimal`/`Fraction` arithmetic in an isolated temporary workspace without importing or invoking `./score`.
- `data/`: Catalog (`catalog.json`) with 3 `practice` tasks and 2 `reserved` tasks across disjoint task groups (`require_disjoint_groups = true`), plus `checks/<task>/{reference,wrong}` samples demonstrating partial-credit scores (`0.25`, `0.5`, `0.75`) as well as `0.0` and `1.0`.
- `harness/`: Editable initial solver prompt (`PROMPT.md`) and script (`solve.py`).
- `versions/{stock,improved}/`: Frozen solver harness snapshots referenced by `comparisons.toml`.
- `project.toml`, `protocols/comparison.toml`, `comparisons.toml`: Ready-to-preview benchmark configuration.

## Typical Workflow

```sh
# 1. Seal an immutable pack from the adapter and source data
HB_TRUSTED_NATIVE=1 hb-host bench prepare \
  --adapter adapters/file-answer \
  --source data \
  --out packs/file-answer \
  --allow-dynamic \
  --require-disjoint-groups

# 2. Verify scorer vs independent official oracle conformance across practice samples
HB_TRUSTED_NATIVE=1 hb-host bench check \
  --pack packs/file-answer \
  --conformance all

# 3. Pure read-only plan preview (zero adapter execution, zero model calls)
hb-host plan

# 4. Preview paired comparison across frozen stock vs improved harness snapshots
hb-host --state states/compare compare plan --spec comparisons.toml
```
