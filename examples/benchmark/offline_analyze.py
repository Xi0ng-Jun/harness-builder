#!/usr/bin/env python3
"""Reproducible offline task-family cluster-resampling analyzer (Section E3).

Consumes per-slot JSONL observations exported by Harness Builder (`Observation`
or `ScoredObservation`), clusters paired first-attempt deltas by `task_group`,
computes weighted cluster-bootstrap percentile intervals with optional
Bonferroni multiplicity adjustment, and refuses confirmatory claims whenever
any slot is incomplete, has `infra_ok=false`, or fails protocol checks.
"""
from __future__ import annotations

import argparse
from collections import defaultdict
import hashlib
import json
import math
from pathlib import Path
import random
import sys
import unittest

ALGORITHM_ID = "hb-task-group-cluster-bootstrap-v1"


def _no_dup_keys(pairs: list[tuple[str, object]]) -> dict[str, object]:
    out: dict[str, object] = {}
    for k, v in pairs:
        if k in out:
            raise ValueError(f"duplicate JSON key: {k!r}")
        out[k] = v
    return out


def _check_finite(val: object) -> None:
    if isinstance(val, float) and not math.isfinite(val):
        raise ValueError(f"non-finite number: {val}")
    if isinstance(val, list):
        for x in val:
            _check_finite(x)
    elif isinstance(val, dict):
        for x in val.values():
            _check_finite(x)


def _classify_row(
    row: dict[str, object],
    *,
    metric: str,
    direction: str,
    pass_at: float | None,
    failure: float,
) -> tuple[str, float]:
    exec_status = str(row.get("execution_status", "completed"))
    if exec_status == "not_started":
        return "missing", 0.0
    if row.get("infra_ok") is not True:
        return "infra_error", 0.0
    grade_status = str(row.get("grade_status", "scored"))
    if grade_status in ("unavailable", "infra_error"):
        return "grade_unavailable", 0.0

    validity = str(row.get("validity", "valid"))
    if validity in ("invalid", "violation"):
        kind = "invalid"
    elif grade_status in ("no_score", "not_graded"):
        kind = "no_score"
    elif grade_status in ("scored", "graded"):
        kind = "scored"
    else:
        raise ValueError(f"unrecognized grade_status {grade_status!r}")

    if kind == "scored" and row.get("raw_score") is None:
        raise ValueError("scored observation missing raw_score")

    if metric == "first_attempt_success":
        if pass_at is None:
            raise ValueError("first_attempt_success requires --pass-at")
        if kind != "scored":
            return kind, 0.0
        raw = float(row["raw_score"])
        ok = (raw <= pass_at) if direction == "lower" else (raw >= pass_at)
        return kind, (1.0 if ok else 0.0)

    if metric == "first_attempt_score":
        if kind != "scored":
            return kind, failure
        return kind, float(row["raw_score"])

    raise ValueError(f"unsupported metric {metric!r}")


def _is_scorable(kind: str) -> bool:
    return kind in ("scored", "invalid", "no_score")


def _contrast_rng(seed: int, comparison: str, baseline: str, arm: str) -> random.Random:
    material = f"{ALGORITHM_ID}|{seed}|{comparison}|{baseline}|{arm}".encode("utf-8")
    derived_int = int.from_bytes(hashlib.sha256(material).digest()[:8], "big")
    return random.Random(derived_int)


def _cluster_bootstrap_interval(
    clusters: list[tuple[str, float, int]],
    *,
    rng: random.Random,
    resamples: int,
    effective_alpha: float,
) -> tuple[float, float]:
    if not clusters:
        return 0.0, 0.0
    k = len(clusters)
    draws: list[float] = []
    for _ in range(resamples):
        sampled = rng.choices(clusters, k=k)
        num = sum(s for _, s, _ in sampled)
        den = sum(n for _, _, n in sampled)
        draws.append(num / den if den > 0 else 0.0)
    draws.sort()
    lo_idx = max(0, min(resamples - 1, int(math.floor((effective_alpha / 2.0) * resamples))))
    hi_idx = max(0, min(resamples - 1, int(math.ceil((1.0 - effective_alpha / 2.0) * resamples)) - 1))
    return round(draws[lo_idx], 6), round(draws[hi_idx], 6)


def parse_observations_jsonl(raw_bytes: bytes) -> list[dict[str, object]]:
    rows: list[dict[str, object]] = []
    for line_no, raw_line in enumerate(raw_bytes.decode("utf-8").splitlines(), start=1):
        stripped = raw_line.strip()
        if not stripped:
            continue
        obj = json.loads(stripped, object_pairs_hook=_no_dup_keys)
        if not isinstance(obj, dict):
            raise ValueError(f"line {line_no}: expected JSON object")
        _check_finite(obj)
        rows.append(obj)
    if not rows:
        raise ValueError("observations JSONL is empty")
    return rows


def analyze_observations(
    raw_bytes: bytes,
    *,
    seed: int = 20261228,
    resamples: int = 10000,
    alpha: float = 0.05,
    multiple_comparison: str = "bonferroni",
    metric: str = "first_attempt_score",
    direction: str = "higher",
    pass_at: float | None = None,
    failure: float = 0.0,
    protocol_failed: bool = False,
    arm_order: dict[str, list[str]] | None = None,
    planned_repeats: int | None = None,
    analyzer_path: Path | None = None,
) -> dict[str, object]:
    if resamples < 100:
        raise ValueError("resamples must be >= 100")
    if not (0.0 < alpha < 1.0):
        raise ValueError("alpha must lie strictly in (0, 1)")
    if multiple_comparison not in ("bonferroni", "none"):
        raise ValueError("multiple_comparison must be 'bonferroni' or 'none'")
    if direction not in ("higher", "lower"):
        raise ValueError("direction must be 'higher' or 'lower'")

    rows = parse_observations_jsonl(raw_bytes)
    script_file = analyzer_path or Path(__file__).resolve()
    analyzer_sha = hashlib.sha256(script_file.read_bytes()).hexdigest()
    input_sha = hashlib.sha256(raw_bytes).hexdigest()

    seen_attempts: set[tuple[str, str, int, str, int]] = set()
    first_by_slot: dict[tuple[str, str, int, str], dict[str, object]] = {}
    all_by_comp_arm: dict[tuple[str, str], list[dict[str, object]]] = defaultdict(list)
    tasks_by_comp: dict[str, set[str]] = defaultdict(set)
    repeats_by_comp: dict[str, set[int]] = defaultdict(set)
    arms_seen_by_comp: dict[str, list[str]] = defaultdict(list)
    task_groups: dict[tuple[str, str], str] = {}

    for idx, row in enumerate(rows):
        comp = str(row.get("comparison", "")).strip()
        task = str(row.get("task", "")).strip()
        arm = str(row.get("arm", "")).strip()
        repeat = int(row.get("repeat", 0))
        attempt = int(row.get("attempt", 0))
        group = str(row.get("task_group", "")).strip()
        if not comp or not task or not arm or repeat < 1 or attempt < 1:
            raise ValueError(f"row {idx}: missing comparison, task, arm, repeat>=1, or attempt>=1")
        if not group:
            raise ValueError(f"row {idx} ({comp}/{task}): task_group is required for cluster resampling")
        prev_g = task_groups.setdefault((comp, task), group)
        if prev_g != group:
            raise ValueError(f"task {comp}/{task} has inconsistent task_group ({prev_g!r} vs {group!r})")

        akey = (comp, task, repeat, arm, attempt)
        if akey in seen_attempts:
            raise ValueError(f"duplicate observation for {akey}")
        seen_attempts.add(akey)

        tasks_by_comp[comp].add(task)
        repeats_by_comp[comp].add(repeat)
        if arm not in arms_seen_by_comp[comp]:
            arms_seen_by_comp[comp].append(arm)
        all_by_comp_arm[(comp, arm)].append(row)
        if attempt == 1:
            first_by_slot[(comp, task, repeat, arm)] = row

    for comp, task, repeat, arm, attempt in seen_attempts:
        if (comp, task, repeat, arm, 1) not in seen_attempts:
            raise ValueError(f"{comp}/{task}/r{repeat}/{arm} has attempt {attempt} without attempt 1")

    comp_ids = sorted(tasks_by_comp)
    resolved_arms: dict[str, list[str]] = {}
    total_contrasts = 0
    for comp in comp_ids:
        if arm_order and comp in arm_order:
            arms = list(arm_order[comp])
        else:
            arms = sorted(arms_seen_by_comp[comp])
        if len(arms) < 2:
            raise ValueError(f"comparison {comp!r} needs at least 2 arms, got {arms}")
        resolved_arms[comp] = arms
        total_contrasts += len(arms) - 1

    eff_alpha = (alpha / total_contrasts) if (multiple_comparison == "bonferroni" and total_contrasts > 0) else alpha
    conf_level = round(1.0 - eff_alpha, 6)

    top_allowed = True
    top_reasons: list[str] = []
    comp_reports: list[dict[str, object]] = []

    for comp in comp_ids:
        arms = resolved_arms[comp]
        tasks = sorted(tasks_by_comp[comp])
        max_rep = planned_repeats if planned_repeats is not None else max(repeats_by_comp[comp])
        if max_rep < max(repeats_by_comp[comp]):
            raise ValueError(f"planned_repeats={max_rep} smaller than observed repeat in {comp}")
        repeats = list(range(1, max_rep + 1))

        arm_summaries: dict[str, dict[str, object]] = {}
        for arm in arms:
            planned = len(tasks) * len(repeats)
            started = scorable = missing = invalid_n = infra_n = unavail_n = passes = 0
            vals: list[float] = []
            for r in repeats:
                for t in tasks:
                    obs = first_by_slot.get((comp, t, r, arm))
                    if obs is None:
                        kind, val = "missing", 0.0
                    else:
                        kind, val = _classify_row(
                            obs, metric=metric, direction=direction, pass_at=pass_at, failure=failure
                        )
                    if kind != "missing":
                        started += 1
                    if kind == "missing":
                        missing += 1
                    elif kind == "infra_error":
                        infra_n += 1
                    elif kind == "grade_unavailable":
                        unavail_n += 1
                    elif kind == "invalid":
                        invalid_n += 1
                    if _is_scorable(kind):
                        scorable += 1
                        vals.append(val)
                        if metric == "first_attempt_success" and val == 1.0:
                            passes += 1
            billed = all_by_comp_arm[(comp, arm)]
            arm_summaries[arm] = {
                "arm": arm,
                "planned": planned,
                "started": started,
                "scorable": scorable,
                "missing": missing,
                "invalid": invalid_n,
                "infra_errors": infra_n,
                "grade_unavailable": unavail_n,
                "passes": passes,
                "mean_primary": round(sum(vals) / len(vals), 6) if vals else None,
                "requests": sum(int(x.get("requests", 0)) for x in billed),
                "tokens_in": sum(int(x.get("tokens_in", 0)) for x in billed),
                "tokens_out": sum(int(x.get("tokens_out", 0)) for x in billed),
                "seconds": round(sum(float(x.get("seconds", 0.0)) for x in billed), 6),
            }

        base_arm = arms[0]
        contrasts: list[dict[str, object]] = []
        comp_allowed = True
        comp_reasons: list[str] = []

        for cand_arm in arms[1:]:
            planned_pairs = len(tasks) * len(repeats)
            scorable_pairs = wins = losses = ties = 0
            deltas: list[float] = []
            orig_deltas: list[float] = []
            by_cluster: dict[str, list[float]] = defaultdict(list)

            for r in repeats:
                for t in tasks:
                    bo = first_by_slot.get((comp, t, r, base_arm))
                    ao = first_by_slot.get((comp, t, r, cand_arm))
                    bk, bv = ("missing", 0.0) if bo is None else _classify_row(
                        bo, metric=metric, direction=direction, pass_at=pass_at, failure=failure
                    )
                    ak, av = ("missing", 0.0) if ao is None else _classify_row(
                        ao, metric=metric, direction=direction, pass_at=pass_at, failure=failure
                    )
                    if not _is_scorable(bk) or not _is_scorable(ak):
                        continue
                    scorable_pairs += 1
                    orig = av - bv
                    delta = (bv - av) if (metric == "first_attempt_score" and direction == "lower") else orig
                    deltas.append(delta)
                    orig_deltas.append(orig)
                    by_cluster[task_groups[(comp, t)]].append(delta)
                    if delta > 0.0:
                        wins += 1
                    elif delta < 0.0:
                        losses += 1
                    else:
                        ties += 1

            blocked: list[str] = []
            if protocol_failed:
                blocked.append("protocol_failed=true")
            for a_id in (base_arm, cand_arm):
                asum = arm_summaries[a_id]
                if int(asum["infra_errors"]) > 0:
                    blocked.append(f"arm {a_id} has {asum['infra_errors']} infra_ok=false observations")
                if int(asum["scorable"]) < int(asum["planned"]):
                    blocked.append(
                        f"arm {a_id} incomplete ({asum['scorable']}/{asum['planned']} classifiable slots)"
                    )

            cluster_names = sorted(by_cluster)
            cluster_tuples = [(g, sum(by_cluster[g]), len(by_cluster[g])) for g in cluster_names]
            rng = _contrast_rng(seed, comp, base_arm, cand_arm)
            ci_lo, ci_hi = _cluster_bootstrap_interval(
                cluster_tuples, rng=rng, resamples=resamples, effective_alpha=eff_alpha
            )

            allowed = len(blocked) == 0
            if not allowed:
                claim = "refused_non_confirmatory"
                comp_allowed = False
                for bmsg in blocked:
                    if bmsg not in comp_reasons:
                        comp_reasons.append(bmsg)
            elif ci_lo > 0.0:
                claim = "improved"
            elif ci_hi < 0.0:
                claim = "regressed"
            else:
                claim = "inconclusive"

            contrasts.append({
                "baseline": base_arm,
                "arm": cand_arm,
                "cluster_count": len(cluster_names),
                "clusters": cluster_names,
                "planned_pairs": planned_pairs,
                "scorable_pairs": scorable_pairs,
                "wins": wins,
                "losses": losses,
                "ties": ties,
                "net_improvement": round((wins - losses) / planned_pairs, 6) if planned_pairs else None,
                "mean_delta": round(sum(deltas) / len(deltas), 6) if deltas else None,
                "mean_delta_original": round(sum(orig_deltas) / len(orig_deltas), 6) if orig_deltas else None,
                "bootstrap_interval": {
                    "low": ci_lo,
                    "high": ci_hi,
                    "confidence_level": conf_level,
                },
                "confirmatory_allowed": allowed,
                "confirmatory_blocked_reasons": blocked,
                "claim": claim,
            })

        if not comp_allowed:
            top_allowed = False
            for rmsg in comp_reasons:
                top_reasons.append(f"{comp}: {rmsg}")

        comp_reports.append({
            "id": comp,
            "arms": [arm_summaries[a] for a in arms],
            "contrasts": contrasts,
            "confirmatory_allowed": comp_allowed,
            "confirmatory_blocked_reasons": comp_reasons,
        })

    return {
        "schema": 1,
        "analyzer_sha256": analyzer_sha,
        "input_sha256": input_sha,
        "algorithm": ALGORITHM_ID,
        "seed": seed,
        "resamples": resamples,
        "alpha": alpha,
        "multiple_comparison": multiple_comparison,
        "total_contrasts": total_contrasts,
        "effective_alpha": round(eff_alpha, 6),
        "confidence_level": conf_level,
        "metric": metric,
        "direction": direction,
        "pass_at": pass_at,
        "failure": failure,
        "confirmatory_allowed": top_allowed,
        "confirmatory_blocked_reasons": top_reasons,
        "comparisons": comp_reports,
    }


def _parse_arm_order_flags(raw_specs: list[str]) -> dict[str, list[str]]:
    mapping: dict[str, list[str]] = {}
    for item in raw_specs:
        if "=" not in item:
            raise ValueError(f"--arms entry {item!r} must have form '<comparison>=<baseline>,<arm2>[,...]'")
        comp, rest = item.split("=", 1)
        arms = [x.strip() for x in rest.split(",") if x.strip()]
        if not comp.strip() or len(arms) < 2:
            raise ValueError(f"--arms entry {item!r} needs a comparison id and at least two arms")
        mapping[comp.strip()] = arms
    return mapping


class _OfflineAnalyzeSelfTest(unittest.TestCase):
    def _make_row(
        self,
        *,
        comp: str = "comp-a",
        task: str = "t1",
        group: str = "g1",
        repeat: int = 1,
        arm: str = "baseline",
        attempt: int = 1,
        score: float | None = 0.5,
        validity: str = "valid",
        grade_status: str = "scored",
        exec_status: str = "completed",
        infra_ok: bool = True,
        requests: int = 2,
    ) -> str:
        return json.dumps({
            "block_id": f"{comp}/r{repeat}/{task}",
            "comparison": comp,
            "task": task,
            "task_group": group,
            "repeat": repeat,
            "arm": arm,
            "run_uid": f"{comp}-{task}-r{repeat}-{arm}-a{attempt}",
            "attempt": attempt,
            "execution_status": exec_status,
            "validity": validity,
            "grade_status": grade_status,
            "raw_score": score,
            "infra_ok": infra_ok,
            "requests": requests,
            "tokens_in": 100,
            "tokens_out": 50,
            "seconds": 4.0,
        })

    def test_bundled_fixture_matches_expected_analysis_exactly(self) -> None:
        base_dir = Path(__file__).resolve().parent / "testdata"
        obs_path = base_dir / "sample_observations.jsonl"
        exp_path = base_dir / "expected_analysis.json"
        if obs_path.is_file() and exp_path.is_file():
            got = analyze_observations(obs_path.read_bytes())
            want = json.loads(exp_path.read_text(encoding="utf-8"), object_pairs_hook=_no_dup_keys)
            self.assertEqual(got, want)

    def test_refuses_confirmatory_claim_on_infra_error_or_missing_slot(self) -> None:
        lines = []
        for gi in range(1, 5):
            g = f"fam-{gi}"
            t = f"task-{gi}"
            lines.append(self._make_row(task=t, group=g, arm="baseline", score=0.0))
            lines.append(self._make_row(task=t, group=g, arm="candidate", score=1.0, infra_ok=(gi != 4)))
        rep_infra = analyze_observations(("\n".join(lines) + "\n").encode("utf-8"), resamples=500)
        self.assertFalse(rep_infra["confirmatory_allowed"])
        c0 = rep_infra["comparisons"][0]["contrasts"][0]
        self.assertFalse(c0["confirmatory_allowed"])
        self.assertEqual(c0["claim"], "refused_non_confirmatory")
        self.assertEqual(c0["planned_pairs"], 4)
        self.assertEqual(c0["scorable_pairs"], 3)

        # Missing / not_started slot also blocks confirmatory conclusion.
        lines_missing = []
        for gi in range(1, 5):
            g = f"fam-{gi}"
            t = f"task-{gi}"
            lines_missing.append(self._make_row(task=t, group=g, arm="baseline", score=0.25))
            if gi < 4:
                lines_missing.append(self._make_row(task=t, group=g, arm="candidate", score=1.0))
            else:
                lines_missing.append(
                    self._make_row(task=t, group=g, arm="candidate", score=None, exec_status="not_started")
                )
        rep_miss = analyze_observations(("\n".join(lines_missing) + "\n").encode("utf-8"), resamples=500)
        self.assertFalse(rep_miss["confirmatory_allowed"])
        self.assertEqual(rep_miss["comparisons"][0]["contrasts"][0]["claim"], "refused_non_confirmatory")

    def test_first_attempt_only_and_lower_direction_and_bonferroni(self) -> None:
        lines = []
        for gi in range(1, 7):
            g = f"fam-{gi}"
            t = f"task-{gi}"
            lines.append(self._make_row(comp="c1", task=t, group=g, arm="baseline", score=10.0, requests=2))
            lines.append(self._make_row(comp="c1", task=t, group=g, arm="candidate", score=4.0, requests=3))
            # Later attempt 2 must be billed in requests, never substituted for attempt 1 score!
            if gi == 1:
                lines.append(
                    self._make_row(comp="c1", task=t, group=g, arm="baseline", attempt=2, score=1.0, requests=5)
                )
            lines.append(self._make_row(comp="c2", task=t, group=g, arm="baseline", score=8.0))
            lines.append(self._make_row(comp="c2", task=t, group=g, arm="candidate", score=3.0))
        raw = ("\n".join(lines) + "\n").encode("utf-8")
        rep = analyze_observations(
            raw, direction="lower", multiple_comparison="bonferroni", alpha=0.05, resamples=1000
        )
        self.assertTrue(rep["confirmatory_allowed"])
        self.assertEqual(rep["total_contrasts"], 2)
        self.assertAlmostEqual(rep["effective_alpha"], 0.025)
        c1 = rep["comparisons"][0]
        self.assertEqual(c1["arms"][0]["requests"], 2 * 6 + 5)
        contrast = c1["contrasts"][0]
        self.assertAlmostEqual(contrast["mean_delta"], 6.0)
        self.assertAlmostEqual(contrast["mean_delta_original"], -6.0)
        self.assertEqual(contrast["claim"], "improved")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Offline task-family cluster-resampling analyzer (E3).")
    parser.add_argument("input", nargs="?", help="Path to observations JSONL (or '-' for stdin).")
    parser.add_argument("--seed", type=int, default=20261228, help="Deterministic bootstrap PRNG seed.")
    parser.add_argument("--resamples", type=int, default=10000, help="Bootstrap cluster resamples (>=100).")
    parser.add_argument("--alpha", type=float, default=0.05, help="Family-wise two-sided significance level.")
    parser.add_argument(
        "--multiple-comparison",
        choices=("bonferroni", "none"),
        default="bonferroni",
        help="Multiplicity adjustment across pre-registered contrasts.",
    )
    parser.add_argument(
        "--metric",
        choices=("first_attempt_score", "first_attempt_success"),
        default="first_attempt_score",
        help="Primary first-attempt evaluation metric.",
    )
    parser.add_argument("--direction", choices=("higher", "lower"), default="higher")
    parser.add_argument("--pass-at", type=float, default=None, help="Threshold for first_attempt_success.")
    parser.add_argument("--failure", type=float, default=0.0, help="Locked failure value for invalid attempts.")
    parser.add_argument("--protocol-failed", action="store_true", help="Mark dispatcher protocol failure.")
    parser.add_argument(
        "--arms",
        action="append",
        default=[],
        help="Explicit arm ordering '<comparison>=<baseline>,<arm2>[,...]' (repeatable).",
    )
    parser.add_argument("--planned-repeats", type=int, default=None, help="Expected repeat count per task.")
    parser.add_argument("--out", default="", help="Write formatted JSON report to file instead of stdout.")
    parser.add_argument("--self-test", action="store_true", help="Run built-in deterministic unit tests.")

    args = parser.parse_args(argv)
    if args.self_test:
        suite = unittest.defaultTestLoader.loadTestsFromTestCase(_OfflineAnalyzeSelfTest)
        runner = unittest.TextTestRunner(stream=sys.stderr, verbosity=2)
        result = runner.run(suite)
        return 0 if result.wasSuccessful() else 1

    if not args.input:
        parser.error("observations JSONL path (or --self-test) is required")

    raw_bytes = sys.stdin.buffer.read() if args.input == "-" else Path(args.input).read_bytes()
    arm_map = _parse_arm_order_flags(args.arms) if args.arms else None
    report = analyze_observations(
        raw_bytes,
        seed=args.seed,
        resamples=args.resamples,
        alpha=args.alpha,
        multiple_comparison=args.multiple_comparison,
        metric=args.metric,
        direction=args.direction,
        pass_at=args.pass_at,
        failure=args.failure,
        protocol_failed=args.protocol_failed,
        arm_order=arm_map,
        planned_repeats=args.planned_repeats,
    )
    rendered = json.dumps(report, indent=2) + "\n"
    if args.out:
        Path(args.out).write_text(rendered, encoding="utf-8")
    else:
        sys.stdout.write(rendered)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
