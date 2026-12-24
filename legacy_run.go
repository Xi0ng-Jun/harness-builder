package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
	"harness-builder/internal/scenario"
)

func legacyScope(o legacyOptions) (plan.ScenarioScope, string) {
	scope := plan.ScenarioScope{Target: "deliver", Repeats: o.repeats, Materials: o.materials}
	switch o.cmd {
	case "plan", "go":
		if o.exam {
			scope.Target = "exam"
		} else if o.until != "" {
			scope.Target = o.until
		} else if len(o.tasks) > 0 || o.seen["--repeats"] {
			scope.Target = "baseline"
		}
		if o.cmd == "plan" {
			scope.Tasks = o.tasks
		}
	case "baseline":
		scope.Target = "baseline"
		scope.Tasks = o.tasks
	case "deliver":
		scope.Tasks = o.tasks
	case "exam":
		scope.Target = "exam"
	}
	open := "deliver"
	if o.cmd == "go" || o.cmd == "baseline" {
		open = scope.Target
	}
	return scope, open
}

func legacyPlan(scen, state string, o legacyOptions) (*plan.Plan, error) {
	sc, err := scenario.Load(scen)
	if err != nil {
		return nil, err
	}
	name, _ := sc.Developer["method"].(string)
	if name == "" {
		name = "default"
	}
	method, err := packagedMethod(name)
	if err != nil {
		return nil, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	scope, _ := legacyScope(o)
	return plan.ResolveScenario(scen, state, exe, method, scope)
}

func legacyWrite(io legacyIO, scen, state, kind string, o legacyOptions, raw []string) int {
	if kind == "legacy" {
		return io.fail(errors.New("LEGACY_READ_ONLY: historical experiment has no frozen evaluation"))
	}
	switch o.cmd {
	case "add-material":
		return legacyAddMaterial(io, scen, state, o)
	case "limits":
		return legacyLimits(io, scen, state, o)
	case "check":
		return legacyCheck(io, scen, state, o)
	case "exam":
		return io.fail(errors.New("EXAM_NOT_ISOLATED: blind exams require an independent exam domain (hb-host exam-server under another account); this host cannot hold one for an explicit scenario"))
	}
	p, err := legacyPlan(scen, state, o)
	if err != nil {
		return io.fail(err)
	}
	if o.cmd == "plan" {
		return legacyPreview(io, scen, state, p, o)
	}
	if p.Inputs == nil {
		issue := p.Summary["issues"].([]any)[0].(plan.Object)
		return io.fail(fmt.Errorf("%s: %s", issue["code"], issue["message"]))
	}
	accepted, err := legacyConfirm(io, p, o)
	if err != nil {
		return io.fail(err)
	}
	if p.Summary["ready"] != true {
		issue := p.Summary["issues"].([]any)[0].(plan.Object)
		return io.fail(fmt.Errorf("%s: Validation required: %s", issue["code"], issue["message"]))
	}
	if len(p.Project.Station.LaunchIssues()) != 0 {
		return io.fail(errors.New("MODEL_ENV_REQUIRED: configure the scenario model key and service in the launch environment"))
	}
	saved, err := experiment.ResumeScenario(p)
	if err != nil {
		return io.fail(err)
	}
	if saved != nil {
		saved.Close()
	}
	if o.cmd == "go" && o.detach {
		return legacyDetach(io, raw, accepted)
	}
	return legacyStage(io, p, saved, accepted, o)
}

func legacyConfirm(io legacyIO, p *plan.Plan, o legacyOptions) (string, error) {
	accepted := o.accept
	id, _ := p.Summary["plan_id"].(string)
	if accepted == "" && !io.machine && stdinIsTTY() {
		fmt.Print(describeScenarioPlan(p))
		fmt.Print("Confirm these rules, checks, budgets and scope? [y/N] ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if answer := strings.ToLower(strings.TrimSpace(line)); answer == "y" || answer == "yes" {
			accepted = id
		}
	}
	if accepted == "" {
		return "", errors.New("PLAN_CONFIRMATION_REQUIRED: use plan and confirm with --accept-plan ID")
	}
	if id == "" || accepted != id {
		return "", errors.New("PLAN_CHANGED: the accepted plan no longer matches these inputs or scope")
	}
	return accepted, nil
}

func describeScenarioPlan(p *plan.Plan) string {
	s := p.Summary
	var b strings.Builder
	fmt.Fprintf(&b, "Scenario %v | target %v | method %v\n", s["name"], s["target"], s["method"])
	fmt.Fprintf(&b, "Models: %v\nScope: %v\nBudget: %v\n", s["models"], s["scope"], s["budget"])
	if s["ready"] == true {
		fmt.Fprintf(&b, "Plan ID: %v\n", s["plan_id"])
	} else if issues, ok := s["issues"].([]any); ok && len(issues) > 0 {
		fmt.Fprintf(&b, "Not ready: %v\n", issues[0].(plan.Object)["message"])
	}
	return b.String()
}

func legacyPreview(io legacyIO, scen, state string, p *plan.Plan, o legacyOptions) int {
	if o.test && p.Inputs != nil {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err := p.TestScenario(ctx)
		stop()
		if err != nil {
			return io.fail(err)
		}
	}
	summary := p.Summary
	prefix := []any{"hb-host", "--scenario", scen, "--state", state}
	scope := []any{}
	if o.exam {
		scope = append(scope, "--exam")
	} else if o.until != "" || p.ScenarioScope.Target == "baseline" {
		scope = append(scope, "--until", p.ScenarioScope.Target)
	}
	for _, m := range o.materials {
		scope = append(scope, "--materials", m)
	}
	for _, t := range o.tasks {
		scope = append(scope, "--task", t)
	}
	if o.repeats != 1 {
		scope = append(scope, "--repeats", fmt.Sprint(o.repeats))
	}
	ready := summary["ready"] == true
	launch, _ := summary["launch_issues"].([]any)
	summary["launch_ready"] = ready && len(launch) == 0
	if issues, ok := summary["issues"].([]any); ok && len(issues) > 0 {
		if issues[0].(plan.Object)["code"] == "VALIDATION_REQUIRED" {
			summary["next_command"] = append(append(prefix, "plan", "--test"), scope...)
		}
	} else if ready && len(o.tasks) == 0 && o.repeats == 1 && !o.exam {
		summary["next_command"] = append(append(append(prefix, "go", "--detach"), scope...), "--accept-plan", summary["plan_id"])
	}
	code := 0
	if !ready && (o.test || p.Inputs == nil || summary["issues"].([]any)[0].(plan.Object)["code"] != "VALIDATION_REQUIRED") {
		code = 1
	}
	if io.machine {
		return io.emit(summary, "", code)
	}
	return io.emit(nil, describeScenarioPlan(p), code)
}

func stdinIsTTY() bool {
	info, err := os.Stdin.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}
