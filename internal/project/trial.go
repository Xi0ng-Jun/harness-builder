package project

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"harness-builder/internal/identity"
)

func (p *Project) capTrial() {
	p.Agent.HoursPerTask = min(p.Agent.HoursPerTask, .05)
	if n, ok := p.Limits.RunBudget["requests"]; !ok || n > 3 {
		p.Limits.RunBudget["requests"] = 3
	}
}

// SelectTrial is applied to a freshly loaded project, after validating both
// sides of its split and before creating any task layout or temporary files.
func (p *Project) SelectTrial(id string) (Object, int, error) {
	index := slices.IndexFunc(p.Cases, func(c Case) bool { return c.ID == id && c.Side == "practice" })
	if index < 0 {
		return nil, 0, errors.New("choose a public practice case, never a reserved case")
	}
	item := p.Cases[index]
	if err := p.checkTrialLocks(item); err != nil {
		return nil, 0, err
	}
	var group any
	if item.Group != "" {
		group = item.Group
	}
	candidate := Object{"source": item.Source, "group": group, "digest": item.Digest, "mode": "paired"}
	if p.PackageProject() {
		delete(candidate, "mode")
		if p.Evaluation.Checks[id] == nil {
			return nil, 0, errors.New("Supply a reference and wrong sample for the selected trial case.")
		}
		p.Evaluation.Checks = Object{id: p.Evaluation.Checks[id]}
	}
	p.Tasks.Practice, p.Tasks.Exam = []string{id}, []string{}
	p.Tasks.Groups = map[string]string{id: item.Group}
	p.Cases = []Case{item}
	p.capTrial()
	return candidate, p.prior, nil
}

func (p *Project) checkTrialLocks(item Case) error {
	legacy := filepath.Join(p.Root, "state")
	if info, err := os.Lstat(legacy); err == nil {
		if !info.IsDir() {
			return errors.New("invalid existing state")
		}
		if err = p.checkTrialLock(legacy, item, true); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	root := filepath.Join(p.Root, ".hb/experiments")
	if real, err := filepath.EvalSymlinks(root); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil || real != root {
		return errors.New("invalid experiment directory")
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if len(name) != 6 {
			continue
		}
		if ok, _ := filepath.Match("[0-9][0-9][0-9][0-9][0-9][0-9]", name); !ok {
			continue
		}
		if !entry.IsDir() {
			return errors.New("invalid experiment directory")
		}
		state := filepath.Join(root, name, "state")
		if err = p.checkTrialLock(state, item, false); err != nil {
			return err
		}
	}
	return nil
}

func (p *Project) checkTrialLock(state string, item Case, legacy bool) error {
	invalid := errors.New("cannot verify locked examination split")
	reserved := errors.New("this task or a relative is reserved by the locked split")
	path := filepath.Join(state, "split.lock.json")
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		if _, err = os.Lstat(filepath.Join(state, "frozen")); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return invalid
	}
	if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
		return invalid
	}
	if _, err := identity.File(path); err != nil {
		return invalid
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return invalid
	}
	var lock struct {
		Hash  string
		Split struct {
			Practice, Exam []string
			Groups         map[string]string
		}
	}
	if _, err = identity.Decode(raw); err != nil || json.Unmarshal(raw, &lock) != nil {
		return invalid
	}
	split := lock.Split
	if split.Exam == nil || split.Practice == nil || split.Groups == nil || identity.SplitLock(split.Practice, split.Exam, split.Groups)["hash"] != lock.Hash {
		return invalid
	}
	var evaluation struct {
		Tasks map[string]struct {
			SourceDigest string `json:"source_digest"`
		}
	}
	if !legacy {
		manifest := filepath.Join(state, "frozen/evaluation.json")
		if _, err := os.Lstat(manifest); err == nil {
			if real, err := filepath.EvalSymlinks(manifest); err != nil || real != manifest {
				return invalid
			}
			if _, err := identity.File(manifest); err != nil {
				return invalid
			}
			data, err := os.ReadFile(manifest)
			if err != nil || json.Unmarshal(data, &evaluation) != nil || evaluation.Tasks == nil {
				return invalid
			}
		} else if p.PackageProject() || !errors.Is(err, os.ErrNotExist) {
			return invalid
		}
	}
	for _, id := range split.Exam {
		group := split.Groups[id]
		if !identifier.MatchString(id) || group == "" {
			return invalid
		}
		if id == item.ID || group == item.Group || group == split.Groups[item.ID] || group == item.ID {
			return reserved
		}
		if legacy {
			i := slices.IndexFunc(p.Cases, func(c Case) bool { return c.ID == id })
			if i < 0 {
				return invalid
			}
			c := p.Cases[i]
			if item.Digest == c.Digest || item.Source == c.Source || item.Group != "" && item.Group == c.Group {
				return reserved
			}
			continue
		}
		dir := filepath.Join(state, "frozen/scenario/tasks", id)
		if evaluation.Tasks != nil {
			entry, ok := evaluation.Tasks[id]
			if !ok || (entry.SourceDigest != "") != p.PackageProject() {
				return invalid
			}
			if entry.SourceDigest == item.Digest {
				return reserved
			}
		}
		source := filepath.Join(dir, "environment/input.txt")
		if p.PackageProject() {
			source = filepath.Join(dir, "environment")
		}
		if real, err := filepath.EvalSymlinks(source); err != nil || real != source {
			return invalid
		}
		var hash string
		if p.PackageProject() {
			hash, err = packageDigest(filepath.Join(dir, "instruction.md"), source)
		} else {
			hash, err = identity.File(source)
		}
		if err != nil {
			return invalid
		}
		if hash == item.Digest {
			return reserved
		}
	}
	return nil
}
