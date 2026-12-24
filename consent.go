package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"unsafe"

	"harness-builder/internal/plan"
	"harness-builder/internal/window"
)

// Character devices include /dev/null and /dev/zero. Only a real terminal
// may provide interactive consent; pipes must use an explicit plan ID.
func terminalInput() bool {
	var settings syscall.Termios
	_, _, err := syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), syscall.TCGETS, uintptr(unsafe.Pointer(&settings)))
	return err == 0
}

func confirm(reader *bufio.Reader, prompt string, end int64) (bool, error) {
	parent, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := window.Bound(parent, end)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	fmt.Fprint(os.Stderr, prompt, " [y/N] ")
	type answer struct {
		text string
		err  error
	}
	done := make(chan answer, 1)
	go func() { line, err := reader.ReadString('\n'); done <- answer{line, err} }()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case r := <-done:
		if err := ctx.Err(); err != nil {
			return false, err
		}
		if r.err != nil {
			return false, r.err
		}
		if window.Expired(end) {
			return false, context.DeadlineExceeded
		}
		value := strings.TrimSpace(r.text)
		return strings.EqualFold(value, "yes") || strings.EqualFold(value, "y"), nil
	}
}

func describeApproval(p *plan.Plan, row plan.Object) {
	project := p.Project
	fmt.Println(row["warning"])
	program := row["program"].(plan.Object)
	fmt.Printf("%s / %s | %s | editable: %s\n", project.Name, p.Experiment["id"], program["entry"], strings.Join(program["editable"].([]string), ", "))
	list := func(label string, ids []string) {
		text := strings.Join(ids[:min(10, len(ids))], ", ")
		if len(ids) > 10 {
			text += " ..."
		}
		fmt.Printf("%s (%d): %s\n", label, len(ids), text)
	}
	list("Practice", project.Tasks.Practice)
	reservedLabel := "Reserved (no exam)"
	if project.RemoteExam() {
		reservedLabel = "Reserved (remote exam domain)"
	}
	list(reservedLabel, project.ExamTasks())
	fmt.Printf("Scoring: %s | higher is better, mean, missing = %v\n", project.Evaluation.Rule, row["scoring"].(plan.Object)["failure_score"])
	if project.Evaluation.Field != "" {
		fmt.Println("Score field:", project.Evaluation.Field)
	}
	names := []string{}
	for _, file := range row["materials"].([]any) {
		names = append(names, file.(plan.Object)["name"].(string))
	}
	list("Materials", names)
	validation := row["validation"].(plan.Object)
	sample := validation["tasks"].([]any)[0].(plan.Object)
	fmt.Printf("Validated: %d; untested: %v\n  %v reference / wrong / missing: %v / %v / %v\n", len(validation["covered"].([]string)), validation["untested"], sample["id"], sample["reference"], sample["wrong"], sample["nop"])
	fmt.Printf("Developer: %v / %s (%v); solver: %s\n", row["developer"], project.Developer.Model, row["method"], project.Agent.Model)
	if resume, ok := row["resume_until"].(string); ok {
		fmt.Printf("Resume until %s (UTC); no extra time or requests.\n", resume)
	} else {
		fmt.Printf("New experiment. Total after approval: %d s (includes setup, access check, optional baseline, development and delivery).\n", p.Experiment["seconds"])
	}
	budget := row["budget"].(plan.Object)
	fmt.Printf("Development cap: %v | per run: %v | parallel runs: %v\n", budget["developer"], budget["per_run"], budget["parallel_runs"])
	baseline := budget["baseline"].(plan.Object)
	if reused, ok := baseline["reused"]; ok {
		fmt.Printf("Practice baseline: reuse %v verified runs.\n", reused)
	} else if row["target"] == "baseline" {
		fmt.Printf("Practice baseline: up to %v runs.\n", baseline["max_runs"])
	} else {
		fmt.Println("No practice pre-run. On-demand v0 runs use the development budget.")
	}
	fmt.Printf("Access check: 1 run; delivery up to %v per nomination.\nPlan: %s\n", budget["delivery_per_nomination"].(plan.Object)["max_runs"], row["plan_id"])
	if target, _ := row["target"].(string); target != "" && target != "deliver" {
		fmt.Printf("Scope: stops after %s. The same clock keeps running; delivery needs a separate approval.\n", target)
	}
}
