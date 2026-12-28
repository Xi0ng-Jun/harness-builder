package plan

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
)

func copyFile(src, dest string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("expected a regular input")
	}
	if err = os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return err
	}
	mode := os.FileMode(0600)
	if info.Mode()&0111 != 0 {
		mode = 0700
	}
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

func matchTree(path string, want any) error {
	got, err := identity.Tree(path)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("PLAN_CHANGED: %s differs from preview", filepath.Base(path))
	}
	return nil
}

func (p *Plan) initial(dir string) error {
	return p.editable.stage(dir)
}

func (p *Plan) copyMaterials(ctx context.Context, stage string) error {
	root := filepath.Join(stage, "materials")
	if err := os.Mkdir(root, 0700); err != nil {
		return err
	}
	for i, src := range materialPaths(p.Project) {
		if strings.HasPrefix(stage, src+"/") {
			return errors.New("materials overlap experiment state")
		}
		dest := filepath.Join(root, fmt.Sprintf("%06d", i), filepath.Base(src))
		err := filepath.WalkDir(src, func(path string, e os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err = ctx.Err(); err != nil {
				return err
			}
			if e.Name() == "__pycache__" {
				if e.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			rel, err := filepath.Rel(src, path)
			if err != nil {
				return err
			}
			if e.IsDir() {
				return os.MkdirAll(filepath.Join(dest, rel), 0700)
			}
			if rel == "." {
				rel = e.Name()
			}
			return copyFile(path, filepath.Join(dest, rel))
		})
		if err != nil {
			return err
		}
		if err = matchTree(dest, p.Inputs["materials"].([]any)[i]); err != nil {
			return err
		}
	}
	return nil
}

func writeRecord(path string, data Object) error {
	raw, err := identity.Canonical(data)
	if err != nil {
		return err
	}
	return configfile.Create(path, append(raw, '\n'))
}

// Whitelist public files. New private task fields must never implicitly become
// developer inputs when the task layout changes.
func (p *Plan) scenario(ctx context.Context, scene string) error {
	if err := p.initial(filepath.Join(scene, "harness")); err != nil {
		return err
	}
	rows := []any{}
	for _, id := range p.Session.Tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := Object{"id": id, "group": p.Evaluation["groups"].(Object)[id]}
		if p.Session.Sides[id] == "practice" {
			row["files"] = "practice/" + id
			for _, name := range []string{"instruction.md", "task.toml"} {
				if err := copyFile(filepath.Join(scene, "tasks", id, name), filepath.Join(scene, "practice", id, name)); err != nil {
					return err
				}
			}
			public := os.DirFS(filepath.Join(scene, "tasks", id, "environment"))
			if err := os.CopyFS(filepath.Join(scene, "practice", id, "environment"), public); err != nil {
				return err
			}
		}
		rows = append(rows, row)
	}
	commands := Object{}
	for _, op := range []string{"run", "score", "enter", "invalid"} {
		commands[op] = []string{p.Executable, "_worker", op}
	}
	cfg := Object{
		"tasks": rows, "split": p.Evaluation["split"], "commands": commands,
		"score": Object{"file": "score.json", "key": "score"}, "initial_harness": "harness",
		"limits": p.Inputs["limits"], "models": p.Summary["models"], "exam": p.Inputs["exam"],
		"developer":       Object{"command": []string{p.Executable, "_developer"}, "product": p.Project.Developer.Product, "method": p.Project.Developer.Method, "method_id": p.Inputs["method_id"], "backend": "trusted-native"},
		"solver_settings": p.Inputs["settings"],
	}
	return writeRecord(filepath.Join(scene, "scenario.json"), cfg)
}

func readOnly(root string) error {
	return filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return errors.New("unexpected link or special file in snapshot")
		}
		return os.Chmod(path, info.Mode().Perm()&^0222)
	})
}

// Freeze is called under the exclusive experiment lock. A private sibling
// staging directory keeps failed copies out of the published experiment.
func (p *Plan) Freeze(ctx context.Context, state, accepted string) (string, error) {
	if p.Experiment == nil {
		return "", errors.New("PLAN_CHANGED: expected an approved optimization")
	}
	if p.Scenario != nil {
		return p.freezeScenario(ctx, state, accepted)
	}
	return p.freeze(ctx, state, accepted)
}

func (p *Plan) freeze(ctx context.Context, state, accepted string) (string, error) {
	if p.Project != nil && p.Project.IsBenchmark() {
		return p.freezeBenchmark(ctx, state, accepted, false)
	}
	if p.ID != accepted || p.Inputs["target"] != "deliver" {
		return "", errors.New("PLAN_CHANGED: expected an approved optimization")
	}
	if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return "", errors.New("Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.")
	}
	if actual, err := filepath.EvalSymlinks(state); err != nil || actual != state || !filepath.IsAbs(state) {
		return "", errors.New("invalid experiment directory")
	}
	dest := filepath.Join(state, "frozen")
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("unrecorded frozen inputs; preserve this state and use a new experiment")
	}
	if err := p.Recheck(ctx); err != nil {
		return "", err
	}
	report := p.Session.Read()
	if report.Reason != "" {
		return "", errors.New(report.Reason)
	}
	stage, err := os.MkdirTemp(state, ".freezing-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	v := verifier{Plan: p}
	if err = v.Prepare(ctx, stage); err != nil {
		return "", err
	}
	if err = p.scenario(ctx, v.scene); err != nil {
		return "", err
	}
	if err = p.copyMaterials(ctx, stage); err != nil {
		return "", err
	}
	if info, ok := p.Inputs["baseline_import"].(Object); ok {
		archive := filepath.Join(stage, "baseline")
		if err = os.CopyFS(archive, os.DirFS(filepath.Join(p.Project.Root, "private/baseline"))); err != nil {
			return "", err
		}
		if hash, err := identity.ArchiveTree(archive); err != nil || hash != info["sha256"] {
			return "", errors.New("baseline changed while freezing")
		}
	}
	for name, data := range map[string]Object{"method": p.Method, "evaluation": p.Evaluation, "validation": report.Report} {
		if err = writeRecord(filepath.Join(stage, name+".json"), data); err != nil {
			return "", err
		}
	}
	if err = v.Recheck(ctx); err != nil {
		return "", err
	}
	if latest := p.Session.Read(); latest.Reason != "" || latest.Report["directory"] != report.Report["directory"] {
		return "", errors.New("qualification changed during approval")
	}
	// Samples are needed for qualification, not for executing the fixed scorer.
	if err = os.RemoveAll(filepath.Join(v.scene, "private")); err != nil {
		return "", err
	}
	if err = os.Rename(v.scene, filepath.Join(stage, "scenario")); err != nil {
		return "", err
	}
	if err = p.freezeAssets(ctx, stage); err != nil {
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
