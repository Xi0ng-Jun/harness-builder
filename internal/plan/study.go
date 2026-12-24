package plan

import (
	"context"
	"errors"
	"maps"
	"math"
	"path/filepath"
	"slices"

	"harness-builder/internal/identity"
)

// The study parent stores the original inputs, not a runnable optimization.
func (p *Plan) FreezeStudy(ctx context.Context, state string, registered Object) (string, error) {
	id, err := identity.Digest(registered["inputs"])
	if err != nil || id != p.ID || p.Experiment != nil {
		return "", errors.New("study inputs changed")
	}
	return p.freeze(ctx, state, id)
}

// StudyRound derives each arm from the validated base, keeping the original
// project as the recheck authority. A method switch never edits project.toml.
func (p *Plan) StudyRound(method, marker Object, experiencePath, hash string) (*Plan, error) {
	if p.Experiment != nil || p.Inputs["target"] != "deliver" || method["method_id"] != marker["method_id"] || method["name"] != marker["method"] {
		return nil, errors.New("invalid study method or project")
	}
	q := *p
	project := *p.Project
	project.Developer.Method = method["name"].(string)
	q.Project, q.Method, q.studyBase = &project, method, p
	q.Inputs, q.Summary = maps.Clone(p.Inputs), maps.Clone(p.Summary)
	q.Inputs["method_id"], q.Inputs["study_round"] = method["method_id"], marker
	q.Summary["method"], q.Summary["method_id"] = method["name"], method["method_id"]
	if experiencePath != "" {
		if marker["arm"] != "inherited" || hash == "" || filepath.Base(experiencePath) != "experience" {
			return nil, errors.New("unexpected study transfer")
		}
		project.Materials.Paths = append(slices.Clone(project.Materials.Paths), experiencePath)
		q.Inputs["materials"] = append(slices.Clone(p.Inputs["materials"].([]any)), hash)
		q.Inputs["material_files"] = append(slices.Clone(p.Inputs["material_files"].([]any)), Object{"name": "experience", "hash": hash})
	}
	// The development budget stays exact, including fractional seconds. The
	// historical envelope is part of the round identity. Keep it stable for
	// resume even though new rounds no longer pre-run the practice split.
	limits := q.Inputs["limits"].(Object)
	dev := math.Ceil(limits["dev_seconds"].(float64))
	attempt := limits["run_seconds"].(float64) + 2*project.Limits.ScoreSeconds
	seconds := dev + math.Ceil((2*float64(len(project.Tasks.Practice))+6)*attempt) + 300
	if !(dev > 0 && seconds < 1<<33) {
		return nil, errors.New("invalid study time limits")
	}
	q.Experiment = Object{"id": marker["name"], "seconds": int(seconds), "development_seconds": int(dev)}
	q.Inputs["experiment"] = q.Experiment
	id, err := identity.Digest(q.Inputs)
	if err != nil {
		return nil, err
	}
	q.ID, q.Summary["plan_id"] = id, id
	return &q, nil
}
