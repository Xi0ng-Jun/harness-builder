package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
)

type legacyIO struct {
	machine bool
	cmd     string
}

func (l legacyIO) emit(data map[string]any, text string, code int) int {
	if l.machine {
		if data == nil {
			data = map[string]any{}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", " ")
		_ = enc.Encode(data)
	} else if text != "" {
		if code != 0 {
			fmt.Fprintln(os.Stderr, "hb-host:", text)
		} else {
			fmt.Println(text)
		}
	}
	return code
}

// fail mirrors the original _problem: an upper-case tag before ':' becomes
// the issue code; usage errors exit 2, refusals 1.
func (l legacyIO) fail(err error) int {
	msg := err.Error()
	code, action := "REQUEST_REFUSED", "resolve_issues"
	if tag, _, ok := strings.Cut(msg, ":"); ok && tag != "" && strings.ToUpper(tag) == tag && !strings.ContainsAny(tag, " /") {
		code = tag
	}
	switch code {
	case "PLAN_CHANGED":
		action = "plan"
	case "PLAN_CONFIRMATION_REQUIRED":
		action = "confirm_plan"
	case "MODEL_ENV_REQUIRED":
		action = "configure_model"
	}
	exit := 1
	if code == "USAGE_ERROR" {
		exit, action = 2, "check_usage"
	}
	issue := map[string]any{"code": code, "path": l.cmd, "message": msg, "requires_user": action == "confirm_plan" || action == "plan" || action == "configure_model"}
	return l.emit(map[string]any{"schema_version": 1, "stage": l.cmd, "ready": false, "issues": []any{issue}, "next_action": action}, msg, exit)
}

func (l legacyIO) ok(data map[string]any, text string, code int) int {
	if l.machine {
		out := map[string]any{"schema_version": 1, "stage": l.cmd, "ready": code == 0, "issues": []any{}, "next_action": "results"}
		for k, v := range data {
			out[k] = v
		}
		data = out
	}
	return l.emit(data, text, code)
}

func splitGlobal(args []string) (scen, state string, rest []string, err error) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		for _, name := range []string{"--scenario", "--state"} {
			if arg == name || strings.HasPrefix(arg, name+"=") {
				v, ok := strings.CutPrefix(arg, name+"=")
				if !ok {
					if i+1 >= len(args) {
						return "", "", nil, usageError("%s requires a directory", name)
					}
					v = args[i+1]
					i++
				}
				if name == "--scenario" {
					scen = v
				} else {
					state = v
				}
				goto next
			}
		}
		if len(rest) == 0 && strings.HasPrefix(arg, "--") {
			// Other global options are handled by the general dispatcher.
			return "", "", nil, nil
		}
		rest = append(rest, args[i:]...)
		break
	next:
	}
	return scen, state, rest, nil
}

func legacyCLI(args []string, machine bool) (int, bool) {
	scen, state, rest, err := splitGlobal(args)
	if err != nil {
		return legacyIO{machine: machine, cmd: "arguments"}.fail(err), true
	}
	if (scen == "" && state == "") || len(rest) == 0 {
		return 0, false
	}
	cmd := rest[0]
	if _, ok := legacyAllowed[cmd]; !ok {
		return 0, false
	}
	io := legacyIO{machine: machine, cmd: cmd}
	if state == "" {
		return io.fail(usageError("--state DIR is required for %s", cmd)), true
	}
	abs, err := filepath.Abs(state)
	if err != nil {
		return io.fail(err), true
	}
	kind := scenarioState(abs)
	reader := contains([]string{"status", "results", "report", "verify", "export", "archive", "view", "stop"}, cmd)
	if scen == "" && (!reader || kind == "other" || kind == "") {
		if kind == "other" || !reader {
			if !reader {
				return io.fail(usageError("--scenario DIR is required for %s", cmd)), true
			}
			return 0, false
		}
	}
	if kind == "other" {
		return io.fail(errors.New("Use the study or optimize entry point for this state")), true
	}
	opts, err := parseLegacy(cmd, rest[1:])
	if err != nil {
		return io.fail(err), true
	}
	if reader {
		return legacyRead(io, abs, kind, scen, opts), true
	}
	return legacyWrite(io, scen, abs, kind, opts, args), true
}

func legacyRead(io legacyIO, state, kind, scen string, o legacyOptions) int {
	if kind == "" {
		if scen != "" {
			if _, err := os.Stat(filepath.Join(scen, "scenario.json")); err != nil {
				return io.fail(err)
			}
		}
		if io.cmd == "stop" {
			return io.fail(errors.New("no go or development session is running"))
		}
		if io.cmd == "archive" {
			return io.fail(errors.New("No experiment available."))
		}
		return io.ok(map[string]any{"stage": "not_started", "next_action": "plan", "in_use": nil, "go": nil, "exams": []any{},
			"delivery": map[string]any{"delivered": nil}}, "Not started. Preview with hb-host plan.", 0)
	}
	if kind == "legacy" && (io.cmd == "export" || io.cmd == "stop") {
		return io.fail(errors.New("LEGACY_READ_ONLY: this state has no frozen evaluation; it was made by an earlier unapproved build and cannot be continued or exported"))
	}
	var res map[string]any
	var err error
	text := ""
	switch io.cmd {
	case "status":
		busy, _ := running(state)
		res, err = experiment.Status(state, busy)
	case "results":
		busy, _ := running(state)
		res, err = experiment.Results(state, busy)
	case "report":
		res, err = experiment.WriteReport(state)
		if err == nil && !io.machine {
			if raw, rerr := os.ReadFile(res["text"].(string)); rerr == nil {
				text = string(raw)
			} else {
				err = rerr
			}
		}
	case "verify":
		res, err = experiment.Verify(state)
		if err == nil {
			code := 0
			for _, items := range res {
				if list, ok := items.([]string); ok && len(list) > 0 {
					code = 1
					break
				}
			}
			b, _ := json.MarshalIndent(res, "", "  ")
			return io.emit(res, string(b), code)
		}
	case "export":
		res, err = experiment.Export(state, o.positional[0])
	case "archive":
		res, err = experiment.Archive(state, o.positional[0], o.withArtifacts)
		if err == nil {
			text = fmt.Sprintf("Archived %v to %s", res["experiment"], res["export"])
		}
	case "view":
		out := o.out
		if out == "" {
			out = "hb-view.html"
		}
		var target string
		target, err = viewWrite(state, out)
		res, text = map[string]any{"view": target}, target
	case "stop":
		var pid int
		pid, err = experiment.RequestStop(state)
		res = map[string]any{"stopped": err == nil, "pid": pid}
		text = fmt.Sprintf("asked go (process %d) to stop; runs under way finish first", pid)
	}
	if err != nil {
		return io.fail(err)
	}
	if text == "" {
		b, _ := json.MarshalIndent(res, "", "  ")
		text = string(b)
	}
	return io.ok(res, text, 0)
}

var _ = plan.ScenarioExperimentID
