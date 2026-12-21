"""hb: the developer agent's command inside the sandbox. Standalone, standard library only.

Every command writes a request into the request directory and (unless --no-wait)
waits for the outside program's reply, which it prints as JSON. Exit status 0
means the request succeeded, 1 that it was refused or failed, 2 a usage error.

  hb run TASK [--version V | --harness DIR] [--seconds N] [--expect JSON] [--no-wait]
  hb score TASK PRODUCT_DIR [--expect JSON] [--no-wait]
  hb predictions [--task TASK] [--limit N] [--offset N]
  hb enter [--work DIR] TASK -- COMMAND [ARG...]
  hb deliver [--version V | --harness DIR]
  hb status
  hb wait REQUEST_ID [--timeout SECONDS]

DIR and PRODUCT_DIR must lie inside the workspace ($HB_WORKSPACE); without
--version or --harness, run and deliver use $HB_WORKSPACE/harness as it is now.
--seconds gives one run a shorter time limit than the scenario's (never a longer one).
"""
import argparse
import json
import os
import secrets
import sys
import time

POLL_SECONDS = 0.2


def _env(name):
    v = os.environ.get(name)
    if not v:
        sys.exit("hb: %s is not set" % name)
    return v


def _workspace_rel(path):
    ws = os.path.realpath(_env("HB_WORKSPACE"))
    p = os.path.realpath(path)
    if p != ws and not p.startswith(ws + os.sep):
        sys.exit("hb: %s is not inside the workspace %s" % (path, ws))
    return os.path.relpath(p, ws)


def submit(op, args):
    ops = _env("HB_OPS")
    rid = "%s-%s" % (time.strftime("%Y%m%dT%H%M%S"), secrets.token_hex(4))
    tmp = os.path.join(ops, "requests", ".tmp-" + rid)
    with open(tmp, "w") as f:
        json.dump({"op": op, "args": args}, f)
    os.rename(tmp, os.path.join(ops, "requests", rid + ".json"))
    return rid


def wait(rid, timeout=None):
    path = os.path.join(_env("HB_OPS"), "responses", rid + ".json")
    deadline = None if timeout is None else time.monotonic() + timeout
    while not os.path.exists(path):
        if deadline is not None and time.monotonic() > deadline:
            return None
        time.sleep(POLL_SECONDS)
    with open(path) as f:
        return json.load(f)


def main(argv=None):
    p = argparse.ArgumentParser(prog="hb", description=__doc__,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = p.add_subparsers(dest="cmd", required=True)
    r = sub.add_parser("run", help="run a harness version on a practice task, then score it")
    r.add_argument("task")
    g = r.add_mutually_exclusive_group()
    g.add_argument("--version")
    g.add_argument("--harness")
    r.add_argument("--seconds", type=float,
                   help="stop this run after N seconds (not more than the limit for one run)")
    r.add_argument("--no-wait", action="store_true")
    s = sub.add_parser("score", help="apply the official scoring to a product directory")
    s.add_argument("task")
    s.add_argument("product")
    s.add_argument("--no-wait", action="store_true")
    for command in (r, s):
        command.add_argument('--expect', type=json.loads, default=argparse.SUPPRESS, metavar='JSON',
                             help='research-v2: predict the score or a numeric public metric; '
                                  'give why, min and/or max; optional metric, revises, and alternatives '
                                  '(1-4 more intervals with their own why, same measurement)')
    e = sub.add_parser("enter", help="run a command in a practice task's environment")
    e.add_argument("task")
    e.add_argument("--work", help="exchange directory in the workspace "
                                  "(default: $HB_WORKSPACE/enter/TASK)")
    e.add_argument("command", nargs=argparse.REMAINDER)
    d = sub.add_parser("deliver", help="name a harness version as the delivery")
    sub.add_parser('save', help='snapshot solver without nominating').add_argument('--harness')
    sub.add_parser('fallback', help='choose solver if development expires').add_argument('--version', required=True)
    researcher = sub.add_parser('researcher', help='developer snapshots, independent of solver versions')
    actions = researcher.add_subparsers(dest='action', required=True)
    actions.add_parser('list')
    actions.add_parser('save')
    share = actions.add_parser('share', help='snapshot experience/ or a standalone note for review')
    share.add_argument('--note', default=argparse.SUPPRESS, help='share only this note; requires --scope, --recheck, --from')
    share.add_argument('--scope', default=argparse.SUPPRESS, help='conditions where the note applied')
    share.add_argument('--recheck', default=argparse.SUPPRESS, help='when to question or re-test it')
    review = actions.add_parser('review', help='record a judgment about supplied material, without activating it')
    review.add_argument('material', help='folder name from hb status, e.g. 0001-experience')
    review.add_argument('--decision', required=True, choices=['use', 'adapt', 'set-aside', 'unsure'])
    review.add_argument('--why', required=True)
    for command in (share, review):
        command.add_argument('--from', dest='sources', nargs='+', default=argparse.SUPPRESS, metavar='ID',
                             help='completed practice IDs (run/score/enter); references stay in this experiment')
    actions.add_parser('use').add_argument('version')
    diff = actions.add_parser('diff')
    diff.add_argument('left')
    diff.add_argument('right')
    restore = actions.add_parser('restore')
    restore.add_argument('version')
    restore.add_argument('--to', required=True)
    worker = sub.add_parser('worker', help='run one developer child inside this sandbox; see researcher.md')
    worker.add_argument('--brief', required=True)
    worker.add_argument('--researcher', help='saved rN or draft; default: active researcher')
    worker.add_argument('--timeout', type=int)
    g = d.add_mutually_exclusive_group()
    g.add_argument("--version")
    g.add_argument("--harness")
    sub.add_parser("status", help="budget, time, versions, materials, deliveries")
    batch = sub.add_parser('run-many', help='run a saved version on a list of practice tasks')
    batch.add_argument('--tasks', nargs='+', required=True)
    batch.add_argument('--version', required=True)
    batch.add_argument('--no-wait', action='store_true')
    h = sub.add_parser('history', help='inspect public practice runs')
    h.add_argument('--task', required=True)
    h.add_argument('--version')
    forecasts = sub.add_parser('predictions', help='inspect prior practice predictions and observations')
    forecasts.add_argument('--task')
    for command in (h, forecasts):
        command.add_argument('--limit', type=int, default=20)
        command.add_argument('--offset', type=int, default=0)
    for name in ('compare', 'diff'):
        c = sub.add_parser(name)
        c.add_argument('left')
        c.add_argument('right')
    restore = sub.add_parser('restore')
    restore.add_argument('version')
    restore.add_argument('--to', required=True)
    w = sub.add_parser("wait", help="wait for the reply to an earlier request")
    w.add_argument("request_id")
    w.add_argument("--timeout", type=float)
    ns = p.parse_args(argv)

    # Shared sandbox, so this prevents accidental changes, not hostile ones.
    if os.environ.get('HB_WORKER') and (ns.cmd in ('deliver', 'fallback') or
            (ns.cmd == 'researcher' and ns.action in ('use', 'share'))):
        p.error('Leave researcher selection, experience sharing and solver nomination to the main developer')

    if ns.cmd == 'worker':
        if not os.environ.get('HB_RESEARCHERS'):
            p.error('worker requires research-v2')
        from research_runtime import worker
        return worker(ns)

    if ns.cmd == "wait":
        reply = wait(ns.request_id, ns.timeout)
        if reply is None:
            print(json.dumps({"id": ns.request_id, "ok": False, "error": "no reply yet"}))
            return 1
        print(json.dumps(reply, indent=1))
        return 0 if reply.get("ok") else 1

    args, no_wait = {}, getattr(ns, "no_wait", False)
    if ns.cmd == 'run-many':
        args = {'tasks': ns.tasks, 'version': ns.version}
    if ns.cmd in ('history', 'predictions', 'compare', 'diff', 'restore', 'fallback', 'researcher'):
        args = {k: v for k,v in vars(ns).items() if k != 'cmd'}
    if hasattr(ns, 'expect'):
        args['expect'] = ns.expect
    if ns.cmd in ("run", "deliver", "save"):
        if getattr(ns, 'version', None):
            args["version"] = ns.version
        else:
            args["harness"] = _workspace_rel(
                ns.harness or os.path.join(_env("HB_WORKSPACE"), "harness"))
    if ns.cmd in ("run", "score", "enter"):
        args["task"] = ns.task
    if ns.cmd == "run" and ns.seconds is not None:
        args["seconds"] = ns.seconds
    if ns.cmd == "score":
        args["product"] = _workspace_rel(ns.product)
    if ns.cmd == "enter":
        command = ns.command[1:] if ns.command[:1] == ["--"] else ns.command
        if not command:
            p.error("enter: give the command after --")
        args["command"] = command
        if ns.work:
            args["work"] = _workspace_rel(ns.work)

    rid = submit(ns.cmd, args)
    if no_wait:
        print(json.dumps({"id": rid, "submitted": True}))
        return 0
    reply = wait(rid)
    print(json.dumps(reply, indent=1))
    return 0 if reply.get("ok") else 1


if __name__ == "__main__":
    sys.exit(main())
