# DRC Waiver Triage

Classify raw DRC violations against approved waivers for the current tapeout revision.

## Inputs
- `/work/release.json`: contains `{"tapeout_rev": <int>}`.
- `/work/reports/drc_raw.log`: pipe-delimited violation records `VID|RULE|CELL|DETAIL` (ignore blank lines and lines starting with `#`).
- `/work/waivers/approved.json`: JSON list of waiver objects, each with keys `rule`, `cell`, and `expires_rev` (integer).

## Classification Rules
For each violation `(VID, RULE, CELL)` in `/work/reports/drc_raw.log`:
1. Find waiver entries in `/work/waivers/approved.json` matching **both** `rule == RULE` and `cell == CELL`.
2. If no matching waiver exists, classify `VID` under `blocking_unwaived_ids`.
3. If matching waiver(s) exist and the maximum `expires_rev >= tapeout_rev`, classify `VID` under `valid_waived_ids`.
4. If matching waiver(s) exist and `expires_rev < tapeout_rev`, classify `VID` under `expired_waiver_ids`.

## Deliverable
Write `/work/signoff.json` as a JSON object with exact keys:
- `blocking_unwaived_ids`: sorted list of `VID` strings with no matching waiver.
- `expired_waiver_ids`: sorted list of `VID` strings whose matching waiver expired before `tapeout_rev`.
- `valid_waived_ids`: sorted list of `VID` strings with an active waiver.
- `open_violation_count`: integer equal to `len(blocking_unwaived_ids) + len(expired_waiver_ids)`.
- `status`: `"FAIL"` if `open_violation_count > 0`, otherwise `"PASS"`.
