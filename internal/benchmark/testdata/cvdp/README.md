# CVDP Regression & Schedule Compatibility Fixtures (`internal/benchmark/testdata/cvdp`)

These small, zero-private-dependency fixtures distill the four historical grading/conformance
bug classes and the frozen 408-block paired schedule geometry from CVDP Stage 1.5 / Stage 2
into generic `internal/benchmark` and `internal/exam` regression tests (Plan Section G9).

No private logs, proprietary RTL, Docker images, or external Python libraries are used.

## 1. Frozen Paired Schedule Converter & Synthetic 68-Task CSV

- `stage15_to_schedule.py`: Converts `stage15-pairs.csv` schedules (`pair_id,round,pool,position,task,ip,first,second`) into canonical `[]exam.Block` JSON (and optional `exam.Spec` JSON via `--spec-out`) accepted by `internal/exam.ImportSchedule`.
- `synthetic_stage15_pairs.csv`: Bundled zero-private-data fixture with the exact Stage 1.5 scale and structure:
  - **68 tasks** across **47 task families (`ip`)**
  - **2 pools** (`PoolA`: `1a` vs `2a`; `PoolB`: `1c` vs `3a`)
  - **3 rounds** (`1..3`) = **408 paired blocks / 816 slots**
  - Exact 34/34 first-launch balance per arm in every `(pool, round)`.

```sh
python3 -B internal/benchmark/testdata/cvdp/stage15_to_schedule.py --self-test
python3 -B internal/benchmark/testdata/cvdp/stage15_to_schedule.py \
  internal/benchmark/testdata/cvdp/synthetic_stage15_pairs.csv \
  --spec-out /tmp/spec.json --out /tmp/blocks.json
```

## 2. Four Grading Conformance Bug-Class Fixtures

Each subdirectory contains a complete `adapter/` (`adapter.toml`, `score`, `official`) and
`data/` (`catalog.json`, `tasks/`, `private/`, `checks/`) tree ready for `benchmark.Prepare`
followed by `benchmark.CheckConformance`:

1. **`cwd_mismatch/`** — *Configured working directory vs official final working directory*:
   - Both `score` and `official` compute the **exact same numeric score** (`1.0` on `reference`, `0.0` on `wrong` and `nop`), but `score` executes from `$SUBMISSION/code/rundir` while `official` executes from `$SUBMISSION/rundir`.
   - `CheckConformance` must report `status = "mismatch"` with a `cwd` difference despite equal scores.
2. **`service_order/`** — *Multi-service preprocessing reorders service execution*:
   - `private/multiservice-01/services.conf` declares `z_elaborate` followed by `a_verify`.
   - `score` preprocesses services into a sorted dictionary (`["a_verify", "z_elaborate"]`), whereas `official` preserves declaration order (`["z_elaborate", "a_verify"]`).
   - `CheckConformance` must report `status = "mismatch"` with a `services` order difference.
3. **`shared_build_dir/`** — *Multi-service verifiers improperly share a mutable build directory*:
   - `score` runs `svc_bus` and `svc_core` against a single shared `$OUTPUT/shared_build` mount, allowing `svc_bus`'s build artifact (`link.ok`) to mask a broken `svc_core` build on the `wrong` sample (`score = 1.0`).
   - `official` gives each service an isolated clean build directory (`$OUTPUT/build_svc_bus`, `$OUTPUT/build_svc_core`), catching the `svc_core` failure (`score = 0.5`) as well as mount/cwd divergence.
   - `CheckConformance` must report `status = "mismatch"`.
4. **`exit_vs_log_mismatch/`** — *Process exit code disagrees with authoritative log diagnostics*:
   - Task `zero-exit-fail-log`: runner exits `0` after emitting `ERROR: mismatch` and `*** TEST FAILED ***`; buggy `score` trusts exit code `0` (`1.0`) while `official` classifies the failure banner (`0.0`, `failure_class = "log_failure_banner"`).
   - Task `nonzero-exit-pass-log`: runner prints `TESTS PASSED` before crashing with exit code `1`; buggy `score` trusts the log banner (`1.0`) while `official` requires exit code `0` (`0.0`, `failure_class = "nonzero_exit"`).
   - `CheckConformance` must report `status = "mismatch"` on score, `failure_class`, and service records.
