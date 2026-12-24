package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
	"harness-builder/internal/qualification"
	"harness-builder/internal/window"
)

// runStaticExam handles plan --exam, optimize --exam, and go --exam when the
// project configures an independent exam domain.
func runStaticExam(args []string, given string, jsonMode, background, prepareOnly bool, approved *plan.Plan, reader *bufio.Reader, opts staticOptions, problem func(string, string, int) (int, bool)) (int, bool) {
	opts.background = background
	optimize := args[0] == "optimize"
	p, err := resolveStatic(given)
	if err != nil {
		return problem(errorCode(err), err.Error(), 1)
	}
	if !p.Project.RemoteExam() {
		return problem("CONFIG_INVALID", "Blind exams require an isolated backend; trusted-native cannot run exams.", 1)
	}
	if err == nil && approved != nil && (p.ID != approved.ID || p.Project.Station.Digest != approved.Project.Station.Digest) {
		return problem("PLAN_CHANGED", "Project changed after confirmation. Review the plan again.", 1)
	}
	var saved *experiment.Session
	if opts.resume != "" {
		saved, err = experiment.Resume(p, opts.resume)
	} else if optimize {
		err = p.Configure(opts.total, opts.dev)
	}
	if err != nil {
		return problem(errorCode(err), err.Error(), 1)
	}
	approval, err := experiment.ApprovalID(p, "exam")
	if err != nil {
		return problem("CONFIG_INVALID", err.Error(), 1)
	}
	if opts.accept != "" && opts.accept != approval {
		return problem("PLAN_CHANGED", "Preview optimize --exam again; do not reuse an earlier approval.", 1)
	}
	if !optimize && opts.test && window.Expired(p.Project.Deadline) {
		return deadlineFailure(jsonMode, "plan"), true
	}
	var sample plan.Object
	if opts.test && saved == nil && opts.accept == "" && (!optimize || p.Session.Read().Reason != "") {
		ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		sample, err = p.Qualify(ctx, "", nil)
		cancel()
		if err != nil {
			if errors.Is(err, qualification.ErrBusy) {
				return problem("BUSY", err.Error(), 1)
			}
			return problem("CONFIG_INVALID", err.Error(), 1)
		}
	}
	if !optimize {
		result, code := p.Preview(given, sample)
		result["target"], result["plan_id"] = "exam", approval
		if jsonMode {
			_ = json.NewEncoder(os.Stdout).Encode(result)
		} else {
			fmt.Printf("%s | %d practice, %d reserved (remote exam) | Plan: %s\n", p.Project.Name, len(p.Project.Tasks.Practice), len(p.Project.ExamTasks()), approval)
		}
		return code, true
	}
	if saved == nil {
		if err = p.CheckNumber(); err != nil {
			return problem("PLAN_CHANGED", err.Error(), 1)
		}
	}
	result, code := p.Optimization(given, opts.total, opts.dev, "exam")
	result["target"], result["plan_id"] = "exam", approval
	if cmd, ok := result["next_command"].([]string); ok {
		result["next_command"] = append(cmd, "--exam")
	}
	if !prepareOnly && opts.accept == "" && !jsonMode && terminalInput() && result["launch_ready"] == true {
		describeApproval(p, result)
		ok, err := confirm(reader, "Authorize optimization AND blind exam on the configured exam domain?", 0)
		if err != nil {
			return problem("STOPPED", "Interrupted. No experiment started.", 130)
		}
		if !ok {
			fmt.Println("Not started.")
			return 0, true
		}
		opts.accept = approval
		args = append(args, "--accept-plan", approval)
	}
	if opts.accept != "" && result["launch_ready"] == true {
		argsWithExam := append([]string{}, args...)
		argsWithExam = append(argsWithExam, "--exam")
		payload, status, err := launchStatic(p, saved, opts, argsWithExam)
		if err != nil {
			return problem(examErrorCode(err), err.Error(), status)
		}
		if jsonMode {
			_ = json.NewEncoder(os.Stdout).Encode(payload)
		} else if payload["detached"] == true {
			fmt.Printf("Experiment %s started | PID %v | Log: %s\n", p.Experiment["id"], payload["pid"], payload["log"])
		} else {
			printResults(p.Experiment["id"].(string), payload)
		}
		return status, true
	}
	if jsonMode {
		_ = json.NewEncoder(os.Stdout).Encode(result)
	} else {
		fmt.Printf("%s | %d practice, %d reserved (remote exam) | Plan: %s | Ready: %t\n", p.Project.Name, len(p.Project.Tasks.Practice), len(p.Project.ExamTasks()), approval, result["ready"])
	}
	return code, true
}
