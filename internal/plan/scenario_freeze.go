package plan

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"harness-builder/internal/identity"
)

// freezeScenario copies the approved scenario, the public practice files and
// the approved materials into state/frozen. Later stages run only from it.
func (p *Plan) freezeScenario(ctx context.Context, state, accepted string) (string, error) {
	if p.ID != accepted {
		return "", errors.New("PLAN_CHANGED: expected an approved scenario plan")
	}
	if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return "", errors.New("Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.")
	}
	if actual, err := filepath.EvalSymlinks(state); err != nil || actual != state || !filepath.IsAbs(state) {
		return "", errors.New("invalid experiment directory")
	}
	dest := filepath.Join(state, "frozen")
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("Unrecorded frozen inputs; preserve this state and use a new experiment")
	}
	if err := p.scenarioRecheck(ctx); err != nil {
		return "", err
	}
	stage, err := os.MkdirTemp(state, ".freezing-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	sc := p.Scenario
	source, err := identity.Tree(sc.Root)
	if err != nil {
		return "", err
	}
	scene := filepath.Join(stage, "scenario")
	if err = copyTree(sc.Root, scene); err != nil {
		return "", err
	}
	if got, err := identity.Tree(scene); err != nil || got != source {
		return "", errors.New("Prepared scenario differs from the approved inputs")
	}
	practice := filepath.Join(stage, "practice")
	if err = os.Mkdir(practice, 0700); err != nil {
		return "", err
	}
	for _, tid := range sc.Practice {
		folder := filepath.Join(practice, tid)
		if files := sc.Tasks[tid].Files; files != "" {
			err = copyTree(files, folder)
		} else {
			err = os.Mkdir(folder, 0700)
		}
		if err != nil {
			return "", err
		}
	}
	files := p.Inputs["material_files"].([]any)
	for i, src := range p.scenarioFolders {
		copy := filepath.Join(stage, "materials", fmt.Sprintf("%06d", i), filepath.Base(src))
		if err = copyTree(src, copy); err != nil {
			return "", err
		}
		if got, err := identity.Tree(copy); err != nil || got != files[i].(Object)["hash"] {
			return "", errors.New("Materials changed during approval")
		}
	}
	if len(p.scenarioFolders) == 0 {
		if err = os.Mkdir(filepath.Join(stage, "materials"), 0700); err != nil {
			return "", err
		}
	}
	validation, _ := p.Summary["validation"].(Object)
	for name, data := range map[string]Object{"method": p.Method, "evaluation": p.Evaluation, "validation": validation} {
		if err = writeRecord(filepath.Join(stage, name+".json"), data); err != nil {
			return "", err
		}
	}
	if err = p.scenarioRecheck(ctx); err != nil {
		return "", err
	}
	hash, err := identity.Check(stage, p.Inputs, accepted, "")
	if err != nil {
		return "", err
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}
	if err = os.Rename(stage, dest); err != nil {
		return "", err
	}
	if err = readOnly(dest); err != nil {
		return "", err
	}
	return identity.Check(dest, p.Inputs, accepted, hash)
}
