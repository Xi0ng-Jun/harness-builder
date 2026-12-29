package benchmark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	Container  string            `json:"container,omitempty"`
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
	Verifier    *ExecutionProfile // resolved verifier execution profile (native vs docker, image_id, platform, workdir, user, entrypoint, env)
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
	Verifier      *ExecutionProfile `json:"verifier,omitempty"`
	Environment   map[string]string `json:"environment"`
	Rules         ConformanceRules  `json:"rules"`
	Tolerance     float64           `json:"tolerance"`
	ProofKey      string            `json:"proof_key"`
	Coverage      Coverage          `json:"coverage"`
	Uncovered     []string          `json:"uncovered"`
	Samples       []SampleResult    `json:"samples"`
}

// Coverage counts tasks whose every dual-path sample matched, and the
// environments that have at least one such task.
type Coverage struct {
	Total               int `json:"total"`
	Covered             int `json:"covered"`
	Environments        int `json:"environments"`
	CoveredEnvironments int `json:"covered_environments"`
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
// scorer, oracle, data), verifier backend/image/platform/workdir/user/entrypoint/env,
// task environment digests, required sample set digest, and conformance rules.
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
	slices.SortFunc(samples, func(a, b map[string]string) int {
		if c := strings.Compare(a["task"], b["task"]); c != 0 {
			return c
		}
		if c := strings.Compare(a["kind"], b["kind"]); c != 0 {
			return c
		}
		return strings.Compare(a["tree"], b["tree"])
	})
	samplesDigest, err := digestOf(samples)
	if err != nil {
		return "", err
	}

	backendKind := "native"
	var imageID, platform, workdir, user string
	entrypoint := slices.Clone(p.Manifest.Commands.Score)
	verifierEnv := map[string]string{}
	if opts.Verifier != nil {
		if opts.Verifier.Backend == BackendDocker {
			backendKind = "docker"
		}
		imageID = opts.Verifier.ImageID
		platform = opts.Verifier.Platform
		workdir = opts.Verifier.WorkDir
		user = opts.Verifier.User
		if len(opts.Verifier.Entrypoint) > 0 {
			entrypoint = slices.Clone(opts.Verifier.Entrypoint)
		}
		for k, v := range opts.Verifier.Env {
			verifierEnv[k] = v
		}
	}
	verifierEnvHash, err := digestOf(verifierEnv)
	if err != nil {
		return "", err
	}
	verifierObj := map[string]any{
		"backend_kind": backendKind,
		"image_id":     imageID,
		"platform":     platform,
		"workdir":      workdir,
		"user":         user,
		"entrypoint":   entrypoint,
		"score_argv":   p.Manifest.Commands.Score,
		"oracle_argv":  p.Manifest.Commands.Oracle,
		"env_hash":     verifierEnvHash,
	}

	taskEnvs := make(map[string]string, len(p.Lock.Environments))
	for k, v := range p.Lock.Environments {
		taskEnvs[k] = v
	}
	for k, v := range opts.Environment {
		taskEnvs[k] = v
	}

	return digestOf(map[string]any{
		"schema":         2,
		"kind":           "hb-benchmark-conformance",
		"pack_id":        p.Lock.PackID,
		"adapter_digest": p.Lock.AdapterDigest,
		"oracle_digest":  oracle,
		"verifier":       verifierObj,
		"environment":    taskEnvs,
		"tasks":          opts.tasks(p),
		"samples":        samples,
		"samples_digest": samplesDigest,
		"conformance":    p.Manifest.Conformance,
		"score":          p.Manifest.Score,
	})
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
// score. Only HB's own temporary paths and the narrow pre-declared rules
// are normalized; any missing sample or uncovered environment blocks
// verified. The report is stored as proofs/<ProofKey>.json.
func CheckConformance(ctx context.Context, p *Pack, opts ConformanceOptions) (*ConformanceReport, error) {
	key, err := ProofKey(p, opts)
	if err != nil {
		return nil, err
	}
	tol := 0.0
	if p.Manifest.Score.Tolerance != nil {
		tol = *p.Manifest.Score.Tolerance
	}
	taskEnvs := maps.Clone(p.Lock.Environments)
	if taskEnvs == nil {
		taskEnvs = map[string]string{}
	}
	for k, v := range opts.Environment {
		taskEnvs[k] = v
	}
	var vpCopy *ExecutionProfile
	if opts.Verifier != nil {
		cp := *opts.Verifier
		cp.Entrypoint = slices.Clone(opts.Verifier.Entrypoint)
		if len(opts.Verifier.Env) > 0 {
			cp.Env = maps.Clone(opts.Verifier.Env)
		}
		vpCopy = &cp
	}
	r := &ConformanceReport{Schema: 1, InfraOK: true, Source: p.Manifest.Source, PackID: p.Lock.PackID,
		PublicPackID: p.Lock.PublicPackID, Scope: p.Lock.Scope, AdapterDigest: p.Lock.AdapterDigest,
		Verifier: vpCopy, Environment: taskEnvs, Rules: p.Manifest.Conformance, Tolerance: tol,
		ProofKey: key, Uncovered: []string{}, Samples: []SampleResult{}}
	if len(p.Manifest.Commands.Oracle) > 0 {
		exe, _ := p.Manifest.program(p.Manifest.Commands.Oracle[0])
		r.OracleDigest, _ = identity.File(exe)
	}
	tasks := opts.tasks(p)
	envs := slices.Sorted(mapKeys(p.Catalog.Environments))
	r.Coverage.Total, r.Coverage.Environments = len(tasks), len(envs)
	if len(p.Manifest.Commands.Oracle) == 0 {
		r.Status = ConformanceUnverified
		r.Uncovered = append(r.Uncovered, "oracle: not declared; local exploration only")
		return r, storeProof(opts.ProofDir, r)
	}
	c := &checker{ctx: ctx, p: p, opts: opts, tol: tol, rewrites: rulesRewrites(p.Manifest.Conformance)}
	if c.scratch, err = os.MkdirTemp("", "hb-conformance-"); err != nil {
		return nil, err
	}
	defer func() { unsealPrivate(c.scratch); os.RemoveAll(c.scratch) }()
	if err := os.Chmod(c.scratch, 0o700); err != nil {
		return nil, err
	}
	coveredEnvs := map[string]bool{}
	for _, id := range tasks {
		t, ok := p.Task(id)
		if !ok {
			return nil, fmt.Errorf("TASK_UNKNOWN: %s", id)
		}
		paths, _ := p.TaskPaths(id)
		// Missing reference or wrong evidence blocks coverage of the task.
		covered := true
		samples := []Sample{}
		for _, k := range []struct{ kind, ws string }{{"reference", paths.Reference}, {"wrong", paths.Wrong}} {
			if k.ws == "" {
				covered = false
				r.Uncovered = append(r.Uncovered, fmt.Sprintf("task %s: no %s sample", id, k.kind))
			} else {
				samples = append(samples, Sample{Task: id, Kind: k.kind, Workspace: k.ws})
			}
		}
		samples = append(samples, Sample{Task: id, Kind: "nop", Workspace: paths.Workspace})
		for _, s := range opts.Samples {
			if s.Task == id {
				samples = append(samples, s)
			}
		}
		var first *pairRun
		for _, s := range samples {
			res, run := c.sample(t, paths, s)
			if first == nil && run != nil && (s.Kind == "reference" || s.Kind == "nop") {
				first = run
			}
			r.Samples = append(r.Samples, res)
			covered = covered && res.Status == SampleMatch
		}
		if first == nil {
			covered = false
		} else { // replay the same sealed submission through both paths again
			res, run := c.pair(t, Sample{Task: id, Kind: "replay"}, first.sub)
			if run != nil && res.Status == SampleMatch {
				if d := c.compare(first.score, run.score, "replay."); len(d) > 0 {
					res.Status, res.Diffs = SampleMismatch, append(res.Diffs, d...)
				}
			}
			r.Samples = append(r.Samples, res)
			covered = covered && res.Status == SampleMatch
		}
		if covered {
			r.Coverage.Covered++
			coveredEnvs[t.Environment] = true
		} else {
			r.Uncovered = append(r.Uncovered, fmt.Sprintf("task %s: not fully verified", id))
		}
	}
	for _, env := range envs {
		if coveredEnvs[env] {
			r.Coverage.CoveredEnvironments++
		} else {
			r.Uncovered = append(r.Uncovered, fmt.Sprintf("environment %s: no fully verified task", env))
		}
	}
	r.Status = ConformanceVerified
	for _, s := range r.Samples {
		switch s.Status {
		case SampleMismatch:
			r.Status = ConformanceMismatch
		case SampleInfraError:
			r.InfraOK = false
		}
	}
	if r.Status == ConformanceVerified && len(r.Uncovered) > 0 {
		r.Status = ConformanceUnverified
	}
	return r, storeProof(opts.ProofDir, r)
}

type rewrite struct {
	re        *regexp.Regexp
	repl      string
	container bool // applies only to services[].container
}

var timestampPattern = regexp.MustCompile(`\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?`)

// rulesRewrites compiles the declared rules into narrow literal rewrites.
func rulesRewrites(r ConformanceRules) []rewrite {
	var out []rewrite
	for _, p := range r.TempPrefixes {
		out = append(out, rewrite{re: regexp.MustCompile(regexp.QuoteMeta(p) + `[A-Za-z0-9]*`), repl: p + "<temp>"})
	}
	for _, p := range r.ContainerPrefixes {
		out = append(out, rewrite{re: regexp.MustCompile(`^` + regexp.QuoteMeta(p) + `[A-Za-z0-9]*$`), repl: p + "<random>", container: true})
	}
	if r.Timestamps {
		out = append(out, rewrite{re: timestampPattern, repl: "<timestamp>"})
	}
	return out
}

type checker struct {
	ctx      context.Context
	p        *Pack
	opts     ConformanceOptions
	tol      float64
	rewrites []rewrite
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
	if err := os.MkdirAll(dir, 0o700); err != nil {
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
	if err = tmp.Chmod(0o600); err == nil {
		if _, err = tmp.Write(append(raw, '\n')); err == nil {
			err = tmp.Sync()
		}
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
		for _, rw := range c.rewrites {
			if !rw.container {
				s = rw.re.ReplaceAllString(s, rw.repl)
			}
		}
		return s
	}
}

// containerName rewrites only a whole declared random container name.
func (c *checker) containerName(s string) string {
	for _, rw := range c.rewrites {
		if rw.container {
			s = rw.re.ReplaceAllString(s, rw.repl)
		}
	}
	return s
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
	for _, e := range []*Execution{ea, eb} {
		for i := range e.Services {
			e.Services[i].Container = c.containerName(e.Services[i].Container)
		}
	}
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
		n.Services = append(n.Services, Service{Name: f(s.Name), Container: s.Container, Argv: argv, Entrypoint: f(s.Entrypoint), Cwd: f(s.Cwd),
			Env: mapEnv(s.Env), Mounts: mapMounts(s.Mounts), ImageID: f(s.ImageID), ExitCode: s.ExitCode})
	}
	return n
}

func mustJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func sameJSON(a, b any) bool { return mustJSON(a) == mustJSON(b) }

type sampleFileEntry struct {
	Task      string `json:"task"`
	Kind      string `json:"kind"`
	Workspace string `json:"workspace"`
}

// LoadSampleFiles decodes one or more JSON sample manifest files (single entry,
// array, or {"samples": [...]}), resolving relative workspace paths against
// each manifest file's directory.
func LoadSampleFiles(files []string) ([]Sample, error) {
	var out []Sample
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("SAMPLE_INVALID: %w", err)
		}
		if _, err := identity.Decode(raw); err != nil {
			return nil, fmt.Errorf("SAMPLE_INVALID: %s: %w", file, err)
		}
		baseDir := filepath.Dir(file)
		entries, err := decodeSampleFileEntries(raw)
		if err != nil {
			return nil, fmt.Errorf("SAMPLE_INVALID: %s: %w", file, err)
		}
		for _, e := range entries {
			if strings.TrimSpace(e.Task) == "" || strings.TrimSpace(e.Kind) == "" || strings.TrimSpace(e.Workspace) == "" {
				return nil, fmt.Errorf("SAMPLE_INVALID: %s: sample requires task, kind, and workspace", file)
			}
			ws := e.Workspace
			if !filepath.IsAbs(ws) {
				ws = filepath.Join(baseDir, ws)
			}
			info, err := os.Stat(ws)
			if err != nil || !info.IsDir() {
				return nil, fmt.Errorf("SAMPLE_INVALID: %s: workspace %q is not a directory", file, e.Workspace)
			}
			out = append(out, Sample{Task: e.Task, Kind: e.Kind, Workspace: ws})
		}
	}
	return out, nil
}

func decodeSampleFileEntries(raw []byte) ([]sampleFileEntry, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, errors.New("empty sample manifest")
	}
	if trimmed[0] == '[' {
		var list []sampleFileEntry
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&list); err != nil {
			return nil, err
		}
		return list, nil
	}
	var wrapper struct {
		Samples []sampleFileEntry `json:"samples"`
	}
	decWrap := json.NewDecoder(bytes.NewReader(trimmed))
	decWrap.DisallowUnknownFields()
	if err := decWrap.Decode(&wrapper); err == nil && wrapper.Samples != nil {
		return wrapper.Samples, nil
	}
	var single sampleFileEntry
	decSingle := json.NewDecoder(bytes.NewReader(trimmed))
	decSingle.DisallowUnknownFields()
	if err := decSingle.Decode(&single); err != nil {
		return nil, err
	}
	return []sampleFileEntry{single}, nil
}
