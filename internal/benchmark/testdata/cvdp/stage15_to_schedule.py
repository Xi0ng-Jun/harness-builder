#!/usr/bin/env python3
"""Convert stage15-pairs.csv schedules into internal/exam.ImportSchedule JSON.

Accepts frozen paired CSV schedules with header:
  pair_id,round,pool,position,task,ip,first,second
and emits canonical []exam.Block JSON (plus optional exam.Spec JSON via --spec-out)
compatible with harness-builder/internal/exam.ImportSchedule.
"""
from __future__ import annotations

import argparse
from collections import defaultdict
import csv
import io
import json
from pathlib import Path
import sys
import unittest

EXPECTED_HEADER = ["pair_id", "round", "pool", "position", "task", "ip", "first", "second"]


def convert_stage15_csv(
    csv_text: str,
    *,
    evaluation_id: str = "stage15-paired-import",
    parallel_runs: int = 4,
    metric: str = "first_attempt_success",
    direction: str = "higher",
    pass_at: float = 1.0,
    failure: float = 0.0,
) -> tuple[dict[str, object], list[dict[str, object]]]:
    reader = csv.reader(io.StringIO(csv_text))
    records = [row for row in reader if any(cell.strip() for cell in row)]
    if not records or records[0] != EXPECTED_HEADER:
        raise ValueError(f"CSV header must be {EXPECTED_HEADER}, got {records[0] if records else None}")
    if len(records) < 2:
        raise ValueError("CSV contains no schedule rows")

    raw_rows: list[dict[str, object]] = []
    seen_pair_ids: set[str] = set()
    task_to_group: dict[str, str] = {}
    arms_by_pool: dict[str, set[str]] = defaultdict(set)
    rows_by_pool_round: dict[tuple[str, int], list[dict[str, object]]] = defaultdict(list)
    pools_seen: set[str] = set()
    rounds_seen: set[int] = set()

    for line_no, rec in enumerate(records[1:], start=2):
        if len(rec) != len(EXPECTED_HEADER):
            raise ValueError(f"line {line_no}: expected {len(EXPECTED_HEADER)} columns, got {len(rec)}")
        pair_id, rnd_s, pool, pos_s, task, ip, first, second = [c.strip() for c in rec]
        if not all([pair_id, rnd_s, pool, pos_s, task, ip, first, second]):
            raise ValueError(f"line {line_no}: empty field in row")
        if pair_id in seen_pair_ids:
            raise ValueError(f"line {line_no}: duplicate pair_id {pair_id!r}")
        seen_pair_ids.add(pair_id)
        if first == second:
            raise ValueError(f"line {line_no}: first and second arm are identical ({first!r})")
        rnd = int(rnd_s)
        pos = int(pos_s)
        if rnd < 1 or pos < 1:
            raise ValueError(f"line {line_no}: round and position must be >= 1")

        prev_ip = task_to_group.setdefault(task, ip)
        if prev_ip != ip:
            raise ValueError(f"line {line_no}: task {task!r} has conflicting ip groups ({prev_ip!r} vs {ip!r})")

        pools_seen.add(pool)
        rounds_seen.add(rnd)
        arms_by_pool[pool].update([first, second])
        entry = {
            "pair_id": pair_id,
            "round": rnd,
            "pool": pool,
            "within_round_pos": pos,
            "task": task,
            "ip": ip,
            "ordered_arms": [first, second],
        }
        raw_rows.append(entry)
        rows_by_pool_round[(pool, rnd)].append(entry)

    max_round = max(rounds_seen)
    expected_rounds = list(range(1, max_round + 1))
    if sorted(rounds_seen) != expected_rounds:
        raise ValueError(f"rounds must be contiguous 1..{max_round}, got {sorted(rounds_seen)}")

    all_tasks = sorted(task_to_group)
    n_tasks = len(all_tasks)
    sorted_pools = sorted(pools_seen)

    comparisons: list[dict[str, object]] = []
    blocks: list[dict[str, object]] = []

    for pool in sorted_pools:
        pool_arms = sorted(arms_by_pool[pool])
        if len(pool_arms) != 2:
            raise ValueError(f"pool {pool!r} must have exactly 2 arms, got {pool_arms}")
        comparisons.append({"id": pool, "pool": pool, "arms": pool_arms})

        pool_pos = 0
        for rnd in expected_rounds:
            sub = sorted(rows_by_pool_round[(pool, rnd)], key=lambda x: int(x["within_round_pos"]))
            if len(sub) != n_tasks:
                raise ValueError(f"pool {pool!r} round {rnd}: expected {n_tasks} rows, got {len(sub)}")
            want_positions = list(range(1, n_tasks + 1))
            got_positions = [int(x["within_round_pos"]) for x in sub]
            if got_positions != want_positions:
                raise ValueError(f"pool {pool!r} round {rnd}: within-round positions not contiguous 1..{n_tasks}")
            round_tasks = sorted(str(x["task"]) for x in sub)
            if round_tasks != all_tasks:
                raise ValueError(f"pool {pool!r} round {rnd}: task set does not match full task catalog")

            first_counts = {a: 0 for a in pool_arms}
            for item in sub:
                ordered = list(item["ordered_arms"])
                first_counts[ordered[0]] += 1
                tname = str(item["task"])
                blocks.append({
                    "id": f"{pool}/r{rnd}/{tname}",
                    "pool": pool,
                    "comparison": pool,
                    "task": tname,
                    "repeat": rnd,
                    "position": pool_pos,
                    "ordered_arms": ordered,
                })
                pool_pos += 1

            counts = list(first_counts.values())
            if max(counts) - min(counts) > 1:
                raise ValueError(f"pool {pool!r} round {rnd}: unbalanced first-launch counts {first_counts}")

    protocol: dict[str, object] = {
        "schedule": "paired",
        "seed": 20261228,
        "repeats": max_round,
        "parallel_runs": parallel_runs,
        "max_start_skew_ms": 5000,
        "stop_skew_ms": 30000,
        "max_skew_breaches_per_pool": 10,
        "round_barrier": True,
        "invalid_reruns": 0,
        "metric": metric,
        "direction": direction,
        "failure": failure,
    }
    if metric == "first_attempt_success":
        protocol["pass_at"] = pass_at

    spec: dict[str, object] = {
        "evaluation_id": evaluation_id,
        "protocol": protocol,
        "comparisons": comparisons,
        "tasks": all_tasks,
        "task_groups": dict(sorted(task_to_group.items())),
    }
    return spec, blocks


class _Stage15ConverterSelfTest(unittest.TestCase):
    def test_synthetic_68_task_fixture(self) -> None:
        csv_path = Path(__file__).resolve().parent / "synthetic_stage15_pairs.csv"
        if csv_path.is_file():
            spec, blocks = convert_stage15_csv(csv_path.read_text(encoding="utf-8"))
            self.assertEqual(len(spec["tasks"]), 68)
            self.assertEqual(len(set(spec["task_groups"].values())), 47)
            self.assertEqual(len(blocks), 408)
            total_slots = sum(len(b["ordered_arms"]) for b in blocks)
            self.assertEqual(total_slots, 816)

    def test_rejects_unbalanced_or_duplicate_rows(self) -> None:
        bad_unbalanced = "\n".join([
            "pair_id,round,pool,position,task,ip,first,second",
            "P1,1,PoolA,1,t1,g1,a,b",
            "P2,1,PoolA,2,t2,g2,a,b",
            "P3,1,PoolA,3,t3,g3,a,b",
        ])
        with self.assertRaises(ValueError):
            convert_stage15_csv(bad_unbalanced)


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description="Convert stage15-pairs.csv to internal/exam schedule JSON.")
    ap.add_argument("input", nargs="?", help="Path to stage15-pairs.csv (or '-' for stdin).")
    ap.add_argument("--out", default="", help="Output path for []exam.Block schedule JSON (default: stdout).")
    ap.add_argument("--spec-out", default="", help="Optional output path for matching exam.Spec JSON.")
    ap.add_argument("--evaluation-id", default="stage15-paired-import")
    ap.add_argument("--parallel-runs", type=int, default=4)
    ap.add_argument("--self-test", action="store_true", help="Run built-in unit tests.")
    args = ap.parse_args(argv)

    if args.self_test:
        suite = unittest.defaultTestLoader.loadTestsFromTestCase(_Stage15ConverterSelfTest)
        res = unittest.TextTestRunner(stream=sys.stderr, verbosity=2).run(suite)
        return 0 if res.wasSuccessful() else 1

    if not args.input:
        ap.error("CSV input path (or --self-test) is required")

    csv_text = sys.stdin.read() if args.input == "-" else Path(args.input).read_text(encoding="utf-8")
    spec, blocks = convert_stage15_csv(
        csv_text, evaluation_id=args.evaluation_id, parallel_runs=args.parallel_runs
    )
    blocks_json = json.dumps(blocks, indent=2) + "\n"
    if args.spec_out:
        Path(args.spec_out).write_text(json.dumps(spec, indent=2) + "\n", encoding="utf-8")
    if args.out:
        Path(args.out).write_text(blocks_json, encoding="utf-8")
    else:
        sys.stdout.write(blocks_json)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
