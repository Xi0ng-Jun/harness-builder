"""The researcher's command line for the outside program, on the host.

    python -m harness_builder --scenario DIR --state DIR COMMAND ...
    hb-host --scenario DIR --state DIR COMMAND ...      (when the package is installed)

The name ``hb`` is the developer agent's command inside the sandbox (client.py);
the host side is called ``hb-host`` so the two cannot be confused.

  prepare [--local] [--apply | --install]
                      preview a site, register existing runtimes or explicitly install missing ones
  start               guided file-project setup (--json: read-only inventory; --interactive: host agent)
  optimize            validate and launch a separate experiment (--resume ID to continue)
  guide               show the host operator instructions
  connect [--agent PRODUCT] [--apply]    discover cases and a program or reuse an installed agent
                      --apply asks for decisions (JSON: draft on stdin); --handoff exports a restricted draft
  init [--example tiny --model NAME | --rule FILE | --agent PRODUCT --tasks DIR]
                      create a project draft without executing discovered files
  plan [--test | --test-one TASK] [--exam | --until STAGE]
                      preview effective inputs and budgets; --test also validates scoring
                      privately. Confirm the exact plan with --accept-plan ID on formal commands.
  new NAME [--example tiny|tickets]
                      create a project template, two tiny tasks, or raw ticket files for connect
  doctor [--model [NAME]]
                      check the site file and this machine; --model sends one tiny request
  setup               build (or rebuild) the current project's scenario directory
  product install NAME DEST
                      install a built-in product runtime folder (claude-code, dsh, or codex)
  tasks list          the shared exam groups of the site's task bank and how often each was used
  tasks new TASK_ID [--tasks DIR]
                      create a Harbor task skeleton under tasks/ (or DIR)
  tasks check [TASK]... [--run [--out DIR] [--reference DIR --score N] [--wrong DIR]]
                      read each task (default: all of both sides) and say whether it can
                      be used; --run also runs it in Harbor without a model: reference,
                      nop, the reference scored again, optionally a wrong-answer sample,
                      and the product started in the image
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
  stop                stop the running go or development session; runs under way finish first
  status              what is on record so far
  study status        read paired rounds and common exam progress (only --state is needed)
  deliver [--task TASK]
                      check the nominated version (static or one practice trial per scenario)
  exam [--close]      hold the final exam or continue an interrupted one;
                      --close ends an interrupted one as it stands
  go [--until STAGE | --exam] [--sandbox container|local] [--materials DIR]... [--detach]
                      run check, baseline, develop, deliver (and optionally exam) unattended
  view [--out FILE]   write a read-only HTML snapshot (only --state is needed)
  export DIR          export the delivery-accepted harness and README.md (only --state is needed)
  report              write and print the report
  verify              check the ledger, the materials and the harness versions

Exit status: 0 done, 1 refused or failed, 2 usage error. While a session runs,
``limits``, ``status`` and ``stop`` are used from another terminal. Materials are
given before development and must not come from anyone who has seen exam tasks,
their answers or exam results (rule 5); once the first development session has
started they are no longer accepted.

The site file (site.toml, one per machine) is found in this order: --site, the
environment variable HB_SITE, site.toml in the project folder,
~/.config/harness-builder/site.toml.
"""
from __future__ import annotations

import argparse
from contextlib import nullcontext, redirect_stderr
import io
import json
import os
import signal
import sys
from pathlib import Path

from . import baseline, check, delivery, display, exam, go, product_install, project, report, runtime, setup
from . import scenario as sc, window
from .develop import DevSession, SessionRefused, add_materials, make_sandbox
from .gateway import Gateway, GatewayError
from .harness_repo import HarnessError
from .ledger import LedgerError
from .materials import Materials, MaterialsError
from .project_paths import check_materials
from .runs import RunRefused
from .split_lock import SplitChanged
from .state import Busy, State, holder, open_state, read_state

PROG = "hb-host"
REQUEST_LOG = "model-requests.jsonl"  # the model exit's request log, in the state directory
NEEDS_CURRENT_SCENARIO = ("check", "baseline", "develop", "deliver", "exam", "go")
OPERATOR = {'start', 'guide', 'prepare', 'connect', 'new', 'init', 'plan', 'try', 'go', 'status', 'results', 'doctor', 'setup', 'study', 'experience', 'optimize'}


class Refused(Exception):
    pass


ERRORS = (Refused, sc.ScenarioError, SplitChanged, LedgerError, GatewayError, SessionRefused,
          Busy, delivery.DeliveryError, exam.ExamRefused, MaterialsError, HarnessError,
          project.ConfigError,
          RunRefused, check.CheckRefused, baseline.BaselineRefused)


def _open(ns) -> State:
    if (ns.state / 'ledger/ledger.jsonl').exists():
        from .ledger import Ledger
        ledger = Ledger(ns.state / 'ledger')
        if ledger.last('study_registered') or ledger.last('study_round'):
            raise Refused('Use the study entry point for this state')
        if ledger.last('experiment_started') and not getattr(ns, 'experiment', None) and ns.cmd != 'stop':
            raise Refused('Use hb-host optimize --resume ID for this experiment; standalone stages are disabled.')
    if ns.cmd in ('baseline', 'develop', 'deliver', 'exam', 'go') and not getattr(ns, 'close', False):
        from . import authorization
        return authorization.start(ns)
    if (ns.state / 'frozen').exists():
        if ns.cmd == 'add-material':
            raise Refused('Plan frozen; new materials are no longer accepted')
        if ns.cmd == 'limits' and ns.changes:
            raise Refused('Plan frozen; edit the source development limits and approve a new plan')
        return read_state(ns.state, sc.load(ns.state / 'frozen/scenario'))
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


def _emit(ns, obj, render) -> None:
    if ns.json and ns.cmd in OPERATOR:
        obj = {'schema_version': 1, 'stage': ns.cmd, 'ready': True, 'issues': [],
               'next_action': 'status' if obj.get('detached') else 'results', **obj}
    print(json.dumps(obj, indent=1) if ns.json else render())


def _problem(ns, message, code='REQUEST_REFUSED', action='resolve_issues'):
    from .planning import issue
    tag = message.partition(':')[0]
    if tag.isupper() and tag.replace('_', '').isalnum():
        code = tag
    if code == 'PLAN_CHANGED':
        action = 'plan'
    elif code == 'PLAN_CONFIRMATION_REQUIRED':
        action = 'confirm_plan'
    elif code == 'MODEL_ENV_REQUIRED':
        action = 'configure_model'
    elif code == 'PROJECT_EXISTS':
        action = 'plan'
    _emit(ns, {'ready': False, 'issues': [issue(code, ns.cmd, message, user=action in
          ('confirm_plan', 'plan', 'review_budget', 'configure_model'))], 'next_action': action}, lambda: message)


def _on_term(signum, frame):
    signal.signal(signal.SIGTERM, signal.SIG_IGN)  # one stop request is enough
    raise KeyboardInterrupt


def _check_materials(ns, paths, where):
    """Materials must stay apart from tasks, the scenario and the state (rule 1)."""
    keep_apart = [("the scenario directory", ns.scenario), ("the state directory", ns.state),
                  *(ns.project.keep_apart() if ns.project else ())]
    return check_materials(paths, where, keep_apart)


def _develop(ns) -> int:
    _check_materials(ns, ns.materials, "--materials")
    state = _open(ns)
    _before_exam(state, "its development cannot continue")
    with _gateway(state) as gateway:
        session = DevSession(state, gateway, make_sandbox(state.scenario, ns.sandbox))
        add_materials(state, state.approved_materials, note='frozen plan')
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
    _emit(ns, record, lambda: display.develop_text(record, state.root))
    return 0


def _check(ns) -> int:
    state = _open(ns)
    sandbox = None if ns.sandbox == "none" else make_sandbox(state.scenario, ns.sandbox)
    with _gateway(state) as gateway:
        result = check.run(state, gateway, task=ns.task, seconds=ns.seconds,
                           enter_command=ns.enter_command, sandbox=sandbox, fail_fast=ns.fail_fast)
    _emit(ns, result, lambda: display.check_text(result, state.root))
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
    _emit(ns, result, lambda: display.baseline_text(result, state.root))
    return 1 if result["without_valid_run"] else 0


def _add_material(ns) -> int:
    _check_materials(ns, [ns.path], "add-material")
    state = _open(ns)
    entry = _materials(state).add(ns.path, note=ns.note)
    _emit(ns, entry, lambda: display.material_text(entry, state.root))
    return 0


def _limits(ns) -> int:
    state = _open(ns)  # an edit made by hand before this is recorded here
    path = state.scenario.root / sc.CONFIG_NAME
    config = json.loads(path.read_text())
    before = config["limits"]
    if not ns.changes:
        _emit(ns, before, lambda: display.limits_text(before))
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
        payload = {"changed": {}, "limits": before}
        _emit(ns, payload, lambda: display.limits_text(payload))
        return 0
    config["limits"] = after
    tmp = path.with_name(path.name + ".tmp")
    tmp.write_text(json.dumps(config, indent=2) + "\n")
    os.replace(tmp, path)
    state = _open(ns)  # writes the changed configuration onto the ledger
    payload = {"changed": {k: {"before": before[k], "after": after[k]} for k in after
                           if after[k] != before[k]},
               "limits": after, "record": state.ledger.last("scenario")["seq"]}
    _emit(ns, payload, lambda: display.limits_text(payload))
    return 0


def _stop(ns) -> int:
    state = _open(ns)
    go_held = holder(state.root, go.GO_LOCK)
    if go_held and go_held.get("pid"):
        state.ledger.append("stop_requested", pid=go_held["pid"], what="go")
        os.kill(go_held["pid"], signal.SIGTERM)
        print(f"asked go (process {go_held['pid']}) to stop; runs under way finish first")
        return 0
    held = holder(state.root)
    if not held or held.get("what") != "development session" or not held.get("pid"):
        raise Refused("no development session is running")
    state.ledger.append("stop_requested", pid=held["pid"])
    os.kill(held["pid"], signal.SIGTERM)
    print(f"asked the development session (process {held['pid']}) to stop; "
          "runs under way finish first")
    return 0


def _history(ns):
    frozen = ns.state / 'frozen/scenario'
    path = frozen if frozen.is_dir() else ns.scenario
    if path is None:
        from .ledger import Ledger
        ledger = Ledger(ns.state / 'ledger')
        ledger.check()
        record = ledger.last('scenario')
        if not record:
            raise Refused('Missing scenario history')
        path = record['data']['path']
    return read_state(ns.state, sc.load(path))


def _results(ns):
    from . import experiments, results
    if ns.list:
        rows = experiments.listing()
        _emit(ns, {'experiments': rows}, lambda: '\n'.join(
            f"{r['id']}  {r['stage']}  {r['deadline']}" for r in rows) or 'No optimize experiments yet.')
        return 0
    if not (ns.state / 'ledger/ledger.jsonl').is_file():
        _emit(ns, {'schema_version': 1, 'stage': 'not_started', 'next_action': 'plan'},
              lambda: 'Not started. Preview with hb-host plan.')
        return 0
    payload = results.summary(_history(ns))
    _emit(ns, payload, lambda: results.describe(payload))
    return 0


def _status(ns) -> int:
    if ns.scenario == ns.state or ns.scenario in ns.state.parents:
        raise Refused('state must not be inside the scenario directory')
    if not (ns.state / 'ledger/ledger.jsonl').exists():
        if ns.project is None:
            sc.load(ns.scenario)
        _emit(ns, {'stage': 'not_started', 'next_action': 'plan', 'in_use': None,
                   'go': None, 'exams': [], 'delivery': {'delivered': None}},
              lambda: 'Not started. Preview with hb-host plan.')
        return 0
    state = _history(ns)
    r = report.build(state)
    delivered = r["delivery"]["delivered"]
    payload = {"in_use": holder(state.root),
               "go": holder(state.root, go.GO_LOCK),
               "ledger": r["ledger"],
               "materials_problems": r["materials_problems"],
               "development": r["development"], "costs": r["costs"],
               "delivery": {**r["delivery"], "delivered": delivered and {
                   k: v for k, v in delivered.items() if k != "manifest"}},
               "exams": [{k: x[k] for k in ("exam", "status", "objects", "results", "progress")}
                         for x in r["exams"]],
               "exams_refused": r["exams_refused"]}
    if (payload['in_use'] or {}).get('what') == 'development session':
        from datetime import datetime, timezone
        from . import view
        entries = state.ledger.entries()
        start = next((e for e in reversed(entries) if e['kind'].startswith('dev_session_')), None)
        if start and start['kind'] == 'dev_session_started':
            elapsed = view._elapsed(start['time'], datetime.now(timezone.utc)) or 0
            remaining = start['data']['remaining_seconds']
            requests, _ = view._live_usage(state.root, entries, start)
            r['development']['live'] = dict(session=start['data']['session'], seconds=elapsed,
                researcher=start['data'].get('researcher'), requests=requests,
                remaining_seconds=None if remaining is None else max(0, remaining - elapsed))
    from . import results
    summary = results.summary(state, r)
    payload.update({k: summary[k] for k in ('stage', 'candidate', 'last_activity', 'practice', 'baseline', 'outcome',
                   'remaining_after_settled_usage', 'output', 'next_action')})
    _emit(ns, payload, lambda: display.status_text(
        r, in_use=payload["in_use"], versions=len(state.repo.versions()),
        state_root=state.root, go=payload["go"]))
    return 0


def _go(ns) -> int:
    _check_materials(ns, ns.materials, "--materials")
    # Declared program materials can include files. Approval stages them as directories.
    for folder in ns.materials:
        if not Path(folder).is_dir():
            raise Refused(f"{folder}: not a directory")
    state = _open(ns)
    target = "exam" if ns.exam else (ns.until or "deliver")
    if ns.detach:
        code, payload = go.detach(state.root, ns._argv, target=target)
        if payload is not None:
            if getattr(ns, 'experiment', None):
                payload['experiment'] = ns.experiment
                payload['deadline'] = window.check(ns.stop_at)
            _emit(ns, payload, lambda: display.go_detach_text(payload))
        elif ns.json:
            _problem(ns, 'Background process failed to start', 'START_FAILED', 'status')
        return code
    with _gateway(state) as gateway:
        try:
            code, result = go.run(state, gateway, target=target, sandbox=ns.sandbox,
                                  materials=state.approved_materials)
        except KeyboardInterrupt:
            print(f"{PROG}: go was stopped", file=sys.stderr)
            if ns.json:
                _problem(ns, 'Stopped by operator', 'STOPPED', 'status')
            return 1
    if code and ns.json:
        from .planning import issue
        reason = result.get('reason') or 'Run stopped'
        exhausted = 'used up' in reason
        result.update(ready=False, issues=[issue('BUDGET_EXHAUSTED' if exhausted else 'RUN_STOPPED',
                      result.get('stopped_at') or 'go', reason, user=exhausted)],
                      next_action='review_budget' if exhausted else 'status')
    if getattr(ns, 'experiment', None):
        result.update(experiment=ns.experiment, deadline=window.check(ns.stop_at))
    _emit(ns, result, lambda: display.go_text(result, state.root))
    return code


def _deliver(ns) -> int:
    from . import results
    state = _open(ns)
    with _gateway(state) as gateway:
        record = delivery.check(state, gateway, task=ns.task)
    if record['outcome'] == 'passed' and not results.publish(state, state.root.parent / 'output'):
        print('Delivery retained. Retry with hb-host export DIR.', file=sys.stderr)
    _emit(ns, record, lambda: display.deliver_text(record, state.root))
    return 0 if record["outcome"] == "passed" else 1


def _exam(ns) -> int:
    from . import results
    state = _open(ns)
    if ns.close:
        record = exam.close(state)
        results.publish(state, state.root.parent / 'output')
        _emit(ns, record, lambda: display.exam_text(record, closed=True))
        return 0
    with _gateway(state) as gateway:
        try:
            record = exam.run(state, gateway)
        except KeyboardInterrupt:
            print(f"{PROG}: the exam was interrupted; run 'exam' again to continue it",
                  file=sys.stderr)
            return 1
    results.publish(state, state.root.parent / 'output')
    _emit(ns, record, lambda: display.exam_text(record, closed=False))
    return 0


def _view(ns) -> int:
    from . import view
    try:
        out = view.write(ns.state, ns.out)
    except (OSError, ValueError) as e:
        raise Refused(str(e)) from None
    print(out)
    return 0


def _export(ns) -> int:
    payload = delivery.export_accepted(ns.state, ns.dir)
    _emit(ns, payload, lambda: display.export_text(payload))
    return 0


def _report(ns) -> int:
    json_path, text_path = report.write(_history(ns))
    print(text_path.read_text())
    print(f"{PROG}: written to {text_path} and {json_path}", file=sys.stderr)
    return 0


def _experience(ns) -> int:
    from . import experience
    row = experience.inspect(ns.state, ns.version)
    _emit(ns, row, lambda: json.dumps(row, indent=2, ensure_ascii=False))
    return 0


def _verify(ns) -> int:
    state = _history(ns)
    problems = {"ledger": state.ledger.verify(),
                "materials": Materials(state.root / 'materials', state.ledger, create=False).verify(),
                "harness_versions": [f"{v['version']}: does not match its recorded hash"
                                     for v in state.repo.versions()
                                     if not state.repo.verify(v["version"])]}
    if saved := state.ledger.entries('researcher_saved'):
        from .researcher import Researchers
        repo = Researchers(state)
        problems['researcher_versions'] = []
        for entry in saved:
            version = entry['data']['version']
            try:
                repo.checked(version)
            except (HarnessError, OSError, ValueError, KeyError) as exc:
                problems['researcher_versions'].append(f'{version}: {exc}')
    if shared := state.ledger.entries('experience_saved'):
        from . import experience
        problems['experience_versions'] = []
        for entry in shared:
            version = entry['data']['version']
            try:
                experience.inspect(state.root, version)
            except (HarnessError, OSError) as exc:
                problems['experience_versions'].append(f'{version}: {exc}')
    plan = state.ledger.last('plan_accepted')
    if plan and (imported := plan['data']['inputs'].get('baseline_import')):
        from . import baseline_import
        try:
            baseline_import.install(state, imported, verify_only=True)
        except (project.ConfigError, OSError) as exc:
            problems['baseline_import'] = [str(exc)]
    _emit(ns, problems, lambda: display.verify_text(problems))
    return 1 if any(problems.values()) else 0


def _new(ns) -> int:
    if ns.example == 'tickets':
        import shutil
        if not project.IDENTIFIER.fullmatch(ns.name) or Path(project.PROJECT_NAME).exists():
            raise Refused('Choose a new directory name outside an existing project.')
        root = Path.cwd() / ns.name
        shutil.copytree(Path(__file__).parent / 'examples/tickets', root,
                        ignore=shutil.ignore_patterns('__pycache__', '*.pyc'))
        _emit(ns, dict(created=True, cwd=str(root), ready=False, next_action='connect',
                       next_command=[PROG, 'connect']),
              lambda: f'Created example business files. Next: cd {ns.name} && hb-host connect')
        return 0
    root, site, template = project.new(ns.name, example=ns.example, site=ns.site)
    if ns.json:
        prefix = [PROG, *(['--site', str(site)] if ns.site else [])]
        _emit(ns, dict(created=True, project=str(root), site=str(site), site_template=template,
                       ready=False, next_action='complete_project', next_command=[*prefix, 'plan'],
                       cwd=str(root)), None)
        return 0
    print(f"project: {root}")
    if template:
        print(f"site:    {site} (a template: fill it in; or put one site file for this machine "
              f"at {project.HOME_SITE} and delete this one)")
    else:
        print(f"site:    {site} (found; the project uses it)")
    files = "project.toml and site.toml" if template else "project.toml"
    tasks = "" if ns.example else "put each task in tasks/<task id>/, "
    print(f"next:    cd {ns.name}; fill in {files}, {tasks}then run hb-host plan")
    return 0


def _doctor(ns) -> int:
    path = project.find_site(ns.site, Path.cwd())
    rows = project.doctor(project.load_site(path), project_dir=Path.cwd(), model=ns.model)
    if ns.json:
        from .planning import issue
        issues = [issue('SITE_INVALID', what, problem) for what, problem in rows if problem is not None]
        _emit(ns, {'site': str(path), 'ready': not issues, 'issues': issues,
                   'next_action': 'resolve_issues' if issues else 'plan'}, None)
        return int(bool(issues))
    print(f"site file: {path}")
    for what, problem in rows:
        print(f"{'ok' if problem is None else 'PROBLEM'}  {what}" + (f": {problem}" if problem else ""))
    return 1 if any(problem for _, problem in rows) else 0


def _try(ns) -> int:
    from . import trial
    code, result = trial.run(ns)
    if ns.json and code:
        from .planning import issue
        proposal = 'score' not in result
        result.update(ready=False, issues=[issue('PLAN_CONFIRMATION_REQUIRED' if proposal else 'TRIAL_FAILED',
                      'try', trial.describe(result), user=proposal)])
        if not proposal:
            result['next_action'] = 'review_trial'
    _emit(ns, result, lambda: trial.describe(result))
    return code


def _start(ns) -> int:
    from . import assist
    if ns.json:
        _emit(ns, assist.inspect(Path.cwd(), ns.site, discover=ns.discover, scripts=ns.inspect_script,
                                 tables=ns.inspect_table), None)
        return 0
    if ns.discover or ns.inspect_script or ns.inspect_table:
        raise Refused('Use --json start for read-only discovery.')
    try:
        if ns.interactive:
            if ns.prepare_only or ns.brief or ns.solver_model or ns.developer_model:
                raise Refused('These guided options cannot be combined with --interactive.')
            return assist.launch(ns)
        from . import guided
        return guided.start(ns)
    except (KeyboardInterrupt, EOFError):
        print('Stopped. Run hb-host start again to review the existing project and continue validation.')
        return 130


def _guide(ns) -> int:
    from . import assist
    text = assist.guide()
    _emit(ns, dict(guide=text, next_action='prepare'), lambda: text)
    return 0


def _prepare(ns) -> int:
    from . import prepare
    result = prepare.run(ns)
    _emit(ns, result, lambda: prepare.describe(result))
    return int(not result['ready'])


def _connect(ns) -> int:
    from . import connect
    result = connect.run(ns)
    _emit(ns, result, lambda: connect.describe(result))
    return int(bool(result['issues']))


def _init(ns) -> int:
    from . import intake, planning
    result = intake.initialize(Path.cwd(), rule=ns.rule, agent=ns.agent, tasks=ns.tasks, site=ns.site,
        example=ns.example, model=ns.model, developer=ns.developer, developer_model=ns.developer_model,
        method=ns.method, hours=ns.hours, requests=ns.requests, practice=ns.practice, exam=ns.exam, taskset=ns.taskset)
    result['project'] = str(Path.cwd())
    if result['next_action'] != 'request_scoring_rule':
        result['site'] = project.find_site(ns.site, Path.cwd(), required=False)
        if result['site']:
            result['site'] = str(result['site'])
        prefix = [PROG, *(['--site', ns.site] if ns.site else [])]
        if not result['site']:
            result['next_command'] = [PROG, 'prepare']
        elif not result['issues'] and result['created'] and not ns.taskset:
            result['next_command'] = [*prefix, 'plan', '--test']
        else:
            result['next_command'] = [*prefix, 'plan']
    def describe():
        if result['created']:
            line = 'Created project.toml' + (' (draft).' if result['issues'] else '.')
        elif result['next_action'] == 'request_scoring_rule':
            line = 'No project created.'
        else:
            line = 'Kept existing project.toml. Different fields: ' + (', '.join(result['differences']) or 'none')
        return line + '\n' + planning.describe(result)
    _emit(ns, result, describe)
    return int(result['next_action'] == 'request_scoring_rule')


def _plan(ns) -> int:
    from . import planning, qualification
    attempt = None

    def on_task(dest, checks, index, tid):
        nonlocal attempt
        attempt = (dest, checks)
        if not ns.json:
            count = '1/1' if ns.test_one else f'{index}/{len(checks)}'
            print(f'Validating {count} {tid} (no model calls)', file=sys.stderr, flush=True)

    ns.on_task = on_task
    try:
        return _show_plan(ns)
    except KeyboardInterrupt:
        if not ns.test:
            raise
        issue = planning.issue('VALIDATION_INTERRUPTED', 'evaluation',
                               'Validation interrupted. Check the remaining time before retrying.')
        result = planning.incomplete([issue], launch_ready=False, next_action='plan')
        if attempt:
            result['validation_progress'] = qualification.progress(*attempt)
        _emit(ns, result, lambda: planning.describe(result))
        return 130


def _show_plan(ns) -> int:
    from . import native_plan, planning
    if ns.test_one is not None and (not ns.test_one or ns.scenario or ns.exam or ns.task or ns.repeats != 1):
        raise Refused('Use --test-one with a public file-program case only.')
    if ns.scenario is not None:
        try:
            plan = native_plan.resolve(sc.load(ns.scenario), target='exam' if ns.exam else 'deliver',
                                       test=ns.test)
            result = planning.scoped(plan, ns).summary
        except ERRORS + (OSError, ValueError) as e:
            result = planning.incomplete([planning.issue('CONFIG_INVALID', 'scenario', str(e))])
    else:
        result = planning.preview(Path.cwd(), ns.site, exam=ns.exam, test=ns.test, options=ns)
    if result.get('plan_id') and result['next_action'] in ('test_evaluation', 'confirm_plan', 'confirm_trial'):
        prefix = [PROG]
        for flag in ('site', 'scenario', 'state'):
            if value := getattr(ns, flag):
                prefix.extend(['--' + flag, str(value)])
        scope = ['--exam'] if ns.exam else (['--until', ns.until] if ns.until else [])
        if ns.sandbox != 'container':
            scope.extend(['--sandbox', ns.sandbox])
        for folder in ns.materials:
            scope.extend(['--materials', folder])
        for task in ns.task or []:
            scope.extend(['--task', task])
        if ns.repeats != 1:
            scope.extend(['--repeats', str(ns.repeats)])
        result['launch_ready'] = result['ready'] and not result.get('launch_issues')
        reusable = (result.get('program') and not scope and not ns.state and not ns.scenario
                    and not result.get('deadline') and not window.intake_deadline()
                    and not Path('state').exists() and result.get('split', {}).get('exam'))
        if reusable:
            result['optimization'] = dict(default_seconds=1800, starts='after_approval',
                                          includes_preparation=False, separate_plan_required=True)
        if result['launch_ready'] and not ns.task and ns.repeats == 1 and (not ns.scenario or ns.state):
            if reusable:
                result.update(next_command=[*prefix, '--json', 'optimize'], next_action='preview_optimization')
            elif not window.intake_deadline():
                result['next_command'] = [*prefix, 'go', '--detach', *scope]
        elif result.get('sample') and result['sample'].get('passed'):
            step = ['try', ns.test_one] if not result['split']['exam'] else ['plan', '--test', *scope]
            result['next_command'] = [*prefix, *step]
        elif not result['ready'] and result['issues'][0]['code'] == 'VALIDATION_REQUIRED':
            result['next_command'] = [*prefix, 'plan', '--test', *scope]
    _emit(ns, result, lambda: planning.describe(result))
    if 'sample' in result:
        return int(not result['sample'].get('passed'))
    return int(not result['ready'] and (ns.test or result['issues'][0]['code'] != 'VALIDATION_REQUIRED'))


def _setup(ns) -> int:
    config = project.load_project(site_path=ns.site)
    site = project.load_site(project.find_site(ns.site, config.root))
    built, replaced = setup.setup(config, site)
    if ns.json:
        _emit(ns, {'site': str(site.path), 'scenario': str(built.root), 'replaced': replaced,
                   'next_action': 'plan'}, None)
        return 0
    print(f"site:     {site.path}")
    print(setup.describe(built, config, replaced))
    return 0


def _tasks_new(ns) -> int:
    from . import tasks_new
    result = tasks_new.create(ns.task, tasks_dir=ns.tasks)
    _emit(ns, result, lambda: display.tasks_new_text(result))
    return 0


def _tasks_check(ns) -> int:
    from . import tasks_check
    return tasks_check.check(ns)


def _tasks_list(ns) -> int:
    from . import bank
    for group in bank.list_groups(project.load_site(project.find_site(ns.site, Path.cwd())))["groups"]:
        print(f"{group['id']}  {group['tasks']} tasks, used by {group['uses']} project(s)")
    return 0


def _product_install(ns) -> int:
    result = product_install.install(ns.name, ns.dest)

    def render() -> str:
        lines = [
            f"installed {result['product']} ({result['version']}) to {result['dest']}",
            "",
            "Add to site.toml:",
            result["site_toml"],
        ]
        if "source_dir" in result:
            lines.append(
                f'Optional (to let the developer agent edit DSH source): add "{result["source_dir"]}" '
                "to [materials] paths in project.toml."
            )
        return "\n".join(lines)

    _emit(ns, result, render)
    return 0


def _study(ns):
    from . import study
    try:
        row = study.execute(ns, _gateway)
    except KeyboardInterrupt:
        raise Refused('Study interrupted; resume the same approved action') from None
    _emit(ns, row, lambda: display.study_text(row) if ns.action == 'status' else
          json.dumps(row, indent=2, ensure_ascii=False))
    return 0


def _parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(prog=PROG, description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--site", help="the site file (default: $HB_SITE, ./site.toml, "
                   "~/.config/harness-builder/site.toml)")
    p.add_argument("--scenario", help="scenario directory (default in a project: ./scenario)")
    p.add_argument("--state", help="state directory (default in a project: project.toml state)")
    p.add_argument("--json", action="store_true", help="print raw JSON output for scripts")
    sub = p.add_subparsers(dest="cmd", required=True)

    def command(name, func, help):
        c = sub.add_parser(name, help=help)
        c.set_defaults(func=func)
        return c

    c = command('experience', _experience, 'list shared research snapshots or verify one and show its files')
    c.add_argument('version', nargs='?', metavar='eN')
    c = command('study', _study, 'compare methods in isolated rounds and one shared exam')
    c.add_argument('action', choices=('plan', 'run', 'status', 'seal', 'exam', 'results'))
    c.add_argument('--sandbox', choices=('container', 'local'), default='container',
                   help='local: trusted native scenarios only, no container isolation; repeat for seal and exam')
    transfer = c.add_mutually_exclusive_group()
    transfer.add_argument('--experience', type=Path, metavar='DIR',
                          help='plan/run: give one arm reviewed research materials')
    transfer.add_argument('--researcher', type=Path, metavar='DIR',
                          help='plan/run: start one arm with a reviewed researcher/versions/rN snapshot; '
                               'may run code in the container; local accepts a plain GUIDE.md only')
    transfer.add_argument('--compare-tool', metavar='NAME',
                          help='plan/run: compare a declared developer adapter tool off vs on (native local only)')
    c.add_argument('--pairs', type=int, default=1)
    c.add_argument('--min-delta', type=float)
    c.add_argument('--max-requests', type=int)
    c.add_argument('--accept-plan', metavar='ID')
    c = command('try', _try, 'authorize one public case without starting a formal experiment')
    c.add_argument('task')
    c.add_argument('--accept-plan', metavar='ID')
    c = command('start', _start, 'guided setup; --json only lists candidates for an external agent')
    c.add_argument('--discover', action='store_true', help='--json: also list nested candidates without file contents')
    c.add_argument('--inspect-script', action='append', default=[], help='--json: inspect an approved Python CLI without running it')
    c.add_argument('--inspect-table', action='append', default=[], help='--json: field names only; requires a header or JSONL objects')
    c.add_argument('--interactive', action='store_true', help='open the original interactive Claude Code host session')
    c.add_argument('--brief', help='approved .md or .txt description in this directory (default: README.md)')
    c.add_argument('--prepare-only', action='store_true', help='stop after validation; do not offer to launch')
    c.add_argument('--solver-model', help='override the solver model for a new guided project')
    c.add_argument('--developer-model', help='override the developer model for a new guided project')
    c.add_argument('request', nargs='?', help='describe your project and constraints; never include keys')
    c.add_argument('--model', help='intake model (default: $HB_INTAKE_MODEL, $ANTHROPIC_MODEL, site or prompt)')
    c.add_argument('--time-limit', default='30m', help='optimization after approval; --interactive: legacy shared window')
    c.add_argument('--requests', type=int, help='intake requests (guided: 2, interactive: 40)')
    from . import experiments
    c = command('optimize', experiments.run, 'new file-project experiment; --json previews before approval')
    c.add_argument('--time-limit', help='total after approval, e.g. 30m (default); separate from preparation')
    c.add_argument('--development-time', help='optional shorter development cap within this window')
    c.add_argument('--resume', metavar='ID', help='continue with the original deadline and settled usage')
    c.add_argument('--foreground', action='store_true', help='stay in this terminal instead of detaching')
    c.add_argument('--test', action='store_true', help='validate missing evidence before asking for approval')
    c.add_argument('--accept-plan', metavar='ID', help='authorize only this exact optimization')
    command('guide', _guide, 'read the instructions for a delegated operator')
    c = command('prepare', _prepare, 'preview machine setup; no writes or downloads by default')
    g = c.add_mutually_exclusive_group()
    g.add_argument('--apply', action='store_true', help='create site.toml using existing runtimes only')
    g.add_argument('--install', action='store_true', help='install missing runtimes with Docker/npm and create site.toml')
    c.add_argument('--local', action='store_true', help='use ./site.toml instead of the shared home site')
    c.add_argument('--pull-image', action='store_true', help='with --install, fetch the pinned sandbox image if missing')
    c.add_argument('--runtime-dir', metavar='DIR', help='parent of runtime directories, one per product')
    c.add_argument('--product', action='append', choices=tuple(runtime.BUILT_IN), help='repeatable; defaults to dsh and claude-code')
    c.add_argument('--url-env', help='service URL variable name (default: ANTHROPIC_BASE_URL)')
    c.add_argument('--model', help='default model name on a new site (no credentials)')
    c.add_argument('--key-env', help='key variable name (default: ANTHROPIC_AUTH_TOKEN)')
    c.add_argument('--auth', choices=('x-api-key', 'bearer'))
    c = command('connect', _connect, 'inspect an existing single-output program without executing it')
    c.add_argument('--agent', choices=('claude-code', 'dsh'), help='use this installed product instead of a Python program')
    c.add_argument('--inputs', help='explicit paired input directory; set --labels and split names too')
    c.add_argument('--labels', help='paired reference directory (host only)')
    c.add_argument('--time-limit', help='total window from connect --apply, including validation and approval (e.g. 30m)')
    mode = c.add_mutually_exclusive_group()
    mode.add_argument('--handoff', metavar='DIR', help='export a paired draft for an isolated operator outside this tree')
    c.add_argument('--include', action='append', default=[], help='approved public script or description for --handoff')
    mode.add_argument('--apply', action='store_true', help='create project.toml interactively; with --json, read the confirmed draft object from stdin')
    mode.add_argument('--check', action='store_true', help='validate the JSON draft on stdin without creating a project')
    c.add_argument('--table', help='CSV/JSONL for independent cases (never a batch metric)')
    c.add_argument('--reserved-table', help='second file containing only reserved rows, instead of a split column')
    c.add_argument('--per-case', action='store_true', help='confirm separate row scores with equal-weight mean')
    for column in ('input', 'label', 'id', 'split'):
        c.add_argument(f'--{column}-field', default=column, help=f'table column (default: {column})')
    c.add_argument('--practice-value', default='dev')
    c.add_argument('--exam-value', default='test')
    c = command('init', _init, 'start a scoring-first draft without running project code')
    c.add_argument('--example', choices=('tiny',), help='create two scored tutorial tasks in the current directory')
    c.add_argument('--model', help='solver model and default developer model')
    c.add_argument('--developer-model', help='override developer model')
    c.add_argument('--developer', help='developer product (default with --model: claude-code)')
    from .method import TEMPLATES
    c.add_argument('--method', choices=tuple(TEMPLATES))
    c.add_argument('--practice', action='append', metavar='ID', help='confirmed practice task (repeatable)')
    c.add_argument('--exam', action='append', metavar='ID', help='reserve an exam task, not authorize an exam (repeatable)')
    c.add_argument('--hours', type=float, help='development hours only')
    c.add_argument('--requests', type=int, help='shared development requests')
    c.add_argument('--rule', metavar='FILE', help='user-defined scoring standard')
    c.add_argument('--agent', metavar='PRODUCT', help='registered solver product')
    c.add_argument('--tasks', metavar='DIR', help='existing task or case directory')
    c.add_argument('--taskset', metavar='NAME', help='use the established packaged split and verifier (e.g. alw)')
    c = command("new", _new, "create a local project with example configuration")
    c.add_argument("name")
    c.add_argument("--example", choices=('tiny', 'tickets'), help='tiny Harbor tasks or raw Python support tickets')
    c = command("doctor", _doctor, "check the site file and this machine")
    c.add_argument("--model", nargs="?", const="", default=None, metavar="NAME",
                   help="send one tiny request to test the model (default: project.toml models)")
    command("setup", _setup, "build or rebuild the current project's scenario")
    c = command('plan', _plan, 'preview grading, inputs, scope and budgets without running the project')
    g = c.add_mutually_exclusive_group()
    g.add_argument('--exam', action='store_true', help='include the final exam in the proposed scope')
    g.add_argument('--until', choices=('baseline', 'develop', 'deliver'))
    c.add_argument('--sandbox', choices=('container', 'local'), default='container')
    c.add_argument('--materials', action='append', default=[], metavar='DIR')
    c.add_argument('--task', action='append', metavar='TASK')
    c.add_argument('--repeats', type=int, default=1)
    test = c.add_mutually_exclusive_group()
    test.add_argument('--test', action='store_true', help='validate grading privately without model calls')
    test.add_argument('--test-one', metavar='TASK', help='check one public file-program case without model calls')
    c = sub.add_parser("product", help="manage built-in product runtime folders")
    product_sub = c.add_subparsers(dest="product_cmd", required=True)
    c = product_sub.add_parser("install", help="install a built-in product runtime folder")
    c.add_argument("name", choices=tuple(runtime.BUILT_IN),
                   help=f"built-in product name ({', '.join(runtime.BUILT_IN)})")
    c.add_argument("dest", help="destination folder for the installed runtime")
    c.set_defaults(func=_product_install)
    c = sub.add_parser("tasks", help="manage or inspect the current project's tasks")
    tasks_sub = c.add_subparsers(dest="tasks_cmd", required=True)
    tasks_sub.add_parser("list", help="the shared exam groups and how often each was used"
                         ).set_defaults(func=_tasks_list)
    c = tasks_sub.add_parser("new", help="create a Harbor task skeleton")
    c.add_argument("task", metavar="TASK_ID", help="new task id (folder name)")
    c.add_argument("--tasks", metavar="DIR",
                   help="tasks folder (default: [tasks] path in ./project.toml)")
    c.set_defaults(func=_tasks_new)
    c = tasks_sub.add_parser("check", help="say for each task whether it can be used")
    c.add_argument("task", nargs="*", metavar="TASK", help="a task id (default: all tasks of both sides)")
    c.add_argument("--run", action="store_true",
                   help="also run each task in Harbor, without a model (needs hb-host setup)")
    c.add_argument("--out", metavar="DIR",
                   help="where the results go (default: task-check/<UTC time> in the project)")
    c.add_argument("--reference", metavar="DIR",
                   help="a saved product folder (outputs under artifacts/) to use as the reference, "
                        "for a task set without reference solutions; one TASK")
    c.add_argument("--score", type=float, metavar="N", help="the known score of --reference")
    c.add_argument("--wrong", metavar="DIR",
                   help="a saved wrong-answer product folder (outputs under artifacts/) to score in "
                        "Harbor and require strictly below reference; requires --run and one TASK")
    c.set_defaults(func=_tasks_check)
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
    command("stop", _stop, "stop the running go or development session")
    command("status", _status, "what is on record so far")
    c = command('results', _results, 'inspect the latest experiment, scores and measured usage')
    c.add_argument('--list', action='store_true', help='list optimization experiments')
    for name in ('results', 'status', 'stop'):
        sub.choices[name].add_argument('number', nargs='?', help='optimization experiment ID (default: latest)')
    c = command("deliver", _deliver, "freeze the delivered version and try it once")
    c.add_argument("--task", help="the practice task of the trial (default: the first one)")
    c = command("exam", _exam, "hold the final exam")
    c.add_argument("--close", action="store_true",
                   help="end an interrupted exam as it stands instead of continuing it")
    c = sub.add_parser("go", help="run check, baseline, develop, deliver (and optionally exam) unattended",
                       allow_abbrev=False)
    c.set_defaults(func=_go)
    g = c.add_mutually_exclusive_group()
    g.add_argument("--until", choices=("baseline", "develop", "deliver"), default=None,
                   help="stop after this stage (default: deliver)")
    g.add_argument("--exam", action="store_true",
                   help="also run the final exam after delivery passes (once only)")
    c.add_argument("--sandbox", choices=("container", "local"), default="container",
                   help="'local' gives no isolation and is for tests only")
    c.add_argument("--materials", action="append", default=[], metavar="DIR",
                   help="a folder to add to the materials before development")
    c.add_argument("--detach", action="store_true",
                   help="run in the background and write output to <state>/go.log")
    c = command("view", _view, "write a read-only HTML snapshot")
    c.add_argument("--out", default="hb-view.html", metavar="FILE", help="output HTML file")
    c = command("export", _export, "export the delivery-accepted harness and README.md")
    c.add_argument("dir", metavar="DIR", help="destination directory (new or empty)")
    command("report", _report, "write and print the report")
    command("verify", _verify, "check ledger, materials and harness versions")
    for name in ('export', 'report', 'view', 'verify', 'experience'):
        sub.choices[name].add_argument('--experiment', dest='number', metavar='ID', help='default: latest experiment')
    for name in ('baseline', 'develop', 'deliver', 'exam', 'go'):
        sub.choices[name].add_argument('--accept-plan', metavar='ID',
                                       help='confirm the exact proposed plan and its scope')
    return p


def main(argv=None) -> int:
    parser = _parser()
    args = list(sys.argv[1:] if argv is None else argv)
    structured = '--json' in args
    try:
        # argparse echoes invalid arguments, which may include accidentally pasted credentials.
        with redirect_stderr(io.StringIO()) if structured else nullcontext():
            ns = parser.parse_args(args)
    except SystemExit as exc:
        if not structured or exc.code != 2:
            raise
        from . import planning
        problem = planning.issue('USAGE_ERROR', 'argv', 'Check command options; put --json before the command.')
        print(json.dumps(planning.incomplete([problem], stage='arguments', next_action='check_usage',
                                             next_command=[PROG, '--help'])))
        return 2
    ns._argv = args
    if ns.cmd == 'plan' and ns.test_one is not None:
        ns.test = True
    ns.project = None
    try:
        # Real paths, as inside a project: the scenario's commands refuse what is reached
        # through a link (score.py), and the records should name what was used.
        for key in ("scenario", "state"):
            if getattr(ns, key) is not None:
                setattr(ns, key, Path(getattr(ns, key)).resolve())
        intake_end = window.intake_deadline()
        if intake_end and (ns.cmd not in ('start', 'guide', 'connect', 'init', 'plan', 'try', 'doctor', 'results', 'status')
                           or ns.cmd == 'start' and not ns.json or ns.cmd == 'try' and (not ns.json or ns.accept_plan)
                           or ns.cmd == 'doctor' and ns.model is not None or ns.cmd == 'plan' and ns.exam):
            raise Refused('INTAKE_ONLY: return to the original terminal for separate authorization.')
        if ns.cmd == 'optimize':
            return ns.func(ns)
        if ns.cmd == 'results' and ns.list and (ns.number or ns.state or ns.scenario):
            raise Refused('Use results --list without a number, --scenario or --state.')
        if ns.cmd in ('results', 'status', 'stop', 'view', 'export', 'report', 'verify', 'experience') and not (ns.state or ns.scenario):
            from . import experiments
            if ns.cmd == 'results' and ns.list:
                return _results(ns)
            ns.state = experiments.select(ns.number)
            if ns.state:
                ns.scenario = ns.state / 'frozen/scenario'
                if ns.cmd in ('results', 'status') and experiments.show_preparation(ns):
                    return 0
                return ns.func(ns)
        elif getattr(ns, 'number', None):
            raise Refused('Use either an experiment number or explicit --state/--scenario, not both.')
        if ns.cmd not in ('start', 'guide', "prepare", "connect", "new", "doctor", "setup", "tasks", "product", "plan", "init", "try"):
            study_read = ns.cmd == 'study' and ns.action in ('status', 'results') and ns.state is not None
            need_scenario = not study_read and ns.cmd not in ('view', 'export', 'results', 'experience') and ns.scenario is None
            if need_scenario or ns.state is None:
                if not (Path(project.PROJECT_NAME).exists() or Path(project.PROJECT_NAME).is_symlink()):
                    if ns.json and ns.cmd in OPERATOR:
                        _problem(ns, 'No project.toml in current directory', 'PROJECT_REQUIRED', 'init')
                        return 1
                    missing = [opt for opt, needed in (("--scenario", need_scenario),
                                                        ("--state", ns.state is None)) if needed]
                    parser.error("the following arguments are required: " + ", ".join(missing))
                path, data, _ = project._read(project.PROJECT_NAME)
                if ns.cmd in ('results', 'view', 'export', 'status', 'report', 'verify', 'experience') and ns.scenario is None:
                    state_name = data.get('state', 'state')
                    if not project._is(state_name, str):
                        raise Refused('Invalid project state path')
                    ns.state = ns.state or (path.parent / Path(state_name).expanduser()).resolve()
                    ns.scenario = path.parent / 'scenario'
                    ns.project = path
                    return ns.func(ns)
                ns.file_program = (data.get('format') == 2 and isinstance(data.get('agent'), dict)
                                   and 'runtime' in data['agent'])
                if ns.file_program and ns.scenario is None:
                    from . import simple
                    plan = simple.resolve_plan(Path.cwd(), ns.site, exam=getattr(ns, 'exam', False),
                                               test=False, options=ns)
                    ns.project = plan.project
                else:
                    ns.project = project.load_project(site_path=ns.site)
                if ns.state is None:
                    ns.state = ns.project.state
                if need_scenario:
                    ns.scenario = ns.project.scenario
                # What is run must match the configuration and the tasks it was built from.
                if (ns.cmd in NEEDS_CURRENT_SCENARIO and ns.scenario == ns.project.scenario
                        and ns.cmd != 'go' and not (ns.state / 'frozen').exists()
                        and not getattr(ns, "close", False)):
                    if not setup.is_generated(ns.project.scenario):
                        raise project.ConfigError(
                            f"no scenario built by setup at {ns.project.scenario}; "
                            "run hb-host setup first"
                        )
                    setup.require_current(ns.project, project.load_site(
                        project.find_site(ns.site, ns.project.root)))
        deadline = None
        if (ns.cmd in ('go', 'baseline', 'develop', 'deliver', 'exam', 'check', 'try') or
                (ns.cmd == 'plan' and ns.test)) and (getattr(ns, 'file_program', False) or
                (ns.scenario is None and Path(project.PROJECT_NAME).is_file())):
            _, raw, _ = project._read(project.PROJECT_NAME)
            deadline = raw.get('deadline')
        with window.enforce(window.earliest(deadline, intake_end)):
            return ns.func(ns)
    except window.Expired:
        _problem(ns, 'TIME_LIMIT: Project time expired. Review progress before authorizing a new window.',
                 action='review_budget')
        return 124
    except (KeyboardInterrupt, EOFError):
        if ns.cmd not in ('optimize', 'start'):
            raise
        _problem(ns, 'Interrupted. Rerun to review prepared inputs and completed checks.', 'STOPPED')
        return 130
    except ERRORS + (OSError,) as e:
        print(f"{PROG}: {e}", file=sys.stderr)
        if ns.json and ns.cmd in OPERATOR:
            _problem(ns, str(e))
        return 1
