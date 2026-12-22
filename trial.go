package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
	"harness-builder/internal/window"
)

func trialCLI(args []string, given string, machine bool) int {
	emit := func(row plan.Object) { json.NewEncoder(os.Stdout).Encode(row) }
	fail := func(code, msg string, status int) int {
		if machine {
			action := "resolve_issues"
			if code == "TIME_LIMIT" {
				action = "review_budget"
			} else if code == "PLAN_CHANGED" {
				action = "plan"
			} else if code == "MODEL_ENV_REQUIRED" {
				action = "configure_model"
			}
			issue := plan.Issue(code, "try", msg)
			issue["requires_user"] = action != "resolve_issues"
			emit(plan.Object{"stage": "try", "schema_version": 1, "ready": false, "issues": []plan.Object{issue}, "next_action": action})
		} else {
			fmt.Fprintln(os.Stderr, "hb-host:", msg)
		}
		return status
	}
	usage := func() int { return fail("USAGE_ERROR", "Use try TASK [--accept-plan ID].", 2) }
	task, accepted := "", ""
	for i := 0; i < len(args); i++ {
		key, value, inline := strings.Cut(args[i], "=")
		if key == "--accept-plan" && accepted == "" {
			if !inline {
				i++
				if i >= len(args) {
					return usage()
				}
				value = args[i]
			}
			if value == "" || strings.HasPrefix(value, "-") {
				return usage()
			}
			accepted = value
		} else if task == "" && !strings.HasPrefix(args[i], "-") {
			task = args[i]
		} else {
			return usage()
		}
	}
	if task == "" {
		return usage()
	}
	root, err := os.Getwd()
	if err != nil {
		return fail("CONFIG_INVALID", err.Error(), 1)
	}
	p, method, err := staticProject(root, given)
	if err != nil {
		return fail("CONFIG_INVALID", err.Error(), 1)
	}
	t, err := plan.TrialDraft(p, method, task)
	if err != nil {
		code := errorCode(err)
		if code == "CONFIG_INVALID" {
			code = "REQUEST_REFUSED"
		}
		return fail(code, err.Error(), 1)
	}
	if window.Expired(t.Plan.Project.Deadline) {
		return fail("TIME_LIMIT", expiredMessage, 124)
	}
	row := t.Proposal()
	summary := fmt.Sprintf("Trial %s: one run, model %s, budget %v", task, row["model"], row["budget"])
	if row["deadline"] != nil {
		summary += fmt.Sprint("; stop by ", row["deadline"])
	}
	if accepted == "" {
		warning := summary + "\nThis case will no longer be blind. Confirm with --accept-plan " + t.ID
		if !machine {
			fmt.Println(warning)
			if terminalInput() {
				approved, err := confirm(bufio.NewReader(os.Stdin), "Expose this practice case and run once?", t.Plan.Project.Deadline)
				if errors.Is(err, context.DeadlineExceeded) {
					return fail("TIME_LIMIT", expiredMessage, 124)
				}
				if err != nil {
					return fail("STOPPED", "Interrupted. No trial started.", 130)
				}
				if approved {
					accepted = t.ID
				}
			}
		}
		if accepted == "" {
			if machine {
				issue := plan.Issue("PLAN_CONFIRMATION_REQUIRED", "try", warning)
				issue["requires_user"] = true
				row["ready"], row["issues"] = false, []plan.Object{issue}
				emit(row)
			}
			return 1
		}
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	row, err = experiment.Try(ctx, t, accepted)
	if err != nil {
		switch errorCode(err) {
		case "TIME_LIMIT":
			return fail("TIME_LIMIT", expiredMessage, 124)
		case "STOPPED":
			return fail("STOPPED", "Trial interrupted; exposure retained.", 130)
		}
		return fail(errorCode(err), err.Error(), 1)
	}
	verdict := row["invalid"].(plan.Object)["verdict"]
	status := 0
	row["ready"], row["issues"] = true, []plan.Object{}
	if row["score"] == nil || verdict != "valid" && verdict != "no_condition" {
		status = 1
		row["ready"], row["next_action"] = false, "review_trial"
		row["issues"] = []plan.Object{plan.Issue("TRIAL_FAILED", "try", "Trial did not return a valid score; exposure retained.")}
	}
	if machine {
		emit(row)
	} else {
		fmt.Printf("%s\nScore: %v; requests: %v\nNext: %s\n", summary, row["score"], row["usage"].(plan.Object)["requests"], row["next_action"])
	}
	return status
}
