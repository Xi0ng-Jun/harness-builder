package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
)

// trialFixture prepares the tickets-native project with an absolute project
// deadline and a local model stub. When deadline is 0 it sets now+3 AFTER
// staticFixture finishes so fixture setup never eats into the trial window.
func trialFixture(t *testing.T, deadline int64, handler http.HandlerFunc) (*plan.Plan, int64, string, *atomic.Int32) {
	t.Helper()
	p := staticFixture(t)
	if deadline == 0 {
		deadline = time.Now().Unix() + 3
	}
	t.Setenv("TMPDIR", t.TempDir())
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, req.Body)
		handler(w, req)
	}))
	t.Cleanup(server.Close)
	t.Setenv("ANTHROPIC_BASE_URL", server.URL)
	config := filepath.Join(p.Project.Root, "project.toml")
	raw, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(config, append([]byte("deadline = "+strconv.FormatInt(deadline, 10)+"\n"), raw...), 0600); err != nil {
		t.Fatal(err)
	}
	return p, deadline, filepath.Join(p.Project.Root, ".hb/exposures.jsonl"), &calls
}

func exposures(t *testing.T, log string) int {
	t.Helper()
	raw, err := os.ReadFile(log)
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Count(raw, []byte{'\n'})
}

// acceptTrial previews and then accepts a single trial through the CLI.
func acceptTrial(t *testing.T) (int, plan.Object) {
	t.Helper()
	code, proposal := captureCLI(t, "--json", "try", "D01")
	id, _ := proposal["plan_id"].(string)
	if code != 1 || id == "" {
		t.Fatal(code, proposal)
	}
	return captureCLI(t, "--json", "try", "D01", "--accept-plan", id)
}

func issueCode(row plan.Object) string {
	issues, _ := row["issues"].([]any)
	if len(issues) == 0 {
		return ""
	}
	code, _ := issues[0].(map[string]any)["code"].(string)
	return code
}

// A genuine upstream error inside the window remains an ordinary failed trial.
func TestTrialUpstreamErrorInsideWindow(t *testing.T) {
	_, _, log, calls := trialFixture(t, time.Now().Unix()+600, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"error":{"message":"stub failure"}}`)
	})
	code, row := acceptTrial(t)
	if code != 1 || issueCode(row) != "TRIAL_FAILED" || row["next_action"] != "review_trial" {
		t.Fatal(code, row)
	}
	if calls.Load() != 1 || exposures(t, log) != 1 {
		t.Fatal(calls.Load(), exposures(t, log))
	}
}

// The window closes while the model call is in flight; the deadline must win
// with TIME_LIMIT, the upstream call must be cancelled and the exposure kept.
func TestTrialDeadlineCutsInflightCall(t *testing.T) {
	gone := make(chan struct{}, 1)
	_, end, log, calls := trialFixture(t, 0, func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-req.Context().Done():
			gone <- struct{}{}
		case <-time.After(20 * time.Second):
			t.Error("upstream request not cancelled")
		}
	})
	code, row := acceptTrial(t)
	if code != 124 || issueCode(row) != "TIME_LIMIT" || row["next_action"] != "review_budget" {
		t.Fatal(code, row)
	}
	if now := time.Now(); now.Before(time.Unix(end, 0)) || now.After(time.Unix(end+3, 0)) {
		t.Fatal("returned outside the deadline window", now, end)
	}
	select {
	case <-gone:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request not cancelled")
	}
	if calls.Load() != 1 || exposures(t, log) != 1 {
		t.Fatal(calls.Load(), exposures(t, log))
	}
}

// The upstream answers with an error exactly when the window closes. Whichever
// component notices first, the closed window decides the outcome.
func TestTrialUpstreamErrorAtBoundary(t *testing.T) {
	var end int64
	var log string
	var calls *atomic.Int32
	_, end, log, calls = trialFixture(t, 0, func(w http.ResponseWriter, req *http.Request) {
		for time.Now().Before(time.Unix(end, 0)) {
			time.Sleep(time.Until(time.Unix(end, 0)))
		}
		w.Header().Set("content-type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"error":{"message":"stub failure"}}`)
	})
	code, row := acceptTrial(t)
	if code != 124 || issueCode(row) != "TIME_LIMIT" {
		t.Fatal(code, row)
	}
	if calls.Load() != 1 || exposures(t, log) != 1 {
		t.Fatal(calls.Load(), exposures(t, log))
	}
}

// SIGINT while the solver waits on the model stops the trial with 130/STOPPED.
func TestTrialInterrupt(t *testing.T) {
	gone := make(chan struct{}, 1)
	_, _, log, calls := trialFixture(t, time.Now().Unix()+600, func(w http.ResponseWriter, req *http.Request) {
		syscall.Kill(os.Getpid(), syscall.SIGINT)
		select {
		case <-req.Context().Done():
			gone <- struct{}{}
		case <-time.After(20 * time.Second):
			t.Error("upstream request not cancelled")
		}
	})
	code, row := acceptTrial(t)
	if code != 130 || issueCode(row) != "STOPPED" {
		t.Fatal(code, row)
	}
	select {
	case <-gone:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request not cancelled")
	}
	if calls.Load() != 1 || exposures(t, log) != 1 {
		t.Fatal(calls.Load(), exposures(t, log))
	}
}

// An expired window refuses the trial before any disclosure or model call.
func TestTrialExpiredWindow(t *testing.T) {
	p, _, log, calls := trialFixture(t, time.Now().Unix()+600, func(w http.ResponseWriter, req *http.Request) {})
	proposal, err := plan.ResolveTrial(p.Project.Root, "", p.Method, "D01")
	if err != nil {
		t.Fatal(err)
	}
	proposal.Plan.Project.Deadline = time.Now().Unix()
	if _, err = experiment.Try(t.Context(), proposal, proposal.ID); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	config := filepath.Join(p.Project.Root, "project.toml")
	raw, err := os.ReadFile(config)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(config, append([]byte("deadline = 1\n"), bytes.SplitN(raw, []byte{'\n'}, 2)[1]...), 0600); err != nil {
		t.Fatal(err)
	}
	if code, row := captureCLI(t, "--json", "try", "D01"); code != 124 || issueCode(row) != "TIME_LIMIT" {
		t.Fatal(code, row)
	}
	if code, row := captureCLI(t, "--json", "try", "D01", "--accept-plan", proposal.ID); code != 124 || issueCode(row) != "TIME_LIMIT" {
		t.Fatal(code, row)
	}
	if calls.Load() != 0 || exposures(t, log) != 0 {
		t.Fatal(calls.Load(), exposures(t, log))
	}
}
