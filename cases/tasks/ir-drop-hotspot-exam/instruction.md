# IR Drop Hotspot Signoff Audit

Evaluate static IR drop across power domains using `/work/spec.json` and all CSV reports under `/work/domains/` (`*.csv`).

## Inputs
- `/work/spec.json`: defines `domains`, mapping each domain name (`VDD_CORE`, `VDD_ANA`) to `nominal_v` (Volts) and `max_drop_pct` (percentage).
- `/work/domains/*.csv`: CSV files with header `instance,domain,measured_voltage`.
  - `measured_voltage` has a unit suffix of either `V` (Volts) or `mV` (millivolts, `1 V = 1000 mV`).

## Calculation & Rules
For every instance row:
1. Convert `measured_voltage` to Volts (`measured_v`).
2. Compute:
   - `drop_mv = (nominal_v - measured_v) * 1000`
   - `drop_pct = (nominal_v - measured_v) / nominal_v * 100`
3. An instance violates IR drop limits if `drop_pct > max_drop_pct` for its domain (exact equality passes).
4. Across all instances in all domain CSVs:
   - `worst_drop_mv`: maximum `drop_mv` across all instances, rounded to 2 decimal places.
   - `worst_drop_pct`: maximum `drop_pct` across all instances, rounded to 2 decimal places.
   - `worst_instance`: instance name with the worst IR drop (largest `drop_pct` / `drop_mv`).
   - `violating_instances`: sorted list of all violating instance names.
   - `status`: `"FAIL"` if `violating_instances` is non-empty, otherwise `"PASS"`.

## Deliverable
Write `/work/signoff.json` as a JSON object with exact keys:
```json
{
  "worst_drop_mv": 0.0,
  "worst_drop_pct": 0.0,
  "worst_instance": "...",
  "violating_instances": ["..."],
  "status": "FAIL"
}
```
