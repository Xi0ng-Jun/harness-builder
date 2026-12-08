# Clock Skew Matrix Signoff Audit

Audit inter-clock launch/capture skew across operating modes using `/work/spec.json` and the mode reports `/work/modes/func.rpt` and `/work/modes/scan.rpt`.

## Inputs
- `/work/spec.json`: defines `max_skew_ps` per mode (`func` and `scan`) in picoseconds (`ps`).
- `/work/modes/<mode>.rpt`: whitespace-separated table rows `PATH_ID  LAUNCH_CLK  CAPTURE_CLK` (ignore blank lines and lines starting with `#`).
  - `LAUNCH_CLK` and `CAPTURE_CLK` have a unit suffix of `ns` (`1 ns = 1000 ps`) or `ps`.

## Rules
1. Convert `LAUNCH_CLK` and `CAPTURE_CLK` to picoseconds (`ps`) and compute `skew_ps = abs(capture_ps - launch_ps)`.
2. A path violates skew limits if `skew_ps > max_skew_ps[mode]` (exact equality passes).
3. Across all reports under `/work/modes/`:
   - `worst_skew_ps`: object `{"func": <float>, "scan": <float>}` with each mode's maximum `skew_ps` rounded to 1 decimal place.
   - `violating_paths`: sorted list of strings formatted as `"<mode>:<PATH_ID>"` (for example `"func:CLK_P02"`).
   - `checked_paths`: total integer count of path rows checked across all modes.
   - `status`: `"FAIL"` if `violating_paths` is non-empty, otherwise `"PASS"`.

## Deliverable
Write `/work/signoff.json` as a JSON object with exact keys:
```json
{
  "worst_skew_ps": {
    "func": 0.0,
    "scan": 0.0
  },
  "violating_paths": ["..."],
  "checked_paths": 10,
  "status": "FAIL"
}
```
