package benchmark

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"harness-builder/internal/identity"
)

// Execution is the effective execution record a scorer or oracle reports:
// the facts conformance compares beyond the numeric score.
type Execution struct {
	Cwd          string            `json:"cwd"`
	Entrypoint   string            `json:"entrypoint,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
	Mounts       []ExecMount       `json:"mounts,omitempty"`
	ImageID      string            `json:"image_id,omitempty"`
	Services     []Service         `json:"services"`
	FailureClass string            `json:"failure_class,omitempty"`
}

// Service is one step of a (possibly multi-service) official grading run.
type Service struct {
	Name       string            `json:"name"`
	Argv       []string          `json:"argv"`
	Entrypoint string            `json:"entrypoint,omitempty"`
	Cwd        string            `json:"cwd,omitempty"`
	Env        map[string]string `json:"env,omitempty"`
	Mounts     []ExecMount       `json:"mounts,omitempty"`
	ImageID    string            `json:"image_id,omitempty"`
	ExitCode   int               `json:"exit_code"`
}

// ExecMount describes mount semantics, not host specifics.
type ExecMount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

func parseExecution(v any) (*Execution, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var e Execution
	if err := strictJSON(raw, &e); err != nil {
		return nil, fmt.Errorf("execution record: %w", err)
	}
	return &e, nil
}

// Conformance levels and per-sample outcomes.
const (
	ConformanceVerified      = "verified"
	ConformanceMismatch      = "mismatch"
	ConformanceUnverified    = "unverified"
	ConformanceNotApplicable = "not_applicable"

	SampleMatch      = "match"
	SampleMismatch   = "mismatch"
	SampleInfraError = "infra_error"
	SampleUnverified = "unverified"
)

// Sample is an extra final-workspace state to run through both paths.
type Sample struct {
	Task      string `json:"task"`
	Kind      string `json:"kind"`
	Workspace string `json:"-"`
}

// ConformanceOptions selects what CheckConformance covers.
type ConformanceOptions struct {
	ProofDir    string            // where proofs/<key>.json records are stored; empty skips storage
	Runner      Runner            // defaults to NativeRunner
	Timeout     time.Duration     // per adapter call
	Environment map[string]string // environment id -> resolved image/content identity
	Tasks       []string          // defaults to practice tasks (all tasks of a replay pack)
	Samples     []Sample          // additional historical or hand-made samples
}

// ConformanceReport is conformance.json.
type ConformanceReport struct {
	Schema        int               `json:"schema"`
	Status        string            `json:"status"`
	InfraOK       bool              `json:"infra_ok"`
	Source        string            `json:"source"`
	PackID        string            `json:"pack_id"`
	PublicPackID  string            `json:"public_pack_id"`
	Scope         string            `json:"scope"`
	AdapterDigest string            `json:"adapter_digest"`
	OracleDigest  string            `json:"oracle_digest"`
	Environment   map[string]string `json:"environment"`
	Normalize     []string          `json:"normalize"`
	Tolerance     float64           `json:"tolerance"`
	ProofKey      string            `json:"proof_key"`
	Coverage      Coverage          `json:"coverage"`
	Uncovered     []string          `json:"uncovered"`
	Samples       []SampleResult    `json:"samples"`
}

// Coverage counts tasks with at least one matching dual-path sample.
type Coverage struct {
	Total   int `json:"total"`
	Covered int `json:"covered"`
}

// SampleResult compares one sample's scorer and oracle runs.
type SampleResult struct {
	Task           string     `json:"task"`
	Kind           string     `json:"kind"`
	Status         string     `json:"status"`
	SubmissionHash string     `json:"submission_hash,omitempty"`
	Score          *float64   `json:"score"`
	OracleScore    *float64   `json:"oracle_score"`
	Diffs          []string   `json:"diffs"`
	Reason         string     `json:"reason,omitempty"`
	Execution      *Execution `json:"execution,omitempty"`
	OracleExec     *Execution `json:"oracle_execution,omitempty"`
}

func (o *ConformanceOptions) tasks(p *Pack) []string {
	if len(o.Tasks) > 0 {
		return o.Tasks
	}
	var out []string
	for _, t := range p.Catalog.Tasks {
		if t.Split == SplitPractice || p.Lock.Scope == ScopeReplay {
			out = append(out, t.ID)
		}
	}
	return out
}

// ProofKey content-addresses every conformance input: pack (adapter,
// scorer, oracle, data), environment identities, sample set and rules.
func ProofKey(p *Pack, opts ConformanceOptions) (string, error) {
	oracle := ""
	if len(p.Manifest.Commands.Oracle) > 0 {
		exe, err := p.Manifest.program(p.Manifest.Commands.Oracle[0])
		if err != nil {
			return "", err
		}
		if oracle, err = identity.File(exe); err != nil {
			return "", err
		}
	}
	samples := []map[string]string{}
	for _, s := range opts.Samples {
		tree, err := identity.Tree(s.Workspace)
		if err != nil {
			return "", fmt.Errorf("sample %s/%s: %w", s.Task, s.Kind, err)
		}
		samples = append(samples, map[string]string{"task": s.Task, "kind": s.Kind, "tree": tree})
	}
	env := opts.Environment
	if env == nil {
		env = map[string]string{}
	}
	return digestOf(map[string]any{"schema": 1, "kind": "hb-benchmark-conformance", "pack_id": p.Lock.PackID,
		"adapter_digest": p.Lock.AdapterDigest, "oracle_digest": oracle, "environment": env, "tasks": opts.tasks(p),
		"samples": samples, "conformance": p.Manifest.Conformance, "score": p.Manifest.Score})
}

// VerifyProof returns the stored verified report for the current inputs;
// any change to adapter, pack, oracle, environment or samples misses it.
func VerifyProof(proofDir string, p *Pack, opts ConformanceOptions) (*ConformanceReport, error) {
	key, err := ProofKey(p, opts)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(proofDir, key+".json"))
	if err != nil {
		return nil, fmt.Errorf("PROOF_STALE: no conformance proof for current inputs: %w", err)
	}
	var r ConformanceReport
	if err := strictJSON(raw, &r); err != nil {
		return nil, fmt.Errorf("PROOF_INVALID: %w", err)
	}
	if r.ProofKey != key || r.PackID != p.Lock.PackID {
		return nil, errors.New("PROOF_INVALID: proof record does not match its key")
	}
	if r.Status != ConformanceVerified {
		return &r, fmt.Errorf("PROOF_NOT_VERIFIED: conformance is %s", r.Status)
	}
	return &r, nil
}

// CheckConformance runs reference, wrong, nop, replay and extra samples
// through both the scorer and the independent oracle, each in its own
// clean workspace, and compares effective execution facts as well as the
// score. Only HB's own temporary paths and pre-declared patterns are
// normalized. The report is stored as proofs/<ProofKey>.json.
func CheckConformance(ctx context.Context, p *Pack, opts ConformanceOptions) (*ConformanceReport, error) {
	key, err := ProofKey(p, opts)
	if err != nil {
		return nil, err
	}
	tol := 0.0
	if p.Manifest.Score.Tolerance != nil {
		tol = *p.Manifest.Score.Tolerance
	}
	r := &ConformanceReport{Schema: 1, InfraOK: true, Source: p.Manifest.Source, PackID: p.Lock.PackID,
		PublicPackID: p.Lock.PublicPackID, Scope: p.Lock.Scope, AdapterDigest: p.Lock.AdapterDigest,
		Environment: opts.Environment, Normalize: slices.Clone(p.Manifest.Conformance.Normalize), Tolerance: tol,
		ProofKey: key, Uncovered: []string{}, Samples: []SampleResult{}}
	if r.Environment == nil {
		r.Environment = map[string]string{}
	}
	if r.Normalize == nil {
		r.Normalize = []string{}
	}
	if len(p.Manifest.Commands.Oracle) > 0 {
		exe, _ := p.Manifest.program(p.Manifest.Commands.Oracle[0])
		r.OracleDigest, _ = identity.File(exe)
	}
	tasks := opts.tasks(p)
	r.Coverage.Total = len(tasks)
	if len(p.Manifest.Commands.Oracle) == 0 {
		r.Status = ConformanceUnverified
		r.Uncovered = append(r.Uncovered, "oracle: not declared; local exploration only")
		return r, storeProof(opts.ProofDir, r)
	}
	c := &checker{ctx: ctx, p: p, opts: opts, tol: tol}
	for _, pattern := range p.Manifest.Conformance.Normalize {
		c.patterns = append(c.patterns, regexp.MustCompile(pattern))
	}
	if c.scratch, err = os.MkdirTemp("", "hb-conformance-"); err != nil {
		return nil, err
	}
	defer func() { unseal(c.scratch); os.RemoveAll(c.scratch) }()
	for _, id := range tasks {
		t, ok := p.Task(id)
		if !ok {
			return nil, fmt.Errorf("TASK_UNKNOWN: %s", id)
		}
		paths, _ := p.TaskPaths(id)
		samples := []Sample{}
		for kind, ws := range map[string]string{"reference": paths.Reference, "wrong": paths.Wrong} {
			if ws == "" {
				r.Uncovered = append(r.Uncovered, fmt.Sprintf("task %s: no %s sample", id, kind))
			} else {
				samples = append(samples, Sample{Task: id, Kind: kind, Workspace: ws})
			}
		}
		sort.Slice(samples, func(i, j int) bool { return samples[i].Kind < samples[j].Kind })
		samples = append(samples, Sample{Task: id, Kind: "nop", Workspace: paths.Workspace})
		for _, s := range opts.Samples {
			if s.Task == id {
				samples = append(samples, s)
			}
		}
		covered := false
		var first *pairRun
		for _, s := range samples {
			res, run := c.sample(t, paths, s)
			if first == nil && run != nil && (s.Kind == "reference" || s.Kind == "nop") {
				first = run
			}
			r.Samples = append(r.Samples, res)
			covered = covered || res.Status == SampleMatch
		}
		if first != nil { // replay the same sealed submission through both paths again
			res, run := c.pair(t, Sample{Task: id, Kind: "replay"}, first.sub)
			if run != nil && res.Status == SampleMatch {
				if d := c.compare(first.score, run.score, "replay."); len(d) > 0 {
					res.Status, res.Diffs = SampleMismatch, append(res.Diffs, d...)
				}
			}
			r.Samples = append(r.Samples, res)
		}
		if covered {
			r.Coverage.Covered++
		} else {
			r.Uncovered = append(r.Uncovered, fmt.Sprintf("task %s: no matching dual-path sample", id))
		}
	}
	r.Status = ConformanceVerified
	for _, s := range r.Samples {
		switch s.Status {
		case SampleMismatch:
			r.Status = ConformanceMismatch
		case SampleInfraError:
			r.InfraOK = false
			fallthrough
		case SampleUnverified:
			if r.Status == ConformanceVerified {
				r.Status = ConformanceUnverified
			}
		}
	}
	if r.Status == ConformanceVerified && r.Coverage.Covered < r.Coverage.Total {
		r.Status = ConformanceUnverified
	}
	return r, storeProof(opts.ProofDir, r)
}

type checker struct {
	ctx      context.Context
	p        *Pack
	opts     ConformanceOptions
	tol      float64
	patterns []*regexp.Regexp
	scratch  string
	n        int
}

type pairRun struct {
	sub           string
	score, oracle *Grade
}

func (c *checker) next(name string) string {
	c.n++
	return filepath.Join(c.scratch, fmt.Sprintf("%s-%d", name, c.n))
}

// sample captures a final workspace as a submission, then runs the pair.
func (c *checker) sample(t *Task, paths TaskPaths, s Sample) (SampleResult, *pairRun) {
	hash, _ := c.p.BaselineHash(t.ID)
	sub := c.next("submission")
	if _, err := Capture(paths.Workspace, s.Workspace, sub, c.p.Manifest.Submission, hash); err != nil {
		return SampleResult{Task: t.ID, Kind: s.Kind, Status: SampleUnverified, Diffs: []string{}, Reason: err.Error()}, nil
	}
	return c.pair(t, s, sub)
}

// pair grades one sealed submission via score and via oracle, each in a
// separate clean workspace, and compares the two records.
func (c *checker) pair(t *Task, s Sample, sub string) (SampleResult, *pairRun) {
	res := SampleResult{Task: t.ID, Kind: s.Kind, Diffs: []string{}}
	run := &pairRun{sub: sub}
	for _, op := range []string{"score", "oracle"} {
		g, err := ScoreSubmission(c.ctx, c.p, t.ID, sub, c.next(op), GradeOptions{Runner: c.opts.Runner, Timeout: c.opts.Timeout, Op: op})
		if err != nil {
			res.Status, res.Reason = SampleUnverified, err.Error()
			return res, nil
		}
		if op == "score" {
			run.score = g
		} else {
			run.oracle = g
		}
	}
	res.SubmissionHash = run.score.SubmissionHash
	res.Execution, res.OracleExec = run.score.Execution, run.oracle.Execution
	if run.score.InfraOK {
		res.Score = run.score.RawScore
	}
	if run.oracle.InfraOK {
		res.OracleScore = run.oracle.RawScore
	}
	if !run.score.InfraOK || !run.oracle.InfraOK {
		res.Status = SampleInfraError
		for _, g := range []*Grade{run.score, run.oracle} {
			if !g.InfraOK {
				res.Reason = strings.TrimSpace(res.Reason + " " + g.Reason)
			}
		}
		return res, nil
	}
	res.Diffs = c.compare(run.score, run.oracle, "")
	if t.Checks != nil {
		if want, ok := t.Checks.Expected[s.Kind]; ok {
			for _, g := range []*Grade{run.score, run.oracle} {
				if g.RawScore == nil || math.Abs(*g.RawScore-want) > c.tol {
					res.Diffs = append(res.Diffs, fmt.Sprintf("expected: %s score %v, pre-registered %v", s.Kind, fmtScore(g.RawScore), want))
				}
			}
		}
	}
	res.Status = SampleMatch
	if len(res.Diffs) > 0 {
		res.Status = SampleMismatch
	}
	return res, run
}

func fmtScore(f *float64) string {
	if f == nil {
		return "none"
	}
	return fmt.Sprint(*f)
}

func storeProof(dir string, r *ConformanceReport) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".proof-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(append(raw, '\n')); err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), filepath.Join(dir, r.ProofKey+".json"))
}

// normalizer replaces HB's own per-run temporary paths and the adapter's
// pre-declared patterns; nothing else is rewritten.
func (c *checker) normalizer(g *Grade) func(string) string {
	keys := slices.Collect(mapKeys(g.inputs))
	sort.Slice(keys, func(i, j int) bool { return len(g.inputs[keys[i]]) > len(g.inputs[keys[j]]) })
	return func(s string) string {
		for _, k := range keys {
			if v := g.inputs[k]; v != "" {
				s = strings.ReplaceAll(s, v, "$"+strings.ToUpper(k))
			}
		}
		for _, re := range c.patterns {
			s = re.ReplaceAllString(s, "<normalized>")
		}
		return s
	}
}

func (c *checker) compare(a, b *Grade, prefix string) []string {
	var diffs []string
	diff := func(field string, x, y any) {
		diffs = append(diffs, fmt.Sprintf("%s%s: %v != %v", prefix, field, x, y))
	}
	if a.Validity != b.Validity {
		diff("validity", a.Validity, b.Validity)
	}
	switch {
	case (a.RawScore == nil) != (b.RawScore == nil):
		diff("score", fmtScore(a.RawScore), fmtScore(b.RawScore))
	case a.RawScore != nil && math.Abs(*a.RawScore-*b.RawScore) > c.tol:
		diff("score", *a.RawScore, *b.RawScore)
	}
	na, nb := c.normalizer(a), c.normalizer(b)
	if na(a.FailureClass) != nb(b.FailureClass) {
		diff("failure_class", a.FailureClass, b.FailureClass)
	}
	if a.Execution == nil || b.Execution == nil {
		return append(diffs, prefix+"execution: missing execution record")
	}
	ea, eb := normalizeExec(a.Execution, na), normalizeExec(b.Execution, nb)
	if required := c.p.Manifest.Conformance.RequiredEnv; len(required) > 0 {
		ea.Env, eb.Env = pick(ea.Env, required), pick(eb.Env, required)
		for i := range ea.Services {
			ea.Services[i].Env = pick(ea.Services[i].Env, required)
		}
		for i := range eb.Services {
			eb.Services[i].Env = pick(eb.Services[i].Env, required)
		}
	}
	for _, f := range []struct {
		name string
		x, y any
	}{{"cwd", ea.Cwd, eb.Cwd}, {"entrypoint", ea.Entrypoint, eb.Entrypoint}, {"env", ea.Env, eb.Env},
		{"mounts", ea.Mounts, eb.Mounts}, {"image_id", ea.ImageID, eb.ImageID}, {"failure_class", ea.FailureClass, eb.FailureClass}} {
		if !sameJSON(f.x, f.y) {
			diff(f.name, f.x, f.y)
		}
	}
	names := func(e *Execution) []string {
		var out []string
		for _, s := range e.Services {
			out = append(out, s.Name)
		}
		return out
	}
	if !slices.Equal(names(ea), names(eb)) {
		diff("services", fmt.Sprintf("order %v", names(ea)), fmt.Sprintf("order %v", names(eb)))
		return diffs
	}
	for i := range ea.Services {
		x, y := ea.Services[i], eb.Services[i]
		if !sameJSON(x, y) {
			diff(fmt.Sprintf("services[%d:%s]", i, x.Name), mustJSON(x), mustJSON(y))
		}
	}
	return diffs
}

func pick(env map[string]string, keys []string) map[string]string {
	out := map[string]string{}
	for _, k := range keys {
		if v, ok := env[k]; ok {
			out[k] = v
		} else {
			out[k] = "<missing>"
		}
	}
	return out
}

func normalizeExec(e *Execution, f func(string) string) *Execution {
	mapEnv := func(m map[string]string) map[string]string {
		if m == nil {
			return nil
		}
		out := map[string]string{}
		for k, v := range m {
			out[k] = f(v)
		}
		return out
	}
	mapMounts := func(ms []ExecMount) []ExecMount {
		var out []ExecMount
		for _, m := range ms {
			out = append(out, ExecMount{Source: f(m.Source), Target: f(m.Target), ReadOnly: m.ReadOnly})
		}
		return out
	}
	n := &Execution{Cwd: f(e.Cwd), Entrypoint: f(e.Entrypoint), Env: mapEnv(e.Env), Mounts: mapMounts(e.Mounts),
		ImageID: f(e.ImageID), FailureClass: f(e.FailureClass)}
	for _, s := range e.Services {
		argv := make([]string, len(s.Argv))
		for i, a := range s.Argv {
			argv[i] = f(a)
		}
		n.Services = append(n.Services, Service{Name: f(s.Name), Argv: argv, Entrypoint: f(s.Entrypoint), Cwd: f(s.Cwd),
			Env: mapEnv(s.Env), Mounts: mapMounts(s.Mounts), ImageID: f(s.ImageID), ExitCode: s.ExitCode})
	}
	return n
}

func mustJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func sameJSON(a, b any) bool { return mustJSON(a) == mustJSON(b) }
