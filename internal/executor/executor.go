// Package executor starts role processes (Developer, Solver, Verifier) under a
// host-chosen backend and owns their isolation, timing and cleanup. It knows
// nothing about tasks, plans or experiments: a Spec is built by the host from
// locked roles, resources and approved mounts, and it must never carry
// upstream model credentials into persisted state.
package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// Mount is one host path exposed to a role.
type Mount struct {
	Source, Target string
	ReadOnly       bool
}

// Spec describes one role execution. The first block is the persisted,
// contract-level shape; the second holds per-process plumbing that must not be
// persisted (file descriptors, policy, ownership).
type Spec struct {
	ID, Role, Backend, ImageID, Platform, WorkDir string
	Argv, Env                                     []string
	Mounts                                        []Mount
	CPUs                                          float64
	MemoryMiB, PIDs                               int64
	Timeout                                       time.Duration

	// Stdin/Stdout/Stderr are host-provided controlled streams; nil means
	// /dev/null.
	Stdin          io.Reader `json:"-"`
	Stdout, Stderr io.Writer `json:"-"`
	// StateDir scopes container ownership records; Owner is the stable
	// ownership label of the host state (both required by the docker backend).
	StateDir, Owner string `json:"-"`
	// User is the explicit non-root container user (numeric uid[:gid] or named
	// user[:group]) for the docker backend.
	User string `json:"-"`
	// DockerBin overrides the docker CLI path (tests use a fake CLI).
	DockerBin string `json:"-"`
	// Policy is the host's approved mount policy; see ValidateMounts.
	Policy MountPolicy `json:"-"`
	// KillGrace is the SIGTERM→SIGKILL grace; zero uses DefaultKillGrace.
	KillGrace time.Duration `json:"-"`
}

// Result is the observed outcome of a started role. A non-zero exit code is a
// business outcome, not an error.
type Result struct {
	Started, Ended time.Time
	ExitCode       int
	TimedOut       bool
}

// Backend allocates resources and verifies a Spec up to a startable state
// without running the role.
type Backend interface {
	Prepare(context.Context, Spec) (Prepared, error)
}

// Prepared is a verified, not yet started role. Run releases it and calls
// onStart exactly once when the real role entry starts. onStart may return an
// authoritative role start time (the host StartFact); a zero time keeps the
// backend-observed entry start, and a non-zero time is clamped into
// [observed, now] and anchors the role timeout. onStart's error aborts the run.
// Close is idempotent and uses its own bounded cleanup context.
type Prepared interface {
	Run(context.Context, func(time.Time) (time.Time, error)) (Result, error)
	Close(context.Context) error
}

// effectiveStart picks the timeout anchor from the authoritative start
// returned by onStart, keeping it within the observed process lifetime.
func effectiveStart(observed, auth time.Time) time.Time {
	if auth.IsZero() {
		return observed
	}
	if auth.Before(observed) {
		return observed
	}
	if now := time.Now(); auth.After(now) {
		return now
	}
	return auth
}

// CleanupEvidence records what Close (or a failed Prepare/Run) did to release
// resources. Verified means the backend observed that nothing is left.
type CleanupEvidence struct {
	ID       string    `json:"id"`
	Backend  string    `json:"backend"`
	Target   string    `json:"target"`
	Actions  []string  `json:"actions"`
	Errors   []string  `json:"errors,omitempty"`
	Verified bool      `json:"verified"`
	Started  time.Time `json:"started"`
	Ended    time.Time `json:"ended"`
}

// Evidencer is implemented by every Prepared returned from this package.
type Evidencer interface{ Evidence() CleanupEvidence }

// PrepareError is returned when Prepare fails after allocating resources;
// Evidence records how they were released.
type PrepareError struct {
	Err      error
	Evidence CleanupEvidence
}

func (e *PrepareError) Error() string { return e.Err.Error() }
func (e *PrepareError) Unwrap() error { return e.Err }

// Redacted returns a copy safe to persist: environment values are replaced
// (keys are kept) and process plumbing is dropped.
func (s Spec) Redacted() Spec {
	out := Spec{ID: s.ID, Role: s.Role, Backend: s.Backend, ImageID: s.ImageID, Platform: s.Platform, WorkDir: s.WorkDir,
		Argv: append([]string(nil), s.Argv...), Mounts: append([]Mount(nil), s.Mounts...),
		CPUs: s.CPUs, MemoryMiB: s.MemoryMiB, PIDs: s.PIDs, Timeout: s.Timeout}
	for _, kv := range s.Env {
		k, _, _ := strings.Cut(kv, "=")
		out.Env = append(out.Env, k+"="+RedactedValue)
	}
	return out
}

// refuseRedacted rejects a Spec reloaded from its persisted (redacted) form.
func refuseRedacted(env []string) error {
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); v == RedactedValue {
			return fmt.Errorf("executor: env %s carries a redacted placeholder", k)
		}
	}
	return nil
}

// MarshalJSON always encodes the redacted form, so persisting a Spec can
// never write per-run credentials.
func (s Spec) MarshalJSON() ([]byte, error) {
	type plain Spec
	return json.Marshal(plain(s.Redacted()))
}

const (
	// DefaultKillGrace mirrors scenario.KillGraceSeconds.
	DefaultKillGrace = 10 * time.Second
	// DefaultCleanupTimeout bounds Close independently of the caller's context.
	DefaultCleanupTimeout = 30 * time.Second
)

var (
	ErrAlreadyRun = errors.New("executor: role already run")
	ErrClosed     = errors.New("executor: prepared role closed")
	// ErrNotStarted means the role is proven never to have started (safe to
	// requeue). ErrStartUnconfirmed means its start could be neither seen
	// nor ruled out; the host must treat the run as incomplete.
	ErrNotStarted       = errors.New("executor: role proven not started")
	ErrStartUnconfirmed = errors.New("executor: role start unconfirmed")
	// RedactedValue replaces env values when a Spec is persisted; Prepare
	// refuses specs that still carry it.
	RedactedValue = "<redacted>"
)

// ForBackend returns the backend registered under name ("native" or "docker").
func ForBackend(name string) (Backend, error) {
	switch name {
	case "native", "trusted-native":
		return Native{}, nil
	case "docker":
		return Docker{}, nil
	}
	return nil, fmt.Errorf("executor: unknown backend %q", name)
}

// cleanupContext derives a context that survives the caller's cancellation
// but is bounded, so cleanup always runs and never hangs forever.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	base := context.Background()
	if ctx != nil {
		base = context.WithoutCancel(ctx)
	}
	return context.WithTimeout(base, DefaultCleanupTimeout)
}

func killGrace(s Spec) time.Duration {
	if s.KillGrace > 0 {
		return s.KillGrace
	}
	return DefaultKillGrace
}

// evidence is a mutex-guarded CleanupEvidence shared by backends.
type evidence struct {
	mu sync.Mutex
	ev CleanupEvidence
}

func (e *evidence) action(format string, args ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ev.Started.IsZero() {
		e.ev.Started = time.Now().UTC()
	}
	e.ev.Actions = append(e.ev.Actions, fmt.Sprintf(format, args...))
	e.ev.Ended = time.Now().UTC()
}

func (e *evidence) fail(err error) {
	if err == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ev.Errors = append(e.ev.Errors, err.Error())
	e.ev.Ended = time.Now().UTC()
}

func (e *evidence) verified(ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.ev.Verified = ok && len(e.ev.Errors) == 0
	e.ev.Ended = time.Now().UTC()
}

func (e *evidence) snapshot() CleanupEvidence {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.ev
	out.Actions = append([]string(nil), e.ev.Actions...)
	out.Errors = append([]string(nil), e.ev.Errors...)
	return out
}
