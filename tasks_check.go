package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/taskbank"
	"harness-builder/internal/taskcheck"
)

// checkArgs are the original `tasks check` arguments.
type checkArgs struct {
	run                   bool
	out, reference, wrong *string
	score                 *string
	names                 []string
	usage                 string
}

// parseCheckArgs follows the original argparse options and refuses repeated
// options instead of silently keeping the last one.
func parseCheckArgs(args []string) checkArgs {
	var c checkArgs
	values := map[string]**string{"--out": &c.out, "--reference": &c.reference, "--score": &c.score, "--wrong": &c.wrong}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		key, value, inline := strings.Cut(arg, "=")
		if target, ok := values[key]; ok {
			if *target != nil {
				c.usage = "argument " + key + ": given more than once"
				return c
			}
			if !inline {
				if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") && key != "--score" {
					c.usage = "argument " + key + ": expected one argument"
					return c
				}
				i++
				value = args[i]
			}
			if value == "" {
				c.usage = "argument " + key + ": expected one argument"
				return c
			}
			v := value
			*target = &v
			continue
		}
		switch {
		case arg == "--run":
			if c.run {
				c.usage = "argument --run: given more than once"
				return c
			}
			c.run = true
		case strings.HasPrefix(arg, "-"):
			c.usage = fmt.Sprintf("unknown flag %s; use tasks check [TASK]... [--run] [--out DIR] [--reference DIR --score N] [--wrong DIR]", arg)
			return c
		default:
			c.names = append(c.names, arg)
		}
	}
	return c
}

func checkProblem(err error, jsonMode bool) int {
	code := "CONFIG_INVALID"
	var refused *taskcheck.ConfigError
	if !errors.As(err, &refused) && strings.Contains(err.Error(), "HB_TRUSTED_NATIVE") {
		code = "REQUEST_REFUSED"
	}
	return tasksError("tasks_check", code, err.Error(), 1, jsonMode, "resolve_issues", nil)
}

func resolveForCheck(root, given string) (*plan.Plan, error) {
	p, err := project.Load(root, given)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, errors.New("project format is not supported by native tasks check --run or setup")
	}
	if err = taskcheck.ContainerOnly(root, p.Tasks.Path); err != nil {
		return nil, err
	}
	method, err := packagedMethod(p.Developer.Method)
	if err != nil {
		return nil, err
	}
	return plan.Resolve(root, given, method)
}

func tasksCheckCLI(args []string, given string, jsonMode bool) int {
	c := parseCheckArgs(args)
	if c.usage != "" {
		return tasksError("tasks_check", "USAGE_ERROR", c.usage, 2, jsonMode, "check_usage", []string{"hb-host", "--help"})
	}
	if c.score != nil {
		if _, err := fmt.Sscanf(*c.score, "%g", new(float64)); err != nil {
			return tasksError("tasks_check", "USAGE_ERROR", fmt.Sprintf("argument --score: invalid float value: '%s'", *c.score), 2, jsonMode, "check_usage", nil)
		}
	}
	if !c.run && (c.out != nil || c.reference != nil || c.score != nil || c.wrong != nil) {
		return tasksError("tasks_check", "USAGE_ERROR", "--out, --reference, --score and --wrong are used with --run", 1, jsonMode, "check_usage", nil)
	}
	root, err := os.Getwd()
	if err != nil {
		return tasksError("tasks_check", "REQUEST_REFUSED", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	report, err := taskbank.CheckProject(root, c.names)
	if err != nil {
		return tasksError("tasks_check", "CONFIG_INVALID", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	// Materials reach the developer: never inside the task check results.
	if p, err := project.Load(root, given); err == nil && p != nil {
		if err = taskcheck.CheckMaterials(p, [][2]string{{"the task check results", filepath.Join(root, "task-check")}}); err != nil {
			return checkProblem(err, jsonMode)
		}
	} else if err != nil && strings.Contains(err.Error(), "task-check") {
		return checkProblem(err, jsonMode)
	}
	if !c.run {
		if jsonMode {
			issues := []project.Object{}
			for _, t := range report.Tasks {
				for _, p := range t.Problems {
					issues = append(issues, plan.Issue("TASK_PROBLEM", t.ID, p))
				}
			}
			_ = json.NewEncoder(os.Stdout).Encode(project.Object{
				"schema_version": 1, "stage": "tasks_check", "ready": report.Bad == 0, "issues": issues,
				"project": report.Project, "mode": report.Mode, "tasks": report.Tasks, "total": report.Total, "bad": report.Bad,
			})
		} else {
			for _, line := range taskbank.CheckLines(report) {
				fmt.Println(line)
			}
		}
		if report.Bad > 0 {
			return 1
		}
		return 0
	}
	return tasksCheckRun(root, given, c, report, jsonMode)
}

func tasksCheckRun(root, given string, c checkArgs, report *taskbank.CheckReport, jsonMode bool) int {
	if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return tasksError("tasks_check", "REQUEST_REFUSED", "Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.", 1, jsonMode, "resolve_issues", nil)
	}
	pl, err := resolveForCheck(root, given)
	if err != nil {
		return checkProblem(err, jsonMode)
	}
	rows := make([]taskcheck.Row, 0, len(report.Tasks))
	width := 0
	for _, t := range report.Tasks {
		rows = append(rows, taskcheck.Row{"id": t.ID, "side": t.Side, "problems": append([]string{}, t.Problems...)})
		width = max(width, len(t.ID))
	}
	opts := taskcheck.Options{Score: c.score}
	for _, pair := range []struct {
		from *string
		to   *string
	}{{c.out, &opts.Out}, {c.reference, &opts.Reference}, {c.wrong, &opts.Wrong}} {
		if pair.from != nil {
			*pair.to = *pair.from
		}
	}
	prepared, err := taskcheck.Prepare(pl, rows, opts)
	if err != nil {
		return checkProblem(err, jsonMode)
	}
	if !jsonMode {
		fmt.Printf("results: %s\n", prepared.Out)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	err = taskcheck.Run(ctx, pl, rows, prepared, func(row taskcheck.Row) {
		if !jsonMode {
			fmt.Println(taskcheck.Line(row, width, prepared.Out))
		}
	})
	if errors.Is(err, context.Canceled) {
		return tasksError("tasks_check", "STOPPED", "Interrupted; partial results in "+prepared.Out, 130, jsonMode, "resolve_issues", nil)
	}
	if err != nil {
		return checkProblem(err, jsonMode)
	}
	bad := 0
	for _, row := range rows {
		if !taskcheck.OK(row) {
			bad++
		}
	}
	if jsonMode {
		issues := []project.Object{}
		for _, row := range rows {
			for _, p := range row["problems"].([]string) {
				issues = append(issues, plan.Issue("TASK_PROBLEM", row["id"].(string), p))
			}
			if row["passed"] == false {
				issues = append(issues, plan.Issue("TASK_CHECK_FAILED", row["id"].(string), fmt.Sprint(row["error"])))
			}
			row["ok"] = taskcheck.OK(row)
		}
		_ = json.NewEncoder(os.Stdout).Encode(project.Object{
			"schema_version": 1, "stage": "tasks_check", "ready": bad == 0, "issues": issues, "results": prepared.Out,
			"summary": filepath.Join(prepared.Out, "summary.json"), "tasks": rows, "total": len(rows), "bad": bad,
		})
	} else {
		fmt.Printf("%d tasks, %d with problems; details in %s\n", len(rows), bad, prepared.Out)
	}
	if bad > 0 {
		return 1
	}
	return 0
}

// experimentBusy names a running optimization of the project, if any.
func experimentBusy(root string) func() (string, error) {
	return func() (string, error) {
		states, err := filepath.Glob(filepath.Join(root, ".hb", "experiments", "*", "state"))
		if err != nil {
			return "", err
		}
		for _, state := range states {
			busy, err := running(state)
			if err != nil {
				return "", err
			}
			if busy {
				return "optimization (" + filepath.Base(filepath.Dir(state)) + ")", nil
			}
		}
		return "", nil
	}
}

// setupCLI builds or rebuilds the project's native scenario directory.
func setupCLI(args []string, given string, jsonMode bool) int {
	if len(args) > 0 {
		msg := "setup takes no arguments; use hb-host [--site FILE] setup"
		if strings.HasPrefix(args[0], "--sandbox") || strings.HasPrefix(args[0], "--pull") {
			msg = args[0] + " is container-only; this build runs tasks natively without Docker"
		}
		return tasksError("setup", "USAGE_ERROR", msg, 2, jsonMode, "check_usage", []string{"hb-host", "--help"})
	}
	root, err := os.Getwd()
	if err != nil {
		return tasksError("setup", "REQUEST_REFUSED", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	pl, err := resolveForCheck(root, given)
	if err != nil {
		return tasksError("setup", "CONFIG_INVALID", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	built, err := taskcheck.Setup(ctx, pl, experimentBusy(root))
	if errors.Is(err, context.Canceled) {
		return tasksError("setup", "STOPPED", "Interrupted; the previous scenario is unchanged.", 130, jsonMode, "resolve_issues", nil)
	}
	if err != nil {
		return tasksError("setup", "CONFIG_INVALID", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	if jsonMode {
		_ = json.NewEncoder(os.Stdout).Encode(project.Object{
			"schema_version": 1, "stage": "setup", "ready": true, "issues": []project.Object{},
			"site": pl.Project.Station.Path, "scenario": built.Scenario, "replaced": built.Replaced,
			"practice": built.Practice, "exam": built.Exam, "next_action": "plan",
		})
		return 0
	}
	how := "new"
	if built.Replaced {
		how = "rebuilt"
	}
	fmt.Printf("site:     %s\nscenario: %s (%s)\nstate:    %s\ntasks:    %d practice, %d exam\nnext:     hb-host plan\n",
		pl.Project.Station.Path, built.Scenario, how, filepath.Join(root, ".hb"), len(built.Practice), len(built.Exam))
	return 0
}
