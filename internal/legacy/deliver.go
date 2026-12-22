package legacy

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"

	"harness-builder/internal/gateway"
	"harness-builder/internal/identity"
	"harness-builder/internal/legacystate"
)

// Deliver validates the nominated version (or v0) and runs one practice delivery check.
func Deliver(ctx context.Context, s *legacystate.State, task string) (Object, error) {
	if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return nil, errors.New("set HB_TRUSTED_NATIVE=1 to allow host execution")
	}
	sc := s.Scenario
	if sc == nil {
		return nil, errors.New("scenario is required")
	}
	if task == "" {
		if len(sc.Practice) == 0 {
			return nil, errors.New("scenario has no practice tasks")
		}
		task = sc.Practice[0]
	}
	if !slices.Contains(sc.Practice, task) {
		return nil, fmt.Errorf("unknown practice task %q", task)
	}
	ver := "v0"
	if nom, err := s.Last("delivery_designated"); err != nil {
		return nil, err
	} else if nom != nil {
		if v, ok := nom["version"].(string); ok && v != "" {
			ver = v
		}
	}
	dir := legacystate.VersionPath(s, ver)
	hash, err := identity.Tree(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot verify version %s: %w", ver, err)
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
	run, err := runOneTask(ctx, s, gw, gwURL, model, "delivery", ver, task, 1)
	if err != nil {
		return nil, err
	}
	outcome := "failed"
	if ok, _ := run["ok"].(bool); ok {
		outcome = "passed"
	}
	rec := Object{
		"version": ver,
		"hash":    hash,
		"task":    task,
		"outcome": outcome,
		"run":     run["run"],
		"score":   run["score"],
	}
	if err := s.Append("delivery_checked", rec); err != nil {
		return nil, err
	}
	return rec, nil
}
