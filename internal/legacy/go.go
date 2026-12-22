package legacy

import (
	"context"
	"errors"
	"fmt"

	"harness-builder/internal/legacystate"
)

// GoOptions configures an unattended legacy workflow run.
type GoOptions struct {
	Until      string // "", "check", "baseline", "develop", "deliver"
	Exam       bool
	Sandbox    string
	Materials  []string
	Executable string
}

// Go runs check -> baseline -> develop -> deliver sequentially up to opts.Until.
// Local blind exams without an isolated exam domain are refused.
func Go(ctx context.Context, s *legacystate.State, opts GoOptions) (Object, error) {
	if opts.Exam {
		return nil, errors.New("EXAM_NOT_ISOLATED: blind exams require an independent exam domain")
	}
	if opts.Sandbox == "container" || opts.Sandbox == "docker" {
		return nil, errors.New("Docker/container sandbox has been removed; use --sandbox local")
	}
	until := opts.Until
	if until == "" {
		until = "deliver"
	}
	switch until {
	case "check", "baseline", "develop", "deliver":
	default:
		return nil, fmt.Errorf("invalid --until stage %q", until)
	}
	out := Object{"until": until}
	chk, err := Check(ctx, s, CheckOptions{Sandbox: "none"})
	if err != nil {
		return out, err
	}
	out["check"] = chk
	if chk["ok"] != true {
		return out, errors.New("check failed")
	}
	if until == "check" {
		return out, nil
	}
	if prev, _ := s.Last("dev_session_started"); prev == nil {
		if basePrev, _ := s.Last("baseline_run"); basePrev == nil {
			base, err := Baseline(ctx, s, nil, 1)
			if err != nil {
				return out, err
			}
			out["baseline"] = base
		}
	}
	if until == "baseline" {
		return out, nil
	}
	dev, err := Develop(ctx, s, DevelopOptions{
		Sandbox:    "local",
		Materials:  opts.Materials,
		Executable: opts.Executable,
	})
	if err != nil {
		return out, err
	}
	out["develop"] = dev
	if until == "develop" {
		return out, nil
	}
	del, err := Deliver(ctx, s, "")
	if err != nil {
		return out, err
	}
	out["deliver"] = del
	return out, nil
}
