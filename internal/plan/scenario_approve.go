package plan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"harness-builder/internal/identity"
	"harness-builder/internal/scenario"
)

// Scenario approvals bind the fixed plan identity to the stage target and
// to the baseline selection. Extending a stage needs another approval.
func (p *Plan) ScenarioApproval(target string) (string, error) {
	switch target {
	case "baseline", "develop", "deliver":
	case "exam":
		return "", errors.New("EXAM_NOT_ISOLATED: blind exams require an independent exam domain; explicit scenarios cannot run exams on this host")
	default:
		return "", errors.New("invalid workflow target")
	}
	return identity.Digest(Object{"scenario_plan": p.ID, "until": target, "scope": p.scopeObject()})
}

func (p *Plan) scopeObject() Object {
	var tasks any
	if len(p.ScenarioScope.Tasks) > 0 {
		tasks = slices.Clone(p.ScenarioScope.Tasks)
	}
	repeats := max(p.ScenarioScope.Repeats, 1)
	return Object{"sandbox": "local", "tasks": tasks, "repeats": repeats}
}

// BaselineSlots returns the baseline task selection and repeat count.
func (p *Plan) BaselineSlots() ([]string, int) {
	if p.Scenario == nil {
		return p.Project.Tasks.Practice, 1
	}
	tasks := p.ScenarioScope.Tasks
	if len(tasks) == 0 {
		tasks = p.Scenario.Practice
	}
	return tasks, max(p.ScenarioScope.Repeats, 1)
}

func (p *Plan) scenarioSummary(raw, samples Object, materials []any) error {
	sc := p.Scenario
	exam := p.Inputs["exam"].(Object)
	limits := p.Inputs["limits"].(Object)
	reruns := exam["invalid_reruns"].(int)
	attempts := func(n int) Object { return Object{"runs": n, "max_runs": n * (1 + reruns)} }
	runs := 0
	if p.ScenarioScope.Target == "baseline" {
		tasks, repeats := p.BaselineSlots()
		runs = len(tasks) * repeats
	}
	developer := Object{"seconds": limits["dev_seconds"]}
	if budget, ok := limits["dev_budget"].(Object); ok {
		for k, v := range budget {
			developer[k] = v
		}
	}
	perRun := Object{"seconds": limits["run_seconds"]}
	if budget, ok := limits["run_budget"].(Object); ok {
		for k, v := range budget {
			perRun[k] = v
		}
	}
	compare, _ := exam["compare"].(Object)
	objects := 1 + len(compare)
	if exam["without_model"] == true {
		objects++
	}
	budget := Object{"check": Object{"runs": 1}, "baseline": attempts(runs), "developer": developer, "per_run": perRun,
		"parallel_runs": limits["parallel_runs"], "delivery_per_nomination": attempts(1),
		"exam": attempts(objects * len(sc.Exam) * exam["repeats"].(int))}
	if sc.Developer["delivery_check"] == "static" {
		budget["delivery_per_nomination"] = Object{"runs": 0, "max_runs": 0}
	}
	scoreSpec, _ := p.Evaluation["score"].(Object)
	field := fmt.Sprint(scoreSpec["file"])
	if key, ok := scoreSpec["key"]; ok {
		field += ":" + fmt.Sprint(key)
	}
	checkSamples, notSelected := Object{}, []any{}
	for tid, value := range samples {
		row := value.(Object)
		digest, err := identity.Digest(row)
		if err != nil {
			return err
		}
		checkSamples[tid] = Object{"expected": Object{"reference": row["score"], "wrong": row["wrong_score"], "nop": row["empty_score"]}, "digest": digest}
	}
	for _, tid := range append(slices.Clone(sc.Practice), sc.Exam...) {
		if samples[tid] == nil {
			notSelected = append(notSelected, tid)
		}
	}
	approval, scopeErr := p.ScenarioApproval(p.ScenarioScope.Target)
	method := p.Method["name"]
	p.Summary = Object{"schema_version": 1, "stage": "evaluation", "ready": false, "issues": []any{},
		"name": filepath.Base(sc.Root), "target": p.ScenarioScope.Target, "method": method, "method_id": p.Method["method_id"],
		"launch_issues": p.Project.Station.LaunchIssues(), "tasks": Object{"practice": len(sc.Practice), "exam": len(sc.Exam)},
		"models":    Object{"solver": sc.Models["solver"], "developer": sc.Models["developer"]},
		"developer": p.Project.Developer.Product, "solver": "native", "budget": budget,
		"scoring": Object{"failure_score": exam["failure_score"], "invalid_reruns": reruns, "aggregate": exam["aggregate"],
			"direction": "higher", "rule": raw["rule"], "field": field},
		"evaluation_id": p.Inputs["evaluation_id"], "experiment_plan": p.ID, "initial_harness": p.Inputs["harness"],
		"checks": slices.Sorted(func(yield func(string) bool) {
			for k := range samples {
				if !yield(k) {
					return
				}
			}
		}), "scope": p.scopeObject(), "materials": materials, "check_samples": checkSamples, "not_selected": notSelected,
		"split": Object{"practice": sc.Practice, "exam": sc.Exam}, "isolation": false, "next_action": "test_evaluation"}
	if scopeErr != nil {
		p.Summary["plan_id"] = nil
		p.Summary["issues"] = []any{Issue("EXAM_NOT_ISOLATED", "exam", scopeErr.Error())}
		p.Summary["next_action"] = "resolve_issues"
		return nil
	}
	p.Summary["plan_id"] = approval
	if sc.Developer["delivery_check"] == "static" {
		p.Summary["delivery_check"] = "static"
	}
	report, reason := p.scenarioValidation(samples)
	if report != nil {
		p.Summary["validation"] = report
	}
	if reason == "" {
		p.Summary["ready"], p.Summary["next_action"] = true, "confirm_plan"
	} else {
		p.Summary["issues"] = []any{Issue(reason, "evaluation.toml", "Verify known scores with plan --test.")}
	}
	return nil
}

func (p *Plan) qualificationKey(samples any) (string, error) {
	return identity.Digest(Object{"evaluation": p.Inputs["evaluation_id"], "samples": samples})
}

// scenarioValidation reads the private qualification marker written by
// TestScenario. It never runs anything.
func (p *Plan) scenarioValidation(samples Object) (Object, string) {
	key, err := p.qualificationKey(samples)
	if err != nil {
		return nil, "VALIDATION_DAMAGED"
	}
	evidence := ScenarioQualification(p.Scenario.Root)
	var pointer struct {
		Complete  bool   `json:"complete"`
		Directory string `json:"directory"`
		Digest    string `json:"digest"`
	}
	if err := readJSON(filepath.Join(evidence, key+".json"), &pointer); errors.Is(err, os.ErrNotExist) {
		return nil, "VALIDATION_REQUIRED"
	} else if err != nil || !pointer.Complete || !filepath.IsLocal(pointer.Directory) {
		return nil, "VALIDATION_DAMAGED"
	}
	var record Object
	if err := readJSON(filepath.Join(evidence, pointer.Directory, "summary.json"), &record); err != nil {
		return nil, "VALIDATION_DAMAGED"
	}
	if digest, err := identity.Digest(record); err != nil || digest != pointer.Digest || record["identity"] != key {
		return nil, "VALIDATION_DAMAGED"
	}
	covered := []any{}
	rows, _ := record["tasks"].([]any)
	for _, r := range rows {
		if row, ok := r.(Object); ok && row["passed"] == true {
			covered = append(covered, row["id"])
		}
	}
	untested := []any{}
	for tid := range p.Scenario.Tasks {
		if samples[tid] == nil {
			untested = append(untested, tid)
		}
	}
	report := Object{"directory": record["directory"], "tasks": rows, "identity": key, "covered": covered, "untested": untested}
	if len(covered) != len(samples) {
		return report, "VALIDATION_FAILED"
	}
	return report, ""
}

func (p *Plan) scenarioRecheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := ResolveScenario(p.Scenario.Root, p.StateDir, p.Executable, p.Method, p.ScenarioScope)
	if err != nil {
		return err
	}
	if current.Inputs == nil || current.ID != p.ID {
		return errors.New("PLAN_CHANGED: inputs changed; preview and test again.")
	}
	if current.Summary["ready"] != true {
		return errors.New("PLAN_CHANGED: validation no longer matches the approved plan")
	}
	return ctx.Err()
}

// InitialHarness names the initial harness inside the frozen scenario.
func (p *Plan) InitialHarness() string {
	if p.Scenario == nil {
		return "harness"
	}
	rel, _ := filepath.Rel(p.Scenario.Root, p.Scenario.InitialHarness)
	return rel
}

// DeveloperCommand is the developer program recorded at freeze time.
func (p *Plan) DeveloperCommand() []string {
	if p.Scenario == nil {
		return []string{p.Executable, "_developer"}
	}
	cmd, _ := p.Scenario.Developer["command"].([]string)
	if cmd == nil {
		if raw, ok := p.Scenario.Developer["command"].([]any); ok {
			for _, item := range raw {
				s, _ := item.(string)
				cmd = append(cmd, s)
			}
		}
	}
	return cmd
}

// Source reports the approved source directory.
func (p *Plan) Source() string {
	if p.Scenario != nil {
		return p.Scenario.Root
	}
	return p.Project.Root
}

var _ = scenario.ConfigName
