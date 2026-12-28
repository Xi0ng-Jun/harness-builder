package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

// OpenForExam opens a delivered (or previously examined) experiment under its
// exclusive locks solely to run or close a blind exam against the independent
// exam domain. Unlike Resume, it does not require remaining development time
// and never authorizes further development.
func OpenForExam(p *plan.Plan, id string) (*Session, error) {
	if !p.Project.RemoteExam() {
		return nil, errors.New("Blind exams require an isolated backend; trusted-native cannot run exams.")
	}
	if !idPattern.MatchString(id) {
		return nil, errors.New("expected a six-digit experiment ID")
	}
	s := location(p, id)
	if path, err := filepath.EvalSymlinks(s.Log); err != nil || path != s.Log {
		return nil, errors.New("experiment unavailable or linked")
	}
	if err := s.lock(true); err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			s.Close()
		}
	}()
	var saved struct {
		PlanID     string `json:"plan_id"`
		Experiment struct {
			ID      string
			Seconds int
			Dev     int `json:"development_seconds"`
		}
	}
	var hash string
	_, err := ledger.Read(s.Log, func(r ledger.Record) error {
		switch r.Kind {
		case "experiment_started":
			if r.Seq != 0 || json.Unmarshal(r.Data, &saved) != nil || saved.Experiment.ID != id {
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
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if saved.PlanID == "" || hash == "" {
		return nil, errors.New("missing or incomplete experiment approval")
	}
	exp := Object{"id": id, "seconds": saved.Experiment.Seconds, "development_seconds": saved.Experiment.Dev}
	if err := s.Plan.BindExperiment(exp); err != nil {
		return nil, err
	}
	if s.Plan.ID != saved.PlanID {
		return nil, changed
	}
	s.snapshot = hash
	if err := s.verifySnapshot(); err != nil {
		return nil, err
	}
	ok = true
	return s, nil
}

// studyExam executes the sealed common blind exam for a paired study against
// the configured independent exam domain. Without a remote exam backend it
// keeps the original refusal unchanged.
func studyExam(ctx context.Context, p *plan.Plan, o StudyOptions) (Object, error) {
	if p == nil || p.Project == nil || !p.Project.RemoteExam() {
		return nil, errors.New("EXAM_REFUSED: a blind exam requires an independently isolated judge")
	}
	if _, limited := os.LookupEnv("HB_INTAKE_DEADLINE"); limited {
		return nil, errors.New("INTAKE_ONLY: blind exam requires separate authorization")
	}
	parent := studySession(p, o.Root)
	if err := parent.lockFiles(true, "study.lock", "busy.lock"); err != nil {
		return nil, err
	}
	defer parent.Close()
	h, err := parent.studyLog()
	if err != nil {
		return nil, err
	}
	reg, sealed := h.last["study_registered"], h.last["study_sealed"]
	if reg == nil || sealed == nil || sealed["registration"] != reg["plan_id"] {
		return nil, errors.New("seal the study first")
	}
	planID, _ := sealed["plan_id"].(string)
	if planID == "" {
		return nil, errors.New("study has no delivered candidates to examine")
	}
	if o.Accept == "" || o.Accept != planID {
		return nil, errors.New("PLAN_CHANGED: confirm the sealed study exam plan ID with --accept-plan")
	}
	start, ok := sealed["start"].(Object)
	if !ok {
		return nil, errors.New("invalid sealed study exam start")
	}
	if h.last["exam_finished"] != nil || h.last["exam_closed"] != nil {
		return nil, errors.New("study common exam has already ended")
	}
	if h.last["study_exam_approved"] == nil {
		if err := parent.append(event{"study_exam_approved", Object{"plan_id": planID, "start": start}}); err != nil {
			return nil, err
		}
	} else if !sameStudy(h.last["study_exam_approved"]["start"], start) {
		return nil, changed
	}
	// Verify all sealed object hashes before dialing the exam domain.
	if list, ok := start["objects"].([]any); ok {
		for _, item := range list {
			obj, _ := item.(Object)
			ver, _ := obj["version"].(string)
			want, _ := obj["hash"].(string)
			if got, err := identity.Tree(parent.versionPath(ver)); err != nil || got != want {
				return nil, errors.New("EXAM_CHANGED: sealed study harness changed")
			}
		}
	}
	final, err := parent.RunExam(ctx, start, false)
	if err != nil {
		return nil, err
	}
	out := Object{"stage": "study", "action": "exam", "ready": true, "exam": start["exam"], "results": final["results"]}
	if final["paired_report"] != nil {
		out["paired_report"] = final["paired_report"]
	}
	isolation := parent.ExamIsolation()
	blind := parent.ExamBlind()
	out["isolation"], out["blind"] = isolation, blind
	if !blind {
		out["notice"] = parent.ExamNonBlindNotice()
	}
	return out, nil
}
