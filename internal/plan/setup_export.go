package plan

import "context"

// StageScenario builds below dir the same native scenario an approved
// optimization freezes (tasks/, private/ check samples, practice/, harness/,
// scenario.json, site.json and product.json) and returns its path. Used by
// hb-host setup; the caller owns dir and publishes or removes the result.
func (p *Plan) StageScenario(ctx context.Context, dir string) (string, error) {
	v := verifier{Plan: p}
	if err := v.Prepare(ctx, dir); err != nil {
		return "", err
	}
	if err := p.scenario(ctx, v.scene); err != nil {
		return "", err
	}
	return v.scene, nil
}

// QualifyStaged runs the qualification worker for one task of a scene built
// by StageScenario and writes out/<id>/{qualify.stdout,qualify.stderr,
// result.json}. The caller may replace scene/private/<id>/{reference,wrong}
// beforehand to check a known product or a wrong sample.
func (p *Plan) QualifyStaged(ctx context.Context, scene, out, id string) error {
	v := &verifier{Plan: p, scene: scene}
	return v.Execute(ctx, out, 0, id)
}
