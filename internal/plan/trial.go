package plan

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"harness-builder/internal/identity"
	"harness-builder/internal/project"
	"harness-builder/internal/window"
)

// Trial approvals are single use. An ordinary evaluation or optimization ID
// cannot authorize disclosure, even for a project with only one public case.
type Trial struct {
	Plan      *Plan
	ID, Task  string
	Candidate Object
	HasExam   bool
}

func ResolveTrial(root, given string, method Object, task string) (*Trial, error) {
	p, err := project.Load(root, given)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, errors.New("unsupported project configuration; see hb-host guide")
	}
	return TrialDraft(p, method, task)
}

func TrialDraft(p *project.Project, method Object, task string) (*Trial, error) {
	hasExam := len(p.ExamTasks()) > 0
	candidate, prior, err := p.SelectTrial(task)
	if err != nil {
		return nil, err
	}
	plan, err := resolveProject(p, method)
	if err != nil {
		return nil, err
	}
	var deadline any
	if p.Deadline != 0 {
		deadline = p.Deadline
	}
	id, err := identity.Digest(Object{"trial": plan.Inputs, "case": candidate, "prior": prior, "deadline": deadline})
	if err != nil {
		return nil, err
	}
	return &Trial{Plan: plan, ID: id, Task: task, Candidate: candidate, HasExam: hasExam}, nil
}

func (t *Trial) Proposal() Object {
	var deadline any
	if end := t.Plan.Project.Deadline; end != 0 {
		deadline = window.Text(end)
	}
	return Object{"schema_version": 1, "stage": "try", "plan_id": t.ID, "task": t.Task, "runs": 1, "model": t.Plan.Project.Agent.Model, "budget": t.Plan.Project.Budget()["per_run"], "deadline": deadline, "has_exam": t.HasExam, "next_action": "confirm_trial"}
}

func (t *Trial) Recheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p := t.Plan.Project
	current, err := ResolveTrial(p.Root, p.Station.Path, t.Plan.Method, t.Task)
	if err != nil {
		return err
	}
	if current.ID != t.ID || current.HasExam != t.HasExam || current.Plan.Project.SourceDigest != p.SourceDigest || current.Plan.Project.Station.Digest != p.Station.Digest {
		return errors.New("PLAN_CHANGED: trial changed or already used; confirm a fresh single attempt")
	}
	return ctx.Err()
}

func (t *Trial) Stage(ctx context.Context, dir string) (string, error) {
	v := verifier{Plan: t.Plan}
	if len(v.Session.Order) != 1 || v.Session.Sides[t.Task] != "practice" || v.Inputs["target"] != "try" {
		return "", errors.New("expected exactly one public trial task")
	}
	if err := v.Prepare(ctx, dir); err != nil {
		return "", err
	}
	if err := v.initial(filepath.Join(v.scene, "harness")); err != nil {
		return "", err
	}
	if err := v.checkStaged(ctx); err != nil {
		return "", err
	}
	if err := os.RemoveAll(filepath.Join(v.scene, "private")); err != nil {
		return "", err
	}
	if err := readOnly(v.scene); err != nil {
		return "", err
	}
	return v.scene, nil
}
