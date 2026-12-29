package experiment

// Start facts (C1): the single authoritative record of whether, when and as
// which process a solver agent started. The `_bridge` writes an on-disk
// marker around cmd.Start; the host turns it into a StartFact and threads it
// through the dispatcher, the ledger, execution.json and crash recovery.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"harness-builder/internal/clockmono"
)

// Marker events written by the bridge, in protocol order.
const (
	MarkerLaunchIntent     = "launch_intent"      // before cmd.Start
	MarkerAgentStartFailed = "agent_start_failed" // cmd.Start failed: proven not started
	MarkerAgentStarted     = "agent_started"      // cmd.Start succeeded: real child pid
	MarkerStartUnconfirmed = "start_unconfirmed"  // started, but agent_started could not be persisted; child killed
)

// StartState is the explicit four-way start classification.
type StartState string

const (
	StartLaunchIntent StartState = "launch_intent"     // intent recorded, outcome not (yet) known
	StartNotStarted   StartState = "not_started"       // proven: cmd.Start failed
	StartAgentStarted StartState = "agent_started"     // proven: marker names a real child pid
	StartUnconfirmed  StartState = "start_unconfirmed" // anything else: missing, unreadable, killed before confirmation
)

// Terminal reports whether no later marker can change the state.
func (s StartState) Terminal() bool {
	return s == StartNotStarted || s == StartAgentStarted || s == StartUnconfirmed
}

// StartMarker is the bridge's on-disk marker document.
type StartMarker struct {
	Event       string `json:"event"`
	PID         int    `json:"pid,omitempty"` // real child pid (agent_started only)
	BridgePID   int    `json:"bridge_pid,omitempty"`
	StartedAt   string `json:"started_at,omitempty"` // RFC3339Nano, agent_started only
	UTC         string `json:"utc,omitempty"`        // wall time of this marker, on the bridge anchor
	MonoNS      int64  `json:"mono_ns,omitempty"`    // CLOCK_MONOTONIC reading (see clock_source)
	MonotonicNS int64  `json:"monotonic_ns"`         // elapsed since the bridge's anchor
	ClockSource string `json:"clock_source,omitempty"`
	Error       string `json:"error,omitempty"`
}

// State classifies one marker. agent_started counts only when it names a
// real child distinct from the bridge: markers from older bridges, written
// before cmd.Start with the bridge's own pid, never prove a start.
func (m StartMarker) State() StartState {
	switch m.Event {
	case MarkerAgentStarted:
		if m.PID > 0 && m.BridgePID > 0 && m.PID != m.BridgePID {
			return StartAgentStarted
		}
		return StartUnconfirmed
	case MarkerAgentStartFailed:
		return StartNotStarted
	case MarkerLaunchIntent:
		return StartLaunchIntent
	default:
		return StartUnconfirmed
	}
}

// ReadStartMarker reads a marker; ok is false when it is missing or unreadable.
func ReadStartMarker(path string) (StartMarker, bool) {
	var m StartMarker
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &m) != nil || m.Event == "" {
		return StartMarker{}, false
	}
	return m, true
}

// ClassifyStartMarkerFile gives the final classification of an on-disk marker
// once no further writes can be expected (after exit, or during recovery).
func ClassifyStartMarkerFile(path string) (StartMarker, StartState) {
	m, ok := ReadStartMarker(path)
	if !ok {
		return StartMarker{}, StartUnconfirmed
	}
	st := m.State()
	if st == StartLaunchIntent {
		st = StartUnconfirmed // intent without an outcome proves nothing
	}
	return m, st
}

// zeroToNil renders a zero value as JSON null.
func zeroToNil[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}

// newStartAnchor samples the host anchor that bridge markers are mapped
// through; take it before the bridge is launched.
func newStartAnchor() clockmono.Anchor { return clockmono.Sample() }

// StartFact is the resolved, host-timeline start record.
type StartFact struct {
	State       StartState `json:"state"`
	PID         int        `json:"pid,omitempty"`
	BridgePID   int        `json:"bridge_pid,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	MonoNS      int64      `json:"mono_ns,omitempty"`
	BridgeUTC   string     `json:"bridge_utc,omitempty"`
	ClockSource string     `json:"clock_source"`
	Error       string     `json:"error,omitempty"`
}

// ResolveStartFact places a marker on the host timeline. A host-shared
// monotonic reading is mapped through the host anchor, so wall-clock steps
// between the two processes cannot distort start skew; otherwise the
// bridge's own wall stamp is used.
func ResolveStartFact(m StartMarker, state StartState, anchor clockmono.Anchor) StartFact {
	f := StartFact{State: state, PID: m.PID, BridgePID: m.BridgePID, MonoNS: m.MonoNS, BridgeUTC: m.StartedAt, Error: m.Error}
	if f.BridgeUTC == "" {
		f.BridgeUTC = m.UTC
	}
	if state != StartAgentStarted {
		f.PID = 0
		return f
	}
	if m.MonoNS > 0 && !anchor.Wall.IsZero() && anchor.Source == clockmono.SourceHost && clockmono.Comparable(m.ClockSource) {
		f.StartedAt, f.ClockSource = anchor.At(m.MonoNS), "host_monotonic+bridge_marker"
	} else if t, err := time.Parse(time.RFC3339Nano, f.BridgeUTC); err == nil {
		f.StartedAt, f.ClockSource = t, "bridge_wall+bridge_marker"
	} else {
		f.StartedAt, f.ClockSource = time.Now(), "host_observed+bridge_marker"
	}
	return f
}

// WaitStartFact polls the marker until it reaches a terminal state or limit
// elapses, then re-reads it once more so a marker written just as the wait
// ended is not raced. Anything short of a terminal marker is unconfirmed.
func WaitStartFact(ctx context.Context, path string, limit time.Duration, anchor clockmono.Anchor) StartFact {
	deadline := time.Now().Add(limit)
	last := StartLaunchIntent
	for {
		if m, ok := ReadStartMarker(path); ok {
			if st := m.State(); st.Terminal() {
				return ResolveStartFact(m, st, anchor)
			}
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	m, ok := ReadStartMarker(path)
	if ok {
		if st := m.State(); st.Terminal() {
			return ResolveStartFact(m, st, anchor)
		}
		last = m.State()
	}
	f := ResolveStartFact(m, StartUnconfirmed, anchor)
	switch {
	case !ok:
		f.Error = "no readable bridge start marker"
	case f.Error == "":
		f.Error = "bridge start marker stopped at " + string(last)
	}
	return f
}

// WriteStartMarker atomically replaces the marker (temp file in the same
// directory, fsync, rename, best-effort directory fsync) so a reader or a
// crash never observes a partial document.
func WriteStartMarker(path string, m StartMarker) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".marker-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(data, '\n'))
	err = errors.Join(err, tmp.Sync(), tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if d, dErr := os.Open(dir); dErr == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// LaunchOptions tunes LaunchWithStartMarker.
type LaunchOptions struct {
	// Anchor is the bridge's wall/monotonic anchor; zero samples one now.
	Anchor clockmono.Anchor
	// Write persists one marker; nil means WriteStartMarker. Tests inject
	// failures here.
	Write func(path string, m StartMarker) error
}

// ErrStartMarker reports that a start marker could not be persisted.
var ErrStartMarker = errors.New("start marker")

// LaunchWithStartMarker starts cmd and records the truthful outcome at path:
//
//   - launch_intent before cmd.Start (if it cannot be written, cmd is never
//     started);
//   - agent_start_failed when cmd.Start fails (never agent_started);
//   - agent_started with the real child pid and the wall + monotonic instant
//     sampled immediately after cmd.Start;
//   - if agent_started cannot be persisted, the child is SIGKILLed and
//     reaped, start_unconfirmed is attempted, and an error is returned.
//
// It returns the last marker written (or attempted). With an empty path it
// only starts cmd.
func LaunchWithStartMarker(cmd *exec.Cmd, path string, opts LaunchOptions) (StartMarker, error) {
	if path == "" {
		if err := cmd.Start(); err != nil {
			return StartMarker{}, fmt.Errorf("start command: %w", err)
		}
		return StartMarker{}, nil
	}
	write := opts.Write
	if write == nil {
		write = WriteStartMarker
	}
	anchor := opts.Anchor
	if anchor.Wall.IsZero() {
		anchor = clockmono.Sample()
	}
	bridgePID := os.Getpid()
	stamp := func(event string, mono int64) StartMarker {
		return StartMarker{
			Event: event, BridgePID: bridgePID, MonoNS: mono, MonotonicNS: max(0, mono-anchor.MonoNS),
			UTC: anchor.At(mono).UTC().Format(time.RFC3339Nano), ClockSource: clockmono.Source(),
		}
	}
	intent := stamp(MarkerLaunchIntent, clockmono.Now())
	if err := write(path, intent); err != nil {
		return intent, fmt.Errorf("%w: launch_intent: %v (command not started)", ErrStartMarker, err)
	}
	if err := cmd.Start(); err != nil {
		failed := stamp(MarkerAgentStartFailed, clockmono.Now())
		failed.Error = err.Error()
		startErr := fmt.Errorf("start command: %w", err)
		if wErr := write(path, failed); wErr != nil {
			return failed, errors.Join(startErr, fmt.Errorf("%w: agent_start_failed: %v", ErrStartMarker, wErr))
		}
		return failed, startErr
	}
	started := stamp(MarkerAgentStarted, clockmono.Now()) // sampled immediately after Start
	started.PID = cmd.Process.Pid
	started.StartedAt = started.UTC
	if wErr := write(path, started); wErr != nil {
		_ = cmd.Process.Signal(os.Kill)
		_ = cmd.Wait()
		unconfirmed := stamp(MarkerStartUnconfirmed, clockmono.Now())
		unconfirmed.Error = fmt.Sprintf("agent_started marker not persisted (child %d killed): %v", started.PID, wErr)
		_ = write(path, unconfirmed)
		return unconfirmed, fmt.Errorf("%w: agent_started: %v (child %d killed)", ErrStartMarker, wErr, started.PID)
	}
	return started, nil
}
