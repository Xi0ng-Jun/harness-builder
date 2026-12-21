package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"harness-builder/internal/gateway"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

// Pack is the exam domain's frozen copy of a complete project, holdout tasks
// and private grading data included. Only the exam server constructs packs;
// development sessions never hold one and their runtimes refuse holdout tasks.
type Pack struct {
	Dir      string
	Plan     *plan.Plan
	Binding  Object
	snapshot string
}

var sittingName = regexp.MustCompile(`^s[0-9]{6}$`)

func writable(root string) {
	filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if err == nil && e.IsDir() {
			return os.Chmod(path, 0700)
		}
		return err
	})
}

// CreatePack freezes p into dir, which must not exist yet. The pack is
// published atomically so a failed import never leaves a partial pack.
func CreatePack(ctx context.Context, p *plan.Plan, dir, version string) (*Pack, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("pack directory must be absolute")
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("pack already exists")
	}
	binding, err := p.ExamBinding()
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".pack-")
	if err != nil {
		return nil, err
	}
	defer func() {
		writable(tmp)
		os.RemoveAll(tmp)
	}()
	s := &Session{Plan: p, State: tmp, Log: filepath.Join(tmp, "ledger")}
	if err = os.Mkdir(s.Log, 0700); err != nil {
		return nil, err
	}
	reg := Object{"plan_id": p.ID, "inputs": p.Inputs, "binding": binding["digest"], "tasks": p.Project.Tasks.Exam, "practice": p.Project.Tasks.Practice, "project": p.Project.Root}
	if err = s.append(event{"pack_registered", reg}); err != nil {
		return nil, err
	}
	if s.snapshot, err = p.FreezePack(ctx, tmp); err != nil {
		return nil, err
	}
	if err = s.initializeAt(version, dir); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = os.Rename(tmp, dir); err != nil {
		return nil, err
	}
	return OpenPack(p, dir)
}

// OpenPack binds a re-resolved owner plan to an existing pack. Any change to
// the project after packing changes the plan ID and is refused.
func OpenPack(p *plan.Plan, dir string) (*Pack, error) {
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
		return nil, errors.New("pack unavailable or linked")
	}
	var reg struct {
		PlanID  string `json:"plan_id"`
		Binding string
	}
	snapshot, first := "", true
	_, err := ledger.Read(filepath.Join(dir, "ledger"), func(r ledger.Record) error {
		switch {
		case first:
			first = false
			if r.Kind != "pack_registered" || json.Unmarshal(r.Data, &reg) != nil {
				return errors.New("not an exam pack")
			}
		case r.Kind == "evaluation_frozen":
			var v struct {
				Hash string `json:"snapshot_hash"`
			}
			if snapshot != "" || json.Unmarshal(r.Data, &v) != nil || len(v.Hash) != 64 {
				return errors.New("invalid pack snapshot record")
			}
			snapshot = v.Hash
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	binding, err := p.ExamBinding()
	if err != nil {
		return nil, err
	}
	if reg.PlanID != p.ID || reg.Binding != binding["digest"] || snapshot == "" {
		return nil, errors.New("PACK_CHANGED: the owner project no longer matches this pack")
	}
	s := &Session{Plan: p, State: dir, Log: filepath.Join(dir, "ledger"), snapshot: snapshot}
	if err = s.verifySnapshot(); err != nil {
		return nil, fmt.Errorf("pack snapshot: %w", err)
	}
	return &Pack{Dir: dir, Plan: p, Binding: binding, snapshot: snapshot}, nil
}

// ScenarioHash identifies the frozen grading scenario used for every sitting.
func (pk *Pack) ScenarioHash() (string, error) {
	return identity.Tree(filepath.Join(pk.Dir, "frozen/scenario"))
}

// Sitting is one exam over the pack, with its own ledger, gateway log and runs.
type Sitting struct {
	*Runtime
	Name string
}

// OpenSitting takes the sitting's exclusive locks and starts a private
// gateway whose exam pool cannot be refreshed by restarting the server.
func (pk *Pack) OpenSitting(ctx context.Context, name string) (*Sitting, error) {
	if !sittingName.MatchString(name) {
		return nil, errors.New("invalid sitting name")
	}
	root := filepath.Join(pk.Dir, "sittings")
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	state := filepath.Join(root, name)
	if err := os.Mkdir(state, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(state); err != nil || real != state {
		return nil, errors.New("invalid sitting directory")
	}
	s := &Session{Plan: pk.Plan, State: state, Log: filepath.Join(state, "ledger"), snapshot: pk.snapshot}
	if err := os.Mkdir(s.Log, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := s.lock(true); err != nil {
		return nil, err
	}
	r, err := s.startExamGateway(ctx, filepath.Join(pk.Dir, "frozen/scenario"))
	if err != nil {
		s.Close()
		return nil, err
	}
	r.examDomain = true
	return &Sitting{Runtime: r, Name: name}, nil
}

func (st *Sitting) Close() {
	st.Runtime.Stop()
	st.Session.Close()
}

func (s *Session) startExamGateway(ctx context.Context, scene string) (*Runtime, error) {
	cfg, err := endpoints(s.Plan.Project.Station.Models)
	if err != nil {
		return nil, err
	}
	cfg.Log = filepath.Join(s.State, "model-requests.jsonl")
	if info, err := os.Lstat(cfg.Log); err == nil {
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return nil, errors.New("invalid usage log")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	cfg.Lifetime = ctx
	g, err := gateway.New(cfg)
	if err != nil {
		cancel()
		return nil, err
	}
	settled := int64(0)
	if _, err = ledger.Read(s.Log, func(r ledger.Record) error {
		if r.Kind != "run_finished" && r.Kind != "run_aborted" {
			return nil
		}
		var v struct {
			Pool  string
			Usage struct{ Requests int64 }
		}
		if err := json.Unmarshal(r.Data, &v); err != nil {
			return err
		}
		if v.Pool == "exam" {
			settled += v.Usage.Requests
		}
		return nil
	}); err != nil && !errors.Is(err, ledger.ErrMissing) {
		cancel()
		return nil, err
	}
	// A restarted server must not forget settled exam usage.
	if g.PoolUsage("exam")["requests"].(int64) < settled {
		cancel()
		return nil, errors.New("model request log is missing settled exam usage")
	}
	url, err := g.Start()
	if err != nil {
		cancel()
		return nil, err
	}
	stopping, stopWork := context.WithCancel(context.Background())
	return &Runtime{Session: s, ctx: ctx, cancel: cancel, proxy: g, url: url, scene: scene, stopping: stopping, stopWork: stopWork}, nil
}
