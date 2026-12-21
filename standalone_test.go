package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"harness-builder/internal/experiment"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/site"
)

// A qualification worker and its version probe re-enter the real CLI.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && (os.Args[1] == "_worker" || os.Args[1] == "--version" || os.Args[1] == "_solver" || os.Args[1] == "_developer") {
		main()
		return
	}
	os.Exit(m.Run())
}

func staticFixture(t *testing.T) *plan.Plan {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "private-canary")
	root, err := createExample("demo", "tickets-native")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(root)
	if _, err = site.Prepare(root, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}
	row, err := project.DiscoverPortable(root, "")
	if err != nil {
		t.Fatal(err)
	}
	draft := row["draft"].(plan.Object)
	draft["evaluation"].(plan.Object)["scores"] = []int{1, 0, 0}
	draft["limits"] = plan.Object{"parallel_runs": 2}
	draft["materials"] = plan.Object{"paths": []string{"notes", "extra.txt", "notes"}}
	if err = os.WriteFile("extra.txt", []byte("additional input"), 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	if _, fallback, err := project.Connect(root, "", bytes.NewReader(raw), true); err != nil || fallback != nil {
		t.Fatal(err)
	}
	p, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Configure("90s", "1m"); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestStaticFreeze(t *testing.T) {
	p := staticFixture(t)
	ctx := t.Context()
	state := t.TempDir()
	dest := filepath.Join(state, "frozen")
	t.Cleanup(func() {
		filepath.WalkDir(dest, func(path string, e os.DirEntry, err error) error {
			if err == nil && e.IsDir() {
				return os.Chmod(path, 0700)
			}
			return err
		})
	})
	if _, err := p.Freeze(ctx, state, p.ID); err == nil {
		t.Fatal("accepted without qualification")
	}
	if _, err := p.Qualify(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Freeze(ctx, state, "wrong"); err == nil {
		t.Fatal("accepted wrong plan")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := p.Freeze(cancelled, state, p.ID); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := os.WriteFile("extra.txt", []byte("changed"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Freeze(ctx, state, p.ID); err == nil {
		t.Fatal("accepted changed material")
	}
	if err := os.WriteFile("extra.txt", []byte("additional input"), 0700); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(state); err != nil || len(files) != 0 {
		t.Fatal(files, err)
	}
	hash, err := p.Freeze(ctx, state, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Freeze(ctx, state, p.ID); err == nil {
		t.Fatal("replaced frozen snapshot")
	}
	if _, err = identity.Check(dest, p.Inputs, p.ID, hash); err != nil {
		t.Fatal(err)
	}
	for _, missing := range []string{"scenario/private", "scenario/practice/D01/tests", "scenario/practice/H01", "materials/000002"} {
		if _, err = os.Lstat(filepath.Join(dest, missing)); !os.IsNotExist(err) {
			t.Fatal(missing, err)
		}
	}
	for _, present := range []string{"scenario/practice/D01/environment/input.txt", "scenario/tasks/H01/tests/case/label", "scenario/harness/prompt.txt", "materials/000001/extra.txt/extra.txt"} {
		if _, err = os.Stat(filepath.Join(dest, present)); err != nil {
			t.Fatal(err)
		}
	}
	err = filepath.WalkDir(dest, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if info.Mode()&0222 != 0 {
			t.Errorf("writable: %s", path)
		}
		if !e.IsDir() {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if bytes.Contains(raw, []byte("private-canary")) {
				t.Error("credential in snapshot")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(dest, "scenario/harness/prompt.txt")
	if err = os.Chmod(target, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(target, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = identity.Check(dest, p.Inputs, p.ID, hash); err == nil {
		t.Fatal("accepted tampering")
	}
	if err = p.Recheck(ctx); err != nil {
		t.Fatal("changed original", err)
	}
}

func cleanupSnapshots(t *testing.T, p *plan.Plan) {
	t.Helper()
	t.Cleanup(func() {
		filepath.WalkDir(p.Project.Root, func(path string, e os.DirEntry, err error) error {
			if err == nil && e.IsDir() {
				return os.Chmod(path, 0700)
			}
			return err
		})
	})
}

func TestApprovedWindow(t *testing.T) {
	p := staticFixture(t)
	ctx := t.Context()
	cleanupSnapshots(t, p)
	if _, err := p.Qualify(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := experiment.Open(ctx, p, "different", "test", nil); err == nil {
		t.Fatal("accepted mismatched plan")
	}
	if _, err := os.Stat(experimentsDir); !os.IsNotExist(err) {
		t.Fatal("reserved without approval")
	}
	s, err := experiment.Open(ctx, p, p.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err = experiment.Resume(p, "000001"); err == nil || !strings.Contains(err.Error(), "ALREADY_RUNNING") {
		t.Fatal(err)
	}
	if _, err = experiment.Open(ctx, p, p.ID, "test", nil); err == nil {
		t.Fatal("reused number")
	}
	s.Close()
	next, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	saved, err := experiment.Resume(next, "000001")
	if err != nil {
		t.Fatal(err)
	}
	if next.ID != p.ID || !saved.Deadline.Equal(s.Deadline) {
		t.Fatal("changed window")
	}
	reopened, err := experiment.Open(ctx, next, p.ID, "test", saved)
	if err != nil {
		t.Fatal(err)
	}
	reopened.Close()
	h, err := readHistory("000001", 0, 10)
	if err != nil || h.Count != 6 || h.deadline != s.Deadline.Unix() {
		t.Fatal(h, err)
	}
	if err = os.WriteFile(filepath.Join(s.State, "split.lock.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = experiment.Resume(next, "000001"); err == nil {
		t.Fatal("accepted changed split")
	}
}

func TestApprovedRecovery(t *testing.T) {
	p := staticFixture(t)
	ctx := t.Context()
	cleanupSnapshots(t, p)
	log := filepath.Join(experimentsDir, "000001/state/ledger")
	if _, err := p.Qualify(ctx, "", func(n int, id string) {
		if n == 1 {
			if err := os.MkdirAll(log, 0700); err != nil {
				t.Fatal(err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := p.CheckNumber(); err == nil {
		t.Fatal("approved stale number")
	}
	deadline := time.Now().Unix() + 90
	data, err := identity.Canonical(plan.Object{"experiment": p.Experiment, "plan_id": p.ID, "deadline": deadline})
	if err != nil {
		t.Fatal(err)
	}
	line, err := ledger.Append(log, []ledger.Entry{{Kind: "experiment_started", Data: data}})
	if err != nil {
		t.Fatal(err)
	}
	head := filepath.Join(log, "head.json")
	raw, err := os.ReadFile(head)
	if err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(log, "pending.jsonl")
	if err = os.WriteFile(pending, append([]byte(`{"offset":0,"final":`+string(raw)+"}\n"), line...), 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(head); err != nil {
		t.Fatal(err)
	}
	if err = os.Truncate(filepath.Join(log, "ledger.jsonl"), 10); err != nil {
		t.Fatal(err)
	}
	saved, err := experiment.Resume(p, "000001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = experiment.Open(ctx, p, "wrong", "test", saved); err == nil {
		t.Fatal("unauthorized recovery")
	}
	if _, err = os.Stat(pending); err != nil {
		t.Fatal("journal removed before approval")
	}
	s, err := experiment.Open(ctx, p, p.ID, "test", saved)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if s.Deadline.Unix() != deadline {
		t.Fatal("deadline reset")
	}
	if _, err = os.Stat(pending); !os.IsNotExist(err) {
		t.Fatal("pending journal not recovered")
	}
	if _, err = experiment.Open(ctx, p, p.ID, "test", saved); err == nil {
		t.Fatal("accepted stale ledger head")
	}
	if _, err = ledger.Append(log, []ledger.Entry{{Kind: "workflow_finished", Data: json.RawMessage(`{"reached":true}`)}}); err != nil {
		t.Fatal(err)
	}
	if _, err = experiment.Resume(p, "000001"); err == nil || !strings.Contains(err.Error(), "ALREADY_DELIVERED") {
		t.Fatal(err)
	}
}

func TestStandaloneBaseline(t *testing.T) {
	p := staticFixture(t)
	ctx := t.Context()
	cleanupSnapshots(t, p)
	var first, second atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != "private-canary" || r.Header.Get("Authorization") != "" {
			t.Error("wrong model request")
		}
		raw, _ := io.ReadAll(r.Body)
		if bytes.Contains(raw, []byte("银行卡")) {
			if first.Add(1) == 1 {
				http.Error(w, "busy", 503)
				return
			}
		} else if bytes.Contains(raw, []byte("公司前台")) {
			second.Add(1)
		} else {
			t.Error("unexpected task")
		}
		io.WriteString(w, `{"model":"offline","content":[{"type":"text","text":"{}"}],"usage":{"input_tokens":12,"output_tokens":2}}`)
	}))
	defer upstream.Close()
	t.Setenv("ANTHROPIC_BASE_URL", upstream.URL)
	if _, err := p.Qualify(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	var saved *experiment.Session
	for i := 0; i < 2; i++ {
		s, err := experiment.Open(ctx, p, p.ID, "test", saved)
		if err != nil {
			t.Fatal(err)
		}
		r, err := s.Start(ctx)
		if err != nil {
			s.Close()
			t.Fatal(err)
		}
		err = r.Baseline()
		r.Stop()
		s.Close()
		if err != nil {
			t.Fatal(err)
		}
		if first.Load() != 2 || second.Load() != 1 {
			t.Fatal(first.Load(), second.Load())
		}
		saved, err = experiment.Resume(p, "000001")
		if err != nil {
			t.Fatal(err)
		}
	}
	finished, invalid := 0, 0
	previous := ""
	_, err := ledger.Read(saved.Log, func(e ledger.Record) error {
		if bytes.Contains(e.Data, []byte("private-canary")) {
			t.Error("upstream secret persisted")
		}
		if e.Kind == "baseline_run" && previous != "run_finished" {
			t.Error("non-atomic completion")
		}
		previous = e.Kind
		if e.Kind != "run_finished" {
			return nil
		}
		finished++
		var data struct {
			Pool, Run string
			Condition string `json:"condition_id"`
			Score     *float64
			Invalid   struct{ Verdict string }
			Usage     struct{ Requests int }
		}
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return err
		}
		if data.Pool != "baseline" || data.Usage.Requests != 1 || len(data.Condition) != 64 || data.Score == nil || *data.Score != 0 {
			t.Error(string(e.Data))
		}
		if data.Invalid.Verdict == "invalid" {
			invalid++
		}
		for _, name := range []string{"usage.json", "score/score.json", "record.json"} {
			if info, err := os.Stat(filepath.Join(saved.State, "dev/runs", data.Run, name)); err != nil || info.Mode()&0222 != 0 {
				t.Errorf("bad run evidence: %s", name)
			}
		}
		return nil
	})
	if err != nil || finished != 3 || invalid != 1 {
		t.Fatal(err, finished, invalid)
	}
}

func approvedRuntime(t *testing.T, ctx context.Context, url string) *experiment.Runtime {
	t.Helper()
	p := staticFixture(t)
	cleanupSnapshots(t, p)
	t.Setenv("ANTHROPIC_BASE_URL", url)
	if _, err := p.Qualify(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	s, err := experiment.Open(ctx, p, p.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	r, err := s.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Stop)
	return r
}

func TestAccessProbe(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		io.WriteString(w, `{"model":"offline","content":[{"type":"text","text":"{}"}]}`)
	}))
	defer server.Close()
	r := approvedRuntime(t, t.Context(), server.URL)
	id, ok, err := r.Check()
	if err != nil || id != "c0001" || !ok || calls.Load() != 1 {
		t.Fatal(id, ok, err, calls.Load())
	}
	var steps []string
	_, err = ledger.Read(r.Log, func(e ledger.Record) error {
		if e.Kind != "check_step" {
			return nil
		}
		var row struct {
			Step  string
			OK    bool
			Facts plan.Object
		}
		if err := json.Unmarshal(e.Data, &row); err != nil {
			return err
		}
		if !row.OK {
			t.Error(row)
		}
		if row.Step == "score_again" && row.Facts["same_score"] != true {
			t.Error(row)
		}
		if row.Step == "workspace" && (row.Facts["isolation"] != false || row.Facts["model_requests_forwarded"] != float64(0)) {
			t.Error(row)
		}
		steps = append(steps, row.Step)
		return nil
	})
	if err != nil || !slices.Equal(steps, []string{"enter", "score_empty", "run_initial", "score_again", "workspace"}) {
		t.Fatal(steps, err)
	}
}

func TestCancelDuringModelCall(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gone := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		io.Copy(io.Discard, req.Body)
		cancel()
		select {
		case <-req.Context().Done():
			gone <- struct{}{}
		case <-time.After(4 * time.Second):
			t.Error("upstream still active")
		}
	}))
	defer server.Close()
	r := approvedRuntime(t, ctx, server.URL)
	if _, _, err := r.Check(); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case <-gone:
	case <-time.After(2 * time.Second):
		t.Fatal("model request not cancelled")
	}
	last := ""
	_, err := ledger.Read(r.Log, func(e ledger.Record) error { last = e.Kind; return nil })
	if err != nil || last != "run_aborted" {
		t.Fatal(last, err)
	}
}
