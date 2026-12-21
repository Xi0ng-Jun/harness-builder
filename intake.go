package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/window"
)

const expiredMessage = "TIME_LIMIT: Project time expired. Review progress before authorizing a new window."

func intakeFailure(machine bool, stage, code, msg, action string) int {
	if machine {
		issue := plan.Issue(code, stage, msg)
		issue["requires_user"] = true
		json.NewEncoder(os.Stdout).Encode(plan.Object{"schema_version": 1, "stage": stage, "ready": false, "issues": []plan.Object{issue}, "next_action": action})
	} else {
		fmt.Fprintln(os.Stderr, "hb-host:", msg)
	}
	if code == "TIME_LIMIT" {
		return 124
	}
	return 1
}

func deadlineFailure(machine bool, stage string) int {
	return intakeFailure(machine, stage, "TIME_LIMIT", expiredMessage, "review_budget")
}

// Check the public command before dispatch, including any private worker entry.
func guardIntake(args []string) int {
	end, err := window.Intake()
	if end == 0 && err == nil {
		return 0
	}
	machine := len(args) > 0 && args[0] == "--json"
	if machine {
		args = args[1:]
	}
	if len(args) >= 2 && args[0] == "--site" {
		args = args[2:]
	}
	stage := "native"
	if len(args) > 0 {
		stage, args = args[0], args[1:]
	}
	if err != nil {
		return intakeFailure(machine, stage, "CONFIG_INVALID", err.Error(), "resolve_issues")
	}
	has := func(flag string) bool {
		for _, arg := range args {
			if arg == flag || strings.HasPrefix(arg, flag+"=") {
				return true
			}
		}
		return false
	}
	allowed := false
	switch stage {
	case "results", "status", "guide", "init", "--version", "-V", "help", "--help", "-h":
		allowed = true
	case "start":
		allowed = machine
	case "connect":
		allowed = !has("--handoff")
	case "plan":
		allowed = !has("--exam")
	case "doctor":
		allowed = !has("--model")
	case "try":
		allowed = machine && !has("--accept-plan")
	}
	if !allowed {
		return intakeFailure(machine, stage, "INTAKE_ONLY", "INTAKE_ONLY: return to the original terminal for separate authorization.", "resolve_issues")
	}
	if window.Expired(end) {
		return deadlineFailure(machine, stage)
	}
	return 0
}

func discoveryOptions(args []string) (project.Discovery, error) {
	o := project.Discovery{Practice: "dev", Exam: "test", Arguments: args}
	table := project.Table{Input: "input", Label: "label", ID: "id", Split: "split"}
	var agent string
	fields := map[string]*string{
		"--inputs": &o.Inputs, "--labels": &o.Labels, "--practice-value": &o.Practice, "--exam-value": &o.Exam, "--agent": &agent,
		"--table": &o.TablePath, "--reserved-table": &table.Reserved, "--input-field": &table.Input, "--label-field": &table.Label, "--id-field": &table.ID, "--split-field": &table.Split,
	}
	for i := 0; i < len(args); i++ {
		if args[i] == "--per-case" && !table.PerCase {
			table.PerCase = true
			continue
		}
		key, value, inline := strings.Cut(args[i], "=")
		field := fields[key]
		if field == nil {
			return o, errors.New("unexpected or duplicate discovery option")
		}
		delete(fields, key)
		if !inline {
			i++
			if i == len(args) {
				return o, fmt.Errorf("missing value for %s", key)
			}
			value = args[i]
		}
		if strings.TrimSpace(value) == "" || strings.HasPrefix(value, "--") {
			return o, fmt.Errorf("invalid value for %s", key)
		}
		*field = value
	}
	if agent != "" && agent != "portable" {
		return o, errors.New("expected --agent portable")
	}
	o.Portable = agent == "portable"
	if o.TablePath != "" {
		if o.Inputs != "" || o.Labels != "" {
			return o, errors.New("Use --inputs and --labels together, without --table.")
		}
		table.Practice, table.Exam = o.Practice, o.Exam
		o.Table = &table
	} else if table.PerCase || table.Reserved != "" || fields["--input-field"] == nil || fields["--label-field"] == nil || fields["--id-field"] == nil || fields["--split-field"] == nil {
		return o, errors.New("Supply --table for a row-wise mapping.")
	} else if o.Inputs == "" && (fields["--practice-value"] == nil || fields["--exam-value"] == nil) {
		return o, errors.New("Supply --inputs and --labels for a custom split.")
	}
	return o, nil
}

func connectOptions(args []string, intake int64) (bool, int64, error) {
	var action, limit string
	usage := errors.New("Use connect --check or connect --apply [--time-limit 30m].")
	for i := 0; i < len(args); i++ {
		key, val, inline := strings.Cut(args[i], "=")
		switch key {
		case "--check", "--apply":
			if inline || action != "" {
				return false, 0, usage
			}
			action = key
		case "--time-limit":
			if limit != "" {
				return false, 0, usage
			}
			if !inline {
				i++
				if i == len(args) {
					return false, 0, usage
				}
				val = args[i]
			}
			if val == "" {
				return false, 0, usage
			}
			limit = val
		default:
			return false, 0, usage
		}
	}
	if action == "" || limit != "" && action != "--apply" {
		return false, 0, usage
	}
	if limit != "" {
		seconds, err := plan.Duration(limit)
		if err != nil {
			return false, 0, err
		}
		intake = window.Earlier(intake, time.Now().Unix()+int64(seconds))
	}
	return action == "--apply", intake, nil
}
