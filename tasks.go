package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/site"
	"harness-builder/internal/taskbank"
)

var tinyDirName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`)

// tasksCLI handles native task-bank commands, task checks, the retired setup
// command, and the Docker-free tiny example. It returns handled=false for any
// other command (including `tasks new`, handled elsewhere).
func tasksCLI(args []string, given string, jsonMode bool) (int, bool) {
	if len(args) == 0 {
		return 0, false
	}
	switch {
	case len(args) == 2 && args[0] == "tasks" && args[1] == "list":
		return tasksListCLI(given, jsonMode), true
	case len(args) >= 2 && args[0] == "tasks" && args[1] == "check":
		return tasksCheckCLI(args[2:], given, jsonMode), true
	case args[0] == "setup":
		return setupRetiredCLI(jsonMode), true
	case len(args) == 4 && args[0] == "new" && args[2] == "--example" && args[3] == "tiny":
		return newTinyCLI(args[1], jsonMode), true
	default:
		return 0, false
	}
}

func tasksError(stage, code, msg string, exit int, jsonMode bool, nextAction string, nextCmd []string) int {
	if jsonMode {
		row := project.Object{
			"schema_version": 1,
			"stage":          stage,
			"ready":          false,
			"issues":         []project.Object{plan.Issue(code, stage, msg)},
		}
		if nextAction != "" {
			row["next_action"] = nextAction
		}
		if len(nextCmd) > 0 {
			row["next_command"] = nextCmd
		}
		_ = json.NewEncoder(os.Stdout).Encode(row)
	} else {
		fmt.Fprintln(os.Stderr, "hb-host:", msg)
	}
	return exit
}

func resolveBankDir(sitePath, raw string) (string, error) {
	if raw == "~" || strings.HasPrefix(raw, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if raw == "~" {
			raw = home
		} else {
			raw = filepath.Join(home, raw[2:])
		}
	}
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw), nil
	}
	return filepath.Abs(filepath.Join(filepath.Dir(sitePath), raw))
}

func tasksListCLI(given string, jsonMode bool) int {
	root, err := os.Getwd()
	if err != nil {
		return tasksError("tasks_list", "REQUEST_REFUSED", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	sitePath, found, err := site.Find(root, given, false)
	if err != nil {
		return tasksError("tasks_list", "CONFIG_INVALID", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	if !found {
		return tasksError("tasks_list", "SITE_REQUIRED", "Run hb-host prepare --local --apply.", 1, jsonMode, "prepare", []string{"hb-host", "prepare", "--local", "--apply"})
	}
	st, err := site.Load(sitePath)
	if err != nil {
		return tasksError("tasks_list", "CONFIG_INVALID", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	rawBank, ok := st.Raw["task_bank"].(string)
	if !ok || strings.TrimSpace(rawBank) == "" {
		return tasksError("tasks_list", "CONFIG_INVALID", fmt.Sprintf("%s: task_bank is not set", st.Path), 1, jsonMode, "resolve_issues", nil)
	}
	bankDir, err := resolveBankDir(st.Path, rawBank)
	if err != nil {
		return tasksError("tasks_list", "CONFIG_INVALID", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	catalog, err := fs.Sub(tasksets, "src/harness_builder/tasksets")
	if err != nil {
		return tasksError("tasks_list", "REQUEST_REFUSED", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	listing, err := taskbank.ListGroups(catalog, bankDir)
	if err != nil {
		return tasksError("tasks_list", "REQUEST_REFUSED", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	if jsonMode {
		row := project.Object{
			"schema_version": 1,
			"stage":          "tasks_list",
			"ready":          true,
			"issues":         []project.Object{},
			"groups":         listing.Groups,
		}
		if json.NewEncoder(os.Stdout).Encode(row) != nil {
			return 1
		}
		return 0
	}
	for _, g := range listing.Groups {
		fmt.Printf("%s  %d tasks, used by %d project(s)\n", g.ID, g.Tasks, g.Uses)
	}
	return 0
}

func tasksCheckCLI(args []string, given string, jsonMode bool) int {
	run := false
	var taskNames []string
	var runOnlyFlag bool
	for _, arg := range args {
		switch {
		case arg == "--run":
			run = true
		case arg == "--out" || arg == "--reference" || arg == "--score" || arg == "--wrong" ||
			strings.HasPrefix(arg, "--out=") || strings.HasPrefix(arg, "--reference=") ||
			strings.HasPrefix(arg, "--score=") || strings.HasPrefix(arg, "--wrong="):
			runOnlyFlag = true
		case strings.HasPrefix(arg, "-"):
			return tasksError("tasks_check", "USAGE_ERROR", fmt.Sprintf("unknown flag %s; use tasks check [TASK]... [--run]", arg), 2, jsonMode, "check_usage", []string{"hb-host", "--help"})
		default:
			taskNames = append(taskNames, arg)
		}
	}
	if runOnlyFlag {
		msg := "--out, --reference, --score and --wrong are not supported in native mode; use tasks check [TASK]... [--run]"
		if !run {
			msg = "--out, --reference, --score and --wrong are used with --run"
		}
		return tasksError("tasks_check", "USAGE_ERROR", msg, 1, jsonMode, "check_usage", nil)
	}
	root, err := os.Getwd()
	if err != nil {
		return tasksError("tasks_check", "REQUEST_REFUSED", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	report, err := taskbank.CheckProject(root, taskNames)
	if err != nil {
		return tasksError("tasks_check", "CONFIG_INVALID", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	if !run {
		if jsonMode {
			issues := []project.Object{}
			for _, t := range report.Tasks {
				for _, p := range t.Problems {
					issues = append(issues, plan.Issue("TASK_PROBLEM", t.ID, p))
				}
			}
			row := project.Object{
				"schema_version": 1,
				"stage":          "tasks_check",
				"ready":          report.Bad == 0,
				"issues":         issues,
				"project":        report.Project,
				"mode":           report.Mode,
				"tasks":          report.Tasks,
				"total":          report.Total,
				"bad":            report.Bad,
			}
			_ = json.NewEncoder(os.Stdout).Encode(row)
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
	if report.Bad > 0 {
		if jsonMode {
			issues := []project.Object{}
			for _, t := range report.Tasks {
				for _, p := range t.Problems {
					issues = append(issues, plan.Issue("TASK_PROBLEM", t.ID, p))
				}
			}
			_ = json.NewEncoder(os.Stdout).Encode(project.Object{
				"schema_version": 1,
				"stage":          "tasks_check",
				"ready":          false,
				"issues":         issues,
				"tasks":          report.Tasks,
				"total":          report.Total,
				"bad":            report.Bad,
			})
		} else {
			for _, line := range taskbank.CheckLines(report) {
				fmt.Println(line)
			}
		}
		return 1
	}
	return tasksCheckRun(root, given, taskNames, jsonMode)
}

func tasksCheckRun(root, given string, taskNames []string, jsonMode bool) int {
	p, err := project.Load(root, given)
	if err != nil {
		return tasksError("tasks_check", "CONFIG_INVALID", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	if p == nil {
		return tasksError("tasks_check", "REQUEST_REFUSED", "project format is not supported by native tasks check --run", 1, jsonMode, "resolve_issues", nil)
	}
	method, err := packagedMethod(p.Developer.Method)
	if err != nil {
		return tasksError("tasks_check", "CONFIG_INVALID", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	pl, err := plan.Resolve(root, given, method)
	if err != nil {
		return tasksError("tasks_check", "PLAN_INVALID", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	var targets []string
	allPractice := true
	if len(taskNames) == 0 {
		targets = []string{""}
	} else {
		known := map[string]bool{}
		for _, id := range pl.Session.Order {
			known[id] = true
		}
		for _, id := range taskNames {
			if !known[id] {
				return tasksError("tasks_check", "CONFIG_INVALID", fmt.Sprintf("task %q has no check samples configured in project.toml", id), 1, jsonMode, "resolve_issues", nil)
			}
			if pl.Session.Sides[id] != "practice" {
				allPractice = false
			}
			targets = append(targets, id)
		}
		if !allPractice {
			// Single-task qualification is restricted to public practice cases;
			// run the full qualification set when exam tasks are requested.
			targets = []string{""}
		}
	}
	notify := func(index int, id string) {
		if !jsonMode {
			fmt.Printf("Checking %s (%d/%d)...\n", id, index+1, len(pl.Session.Order))
		}
	}
	var result project.Object
	allReady := true
	for _, only := range targets {
		res, qerr := pl.Qualify(context.Background(), only, notify)
		if qerr != nil {
			return tasksError("tasks_check", "QUALIFY_FAILED", qerr.Error(), 1, jsonMode, "resolve_issues", nil)
		}
		if res == nil {
			res = project.Object{"ready": true}
		}
		result = res
		if ready, ok := res["ready"].(bool); ok && !ready {
			allReady = false
		}
	}
	if result == nil {
		result = project.Object{"ready": allReady}
	}
	if len(targets) > 1 {
		result["checked_tasks"] = targets
		result["ready"] = allReady
	}
	if jsonMode {
		result["schema_version"] = 1
		result["stage"] = "tasks_check"
		if _, ok := result["issues"]; !ok {
			result["issues"] = []project.Object{}
		}
		_ = json.NewEncoder(os.Stdout).Encode(result)
	} else {
		if len(taskNames) == 0 {
			fmt.Printf("Qualified %d task(s).\n", len(pl.Session.Order))
		} else {
			for _, id := range targets {
				fmt.Printf("ok  %s\n", id)
			}
		}
	}
	if !allReady {
		return 1
	}
	return 0
}

func setupRetiredCLI(jsonMode bool) int {
	msg := "The legacy setup command has been retired in native mode; use hb-host plan to preview and hb-host optimize (or hb-host go) to run."
	return tasksError("setup", "USAGE_ERROR", msg, 2, jsonMode, "plan", []string{"hb-host", "plan"})
}

func newTinyCLI(name string, jsonMode bool) int {
	if !tinyDirName.MatchString(name) {
		return tasksError("new", "USAGE_ERROR", "choose a simple directory name", 1, jsonMode, "check_usage", nil)
	}
	if _, err := os.Lstat("project.toml"); !errors.Is(err, os.ErrNotExist) {
		return tasksError("new", "REQUEST_REFUSED", "create the example outside an existing project", 1, jsonMode, "resolve_issues", nil)
	}
	dest, err := filepath.Abs(name)
	if err != nil {
		return tasksError("new", "REQUEST_REFUSED", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	if err = taskbank.CreateTinyExample(dest); err != nil {
		return tasksError("new", "REQUEST_REFUSED", err.Error(), 1, jsonMode, "resolve_issues", nil)
	}
	next := []string{"hb-host", "connect", "--agent", "portable"}
	if jsonMode {
		row := project.Object{
			"schema_version": 1,
			"stage":          "new",
			"created":        true,
			"cwd":            dest,
			"ready":          false,
			"issues":         []project.Object{},
			"next_action":    "connect",
			"next_command":   next,
		}
		if json.NewEncoder(os.Stdout).Encode(row) != nil {
			return 1
		}
		return 0
	}
	fmt.Printf("Created %s. Next: cd %s && hb-host prepare --local --apply\n", dest, name)
	return 0
}
