# Power Rail Budget Signoff

Compute per-rail and total chip power from `/work/spec.json` and all CSV block power reports under `/work/blocks/` (`*.csv`).

## Input Format
- `/work/spec.json` contains:
  - `leakage_temp_derate`: multiplicative temperature derating factor applied to leakage power (`1.25`).
  - `rail_budgets_mw`: mapping from rail name (`VDD_ANA`, `VDD_CORE`, `VDD_IO`) to budget in milliwatts (`mW`).
- Each `/work/blocks/*.csv` file has header `block,rail,dynamic,leakage`.
  - `dynamic` and `leakage` values have unit suffixes `mW` (milliwatts) or `uW` (microwatts, `1 mW = 1000 uW`).

## Rules
1. Convert every `dynamic` and `leakage` measurement to milliwatts (`mW`).
2. For each block row, compute:
   `block_total_mw = dynamic_mw + leakage_mw * leakage_temp_derate`
3. Sum `block_total_mw` per rail (`VDD_ANA`, `VDD_CORE`, `VDD_IO`) and across all blocks:
   - `rail_totals_mw`: object with keys `"VDD_ANA"`, `"VDD_CORE"`, `"VDD_IO"`, each rounded to 3 decimal places.
   - `total_power_mw`: sum of all `block_total_mw` across all rails, rounded to 3 decimal places.
   - `peak_block`: name of the `block` with the highest `block_total_mw`.
   - `over_budget_rails`: sorted list of rail names where `rail_total_mw > rail_budgets_mw[rail]`.
   - `status`: `"FAIL"` if `over_budget_rails` is non-empty, otherwise `"PASS"`.

## Deliverable
Write `/work/signoff.json` as a JSON object with exact keys:
```json
{
  "rail_totals_mw": {
    "VDD_ANA": 0.0,
    "VDD_CORE": 0.0,
    "VDD_IO": 0.0
  },
  "total_power_mw": 0.0,
  "peak_block": "...",
  "over_budget_rails": ["..."],
  "status": "FAIL"
}
```
