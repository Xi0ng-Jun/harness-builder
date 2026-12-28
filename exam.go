package main

import (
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
)

func examCLI(args []string, given string, jsonMode bool) (int, bool) {
	if len(args) == 0 || args[0] != "exam" {
		return 0, false
	}
	fail := func(code, msg string, status int) (int, bool) {
		if jsonMode {
			_ = json.NewEncoder(os.Stdout).Encode(plan.Object{"schema_version": 1, "stage": "exam", "ready": false, "issues": []plan.Object{plan.Issue(code, "exam", msg)}})
		} else {
			fmt.Fprintln(os.Stderr, "hb-host exam:", msg)
		}
		return status, true
	}
	var expID, accept string
	closeOnly := false
	for i := 1; i < len(args); i++ {
		arg := args[i]
		key, val, inline := strings.Cut(arg, "=")
		switch key {
		case "--close":
			if inline {
				return fail("USAGE_ERROR", "Use exam [--experiment NUMBER] [--close] [--accept-plan ID].", 2)
			}
			closeOnly = true
		case "--experiment":
			if !inline {
				i++
				if i >= len(args) {
					return fail("USAGE_ERROR", "missing value for --experiment", 2)
				}
				val = args[i]
			}
			expID = val
		case "--accept-plan":
			if !inline {
				i++
				if i >= len(args) {
					return fail("USAGE_ERROR", "missing value for --accept-plan", 2)
				}
				val = args[i]
			}
			accept = val
		default:
			return fail("USAGE_ERROR", "Use exam [--experiment NUMBER] [--close] [--accept-plan ID].", 2)
		}
	}
	if _, limited := os.LookupEnv("HB_INTAKE_DEADLINE"); limited {
		return fail("INTAKE_ONLY", "Blind exam requires separate authorization.", 1)
	}
	p, err := resolveStatic(given)
	if err != nil {
		return fail(errorCode(err), err.Error(), 1)
	}
	if !p.Project.RemoteExam() {
		return fail("CONFIG_INVALID", "Blind exams require an isolated backend; trusted-native cannot run exams.", 1)
	}
	root, err := os.Getwd()
	if err != nil {
		return fail("CONFIG_INVALID", err.Error(), 1)
	}
	if expID == "" {
		expID, _, err = experiment.LatestState(root)
		if err != nil || expID == "" {
			return fail("NO_EXPERIMENT", "No experiment available.", 1)
		}
	}
	s, err := experiment.OpenForExam(p, expID)
	if err != nil {
		return fail(errorCode(err), err.Error(), 1)
	}
	defer s.Close()
	approval, err := experiment.ApprovalID(p, "exam")
	if err != nil {
		return fail("CONFIG_INVALID", err.Error(), 1)
	}
	if accept == "" && !closeOnly {
		out := plan.Object{
			"schema_version": 1, "stage": "exam", "ready": true, "next_action": "confirm_exam",
			"experiment": expID, "plan_id": approval, "backend": p.Project.Exam.Backend,
			"server_key": p.Project.Exam.ServerKey, "tasks": p.Project.ExamTasks(), "budget": p.Project.Budget()["exam"],
		}
		if jsonMode {
			_ = json.NewEncoder(os.Stdout).Encode(out)
		} else {
			fmt.Printf("Exam preview for experiment %s | backend: %s | tasks: %d\nConfirm with: hb-host exam --experiment %s --accept-plan %s\n", expID, p.Project.Exam.Backend, len(p.Project.ExamTasks()), expID, approval)
		}
		return 1, true
	}
	if !closeOnly && accept != approval {
		return fail("PLAN_CHANGED", "Preview exam again; approval ID does not match this exam scope.", 1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var final plan.Object
	if closeOnly {
		final, err = s.CloseExam(ctx)
	} else {
		final, err = s.RunExam(ctx, nil, false)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return fail("STOPPED", "Exam interrupted; resume with hb-host exam.", 130)
		}
		return fail(examErrorCode(err), err.Error(), 1)
	}
	reportPaths, rerr := experiment.WriteReport(s.State)
	if rerr != nil {
		return fail("REPORT_FAILED", rerr.Error(), 1)
	}
	if _, perr := experiment.PublishState(s.State); perr != nil {
		return fail("PUBLISH_FAILED", perr.Error(), 1)
	}
	out := plan.Object{"schema_version": 1, "stage": "exam", "ready": true, "experiment": expID, "exam": final["exam"], "results": final["results"], "changed_since_start": final["changed_since_start"], "report": reportPaths}
	if final["paired_report"] != nil {
		out["paired_report"] = final["paired_report"]
	}
	isolation := s.ExamIsolation()
	blind := s.ExamBlind()
	out["isolation"], out["blind"] = isolation, blind
	if !blind {
		out["notice"] = s.ExamNonBlindNotice()
	}
	if jsonMode {
		_ = json.NewEncoder(os.Stdout).Encode(out)
	} else {
		fmt.Printf("Exam %v finished for experiment %s.\n", final["exam"], expID)
		if notice, ok := out["notice"].(string); ok {
			fmt.Println(notice)
		}
	}
	return 0, true
}

func examErrorCode(err error) string {
	tag, _, ok := strings.Cut(err.Error(), ":")
	if ok && tag != "" && strings.ToUpper(tag) == tag {
		return tag
	}
	return errorCode(err)
}
