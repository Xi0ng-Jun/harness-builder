package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
)

var errNotCompare = errors.New("not a compare command")

type compareInvocation struct {
	opts     experiment.CompareOptions
	site     string
	jsonMode bool
}

func parseCompareArgs(args []string) (compareInvocation, error) {
	var inv compareInvocation
	hasCompare := false
	for _, a := range args {
		if a == "compare" {
			hasCompare = true
			break
		}
	}
	if !hasCompare {
		return inv, errNotCompare
	}

	seen := map[string]bool{}
	var state string
	i := 0
	for i < len(args) {
		if args[i] == "compare" {
			i++
			break
		}
		if args[i] == "--json" {
			inv.jsonMode = true
			i++
			continue
		}
		key, val, inline := strings.Cut(args[i], "=")
		switch key {
		case "--state", "--site":
		default:
			return inv, errNotCompare
		}
		if seen[key] {
			return inv, fmt.Errorf("%s specified more than once", key)
		}
		v, err := studyFlagValue(args, &i, key, val, inline, false)
		if err != nil {
			return inv, err
		}
		seen[key] = true
		if key == "--state" {
			state = v
		} else {
			inv.site = v
		}
		i++
	}

	for i < len(args) {
		arg := args[i]
		if arg == "--json" {
			inv.jsonMode = true
			i++
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			if inv.opts.Action != "" {
				return inv, fmt.Errorf("unexpected compare argument %q", arg)
			}
			switch arg {
			case "plan", "run", "status", "results":
				inv.opts.Action = arg
			default:
				return inv, fmt.Errorf("unknown compare subcommand %q; use plan, run, status, or results", arg)
			}
			i++
			continue
		}
		key, val, inline := strings.Cut(arg, "=")
		switch key {
		case "--state", "--site", "--spec", "--split", "--accept-plan", "--ack-skew", "--format", "--operator":
		default:
			return inv, fmt.Errorf("unknown compare option %s", key)
		}
		if seen[key] {
			return inv, fmt.Errorf("%s specified more than once", key)
		}
		v, err := studyFlagValue(args, &i, key, val, inline, false)
		if err != nil {
			return inv, err
		}
		seen[key] = true
		switch key {
		case "--state":
			state = v
		case "--site":
			inv.site = v
		case "--spec":
			inv.opts.Spec = v
		case "--split":
			inv.opts.Split = v
		case "--accept-plan":
			inv.opts.AcceptPlan = v
		case "--ack-skew":
			inv.opts.AckSkew = v
		case "--format":
			inv.opts.Format = v
		case "--operator":
			inv.opts.Operator = v
		}
		i++
	}
	if inv.opts.Action == "" {
		return inv, errors.New("Use compare plan | run [--ack-skew BLOCK_ID] | status | results [--format jsonl].")
	}
	if state == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return inv, err
		}
		inv.opts.State = filepath.Join(cwd, ".hb", "comparisons", "default")
	} else {
		abs, err := filepath.Abs(state)
		if err != nil {
			return inv, err
		}
		inv.opts.State = abs
	}
	return inv, nil
}

func compareNextAction(code, stateDir string, err error) (string, []string) {
	msg := err.Error()
	switch code {
	case "PLAN_CHANGED":
		return "compare_plan", []string{"hb-host", "--state", stateDir, "compare", "plan", "--spec", "comparisons.toml"}
	case "INSUFFICIENT_CAPACITY":
		return "adjust_parallel_runs", []string{"hb-host", "plan"}
	case "INFRA_PAUSED":
		blockID := "<BLOCK_ID>"
		if idx := strings.LastIndex(msg, "for "); idx >= 0 {
			cand := strings.TrimSpace(msg[idx+4:])
			if first, _, ok := strings.Cut(cand, ","); ok {
				cand = strings.TrimSpace(first)
			}
			if cand != "" {
				blockID = cand
			}
		}
		return "ack_skew", []string{"hb-host", "--state", stateDir, "compare", "run", "--ack-skew", blockID}
	case "PROTOCOL_FAILED", "INCOMPLETE":
		return "compare_results", []string{"hb-host", "--state", stateDir, "compare", "results"}
	default:
		return "resolve_issues", nil
	}
}

func compareCLI(args []string) (int, bool) {
	inv, err := parseCompareArgs(args)
	if errors.Is(err, errNotCompare) {
		return 0, false
	}
	if err != nil {
		return benchFail(inv.jsonMode, "compare", "USAGE_ERROR", "USAGE_ERROR: "+err.Error(), "resolve_issues", 2), true
	}

	p, err := resolveStatic(inv.site)
	if err != nil {
		code := benchErrorCode(err, "CONFIG_INVALID")
		return benchFail(inv.jsonMode, "compare", code, err.Error(), "resolve_issues", 1), true
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	res, err := experiment.Compare(ctx, p, inv.opts)
	if err != nil {
		code := benchErrorCode(err, "COMPARE_REFUSED")
		nextAct, nextCmd := compareNextAction(code, inv.opts.State, err)
		data := plan.Object{
			"stage":       "compare_" + inv.opts.Action,
			"ready":       false,
			"issues":      []plan.Object{plan.Issue(code, "compare", err.Error())},
			"next_action": nextAct,
		}
		if len(nextCmd) > 0 {
			data["next_command"] = nextCmd
		}
		text := err.Error()
		if len(nextCmd) > 0 {
			text += "\nNext: " + strings.Join(nextCmd, " ")
		}
		return benchEmit(inv.jsonMode, data, text, 1), true
	}

	if inv.opts.Action == "results" && inv.opts.Format == "jsonl" && !inv.jsonMode {
		fmt.Print(res["jsonl"].(string))
		return 0, true
	}
	if inv.jsonMode {
		res["schema_version"] = 1
		if json.NewEncoder(os.Stdout).Encode(res) != nil {
			return 1, true
		}
		return 0, true
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if enc.Encode(res) != nil {
		return 1, true
	}
	return 0, true
}
