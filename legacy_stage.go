package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
)

func legacyStage(io legacyIO, p *plan.Plan, saved *experiment.Session, accepted string, o legacyOptions) int {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	_, target := legacyScope(o)
	s, err := experiment.OpenUntil(ctx, p, accepted, version, saved, target)
	if err != nil {
		return io.fail(err)
	}
	defer s.Close()
	rt, err := s.Start(ctx)
	if err != nil {
		return io.fail(err)
	}
	defer rt.Stop()
	closeControl, err := rt.ListenStop()
	if err != nil {
		return io.fail(err)
	}
	defer closeControl()
	if o.background {
		if err = announce(s, s.Deadline.UTC().Format("2006-01-02T15:04:05-07:00"), target); err != nil {
			return io.fail(err)
		}
	}
	stopped := func(err error, what string) int {
		if errors.Is(err, experiment.ErrStopped) || errors.Is(err, context.Canceled) {
			return io.fail(fmt.Errorf("STOPPED: the %s was stopped; run it again with the same approval to continue", what))
		}
		return io.fail(err)
	}
	switch o.cmd {
	case "baseline":
		err = rt.Baseline()
		if err != nil {
			return stopped(err, "baseline")
		}
		res, err := rt.BaselineSummary()
		if err != nil {
			return io.fail(err)
		}
		code := 0
		if missing, _ := res["without_valid_run"].([]any); len(missing) > 0 {
			code = 1
		}
		return io.ok(res, fmt.Sprintf("baseline: %d run(s), %d slot(s) without a valid run", len(res["runs"].([]any)), len(res["without_valid_run"].([]any))), code)
	case "develop":
		rec, err := rt.DevelopSession()
		if err != nil {
			return stopped(err, "development session")
		}
		return io.ok(rec, fmt.Sprintf("development session %v finished", rec["session"]), 0)
	case "deliver":
		rec, err := rt.DeliverOnce(o.task)
		if err != nil {
			return stopped(err, "delivery check")
		}
		if rec["outcome"] != "passed" {
			return io.emit(rec, fmt.Sprintf("delivery %v %v: %v", rec["version"], rec["outcome"], rec["problems"]), 1)
		}
		if path, err := rt.Publish(); err == nil {
			rec["output"] = path
		} else {
			fmt.Fprintln(os.Stderr, "Delivery retained. Retry with hb-host export DIR.")
		}
		return io.ok(rec, fmt.Sprintf("delivery %v passed", rec["version"]), 0)
	}
	out, err := rt.Optimize()
	if err != nil {
		if errors.Is(err, experiment.ErrStopped) || errors.Is(err, context.Canceled) {
			experiment.WriteReport(s.State)
		}
		return stopped(err, "go run")
	}
	out["report"], err = experiment.WriteReport(s.State)
	if err != nil {
		return io.fail(err)
	}
	out["output"] = nil
	if out["reached"] != true {
		reason, _ := out["reason"].(string)
		code, action := "RUN_STOPPED", "status"
		if strings.Contains(reason, "used up") {
			code, action = "BUDGET_EXHAUSTED", "review_budget"
		}
		issue := plan.Issue(code, fmt.Sprint(out["stopped_at"]), reason)
		issue["requires_user"] = code == "BUDGET_EXHAUSTED"
		out["schema_version"], out["stage"], out["ready"], out["issues"], out["next_action"] = 1, "go", false, []any{issue}, action
		return io.emit(out, "go stopped at "+fmt.Sprint(out["stopped_at"])+": "+reason, 1)
	}
	if target == "deliver" {
		if out["output"], err = rt.Publish(); err != nil {
			return io.fail(err)
		}
	}
	text := fmt.Sprintf("go reached %s", target)
	if target != "deliver" {
		text += "; the delivery has not been checked yet"
	}
	return io.ok(out, text, 0)
}

// legacyDetach starts the same approved go command in a background child.
// The handshake arrives only after the approval and the snapshot were
// verified and the gateway started; output then goes to <state>/go.log.
func legacyDetach(io legacyIO, raw []string, accepted string) int {
	exe, err := os.Executable()
	if err != nil {
		return io.fail(err)
	}
	argv := []string{"--json"}
	hasAccept := false
	for _, a := range raw {
		if a == "--detach" {
			continue
		}
		hasAccept = hasAccept || a == "--accept-plan" || strings.HasPrefix(a, "--accept-plan=")
		argv = append(argv, a)
	}
	if !hasAccept {
		argv = append(argv, "--accept-plan", accepted)
	}
	argv = append(argv, "--background-child")
	cmd := exec.Command(exe, argv...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	reader, writer, err := os.Pipe()
	if err != nil {
		return io.fail(err)
	}
	defer reader.Close()
	cmd.Stdout = writer
	err = cmd.Start()
	writer.Close()
	if err != nil {
		return io.fail(err)
	}
	var reply map[string]any
	done := make(chan error, 1)
	go func() { done <- json.NewDecoder(reader).Decode(&reply) }()
	select {
	case err = <-done:
		if err == nil && reply["detached"] == true {
			cmd.Process.Release()
			return io.emit(reply, fmt.Sprintf("go running in the background (process %v); log: %v", reply["pid"], reply["log"]), 0)
		}
		cmd.Wait()
		if err == nil {
			return io.emit(reply, fmt.Sprint(reply["issues"]), 1)
		}
	case <-time.After(30 * time.Second):
		err = errors.New("START_FAILED: background startup timed out; inspect status before retrying")
	}
	cmd.Process.Signal(syscall.SIGTERM)
	cmd.Wait()
	return io.fail(err)
}
