package experiment

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	"harness-builder/internal/baseline"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

var baselineRunName = regexp.MustCompile(`^r[0-9]+$`)

// Export only the final valid first-repeat practice slots. Never include
// check, development, delivery or private scoring directories in an archive.
func ArchiveBaseline(root, id string) (Object, error) {
	if !idPattern.MatchString(id) {
		return nil, errors.New("expected a six-digit experiment ID")
	}
	state := StatePath(root, id)
	if real, err := filepath.EvalSymlinks(state); err != nil || real != state {
		return nil, errors.New("missing or linked experiment")
	}
	s := &Session{State: state, Log: filepath.Join(state, "ledger")}
	if err := s.lock(false); err != nil {
		return nil, err
	}
	var f reportFacts
	result, err := readResults(state, false, &f)
	if err != nil {
		return nil, err
	}
	if f.inputs == nil || f.inputs["baseline_import"] != nil || len(f.snapshot) != 64 {
		return nil, errors.New("use an experiment with original baseline runs")
	}
	if _, err = identity.Check(filepath.Join(state, "frozen"), f.inputs, f.planID, f.snapshot); err != nil {
		return nil, err
	}
	practice := []string{}
	for task, side := range f.sides {
		if side == "practice" {
			practice = append(practice, task)
		}
	}
	spec, err := plan.BaselineSpec(f.inputs, practice)
	if err != nil {
		return nil, err
	}
	runs, records := Object{}, map[string]Object{}
	err = s.history(func(kind string, _ int, row Object) error {
		rid := practiceText(row, "run")
		if kind == "run_finished" && row["pool"] == "baseline" && row["area"] == "dev" {
			records[rid] = row
		}
		if kind == "baseline_run" && fmt.Sprint(row["repeat"]) == "1" {
			runs[practiceText(row, "task")] = rid
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(runs) != len(practice) {
		return nil, errors.New("need one complete baseline per practice task")
	}
	parent, err := ensure(root, "private")
	if err != nil {
		return nil, err
	}
	dest := filepath.Join(parent, "baseline")
	if _, err = os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("private/baseline already exists")
	}
	tmp, err := os.MkdirTemp(parent, ".archive-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	for _, task := range practice {
		rid := practiceText(runs, task)
		if !baselineRunName.MatchString(rid) || records[rid] == nil {
			return nil, errors.New("missing baseline run")
		}
		src := filepath.Join(state, "dev/runs", rid)
		dst := filepath.Join(tmp, rid)
		hash, err := identity.ArchiveTree(src)
		if err != nil {
			return nil, err
		}
		if err = os.CopyFS(dst, os.DirFS(src)); err != nil {
			return nil, err
		}
		if actual, err := identity.ArchiveTree(dst); err != nil || actual != hash {
			return nil, changed
		}
		row, err := readBaselineRecord(dst)
		if err != nil || !sameStudy(row, records[rid]) {
			return nil, errors.New("baseline record differs from verified ledger")
		}
	}
	head, err := ledger.Read(s.Log, nil)
	if err != nil || head.Hash != result["ledger"].(Object)["last_hash"] {
		return nil, changed
	}
	if err = store(filepath.Join(tmp, "manifest.json"), Object{"contract": spec.Contract, "runs": runs, "source": Object{"experiment": id, "ledger": head.Hash}}); err != nil {
		return nil, err
	}
	hash, err := identity.ArchiveTree(tmp)
	if err != nil {
		return nil, err
	}
	info, err := baseline.Inspect(tmp, hash, spec)
	if err != nil {
		return nil, err
	}
	if err = os.Rename(tmp, dest); err != nil {
		return nil, err
	}
	return Object{"directory": dest, "baseline_sha256": hash, "baseline_import": info, "next_action": "review_baseline"}, nil
}

func conditionID(inputs Object, seconds any) (string, error) {
	products, _ := inputs["products"].(Object)
	solver, _ := products["solver"].(Object)
	limits, _ := inputs["limits"].(Object)
	if solver == nil || limits == nil {
		return "", errors.New("missing solver conditions")
	}
	return identity.Digest(Object{"evaluation": inputs["evaluation_id"], "solver": solver, "model": solver["model"], "settings": inputs["settings"], "seconds": seconds, "budget": limits["run_budget"]})
}

func readBaselineRecord(folder string) (Object, error) {
	path := filepath.Join(folder, "record.json")
	if _, err := identity.File(path); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	v, err := identity.Decode(raw)
	row, ok := v.(Object)
	if err != nil || !ok {
		return nil, errors.New("invalid baseline record")
	}
	return row, nil
}

func copyBaselineRun(src, dest string, write bool) error {
	expected, err := identity.ArchiveTree(src)
	if err != nil {
		return err
	}
	if _, err = os.Lstat(dest); errors.Is(err, os.ErrNotExist) && write {
		tmp, err := os.MkdirTemp(filepath.Dir(dest), ".baseline-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		if err = os.CopyFS(tmp, os.DirFS(src)); err != nil {
			return err
		}
		if got, err := identity.ArchiveTree(tmp); err != nil || got != expected {
			return errors.New("baseline changed while copying")
		}
		if err = os.Rename(tmp, dest); err != nil {
			return err
		}
	}
	if got, err := identity.ArchiveTree(dest); err != nil || got != expected {
		return fmt.Errorf("imported run changed: %s", filepath.Base(dest))
	}
	if write {
		return seal(dest)
	}
	return nil
}

// Only the approved writer may finish an interrupted import. Verify and seal
// use the same checks without creating directories or repairing receipts.
func (s *Session) importBaseline(inputs Object, tasks []string, write bool) error {
	if _, exists := inputs["baseline_import"]; !exists {
		return nil
	}
	info, ok := inputs["baseline_import"].(Object)
	if !ok {
		return errors.New("invalid baseline approval")
	}
	archive := filepath.Join(s.State, "frozen/baseline")
	spec, err := plan.BaselineSpec(inputs, tasks)
	if err != nil {
		return err
	}
	got, err := baseline.Inspect(archive, practiceText(info, "sha256"), spec)
	if err != nil {
		return err
	}
	if !sameStudy(got, info) {
		return errors.New("baseline differs from approved receipt")
	}
	condition, err := conditionID(inputs, spec.Seconds)
	if err != nil {
		return err
	}
	finished, indexed := map[string]Object{}, map[string]Object{}
	var prior Object
	err = s.history(func(kind string, _ int, d Object) error {
		id := practiceText(d, "run")
		switch kind {
		case "run_finished":
			if d["area"] == "dev" {
				if finished[id] != nil {
					return errors.New("duplicate practice run")
				}
				finished[id] = d
			}
		case "baseline_run":
			if indexed[id] != nil {
				return errors.New("duplicate imported slot")
			}
			indexed[id] = d
		case "baseline_imported":
			if prior != nil || !sameStudy(d, info) {
				return errors.New("baseline import receipt changed")
			}
			prior = d
		case "dev_session_started", "check_started":
			if prior == nil {
				return errors.New("development began before import")
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if prior != nil {
		write = false
	}
	if !write && prior == nil {
		return errors.New("missing baseline receipt")
	}
	if write {
		if _, err = ensure(s.State, "dev/runs"); err != nil {
			return err
		}
	}
	runs, _ := info["runs"].(Object)
	exam, _ := inputs["exam"].(Object)
	for _, task := range tasks {
		id := practiceText(runs, task)
		src := filepath.Join(archive, id)
		dest := filepath.Join(s.State, "dev/runs", id)
		row, err := readBaselineRecord(src)
		if err != nil {
			return err
		}
		origin := Object{"archive": info["sha256"], "run": id}
		row["condition_id"], row["shortened"], row["failure_score"], row["imported"] = condition, false, exam["failure_score"], origin
		slot := Object{"task": task, "repeat": 1, "attempt": 1, "area": "dev", "run": id, "version": "v0", "invalid": "valid", "imported": origin}
		if finished[id] != nil && !sameStudy(finished[id], row) || indexed[id] != nil && !sameStudy(indexed[id], slot) || indexed[id] != nil && finished[id] == nil {
			return fmt.Errorf("conflicting baseline record %s", id)
		}
		if !write && (finished[id] == nil || indexed[id] == nil) {
			return fmt.Errorf("incomplete baseline %s", id)
		}
		if err = copyBaselineRun(src, dest, write && finished[id] == nil); err != nil {
			return err
		}
		if indexed[id] == nil {
			batch := []event{}
			if finished[id] == nil {
				batch = append(batch, event{"run_finished", row})
			}
			if err = s.append(append(batch, event{"baseline_run", slot})...); err != nil {
				return err
			}
		}
		delete(indexed, id)
	}
	if len(indexed) > 0 {
		return errors.New("unexpected baseline slot")
	}
	if prior == nil {
		return s.append(event{"baseline_imported", info})
	}
	return nil
}
