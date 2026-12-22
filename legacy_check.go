package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
	"harness-builder/internal/scenario"
)

func resultFacts(res scenario.CommandResult, err error) (bool, map[string]any) {
	facts := map[string]any{"exit_code": nil, "timed_out": res.TimedOut, "seconds": res.Seconds, "error": nil}
	if res.ExitCode != nil {
		facts["exit_code"] = *res.ExitCode
	}
	if res.Error != "" {
		facts["error"] = res.Error
	}
	if err != nil {
		facts["error"] = err.Error()
	}
	return err == nil && res.ExitCode != nil && *res.ExitCode == 0 && !res.TimedOut, facts
}

// runAccessCheck runs the initial harness without a model, scores the empty
// and the produced output, and enters the task once. Records are kept in
// <state>/access-checks/cNNNN; nothing is written to an experiment ledger.
func runAccessCheck(ctx context.Context, sc *scenario.Scenario, state, task string, o legacyOptions) (map[string]any, error) {
	root := filepath.Join(state, "access-checks")
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	entries, _ := os.ReadDir(root)
	var dir string
	for n := len(entries) + 1; ; n++ {
		dir = filepath.Join(root, fmt.Sprintf("c%04d", n))
		if err := os.Mkdir(dir, 0700); err == nil {
			break
		} else if !os.IsExist(err) {
			return nil, err
		}
	}
	seconds := o.seconds
	timeout := func(key string) *time.Duration {
		if v, ok := sc.Limits[key].(float64); ok {
			if key == "run_seconds" && seconds > 0 {
				v = seconds
			}
			return scenario.Seconds(v)
		}
		if key == "run_seconds" && seconds > 0 {
			return scenario.Seconds(seconds)
		}
		return nil
	}
	hash, err := identity.Tree(sc.Root)
	if err != nil {
		return nil, err
	}
	steps := []any{}
	ok := true
	step := func(name string, passed bool, facts map[string]any) bool {
		facts["step"], facts["ok"] = name, passed
		steps = append(steps, facts)
		ok = ok && passed
		return passed || !o.failFast
	}
	run := func() bool {
		empty := filepath.Join(dir, "empty")
		if err := os.Mkdir(empty, 0700); err != nil {
			return step("score_empty", false, map[string]any{"error": err.Error()})
		}
		res, err := sc.Score(task, empty, filepath.Join(dir, "score-empty"), filepath.Join(dir, "score-empty-logs"),
			scenario.ScoreOptions{Timeout: timeout("score_seconds"), Context: ctx, PrivateOut: filepath.Join(dir, "private-empty")})
		passed, facts := resultFacts(res, err)
		if !step("score_empty", passed, facts) {
			return false
		}
		out := filepath.Join(dir, "run-out")
		res, err = sc.Run(task, sc.InitialHarness, out, filepath.Join(dir, "run-logs"), scenario.RunOptions{NoModel: true, Timeout: timeout("run_seconds"), Context: ctx})
		passed, facts = resultFacts(res, err)
		if !step("run_initial", passed, facts) {
			return false
		}
		res, err = sc.Score(task, out, filepath.Join(dir, "score"), filepath.Join(dir, "score-logs"),
			scenario.ScoreOptions{Timeout: timeout("score_seconds"), Context: ctx, PrivateOut: filepath.Join(dir, "private")})
		passed, facts = resultFacts(res, err)
		if v, has := sc.ScoreValue(filepath.Join(dir, "score")); has {
			facts["score"] = v
		}
		if !step("score", passed, facts) {
			return false
		}
		if o.sandbox == "none" {
			return true
		}
		enter := o.enter
		if len(enter) == 0 {
			exe, err := os.Executable()
			if err != nil {
				return step("enter", false, map[string]any{"error": err.Error()})
			}
			enter = []string{exe, "--version"}
		}
		res, err = sc.Enter(task, enter, filepath.Join(dir, "work"), filepath.Join(dir, "enter-logs"), scenario.EnterOptions{Timeout: timeout("enter_seconds"), Context: ctx})
		passed, facts = resultFacts(res, err)
		facts["command"] = enter
		return step("enter", passed, facts)
	}
	run()
	record := map[string]any{"check": filepath.Base(dir), "task": task, "ok": ok, "steps": steps, "scenario_hash": hash,
		"sandbox": o.sandbox, "model": false, "checked": time.Now().UTC().Format(time.RFC3339)}
	raw, err := identity.Canonical(normalize(record))
	if err != nil {
		return nil, err
	}
	if err = configfile.Create(filepath.Join(dir, "record.json"), append(raw, '\n')); err != nil {
		return nil, err
	}
	return record, ctx.Err()
}

func normalize(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, item := range x {
			out[k] = normalize(item)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = normalize(item)
		}
		return out
	case []string:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = item
		}
		return out
	}
	return v
}
