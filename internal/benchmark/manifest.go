// Package benchmark reads external benchmark adapters, seals task packs,
// captures submissions and interprets host-verified grades. It owns no
// execution state machine and never calls a model.
package benchmark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pelletier/go-toml/v2"

	"harness-builder/internal/identity"
)

// ManifestFile is the adapter declaration inside an adapter directory.
const ManifestFile = "adapter.toml"

// Manifest is a validated adapter.toml.
type Manifest struct {
	Schema       int              `json:"schema"`
	ID           string           `json:"id"`
	Revision     string           `json:"revision"`
	Source       string           `json:"source"`
	Capabilities []string         `json:"capabilities"`
	Submission   SubmissionSpec   `json:"submission"`
	Score        ScoreSpec        `json:"score"`
	Commands     Commands         `json:"commands"`
	Conformance  ConformanceRules `json:"conformance"`
	// Root is the absolute adapter directory; it is not part of any identity.
	Root string `json:"-"`
}

// SubmissionSpec declares what part of a workspace forms a submission.
type SubmissionSpec struct {
	Kind          string   `json:"kind" toml:"kind"`
	Paths         []string `json:"paths" toml:"paths"`
	MaxBytes      int64    `json:"max_bytes" toml:"max_bytes"`
	MaxFiles      int      `json:"max_files" toml:"max_files"`
	SymlinkPolicy string   `json:"symlink_policy" toml:"symlink_policy"`
}

// ScoreSpec fixes the score range, direction and failure value.
type ScoreSpec struct {
	Direction string   `json:"direction"`
	Min       float64  `json:"min"`
	Max       float64  `json:"max"`
	Failure   float64  `json:"failure"`
	PassAt    *float64 `json:"pass_at,omitempty"`
	Tolerance *float64 `json:"tolerance,omitempty"`
}

// Commands are argv arrays resolved inside the adapter root. No shell.
type Commands struct {
	Prepare []string `json:"prepare,omitempty" toml:"prepare"`
	Score   []string `json:"score" toml:"score"`
	Oracle  []string `json:"oracle,omitempty" toml:"oracle"`
}

// ConformanceRules pre-declares the only strings conformance may normalize.
// No free-form patterns are accepted. A temp prefix is a path stem ending in
// '-', '_' or '.' whose alphanumeric random suffix is rewritten; a container
// prefix likewise, but only inside services[].container; timestamps only
// rewrite RFC 3339-style instants.
type ConformanceRules struct {
	TempPrefixes      []string `json:"temp_prefixes,omitempty" toml:"temp_prefixes"`
	ContainerPrefixes []string `json:"container_prefixes,omitempty" toml:"container_prefixes"`
	Timestamps        bool     `json:"timestamps,omitempty" toml:"timestamps"`
	RequiredEnv       []string `json:"required_env,omitempty" toml:"required_env"`
}

var envNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Validate keeps normalization narrow enough that it cannot hide a real
// difference in cwd, argv, mounts or service order.
func (r *ConformanceRules) Validate() error {
	stem := func(p string) bool { return len(p) >= 3 && strings.ContainsRune("-_.", rune(p[len(p)-1])) }
	for _, p := range r.TempPrefixes {
		base := filepath.Base(p)
		if !filepath.IsAbs(p) || filepath.Clean(p) != p || strings.Count(p, "/") < 2 || !stem(base) {
			return fmt.Errorf("conformance.temp_prefixes: %q must be an absolute path stem below a top-level directory ending in '-', '_' or '.'", p)
		}
	}
	for _, p := range r.ContainerPrefixes {
		if !identPattern.MatchString(p) || !stem(p) {
			return fmt.Errorf("conformance.container_prefixes: %q must be an identifier stem ending in '-', '_' or '.'", p)
		}
	}
	for _, k := range r.RequiredEnv {
		if !envNamePattern.MatchString(k) {
			return fmt.Errorf("conformance.required_env: invalid name %q", k)
		}
	}
	return nil
}

type rawManifest struct {
	Schema       *int              `toml:"schema"`
	ID           string            `toml:"id"`
	Revision     string            `toml:"revision"`
	Source       string            `toml:"source"`
	Capabilities []string          `toml:"capabilities"`
	Submission   *SubmissionSpec   `toml:"submission"`
	Score        *rawScore         `toml:"score"`
	Commands     *Commands         `toml:"commands"`
	Conformance  *ConformanceRules `toml:"conformance"`
}

type rawScore struct {
	Direction string   `toml:"direction"`
	Min       *float64 `toml:"min"`
	Max       *float64 `toml:"max"`
	Failure   *float64 `toml:"failure"`
	PassAt    *float64 `toml:"pass_at"`
	Tolerance *float64 `toml:"tolerance"`
}

var identPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// decodeTOML decodes strictly: unknown keys are an error.
func decodeTOML(raw []byte, v any) error {
	d := toml.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		var strict *toml.StrictMissingError
		if errors.As(err, &strict) {
			var keys []string
			for _, e := range strict.Errors {
				keys = append(keys, strings.Join(e.Key(), "."))
			}
			return fmt.Errorf("unknown key(s): %s", strings.Join(keys, ", "))
		}
		return err
	}
	return nil
}

// ParseManifest validates adapter.toml contents without touching the disk.
func ParseManifest(raw []byte) (*Manifest, error) {
	var r rawManifest
	if err := decodeTOML(raw, &r); err != nil {
		return nil, fmt.Errorf("ADAPTER_INVALID: %w", err)
	}
	bad := func(format string, a ...any) (*Manifest, error) {
		return nil, fmt.Errorf("ADAPTER_INVALID: "+format, a...)
	}
	if r.Schema == nil || *r.Schema != 1 {
		return bad("schema must be 1")
	}
	if !identPattern.MatchString(r.ID) || !identPattern.MatchString(r.Revision) {
		return bad("id and revision must be identifiers")
	}
	if r.Source == "" {
		r.Source = "custom" // never claims official provenance by default
	}
	if !slices.Contains([]string{"official", "adapted", "custom"}, r.Source) {
		return bad("source must be official, adapted or custom")
	}
	seen := map[string]bool{}
	for _, c := range r.Capabilities {
		if !identPattern.MatchString(c) || seen[c] {
			return bad("invalid or duplicate capability %q", c)
		}
		seen[c] = true
	}
	if r.Submission == nil || r.Score == nil || r.Commands == nil {
		return bad("[submission], [score] and [commands] are required")
	}
	if err := r.Submission.Validate(); err != nil {
		return bad("%v", err)
	}
	s := r.Score
	if s.Direction != "higher" && s.Direction != "lower" {
		return bad("score.direction must be higher or lower")
	}
	if s.Min == nil || s.Max == nil || s.Failure == nil || !(*s.Min < *s.Max) {
		return bad("score.min < score.max and score.failure are required")
	}
	inRange := func(v float64) bool { return v >= *s.Min && v <= *s.Max }
	if !inRange(*s.Failure) || s.PassAt != nil && !inRange(*s.PassAt) {
		return bad("score.failure and score.pass_at must lie within [min, max]")
	}
	if s.Tolerance != nil && (*s.Tolerance < 0 || *s.Tolerance > *s.Max-*s.Min) {
		return bad("score.tolerance out of range")
	}
	if len(r.Commands.Score) == 0 {
		return bad("commands.score is required")
	}
	for name, argv := range map[string][]string{"prepare": r.Commands.Prepare, "score": r.Commands.Score, "oracle": r.Commands.Oracle} {
		if argv != nil && len(argv) == 0 || len(argv) > 0 && !localPath(filepath.Clean(argv[0])) {
			return bad("commands.%s must be a non-empty argv whose program lies inside the adapter", name)
		}
	}
	m := &Manifest{Schema: 1, ID: r.ID, Revision: r.Revision, Source: r.Source, Capabilities: r.Capabilities,
		Submission: *r.Submission, Commands: *r.Commands,
		Score: ScoreSpec{Direction: s.Direction, Min: *s.Min, Max: *s.Max, Failure: *s.Failure, PassAt: s.PassAt, Tolerance: s.Tolerance}}
	if m.Capabilities == nil {
		m.Capabilities = []string{}
	}
	if r.Conformance != nil {
		m.Conformance = *r.Conformance
		if err := m.Conformance.Validate(); err != nil {
			return bad("%v", err)
		}
	}
	return m, nil
}

// Validate checks a submission contract independently of a manifest.
func (s *SubmissionSpec) Validate() error {
	switch s.Kind {
	case "file", "tree":
		if len(s.Paths) == 0 {
			return fmt.Errorf("submission.paths required for kind %s", s.Kind)
		}
	case "patch":
	default:
		return errors.New("submission.kind must be file, tree or patch")
	}
	seen := map[string]bool{}
	for _, p := range s.Paths {
		if !localPath(p) || seen[p] {
			return fmt.Errorf("submission path %q must be a unique local relative path", p)
		}
		seen[p] = true
	}
	if s.MaxBytes <= 0 || s.MaxFiles <= 0 {
		return errors.New("submission.max_bytes and max_files must be positive")
	}
	if s.SymlinkPolicy != "" && s.SymlinkPolicy != "refuse" && s.SymlinkPolicy != "local" {
		return errors.New("submission.symlink_policy must be refuse or local")
	}
	return nil
}

func (s *SubmissionSpec) symlinkPolicy() string {
	if s.SymlinkPolicy == "" {
		return "refuse"
	}
	return s.SymlinkPolicy
}

// localPath accepts clean, relative, non-escaping slash paths.
func localPath(p string) bool {
	return p != "" && p != "." && filepath.IsLocal(p) && filepath.Clean(p) == p
}

// LoadManifest reads <dir>/adapter.toml and checks every declared program
// resolves to an executable regular file strictly inside the adapter root.
func LoadManifest(dir string) (*Manifest, error) {
	root, err := realDir(dir)
	if err != nil {
		return nil, fmt.Errorf("ADAPTER_INVALID: %w", err)
	}
	raw, err := os.ReadFile(filepath.Join(root, ManifestFile))
	if err != nil {
		return nil, fmt.Errorf("ADAPTER_INVALID: %w", err)
	}
	m, err := ParseManifest(raw)
	if err != nil {
		return nil, err
	}
	m.Root = root
	for _, argv := range [][]string{m.Commands.Prepare, m.Commands.Score, m.Commands.Oracle} {
		if len(argv) > 0 {
			if _, err := m.program(argv[0]); err != nil {
				return nil, fmt.Errorf("ADAPTER_INVALID: %w", err)
			}
		}
	}
	return m, nil
}

// realDir returns the absolute, symlink-free path of an existing directory.
func realDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(real); err != nil || !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	return real, nil
}

// within reports whether path equals root or lies below it.
func within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

func (m *Manifest) program(name string) (string, error) {
	if !localPath(filepath.Clean(name)) {
		return "", fmt.Errorf("program %q escapes the adapter", name)
	}
	real, err := filepath.EvalSymlinks(filepath.Join(m.Root, name))
	if err != nil || !within(m.Root, real) {
		return "", fmt.Errorf("program %q does not resolve inside the adapter", name)
	}
	info, err := os.Stat(real)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("program %q is not an executable regular file", name)
	}
	return real, nil
}

// CallOptions bounds one adapter invocation.
type CallOptions struct {
	Env       map[string]string // extra non-credential variables
	Timeout   time.Duration     // defaults to DefaultCallTimeout
	MaxStdout int64             // defaults to 1 MiB
	MaxStderr int64             // retained stderr tail; defaults to 64 KiB
}

// DefaultCallTimeout applies when CallOptions.Timeout is zero.
const DefaultCallTimeout = 10 * time.Minute

// CallResult is a successfully validated adapter response.
type CallResult struct {
	Op       string         `json:"op"`
	Output   map[string]any `json:"output"`
	Stdout   []byte         `json:"-"`
	Stderr   string         `json:"stderr,omitempty"`
	ExitCode int            `json:"exit_code"`
	Started  time.Time      `json:"started"`
	Ended    time.Time      `json:"ended"`
}

// InfraError is an adapter or infrastructure failure. It is never a wrong
// answer: callers must record infra_ok=false rather than a failing score.
type InfraError struct {
	Op       string `json:"op"`
	Code     string `json:"code"`
	Detail   string `json:"detail"`
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out"`
	Stderr   string `json:"stderr,omitempty"`
	Err      error  `json:"-"`
}

func (e *InfraError) Error() string {
	msg := fmt.Sprintf("ADAPTER_%s: %s %s", e.Code, e.Op, e.Detail)
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *InfraError) Unwrap() error { return e.Err }

// InfraOK is always false; the method exists so callers can record it.
func (e *InfraError) InfraOK() bool { return false }

var credentialPattern = regexp.MustCompile(`(?i)(KEY|TOKEN|SECRET|PASSW|CREDENTIAL|AUTH|COOKIE|SESSION)|^HB_MODEL`)

// cleanEnv builds the adapter environment from scratch: no inherited model
// credentials, no HB_* control variables.
func cleanEnv(m *Manifest, op, home string, extra map[string]string) ([]string, error) {
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	env := map[string]string{"PATH": path, "LANG": "C.UTF-8", "LC_ALL": "C.UTF-8", "HOME": home,
		"TMPDIR": os.TempDir(), "HB_ADAPTER": m.Root, "HB_OP": op}
	if hp := strings.TrimSpace(os.Getenv("HARBOR_PYTHON")); hp != "" {
		env["HARBOR_PYTHON"] = hp
	}
	for k, v := range extra {
		if credentialPattern.MatchString(k) || k == "" || strings.ContainsAny(k, "=\x00") {
			return nil, fmt.Errorf("ADAPTER_ENV: refusing credential-like or malformed variable %q", k)
		}
		env[k] = v
	}
	out := make([]string, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, k+"="+env[k])
	}
	return out, nil
}

// CallCommand runs commands.<op> once with a single JSON request on stdin
// and decodes one bounded JSON response. The process runs in its own session
// and the whole group is killed on timeout or after exit.
func (m *Manifest) CallCommand(ctx context.Context, op string, req map[string]any, opts CallOptions) (*CallResult, error) {
	var argv []string
	switch op {
	case "prepare":
		argv = m.Commands.Prepare
	case "score":
		argv = m.Commands.Score
	case "oracle":
		argv = m.Commands.Oracle
	default:
		return nil, fmt.Errorf("unknown adapter operation %q", op)
	}
	infra := func(code, detail string, err error) *InfraError {
		return &InfraError{Op: op, Code: code, Detail: detail, ExitCode: -1, Err: err}
	}
	if len(argv) == 0 {
		return nil, infra("MISSING_COMMAND", "not declared", nil)
	}
	exe, err := m.program(argv[0])
	if err != nil {
		return nil, infra("COMMAND", "unresolvable program", err)
	}
	body := map[string]any{}
	for k, v := range req {
		body[k] = v
	}
	body["schema"], body["op"] = 1, op
	reqJSON, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	dir := m.Root // cwd is the adapter root: relative argv entries resolve inside it
	home, err := os.MkdirTemp("", "hb-adapter-home-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(home)
	if err := os.Chmod(home, 0o700); err != nil {
		return nil, err
	}
	env, err := cleanEnv(m, op, home, opts.Env)
	if err != nil {
		return nil, err
	}
	timeout, maxOut, maxErr := opts.Timeout, opts.MaxStdout, opts.MaxStderr
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	if maxOut <= 0 {
		maxOut = 1 << 20
	}
	if maxErr <= 0 {
		maxErr = 64 << 10
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer outR.Close()
	errR, errW, err := os.Pipe()
	if err != nil {
		outW.Close()
		return nil, err
	}
	defer errR.Close()

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(runCtx, exe, argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdin = bytes.NewReader(reqJSON)
	cmd.Stdout, cmd.Stderr = outW, errW
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	started := time.Now()
	startErr := cmd.Start()
	outW.Close()
	errW.Close()
	if startErr != nil {
		return nil, infra("START", "could not start", startErr)
	}
	pgid := cmd.Process.Pid
	var (
		raw      []byte
		overflow bool
		tail     string
		wg       sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		if raw, overflow = readBounded(outR, maxOut); overflow {
			syscall.Kill(-pgid, syscall.SIGKILL) // stop a flooding adapter at once
		}
		io.Copy(io.Discard, outR)
	}()
	go func() {
		defer wg.Done()
		tail = readTail(errR, maxErr)
	}()
	runErr := cmd.Wait()
	syscall.Kill(-pgid, syscall.SIGKILL) // reap stragglers of the group
	drained := make(chan struct{})
	go func() { wg.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(2 * time.Second): // a process escaped the group yet holds a pipe
		outR.Close()
		errR.Close()
		<-drained
	}
	ended := time.Now()
	exitCode := -1
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}
	fail := func(code, detail string, err error) (*CallResult, error) {
		e := infra(code, detail, err)
		e.ExitCode, e.Stderr = exitCode, tail
		e.TimedOut = errors.Is(runCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
		return nil, e
	}
	switch {
	case overflow:
		return fail("STDOUT", fmt.Sprintf("response exceeds %d bytes", maxOut), nil)
	case runCtx.Err() != nil && ctx.Err() == nil:
		return fail("TIMEOUT", fmt.Sprintf("exceeded %s", timeout), runCtx.Err())
	case ctx.Err() != nil:
		return fail("CANCELED", "caller canceled", ctx.Err())
	case runErr != nil:
		return fail("EXIT", fmt.Sprintf("exited with %d", exitCode), runErr)
	}
	out, err := decodeResponse(raw)
	if err == nil {
		err = m.validateResponse(op, out)
	}
	if err != nil {
		return fail("PROTOCOL", "invalid response", err)
	}
	return &CallResult{Op: op, Output: out, Stdout: raw, Stderr: tail, ExitCode: exitCode, Started: started, Ended: ended}, nil
}

// readBounded keeps at most max bytes and reports overflow as soon as
// one more byte arrives; the caller drains the rest.
func readBounded(r io.Reader, max int64) ([]byte, bool) {
	buf, _ := io.ReadAll(io.LimitReader(r, max+1))
	if int64(len(buf)) > max {
		return nil, true
	}
	return buf, false
}

// readTail keeps only the last max bytes of a diagnostic stream.
func readTail(r io.Reader, max int64) string {
	var keep []byte
	chunk := make([]byte, 32<<10)
	for {
		n, err := r.Read(chunk)
		keep = append(keep, chunk[:n]...)
		if over := int64(len(keep)) - max; over > 0 {
			keep = append(keep[:0], keep[over:]...)
		}
		if err != nil {
			return strings.ToValidUTF8(string(keep), "\uFFFD")
		}
	}
}

// decodeResponse accepts exactly one UTF-8 JSON object with unique keys and
// finite numbers.
func decodeResponse(raw []byte) (map[string]any, error) {
	v, err := identity.Decode(raw)
	if err != nil {
		return nil, err
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("response must be a JSON object")
	}
	if err := finiteNumbers(obj); err != nil {
		return nil, err
	}
	return obj, nil
}

func finiteNumbers(v any) error {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsInf(f, 0) || math.IsNaN(f) {
			return fmt.Errorf("non-finite number %s", x)
		}
	case []any:
		for _, item := range x {
			if err := finiteNumbers(item); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, item := range x {
			if err := finiteNumbers(item); err != nil {
				return err
			}
		}
	}
	return nil
}

func number(v any) (float64, bool) {
	n, ok := v.(json.Number)
	if !ok {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

var responseKeys = map[string][]string{
	"prepare": {"schema", "catalog"},
	"score":   {"schema", "status", "score", "metrics", "evidence", "execution", "reason", "failure_class"},
	"oracle":  {"schema", "status", "score", "metrics", "evidence", "execution", "reason", "failure_class"},
}

// validateResponse enforces the per-operation protocol. Unknown keys such
// as a self-declared infra_ok are rejected.
func (m *Manifest) validateResponse(op string, out map[string]any) error {
	for k := range out {
		if !slices.Contains(responseKeys[op], k) {
			return fmt.Errorf("unexpected response key %q", k)
		}
	}
	if s, ok := out["schema"].(json.Number); !ok || s.String() != "1" {
		return errors.New("response schema must be 1")
	}
	if op == "prepare" {
		if c, ok := out["catalog"].(string); !ok || c != CatalogFile {
			return fmt.Errorf("prepare must return catalog %q", CatalogFile)
		}
		return nil
	}
	for _, key := range []string{"reason", "failure_class"} {
		if v, ok := out[key]; ok {
			if _, isString := v.(string); !isString {
				return fmt.Errorf("%s must be a string", key)
			}
		}
	}
	switch out["status"] {
	case "scored":
		score, ok := number(out["score"])
		if !ok {
			return errors.New("scored response needs a numeric score")
		}
		if score < m.Score.Min || score > m.Score.Max {
			return fmt.Errorf("score %v outside [%v, %v]", score, m.Score.Min, m.Score.Max)
		}
	case "invalid":
		if _, ok := out["score"]; ok {
			return errors.New("invalid response must not carry a score")
		}
	default:
		return errors.New("status must be scored or invalid")
	}
	if v, ok := out["metrics"]; ok {
		metrics, isObj := v.(map[string]any)
		if !isObj {
			return errors.New("metrics must be an object")
		}
		for k, mv := range metrics {
			switch mv.(type) {
			case json.Number, string, bool:
			default:
				return fmt.Errorf("metric %q must be a scalar", k)
			}
		}
	}
	if v, ok := out["evidence"]; ok {
		list, isList := v.([]any)
		if !isList {
			return errors.New("evidence must be a list")
		}
		for _, item := range list {
			if p, isString := item.(string); !isString || !localPath(p) {
				return fmt.Errorf("evidence path %v escapes the output directory", item)
			}
		}
	}
	if v, ok := out["execution"]; ok {
		if _, err := parseExecution(v); err != nil {
			return err
		}
	}
	return nil
}
