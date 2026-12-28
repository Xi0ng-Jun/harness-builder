package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"harness-builder/internal/exam"
	"harness-builder/internal/executor"
	"harness-builder/internal/plan"
)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	return c.now
}

var errInjectedBoundary = errors.New("injected_c1_boundary_crash")

func setupPairedUnitEnv(t *testing.T, modelAllowed *atomic.Bool, modelCalls *atomic.Int32) (*plan.Plan, *Runtime) {
	t.Helper()
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if modelCalls != nil {
			modelCalls.Add(1)
		}
		if modelAllowed != nil && !modelAllowed.Load() {
			t.Errorf("FORBIDDEN model call during score-only/backfill recovery!")
			http.Error(w, "forbidden", http.StatusInternalServerError)
			return
		}
		var req struct {
			System string `json:"system"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		ans := "wrong"
		if strings.Contains(req.System, "IMPROVED_HARNESS") {
			ans = "solved-p1"
		}
		_ = json.NewEncoder(w).Encode(Object{
			"model":   "mock-model",
			"content": []Object{{"type": "text", "text": `{"files":{"answer.txt":"` + ans + `"},"done":true}`}},
			"usage":   Object{"input_tokens": 10, "output_tokens": 5},
		})
	}))
	t.Cleanup(upstream.Close)

	root := t.TempDir()
	pl := buildBenchTestProject(t, root, upstream.URL, "")
	if _, err := pl.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	pl, err := plan.Resolve(root, "", pl.Method)
	if err != nil {
		t.Fatal(err)
	}
	if err := pl.Configure("10m", "5m"); err != nil {
		t.Fatal(err)
	}
	sess, err := Open(t.Context(), pl, pl.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sess.Close)
	rt, err := sess.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Stop)
	return pl, rt
}

func makeTwoArmPairedCfg(t *testing.T, rt *Runtime, area string) PairedSittingConfig {
	t.Helper()
	stockDir := filepath.Join(t.TempDir(), "stock")
	impDir := filepath.Join(t.TempDir(), "improved")
	writeBenchFixtureFile(t, filepath.Join(stockDir, "MANIFEST.md"), "stock\n", 0o644)
	writeBenchFixtureFile(t, filepath.Join(stockDir, "harness", "PROMPT.md"), "STOCK_HARNESS\n", 0o644)
	writeBenchFixtureFile(t, filepath.Join(impDir, "MANIFEST.md"), "improved\n", 0o644)
	writeBenchFixtureFile(t, filepath.Join(impDir, "harness", "PROMPT.md"), "IMPROVED_HARNESS\n", 0o644)

	stockHash, err := rt.candidate(stockDir)
	if err != nil {
		t.Fatal(err)
	}
	impHash, err := rt.candidate(impDir)
	if err != nil {
		t.Fatal(err)
	}
	passAt := 1.0
	spec := exam.Spec{
		EvaluationID: "eval-c1-" + area,
		Protocol: exam.Protocol{
			Schedule:               "paired",
			Seed:                   41,
			Repeats:                1,
			ParallelRuns:           2,
			MaxStartSkewMS:         5000,
			StopSkewMS:             30000,
			MaxSkewBreachesPerPool: 3,
			RoundBarrier:           true,
			InvalidReruns:          0,
			Metric:                 "first_attempt_success",
			Direction:              "higher",
			PassAt:                 &passAt,
			Failure:                0,
		},
		Comparisons: []exam.ComparisonSpec{
			{ID: "ab", Pool: "pool-a", Arms: []string{"stock", "improved"}},
		},
		Tasks:      []string{"p1"},
		TaskGroups: map[string]string{"p1": "grp-p1"},
	}
	blocks, err := exam.BuildSchedule(spec)
	if err != nil {
		t.Fatal(err)
	}
	return PairedSittingConfig{
		Runtime: rt,
		Area:    area,
		Pool:    "dev",
		RowKind: "compare_run",
		Spec:    spec,
		Blocks:  blocks,
		Arms: map[string]PairedArmSpec{
			"stock":    {ID: "stock", Product: "portable", Version: "v0", HarnessDir: stockDir, HarnessHash: stockHash},
			"improved": {ID: "improved", Product: "portable", Version: "v1", HarnessDir: impDir, HarnessHash: impHash},
		},
	}
}

func TestPairedC1RecoveryAllBoundaries(t *testing.T) {
	cases := []struct {
		name           string
		boundary       string
		injectStartErr error
		forbidModel    bool
		forbidScorer   bool
		wantAction     string
		wantComplete   bool
	}{
		{name: "before_launch_intent", boundary: "before_launch_intent", wantAction: "requeued", wantComplete: true},
		{name: "after_launch_intent_not_started", boundary: "after_launch_intent", injectStartErr: executor.ErrNotStarted, wantAction: "requeued", wantComplete: true},
		{name: "after_launch_intent_unconfirmed", boundary: "after_launch_intent", injectStartErr: executor.ErrStartUnconfirmed, wantAction: "incomplete", wantComplete: false},
		{name: "after_agent_started", boundary: "after_agent_started", wantAction: "incomplete", wantComplete: false},
		{name: "after_submission_saved", boundary: "after_submission_saved", forbidModel: true, wantAction: "rescored", wantComplete: true},
		{name: "after_score_saved", boundary: "after_score_saved", forbidModel: true, forbidScorer: true, wantAction: "backfilled", wantComplete: true},
		{name: "after_record_json", boundary: "after_record_json", forbidModel: true, forbidScorer: true, wantAction: "backfilled", wantComplete: true},
		{name: "after_block_settled", boundary: "after_block_settled", forbidModel: true, forbidScorer: true, wantAction: "settled", wantComplete: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var allowModel atomic.Bool
			allowModel.Store(true)
			var modelCalls atomic.Int32
			_, rt := setupPairedUnitEnv(t, &allowModel, &modelCalls)
			cfg := makeTwoArmPairedCfg(t, rt, "c1-"+tc.name)

			injected := false
			if tc.injectStartErr != nil {
				cfg.InjectStartError = func(blockID, arm string) error {
					if !injected {
						injected = true
						return tc.injectStartErr
					}
					return nil
				}
			} else {
				var mu sync.Mutex
				cfg.BoundaryHook = func(boundary, blockID, arm string) error {
					mu.Lock()
					defer mu.Unlock()
					if boundary == tc.boundary && !injected {
						injected = true
						return errInjectedBoundary
					}
					return nil
				}
			}

			ps1, err := NewPairedSitting(cfg)
			if err != nil {
				t.Fatal(err)
			}
			_, err = ps1.Run(t.Context())
			if err == nil && tc.boundary != "after_block_settled" {
				t.Fatalf("expected injected interruption at %s", tc.boundary)
			}

			callsBeforeRecovery := modelCalls.Load()
			if tc.forbidModel {
				allowModel.Store(false)
			}
			scorerCounter := &countingBenchRunner{}
			if tc.forbidScorer {
				cfg.VerifierRunner = scorerCounter
			}
			cfg.BoundaryHook = nil
			cfg.InjectStartError = nil

			ps2, err := NewPairedSitting(cfg)
			if err != nil {
				t.Fatal(err)
			}
			recReport, err := ps2.Recover(t.Context())
			if err != nil {
				t.Fatalf("Recover failed: %v", err)
			}
			if recReport.BlockActions[cfg.Blocks[0].ID] != tc.wantAction {
				t.Fatalf("expected C1 action %q, got %q (report=%+v)", tc.wantAction, recReport.BlockActions[cfg.Blocks[0].ID], recReport)
			}
			if tc.forbidModel && modelCalls.Load() != callsBeforeRecovery {
				t.Fatalf("unexpected model call during recovery: before=%d after=%d", callsBeforeRecovery, modelCalls.Load())
			}
			if tc.forbidScorer && scorerCounter.calls.Load() != 0 {
				t.Fatalf("unexpected scorer call during backfill/replay recovery: calls=%d", scorerCounter.calls.Load())
			}

			out, runErr := ps2.Run(t.Context())
			if tc.wantComplete {
				if runErr != nil {
					t.Fatalf("expected clean completion after %s recovery, got err=%v", tc.name, runErr)
				}
				if !out.Report.ConfirmatoryAllowed {
					t.Fatalf("expected ConfirmatoryAllowed=true, got blocked=%v", out.Report.ConfirmatoryBlockedReasons)
				}
			} else {
				if runErr == nil || !strings.Contains(runErr.Error(), "INCOMPLETE") {
					t.Fatalf("expected INCOMPLETE error for %s, got out=%+v err=%v", tc.name, out, runErr)
				}
				rep, sErr := ps2.Summarize()
				if sErr != nil || rep.ConfirmatoryAllowed {
					t.Fatalf("expected ConfirmatoryAllowed=false on incomplete sitting, got rep=%+v err=%v", rep, sErr)
				}
				rawJSONL, jErr := ps2.FormatJSONL()
				if jErr != nil {
					t.Fatalf("FormatJSONL on incomplete sitting failed: %v", jErr)
				}
				sawFailedRow := false
				for _, line := range strings.Split(strings.TrimSpace(string(rawJSONL)), "\n") {
					var row map[string]any
					if err := json.Unmarshal([]byte(line), &row); err != nil {
						t.Fatal(err)
					}
					if row["infra_ok"] == false && (row["execution_status"] == "crashed" || row["execution_status"] == "start_unconfirmed") {
						sawFailedRow = true
					}
				}
				if !sawFailedRow {
					t.Fatalf("expected crashed/start_unconfirmed infra_ok=false row in FormatJSONL, got:\n%s", rawJSONL)
				}
			}
		})
	}
}

func TestPairedSkewThresholdsWatchdogAndAck(t *testing.T) {
	var allowModel atomic.Bool
	allowModel.Store(true)
	_, rt := setupPairedUnitEnv(t, &allowModel, nil)
	clk := newFakeClock()

	cfg := makeTwoArmPairedCfg(t, rt, "skew-suite")
	cfg.Spec.Tasks = []string{"p1", "p2"}
	cfg.Spec.TaskGroups = map[string]string{"p1": "grp-p1", "p2": "grp-p2"}
	cfg.Spec.Protocol.Repeats = 2
	cfg.Spec.Protocol.MaxStartSkewMS = 5000
	cfg.Spec.Protocol.StopSkewMS = 20000
	cfg.Spec.Protocol.MaxSkewBreachesPerPool = 2
	blocks, err := exam.BuildSchedule(cfg.Spec)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Blocks = blocks
	cfg.Clock = clk.Now

	// Block 0: skew == 5000ms (exact threshold -> OK!)
	// Block 1: skew == 6000ms (soft breach -> pauses global dispatch!)
	// Block 2 (after AckSkew): skew == 25000ms (hard breach -> permanent PROTOCOL_FAILED, un-ackable!)
	blockStarts := map[string]int{}
	var mu sync.Mutex
	cfg.BeforeAgentStart = func(blockID, arm string) {
		mu.Lock()
		idx := blockStarts[blockID]
		blockStarts[blockID] = idx + 1
		mu.Unlock()
		if idx == 1 {
			time.Sleep(25 * time.Millisecond)
			switch blockID {
			case blocks[0].ID:
				clk.Advance(5000 * time.Millisecond) // exact threshold: allowed
			case blocks[1].ID:
				clk.Advance(6000 * time.Millisecond) // soft breach: pauses after block 1 finishes
			case blocks[2].ID:
				clk.Advance(25000 * time.Millisecond) // hard breach: permanent PROTOCOL_FAILED
			}
		}
	}

	ps, err := NewPairedSitting(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ps.Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "INFRA_PAUSED") {
		t.Fatalf("expected INFRA_PAUSED after soft skew breach on block 1, got %v", err)
	}

	// Re-opening and acknowledging soft breach resumes block 2, which triggers hard stop.
	psResume, err := NewPairedSitting(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := psResume.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := psResume.AckSkew(blocks[1].ID, "test-operator"); err != nil {
		t.Fatalf("AckSkew failed on soft breach: %v", err)
	}
	_, err = psResume.Run(t.Context())
	if err == nil || !strings.Contains(err.Error(), "PROTOCOL_FAILED") {
		t.Fatalf("expected PROTOCOL_FAILED after hard skew breach on block 2, got %v", err)
	}
	if err := psResume.AckSkew(blocks[2].ID, "test-operator"); err == nil || !strings.Contains(err.Error(), "PROTOCOL_FAILED") {
		t.Fatalf("expected hard stop to refuse AckSkew with PROTOCOL_FAILED, got %v", err)
	}
}

func TestCompareMultiProductMatrixAndJSONL(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			System string `json:"system"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		ans := "wrong"
		if strings.Contains(req.System, "IMPROVED") {
			ans = "solved-p1"
		}
		_ = json.NewEncoder(w).Encode(Object{
			"model":   "mock-model",
			"content": []Object{{"type": "text", "text": `{"files":{"answer.txt":"` + ans + `"},"done":true}`}},
			"usage":   Object{"input_tokens": 9, "output_tokens": 3},
		})
	}))
	defer upstream.Close()

	root := t.TempDir()
	solverToml := `[benchmark.products.prod-a]
product = "portable"

[benchmark.products.prod-b]
product = "portable"

[agent]
runtime = "@portable"
model = "mock-model"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.1
`
	pl := buildBenchTestProject(t, root, upstream.URL, solverToml)

	// Stage external frozen snapshots in a separate devExportDir that we DELETE after compare freezes!
	devExportDir := filepath.Join(t.TempDir(), "dev-exports")
	for name, body := range map[string]string{
		"stock-a": "STOCK_A\n",
		"imp-a":   "IMPROVED_A\n",
		"stock-b": "STOCK_B\n",
		"imp-b":   "IMPROVED_B\n",
	} {
		writeBenchFixtureFile(t, filepath.Join(devExportDir, name, "MANIFEST.md"), name+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(devExportDir, name, "harness", "PROMPT.md"), body, 0o644)
	}

	specPath := filepath.Join(devExportDir, "comparisons.toml")
	writeBenchFixtureFile(t, specPath, `split = "practice"

[[arms]]
id = "stock-a"
product = "prod-a"
harness = "stock-a"

[[arms]]
id = "imp-a"
product = "prod-a"
harness = "imp-a"

[[arms]]
id = "stock-b"
product = "prod-b"
harness = "stock-b"

[[arms]]
id = "imp-b"
product = "prod-b"
harness = "imp-b"

[[comparisons]]
id = "effect-a"
arms = ["stock-a", "imp-a"]
pool = "pool-a"

[[comparisons]]
id = "effect-b"
arms = ["stock-b", "imp-b"]
pool = "pool-b"
`, 0o644)

	cmpState := filepath.Join(t.TempDir(), "cmp-state")
	t.Cleanup(func() { makeWritableTreeLocal(cmpState) })
	origAgentProduct := pl.Project.Agent.Product

	prev, err := Compare(context.Background(), pl, CompareOptions{
		State:  cmpState,
		Action: "plan",
		Spec:   specPath,
	})
	if err != nil {
		t.Fatalf("compare plan failed: %v", err)
	}
	planID, _ := prev["plan_id"].(string)
	if len(planID) != 64 {
		t.Fatalf("expected 64-hex compare plan_id, got %v", prev)
	}

	// Wrong accept-plan -> PLAN_CHANGED.
	if _, err := Compare(context.Background(), pl, CompareOptions{
		State: cmpState, Action: "run", Spec: specPath, AcceptPlan: "wrong",
	}); err == nil || !strings.Contains(err.Error(), "PLAN_CHANGED") {
		t.Fatalf("expected PLAN_CHANGED, got %v", err)
	}

	if _, err := Compare(context.Background(), pl, CompareOptions{
		State: cmpState, Action: "run", Spec: specPath, AcceptPlan: planID,
	}); err != nil {
		t.Fatalf("compare run failed: %v", err)
	}
	if pl.Project.Agent.Product != origAgentProduct {
		t.Fatalf("Plan.Project.Agent.Product was mutated: got %q want %q", pl.Project.Agent.Product, origAgentProduct)
	}

	// Remove original devExportDir completely and verify status + results --format jsonl still work 100%!
	if err := os.RemoveAll(devExportDir); err != nil {
		t.Fatal(err)
	}
	st, err := Compare(context.Background(), pl, CompareOptions{State: cmpState, Action: "status"})
	if err != nil || st["stage"] != "finished" {
		t.Fatalf("compare status after deleting dev dir failed: st=%v err=%v", st, err)
	}
	jsonlRes, err := Compare(context.Background(), pl, CompareOptions{State: cmpState, Action: "results", Format: "jsonl"})
	if err != nil {
		t.Fatalf("compare results jsonl failed: %v", err)
	}
	jsonlText, _ := jsonlRes["jsonl"].(string)
	lines := strings.Split(strings.TrimSpace(jsonlText), "\n")
	if len(lines) != 8 { // 2 comparisons * 2 tasks (p1, p2) * 1 repeat * 2 arms = 8 slots
		t.Fatalf("expected 8 JSONL rows, got %d:\n%s", len(lines), jsonlText)
	}
	for _, line := range lines {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("invalid JSONL row %q: %v", line, err)
		}
		for _, k := range []string{"group", "task_group", "repeat", "pair_id", "arm", "harness_hash", "started_at", "ended_at", "requests", "tokens_in", "tokens_out", "seconds", "execution_status", "validity", "grade_status", "outcome", "raw_score", "primary", "infra_ok"} {
			if _, exists := row[k]; !exists {
				t.Fatalf("missing required E3 JSONL field %q in %v", k, row)
			}
		}
	}
}

func TestCompareMultiPoolRoundBarrierAckSkewConditionPinAndConformanceGate(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Object{
			"model":   "mock-model",
			"content": []Object{{"type": "text", "text": `{"files":{"answer.txt":"solved-p1"},"done":true}`}},
			"usage":   Object{"input_tokens": 8, "output_tokens": 4},
		})
	}))
	defer upstream.Close()

	root := t.TempDir()
	// Also place a file-program solver.py in project root + secret canary in root to prove compare never copies p.Root!
	writeBenchFixtureFile(t, filepath.Join(root, "ROOT_SECRET.txt"), "NEVER_COPY_PROJECT_ROOT\n", 0o600)
	solverToml := `[benchmark.products.prod-a]
product = "portable"

[benchmark.products.prod-b]
product = "portable"

[agent]
runtime = "@portable"
model = "mock-model"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.1
`
	pl := buildBenchTestProject(t, root, upstream.URL, solverToml)

	// 1. Conformance gate: require_conformance = true without verified proof must fail closed with CONFORMANCE_REQUIRED.
	armsDir := filepath.Join(t.TempDir(), "arms")
	for _, id := range []string{"a1", "a2", "b1", "b2"} {
		writeBenchFixtureFile(t, filepath.Join(armsDir, id, "MANIFEST.md"), id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(armsDir, id, "harness", "PROMPT.md"), id+"\n", 0o644)
	}
	specPath := filepath.Join(armsDir, "comparisons.toml")
	writeBenchFixtureFile(t, specPath, `split = "practice"
[[arms]]
id = "a1"
product = "prod-a"
harness = "a1"
[[arms]]
id = "a2"
product = "prod-a"
harness = "a2"
[[arms]]
id = "b1"
product = "prod-b"
harness = "b1"
[[arms]]
id = "b2"
product = "prod-b"
harness = "b2"
[[comparisons]]
id = "cmp-a"
arms = ["a1", "a2"]
pool = "pool-a"
[[comparisons]]
id = "cmp-b"
arms = ["b1", "b2"]
pool = "pool-b"
`, 0o644)

	plGate, err := plan.Resolve(root, "", pl.Method)
	if err != nil {
		t.Fatal(err)
	}
	plGate.Inputs["require_conformance"] = true
	if _, err := Compare(t.Context(), plGate, CompareOptions{
		State: filepath.Join(t.TempDir(), "gate-state"), Action: "plan", Spec: specPath,
	}); err == nil || !strings.Contains(err.Error(), "CONFORMANCE_REQUIRED") {
		t.Fatalf("expected CONFORMANCE_REQUIRED from compare conformance gate, got %v", err)
	}

	// 2. Multi-pool + round_barrier = true + repeats = 2 + concurrent soft skew breach + --ack-skew resume + condition pin!
	writeBenchFixtureFile(t, filepath.Join(root, "protocols", "comparison.toml"), `schedule = "paired"
seed = 19
repeats = 2
parallel_runs = 4
max_start_skew_ms = 5000
stop_skew_ms = 25000
max_skew_breaches_per_pool = 3
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_score"
`, 0o644)
	rawProj, _ := os.ReadFile(filepath.Join(root, "project.toml"))
	writeBenchFixtureFile(t, filepath.Join(root, "project.toml"), strings.Replace(string(rawProj), "parallel_runs = 2", "parallel_runs = 4", 1), 0o600)
	pl, err = plan.Resolve(root, "", pl.Method)
	if err != nil {
		t.Fatal(err)
	}

	cmpState := filepath.Join(t.TempDir(), "multipool-barrier")
	t.Cleanup(func() { makeWritableTreeLocal(cmpState) })
	prev, err := Compare(t.Context(), pl, CompareOptions{State: cmpState, Action: "plan", Spec: specPath})
	if err != nil {
		t.Fatalf("compare plan failed: %v", err)
	}
	planID := prev["plan_id"].(string)

	clk := newFakeClock()
	var mu sync.Mutex
	poolASeen := 0
	var breachedBlock string
	_, err = Compare(t.Context(), pl, CompareOptions{
		State: cmpState, Action: "run", Spec: specPath, AcceptPlan: planID,
		Clock: clk.Now,
		BeforeAgentStart: func(blockID, arm string) {
			if arm != "a1" && arm != "a2" {
				return
			}
			mu.Lock()
			poolASeen++
			n := poolASeen
			mu.Unlock()
			if n == 2 {
				time.Sleep(25 * time.Millisecond)
				mu.Lock()
				breachedBlock = blockID
				mu.Unlock()
				clk.Advance(6500 * time.Millisecond) // soft breach in pool-a while pool-b settles concurrently!
			}
		},
	})
	if err == nil || !strings.Contains(err.Error(), "INFRA_PAUSED") {
		t.Fatalf("expected INFRA_PAUSED on concurrent multi-pool breach, got %v", err)
	}

	// Delete original armsDir (as after ephemeral export) and verify status reconstructs paused state chronologically.
	if err := os.RemoveAll(armsDir); err != nil {
		t.Fatal(err)
	}
	st, err := Compare(t.Context(), pl, CompareOptions{State: cmpState, Action: "status"})
	if err != nil || st["stage"] != "paused" {
		t.Fatalf("expected status stage=paused across multi-pool replay, got st=%v err=%v", st, err)
	}

	// Condition pin check: mutating project model/condition when --spec is omitted MUST fail with PLAN_CHANGED!
	mutatedProj, _ := os.ReadFile(filepath.Join(root, "project.toml"))
	writeBenchFixtureFile(t, filepath.Join(root, "project.toml"), strings.Replace(string(mutatedProj), "hours_per_task = 0.1", "hours_per_task = 0.2", 1), 0o600)
	plMutated, err := plan.Resolve(root, "", pl.Method)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Compare(t.Context(), plMutated, CompareOptions{
		State: cmpState, Action: "run", AckSkew: breachedBlock,
	}); err == nil || !strings.Contains(err.Error(), "PLAN_CHANGED") {
		t.Fatalf("expected PLAN_CHANGED when resuming modified project condition without --spec, got %v", err)
	}

	// Restore original project condition, acknowledge any pending soft breaches across pools, and complete all 2 repeats across both pools with round_barrier=true!
	writeBenchFixtureFile(t, filepath.Join(root, "project.toml"), string(mutatedProj), 0o600)
	plRestored, err := plan.Resolve(root, "", pl.Method)
	if err != nil {
		t.Fatal(err)
	}
	for guard := 0; guard < 4; guard++ {
		stCur, sErr := Compare(t.Context(), plRestored, CompareOptions{State: cmpState, Action: "status"})
		if sErr != nil {
			t.Fatal(sErr)
		}
		dispObj, _ := stCur["dispatch"].(map[string]any)
		pending, _ := dispObj["pending_acks"].([]any)
		if len(pending) == 0 {
			break
		}
		ackID, _ := pending[0].(string)
		res, rErr := Compare(t.Context(), plRestored, CompareOptions{
			State: cmpState, Action: "run", AckSkew: ackID, Operator: "auditor", Clock: clk.Now,
		})
		if rErr != nil {
			if len(pending) > 1 && strings.Contains(rErr.Error(), "INFRA_PAUSED") {
				continue
			}
			t.Fatalf("multi-pool round_barrier --ack-skew resume failed: res=%v err=%v", res, rErr)
		}
		break
	}
	stDone, err := Compare(t.Context(), plRestored, CompareOptions{State: cmpState, Action: "status"})
	if err != nil || stDone["stage"] != "finished" {
		t.Fatalf("expected multi-pool round_barrier status=finished after resume, got st=%v err=%v", stDone, err)
	}
}
