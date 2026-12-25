package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

// legacyOptions are the parsed arguments of one explicit-scenario command.
type legacyOptions struct {
	cmd, until, accept, sandbox, task, note, out string
	exam, test, detach, failFast, close          bool
	background, withArtifacts                    bool
	tasks, materials, enter, positional          []string
	repeats                                      int
	seconds                                      float64
	seen                                         map[string]bool
}

var legacyAllowed = map[string]string{
	"plan":         "--test --until --exam --task --repeats --materials --sandbox",
	"check":        "--task --seconds --sandbox --fail-fast --enter-command",
	"baseline":     "--task --repeats --accept-plan",
	"develop":      "--sandbox --materials --accept-plan",
	"deliver":      "--task --accept-plan",
	"go":           "--until --exam --sandbox --materials --detach --accept-plan --background-child",
	"exam":         "--close --accept-plan",
	"add-material": "--note",
	"limits":       "",
	"status":       "",
	"results":      "",
	"report":       "",
	"verify":       "",
	"stop":         "",
	"export":       "",
	"archive":      "--with-artifacts",
	"view":         "--out",
}

func usageError(format string, args ...any) error {
	return fmt.Errorf("USAGE_ERROR: "+format, args...)
}

// parseLegacy rejects unknown, repeated or malformed options instead of
// silently widening the scope with a default.
func parseLegacy(cmd string, args []string) (legacyOptions, error) {
	o := legacyOptions{cmd: cmd, repeats: 1, sandbox: "local", seen: map[string]bool{}}
	allowed := strings.Fields(legacyAllowed[cmd])
	repeatable := map[string]bool{"--materials": true}
	if cmd == "baseline" || cmd == "plan" {
		repeatable["--task"] = true
	}
	value := func(i int, name string) (string, error) {
		if i+1 >= len(args) || strings.HasPrefix(args[i+1], "--") {
			return "", usageError("%s requires a value", name)
		}
		return args[i+1], nil
	}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "--") {
			o.positional = append(o.positional, arg)
			continue
		}
		name, inline, hasInline := strings.Cut(arg, "=")
		if !contains(allowed, name) {
			return o, usageError("unknown option %s for %s", name, cmd)
		}
		if o.seen[name] && !repeatable[name] {
			return o, usageError("%s given more than once", name)
		}
		o.seen[name] = true
		flag := map[string]*bool{"--test": &o.test, "--exam": &o.exam, "--detach": &o.detach, "--fail-fast": &o.failFast,
			"--close": &o.close, "--background-child": &o.background, "--with-artifacts": &o.withArtifacts}
		if p, ok := flag[name]; ok {
			if hasInline {
				return o, usageError("%s takes no value", name)
			}
			*p = true
			continue
		}
		if name == "--enter-command" {
			o.enter = append([]string(nil), args[i+1:]...)
			if len(o.enter) == 0 {
				return o, usageError("--enter-command requires a command")
			}
			break
		}
		v := inline
		if !hasInline {
			var err error
			if v, err = value(i, name); err != nil {
				return o, err
			}
			i++
		}
		switch name {
		case "--until":
			if !contains([]string{"baseline", "develop", "deliver"}, v) {
				return o, usageError("--until must be baseline, develop or deliver")
			}
			o.until = v
		case "--accept-plan":
			o.accept = v
		case "--sandbox":
			if v == "container" || v == "docker" {
				return o, errors.New("CONTAINER_REMOVED: Docker/container sandboxes have been removed; use --sandbox local (no isolation)")
			}
			if !(v == "local" || cmd == "check" && v == "none") {
				return o, usageError("invalid --sandbox %s", v)
			}
			o.sandbox = v
		case "--task":
			if contains(o.tasks, v) {
				return o, usageError("task %s given more than once", v)
			}
			o.tasks, o.task = append(o.tasks, v), v
		case "--materials":
			o.materials = append(o.materials, v)
		case "--repeats":
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 {
				return o, usageError("--repeats must be a positive whole number")
			}
			o.repeats = n
		case "--seconds":
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || !(f > 0) || f > 1e12 {
				return o, usageError("--seconds must be a positive number")
			}
			o.seconds = f
		case "--note":
			o.note = v
		case "--out":
			o.out = v
		}
	}
	if o.exam && o.until != "" {
		return o, usageError("--exam and --until cannot be combined")
	}
	want := map[string]int{"add-material": 1, "export": 1, "archive": 1}
	if n, ok := want[cmd]; ok && len(o.positional) != n {
		return o, usageError("%s takes exactly %d path", cmd, n)
	}
	if _, ok := want[cmd]; !ok && cmd != "limits" && len(o.positional) > 0 {
		return o, usageError("unexpected argument %s", o.positional[0])
	}
	return o, nil
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// scenarioState reports how an explicit --state directory was made:
// "" (nothing yet), "scenario" (this engine), "legacy" (a ledger without a
// frozen approval, read-only) or "other" (study, optimize: not ours).
func scenarioState(state string) string {
	if _, err := os.Lstat(state + "/ledger/ledger.jsonl"); err != nil {
		return ""
	}
	kind := "legacy"
	first := true
	_, err := ledger.Read(state+"/ledger", func(r ledger.Record) error {
		if first {
			first = false
			if r.Kind == "experiment_started" {
				var v struct{ Experiment struct{ ID string } }
				if json.Unmarshal(r.Data, &v) == nil && v.Experiment.ID == plan.ScenarioExperimentID {
					kind = "scenario"
				} else {
					kind = "other"
				}
				return errStopScan
			}
		}
		if r.Kind == "study_registered" || r.Kind == "study_round" {
			kind = "other"
			return errStopScan
		}
		return nil
	})
	if err != nil && !errors.Is(err, errStopScan) {
		return "legacy"
	}
	return kind
}

var errStopScan = errors.New("stop scan")
