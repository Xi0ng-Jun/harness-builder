package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"harness-builder/internal/experiment"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

func TestParseStages(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		target string
		ok     bool
	}{
		{[]string{"optimize"}, "deliver", true},
		{[]string{"optimize", "--until", "baseline"}, "baseline", true},
		{[]string{"optimize", "--until=develop", "--accept-plan", "x"}, "develop", true},
		{[]string{"optimize", "--resume", "000001", "--until", "deliver"}, "deliver", true},
		{[]string{"optimize", "--until", "exam"}, "", false},
		{[]string{"optimize", "--until", "check"}, "", false},
		{[]string{"optimize", "--until"}, "", false},
		{[]string{"optimize", "--until", "baseline", "--until", "develop"}, "", false},
		{[]string{"optimize", "--until", "--foreground"}, "", false},
		{[]string{"plan", "--until", "baseline"}, "", false},
		{[]string{"plan"}, "deliver", true},
	} {
		opts, err := parseStatic(tc.args)
		if (err == nil) != tc.ok || tc.ok && opts.target != tc.target {
			t.Errorf("%v: %q %v", tc.args, opts.target, err)
		}
	}
}

func TestGoArgs(t *testing.T) {
	got, err := goArgs([]string{"go", "--until", "baseline", "--accept-plan", "x"})
	if err != nil || !slices.Equal(got, []string{"optimize", "--until", "baseline", "--accept-plan", "x", "--foreground"}) {
		t.Fatal(got, err)
	}
	got, err = goArgs([]string{"go", "--detach", "--resume", "000002"})
	if err != nil || !slices.Equal(got, []string{"optimize", "--resume", "000002"}) {
		t.Fatal(got, err)
	}
	for _, bad := range [][]string{{"go", "--detach", "--detach"}, {"go", "--detach=1"}, {"go", "--foreground"}, {"go", "--sandbox", "local"}, {"go", "--materials=notes"}} {
		if _, err := goArgs(bad); err == nil {
			t.Error("accepted", bad)
		}
	}
	// The exam refusal stays with optimize: no isolated backend is implied.
	if got, _ = goArgs([]string{"go", "--exam"}); !slices.Contains(got, "--exam") {
		t.Fatal(got)
	}
}

func captureCLI(t *testing.T, args ...string) (int, plan.Object) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan []byte)
	go func() { raw, _ := io.ReadAll(r); done <- raw }()
	old := os.Stdout
	os.Stdout = w
	code, handled := runStandalone(args, bufio.NewReader(strings.NewReader("")), false, nil)
	os.Stdout = old
	w.Close()
	raw := <-done
	r.Close()
	var row plan.Object
	if !handled || json.Unmarshal(raw, &row) != nil {
		t.Fatalf("%v: %t %s", args, handled, raw)
	}
	return code, row
}

func TestStagedPreview(t *testing.T) {
	p := staticFixture(t)
	if _, err := p.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	limits := []string{"--json", "optimize", "--time-limit", "90s", "--development-time", "1m"}
	code, full := captureCLI(t, limits...)
	if code != 0 || full["plan_id"] != p.ID || full["target"] != "deliver" || slices.Contains(full["next_command"].([]any), "--until") {
		t.Fatal(code, full["plan_id"], full["target"], full["next_command"])
	}
	narrow, _ := experiment.ApprovalID(p, "baseline")
	if b := full["budget"].(plan.Object)["baseline"].(plan.Object); b["runs"] != float64(0) || b["max_runs"] != float64(0) {
		t.Fatal("unexpected automatic baseline budget", b)
	}
	code, row := captureCLI(t, append(slices.Clone(limits), "--until", "baseline")...)
	if b := row["budget"].(plan.Object)["baseline"].(plan.Object); b["runs"] != float64(2) || b["max_runs"] != float64(4) {
		t.Fatal("incorrect explicit baseline budget", b)
	}
	if code != 0 || row["plan_id"] != narrow || row["target"] != "baseline" || row["next_action"] != "confirm_plan" {
		t.Fatal(code, row["plan_id"], row["target"], row["next_action"])
	}
	if raw, _ := json.Marshal(row); bytes.Contains(raw, []byte(p.ID)) {
		t.Fatal("narrow preview disclosed the full approval ID")
	}
	if cmd := row["next_command"].([]any); cmd[len(cmd)-2] != "--until" || cmd[len(cmd)-1] != "baseline" {
		t.Fatal(cmd)
	}
	for _, tc := range [][]string{
		{"--until", "baseline", "--accept-plan", p.ID},
		{"--until", "develop", "--accept-plan", narrow},
		{"--accept-plan", narrow},
	} {
		code, row = captureCLI(t, append(slices.Clone(limits), tc...)...)
		if code != 1 || row["issues"].([]any)[0].(plan.Object)["code"] != "PLAN_CHANGED" {
			t.Fatal(tc, code, row)
		}
	}
	if _, err := os.Stat(experimentsDir); !os.IsNotExist(err) {
		t.Fatal("refused approval created an experiment", err)
	}
	if code, row = captureCLI(t, "--json", "go", "--sandbox", "local"); code != 2 || row["stage"] != "go" {
		t.Fatal(code, row)
	}
}

func TestScopeCommand(t *testing.T) {
	base := []string{"hb-host", "optimize", "--resume", "000001"}
	if got := scopeCommand(base, "develop").([]string); !slices.Equal(got, append(slices.Clone(base), "--until", "develop")) || len(base) != 4 {
		t.Fatal(got, base)
	}
	if got := scopeCommand(base, "deliver").([]string); !slices.Equal(got, base) {
		t.Fatal(got)
	}
}

// Narrow approvals cannot widen, stages finish without delivery and every
// extension keeps the original clock, budget and baseline.
func TestStagedOptimization(t *testing.T) {
	var edits, solves atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			System   string
			Messages []struct{ Content string }
		}
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		text := "{}"
		if strings.Contains(body.System, "This is the portable file editor.") {
			if edits.Add(1) == 1 {
				text = `{"files":{"prompt.txt":"Candidate"},"test":"D01","reason":"trial"}`
			} else {
				text = `{"files":{"prompt.txt":"Revised"},"reason":"after practice"}`
			}
		} else {
			solves.Add(1)
		}
		json.NewEncoder(w).Encode(plan.Object{"model": "offline", "content": []plan.Object{{"type": "text", "text": text}}, "usage": plan.Object{"input_tokens": 15, "output_tokens": 7}})
	}))
	defer server.Close()
	p := staticFixture(t)
	cleanupSnapshots(t, p)
	t.Setenv("ANTHROPIC_BASE_URL", server.URL)
	ctx := t.Context()
	if _, err := p.Qualify(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	ids := map[string]string{}
	for _, stage := range stages {
		id, err := experiment.ApprovalID(p, stage)
		if err != nil || len(id) != 64 {
			t.Fatal(id, err)
		}
		ids[stage] = id
	}
	if ids["deliver"] != p.ID || ids["baseline"] == ids["develop"] || ids["baseline"] == p.ID || ids["develop"] == p.ID {
		t.Fatal("approval IDs are not scoped", ids)
	}
	if _, err := experiment.ApprovalID(p, "exam"); err == nil {
		t.Fatal("issued an exam approval")
	}
	// A narrower approval never opens a wider scope, nor the reverse.
	for _, pair := range [][2]string{{"baseline", "develop"}, {"baseline", "deliver"}, {"develop", "deliver"}, {"deliver", "baseline"}} {
		if _, err := experiment.OpenUntil(ctx, p, ids[pair[0]], "test", nil, pair[1]); err == nil || !strings.Contains(err.Error(), "PLAN_CHANGED") {
			t.Fatal(pair, err)
		}
	}
	if entries, err := os.ReadDir(experimentsDir); err == nil && len(entries) != 0 {
		t.Fatal("refused approval created an experiment")
	}
	run := func(stage string, saved *experiment.Session) (*experiment.Session, plan.Object) {
		t.Helper()
		s, err := experiment.OpenUntil(ctx, p, ids[stage], "test", saved, stage)
		if err != nil {
			t.Fatal(stage, err)
		}
		defer s.Close()
		r, err := s.Start(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Stop()
		out, err := r.Optimize()
		if err != nil || out["reached"] != true || out["target"] != stage {
			t.Fatal(stage, out, err)
		}
		return s, out
	}
	first, out := run("baseline", nil)
	deadline := first.Deadline
	if edits.Load() != 0 || solves.Load() != 3 {
		t.Fatal("baseline stage", edits.Load(), solves.Load())
	}
	for _, step := range out["steps"].([]any) {
		if name := step.(plan.Object)["step"]; name != "check" && name != "baseline" {
			t.Fatal("baseline stage ran", name)
		}
	}
	result, err := experiment.Results(first.State, false)
	if err != nil || result["stage"] == "delivered" || result["output"] != nil || result["outcome"].(plan.Object)["code"] != "STAGE_REACHED" {
		t.Fatal(result["stage"], result["outcome"], err)
	}
	h, err := readHistory("000001", 0, 0)
	if err != nil || h.delivered || h.staged != "baseline" {
		t.Fatal(h, err)
	}
	if rows, err := listExperiments(); err != nil || len(rows) != 1 || rows[0].Stage != "baseline_reached" {
		t.Fatal(rows, err)
	}
	saved, err := experiment.Resume(p, "000001")
	if err != nil {
		t.Fatal("staged run treated as finished:", err)
	}
	// The baseline approval cannot be reused to extend the run.
	if _, err = experiment.OpenUntil(ctx, p, ids["baseline"], "test", saved, "develop"); err == nil {
		t.Fatal("baseline approval extended to development")
	}
	second, _ := run("develop", saved)
	if second.Deadline != deadline || edits.Load() != 2 || solves.Load() != 4 {
		t.Fatal("develop stage", second.Deadline, deadline, edits.Load(), solves.Load())
	}
	result, err = experiment.Results(second.State, false)
	if err != nil || result["stage"] != "nominated" || result["outcome"].(plan.Object)["code"] != "STAGE_REACHED" {
		t.Fatal(result["stage"], result["outcome"], err)
	}
	if saved, err = experiment.Resume(p, "000001"); err != nil {
		t.Fatal(err)
	}
	third, out := run("deliver", saved)
	if third.Deadline != deadline || edits.Load() != 2 || solves.Load() != 5 {
		t.Fatal("deliver stage", edits.Load(), solves.Load())
	}
	result, err = experiment.Results(third.State, false)
	if err != nil || result["stage"] != "delivered" || result["outcome"].(plan.Object)["code"] != nil {
		t.Fatal(result["stage"], result["outcome"], err)
	}
	if _, err = experiment.Resume(p, "000001"); err == nil || !strings.Contains(err.Error(), "ALREADY_DELIVERED") {
		t.Fatal(err)
	}
	counts := map[string]int{}
	raw, err := os.ReadFile(filepath.Join(third.State, "model-requests.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		var row struct {
			Pool     string
			Requests int
		}
		if err = json.Unmarshal(line, &row); err != nil {
			t.Fatal(err)
		}
		counts[row.Pool] += row.Requests
	}
	if counts["check"] != 1 || counts["baseline"] != 2 || counts["dev"] != 3 || counts["delivery"] != 1 {
		t.Fatal("repeated work across stages", counts)
	}
	var scopes []string
	started := 0
	if _, err = ledger.Read(third.Log, func(e ledger.Record) error {
		switch e.Kind {
		case "experiment_started", "plan_accepted", "evaluation_frozen":
			started++
		case "workflow_authorized":
			var data struct {
				Target   string `json:"target"`
				Approval string `json:"approval_id"`
			}
			if err := json.Unmarshal(e.Data, &data); err != nil || data.Approval != ids[data.Target] {
				t.Error("unbound authorization", string(e.Data))
			}
			scopes = append(scopes, data.Target)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if started != 3 || !slices.Equal(scopes, []string{"baseline", "develop", "deliver"}) {
		t.Fatal(started, scopes)
	}
}
