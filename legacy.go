package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"harness-builder/internal/legacy"
	"harness-builder/internal/legacystate"
	"harness-builder/internal/scenario"
)

func legacyCLI(args []string, machine bool) (int, bool) {
	var scenDir, stateDir string
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--scenario" && i+1 < len(args) {
			scenDir = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(arg, "--scenario=") {
			scenDir = strings.TrimPrefix(arg, "--scenario=")
			continue
		}
		if arg == "--state" && i+1 < len(args) {
			stateDir = args[i+1]
			i++
			continue
		}
		if strings.HasPrefix(arg, "--state=") {
			stateDir = strings.TrimPrefix(arg, "--state=")
			continue
		}
		rest = append(rest, arg)
	}
	if scenDir == "" && stateDir == "" {
		return 0, false
	}
	if len(rest) == 0 {
		return 0, false
	}
	cmd := rest[0]
	// Only intercept study-free legacy state directories when --scenario is omitted.
	if scenDir == "" {
		switch cmd {
		case "status", "results", "report", "verify", "export", "stop":
			if !legacystate.IsLegacyState(stateDir) {
				return 0, false
			}
		default:
			return 0, false
		}
	}
	switch cmd {
	case "add-material", "limits", "check", "baseline", "develop", "deliver", "plan", "go", "status", "results", "report", "verify", "export", "stop":
	default:
		return 0, false
	}

	emit := func(data map[string]any, text string, code int) int {
		if machine {
			if data == nil {
				data = map[string]any{}
			}
			_ = json.NewEncoder(os.Stdout).Encode(data)
		} else if code != 0 {
			fmt.Fprintln(os.Stderr, "hb-host:", text)
		} else if text != "" {
			fmt.Println(text)
		}
		return code
	}
	fail := func(err error, code int) int {
		msg := err.Error()
		return emit(map[string]any{"ready": false, "error": msg, "stage": cmd}, msg, code)
	}

	if stateDir == "" {
		return fail(fmt.Errorf("--state DIR is required for legacy %s", cmd), 2), true
	}

	if cmd == "status" || cmd == "results" || cmd == "report" || cmd == "verify" || cmd == "export" || cmd == "stop" {
		s, err := legacystate.Read(stateDir)
		if err != nil {
			return fail(err, 1), true
		}
		switch cmd {
		case "status":
			res, err := legacy.Status(s)
			if err != nil {
				return fail(err, 1), true
			}
			return emit(res, fmt.Sprintf("state=%s records=%v", s.Root, res["records"]), 0), true
		case "results":
			res, err := legacy.Results(s)
			if err != nil {
				return fail(err, 1), true
			}
			return emit(res, fmt.Sprintf("runs=%d versions=%d", len(res["runs"].([]any)), len(res["versions"].([]any))), 0), true
		case "report":
			text, err := legacy.Report(s)
			if err != nil {
				return fail(err, 1), true
			}
			return emit(map[string]any{"report": text}, text, 0), true
		case "verify":
			res, err := legacy.Verify(s)
			code := 0
			if err != nil || res["ok"] != true {
				code = 1
			}
			return emit(res, fmt.Sprintf("ok=%v problems=%v", res["ok"], res["problems"]), code), true
		case "export":
			if len(rest) != 2 {
				return fail(fmt.Errorf("use: --state DIR export DEST"), 2), true
			}
			res, err := legacy.Export(s, rest[1])
			if err != nil {
				return fail(err, 1), true
			}
			return emit(res, fmt.Sprintf("exported %v to %v", res["version"], res["dest"]), 0), true
		case "stop":
			res, err := legacy.Stop(s)
			if err != nil {
				return fail(err, 1), true
			}
			return emit(res, fmt.Sprintf("stop requested for %s", s.Root), 0), true
		}
	}

	if scenDir == "" {
		return fail(fmt.Errorf("--scenario DIR is required for legacy %s", cmd), 2), true
	}
	sc, err := scenario.Load(scenDir)
	if err != nil {
		return fail(err, 1), true
	}
	s, err := legacystate.Open(stateDir, sc)
	if err != nil {
		return fail(err, 1), true
	}
	if err := s.Lock(cmd); err != nil {
		return fail(err, 1), true
	}
	defer s.Close()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	tail := rest[1:]
	return runLegacyWriteCmd(ctx, s, cmd, tail, emit, fail), true
}

func runLegacyWriteCmd(ctx context.Context, s *legacystate.State, cmd string, tail []string,
	emit func(map[string]any, string, int) int, fail func(error, int) int) int {
	switch cmd {
	case "plan":
		res, err := legacy.Plan(s)
		if err != nil {
			return fail(err, 1)
		}
		hash, _ := res["hash"].(string)
		pid, _ := res["plan_id"].(string)
		return emit(res, fmt.Sprintf("scenario=%s hash=%s plan_id=%s practice=%v", s.Scenario.Root, hash[:12], pid[:12], s.Scenario.Practice), 0)
	case "limits":
		res, err := legacy.Limits(s, tail)
		if err != nil {
			return fail(err, 1)
		}
		b, _ := json.MarshalIndent(res, "", "  ")
		return emit(res, string(b), 0)
	case "add-material":
		var paths []string
		note := ""
		for i := 0; i < len(tail); i++ {
			if tail[i] == "--note" && i+1 < len(tail) {
				note = tail[i+1]
				i++
			} else {
				paths = append(paths, tail[i])
			}
		}
		added, err := legacystate.AddMaterials(s, paths, note)
		if err != nil {
			return fail(err, 1)
		}
		return emit(map[string]any{"added": added}, fmt.Sprintf("added %d material(s)", len(added)), 0)
	case "check":
		var opts legacy.CheckOptions
		for i := 0; i < len(tail); i++ {
			switch tail[i] {
			case "--task":
				if i+1 < len(tail) {
					opts.Task = tail[i+1]
					i++
				}
			case "--seconds":
				if i+1 < len(tail) {
					opts.Seconds, _ = strconv.ParseFloat(tail[i+1], 64)
					i++
				}
			case "--sandbox":
				if i+1 < len(tail) {
					opts.Sandbox = tail[i+1]
					i++
				}
			case "--enter-command":
				opts.EnterCommand = tail[i+1:]
				i = len(tail)
			default:
				return fail(fmt.Errorf("unknown check option %s", tail[i]), 2)
			}
		}
		res, err := legacy.Check(ctx, s, opts)
		if err != nil {
			return fail(err, 1)
		}
		code := 0
		if res["ok"] != true {
			code = 1
		}
		return emit(res, fmt.Sprintf("check ok=%v task=%v", res["ok"], res["task"]), code)
	case "baseline":
		var tasks []string
		repeats := 1
		accept := ""
		for i := 0; i < len(tail); i++ {
			switch tail[i] {
			case "--task":
				if i+1 < len(tail) {
					tasks = append(tasks, tail[i+1])
					i++
				}
			case "--repeats":
				if i+1 < len(tail) {
					repeats, _ = strconv.Atoi(tail[i+1])
					i++
				}
			case "--accept-plan":
				if i+1 < len(tail) {
					accept = tail[i+1]
					i++
				}
			default:
				return fail(fmt.Errorf("unknown baseline option %s", tail[i]), 2)
			}
		}
		if err := legacy.RequirePlan(s, accept); err != nil {
			return fail(err, 1)
		}
		res, err := legacy.Baseline(ctx, s, tasks, repeats)
		if err != nil {
			return fail(err, 1)
		}
		return emit(res, fmt.Sprintf("baseline completed %v run(s)", res["count"]), 0)
	case "develop":
		var opts legacy.DevelopOptions
		accept := ""
		for i := 0; i < len(tail); i++ {
			switch tail[i] {
			case "--sandbox":
				if i+1 < len(tail) {
					opts.Sandbox = tail[i+1]
					i++
				}
			case "--materials":
				if i+1 < len(tail) {
					opts.Materials = append(opts.Materials, tail[i+1])
					i++
				}
			case "--accept-plan":
				if i+1 < len(tail) {
					accept = tail[i+1]
					i++
				}
			default:
				return fail(fmt.Errorf("unknown develop option %s", tail[i]), 2)
			}
		}
		if err := legacy.RequirePlan(s, accept); err != nil {
			return fail(err, 1)
		}
		res, err := legacy.Develop(ctx, s, opts)
		if err != nil {
			return fail(err, 1)
		}
		return emit(res, fmt.Sprintf("develop session %v exit=%v", res["session"], res["exit_code"]), 0)
	case "deliver":
		task := ""
		accept := ""
		for i := 0; i < len(tail); i++ {
			switch tail[i] {
			case "--task":
				if i+1 < len(tail) {
					task = tail[i+1]
					i++
				}
			case "--accept-plan":
				if i+1 < len(tail) {
					accept = tail[i+1]
					i++
				}
			default:
				return fail(fmt.Errorf("unknown deliver option %s", tail[i]), 2)
			}
		}
		if err := legacy.RequirePlan(s, accept); err != nil {
			return fail(err, 1)
		}
		res, err := legacy.Deliver(ctx, s, task)
		if err != nil {
			return fail(err, 1)
		}
		code := 0
		if res["outcome"] != "passed" {
			code = 1
		}
		return emit(res, fmt.Sprintf("deliver %v: %v", res["version"], res["outcome"]), code)
	case "go":
		var opts legacy.GoOptions
		accept := ""
		for i := 0; i < len(tail); i++ {
			switch tail[i] {
			case "--until":
				if i+1 < len(tail) {
					opts.Until = tail[i+1]
					i++
				}
			case "--exam":
				opts.Exam = true
			case "--sandbox":
				if i+1 < len(tail) {
					opts.Sandbox = tail[i+1]
					i++
				}
			case "--materials":
				if i+1 < len(tail) {
					opts.Materials = append(opts.Materials, tail[i+1])
					i++
				}
			case "--accept-plan":
				if i+1 < len(tail) {
					accept = tail[i+1]
					i++
				}
			default:
				return fail(fmt.Errorf("unknown go option %s", tail[i]), 2)
			}
		}
		if err := legacy.RequirePlan(s, accept); err != nil {
			return fail(err, 1)
		}
		res, err := legacy.Go(ctx, s, opts)
		if err != nil {
			return fail(err, 1)
		}
		return emit(res, fmt.Sprintf("go completed until=%v", res["until"]), 0)
	}
	return fail(fmt.Errorf("unsupported legacy command %s", cmd), 2)
}
