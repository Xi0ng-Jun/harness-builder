"""Baseline: before development, the initial harness (v0) is run on practice tasks.

The runs are made by the same runner as the developer agent's own runs and are kept in
the same place (``dev/runs/``), so the agent finds them among its run records in exactly
the form of a run it asked for: the whole output, the official score output as published,
logs, usage. What official scoring keeps private stays private as for any run.

A baseline can only be made before the first development session, like the materials:
after that nothing new is given to the developer agent. Model use goes to a pool of its
own and does not count against the development budget. Nothing here reads a score.

A run that meets the invalid-run condition is done again, at most ``exam.invalid_reruns``
times. A task that already has a valid run for a repeat is not run again, so the same
command continues an interrupted baseline.
"""
from __future__ import annotations

import threading
from concurrent.futures import ThreadPoolExecutor

from .runs import Runner
from .state import State, exclusive

AREA = "dev"       # the developer agent's records folder
POOL = "baseline"
VERSION = "v0"


class BaselineRefused(Exception):
    pass


def attempts_by_slot(ledger) -> dict[tuple[str, int], list[dict]]:
    """The ``baseline_run`` records, grouped by (task, repeat)."""
    out: dict[tuple[str, int], list[dict]] = {}
    for e in ledger.entries("baseline_run"):
        out.setdefault((e["data"]["task"], e["data"]["repeat"]), []).append(e["data"])
    return out


def run(state: State, gateway, *, tasks: list[str] | None = None, repeats: int = 1) -> dict:
    """Make (or continue) the baseline; return its runs and the places left without a valid one."""
    with exclusive(state.root, "baseline"):
        if state.revalidate:
            state.revalidate()
        scenario, ledger = state.scenario, state.ledger
        if ledger.last("dev_session_started") is not None:
            raise BaselineRefused("development has started; a baseline is made before it")
        tasks = list(scenario.practice) if not tasks else list(tasks)
        other = [t for t in tasks if t not in scenario.practice]
        if other or len(set(tasks)) != len(tasks):
            raise BaselineRefused(f"tasks must be practice tasks, each once; got {tasks}")
        if isinstance(repeats, bool) or not isinstance(repeats, int) or repeats < 1:
            raise BaselineRefused("repeats must be a positive whole number")
        reruns = scenario.exam_settings["invalid_reruns"]
        runner = Runner(state, AREA, scenario.practice, gateway=gateway, pool=POOL)
        done = attempts_by_slot(ledger)
        slots = [(task, repeat) for repeat in range(1, repeats + 1) for task in tasks]
        halt = threading.Event()  # set on an error or an interrupt: no further run starts

        def one(slot) -> None:
            task, repeat = slot
            attempts = done.setdefault(slot, [])

            def completed(record):
                row = dict(task=task, repeat=repeat, attempt=len(attempts) + 1,
                           area=runner.area, run=record['run'], version=VERSION,
                           invalid=record['invalid']['verdict'])
                attempts.append(row)
                return 'baseline_run', row

            try:
                while not halt.is_set() and (not attempts or (
                        attempts[-1]["invalid"] == "invalid" and len(attempts) <= reruns)):
                    runner.run(task, VERSION, completion=completed)
            except BaseException:
                halt.set()
                raise

        pool = ThreadPoolExecutor(max_workers=scenario.limits["parallel_runs"])
        try:
            for future in [pool.submit(one, slot) for slot in slots]:
                future.result()
        finally:  # runs under way end and are recorded; the baseline can be continued later
            halt.set()
            pool.shutdown(wait=True, cancel_futures=True)
        return {"runs": [a for slot in slots for a in done[slot]],
                "without_valid_run": [{"task": t, "repeat": r} for t, r in slots
                                      if done[(t, r)][-1]["invalid"] == "invalid"]}
