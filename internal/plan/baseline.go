package plan

import (
	"errors"
	"os"
	"path/filepath"

	"harness-builder/internal/baseline"
	"harness-builder/internal/identity"
)

// File projects bind the same solver and scoring inputs as a scenario, using
// their approved projections rather than generated paths or developer budgets.
func BaselineSpec(inputs Object, practice []string) (baseline.Spec, error) {
	limits, _ := inputs["limits"].(Object)
	products, _ := inputs["products"].(Object)
	settings, _ := inputs["settings"].(Object)
	harness, _ := inputs["harness"].(string)
	if len(practice) == 0 || len(harness) != 64 || products["solver"] == nil || limits["run_seconds"] == nil || settings == nil {
		return baseline.Spec{}, errors.New("incomplete baseline contract")
	}
	contract, err := identity.Digest(Object{"evaluation": inputs["evaluation_id"], "solver": products["solver"], "initial": harness, "exam": inputs["exam"], "settings": settings, "budget": limits["run_budget"], "seconds": limits["run_seconds"], "score_seconds": limits["score_seconds"]})
	return baseline.Spec{Contract: contract, Harness: harness, ScoreFile: "score.json", ScoreKey: "score", Practice: practice, Settings: settings, Seconds: limits["run_seconds"]}, err
}

func (p *Plan) bindBaseline() error {
	expected := p.Project.Evaluation.Baseline
	folder := filepath.Join(p.Project.Root, "private/baseline")
	if expected == "" {
		if _, err := os.Lstat(folder); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		return errors.New("private/baseline requires explicit evaluation.baseline_sha256")
	}
	if p.Inputs["target"] != "deliver" {
		return errors.New("single public trials cannot import baselines")
	}
	spec, err := BaselineSpec(p.Inputs, p.Project.Tasks.Practice)
	if err != nil {
		return err
	}
	info, err := baseline.Inspect(folder, expected, spec)
	if err != nil {
		return err
	}
	p.Inputs["baseline_import"], p.Summary["baseline_import"] = info, info
	p.Summary["budget"].(Object)["baseline"] = Object{"runs": 0, "max_runs": 0, "reused": len(spec.Practice)}
	p.ID, err = identity.Digest(p.Inputs)
	p.Summary["plan_id"] = p.ID
	return err
}
