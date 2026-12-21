package hbclient

// The command table of the Python client (client.py), in the same order.

const doc = `hb: the developer agent's command. Native client of the hb-host operations server.

Every command sends a request to the operations server ($HB_OPS) and (unless --no-wait)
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
`

const (
	expectHelp = "research-v2: predict the score or a numeric public metric; give why, min and/or max; " +
		"optional metric, revises, and alternatives (1-4 more intervals with their own why, same measurement)"
	fromHelp = "completed practice IDs (run/score/enter); references stay in this experiment"
)

func positional(name string) arg { return arg{dest: name} }

func str(flag string) arg { return arg{flag: flag, dest: dest(flag)} }

func dest(flag string) string {
	b := []byte(flag[2:])
	for i, c := range b {
		if c == '-' {
			b[i] = '_'
		}
	}
	return string(b)
}

func group(n int, args ...arg) []arg {
	for i := range args {
		args[i].group = n
	}
	return args
}

func required(a arg) arg {
	a.required = true
	return a
}

func expect() arg {
	return arg{flag: "--expect", dest: "expect", kind: kJSON, suppress: true, metavar: "JSON", help: expectHelp}
}

func noWait() arg { return arg{flag: "--no-wait", dest: "no_wait", kind: kBool, def: false} }

func from() arg {
	return arg{flag: "--from", dest: "sources", kind: kList, suppress: true, metavar: "ID", help: fromHelp}
}

func versionPair() []arg { return group(1, str("--version"), str("--harness")) }

func cat(parts ...any) []arg {
	var out []arg
	for _, p := range parts {
		switch v := p.(type) {
		case arg:
			out = append(out, v)
		case []arg:
			out = append(out, v...)
		}
	}
	return out
}

func sub(parent *parser, name, help string, args ...arg) *parser {
	p := &parser{name: name, prog: parent.prog + " " + name, help: help, args: args}
	parent.subs = append(parent.subs, p)
	return p
}

func commandLine() *parser {
	top := &parser{prog: "hb", description: doc, subDest: "cmd"}
	sub(top, "run", "run a harness version on a practice task, then score it", cat(
		positional("task"), versionPair(),
		arg{flag: "--seconds", dest: "seconds", kind: kFloat,
			help: "stop this run after N seconds (not more than the limit for one run)"},
		noWait(), expect())...)
	sub(top, "score", "apply the official scoring to a product directory",
		positional("task"), positional("product"), noWait(), expect())
	sub(top, "enter", "run a command in a practice task's environment",
		positional("task"),
		arg{flag: "--work", dest: "work", help: "exchange directory in the workspace (default: $HB_WORKSPACE/enter/TASK)"},
		arg{dest: "command", remainder: true})
	sub(top, "deliver", "name a harness version as the delivery", versionPair()...)
	sub(top, "save", "snapshot solver without nominating", str("--harness"))
	sub(top, "fallback", "choose solver if development expires", required(str("--version")))
	researcher := sub(top, "researcher", "developer snapshots, independent of solver versions")
	researcher.subDest = "action"
	sub(researcher, "list", "")
	sub(researcher, "save", "")
	sub(researcher, "share", "snapshot experience/ or a standalone note for review",
		arg{flag: "--note", dest: "note", suppress: true, help: "share only this note; requires --scope, --recheck, --from"},
		arg{flag: "--scope", dest: "scope", suppress: true, help: "conditions where the note applied"},
		arg{flag: "--recheck", dest: "recheck", suppress: true, help: "when to question or re-test it"},
		from())
	sub(researcher, "review", "record a judgment about supplied material, without activating it",
		arg{dest: "material", help: "folder name from hb status, e.g. 0001-experience"},
		arg{flag: "--decision", dest: "decision", required: true, choices: []string{"use", "adapt", "set-aside", "unsure"}},
		required(str("--why")), from())
	sub(researcher, "use", "", positional("version"))
	sub(researcher, "diff", "", positional("left"), positional("right"))
	sub(researcher, "restore", "", positional("version"), required(str("--to")))
	sub(top, "worker", "run one developer child inside this sandbox; see researcher.md",
		required(str("--brief")),
		arg{flag: "--researcher", dest: "researcher", help: "saved rN or draft; default: active researcher"},
		arg{flag: "--timeout", dest: "timeout", kind: kInt})
	sub(top, "status", "budget, time, versions, materials, deliveries")
	sub(top, "run-many", "run a saved version on a list of practice tasks",
		arg{flag: "--tasks", dest: "tasks", kind: kList, required: true},
		required(str("--version")), noWait())
	page := []arg{{flag: "--limit", dest: "limit", kind: kInt, def: 20}, {flag: "--offset", dest: "offset", kind: kInt, def: 0}}
	sub(top, "history", "inspect public practice runs", cat(required(str("--task")), str("--version"), page)...)
	sub(top, "predictions", "inspect prior practice predictions and observations", cat(str("--task"), page)...)
	sub(top, "compare", "", positional("left"), positional("right"))
	sub(top, "diff", "", positional("left"), positional("right"))
	sub(top, "restore", "", positional("version"), required(str("--to")))
	sub(top, "wait", "wait for the reply to an earlier request",
		positional("request_id"), arg{flag: "--timeout", dest: "timeout", kind: kFloat})
	return top
}
