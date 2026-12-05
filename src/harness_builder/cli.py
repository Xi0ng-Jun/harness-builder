"""The researcher's command line for the outside program, on the host.

    python -m harness_builder --scenario DIR --state DIR COMMAND ...
    hb-host --scenario DIR --state DIR COMMAND ...      (when the package is installed)

The name ``hb`` is the developer agent's command inside the sandbox (client.py);
the host side is called ``hb-host`` so the two cannot be confused.

  new NAME [--example tiny]
                      create project.toml and site.toml, optionally with two tutorial tasks
  doctor              statically check a local site without starting services
  setup               assemble and validate the current project's scenario
  tasks check         validate offline by default; --dynamic runs private Harbor qualification
  product hash DIRECTORY
                      print the tree hash of a local runtime for site.toml
  product install NAME
                      verify and install a local product runtime
  check [--task TASK] [--seconds N] [--sandbox container|none] [--enter-command ARG...]
                      try the scenario's commands and the developer sandbox once and
                      say which steps went through
  add-material PATH [--note TEXT]
                      add a file or folder to the materials; only before the first
                      development session
  baseline [--task TASK]... [--repeats N]
                      run the initial harness on the practice tasks, into the records
                      the developer agent will see; only before the first development
                      session
  develop [--sandbox container|local] [--materials DIR]...
                      start a development session, or continue with another one
  limits [KEY=JSON]...
                      show the limits, or change them in scenario.json (recorded;
                      a running session keeps the limits it started with)
  stop                stop the running development session; runs under way finish first
  status              what is on record so far
  deliver [--task TASK]
                      freeze the delivered version and try it on one practice task
  exam [--close]      hold the final exam or continue an interrupted one;
                      --close ends an interrupted one as it stands
  view [--out FILE]   write a read-only HTML snapshot (only --state is needed)
  report              write and print the report
  verify              check the ledger, the materials and the harness versions

Exit status: 0 done, 1 refused or failed, 2 usage error. While a session runs,
``limits``, ``status`` and ``stop`` are used from another terminal. Materials are
given before development and must not come from anyone who has seen exam tasks,
their answers or exam results (rule 5); once the first development session has
started they are no longer accepted.
"""
from __future__ import annotations

import argparse
import json
import os
import signal
import sys
from pathlib import Path

from . import baseline, check, delivery, exam, project, report, setup
from . import scenario as sc
from .develop import DevSession, SessionRefused, make_sandbox
from .gateway import Gateway, GatewayError
from .harness_repo import HarnessError, tree_hash
from .ledger import LedgerError
from .materials import Materials, MaterialsError
from .runs import RunRefused
from .split_lock import SplitChanged
from .state import Busy, State, holder, open_state

PROG = "hb-host"
REQUEST_LOG = "model-requests.jsonl"  # the model exit's request log, in the state directory


class Refused(Exception):
    pass


ERRORS = (Refused, sc.ScenarioError, SplitChanged, LedgerError, GatewayError, SessionRefused,
          Busy, delivery.DeliveryError, exam.ExamRefused, MaterialsError, HarnessError,
          project.ConfigError,
          RunRefused, check.CheckRefused, baseline.BaselineRefused)


def _open(ns) -> State:
    scenario = sc.load(ns.scenario)
    try:
        return open_state(ns.state, scenario)
    except ValueError as e:
        raise Refused(str(e)) from None


def _gateway(state: State) -> Gateway:
    return Gateway.from_scenario(state.scenario, log_path=state.root / REQUEST_LOG)


def _materials(state: State) -> Materials:
    return Materials(state.root / "materials", state.ledger)


def _before_exam(state: State, what: str) -> None:
    if state.ledger.last("exam_started") is not None:
        raise Refused(f"an exam has been started in this state directory; {what}")


def _print(obj) -> None:
    print(json.dumps(obj, indent=1))


def _on_term(signum, frame):
    signal.signal(signal.SIGTERM, signal.SIG_IGN)  # one stop request is enough
    raise KeyboardInterrupt


def _develop(ns) -> int:
    if ns.project or setup.is_generated(ns.scenario):
        extras = tuple(Path(path) for path in ns.materials)
        materials = ns.project.materials if ns.project else ()
        ns.materials = setup.check_materials((*materials, *extras), ns.project, ns.scenario,
                                             ns.state, site_path=ns.site)
    state = _open(ns)
    _before_exam(state, "its development cannot continue")
    with _gateway(state) as gateway:
        session = DevSession(state, gateway, make_sandbox(state.scenario, ns.sandbox))
        known = {m["hash"] for m in session.materials.entries()}
        for folder in ns.materials:
            if not Path(folder).is_dir():
                raise Refused(f"{folder}: not a directory")
            if tree_hash(folder) not in known:  # the same folder given again adds nothing
                # refused (MaterialsError) once a session has started: nothing is run then
                known.add(session.materials.add(
                    folder, note="given when development was started")["hash"])
        try:
            previous = signal.signal(signal.SIGTERM, _on_term)
        except ValueError:  # not in the main thread
            previous = None
        try:
            record = session.run()
        except KeyboardInterrupt:
            print(f"{PROG}: the development session was stopped", file=sys.stderr)
            return 1
        finally:
            if previous is not None:
                signal.signal(signal.SIGTERM, previous)
    _print(record)
    return 0


def _check(ns) -> int:
    state = _open(ns)
    sandbox = None if ns.sandbox == "none" else make_sandbox(state.scenario, ns.sandbox)
    with _gateway(state) as gateway:
        result = check.run(state, gateway, task=ns.task, seconds=ns.seconds,
                           enter_command=ns.enter_command, sandbox=sandbox, fail_fast=ns.fail_fast)
    _print(result)
    return 0 if result["ok"] else 1


def _baseline(ns) -> int:
    state = _open(ns)
    with _gateway(state) as gateway:
        try:
            result = baseline.run(state, gateway, tasks=ns.task, repeats=ns.repeats)
        except KeyboardInterrupt:
            print(f"{PROG}: the baseline was interrupted; run 'baseline' again to continue it",
                  file=sys.stderr)
            return 1
    _print(result)
    return 1 if result["without_valid_run"] else 0


def _add_material(ns) -> int:
    if ns.project or setup.is_generated(ns.scenario):
        ns.path, = setup.check_materials((Path(ns.path),), ns.project, ns.scenario, ns.state,
                                         site_path=ns.site, allow_file=True)
    _print(_materials(_open(ns)).add(ns.path, note=ns.note))
    return 0


def _limits(ns) -> int:
    state = _open(ns)  # an edit made by hand before this is recorded here
    path = state.scenario.root / sc.CONFIG_NAME
    config = json.loads(path.read_text())
    before = config["limits"]
    if not ns.changes:
        _print(before)
        return 0
    after = dict(before)
    for item in ns.changes:
        key, eq, text = item.partition("=")
        if not eq or key not in sc.LIMIT_KEYS:
            raise Refused(f"{item!r}: write KEY=VALUE with KEY one of {list(sc.LIMIT_KEYS)}")
        try:
            after[key] = json.loads(text)
        except ValueError:
            raise Refused(f"{item!r}: the value must be JSON: a number, null, or an object "
                          "of caps") from None
    sc.check_limits(after)
    if after == before:
        _print({"changed": {}, "limits": before})
        return 0
    config["limits"] = after
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(json.dumps(config, indent=2) + "\n")
    os.replace(tmp, path)
    state = _open(ns)  # writes the changed configuration onto the ledger
    _print({"changed": {k: {"before": before[k], "after": after[k]} for k in after
                        if after[k] != before[k]},
            "limits": after, "record": state.ledger.last("scenario")["seq"]})
    return 0


def _stop(ns) -> int:
    state = _open(ns)
    held = holder(state.root)
    if not held or held.get("what") != "development session" or not held.get("pid"):
        raise Refused("no development session is running")
    state.ledger.append("stop_requested", pid=held["pid"])
    os.kill(held["pid"], signal.SIGTERM)
    print(f"asked the development session (process {held['pid']}) to stop; "
          "runs under way finish first")
    return 0


def _status(ns) -> int:
    state = _open(ns)
    r = report.build(state)
    delivered = r["delivery"]["delivered"]
    _print({"in_use": holder(state.root), "ledger": r["ledger"],
            "materials_problems": r["materials_problems"],
            "development": r["development"], "costs": r["costs"],
            "delivery": {**r["delivery"], "delivered": delivered and {
                k: v for k, v in delivered.items() if k != "manifest"}},
            "exams": [{k: x[k] for k in ("exam", "status", "objects", "results")}
                      for x in r["exams"]],
            "exams_refused": r["exams_refused"]})
    return 0


def _deliver(ns) -> int:
    state = _open(ns)
    with _gateway(state) as gateway:
        record = delivery.check(state, gateway, task=ns.task)
    _print(record)
    return 0 if record["outcome"] == "passed" else 1


def _exam(ns) -> int:
    state = _open(ns)
    if ns.close:
        _print(exam.close(state))
        return 0
    with _gateway(state) as gateway:
        try:
            record = exam.run(state, gateway)
        except KeyboardInterrupt:
            print(f"{PROG}: the exam was interrupted; run 'exam' again to continue it",
                  file=sys.stderr)
            return 1
    _print(record)
    return 0


def _view(ns) -> int:
    from . import view
    try:
        out = view.write(ns.state, ns.out)
    except (OSError, ValueError) as e:
        raise Refused(str(e)) from None
    print(out)
    return 0


def _report(ns) -> int:
    json_path, text_path = report.write(_open(ns))
    print(text_path.read_text())
    print(f"{PROG}: written to {text_path} and {json_path}", file=sys.stderr)
    return 0


def _verify(ns) -> int:
    state = _open(ns)  # a ledger that does not verify stops here
    problems = {"ledger": state.ledger.verify(),
                "materials": _materials(state).verify(),
                "harness_versions": [f"{v['version']}: does not match its recorded hash"
                                     for v in state.repo.versions()
                                     if not state.repo.verify(v["version"])]}
    _print(problems)
    return 1 if any(problems.values()) else 0


def _new(ns) -> int:
    print(project.new(ns.name, example=ns.example))
    return 0


def _doctor(ns) -> int:
    issues = project.doctor(project.load_site(ns.site or project.SITE_NAME))
    _print({"ok": not issues, "issues": issues, "scope": "static local checks"})
    return 1 if issues else 0


def _setup(ns) -> int:
    config = project.load_project(site_path=ns.site)
    site = project.load_site(ns.site or config.root / project.SITE_NAME)
    _print(setup.setup(config, site))
    return 0


def _tasks_check(ns) -> int:
    from . import tasks_check

    if ns.dynamic:
        from . import qualification
        result = qualification.run(ns)
        _print(result)
        return 0 if result['qualified'] else 1
    if any((ns.task, ns.audit, ns.include_exam, ns.all_selected, ns.all_practice,
            ns.reference_product, ns.expected_score is not None, ns.timeout is not None)):
        raise Refused('execution options require tasks check --dynamic')
    result = tasks_check.run(site_path=ns.site)
    _print(result)
    return 0 if result['static_ok'] else 1


def _tasks_list(ns) -> int:
    from . import bank
    _print(bank.list_groups(project.load_site(ns.site or project.SITE_NAME)))
    return 0


def _product_hash(ns) -> int:
    try:
        print(tree_hash(ns.directory))
    except OSError as e:
        raise Refused(f'cannot hash runtime directory: {e}') from None
    return 0


def _install(ns) -> int:
    print(project.install_product(project.load_site(ns.site or project.SITE_NAME), ns.name))
    return 0


def _parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(prog=PROG, description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--site", help="site.toml path for setup, doctor and product install")
    p.add_argument("--scenario", help="scenario directory (default in a project: ./scenario)")
    p.add_argument("--state", help="state directory (default in a project: project.toml state)")
    sub = p.add_subparsers(dest="cmd", required=True)

    def command(name, func, help):
        c = sub.add_parser(name, help=help)
        c.set_defaults(func=func)
        return c

    c = command("new", _new, "create a local project with example configuration")
    c.add_argument("name")
    c.add_argument("--example", choices=("tiny",), help="include two synthetic Harbor tutorial tasks")
    command("doctor", _doctor, "check local site configuration and dependencies")
    command("setup", _setup, "assemble the current project's scenario")
    c = sub.add_parser("tasks", help="inspect the current project's tasks")
    tasks_sub = c.add_subparsers(dest="tasks_cmd", required=True)
    tasks_sub.add_parser("list", help="list local bank groups and usage counts").set_defaults(func=_tasks_list)
    preflight = tasks_sub.add_parser("check", help="static preflight or explicit private Harbor qualification")
    mode = preflight.add_mutually_exclusive_group()
    mode.add_argument("--static", action="store_true", help="read-only offline preflight (default)")
    mode.add_argument("--dynamic", action="store_true", help="execute reference, nop, replay and version checks")
    select = preflight.add_mutually_exclusive_group()
    select.add_argument("--task", action="append", metavar="ID", help="task to qualify (repeatable)")
    select.add_argument("--all-practice", action="store_true")
    select.add_argument("--all-selected", action="store_true", help="explicitly include held-out tasks")
    preflight.add_argument("--include-exam", action="store_true", help="allow an explicitly named held-out task")
    preflight.add_argument("--timeout", type=float, help="total seconds allowed per task (all phases)")
    preflight.add_argument("--audit", help="fresh researcher-only directory outside project and inputs")
    preflight.add_argument("--reference-product", help="saved HB product root (one archive task only)")
    preflight.add_argument("--expected-score", help="known historical score for the saved product")
    preflight.set_defaults(func=_tasks_check)
    c = sub.add_parser("product", help="manage local product runtimes")
    product_sub = c.add_subparsers(dest="product_cmd", required=True)
    digest = product_sub.add_parser("hash", help="print the tree hash of a local runtime (no site required)")
    digest.add_argument("directory")
    digest.set_defaults(func=_product_hash)
    install = product_sub.add_parser("install", help="verify and install a local runtime")
    install.add_argument("name")
    install.set_defaults(func=_install)
    c = command("develop", _develop, "start or continue development")
    c.add_argument("--sandbox", choices=("container", "local"), default="container",
                   help="'local' gives no isolation and is for tests only")
    c.add_argument("--materials", action="append", default=[], metavar="DIR",
                   help="a folder to add to the materials first (skipped if already added; "
                        "refused once a session has been started)")
    c = command("check", _check, "try the scenario's commands and the sandbox once")
    c.add_argument("--task", help="the practice task to use (default: the first one)")
    c.add_argument("--seconds", type=float,
                   help="a shorter time limit for the run of the initial harness")
    c.add_argument("--sandbox", choices=("container", "none"), default="container",
                   help="'none' leaves out the probe of the developer sandbox")
    c.add_argument("--fail-fast", action="store_true", help="stop after the first failed step")
    c.add_argument("--enter-command", nargs="+", metavar="ARG",
                   help="the command for the environment step (default: true); give it last")
    c = command("baseline", _baseline, "run the initial harness on practice tasks first")
    c.add_argument("--task", action="append", metavar="TASK",
                   help="a practice task to run (repeatable; default: all of them)")
    c.add_argument("--repeats", type=int, default=1, help="runs per task (default 1)")
    c = command("add-material", _add_material,
                "add a file or folder to the materials (before development only)")
    c.add_argument("path")
    c.add_argument("--note", default="")
    c = command("limits", _limits, "show or change the limits")
    c.add_argument("changes", nargs="*", metavar="KEY=JSON")
    command("stop", _stop, "stop the running development session")
    command("status", _status, "what is on record so far")
    c = command("deliver", _deliver, "freeze the delivered version and try it once")
    c.add_argument("--task", help="the practice task of the trial (default: the first one)")
    c = command("exam", _exam, "hold the final exam")
    c.add_argument("--close", action="store_true",
                   help="end an interrupted exam as it stands instead of continuing it")
    c = command("view", _view, "write a read-only HTML snapshot")
    c.add_argument("--out", default="hb-view.html", metavar="FILE", help="output HTML file")
    command("report", _report, "write and print the report")
    command("verify", _verify, "check ledger, materials and harness versions")
    return p


def main(argv=None) -> int:
    parser = _parser()
    ns = parser.parse_args(argv)
    ns.project = None
    try:
        if ns.cmd not in ("new", "doctor", "setup", "product", "tasks"):
            need_scenario = ns.cmd != "view" and ns.scenario is None
            if need_scenario or ns.state is None:
                if not (Path(project.PROJECT_NAME).exists() or Path(project.PROJECT_NAME).is_symlink()):
                    missing = [opt for opt, needed in (("--scenario", need_scenario),
                                                        ("--state", ns.state is None)) if needed]
                    parser.error("the following arguments are required: " + ", ".join(missing))
                ns.project = project.load_project(site_path=ns.site)
                if ns.state is None:
                    ns.state = ns.project.state
                if need_scenario:
                    ns.scenario = ns.project.scenario
            if ns.cmd != "view" and (ns.project or setup.is_generated(ns.scenario)):
                setup.check_active_paths(ns.project, ns.scenario, ns.state)
        return ns.func(ns)
    except ERRORS + (OSError,) as e:
        print(f"{PROG}: {e}", file=sys.stderr)
        return 1
