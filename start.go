package main

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"harness-builder/internal/intake"
	"harness-builder/internal/project"
	"harness-builder/internal/window"
)

//go:embed skills/hb-operator/SKILL.md
var operatorGuide string

type startOptions struct {
	project.Inspection
	interactive, prepareOnly                        bool
	requestsSet                                     bool
	request, brief, model, solver, developer, limit string
	requests                                        int
}

func parseStart(args []string) (startOptions, error) {
	o := startOptions{requests: 2, limit: "30m"}
	usage := errors.New("Use start [--prepare-only] [REQUEST] or --json start [--discover] [--inspect-script FILE] [--inspect-table FILE].")
	values := map[string]*string{"--model": &o.model, "--brief": &o.brief, "--time-limit": &o.limit, "--solver-model": &o.solver, "--developer-model": &o.developer}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			if o.request != "" {
				return o, usage
			}
			o.request = arg
			continue
		}
		switch arg {
		case "--discover":
			o.Discover = true
			continue
		case "--prepare-only":
			o.prepareOnly = true
			continue
		case "--interactive":
			o.interactive = true
			continue
		}
		key, value, inline := strings.Cut(arg, "=")
		if !inline {
			i++
			if i >= len(args) || strings.HasPrefix(args[i], "--") {
				return o, usage
			}
			value = args[i]
		}
		if value == "" {
			return o, usage
		}
		switch key {
		case "--inspect-table":
			o.Tables = append(o.Tables, value)
		case "--inspect-script":
			o.Scripts = append(o.Scripts, value)
		case "--requests":
			n, err := strconv.Atoi(value)
			if err != nil {
				return o, usage
			}
			o.requests = n
			o.requestsSet = true
		default:
			if values[key] == nil {
				return o, usage
			}
			*values[key] = value
		}
	}
	return o, nil
}

func startCLI(args []string, given string, machine bool) int {
	stage := args[0]
	fail := func(code, message string, status int) int {
		if machine {
			intakeFailure(true, stage, code, message, "resolve_issues")
		} else {
			fmt.Fprintln(os.Stderr, "hb-host:", message)
		}
		return status
	}
	if stage == "guide" {
		if len(args) != 1 {
			return fail("USAGE_ERROR", "Use guide without arguments.", 2)
		}
		if !machine {
			fmt.Println(operatorGuide)
			return 0
		}
		if err := json.NewEncoder(os.Stdout).Encode(project.Object{"schema_version": 1, "stage": "guide", "issues": []any{}, "ready": true, "next_action": "prepare", "guide": operatorGuide}); err != nil {
			return 1
		}
		return 0
	}
	o, err := parseStart(args[1:])
	if err != nil {
		return fail("USAGE_ERROR", err.Error(), 2)
	}
	root, err := os.Getwd()
	if err != nil {
		return fail("CONFIG_INVALID", err.Error(), 1)
	}
	if !machine {
		if o.Discover || len(o.Scripts)+len(o.Tables) > 0 {
			return fail("REQUEST_REFUSED", "Use --json start for read-only discovery.", 1)
		}
		if o.interactive {
			reqs := o.requests
			if !o.requestsSet {
				reqs = 0
			}
			code, err := intake.RunInteractive(intake.Options{
				Dir:          root,
				Site:         given,
				Model:        o.model,
				Request:      o.request,
				TimeLimit:    o.limit,
				Requests:     reqs,
				Instructions: operatorGuide,
			})
			if err != nil {
				return fail(errorCode(err), err.Error(), code)
			}
			return code
		}
		if !terminalInput() {
			return fail("REQUEST_REFUSED", "Use start in a terminal or --json start for read-only delegation.", 1)
		}
		return guidedStart(root, given, o)
	}
	end, err := window.Intake()
	if err != nil {
		return fail("CONFIG_INVALID", err.Error(), 1)
	}
	result, err := o.Inspect(root, given, version, end)
	if window.Expired(end) {
		return deadlineFailure(true, "start")
	}
	if err != nil {
		return fail(errorCode(err), err.Error(), 1)
	}
	if err = json.NewEncoder(os.Stdout).Encode(result); err != nil {
		return 1
	}
	return 0
}
