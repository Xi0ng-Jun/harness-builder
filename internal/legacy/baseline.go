package legacy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"harness-builder/internal/gateway"
	"harness-builder/internal/legacystate"
	"harness-builder/internal/scenario"
)

func gatewayConfig(s *legacystate.State, ctx context.Context) (gateway.Config, string, error) {
	sc := s.Scenario
	solverURL, _ := sc.Models["upstream_url"].(string)
	solverKeyEnv, _ := sc.Models["upstream_key_env"].(string)
	solverModel, _ := sc.Models["solver"].(string)
	if solverModel == "" {
		solverModel, _ = sc.Models["model"].(string)
	}
	solverKey := os.Getenv(solverKeyEnv)
	header, _ := sc.Models["upstream_auth_header"].(string)
	prefix, _ := sc.Models["upstream_auth_prefix"].(string)
	cfg := gateway.Config{
		Lifetime: ctx,
		Solver:   gateway.Endpoint{URL: solverURL, Key: solverKey, Header: header, Prefix: prefix},
		Log:      filepath.Join(s.Root, "model-requests.jsonl"),
	}
	if devURL, ok := sc.Models["developer_upstream_url"].(string); ok && devURL != "" {
		devKeyEnv, _ := sc.Models["developer_upstream_key_env"].(string)
		devHeader, _ := sc.Models["developer_upstream_auth_header"].(string)
		devPrefix, _ := sc.Models["developer_upstream_auth_prefix"].(string)
		cfg.Developer = &gateway.Endpoint{URL: devURL, Key: os.Getenv(devKeyEnv), Header: devHeader, Prefix: devPrefix}
	}
	return cfg, solverModel, nil
}

func runOneTask(ctx context.Context, s *legacystate.State, gw *gateway.Gateway, gwURL, model, pool, ver, task string, repeat int) (Object, error) {
	sc := s.Scenario
	runID := fmt.Sprintf("r-%d-%s-rep%d", time.Now().UnixNano(), task, repeat)
	runDir := filepath.Join(s.Root, "dev", "runs", runID)
	runOut := filepath.Join(runDir, "out")
	runLogs := filepath.Join(runDir, "logs")
	scoreOut := filepath.Join(runDir, "score")
	scoreLogs := filepath.Join(runDir, "score-logs")
	for _, d := range []string{runOut, runLogs, scoreOut, scoreLogs} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	harness := legacystate.VersionPath(s, ver)
	var key string
	var err error
	if gw != nil {
		key, err = gw.Issue(runID, pool, model, nil, "solver")
		if err != nil {
			return nil, err
		}
	}
	if err := s.Append("run_started", Object{"run": runID, "task": task, "version": ver, "pool": pool, "repeat": repeat}); err != nil {
		if gw != nil {
			_, _ = gw.CloseKey(key, 0)
		}
		return nil, err
	}
	res, runErr := sc.Run(task, harness, runOut, runLogs, scenario.RunOptions{
		ModelURL: gwURL,
		ModelKey: key,
		Model:    model,
		NoModel:  gw == nil,
		Timeout:  scenario.Seconds(numFloat(sc.Limits, "run_seconds", 300)),
		Context:  ctx,
	})
	if gw != nil {
		_, _ = gw.CloseKey(key, 5*time.Second)
	}
	scoreRes, _ := sc.Score(task, runOut, scoreOut, scoreLogs, scenario.ScoreOptions{
		Timeout: scenario.Seconds(numFloat(sc.Limits, "score_seconds", 300)),
		Context: ctx,
	})
	score, hasScore := sc.ScoreValue(scoreOut)
	var scoreVal any
	if hasScore {
		scoreVal = score
	}
	ok := runErr == nil && res.ExitCode != nil && *res.ExitCode == 0 && !res.TimedOut
	var scoreExit any
	if scoreRes.ExitCode != nil {
		scoreExit = *scoreRes.ExitCode
	}
	rec := Object{
		"run":        runID,
		"task":       task,
		"version":    ver,
		"pool":       pool,
		"repeat":     repeat,
		"ok":         ok,
		"score":      scoreVal,
		"score_exit": scoreExit,
		"run_dir":    runDir,
	}
	if runErr != nil {
		rec["error"] = runErr.Error()
	}
	if err := s.Append("run_finished", rec); err != nil {
		return nil, err
	}
	return rec, nil
}

// Baseline runs the initial harness (v0) on practice tasks before development begins.
func Baseline(ctx context.Context, s *legacystate.State, tasks []string, repeats int) (Object, error) {
	if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return nil, errors.New("set HB_TRUSTED_NATIVE=1 to allow host execution")
	}
	if prev, err := s.Last("dev_session_started"); err != nil {
		return nil, err
	} else if prev != nil {
		return nil, errors.New("baseline runs are only allowed before the first development session")
	}
	if prev, err := s.Last("exam_started"); err != nil {
		return nil, err
	} else if prev != nil {
		return nil, errors.New("an exam has been started in this state directory")
	}
	sc := s.Scenario
	if sc == nil {
		return nil, errors.New("scenario is required")
	}
	if repeats <= 0 {
		repeats = 1
	}
	if len(tasks) == 0 {
		tasks = sc.Practice
	}
	for _, t := range tasks {
		if !slices.Contains(sc.Practice, t) {
			return nil, fmt.Errorf("unknown practice task %q", t)
		}
	}
	var gw *gateway.Gateway
	var gwURL, model string
	cfg, m, err := gatewayConfig(s, ctx)
	if err == nil && cfg.Solver.Key != "" && cfg.Solver.URL != "" {
		gw, err = gateway.New(cfg)
		if err != nil {
			return nil, err
		}
		gwURL, err = gw.Start()
		if err != nil {
			return nil, err
		}
		defer gw.Stop()
		model = m
	}
	var runs []any
	for _, task := range tasks {
		for rep := 1; rep <= repeats; rep++ {
			if s.Stopped() {
				return nil, errors.New("STOPPED: baseline interrupted")
			}
			row, err := runOneTask(ctx, s, gw, gwURL, model, "baseline", "v0", task, rep)
			if err != nil {
				return nil, err
			}
			if err := s.Append("baseline_run", row); err != nil {
				return nil, err
			}
			runs = append(runs, row)
		}
	}
	return Object{"runs": runs, "count": len(runs)}, nil
}
