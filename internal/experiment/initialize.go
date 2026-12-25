package experiment

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"time"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
)

func (s *Session) split() Object {
	tasks := s.Plan.Project.Tasks
	examTasks := s.Plan.Project.ExamTasks()
	groups := map[string]string{}
	evGroups, _ := s.Plan.Evaluation["groups"].(Object)
	for _, id := range s.Plan.Session.Tasks {
		groups[id] = evGroups[id].(string)
	}
	for _, id := range examTasks {
		if groups[id] == "" {
			if g, ok := evGroups[id].(string); ok && g != "" {
				groups[id] = g
			} else {
				groups[id] = id
			}
		}
	}
	return identity.SplitLock(tasks.Practice, examTasks, groups)
}

func (s *Session) verifyInitial() error {
	path := filepath.Join(s.State, "split.lock.json")
	if _, err := identity.File(path); err != nil {
		return err
	}
	locked, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	expected, err := identity.Canonical(s.split())
	if err != nil || !bytes.Equal(locked, expected) {
		return errors.New("locked split changed")
	}
	v0 := filepath.Join(s.State, "harness/versions/v0")
	if path, err := filepath.EvalSymlinks(v0); err != nil || path != v0 {
		return errors.New("invalid initial harness directory")
	}
	if digest, err := identity.Tree(v0); err != nil || digest != s.Plan.Inputs["harness"] {
		return errors.New("initial harness changed")
	}
	return nil
}

func (s *Session) initialize(version string) error {
	return s.initializeAt(version, s.State)
}

func (s *Session) initializeAt(version, published string) error {
	p := s.Plan
	scene := filepath.Join(s.State, "frozen/scenario")
	config, err := os.ReadFile(filepath.Join(scene, "scenario.json"))
	if err != nil {
		return err
	}
	cfg, err := identity.Decode(config)
	if err != nil {
		return err
	}
	digest, err := identity.Tree(scene)
	if err != nil {
		return err
	}
	split := s.split()
	raw, err := identity.Canonical(split)
	if err != nil {
		return err
	}
	if err = configfile.Create(filepath.Join(s.State, "split.lock.json"), raw); err != nil {
		return err
	}
	if err = s.writeInitialLockFile(digest, split); err != nil {
		return err
	}
	v0 := filepath.Join(s.State, "harness/versions/v0")
	for _, name := range []string{"harness", "harness/versions", "harness/versions/v0"} {
		if err = os.Mkdir(filepath.Join(s.State, name), 0700); err != nil {
			return err
		}
	}
	if err = os.CopyFS(v0, os.DirFS(filepath.Join(scene, p.InitialHarness()))); err != nil {
		return err
	}
	if err = filepath.WalkDir(v0, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		return os.Chmod(path, info.Mode().Perm()&0500)
	}); err != nil {
		return err
	}
	meta := Object{"version": "v0", "hash": p.Inputs["harness"], "note": "initial harness", "created": time.Now().UTC().Format("2006-01-02T15:04:05-07:00")}
	raw, err = identity.Canonical(meta)
	if err != nil {
		return err
	}
	if err = configfile.Create(v0+".json", raw); err != nil {
		return err
	}
	if err = s.verifySnapshot(); err != nil {
		return err
	}
	frozen := Object{
		"evaluation_id": p.Inputs["evaluation_id"], "hb_version": version, "program": p.Summary["program"],
		"method_id": p.Inputs["method_id"], "snapshot_hash": s.snapshot, "protocol": p.Method["protocol"],
		"developer_command": p.DeveloperCommand(), "source": p.Source(),
	}
	return s.append(event{"split_locked", split}, event{"scenario", Object{"hash": digest, "config": cfg, "path": filepath.Join(published, "frozen/scenario")}},
		event{"harness_saved", meta}, event{"evaluation_frozen", frozen},
		event{"plan_accepted", Object{"plan_id": p.ID, "inputs": p.Inputs, "target": "deliver", "budget_change": Object{}}})
}
