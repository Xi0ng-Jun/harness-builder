// Package experiment owns the approved window, exclusive locks and recovery
// of a standalone paired optimization. Previews never write to the ledger.
package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

type Object = plan.Object

type Session struct {
	Plan           *plan.Plan
	State, Log     string
	Deadline       time.Time
	snapshot, head string
	locks          []*os.File
	target         string
	saveMu         sync.Mutex
}

var idPattern = regexp.MustCompile(`^[0-9]{6}$`)
var busy = errors.New("ALREADY_RUNNING: experiment is in use")
var expired = errors.New("TIME_LIMIT: experiment expired; review results before a new optimize")
var changed = errors.New("PLAN_CHANGED: cannot resume changed inputs; start a new experiment")

func StatePath(root, id string) string {
	return filepath.Join(root, ".hb", "experiments", id, "state")
}

func LatestState(root string) (string, string, error) {
	base := filepath.Join(root, ".hb", "experiments")
	if real, err := filepath.EvalSymlinks(base); errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	} else if err != nil || real != base {
		return "", "", errors.New("invalid experiment directory")
	}
	entries, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	best := ""
	for _, entry := range entries {
		if entry.IsDir() && idPattern.MatchString(entry.Name()) && entry.Name() > best {
			best = entry.Name()
		}
	}
	if best == "" {
		return "", "", nil
	}
	return best, StatePath(root, best), nil
}

func location(p *plan.Plan, id string) *Session {
	if p.Scenario != nil {
		return &Session{Plan: p, State: p.StateDir, Log: filepath.Join(p.StateDir, "ledger")}
	}
	state := filepath.Join(p.Project.Root, ".hb", "experiments", id, "state")
	return &Session{Plan: p, State: state, Log: filepath.Join(state, "ledger")}
}

func (s *Session) Close() {
	for _, f := range s.locks {
		f.Truncate(0)
		f.Close()
	}
	s.locks = nil
}

func (s *Session) lock(write bool) error {
	return s.lockFiles(write, "go.lock", "busy.lock")
}

func (s *Session) lockFiles(write bool, names ...string) error {
	flags, mode := os.O_RDONLY, syscall.LOCK_SH
	if write {
		flags = os.O_CREATE | os.O_RDWR
		mode = syscall.LOCK_EX
	}
	for _, name := range names {
		f, err := os.OpenFile(filepath.Join(s.State, name), flags|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0600)
		if !write && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			f.Close()
			return errors.New("invalid experiment lock")
		}
		if err = syscall.Flock(int(f.Fd()), mode|syscall.LOCK_NB); err != nil {
			f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return busy
			}
			return err
		}
		if !write {
			f.Close()
			continue
		}
		s.locks = append(s.locks, f)
		if err = f.Truncate(0); err != nil {
			return err
		}
		what := "preparing"
		if name == "go.lock" {
			what = "go"
		} else if name == "study.lock" {
			what = "study"
		}
		if err = json.NewEncoder(f).Encode(Object{"pid": os.Getpid(), "what": what}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) activity(what string) error {
	if len(s.locks) != 2 {
		return errors.New("experiment lock released")
	}
	data, err := json.Marshal(Object{"pid": os.Getpid(), "what": what})
	if err != nil {
		return err
	}
	f := s.locks[1]
	if _, err = f.WriteAt(append(data, '\n'), 0); err != nil {
		return err
	}
	return f.Truncate(int64(len(data) + 1))
}

// Resume reads the logical head including any journaled suffix. Binding that
// exact head again under lock prevents approval racing a later writer.
func Resume(p *plan.Plan, id string) (*Session, error) {
	if !idPattern.MatchString(id) {
		return nil, errors.New("expected a six-digit experiment ID")
	}
	s := location(p, id)
	if path, err := filepath.EvalSymlinks(s.Log); err != nil || path != s.Log {
		return nil, errors.New("experiment unavailable or linked")
	}
	if err := s.lock(false); err != nil {
		return nil, err
	}
	if err := s.inspect(id); err != nil {
		return nil, err
	}
	return s, nil
}

// ResumeScenario reads an explicit --state experiment without writing. It
// returns (nil, nil) when no experiment has been started there yet.
func ResumeScenario(p *plan.Plan) (*Session, error) {
	if p == nil || p.Scenario == nil {
		return nil, errors.New("expected an explicit scenario plan")
	}
	s := location(p, plan.ScenarioExperimentID)
	if _, err := os.Lstat(filepath.Join(s.Log, "ledger.jsonl")); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Lstat(s.Log); err == nil {
			return nil, errors.New("LEGACY_READ_ONLY: historical experiment has no frozen evaluation")
		}
		return nil, nil
	}
	if path, err := filepath.EvalSymlinks(s.Log); err != nil || path != s.Log {
		return nil, errors.New("experiment unavailable or linked")
	}
	if err := s.lock(false); err != nil {
		return nil, err
	}
	if err := s.inspect(plan.ScenarioExperimentID); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Session) inspect(id string) error {
	var saved struct {
		PlanID     string `json:"plan_id"`
		Deadline   int64
		Experiment struct {
			ID      string
			Seconds int
			Dev     int `json:"development_seconds"`
		}
	}
	var hash string
	accepted, delivered := false, false
	head, err := ledger.Read(s.Log, func(r ledger.Record) error {
		switch r.Kind {
		case "exam_started", "exam_run", "exam_finished", "exam_closed":
			return errors.New("development is closed after an exam starts")
		case "experiment_started":
			if r.Seq != 0 || json.Unmarshal(r.Data, &saved) != nil || saved.Experiment.ID != id || saved.Deadline <= 0 || saved.Deadline >= 253402300799 {
				return errors.New("invalid experiment approval")
			}
		case "evaluation_frozen":
			var v struct {
				Hash string `json:"snapshot_hash"`
			}
			if hash != "" || json.Unmarshal(r.Data, &v) != nil || len(v.Hash) != 64 {
				return errors.New("invalid frozen snapshot record")
			}
			hash = v.Hash
		case "plan_accepted":
			data, err := identity.Decode(r.Data)
			obj, _ := data.(Object)
			if err != nil || accepted || hash == "" || obj["plan_id"] != saved.PlanID {
				return changed
			}
			if digest, err := identity.Digest(obj["inputs"]); err != nil || digest != saved.PlanID {
				return changed
			}
			accepted = true
		case "workflow_finished":
			var v struct {
				Reached *bool
				Target  string
			}
			if json.Unmarshal(r.Data, &v) != nil || v.Reached == nil {
				return errors.New("invalid workflow result")
			}
			delivered = delivered || *v.Reached && (v.Target == "" || v.Target == "deliver")
		case "delivery_checked":
			var v struct{ Outcome string }
			if err := json.Unmarshal(r.Data, &v); err != nil {
				return err
			}
			delivered = delivered || v.Outcome == "passed"
		}
		return nil
	})
	if err != nil {
		return err
	}
	if saved.PlanID == "" || (!accepted && head.Count != 1) {
		return errors.New("missing or incomplete experiment approval")
	}
	if s.head != "" && s.head != head.Hash {
		return changed
	}
	if delivered {
		return errors.New("ALREADY_DELIVERED: review results")
	}
	if saved.Deadline <= time.Now().Unix() {
		return expired
	}
	exp := Object{"id": id, "seconds": saved.Experiment.Seconds, "development_seconds": saved.Experiment.Dev}
	if s.Plan != nil && s.Plan.AssetsEmpty() {
		var recordedAssets Object
		_, _ = ledger.Read(s.Log, func(r ledger.Record) error {
			if r.Kind == "plan_accepted" {
				if val, derr := identity.Decode(r.Data); derr == nil {
					if obj, ok := val.(Object); ok {
						if in, ok := obj["inputs"].(Object); ok {
							recordedAssets, _ = in["assets"].(Object)
						}
					}
				}
			}
			return nil
		})
		if len(recordedAssets) > 0 {
			if err = s.Plan.RestoreFrozenAssets(recordedAssets); err != nil {
				return err
			}
		}
	}
	if err = s.Plan.BindExperiment(exp); err != nil {
		return err
	}
	if s.Plan.ID != saved.PlanID {
		return changed
	}
	s.head, s.snapshot, s.Deadline = head.Hash, hash, time.Unix(saved.Deadline, 0)
	if accepted {
		if err = s.verifySnapshot(); err != nil {
			return err
		}
		result, err := Results(s.State, false)
		if err != nil {
			return err
		}
		if outcome, ok := result["outcome"].(Object); !ok || outcome["budget_exhausted"] == true {
			return errors.New("BUDGET_EXHAUSTED: review results before a new optimization")
		}
		return nil
	}
	if _, err = os.Lstat(filepath.Join(s.State, "frozen")); !errors.Is(err, os.ErrNotExist) {
		return errors.New("incomplete snapshot; preserve this state and start a new experiment")
	}
	return nil
}

func (s *Session) verifySnapshot() error {
	if err := s.verifyInitial(); err != nil {
		return err
	}
	_, err := identity.Check(filepath.Join(s.State, "frozen"), s.Plan.Inputs, s.Plan.ID, s.snapshot)
	return err
}

func (s *Session) reserve() error {
	if err := s.Plan.CheckNumber(); err != nil {
		return err
	}
	s.Deadline = time.Unix(time.Now().Unix()+int64(s.Plan.Experiment["seconds"].(int)), 0)
	if s.Plan.Scenario != nil {
		// An explicit state may already hold pending materials, never a ledger.
		if err := os.MkdirAll(s.State, 0700); err != nil {
			return err
		}
		if real, err := filepath.EvalSymlinks(s.State); err != nil || real != s.State {
			return errors.New("invalid experiment directory")
		}
		if err := s.lock(true); err != nil {
			return err
		}
		if _, err := os.Lstat(s.Log); err == nil {
			return errors.New("LEGACY_READ_ONLY: historical experiment has no frozen evaluation")
		}
		if err := os.Mkdir(s.Log, 0700); err != nil {
			return err
		}
		return s.append(event{"experiment_started", Object{"plan_id": s.Plan.ID, "experiment": s.Plan.Experiment, "deadline": s.Deadline.Unix()}})
	}
	base := filepath.Dir(s.State)
	for _, path := range []string{filepath.Join(s.Plan.Project.Root, ".hb"), filepath.Dir(base)} {
		if err := os.Mkdir(path, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if info, err := os.Lstat(path); err != nil || !info.IsDir() {
			return errors.New("invalid experiment parent")
		}
	}
	for _, path := range []string{base, s.State, s.Log} {
		if err := os.Mkdir(path, 0700); err != nil {
			return err
		}
	}
	if err := s.lock(true); err != nil {
		return err
	}
	return s.append(event{"experiment_started", Object{"plan_id": s.Plan.ID, "experiment": s.Plan.Experiment, "deadline": s.Deadline.Unix()}})
}

type event struct {
	kind string
	data Object
}

func (s *Session) append(batch ...event) error {
	entries := make([]ledger.Entry, len(batch))
	for i, e := range batch {
		raw, err := identity.Canonical(e.data)
		if err != nil {
			return err
		}
		entries[i] = ledger.Entry{Kind: e.kind, Data: raw}
	}
	_, err := ledger.Append(s.Log, entries)
	return err
}

func (s *Session) recover() error {
	if err := s.lock(true); err != nil {
		return err
	}
	id := s.Plan.Experiment["id"].(string)
	if err := s.inspect(id); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(s.Log, "pending.jsonl")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if _, err := ledger.Pending(s.Log, s.head, nil); err != nil {
		return err
	}
	return s.inspect(id)
}

// Open never grants extra time on resume. Caller keeps the locks until all
// workers and model requests have stopped.
func Open(ctx context.Context, p *plan.Plan, accepted, version string, saved *Session) (*Session, error) {
	return OpenUntil(ctx, p, accepted, version, saved, "deliver")
}

// A stage approval is narrower than the frozen experiment identity. Extending
// the workflow requires another approval, not a new clock or a new baseline.
func ApprovalID(p *plan.Plan, target string) (string, error) {
	if p != nil && p.Scenario != nil {
		return p.ScenarioApproval(target)
	}
	switch target {
	case "deliver":
		return p.ID, nil
	case "baseline", "develop":
		return identity.Digest(Object{"experiment_plan": p.ID, "until": target})
	case "exam":
		if p != nil && p.Project != nil && p.Project.RemoteExam() {
			return identity.Digest(Object{"experiment_plan": p.ID, "until": "exam"})
		}
		return "", errors.New("Blind exams require an isolated backend; trusted-native cannot run exams.")
	}
	return "", errors.New("invalid workflow target")
}

func OpenUntil(ctx context.Context, p *plan.Plan, accepted, version string, saved *Session, target string) (*Session, error) {
	if _, limited := os.LookupEnv("HB_INTAKE_DEADLINE"); limited {
		return nil, errors.New("INTAKE_ONLY: optimization requires separate authorization")
	}
	expected, scopeErr := ApprovalID(p, target)
	if scopeErr != nil || accepted == "" || accepted != expected || p.Experiment == nil || p.Inputs["target"] != "deliver" {
		return nil, changed
	}
	if p.Project.RequiresTrustedNative() && os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return nil, errors.New("Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.")
	}
	if err := p.Recheck(ctx); err != nil {
		return nil, err
	}
	if p.Scenario == nil {
		if r := p.Session.Read(); r.Reason != "" {
			return nil, errors.New(r.Reason)
		}
	}
	if len(p.Project.Station.LaunchIssues()) != 0 {
		return nil, errors.New("MODEL_ENV_REQUIRED: configure model access")
	}
	s := location(p, p.Experiment["id"].(string))
	s.target = target
	var err error
	if saved == nil {
		err = s.reserve()
	} else {
		if saved.State != s.State || saved.head == "" {
			return nil, changed
		}
		s.head = saved.head
		err = s.recover()
	}
	if err != nil {
		s.Close()
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			s.Close()
		}
	}()
	ctx, cancel := context.WithDeadline(ctx, s.Deadline)
	defer cancel()
	if s.snapshot == "" {
		if s.snapshot, err = p.Freeze(ctx, s.State, p.ID); err != nil {
			return nil, err
		}
		if err = s.initialize(version); err != nil {
			return nil, fmt.Errorf("initialize experiment: %w", err)
		}
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if target != "deliver" || saved != nil {
		if err = s.append(event{"workflow_authorized", Object{"target": target, "approval_id": accepted, "plan_id": p.ID}}); err != nil {
			return nil, err
		}
	}
	ok = true
	return s, nil
}
