# Timing Slack Signoff Audit

Inspect the timing margin requirements in `/work/spec.json` and all corner timing reports under `/work/corners/` (`*.rpt`).

## Input Format
- `/work/spec.json` defines `min_setup_slack_ps` and `min_hold_slack_ps` (both in picoseconds, `ps`).
- Each `/work/corners/*.rpt` file contains whitespace-separated timing path rows:
  `ENDPOINT  CHECK_TYPE  SLACK`
  Blank lines and lines starting with `#` are comments and must be ignored.
- `CHECK_TYPE` is either `setup` or `hold`.
- `SLACK` is a signed decimal number with a unit suffix of either `ns` (nanoseconds, `1 ns = 1000 ps`) or `ps` (picoseconds).

## Rules
1. Convert every path's slack to picoseconds (`ps`).
2. A path violates timing if:
   - `CHECK_TYPE == "setup"` and `slack_ps < min_setup_slack_ps`, or
   - `CHECK_TYPE == "hold"` and `slack_ps < min_hold_slack_ps`.
   (Equality with the minimum margin passes.)
3. Across all corners and all paths:
   - `worst_setup_slack_ps`: minimum setup slack in `ps`, rounded to 1 decimal place.
   - `worst_hold_slack_ps`: minimum hold slack in `ps`, rounded to 1 decimal place.
   - `violating_endpoints`: sorted list of unique endpoint names that fail setup or hold in any corner.
   - `total_paths_checked`: total integer count of timing rows across all corner reports.
   - `status`: `"FAIL"` if `violating_endpoints` is non-empty, otherwise `"PASS"`.

## Deliverable
Write `/work/signoff.json` as a JSON object with exact keys:
```json
{
  "worst_setup_slack_ps": -24.0,
  "worst_hold_slack_ps": -8.6,
  "violating_endpoints": ["..."],
  "total_paths_checked": 15,
  "status": "FAIL"
}
```
