// Native Linux entry point.
package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"

	"harness-builder/internal/distribution"
	"harness-builder/internal/experiment"
	"harness-builder/internal/gateway"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/portable"
	"harness-builder/internal/project"
	"harness-builder/internal/qualification"
	"harness-builder/internal/window"
	"harness-builder/internal/worker"
	"harness-builder/internal/workflow"
)

var version = "dev"

//go:embed src/harness_builder/examples/tickets src/harness_builder/examples/tickets-native
var examples embed.FS

const help = `hb-host [--json] COMMAND [OPTIONS]

  system                     Inspect the host and bundled engine
  start [--prepare-only | --interactive] [REQUEST]  Guided or interactive setup
  --json start [--discover]  List project candidates without launching a model
  --json start --inspect-script FILE --inspect-table FILE  Inspect names only
  guide                      Read the embedded operator instructions
  new NAME --example tiny|tickets|tickets-native  Create a sample project
  prepare --local --apply [--install] [--product NAME] [--from-dir DIR]
  product install claude-code|codex|dsh [--dest DIR] [--from-dir DIR]
  doctor [--model MODEL]     Check local settings; probe only with --model
  init [--rule FILE]         Create a draft or review differences without overwriting
  tasks list | new ID | check [TASK...] [--run]  Inspect or scaffold tasks
  setup [--materials PATH]   Build an explicit scenario from project.toml
  connect [--agent NAME] [--handoff DIR] [--apply]  Preview, export or create
  --json connect --table FILE --per-case [--reserved-table FILE]  Project CSV or JSONL rows
  --json connect --apply [--time-limit 30m]  Create from a confirmed draft on stdin
  plan [--test | --test-one ID]  Review a plan or check its samples offline
  try TASK [--accept-plan ID]  Preview or authorize one public solver attempt
  optimize --test            Validate known answers without model calls
  optimize --accept-plan ID [--foreground]  Run an approved optimization
  optimize --until STAGE     Preview a run that stops after baseline or develop
  optimize --resume NUMBER   Preview the remaining approved window
  go [--until STAGE] [--detach]  Same as optimize, in the foreground by default
  status | results           Inspect progress or delivery
  stop [NUMBER]              Stop scheduling work and finish active runs
  report | verify            Write a report or verify saved evidence
  archive-baseline NUMBER    Export verified practice runs to private/baseline
  view [--experiment NUMBER] [--out FILE]  Write an offline HTML snapshot
  experience [eN] [--experiment NUMBER]  List saved experience or verify a snapshot
  experience export DIR [--experiment NUMBER] [--format jsonl]  Export L0 experience records
  researcher export DIR --version rN [--experiment NUMBER]  Export a researcher package
  skill list | export NAME DIR | import DIR | promote NAME --status STATUS  Manage Agent Skills
  assets list [--experiment NUMBER]  List all exportable experiment and project assets
  [--site PATH] [--state DIR] study plan | run | status | seal [--include-baseline] | results | study exam --accept-plan ID
  study plan [--pairs N] [--experience DIR | --researcher DIR | --compare-tool TOOL] [--min-delta X] [--max-requests N] [--include-baseline]
  study run [--pairs N] [--experience DIR | --researcher DIR | --compare-tool TOOL] [--min-delta X] [--max-requests N] [--include-baseline] --accept-plan ID
  bench prepare --adapter DIR --source DIR --out DIR [--allow-dynamic] [--require-disjoint-groups] [--timeout DURATION]
  bench check --pack DIR [--conformance all|none] [--sample FILE] [--allow-dynamic] [--proof-dir DIR] [--out FILE] [--timeout DURATION]
  bench rescore (--source-state DIR | --external-manifest FILE | --import FILE) --pack DIR --out DIR [--accept-plan ID]
  [--site PATH] [--state DIR] compare plan --spec FILE [--split practice|replay] | compare run [--spec FILE] [--split practice|replay] [--accept-plan ID] [--ack-skew BLOCK_ID] [--operator NAME] | compare status | compare results [--format json|jsonl]
  exam-server --store DIR (init | key | pack --project DIR | grant --pack ID [--uses N] [--uid UID] [--require-approval] | approve --grant ID --request ID | export-public --pack ID --out DIR --backend unix:SOCK --grant ID --token-file FILE | status [--grant ID] | serve --socket PATH | stdio)
  --scenario DIR --state DIR plan|check|limits|add-material|baseline|develop|deliver|go
  --state DIR status|results|report|verify|export DEST|archive DEST|stop  Legacy state commands
  export DIR [--experiment NUMBER]  Export an accepted version
  archive DIR [--experiment NUMBER] [--with-artifacts]  Export an experiment archive
  results --list             List verified local experiments
  events ID [--from N] [--limit N]  Read verified event metadata
  help                       Show all engine commands

Trusted projects only. Programs run as your user, with host files and network
access. No isolation. Review code before setting HB_TRUSTED_NATIVE=1.`

func create(name string) (string, error) {
	return createExample(name, "tickets")
}

func createExample(name, example string) (string, error) {
	if !regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`).MatchString(name) {
		return "", fmt.Errorf("choose a simple directory name")
	}
	if _, err := os.Lstat("project.toml"); !os.IsNotExist(err) {
		return "", fmt.Errorf("create the example outside an existing project")
	}
	dest, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	files, err := fs.Sub(examples, "src/harness_builder/examples/tickets")
	if err != nil {
		return "", err
	}
	if err = os.Mkdir(dest, 0700); err != nil {
		return "", err
	}
	if example == "tickets-native" {
		for _, item := range []string{"answers", "tickets", "notes"} {
			sub, err := fs.Sub(files, item)
			if err != nil {
				return "", err
			}
			if err = os.CopyFS(filepath.Join(dest, item), sub); err != nil {
				return "", err
			}
		}
		for _, item := range []string{"prompt.txt", "wrong.json"} {
			raw, err := fs.ReadFile(files, item)
			if err != nil {
				return "", err
			}
			if err = os.WriteFile(filepath.Join(dest, item), raw, 0600); err != nil {
				return "", err
			}
		}
		files, err = fs.Sub(examples, "src/harness_builder/examples/tickets-native")
		if err != nil {
			return "", err
		}
	}
	return dest, os.CopyFS(dest, files)
}

func progress(args []string) (map[string]any, string, error) {
	const usage = "use events ID [--from N] [--limit 1..1000]"
	if len(args) == 0 {
		return nil, "", fmt.Errorf(usage)
	}
	flags := flag.NewFlagSet("events", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	from := flags.Int("from", 0, "first sequence number")
	limit := flags.Int("limit", 100, "maximum page size")
	if flags.Parse(args[1:]) != nil || flags.NArg() != 0 || *from < 0 || *limit < 1 || *limit > 1000 {
		return nil, "", fmt.Errorf(usage)
	}
	h, err := readHistory(args[0], *from, *limit)
	if err != nil {
		return nil, "", err
	}
	next := *from + len(h.Events)
	data := map[string]any{"stage": "events", "ready": true, "issues": []string{}, "next_action": "results", "experiment": args[0], "events": h.Events, "next_seq": next, "has_more": next < h.Count}
	if next < h.Count {
		data["next_action"] = "events"
	}
	var text strings.Builder
	for _, e := range h.Events {
		fmt.Fprintf(&text, "%d  %s  %s\n", e.Seq, e.Time, e.Kind)
	}
	fmt.Fprintf(&text, "Next sequence: %d", next)
	return data, text.String(), nil
}

func run(args []string) error {
	if code, handled := productCLI(args); handled {
		if code != 0 {
			os.Exit(code)
		}
		return nil
	}
	if len(args) == 1 && args[0] == "_paired-layout" {
		if _, intake := os.LookupEnv("HB_INTAKE_DEADLINE"); intake {
			return fmt.Errorf("staging unavailable during intake")
		}
		return project.LayoutControl(os.Stdin, os.Stdout)
	}
	if len(args) == 1 && (args[0] == "_read-qualification" || args[0] == "_qualify-session") {
		if _, intake := os.LookupEnv("HB_INTAKE_DEADLINE"); intake {
			return fmt.Errorf("qualification unavailable during intake")
		}
		if args[0] == "_qualify-session" {
			return qualification.RunControl(os.Stdin, os.Stdout)
		}
		return qualification.Control(os.Stdin, os.Stdout)
	}
	if len(args) == 1 && args[0] == "_workflow" {
		if _, intake := os.LookupEnv("HB_INTAKE_DEADLINE"); intake {
			return fmt.Errorf("workflow unavailable during intake")
		}
		return workflow.Control(os.Stdin, os.Stdout)
	}
	if len(args) == 1 && args[0] == "_ledger" {
		if _, intake := os.LookupEnv("HB_INTAKE_DEADLINE"); intake {
			return fmt.Errorf("ledger unavailable during intake")
		}
		return ledger.Control(os.Stdin, os.Stdout)
	}
	if len(args) == 1 && args[0] == "_verify-approval" {
		return identity.Verify(os.Stdin, os.Stdout)
	}
	if len(args) == 1 && args[0] == "_developer" {
		return portable.Develop()
	}
	if len(args) == 1 && args[0] == "_research-worker" {
		return portable.ResearchWorker()
	}
	if len(args) == 2 && args[0] == "_solver" {
		return portable.Solve(args[1], os.Stdin)
	}
	if len(args) == 1 && args[0] == "_gateway" {
		return gateway.Control(os.Stdin, os.Stdout)
	}
	python := distribution.Python()
	cmd := args
	machine := len(cmd) > 0 && cmd[0] == "--json"
	if machine {
		cmd = cmd[1:]
	}
	given := ""
	if len(cmd) > 1 && cmd[0] == "--site" {
		given = cmd[1]
		cmd = cmd[2:]
	}
	if code, handled := tasksCLI(cmd, given, machine); handled {
		if code != 0 {
			os.Exit(code)
		}
		return nil
	}
	output := func(data map[string]any, text string) error {
		if machine {
			data["schema_version"] = 1
			return json.NewEncoder(os.Stdout).Encode(data)
		}
		_, err := fmt.Println(text)
		return err
	}
	_, intake := os.LookupEnv("HB_INTAKE_DEADLINE")
	if len(cmd) > 0 && cmd[0] == "events" {
		if intake {
			return fmt.Errorf("events unavailable during intake")
		}
		data, text, err := progress(cmd[1:])
		if err != nil {
			return err
		}
		return output(data, text)
	}
	if (!intake || standalone()) && len(cmd) == 2 && cmd[0] == "results" && cmd[1] == "--list" {
		rows, err := listExperiments()
		if err != nil {
			return err
		}
		lines := []string{}
		for _, row := range rows {
			lines = append(lines, fmt.Sprintf("%s  %s  %s", row.ID, row.Stage, row.Deadline))
		}
		if len(lines) == 0 {
			lines = append(lines, "No optimize experiments yet.")
		}
		return output(map[string]any{"stage": "results", "ready": true, "issues": []string{}, "next_action": "results", "experiments": rows}, strings.Join(lines, "\n"))
	}
	if len(cmd) == 1 {
		switch cmd[0] {
		case "--version", "-V":
			return output(map[string]any{"version": version}, "hb-host "+version)
		case "--help", "-h", "help":
			return output(map[string]any{"help": help}, help)
		case "system":
			kernel, _ := os.ReadFile("/proc/sys/kernel/osrelease")
			release := strings.TrimSpace(string(kernel))
			data := map[string]any{"stage": "system", "version": version, "arch": runtime.GOARCH,
				"os": runtime.GOOS, "kernel": release, "runtime": "", "runtime_present": false,
				"isolation": false, "backend": "trusted-native", "glibc_target": "2.17"}
			return output(data, fmt.Sprintf("%s/%s %s | glibc target 2.17 | no isolation\nStandalone Go host", runtime.GOOS, runtime.GOARCH, release))
		}
	}
	if (len(cmd) == 2 && !strings.HasPrefix(cmd[1], "-") || len(cmd) == 4 && cmd[2] == "--example" && (cmd[3] == "tickets" || cmd[3] == "tickets-native")) && cmd[0] == "new" {
		example := "tickets"
		if len(cmd) == 4 {
			example = cmd[3]
		}
		dir, err := createExample(cmd[1], example)
		if err != nil {
			return err
		}
		next := []string{"hb-host", "connect"}
		if example == "tickets-native" {
			next = append(next, "--agent", "portable")
		}
		return output(map[string]any{"stage": "new", "created": true, "cwd": dir, "ready": false, "issues": []string{}, "next_action": "connect", "next_command": next}, "Created "+dir+". Next: cd "+cmd[1]+" && hb-host prepare --local --apply")
	}
	_ = python
	return fmt.Errorf("unknown command or unsupported project configuration; see hb-host --help")
}

func main() {
	if len(os.Args) == 3 && os.Args[1] == "_solver-probe" {
		os.Exit(experiment.SolverProbeChild(os.Args[2]))
	}
	if code, handled := bridgeCLI(os.Args[1:]); handled {
		os.Exit(code)
	}
	if len(os.Args) == 2 && os.Args[1] == "_benchmark-solver" {
		if err := experiment.RunBenchmarkPortableSolver(); err != nil {
			fmt.Fprintln(os.Stderr, "hb-host:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if code, handled := hbMain(); handled {
		os.Exit(code)
	}
	// The reference CLI emits both orders. Normalize before intake checks.
	if len(os.Args) >= 5 && os.Args[1] == "--site" && os.Args[3] == "--json" {
		os.Args[1], os.Args[2], os.Args[3] = "--json", "--site", os.Args[2]
	}
	if _, limited := os.LookupEnv("HB_INTAKE_DEADLINE"); limited && standalone() {
		if code := guardIntake(os.Args[1:]); code != 0 {
			os.Exit(code)
		}
	}
	if standalone() {
		if code, handled := benchCLI(os.Args[1:]); handled {
			os.Exit(code)
		}
		if code, handled := compareCLI(os.Args[1:]); handled {
			os.Exit(code)
		}
		if code, handled := experienceCLI(os.Args[1:]); handled {
			os.Exit(code)
		}
		if code, handled := assetsCommandsCLI(os.Args[1:]); handled {
			os.Exit(code)
		}
	}
	if code, handled := standaloneCLI(os.Args[1:]); handled {
		os.Exit(code)
	}
	{
		extArgs := os.Args[1:]
		extJSON := false
		extSite := ""
		for len(extArgs) > 0 {
			switch {
			case extArgs[0] == "--json":
				extJSON = true
				extArgs = extArgs[1:]
			case extArgs[0] == "--site" && len(extArgs) > 1:
				extSite = extArgs[1]
				extArgs = extArgs[2:]
			case strings.HasPrefix(extArgs[0], "--site="):
				extSite = strings.TrimPrefix(extArgs[0], "--site=")
				extArgs = extArgs[1:]
			default:
				goto runConnectExt
			}
		}
	runConnectExt:
		if code, handled := connectExtendedCLI(extArgs, extSite, extJSON); handled {
			os.Exit(code)
		}
	}
	if code, handled := connectCLI(os.Args[1:]); handled {
		os.Exit(code)
	}
	if opts, args, ok := prepareArgs(os.Args[1:]); ok {
		os.Exit(prepareCLI(opts, args, slices.Contains(os.Args[1:], "--json")))
	}
	{
		pArgs := os.Args[1:]
		pJSON := false
		if len(pArgs) > 0 && pArgs[0] == "--json" {
			pJSON = true
			pArgs = pArgs[1:]
		}
		if code, handled := productInstallCLI(pArgs, pJSON); handled {
			os.Exit(code)
		}
		if code, handled := legacyCLI(pArgs, pJSON); handled {
			os.Exit(code)
		}
	}
	if len(os.Args) >= 3 && os.Args[1] == "_worker" {
		code, err := worker.Run(os.Args[2:])
		if err != nil {
			fmt.Fprintln(os.Stderr, "hb-host:", err)
			os.Exit(1)
		}
		os.Exit(code)
	}
	if err := run(os.Args[1:]); err != nil {
		if len(os.Args) > 1 && os.Args[1] == "--json" {
			stage := "native"
			if len(os.Args) > 2 && (os.Args[2] == "events" || os.Args[2] == "results") {
				stage = os.Args[2]
			}
			issue := map[string]any{"code": "REQUEST_REFUSED", "path": stage, "message": err.Error(), "requires_user": false}
			json.NewEncoder(os.Stdout).Encode(map[string]any{"schema_version": 1, "stage": stage, "ready": false, "issues": []any{issue}, "next_action": "resolve_issues"})
		} else {
			fmt.Fprintln(os.Stderr, "hb-host:", err)
		}
		os.Exit(1)
	}
}

func connectCLI(args []string) (int, bool) {
	if len(args) == 0 || args[0] != "--json" {
		return 0, false
	}
	args = args[1:]
	given := ""
	if len(args) >= 2 && args[0] == "--site" {
		given = args[1]
		args = args[2:]
	}
	if len(args) == 0 || args[0] != "connect" {
		return 0, false
	}
	single := standalone()
	end, err := window.Intake()
	portable := slices.Equal(args, []string{"connect", "--agent", "portable"})
	preview := portable || single && !slices.Contains(args, "--check") && !slices.Contains(args, "--apply")
	if !single && (end != 0 || err != nil || !preview && !(len(args) == 2 && (args[1] == "--check" || args[1] == "--apply"))) {
		return 0, false
	}
	var apply bool
	if err == nil && !preview {
		apply, end, err = connectOptions(args[1:], end)
	}
	var root string
	if err == nil {
		root, err = os.Getwd()
	}
	var result project.Object
	if err == nil && preview {
		var options project.Discovery
		options, err = discoveryOptions(args[1:])
		if err == nil {
			result, err = project.Discover(root, given, options)
			if err == nil && result == nil && single && len(args) == 1 {
				result, err = project.DiscoverPackage(root, given)
			}
		}
	} else if err == nil {
		if terminalInput() {
			err = fmt.Errorf("Pass the confirmed draft as a JSON object on stdin.")
		} else {
			ctx, cancel := window.Bound(context.Background(), end)
			defer cancel()
			if single {
				result, _, err = project.ConnectUntil(ctx, root, given, os.Stdin, apply, end)
			} else {
				result, _, err = project.Connect(root, given, os.Stdin, apply)
			}
			if err == nil && result == nil {
				err = errors.New("unsupported draft configuration; check project.toml fields against hb-host guide")
			}
		}
	}
	if errors.Is(err, context.DeadlineExceeded) || (!apply && window.Expired(end)) {
		return deadlineFailure(true, "connect"), true
	}
	if err == nil && result == nil {
		return 0, false
	}
	if err != nil {
		code, action := "REQUEST_REFUSED", "resolve_issues"
		if tag, _, ok := strings.Cut(err.Error(), ":"); ok && regexp.MustCompile(`^[A-Z][A-Z_0-9]+$`).MatchString(tag) {
			code = tag
		}
		if code == "PROJECT_EXISTS" {
			action = "plan"
		}
		result = project.Object{"stage": "connect", "ready": false, "next_action": action, "issues": []project.Object{{"code": code, "path": "connect", "message": err.Error(), "requires_user": action == "plan"}}}
	}
	result["schema_version"] = 1
	if json.NewEncoder(os.Stdout).Encode(result) != nil || len(result["issues"].([]project.Object)) != 0 {
		return 1, true
	}
	return 0, true
}
