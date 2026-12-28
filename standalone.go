package main

import (
	"bufio"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"harness-builder/internal/distribution"
	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/qualification"
	"harness-builder/internal/window"
)

//go:embed src/harness_builder/methods/*/*.md src/harness_builder/methods/*/method.toml
var methods embed.FS

func resolveStatic(given string) (*plan.Plan, error) {
	root, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	p, method, err := staticProject(root, given)
	if err != nil {
		return nil, err
	}
	return plan.ResolveDraft(p, method)
}

func staticProject(root, given string) (*project.Project, plan.Object, error) {
	p, err := project.Load(root, given)
	if err != nil {
		return nil, nil, err
	}
	if p == nil {
		return nil, nil, errors.New("unsupported project configuration; see hb-host guide")
	}
	method, err := packagedMethod(p.Developer.Method)
	return p, method, err
}

func packagedMethod(name string) (plan.Object, error) {
	resources, err := fs.Sub(methods, "src/harness_builder/methods/"+name)
	if err != nil {
		return nil, err
	}
	return plan.LoadMethod(resources, name)
}

type staticOptions struct {
	test, foreground, background     bool
	only, total, dev, accept, resume string
	assets                           plan.AssetOptions
	// target is the last workflow stage this invocation may reach. Approval
	// IDs are scoped to it, so a narrower approval never authorizes more.
	target string
}

var stages = []string{"baseline", "develop", "deliver"}

// goArgs maps the unattended `go` spelling onto optimize. It stays in the
// foreground unless --detach is given, as the original command did.
func goArgs(args []string) ([]string, error) {
	out := []string{"optimize"}
	detach := false
	for _, arg := range args[1:] {
		key, _, _ := strings.Cut(arg, "=")
		switch key {
		case "--detach":
			if detach || arg != key {
				return nil, errors.New("Use go [--until STAGE] [--detach] [--accept-plan ID] or go --resume NUMBER.")
			}
			detach = true
			continue
		case "--foreground":
			return nil, errors.New("go runs in the foreground already; use --detach to run in the background.")
		case "--sandbox":
			return nil, errors.New("Native runs have no container sandbox; omit --sandbox.")
		case "--materials":
			return nil, errors.New("Declare materials in project.toml [materials] paths; they are frozen with the plan.")
		}
		out = append(out, arg)
	}
	if !detach {
		out = append(out, "--foreground")
	}
	return out, nil
}

func parseStatic(args []string) (staticOptions, error) {
	var opts staticOptions
	usage := errors.New("Use plan [--test | --test-one TASK].")
	if args[0] == "plan" {
		switch {
		case len(args) == 1:
		case slices.Equal(args, []string{"plan", "--test"}):
			opts.test = true
		case len(args) == 3 && args[1] == "--test-one" && args[2] != "" && !strings.HasPrefix(args[2], "-"):
			opts.only = args[2]
		default:
			return opts, usage
		}
		opts.target = "deliver"
		return opts, nil
	}
	usage = errors.New("Use optimize [--test] [--time-limit 30m] [--development-time 10m] [--until baseline|develop|deliver] [--researcher rN|DIR] [--experience eN|DIR] [--skills DIR] [--memory-pack FILE] [--accept-plan ID] [--foreground] or optimize --resume NUMBER [--until STAGE].")
	values := map[string]*string{
		"--time-limit":       &opts.total,
		"--development-time": &opts.dev,
		"--accept-plan":      &opts.accept,
		"--resume":           &opts.resume,
		"--until":            &opts.target,
		"--researcher":       &opts.assets.Researcher,
		"--memory-pack":      &opts.assets.MemoryPack,
	}
	multiValues := map[string]*[]string{
		"--experience": &opts.assets.Experience,
		"--skills":     &opts.assets.Skills,
	}
	for i := 1; i < len(args); i++ {
		if args[i] == "--foreground" && !opts.foreground {
			opts.foreground = true
			continue
		}
		if args[i] == "--test" && !opts.test {
			opts.test = true
			continue
		}
		key, value, inline := strings.Cut(args[i], "=")
		dest := values[key]
		multi := multiValues[key]
		if (dest == nil && multi == nil) || (dest != nil && *dest != "") {
			return opts, usage
		}
		if !inline {
			i++
			if i >= len(args) {
				return opts, usage
			}
			value = args[i]
		}
		if value == "" || strings.HasPrefix(value, "-") {
			return opts, usage
		}
		if multi != nil {
			*multi = append(*multi, value)
		} else {
			*dest = value
		}
	}
	if opts.target == "" {
		opts.target = "deliver"
	}
	if !slices.Contains(stages, opts.target) {
		return opts, usage
	}
	return opts, nil
}

// scopeCommand appends the stage to a suggested command so that the next
// preview shows the same scoped approval ID.
func scopeCommand(cmd any, target string) any {
	list, ok := cmd.([]string)
	if !ok || target == "deliver" {
		return cmd
	}
	return append(slices.Clip(list), "--until", target)
}

func standaloneResults(args []string, jsonMode bool) (int, bool) {
	if slices.Equal(args, []string{"results", "--list"}) {
		return 0, false
	}
	root, err := os.Getwd()
	if err != nil {
		return 1, true
	}
	id := ""
	state := ""
	if len(args) > 2 || len(args) == 2 && !experimentID.MatchString(args[1]) {
		err = errors.New("expected a six-digit experiment ID")
	} else if len(args) == 2 {
		id = args[1]
		state = experiment.StatePath(root, id)
	} else {
		id, state, err = experiment.LatestState(root)
	}
	if err == nil && state == "" {
		if jsonMode {
			json.NewEncoder(os.Stdout).Encode(plan.Object{"schema_version": 1, "stage": "not_started", "next_action": "plan", "ready": true, "issues": []any{}})
		} else {
			fmt.Println("Not started. Preview with hb-host plan.")
		}
		return 0, true
	}
	if err != nil {
		if jsonMode {
			_ = json.NewEncoder(os.Stdout).Encode(plan.Object{"schema_version": 1, "stage": "results", "ready": false, "issues": []plan.Object{plan.Issue("NO_EXPERIMENT", "results", err.Error())}, "next_action": "optimize"})
		} else {
			fmt.Fprintln(os.Stderr, "hb-host:", err)
		}
		return 1, true
	}
	var result plan.Object
	if err = directories(".hb", experimentsDir, filepath.Dir(state), state); err == nil {
		var busy bool
		if busy, err = running(state); err == nil {
			if args[0] == "status" {
				result, err = experiment.Status(state, busy)
				if err == nil {
					result["in_use"], result["go"] = nil, nil
					if busy {
						for key, name := range map[string]string{"in_use": "busy.lock", "go": "go.lock"} {
							if file, e := regular(filepath.Join(state, name)); e == nil {
								var holder struct {
									PID  int    `json:"pid"`
									What string `json:"what"`
								}
								if json.NewDecoder(file).Decode(&holder) == nil && holder.PID > 0 {
									result[key] = holder
								}
								file.Close()
							}
						}
					}
				}
			} else {
				result, err = experiment.Results(state, busy)
			}
		}
	}
	if err != nil {
		if jsonMode {
			_ = json.NewEncoder(os.Stdout).Encode(plan.Object{"schema_version": 1, "stage": "results", "ready": false, "experiment": id, "issues": []plan.Object{plan.Issue("HISTORY_INVALID", "results", err.Error())}, "next_action": "review_history"})
		} else {
			fmt.Fprintln(os.Stderr, "hb-host:", err)
		}
		return 1, true
	}
	if _, ok := result["ready"]; !ok {
		result["ready"] = true
	}
	result["issues"] = []plan.Object{}
	if jsonMode {
		_ = json.NewEncoder(os.Stdout).Encode(result)
	} else {
		printResults(id, result)
	}
	return 0, true
}

func standalone() bool {
	return distribution.Python() == ""
}

func standaloneCLI(args []string) (int, bool) {
	return runStandalone(args, bufio.NewReader(os.Stdin), false, nil)
}

func runStandalone(args []string, reader *bufio.Reader, prepareOnly bool, approved *plan.Plan) (int, bool) {
	background := len(args) > 0 && args[0] == "_background"
	if background {
		args = args[1:]
	}
	jsonMode := len(args) > 0 && args[0] == "--json"
	if jsonMode {
		args = args[1:]
	}
	given := ""
	if len(args) > 1 && args[0] == "--site" {
		given = args[1]
		args = args[2:]
	}
	if !background && !prepareOnly && standalone() {
		if code, handled := examServerCLI(args, given, jsonMode); handled {
			return code, true
		}
		if code, handled := examCLI(args, given, jsonMode); handled {
			return code, true
		}
		if len(args) > 0 && args[0] == "doctor" {
			return doctorCLI(args, given, jsonMode)
		}
		if code, handled := viewCLI(args, jsonMode); handled {
			return code, true
		}
		if len(args) > 0 && args[0] == "archive-baseline" {
			if len(args) != 2 || !experimentID.MatchString(args[1]) {
				return studyUsage(jsonMode, "Use archive-baseline NUMBER."), true
			}
			root, err := os.Getwd()
			var result plan.Object
			if err == nil {
				result, err = experiment.ArchiveBaseline(root, args[1])
			}
			if err != nil {
				if jsonMode {
					json.NewEncoder(os.Stdout).Encode(plan.Object{"stage": "archive-baseline", "ready": false, "issues": []plan.Object{plan.Issue("BASELINE_INVALID", "baseline", err.Error())}})
				} else {
					fmt.Fprintln(os.Stderr, "hb-host:", err)
				}
				return 1, true
			}
			if jsonMode {
				json.NewEncoder(os.Stdout).Encode(result)
			} else {
				fmt.Printf("%s\nReview the archive, then set [evaluation] baseline_sha256 = %q\n", result["directory"], result["baseline_sha256"])
			}
			return 0, true
		}
		if code, handled := studyCLI(args, given, jsonMode); handled {
			return code, true
		}
	}
	if len(args) > 0 && args[0] == "go" && !background && standalone() {
		mapped, err := goArgs(args)
		if err != nil {
			if jsonMode {
				json.NewEncoder(os.Stdout).Encode(plan.Object{"schema_version": 1, "stage": "go", "ready": false, "next_action": "resolve_issues", "issues": []plan.Object{plan.Issue("USAGE_ERROR", "go", err.Error())}})
			} else {
				fmt.Fprintln(os.Stderr, "hb-host:", err)
			}
			return 2, true
		}
		args = mapped
	}
	if len(args) == 0 || !slices.Contains([]string{"init", "tasks", "start", "guide", "plan", "try", "optimize", "results", "status", "stop", "report", "verify", "export", "archive"}, args[0]) {
		return 0, false
	}
	// A bundled project must keep the engine identity used by its approval and
	// its later optimization. Never issue an interchangeable authorization.
	if !standalone() {
		return 0, false
	}
	if !background && args[0] == "init" {
		return initCLI(args[1:], given, jsonMode), true
	}
	if !background && args[0] == "tasks" {
		if len(args) < 2 || args[1] != "new" {
			return 0, false
		}
		return newCaseCLI(args[2:], jsonMode), true
	}
	if !background && (args[0] == "start" || args[0] == "guide") {
		return startCLI(args, given, jsonMode), true
	}
	problem := func(code, message string, status int) (int, bool) {
		if jsonMode {
			json.NewEncoder(os.Stdout).Encode(plan.Object{"schema_version": 1, "stage": "evaluation", "ready": false, "launch_ready": false, "plan_id": nil, "evaluation_id": nil, "next_action": "resolve_issues", "issues": []plan.Object{plan.Issue(code, "project", message)}})
		} else {
			fmt.Fprintln(os.Stderr, "hb-host:", message)
		}
		return status, true
	}
	if args[0] == "try" && !background {
		return trialCLI(args[1:], given, jsonMode), true
	}
	if args[0] == "stop" && !background {
		if len(args) > 2 || len(args) == 2 && !experimentID.MatchString(args[1]) {
			return problem("USAGE_ERROR", "Use stop [NUMBER].", 2)
		}
		root, err := os.Getwd()
		if err != nil {
			return problem("CONFIG_INVALID", err.Error(), 1)
		}
		var id, state string
		if len(args) == 2 {
			id = args[1]
			state = experiment.StatePath(root, id)
		} else {
			id, state, err = experiment.LatestState(root)
		}
		if err != nil || state == "" {
			return problem("NO_EXPERIMENT", "No experiment available.", 1)
		}
		pid, err := experiment.RequestStop(state)
		if err != nil {
			return problem("REQUEST_REFUSED", err.Error(), 1)
		}
		if jsonMode {
			json.NewEncoder(os.Stdout).Encode(plan.Object{"stage": "stop", "schema_version": 1, "ready": true, "issues": []any{}, "experiment": id, "pid": pid, "next_action": "status"})
		} else {
			fmt.Printf("Asked go (process %d) to stop; runs under way finish first.\n", pid)
		}
		return 0, true
	}
	if args[0] == "results" || args[0] == "status" {
		return standaloneResults(args, jsonMode)
	}
	if args[0] == "archive" {
		dest, number, withArtifacts := "", "", false
		for i := 1; i < len(args); i++ {
			arg := args[i]
			switch {
			case arg == "--experiment":
				if number != "" || i+1 >= len(args) || !experimentID.MatchString(args[i+1]) {
					return problem("USAGE_ERROR", "Use archive DIR [--experiment NUMBER] [--with-artifacts].", 2)
				}
				number = args[i+1]
				i++
			case arg == "--with-artifacts":
				if withArtifacts {
					return problem("USAGE_ERROR", "Use archive DIR [--experiment NUMBER] [--with-artifacts].", 2)
				}
				withArtifacts = true
			case arg == "" || strings.HasPrefix(arg, "-"):
				return problem("USAGE_ERROR", "Use archive DIR [--experiment NUMBER] [--with-artifacts].", 2)
			default:
				if dest != "" {
					return problem("USAGE_ERROR", "Use archive DIR [--experiment NUMBER] [--with-artifacts].", 2)
				}
				dest = arg
			}
		}
		if dest == "" {
			return problem("USAGE_ERROR", "Use archive DIR [--experiment NUMBER] [--with-artifacts].", 2)
		}
		root, err := os.Getwd()
		if err != nil {
			return problem("CONFIG_INVALID", err.Error(), 1)
		}
		var state string
		if number != "" {
			state = experiment.StatePath(root, number)
		} else {
			_, state, err = experiment.LatestState(root)
		}
		if err != nil || state == "" {
			return problem("NO_EXPERIMENT", "No experiment available.", 1)
		}
		row, err := experiment.Archive(state, dest, withArtifacts)
		if err != nil {
			return problem("ARCHIVE_REFUSED", err.Error(), 1)
		}
		if jsonMode {
			json.NewEncoder(os.Stdout).Encode(row)
		} else {
			fmt.Printf("Archived %v to %s\n", row["experiment"], row["export"])
		}
		return 0, true
	}
	if args[0] == "export" || args[0] == "report" || args[0] == "verify" {
		pos := 1
		if args[0] == "export" {
			if len(args) < 2 || args[1] == "" || strings.HasPrefix(args[1], "-") {
				return problem("USAGE_ERROR", "Use export DIR [--experiment NUMBER].", 2)
			}
			pos++
		}
		if len(args) != pos && (len(args) != pos+2 || args[pos] != "--experiment" || !experimentID.MatchString(args[pos+1])) {
			return problem("USAGE_ERROR", "Expected [--experiment NUMBER].", 2)
		}
		root, err := os.Getwd()
		if err != nil {
			return problem("CONFIG_INVALID", err.Error(), 1)
		}
		var state string
		if len(args) > pos {
			state = experiment.StatePath(root, args[pos+1])
		} else {
			_, state, err = experiment.LatestState(root)
		}
		if err != nil || state == "" {
			return problem("NO_EXPERIMENT", "No experiment available.", 1)
		}
		if args[0] == "verify" {
			problems, err := experiment.Verify(state)
			if err != nil {
				return problem("HISTORY_INVALID", err.Error(), 1)
			}
			status := 0
			for name, items := range problems {
				for _, msg := range items.([]string) {
					status = 1
					if !jsonMode {
						fmt.Fprintln(os.Stderr, name+":", msg)
					}
				}
			}
			if jsonMode {
				json.NewEncoder(os.Stdout).Encode(problems)
			} else if status == 0 {
				fmt.Println("Verified experiment history, materials and versions.")
			}
			return status, true
		}
		if args[0] == "report" {
			paths, err := experiment.WriteReport(state)
			if err != nil {
				return problem("REPORT_FAILED", err.Error(), 1)
			}
			if jsonMode {
				json.NewEncoder(os.Stdout).Encode(paths)
			} else {
				raw, err := os.ReadFile(paths["text"].(string))
				if err != nil {
					return problem("REPORT_FAILED", err.Error(), 1)
				}
				fmt.Print(string(raw))
				fmt.Fprintln(os.Stderr, "Written to", paths["text"], "and", paths["json"])
			}
			return 0, true
		}
		row, err := experiment.Export(state, args[1])
		if err != nil {
			return problem("EXPORT_REFUSED", err.Error(), 1)
		}
		if jsonMode {
			json.NewEncoder(os.Stdout).Encode(row)
		} else {
			fmt.Println("Exported", row["version"], "to", row["export"])
		}
		return 0, true
	}
	// Only allow --exam when the project configures an independent exam domain.
	if slices.Contains(args, "--exam") {
		if p, err := resolveStatic(given); err != nil || !p.Project.RemoteExam() {
			return problem("CONFIG_INVALID", "Blind exams require an isolated backend; trusted-native cannot run exams.", 1)
		}
		// Strip --exam for parseStatic and record target="exam" on the options.
		filtered := make([]string, 0, len(args))
		for _, a := range args {
			if a != "--exam" {
				filtered = append(filtered, a)
			}
		}
		args = filtered
		opts, err := parseStatic(args)
		if err != nil {
			return problem("USAGE_ERROR", err.Error(), 2)
		}
		if opts.target != "deliver" {
			return problem("USAGE_ERROR", "Use either --exam or --until STAGE, not both.", 2)
		}
		opts.target = "exam"
		return runStaticExam(args, given, jsonMode, background, prepareOnly, approved, reader, opts, problem)
	}
	opts, err := parseStatic(args)
	opts.background = background
	if background && (!jsonMode || opts.accept == "" || !opts.foreground) {
		return problem("USAGE_ERROR", "Invalid background launch.", 2)
	}
	if err != nil {
		return problem("USAGE_ERROR", err.Error(), 2)
	}
	optimize := args[0] == "optimize"
	if opts.resume != "" && (opts.total != "" || opts.dev != "" || !opts.assets.Empty()) {
		return problem("CONFIG_INVALID", "Resume keeps the original budget and frozen inputs. Omit new limits or asset flags, or start a new experiment.", 1)
	}
	var saved *experiment.Session
	p, err := resolveStatic(given)
	if err != nil && !optimize && opts.only == "" && !strings.HasPrefix(err.Error(), "EXAM_EXPOSED:") {
		if root, e := os.Getwd(); e == nil {
			if draft, e := project.DraftIssues(root, given); e == nil && draft != nil {
				printDraft(draft, jsonMode)
				return 1, true
			}
		}
	}
	if err == nil && approved != nil && (p.ID != approved.ID || p.Project.Station.Digest != approved.Project.Station.Digest) {
		return problem("PLAN_CHANGED", "Project changed after confirmation. Review the plan again.", 1)
	}
	if err == nil && opts.resume != "" {
		saved, err = experiment.Resume(p, opts.resume)
	} else if err == nil && optimize {
		if !opts.assets.Empty() {
			err = p.BindAssets(opts.assets)
		}
		if err == nil {
			err = p.Configure(opts.total, opts.dev)
		}
	}
	if err != nil {
		return problem(errorCode(err), err.Error(), 1)
	}
	// The approval shown for a narrower stage differs from the full plan ID.
	// Neither one can be presented for another scope.
	approval, err := experiment.ApprovalID(p, opts.target)
	if err != nil {
		return problem("USAGE_ERROR", err.Error(), 2)
	}
	if opts.accept != "" && opts.accept != approval {
		return problem("PLAN_CHANGED", "Preview optimize again for this scope; do not reuse an earlier approval.", 1)
	}
	var sample plan.Object
	interactive := optimize && !jsonMode && opts.accept == "" && terminalInput()
	if interactive && saved == nil && !opts.test && p.Session.Read().Reason != "" {
		opts.test, err = confirm(reader, "Validate the fixed scorer first (no model calls)?", 0)
		if err != nil {
			return problem("STOPPED", "Interrupted. No experiment started.", 130)
		}
	}
	only := opts.only
	if !optimize && (opts.test || only != "") && window.Expired(p.Project.Deadline) {
		return deadlineFailure(jsonMode, "plan"), true
	}
	if only != "" || (opts.test && saved == nil && opts.accept == "" && (!optimize || p.Session.Read().Reason != "")) {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		sample, err = p.Qualify(ctx, only, func(i int, id string) {
			if !jsonMode {
				total := len(p.Session.Order)
				if only != "" {
					i, total = 1, 1
				}
				fmt.Fprintf(os.Stderr, "Validating %d/%d %s (no model calls)\n", i, total, id)
			}
		})
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return deadlineFailure(jsonMode, "plan"), true
			}
			if errors.Is(err, context.Canceled) {
				return problem("VALIDATION_INTERRUPTED", "Validation interrupted. Check the remaining time before retrying.", 130)
			}
			if errors.Is(err, qualification.ErrBusy) {
				return problem("BUSY", err.Error(), 1)
			}
			if p.Project.IsBenchmark() {
				return problem(errorCode(err), err.Error(), 1)
			}
			return problem("CONFIG_INVALID", err.Error(), 1)
		}
	}
	var result plan.Object
	var code int
	if optimize {
		if saved == nil {
			if err = p.CheckNumber(); err != nil {
				return problem("PLAN_CHANGED", err.Error(), 1)
			}
		}
		result, code = p.Optimization(given, opts.total, opts.dev, opts.target)
		if saved != nil {
			result["resume_until"] = saved.Deadline.UTC().Format("2006-01-02T15:04:05-07:00")
			cmd := []string{"hb-host"}
			if given != "" {
				cmd = append(cmd, "--site", given)
			}
			result["next_command"] = append(cmd, "optimize", "--resume", opts.resume)
		}
		result["target"], result["plan_id"] = opts.target, approval
		result["next_command"] = scopeCommand(result["next_command"], opts.target)
		if prepareOnly && result["ready"] == true {
			describeApproval(p, result)
			fmt.Println("Prepared. No experiment started.")
			return 0, true
		}
		if interactive && !prepareOnly && result["launch_ready"] == true {
			describeApproval(p, result)
			var end int64
			if saved != nil {
				end = saved.Deadline.Unix()
			}
			question := "Authorize these model calls and limits, without an exam?"
			if opts.target != "deliver" {
				question = fmt.Sprintf("Authorize these model calls and limits up to %s only, without delivery or an exam?", opts.target)
			}
			approved, err := confirm(reader, question, end)
			if errors.Is(err, context.DeadlineExceeded) {
				return deadlineFailure(false, "optimize"), true
			}
			if err != nil {
				return problem("STOPPED", "Interrupted. No experiment started.", 130)
			}
			if !approved {
				fmt.Println("Not started.")
				return 0, true
			}
			opts.accept = approval
			args = append(args, "--accept-plan", approval)
		}
		if opts.accept != "" && result["launch_ready"] == true {
			payload, status, err := launchStatic(p, saved, opts, args)
			if err != nil {
				if errors.Is(err, experiment.ErrStopped) {
					return problem("STOPPED", err.Error(), status)
				}
				return problem(errorCode(err), err.Error(), 1)
			}
			if payload["detached"] != true && opts.target != "deliver" && status == 0 {
				cmd := []string{"hb-host"}
				if given != "" {
					cmd = append(cmd, "--site", given)
				}
				payload["next_command"] = append(cmd, "optimize", "--resume", p.Experiment["id"].(string))
			}
			if jsonMode {
				if json.NewEncoder(os.Stdout).Encode(payload) != nil {
					return 1, true
				}
			} else if payload["detached"] == true {
				fmt.Printf("Experiment %s started | PID %v | Log: %s\n", p.Experiment["id"], payload["pid"], payload["log"])
			} else {
				printResults(p.Experiment["id"].(string), payload)
				if cmd, ok := payload["next_command"].([]string); ok {
					fmt.Printf("Stopped after %s as authorized. Not delivered. Preview continuing with: %s\n", opts.target, strings.Join(cmd, " "))
				}
			}
			return status, true
		}
	} else {
		result, code = p.Preview(given, sample)
	}
	if !optimize && opts.test && result["ready"] != true {
		code = 1
	}
	if jsonMode {
		if err = json.NewEncoder(os.Stdout).Encode(result); err != nil {
			return 1, true
		}
	} else {
		id := p.ID
		if optimize {
			id = approval
		}
		ruleLabel := p.Project.Evaluation.Rule
		if p.Project.IsBenchmark() {
			if scoring, ok := result["scoring"].(plan.Object); ok {
				ruleLabel, _ = scoring["rule"].(string)
			}
		}
		fmt.Printf("%s\n%s | %d practice, %d reserved | %s\nPlan: %s\n", result["warning"], p.Project.Name, len(p.Project.Tasks.Practice), len(p.Project.ExamTasks()), ruleLabel, id)
		if optimize && opts.target != "deliver" {
			fmt.Printf("Scope: stops after %s; continuing needs a separate approval.\n", opts.target)
		}
		if end, ok := result["deadline"].(string); ok {
			fmt.Println("Project stop time (UTC):", end)
		}
		if saved != nil {
			fmt.Printf("Experiment %s | Resume until: %s (no extra time or requests)\n", opts.resume, result["resume_until"])
		} else if optimize {
			fmt.Printf("Experiment %s | Total after approval: %d s\n", p.Experiment["id"], p.Experiment["seconds"])
		}
		requests := "no request cap"
		if n := p.Project.Developer.Requests; n > 0 {
			requests = fmt.Sprintf("%d requests", n)
		}
		fmt.Printf("Solver: %s | Developer: %s (%s) | Development: %v s, %s | Per run: %g h\n", p.Project.Agent.Model, p.Project.Developer.Model, p.Project.Developer.Method, result["budget"].(plan.Object)["developer"].(plan.Object)["seconds"], requests, p.Project.Agent.HoursPerTask)
		for _, key := range []string{"issues", "launch_issues"} {
			for _, issue := range result[key].([]plan.Object) {
				fmt.Println(issue["message"])
			}
		}
		fmt.Printf("Ready: %t | Next: %s\n", result["ready"], result["next_action"])
	}
	return code, true
}

func errorCode(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "TIME_LIMIT"
	}
	if errors.Is(err, context.Canceled) {
		return "STOPPED"
	}
	tag, _, _ := strings.Cut(err.Error(), ":")
	switch tag {
	case "PYTHON_REQUIRED", "EXAM_EXPOSED", "SPLIT_REQUIRED", "PLAN_CHANGED", "ALREADY_RUNNING", "ALREADY_DELIVERED", "TIME_LIMIT", "MODEL_ENV_REQUIRED", "BUDGET_EXHAUSTED",
		"ADAPTER_INVALID", "CATALOG_INVALID", "CATALOG_GROUP_OVERLAP", "PACK_INVALID", "PACK_TAMPERED", "PROTOCOL_INVALID", "PROTOCOL_CONFLICT", "BENCHMARK_CONFIG", "RUNTIME_CONFIG", "DOCKER_UNAVAILABLE", "SAMPLES_REQUIRED", "PROOF_INVALID",
		"CONFORMANCE_REQUIRED", "CONFORMANCE_MISMATCH", "CONFORMANCE_INFRA_ERROR", "CONFORMANCE_UNVERIFIED":
		return tag
	default:
		return "CONFIG_INVALID"
	}
}
