// Package legacy runs the Docker-free legacy --scenario DIR --state DIR workflow.
package legacy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"harness-builder/internal/legacystate"
	"harness-builder/internal/scenario"
)

type Object = map[string]any

// CheckOptions configures legacy scenario check (steps 1–4).
type CheckOptions struct {
	Task         string
	Seconds      float64
	Sandbox      string
	EnterCommand []string
}

func numFloat(m map[string]any, key string, fallback float64) float64 {
	if v, ok := m[key]; ok {
		switch x := v.(type) {
		case float64:
			return x
		case int64:
			return float64(x)
		case int:
			return float64(x)
		}
	}
	return fallback
}

// Check runs host scenario checks (steps 1–4) using internal/scenario.
// Container sandboxes are explicitly refused because Docker has been removed.
func Check(ctx context.Context, s *legacystate.State, opts CheckOptions) (Object, error) {
	if opts.Sandbox == "container" || opts.Sandbox == "docker" {
		return nil, errors.New("Docker/container sandbox has been removed; use --sandbox none")
	}
	sc := s.Scenario
	if sc == nil {
		return nil, errors.New("scenario is required")
	}
	task := opts.Task
	if task == "" {
		if len(sc.Practice) == 0 {
			return nil, errors.New("scenario has no practice tasks")
		}
		task = sc.Practice[0]
	}
	secs := opts.Seconds
	if secs <= 0 {
		secs = numFloat(sc.Limits, "run_seconds", 60)
	}
	workDir, err := os.MkdirTemp(s.Root, ".check-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(workDir)
	runOut := filepath.Join(workDir, "run-out")
	runLogs := filepath.Join(workDir, "run-logs")
	scoreOut := filepath.Join(workDir, "score-out")
	scoreLogs := filepath.Join(workDir, "score-logs")
	enterWork := filepath.Join(workDir, "enter-work")
	enterLogs := filepath.Join(workDir, "enter-logs")
	for _, d := range []string{runOut, runLogs, scoreOut, scoreLogs, enterWork, enterLogs} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}

	steps := []any{}
	addStep := func(name string, ok bool, detail string) {
		steps = append(steps, Object{"step": name, "ok": ok, "detail": detail})
	}

	// Step 1: scenario & initial harness loaded.
	hash, err := sc.Hash()
	if err != nil {
		return nil, err
	}
	addStep("scenario", true, fmt.Sprintf("task=%s hash=%s", task, hash[:12]))

	// Step 2: run initial harness without a model.
	res, runErr := sc.Run(task, sc.InitialHarness, runOut, runLogs, scenario.RunOptions{
		NoModel: true,
		Timeout: scenario.Seconds(secs),
		Context: ctx,
	})
	runOK := runErr == nil && res.ExitCode != nil && *res.ExitCode == 0 && !res.TimedOut
	detail := ""
	if runErr != nil {
		detail = runErr.Error()
	} else if res.Error != "" {
		detail = res.Error
	} else if res.TimedOut {
		detail = "timed out"
	} else if res.ExitCode != nil {
		detail = fmt.Sprintf("exit %d", *res.ExitCode)
	}
	addStep("run", runOK, detail)

	// Step 3: score the produced output.
	scoreRes, scoreErr := sc.Score(task, runOut, scoreOut, scoreLogs, scenario.ScoreOptions{
		Timeout: scenario.Seconds(numFloat(sc.Limits, "score_seconds", secs)),
		Context: ctx,
	})
	scoreOK := scoreErr == nil && scoreRes.ExitCode != nil && *scoreRes.ExitCode == 0 && !scoreRes.TimedOut
	scoreVal, hasScore := sc.ScoreValue(scoreOut)
	sDetail := "exit=nil"
	if scoreRes.ExitCode != nil {
		sDetail = fmt.Sprintf("exit=%d", *scoreRes.ExitCode)
	}
	if scoreErr != nil {
		sDetail = scoreErr.Error()
	} else if hasScore {
		sDetail = fmt.Sprintf("score=%g", scoreVal)
	}
	addStep("score", scoreOK, sDetail)

	// Step 4: enter task environment.
	enterCmd := opts.EnterCommand
	if len(enterCmd) == 0 {
		enterCmd = []string{"true"}
	}
	enterRes, enterErr := sc.Enter(task, enterCmd, enterWork, enterLogs, scenario.EnterOptions{
		Timeout: scenario.Seconds(numFloat(sc.Limits, "enter_seconds", 60)),
		Context: ctx,
	})
	enterOK := enterErr == nil && enterRes.ExitCode != nil && *enterRes.ExitCode == 0 && !enterRes.TimedOut
	eDetail := "exit=nil"
	if enterRes.ExitCode != nil {
		eDetail = fmt.Sprintf("exit=%d", *enterRes.ExitCode)
	}
	if enterErr != nil {
		eDetail = enterErr.Error()
	}
	addStep("enter", enterOK, eDetail)

	ok := runOK && scoreOK && enterOK
	rec := Object{
		"task":    task,
		"ok":      ok,
		"steps":   steps,
		"sandbox": "none",
		"checked": time.Now().UTC().Format(time.RFC3339),
	}
	if err := s.Append("check_finished", rec); err != nil {
		return nil, err
	}
	return rec, nil
}
