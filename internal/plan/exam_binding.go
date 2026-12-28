package plan

import (
	"context"
	"errors"

	"harness-builder/internal/identity"
)

// ExamBinding is the part of an approved plan that the independent exam
// domain and the development side must share: the fixed scorer and its
// parameters, the public practice tasks, the initial solver version, the
// solver program and model, and the per-run conditions. Holdout tasks,
// machine identity and upstream endpoints are deliberately excluded, so the
// owner's complete project and the exported public project bind equally.
func (p *Plan) ExamBinding() (Object, error) {
	if p.Project != nil && p.Project.IsBenchmark() {
		return p.benchmarkExamBinding()
	}
	ev, in := p.Evaluation, p.Inputs
	if ev == nil || in == nil {
		return nil, errors.New("unresolved plan")
	}
	tasks, _ := ev["tasks"].(Object)
	checks, _ := in["checks"].(Object)
	groups, _ := ev["groups"].(Object)
	practice := Object{}
	for _, id := range p.Project.Tasks.Practice {
		task, ok := tasks[id]
		if !ok {
			return nil, errors.New("practice task missing from the evaluation")
		}
		practice[id] = Object{"task": task, "check": checks[id], "group": groups[id]}
	}
	limits, _ := in["limits"].(Object)
	exam, _ := in["exam"].(Object)
	if limits == nil || exam == nil {
		return nil, errors.New("unresolved plan limits")
	}
	binding := Object{
		"rule": ev["rule"], "direction": ev["direction"], "options": ev["options"], "grading": ev["grading"],
		"score_seconds": ev["score_seconds"], "practice": practice,
		"harness": in["harness"], "solver": in["products"].(Object)["solver"], "settings": in["settings"],
		"new_verifier": in["new_verifier"],
		"limits":       Object{"run_seconds": limits["run_seconds"], "run_budget": limits["run_budget"], "score_seconds": limits["score_seconds"], "parallel_runs": limits["parallel_runs"]},
		"exam":         Object{"repeats": exam["repeats"], "uses": exam["uses"], "without_model": exam["without_model"], "aggregate": exam["aggregate"], "failure_score": exam["failure_score"], "invalid_reruns": exam["invalid_reruns"]},
	}
	digest, err := identity.Digest(binding)
	if err != nil {
		return nil, err
	}
	return Object{"digest": digest, "fields": binding}, nil
}

// FreezePack snapshots the complete project, holdout tasks included, for the
// exam domain's private store. Development experiments use Freeze instead.
func (p *Plan) FreezePack(ctx context.Context, state string) (string, error) {
	if p.Project != nil && p.Project.IsBenchmark() {
		return p.freezeBenchmarkPack(ctx, state)
	}
	if p.Experiment != nil || p.studyBase != nil || len(p.Project.Tasks.Exam) == 0 {
		return "", errors.New("an exam pack needs a complete project with reserved tasks")
	}
	return p.freeze(ctx, state, p.ID)
}
