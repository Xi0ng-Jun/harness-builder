"""Live dashboard and publication-ready booktabs metrics report for Go hb-host CVDP runs."""
from __future__ import annotations

from collections import Counter
import json
import math
from pathlib import Path
import re
import statistics

from . import EXPERIMENTS
from .builder import load_cvdp_split

_VER_RE = re.compile(r"^(v[0-9]+)(?:\.json)?$")


def _read_json(path: Path) -> dict | None:
    try:
        if path.is_file():
            return json.loads(path.read_text("utf-8"))
    except (OSError, ValueError):
        pass
    return None


def _collect_versions(dev_state: Path) -> tuple[list[str], str | None]:
    vset: set[str] = set()
    vdir = dev_state / "harness/versions"
    if vdir.is_dir():
        for p in vdir.iterdir():
            m = _VER_RE.match(p.name)
            if m:
                vset.add(m.group(1))
    delivered = None
    ledger_p = dev_state / "ledger/ledger.jsonl"
    if ledger_p.is_file():
        for line in ledger_p.read_text("utf-8", errors="replace").splitlines():
            if not line.strip():
                continue
            try:
                ev = json.loads(line)
            except ValueError:
                continue
            d = ev.get("data") or {}
            v = d.get("version")
            if isinstance(v, str) and _VER_RE.match(v):
                vset.add(v)
            if ev.get("kind") in ("delivered", "delivery_selected", "delivery_completed", "nomination_delivered"):
                if isinstance(v, str):
                    delivered = v
            if ev.get("kind") == "delivery" and isinstance(d.get("version"), str):
                delivered = d["version"]
    ordered = sorted(vset, key=lambda s: (len(s), s))
    return ordered, delivered


def _eval_baseline_state(state_dir: Path, task_ids: list[str], repeats: int) -> dict:
    if not state_dir.is_dir():
        return {"exists": False}
    runs_dir = state_dir / "dev/runs"
    records: dict[str, dict] = {}
    invalid_reasons: Counter[str] = Counter()
    if runs_dir.is_dir():
        for rec_p in sorted(runs_dir.glob("r*/record.json")):
            rec = _read_json(rec_p)
            if isinstance(rec, dict):
                rid = rec.get("run") or rec_p.parent.name
                records[rid] = rec
                inv = rec.get("invalid") or {}
                if inv.get("verdict") == "invalid":
                    invalid_reasons[str(inv.get("reason") or "unknown").strip()] += 1

    # Map (task, repeat) -> latest valid score if available
    slot_valid_score: dict[tuple[str, int], float] = {}
    ledger_p = state_dir / "ledger/ledger.jsonl"
    if ledger_p.is_file():
        for line in ledger_p.read_text("utf-8", errors="replace").splitlines():
            if not line.strip():
                continue
            try:
                ev = json.loads(line)
            except ValueError:
                continue
            if ev.get("kind") != "baseline_run":
                continue
            d = ev.get("data") or {}
            t = d.get("task")
            rep = int(d.get("repeat") or 1)
            rid = d.get("run")
            if d.get("invalid") == "valid" and rid in records:
                sc = records[rid].get("score")
                if isinstance(sc, (int, float)) and math.isfinite(sc):
                    slot_valid_score[(t, rep)] = float(sc)

    valid_recs = [
        r for r in records.values()
        if (r.get("invalid") or {}).get("verdict") == "valid" and isinstance(r.get("score"), (int, float))
    ]
    total_slots = len(task_ids) * repeats
    valid_slots = len(slot_valid_score) if slot_valid_score else len(valid_recs)

    rep_strict_pcts: list[float] = []
    rep_valid_pcts: list[float] = []
    for rep in range(1, repeats + 1):
        vals = [slot_valid_score.get((t, rep), 0.0) for t in task_ids]
        rep_strict_pcts.append(100.0 * sum(vals) / len(task_ids))
        v_only = [slot_valid_score[(t, rep)] for t in task_ids if (t, rep) in slot_valid_score]
        if v_only:
            rep_valid_pcts.append(100.0 * sum(v_only) / len(v_only))

    pass_any = sum(
        1 for t in task_ids
        if any(slot_valid_score.get((t, rep), 0.0) >= 0.999 for rep in range(1, repeats + 1))
    )
    strict_mean = statistics.mean(rep_strict_pcts) if rep_strict_pcts else 0.0
    strict_std = statistics.stdev(rep_strict_pcts) if len(rep_strict_pcts) > 1 else 0.0
    valid_mean = (
        100.0 * sum(slot_valid_score.values()) / len(slot_valid_score)
        if slot_valid_score
        else (100.0 * sum(r["score"] for r in valid_recs) / len(valid_recs) if valid_recs else 0.0)
    )
    valid_std = statistics.stdev(rep_valid_pcts) if len(rep_valid_pcts) > 1 else 0.0

    return {
        "exists": True,
        "total_runs": len(records),
        "valid_runs": len(valid_recs),
        "valid_slots": valid_slots,
        "total_slots": total_slots,
        "strict_mean": strict_mean,
        "strict_std": strict_std,
        "valid_mean": valid_mean,
        "valid_std": valid_std,
        "pass_at_k": 100.0 * pass_any / len(task_ids) if task_ids else 0.0,
        "invalid_reasons": dict(invalid_reasons),
    }


def print_cvdp_report(repo_root: Path, exp_root: Path, hb_status_fn) -> None:
    pf = exp_root / "PREFLIGHT.json"
    if not pf.is_file():
        raise RuntimeError(f"Missing {pf}; run `prepare` first.")
    manifest = json.loads(pf.read_text("utf-8"))
    taskset_name = manifest["taskset"]
    repeats = int(manifest.get("exam_repeats", 3))
    practice_ids, exam_ids, _ = load_cvdp_split(repo_root, taskset_name)

    rows_out = {}
    print(f"=== CVDP Stage 1 Metrics Report ({taskset_name}: {len(practice_ids)} Practice / {len(exam_ids)} Unseen Exam x {repeats}) ===")
    for key in ("1a", "1c", "2a", "2b", "3a", "3b"):
        if key not in manifest.get("experiments", {}):
            continue
        e = manifest["experiments"][key]
        spec = EXPERIMENTS[key]
        if e["kind"] == "baseline":
            p_res = _eval_baseline_state(Path(e["practice"]["state"]), practice_ids, 1)
            x_res = _eval_baseline_state(Path(e["exam"]["state"]), exam_ids, int(e["exam"].get("repeats", repeats)))
            rows_out[key] = {"dev": "— (Stock v0)", "solver": f"{spec['solver']} (v0)", "vers": "v0", "p": p_res, "x": x_res}
        else:
            ds = Path(e["dev"]["state"])
            vers, deliv = _collect_versions(ds)
            if not deliv and ds.is_dir():
                try:
                    st = hb_status_fn(ds)
                    deliv = (st.get("delivery") or {}).get("version") or ("delivered" if (st.get("delivery") or {}).get("delivered") else None)
                except Exception:
                    pass
            dev_trials = _eval_baseline_state(ds, practice_ids, 1)
            p_res = _eval_baseline_state(Path(e["practice_eval_state"]), practice_ids, 1)
            x_res = _eval_baseline_state(Path(e["exam_state"]), exam_ids, int(e.get("exam_repeats", repeats)))
            v_desc = f"{deliv or (vers[-1] if vers else 'v0')} ({len(vers)} vers)"
            rows_out[key] = {
                "dev": spec["developer"], "solver": f"{spec['solver']} (Delivered)",
                "vers": v_desc, "dev_trials": dev_trials, "p": p_res, "x": x_res,
            }

    total_exam_slots = len(exam_ids) * repeats
    p_col = f"Practice({len(practice_ids)})"
    x_all_col = f"Exam All{total_exam_slots} Mean±Std"
    header = (
        f"{'Exp':<4} | {'Developer':<12} | {'Solver':<22} | {'Versions':<16} | "
        f"{p_col:<14} | {'Exam Valid Mean±Std':<21} | {x_all_col:<21} | {'Exam Pass@3':<11} | {'ValidSlots':<10}"
    )
    print("-" * len(header))
    print(header)
    print("-" * len(header))
    for key, r in rows_out.items():
        p, x = r["p"], r["x"]
        if p.get("exists") and p["valid_runs"] > 0:
            p_str = f"{p['valid_mean']:5.1f}% ({p['valid_slots']}/{p['total_slots']})"
        elif "dev_trials" in r and r["dev_trials"].get("exists") and r["dev_trials"]["valid_runs"] > 0:
            dt = r["dev_trials"]
            p_str = f"dev:{dt['valid_runs']}/{dt['total_runs']} runs"
        else:
            p_str = "pending"

        if x.get("exists") and x["valid_runs"] > 0:
            xv_str = f"{x['valid_mean']:5.1f}% ± {x['valid_std']:4.1f}%"
            xs_str = f"{x['strict_mean']:5.1f}% ± {x['strict_std']:4.1f}%"
            p3_str = f"{x['pass_at_k']:5.1f}%"
            sl_str = f"{x['valid_slots']}/{x['total_slots']}"
        else:
            xv_str = xs_str = p3_str = sl_str = "pending"
        print(
            f"{key.upper():<4} | {r['dev']:<12} | {r['solver']:<22} | {r['vers']:<16} | "
            f"{p_str:<14} | {xv_str:<21} | {xs_str:<21} | {p3_str:<11} | {sl_str:<10}"
        )
    print("-" * len(header))

    # Print invalid-run reason breakdown if any occurred
    any_inv = False
    for key, r in rows_out.items():
        for label, d in (("practice", r["p"]), ("exam", r["x"])):
            reasons = d.get("invalid_reasons") or {}
            if reasons:
                if not any_inv:
                    print("\n=== Invalid Run Reason Breakdown (Excluded / Retried by invalid.py) ===")
                    any_inv = True
                print(f"  [{key.upper()} {label}] {dict(reasons)}")


def print_transfer_report(repo_root: Path, exp_root: Path, hb_status_fn) -> None:
    tf = exp_root / "TRANSFER_PREFLIGHT.json"
    if not tf.is_file():
        return
    tm = json.loads(tf.read_text("utf-8"))
    taskset_name = tm["taskset"]
    repeats = int(tm.get("exam_repeats", 3))
    practice_ids, exam_ids, _ = load_cvdp_split(repo_root, taskset_name)

    print(
        f"\n=== CVDP Stage 2 Paired Transfer Report ({taskset_name}: {len(practice_ids)} Practice / "
        f"{len(exam_ids)} Unseen Exam x {repeats} | Dev={tm['developer']} -> Solver={tm['solver']}) ==="
    )
    hdr = (
        f"{'Pair/Arm':<18} | {'Versions':<18} | {'Practice(' + str(len(practice_ids)) + ')':<14} | "
        f"{'Exam Valid Mean±Std':<21} | {'Exam All Mean±Std':<21} | {'Exam Pass@3':<11} | {'ValidSlots':<10}"
    )
    print("-" * len(hdr))
    print(hdr)
    print("-" * len(hdr))
    agg_valid: dict[str, list[float]] = {"control": [], "treatment": []}
    agg_pass3: dict[str, list[float]] = {"control": [], "treatment": []}
    pair_diffs: list[float] = []
    for pkey in sorted((tm.get("pairs") or {}).keys()):
        pair_means: dict[str, float] = {}
        for arm in ("control", "treatment"):
            cell = tm["pairs"][pkey][arm]
            ds = Path(cell["state"])
            vers, deliv = _collect_versions(ds)
            if not deliv and ds.is_dir():
                try:
                    st = hb_status_fn(ds)
                    deliv = (st.get("delivery") or {}).get("version") or (
                        "delivered" if (st.get("delivery") or {}).get("delivered") else None
                    )
                except Exception:
                    pass
            v_desc = f"{deliv or (vers[-1] if vers else 'v0')} ({len(vers)} vers)"
            p_eval_path = cell.get("practice_eval_state")
            p_res = _eval_baseline_state(Path(p_eval_path), practice_ids, 1) if p_eval_path else {"exists": False}
            dt = _eval_baseline_state(ds, practice_ids, 1)
            if p_res.get("exists") and p_res["valid_runs"] > 0:
                dt_str = f"{p_res['valid_mean']:5.1f}% ({p_res['valid_slots']}/{p_res['total_slots']})"
            elif dt.get("exists") and dt["valid_runs"] > 0:
                dt_str = f"dev:{dt['valid_runs']}/{dt['total_runs']} runs"
            else:
                dt_str = "pending"
            x = _eval_baseline_state(Path(cell["exam_state"]), exam_ids, repeats)
            if x.get("exists") and x["valid_runs"] > 0:
                xv_str = f"{x['valid_mean']:5.1f}% ± {x['valid_std']:4.1f}%"
                xs_str = f"{x['strict_mean']:5.1f}% ± {x['strict_std']:4.1f}%"
                p3_str = f"{x['pass_at_k']:5.1f}%"
                sl_str = f"{x['valid_slots']}/{x['total_slots']}"
                pair_means[arm] = x["valid_mean"]
                if x["valid_slots"] >= max(1, x["total_slots"] // 2):
                    agg_valid[arm].append(x["valid_mean"])
                    agg_pass3[arm].append(x["pass_at_k"])
            else:
                xv_str = xs_str = p3_str = sl_str = "pending"
            print(
                f"{f'{pkey}/{arm}':<18} | {v_desc:<18} | {dt_str:<14} | "
                f"{xv_str:<21} | {xs_str:<21} | {p3_str:<11} | {sl_str:<10}"
            )
        if "control" in pair_means and "treatment" in pair_means:
            diff = pair_means["treatment"] - pair_means["control"]
            pair_diffs.append(diff)
            print(f"  -> {pkey} Δ (Treatment - Control) = {diff:+.2f} pp")
    print("-" * len(hdr))
    if agg_valid["control"] and agg_valid["treatment"]:
        cm = statistics.mean(agg_valid["control"])
        cs = statistics.stdev(agg_valid["control"]) if len(agg_valid["control"]) > 1 else 0.0
        tm_m = statistics.mean(agg_valid["treatment"])
        tm_s = statistics.stdev(agg_valid["treatment"]) if len(agg_valid["treatment"]) > 1 else 0.0
        dm = statistics.mean(pair_diffs) if pair_diffs else (tm_m - cm)
        ds_std = statistics.stdev(pair_diffs) if len(pair_diffs) > 1 else 0.0
        cp3 = statistics.mean(agg_pass3["control"])
        tp3 = statistics.mean(agg_pass3["treatment"])
        print(
            f"  [Aggregate ({len(pair_diffs)} completed pair(s))] "
            f"Control={cm:.1f}%±{cs:.1f}% (Pass@3={cp3:.1f}%)  ->  "
            f"Treatment={tm_m:.1f}%±{tm_s:.1f}% (Pass@3={tp3:.1f}%)  |  "
            f"Paired Δ = {dm:+.2f} ± {ds_std:.2f} pp"
        )

