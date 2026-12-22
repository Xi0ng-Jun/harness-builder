package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
)

func printResults(id string, data plan.Object) {
	fmt.Printf("Experiment %s | %s | Next: %v\n", id, data["stage"], data["next_action"])
	if baseline, ok := data["baseline"].(plan.Object); ok {
		fmt.Printf("Baseline: %v/%v practice tasks\n", baseline["covered"], baseline["total"])
	}
	if output, ok := data["output"].(string); ok {
		fmt.Println("Delivery:", output)
	}
	if reason, ok := data["reason"].(string); ok {
		fmt.Println(reason)
	}
	if issues, ok := data["issues"].([]any); ok {
		for _, issue := range issues {
			fmt.Println(issue.(plan.Object)["message"])
		}
	}
}

// The child owns all locks and starts its own deadline. A successful handshake
// means approval was checked, the snapshot was verified and the gateway is up.
func detachStatic(ctx context.Context, p *plan.Plan, args []string) (plan.Object, int, error) {
	argv := []string{"_background", "--json", "--site", p.Project.Station.Path}
	cmd := exec.Command(p.Executable, append(append(argv, args...), "--foreground")...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, 1, err
	}
	defer reader.Close()
	cmd.Stdout = writer
	err = cmd.Start()
	writer.Close()
	if err != nil {
		return nil, 1, err
	}
	var reply plan.Object
	done := make(chan error, 1)
	go func() { done <- json.NewDecoder(reader).Decode(&reply) }()
	select {
	case err = <-done:
		if err == nil && reply["detached"] == true {
			cmd.Process.Release()
			return reply, 0, nil
		}
		if err == nil {
			cmd.Wait()
			return reply, 1, nil
		}
	case <-ctx.Done():
		err = ctx.Err()
	case <-time.After(30 * time.Second):
		err = errors.New("background startup timed out; inspect results before retrying")
	}
	cmd.Process.Signal(syscall.SIGTERM)
	cmd.Wait()
	return nil, 1, err
}

func announce(s *experiment.Session, deadline, target string) error {
	path := filepath.Join(s.State, "go.log")
	log, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	if st, err := log.Stat(); err != nil || !st.Mode().IsRegular() || st.Sys().(*syscall.Stat_t).Nlink != 1 {
		log.Close()
		return errors.New("invalid background log")
	}
	reply := plan.Object{"schema_version": 1, "stage": "go", "ready": true, "issues": []any{}, "next_action": "status", "detached": true, "target": target, "pid": os.Getpid(), "log": path, "experiment": s.Plan.Experiment, "deadline": deadline}
	if err = json.NewEncoder(os.Stdout).Encode(reply); err != nil {
		log.Close()
		return err
	}
	os.Stdout.Close()
	os.Stdout, os.Stderr = log, log
	return nil
}

func launchStatic(p *plan.Plan, saved *experiment.Session, opts staticOptions, args []string) (plan.Object, int, error) {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if !opts.foreground {
		return detachStatic(ctx, p, args)
	}
	s, err := experiment.OpenUntil(ctx, p, opts.accept, version, saved, opts.target)
	if err != nil {
		return nil, 1, err
	}
	defer s.Close()
	runtime, err := s.Start(ctx)
	if err != nil {
		return nil, 1, err
	}
	defer runtime.Stop()
	closeControl, err := runtime.ListenStop()
	if err != nil {
		return nil, 1, err
	}
	defer closeControl()
	deadline := s.Deadline.UTC().Format("2006-01-02T15:04:05-07:00")
	if opts.background {
		if err = announce(s, deadline, opts.target); err != nil {
			return nil, 1, err
		}
	}
	out, err := runtime.Optimize()
	if errors.Is(err, experiment.ErrStopped) {
		_, reportErr := experiment.WriteReport(s.State)
		return nil, 130, errors.Join(err, reportErr)
	}
	if err != nil {
		return nil, 1, err
	}
	out["schema_version"], out["stage"], out["ready"], out["issues"], out["next_action"] = 1, "go", out["reached"], []any{}, "results"
	out["experiment"], out["deadline"], out["output"] = p.Experiment, deadline, nil
	out["report"], err = experiment.WriteReport(s.State)
	if err != nil {
		return nil, 1, err
	}
	if out["reached"] != true {
		reason, _ := out["reason"].(string)
		code := "RUN_STOPPED"
		out["next_action"] = "status"
		if strings.Contains(reason, "used up") {
			code = "BUDGET_EXHAUSTED"
			out["next_action"] = "review_budget"
		}
		issue := plan.Issue(code, fmt.Sprint(out["stopped_at"]), reason)
		issue["requires_user"] = code == "BUDGET_EXHAUSTED"
		out["issues"] = []any{issue}
		return out, 1, nil
	}
	if opts.target != "deliver" && opts.target != "exam" {
		out["next_action"] = "resume"
		return out, 0, nil
	}
	path, err := runtime.Publish()
	if err != nil {
		return nil, 1, err
	}
	out["output"] = path
	return out, 0, nil
}
