package main

import (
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

// tasksCLI handles native task-bank commands, task checks, the native setup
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
		return setupCLI(args[1:], given, jsonMode), true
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
