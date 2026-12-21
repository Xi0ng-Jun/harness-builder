package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"

	"harness-builder/internal/plan"
	"harness-builder/internal/project"
)

//go:embed src/harness_builder/tasksets/*.toml
var tasksets embed.FS

func draftUsage(machine bool) int {
	msg := "Check command options; put --json before the command."
	if machine {
		json.NewEncoder(os.Stdout).Encode(project.Object{"schema_version": 1, "stage": "arguments", "ready": false, "plan_id": nil, "evaluation_id": nil, "issues": []project.Object{plan.Issue("USAGE_ERROR", "argv", msg)}, "next_action": "check_usage", "next_command": []string{"hb-host", "--help"}})
	} else {
		fmt.Fprintln(os.Stderr, msg)
	}
	return 2
}

func initFields(args []string) (project.Object, bool) {
	names := map[string]string{
		"--agent": "agent.product", "--tasks": "tasks.path", "--taskset": "tasks.taskset", "--rule": "evaluation.rule",
		"--model": "agent.model", "--developer-model": "developer.model", "--developer": "developer.product", "--method": "developer.method",
		"--hours": "developer.hours", "--requests": "developer.requests", "--practice": "tasks.practice", "--exam": "tasks.exam",
	}
	fields := project.Object{}
	for i := 0; i < len(args); i++ {
		key, v, inline := strings.Cut(args[i], "=")
		name, ok := names[key]
		if !ok {
			return nil, false
		}
		if !inline {
			i++
			if i == len(args) || strings.HasPrefix(args[i], "--") {
				return nil, false
			}
			v = args[i]
		}
		if strings.TrimSpace(v) == "" {
			return nil, false
		}
		switch key {
		case "--practice", "--exam":
			ids, _ := fields[name].([]string)
			fields[name] = append(ids, v)
		case "--hours":
			x, err := strconv.ParseFloat(v, 64)
			if err != nil {
				return nil, false
			}
			fields[name] = x
		case "--requests":
			x, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				return nil, false
			}
			fields[name] = x
		default:
			if key == "--method" && !slices.Contains([]string{"default", "research-v1", "research-v2"}, v) {
				return nil, false
			}
			fields[name] = v
		}
	}
	if fields["agent.model"] != nil && fields["developer.model"] == nil {
		fields["developer.model"] = fields["agent.model"]
	}
	return fields, true
}

func printDraft(row project.Object, machine bool) {
	if machine {
		json.NewEncoder(os.Stdout).Encode(row)
		return
	}
	issues, _ := row["issues"].([]project.Object)
	if created, ok := row["created"].(bool); ok {
		switch {
		case created && len(issues) > 0:
			fmt.Println("Created project.toml (draft).")
		case created:
			fmt.Println("Created project.toml.")
		case row["next_action"] == "request_scoring_rule":
			fmt.Println("No project created.")
		default:
			diff := strings.Join(row["differences"].([]string), ", ")
			if diff == "" {
				diff = "none"
			}
			fmt.Println("Kept existing project.toml. Different fields:", diff)
		}
	}
	for _, issue := range issues {
		fmt.Printf("%s [%s]: %s\n", issue["code"], issue["path"], issue["message"])
	}
	if next, ok := row["next_command"].([]string); ok {
		fmt.Println("Next:", strings.Join(next, " "))
	}
}

func initCLI(args []string, given string, machine bool) int {
	fields, ok := initFields(args)
	if !ok {
		return draftUsage(machine)
	}
	root, err := os.Getwd()
	var row project.Object
	if err == nil {
		catalog, _ := fs.Sub(tasksets, "src/harness_builder/tasksets")
		row, err = project.Initialize(root, given, fields, catalog)
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return deadlineFailure(machine, "init")
	}
	if err != nil {
		code := "REQUEST_REFUSED"
		if tag, _, ok := strings.Cut(err.Error(), ":"); ok && (tag == "TASKS_REQUIRED" || tag == "SPLIT_PROPOSED") {
			code = tag
		}
		printDraft(project.Object{"schema_version": 1, "stage": "init", "ready": false, "issues": []project.Object{plan.Issue(code, "init", err.Error())}, "next_action": "resolve_issues"}, machine)
		return 1
	}
	printDraft(row, machine)
	if row["next_action"] == "request_scoring_rule" {
		return 1
	}
	return 0
}

func newCaseCLI(args []string, machine bool) int {
	id, folder := "", ""
	for i := 0; i < len(args); i++ {
		key, value, inline := strings.Cut(args[i], "=")
		if key == "--tasks" && folder == "" {
			if !inline {
				i++
				if i >= len(args) {
					return draftUsage(machine)
				}
				value = args[i]
			}
			if value == "" || strings.HasPrefix(value, "--") {
				return draftUsage(machine)
			}
			folder = value
		} else if id == "" && !strings.HasPrefix(key, "-") && args[i] != "" {
			id = args[i]
		} else {
			return draftUsage(machine)
		}
	}
	if id == "" {
		return draftUsage(machine)
	}
	root, err := os.Getwd()
	var row project.Object
	if err == nil {
		row, err = project.NewCase(root, id, folder)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hb-host:", err)
		return 1
	}
	if machine {
		if json.NewEncoder(os.Stdout).Encode(row) != nil {
			return 1
		}
		return 0
	}
	fmt.Printf("task %s: %s\n", id, row["folder"])
	if row["defaults"] != nil {
		fmt.Println("defaults:", row["defaults"])
	}
	fmt.Println("files:")
	for _, file := range row["files"].([]string) {
		fmt.Println(" ", file)
	}
	return 0
}
