package benchmark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"harness-builder/internal/identity"
)

// Grade fields stay separate so a solver failure, a rule violation and an
// infrastructure failure can never collapse into the same number.
const (
	ExecutionCompleted = "completed"

	ValidityValid     = "valid"
	ValidityInvalid   = "invalid"
	ValidityViolation = "violation"
	ValidityUnknown   = "unknown"

	GradeGraded     = "graded"
	GradeNotGraded  = "not_graded"
	GradeInfraError = "infra_error"
)

// GradeFile is the unified grade record under a run's output directory.
const GradeFile = "score/evidence.json"

// Grade is the unified, host-verified result of scoring one submission.
type Grade struct {
	Schema          int            `json:"schema"`
	TaskID          string         `json:"task_id"`
	PackID          string         `json:"pack_id"`
	ExecutionStatus string         `json:"execution_status"`
	Validity        string         `json:"validity"`
	GradeStatus     string         `json:"grade_status"`
	RawScore        *float64       `json:"raw_score"`
	Reason          string         `json:"reason"`
	FailureClass    string         `json:"failure_class,omitempty"`
	InfraOK         bool           `json:"infra_ok"`
	Metrics         map[string]any `json:"metrics"`
	Evidence        []string       `json:"evidence"`
	JudgeHash       string         `json:"judge_hash"`
	SubmissionHash  string         `json:"submission_hash"`
	Execution       *Execution     `json:"execution,omitempty"`
	Infra           *InfraError    `json:"infra,omitempty"`
	Started         time.Time      `json:"started"`
	Ended           time.Time      `json:"ended"`
	// inputs are the HB-declared temporary paths of this run, the only
	// paths conformance may normalize.
	inputs map[string]string
}

// GradeOptions configures ScoreSubmission.
type GradeOptions struct {
	Runner          Runner        // defaults to NativeRunner
	Timeout         time.Duration // per adapter call
	ExecutionStatus string        // solver execution status; defaults to completed
	Op              string        // score (default) or oracle
}

// JudgeHash identifies the scoring path for one task: adapter content,
// operation, score contract, and the task's private tests, baseline and
// environment digests. Rescoring is idempotent per (submission, judge_hash).
func JudgeHash(p *Pack, taskID, op string) (string, error) {
	d, ok := p.digests[taskID]
	if !ok {
		return "", fmt.Errorf("TASK_UNKNOWN: %s", taskID)
	}
	argv := p.Manifest.Commands.Score
	if op == "oracle" {
		argv = p.Manifest.Commands.Oracle
	}
	return digestOf(map[string]any{"adapter_digest": p.Lock.AdapterDigest, "op": op, "argv": argv, "score": p.Manifest.Score,
		"task_id": taskID, "private": d.Private, "workspace": d.Workspace, "environment": p.Lock.Environments[d.Environment]})
}

// ScoreSubmission rebuilds the submitted workspace from the clean baseline
// in fresh directories, runs the adapter and writes outDir/score/. Adapter
// and input failures yield infra_ok=false, never a failing score. An error
// is returned only for caller mistakes.
func ScoreSubmission(ctx context.Context, p *Pack, taskID, submissionDir, outDir string, opts GradeOptions) (*Grade, error) {
	op := opts.Op
	if op == "" {
		op = "score"
	}
	if op != "score" && op != "oracle" {
		return nil, fmt.Errorf("unknown grading operation %q", op)
	}
	paths, err := p.TaskPaths(taskID)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(outDir); !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("DEST_EXISTS: %s already exists", outDir)
	}
	output := filepath.Join(outDir, "score", "output")
	if err := os.MkdirAll(output, 0o700); err != nil {
		return nil, err
	}
	if err := tightenPrivateTree(outDir); err != nil {
		return nil, err
	}
	g := &Grade{Schema: 1, TaskID: taskID, PackID: p.Lock.PackID, ExecutionStatus: opts.ExecutionStatus,
		Validity: ValidityUnknown, GradeStatus: GradeInfraError, Metrics: map[string]any{}, Evidence: []string{}, Started: time.Now()}
	if g.ExecutionStatus == "" {
		g.ExecutionStatus = ExecutionCompleted
	}
	if g.JudgeHash, err = JudgeHash(p, taskID, op); err != nil {
		return nil, err
	}
	gradeFrom(ctx, p, op, taskID, paths, submissionDir, output, opts, g)
	g.Ended = time.Now()
	return g, writeGrade(filepath.Join(outDir, GradeFile), g)
}

func gradeFrom(ctx context.Context, p *Pack, op, taskID string, paths TaskPaths, submissionDir, output string, opts GradeOptions, g *Grade) {
	infra := func(e *InfraError) {
		g.InfraOK, g.GradeStatus, g.RawScore, g.Infra, g.Reason = false, GradeInfraError, nil, e, e.Error()
	}
	sub, err := ReadSubmission(submissionDir)
	if err != nil {
		infra(&InfraError{Op: op, Code: "INPUT", Detail: "submission unreadable", ExitCode: -1, Err: err})
		return
	}
	g.SubmissionHash = sub.Digest
	if sub.Violation != nil {
		g.InfraOK, g.Validity, g.GradeStatus, g.Reason = true, ValidityViolation, GradeNotGraded, sub.Violation.Code
		return
	}
	scratch, err := os.MkdirTemp("", "hb-grade-")
	if err != nil {
		infra(&InfraError{Op: op, Code: "HOST", Detail: "scratch", ExitCode: -1, Err: err})
		return
	}
	defer func() {
		unsealPrivate(scratch)
		os.RemoveAll(scratch)
	}()
	if err := os.Chmod(scratch, 0o700); err != nil {
		infra(&InfraError{Op: op, Code: "HOST", Detail: "scratch chmod", ExitCode: -1, Err: err})
		return
	}
	base, work := filepath.Join(scratch, "base"), filepath.Join(scratch, "submission")
	if err := replicate(paths.Workspace, base); err != nil {
		infra(&InfraError{Op: op, Code: "INPUT", Detail: "baseline copy", ExitCode: -1, Err: err})
		return
	}
	if _, err := Apply(paths.Workspace, submissionDir, work); err != nil {
		infra(&InfraError{Op: op, Code: "INPUT", Detail: "submission replay", ExitCode: -1, Err: err})
		return
	}
	if err := tightenPrivateTree(scratch); err != nil {
		infra(&InfraError{Op: op, Code: "HOST", Detail: "scratch permissions", ExitCode: -1, Err: err})
		return
	}
	runner := opts.Runner
	if runner == nil {
		runner = NativeRunner{}
	}
	req := map[string]any{"task_id": taskID, "base": base, "submission": work, "private": paths.Private,
		"output": output, "empty": sub.Empty}
	g.inputs = map[string]string{"base": base, "submission": work, "private": paths.Private, "output": output, "scratch": scratch}
	res, err := runner.Call(ctx, p.Manifest, op, req, CallOptions{Timeout: opts.Timeout})
	var ie *InfraError
	if errors.As(err, &ie) {
		infra(ie)
		return
	} else if err != nil {
		infra(&InfraError{Op: op, Code: "HOST", Detail: "runner failed", ExitCode: -1, Err: err})
		return
	}
	if err := applyResponse(res.Output, output, g); err != nil {
		infra(&InfraError{Op: op, Code: "EVIDENCE", Detail: "host verification failed", ExitCode: res.ExitCode, Err: err})
	}
}

// applyResponse maps a validated adapter response and verifies its
// evidence on the host: every path must be a regular file inside output.
func applyResponse(out map[string]any, output string, g *Grade) error {
	if list, ok := out["evidence"].([]any); ok {
		for _, item := range list {
			rel := item.(string)
			if err := entryInside(output, rel, new(bool)); err != nil {
				return err
			}
			g.Evidence = append(g.Evidence, rel)
		}
	}
	if metrics, ok := out["metrics"].(map[string]any); ok {
		g.Metrics = metrics
	}
	if v, ok := out["execution"]; ok {
		exec, err := parseExecution(v)
		if err != nil {
			return err
		}
		g.Execution = exec
	}
	g.Reason, _ = out["reason"].(string)
	g.FailureClass, _ = out["failure_class"].(string)
	g.InfraOK, g.GradeStatus = true, GradeGraded
	if out["status"] == "scored" {
		score, _ := number(out["score"])
		g.RawScore, g.Validity = &score, ValidityValid
	} else {
		g.RawScore, g.Validity = nil, ValidityInvalid
	}
	return nil
}

// Success applies the locked pass_at threshold; ok is false when the grade
// cannot be classified (infrastructure failure or no threshold).
func (g *Grade) Success(s ScoreSpec) (passed, ok bool) {
	if !g.InfraOK || s.PassAt == nil {
		return false, false
	}
	if g.Validity != ValidityValid || g.RawScore == nil {
		return false, true
	}
	if s.Direction == "lower" {
		return *g.RawScore <= *s.PassAt, true
	}
	return *g.RawScore >= *s.PassAt, true
}

// EffectiveScore returns the raw score, or the locked failure value for a
// classified solver failure; ok is false for infrastructure failures.
func (g *Grade) EffectiveScore(s ScoreSpec) (float64, bool) {
	if !g.InfraOK {
		return 0, false
	}
	if g.Validity == ValidityValid && g.RawScore != nil {
		return *g.RawScore, true
	}
	return s.Failure, true
}

func tightenPrivateTree(root string) error {
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return os.Chmod(path, 0o700)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := os.FileMode(0o600)
		if info.Mode().Perm()&0o111 != 0 {
			mode = 0o700
		}
		return os.Chmod(path, mode)
	})
}

func unsealPrivate(root string) {
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(path, 0o700)
		}
		return nil
	})
}

func writeGrade(path string, g *Grade) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o600)
}

// ReadGrade loads a grade record and rejects escaping evidence paths.
func ReadGrade(path string) (*Grade, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if _, err := identity.Decode(raw); err != nil {
		return nil, fmt.Errorf("GRADE_INVALID: %w", err)
	}
	var g Grade
	if err := json.Unmarshal(raw, &g); err != nil {
		return nil, fmt.Errorf("GRADE_INVALID: %w", err)
	}
	for _, e := range g.Evidence {
		if !localPath(e) || !fs.ValidPath(e) {
			return nil, fmt.Errorf("GRADE_INVALID: evidence %q escapes", e)
		}
	}
	return &g, nil
}
