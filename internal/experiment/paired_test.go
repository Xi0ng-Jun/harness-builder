package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/clockmono"
	"harness-builder/internal/exam"
	"harness-builder/internal/executor"
	"harness-builder/internal/ledger"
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

// ---- Start-fact regression tests (fix-start-c1) ----

type startLedgerEvent struct {
	Kind string
	Data map[string]any
}

func readEvalLedger(t *testing.T, rt *Runtime, evalID string) []startLedgerEvent {
	t.Helper()
	var out []startLedgerEvent
	_, err := ledger.Read(rt.Log, func(rec ledger.Record) error {
		var data map[string]any
		if json.Unmarshal(rec.Data, &data) != nil || data["evaluation_id"] != evalID {
			return nil
		}
		out = append(out, startLedgerEvent{Kind: rec.Kind, Data: data})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func armRunDirs(t *testing.T, rt *Runtime, area string, events []startLedgerEvent) map[string]string {
	t.Helper()
	dirs := map[string]string{}
	for _, ev := range events {
		if ev.Kind == "run_started" {
			arm, _ := ev.Data["arm"].(string)
			run, _ := ev.Data["run"].(string)
			dirs[arm] = filepath.Join(rt.State, area, "runs", run)
		}
	}
	return dirs
}

// A solver binary that cannot be exec'd is proven not_started end to end:
// the bridge marker says agent_start_failed, the ledger never claims
// agent_started, and recovery requeues the block.
func TestPairedStartFailedSolverIsNotStarted(t *testing.T) {
	_, rt := setupPairedUnitEnv(t, nil, nil)
	cfg := makeTwoArmPairedCfg(t, rt, "start-failed")
	cfg.WatchdogTicks = make(chan time.Time)
	missing := filepath.Join(t.TempDir(), "no-such-solver")
	ps, err := NewPairedSitting(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for id, spec := range ps.solverMap {
		cp := *spec
		cp.Entrypoint = []string{missing}
		ps.solverMap[id] = &cp
	}
	_, runErr := ps.Run(t.Context())
	events := readEvalLedger(t, rt, cfg.Spec.EvaluationID)
	aborted := map[string]string{}
	for _, ev := range events {
		switch ev.Kind {
		case "agent_started":
			t.Fatalf("ledger claims agent_started for a solver that never started: %v", ev.Data)
		case "launch_aborted":
			aborted[ev.Data["arm"].(string)], _ = ev.Data["start_state"].(string)
		}
	}
	for arm, dir := range armRunDirs(t, rt, cfg.Area, events) {
		raw, rErr := os.ReadFile(filepath.Join(dir, "out", "logs", "agent_started.json"))
		if rErr != nil || !strings.Contains(string(raw), `"agent_start_failed"`) || strings.Contains(string(raw), `"agent_started"`) {
			t.Fatalf("arm %s marker must be agent_start_failed: %s (%v)", arm, raw, rErr)
		}
		if aborted[arm] != "not_started" {
			t.Fatalf("arm %s launch_aborted start_state = %q, want not_started (all=%v)", arm, aborted[arm], aborted)
		}
	}
	if runErr == nil {
		t.Fatal("expected a failed run for a nonexistent solver binary")
	}
	ps2, err := NewPairedSitting(cfg)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := ps2.Recover(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if got := rep.BlockActions[cfg.Blocks[0].ID]; got != "requeued" {
		t.Fatalf("proven-not-started block recovery = %q, want requeued (%+v)", got, rep)
	}
}

// Start order and skew come from when each child actually started, not from
// when the host got around to recording it: arm A starts first but its
// confirmation is delayed far past arm B's.
func TestPairedStartSkewUsesRealStartNotObservation(t *testing.T) {
	_, rt := setupPairedUnitEnv(t, nil, nil)
	cfg := makeTwoArmPairedCfg(t, rt, "start-inversion")
	cfg.Spec.Protocol.MaxStartSkewMS = 200
	// Default watchdog stays enabled: a delayed confirmation must not leave a
	// false INFRA_PAUSED once the real StartFact proves the spread is small.
	b := cfg.Blocks[0]
	first, second := b.OrderedArms[0], b.OrderedArms[1]
	cfg.InjectStartError = func(_, arm string) error {
		if arm == second {
			time.Sleep(40 * time.Millisecond) // B really starts ~40ms after A
		}
		return nil
	}
	cfg.BeforeAgentStart = func(_, arm string) {
		if arm == first {
			time.Sleep(400 * time.Millisecond) // A's confirmation lags far behind B's
		}
	}
	ps, err := NewPairedSitting(cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, runErr := ps.Run(t.Context())
	if runErr != nil && strings.Contains(runErr.Error(), "INFRA_PAUSED") {
		t.Fatalf("false INFRA_PAUSED from observation delay: %v", runErr)
	}
	st := ps.dispatcher.Status()
	rec := st.Starts[b.ID]
	if !rec.AllStarted || rec.SkewMS >= 200 || st.Paused {
		t.Fatalf("skew must reflect real start gap (~40ms), not confirmation delay: skew=%dms paused=%v rec=%+v", rec.SkewMS, st.Paused, rec)
	}
	if len(rec.ActualOrder) != 2 || rec.ActualOrder[0] != first || rec.ActualOrder[1] != second {
		t.Fatalf("actual order = %v, want [%s %s] (real start order)", rec.ActualOrder, first, second)
	}
	starts := map[string]time.Time{}
	for _, ev := range readEvalLedger(t, rt, cfg.Spec.EvaluationID) {
		if ev.Kind == "agent_started" {
			at, _ := time.Parse(time.RFC3339Nano, ev.Data["started_at"].(string))
			starts[ev.Data["arm"].(string)] = at
		}
	}
	if !starts[first].Equal(rec.StartedAt[first]) || !starts[second].Equal(rec.StartedAt[second]) {
		t.Fatalf("ledger started_at %v disagrees with dispatcher %v", starts, rec.StartedAt)
	}
	if runErr != nil {
		t.Fatalf("run failed: %v", runErr)
	}
}

// Startup crash matrix: the host crashed after the ledger's launch_intent but
// before it flushed any start outcome. Recovery must classify the arm from the
// bridge's on-disk marker, never silently dropping or inventing a start.
func TestPairedRecoveryStartupMarkerMatrix(t *testing.T) {
	startedAt := time.Date(2026, 12, 28, 12, 0, 1, 234567000, time.UTC)
	cases := []struct {
		name       string
		marker     string
		wantAction string
		wantReason string
		wantExec   string
	}{
		{name: "no_marker", wantAction: "incomplete", wantReason: "start_unconfirmed", wantExec: "start_unconfirmed"},
		{name: "launch_intent_only", marker: `{"event":"launch_intent","bridge_pid":4241,"mono_ns":1000,"utc":"2026-12-28T12:00:01Z"}`,
			wantAction: "incomplete", wantReason: "start_unconfirmed", wantExec: "start_unconfirmed"},
		{name: "agent_start_failed", marker: `{"event":"agent_start_failed","bridge_pid":4241,"mono_ns":1000,"utc":"2026-12-28T12:00:01Z","error":"fork/exec /x: no such file or directory"}`,
			wantAction: "requeued"},
		{name: "agent_started_before_ledger_flush", marker: `{"event":"agent_started","pid":4242,"bridge_pid":4241,"mono_ns":2000,"started_at":"` + startedAt.Format(time.RFC3339Nano) + `","utc":"` + startedAt.Format(time.RFC3339Nano) + `"}`,
			wantAction: "incomplete", wantReason: "interrupted_after_agent_started", wantExec: "crashed"},
		{name: "unreadable_marker", marker: `{"event":"agent_sta`, wantAction: "incomplete", wantReason: "start_unconfirmed", wantExec: "start_unconfirmed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, rt := setupPairedUnitEnv(t, nil, nil)
			cfg := makeTwoArmPairedCfg(t, rt, "startup-"+strings.ReplaceAll(tc.name, "_", "-"))
			cfg.WatchdogTicks = make(chan time.Time)
			first := cfg.Blocks[0].OrderedArms[0]
			var once sync.Once
			cfg.BoundaryHook = func(boundary, _, arm string) error {
				var err error
				if boundary == "after_launch_intent" && arm == first {
					once.Do(func() { err = errInjectedBoundary })
				}
				return err
			}
			ps1, err := NewPairedSitting(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ps1.Run(t.Context()); err == nil {
				t.Fatal("expected injected crash after launch_intent")
			}
			dirs := armRunDirs(t, rt, cfg.Area, readEvalLedger(t, rt, cfg.Spec.EvaluationID))
			if tc.marker != "" {
				logs := filepath.Join(dirs[first], "out", "logs")
				if err := os.MkdirAll(logs, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(logs, "agent_started.json"), []byte(tc.marker+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cfg.BoundaryHook = nil
			ps2, err := NewPairedSitting(cfg)
			if err != nil {
				t.Fatal(err)
			}
			rep, err := ps2.Recover(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			bid := cfg.Blocks[0].ID
			if rep.BlockActions[bid] != tc.wantAction || rep.IncompleteBlocks[bid] != tc.wantReason {
				t.Fatalf("recovery action=%q reason=%q, want %q/%q", rep.BlockActions[bid], rep.IncompleteBlocks[bid], tc.wantAction, tc.wantReason)
			}
			if tc.wantExec == "" {
				return
			}
			obs, _, _ := ps2.Observations()
			var got *exam.Observation
			for i := range obs {
				if obs[i].Arm == first {
					got = &obs[i]
				}
			}
			if got == nil || got.ExecutionStatus != tc.wantExec {
				t.Fatalf("arm %s observation = %+v, want execution_status %q", first, got, tc.wantExec)
			}
			if tc.wantExec != "crashed" {
				return
			}
			if !got.StartedAt.Equal(startedAt) {
				t.Fatalf("recovered start time %v, want marker time %v", got.StartedAt, startedAt)
			}
			var recovered map[string]any
			for _, ev := range readEvalLedger(t, rt, cfg.Spec.EvaluationID) {
				if ev.Kind == "agent_started" && ev.Data["arm"] == first {
					recovered = ev.Data
				}
			}
			if recovered == nil || recovered["pid"] != float64(4242) || recovered["started_at"] != startedAt.Format(time.RFC3339Nano) {
				t.Fatalf("recovery must persist the marker's agent_started (pid 4242, %s): %v", startedAt.Format(time.RFC3339Nano), recovered)
			}
			// A second recovery replays the persisted fact identically.
			ps3, err := NewPairedSitting(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if rep3, err := ps3.Recover(t.Context()); err != nil || rep3.IncompleteBlocks[bid] != tc.wantReason {
				t.Fatalf("second recovery = %+v, %v", rep3, err)
			}
		})
	}
}

// Case (d): the child started but agent_started cannot be persisted. The
// child must be killed and reaped, the marker must not lie, and the launch
// must fail (the bridge exits non-zero).
func TestLaunchWithStartMarkerUnwritableAgentStartedKillsChild(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "agent_started.json")
	pidFile := filepath.Join(dir, "child.pid")
	cmd := exec.Command("sh", "-c", `echo $$ > "$0.tmp" && mv "$0.tmp" "$0"; exec sleep 30`, pidFile)
	var written []string
	write := func(path string, m StartMarker) error {
		written = append(written, m.Event)
		if m.Event == MarkerAgentStarted {
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
				if _, err := os.Stat(pidFile); err == nil {
					break
				}
			}
			return errors.New("no space left on device")
		}
		return WriteStartMarker(path, m)
	}
	began := time.Now()
	last, err := LaunchWithStartMarker(cmd, marker, LaunchOptions{Write: write})
	if err == nil || !errors.Is(err, ErrStartMarker) {
		t.Fatalf("launch must fail when agent_started cannot be persisted, got %v", err)
	}
	if time.Since(began) > 10*time.Second || cmd.ProcessState == nil {
		t.Fatalf("child was not killed and reaped (state=%v)", cmd.ProcessState)
	}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("child exit = %v, want SIGKILL", cmd.ProcessState)
	}
	raw, _ := os.ReadFile(pidFile)
	childPID, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if childPID <= 0 || childPID != cmd.Process.Pid || syscall.Kill(childPID, 0) == nil {
		t.Fatalf("child %d (cmd pid %d) still alive or unknown", childPID, cmd.Process.Pid)
	}
	m, st := ClassifyStartMarkerFile(marker)
	if st != StartUnconfirmed || m.Event != MarkerStartUnconfirmed || last.Event != MarkerStartUnconfirmed || m.PID != 0 {
		t.Fatalf("marker after unpersisted start = %+v (%s), want start_unconfirmed", m, st)
	}
	if strings.Join(written, ",") != "launch_intent,agent_started,start_unconfirmed" {
		t.Fatalf("marker writes = %v", written)
	}
}

func TestStartMarkerClassificationAndMonotonicMapping(t *testing.T) {
	for _, tc := range []struct {
		m    StartMarker
		want StartState
	}{
		{StartMarker{Event: MarkerLaunchIntent, BridgePID: 10}, StartLaunchIntent},
		{StartMarker{Event: MarkerAgentStartFailed, BridgePID: 10, Error: "enoent"}, StartNotStarted},
		{StartMarker{Event: MarkerAgentStarted, PID: 11, BridgePID: 10}, StartAgentStarted},
		{StartMarker{Event: MarkerAgentStarted, PID: 10}, StartUnconfirmed},                // legacy: written before Start with the bridge pid
		{StartMarker{Event: MarkerAgentStarted, PID: 10, BridgePID: 10}, StartUnconfirmed}, // not a child
		{StartMarker{Event: MarkerStartUnconfirmed, BridgePID: 10}, StartUnconfirmed},
		{StartMarker{Event: "bogus"}, StartUnconfirmed},
	} {
		if got := tc.m.State(); got != tc.want {
			t.Errorf("%+v.State() = %s, want %s", tc.m, got, tc.want)
		}
	}
	dir := t.TempDir()
	if _, st := ClassifyStartMarkerFile(filepath.Join(dir, "missing.json")); st != StartUnconfirmed {
		t.Fatalf("missing marker = %s", st)
	}
	intent := filepath.Join(dir, "intent.json")
	if err := WriteStartMarker(intent, StartMarker{Event: MarkerLaunchIntent, BridgePID: 10}); err != nil {
		t.Fatal(err)
	}
	if _, st := ClassifyStartMarkerFile(intent); st != StartUnconfirmed {
		t.Fatalf("intent-only marker after exit = %s, want start_unconfirmed", st)
	}
	if f := WaitStartFact(t.Context(), intent, 30*time.Millisecond, clockmono.Sample()); f.State != StartUnconfirmed || f.Error == "" {
		t.Fatalf("intent-only wait = %+v", f)
	}

	// The host maps the bridge's monotonic reading through its own anchor: a
	// wall-clock jump on the bridge side (its started_at is an hour off)
	// cannot distort the start instant.
	anchor := clockmono.Sample()
	mono := anchor.MonoNS + int64(3*time.Millisecond)
	jumped := anchor.Wall.Add(time.Hour).UTC().Format(time.RFC3339Nano)
	m := StartMarker{Event: MarkerAgentStarted, PID: 11, BridgePID: 10, MonoNS: mono, StartedAt: jumped, ClockSource: clockmono.Source()}
	f := ResolveStartFact(m, m.State(), anchor)
	if clockmono.Comparable(m.ClockSource) {
		if !f.StartedAt.Equal(anchor.Wall.Add(3*time.Millisecond)) || f.ClockSource != "host_monotonic+bridge_marker" {
			t.Fatalf("monotonic mapping = %v (%s), want anchor+3ms", f.StartedAt, f.ClockSource)
		}
	}
	if f.PID != 11 || f.BridgePID != 10 || f.BridgeUTC != jumped {
		t.Fatalf("fact = %+v", f)
	}

	// A marker that turns terminal while polling is picked up.
	late := filepath.Join(dir, "late.json")
	if err := WriteStartMarker(late, StartMarker{Event: MarkerLaunchIntent, BridgePID: 10}); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(40 * time.Millisecond)
		_ = WriteStartMarker(late, StartMarker{Event: MarkerAgentStartFailed, BridgePID: 10, Error: "enoent"})
	}()
	if f := WaitStartFact(t.Context(), late, 5*time.Second, clockmono.Sample()); f.State != StartNotStarted || f.Error != "enoent" || f.PID != 0 {
		t.Fatalf("late agent_start_failed = %+v", f)
	}
}

func TestCompareVerifierEnvConformanceInvalidation(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(Object{
			"model":   "mock-model",
			"content": []Object{{"type": "text", "text": `{"files":{"answer.txt":"solved-p1"},"done":true}`}},
			"usage":   Object{"input_tokens": 6, "output_tokens": 4},
		})
	}))
	defer upstream.Close()

	root := t.TempDir()
	pl := buildBenchTestProject(t, root, upstream.URL, "")
	// Re-prepare pack with oracle = ["./score"] and require_conformance = true.
	adapterTOMLPath := filepath.Join(root, "adapters", "patch-demo", "adapter.toml")
	rawAd, err := os.ReadFile(adapterTOMLPath)
	if err != nil {
		t.Fatal(err)
	}
	writeBenchFixtureFile(t, adapterTOMLPath, string(rawAd)+"oracle = [\"./score\"]\n", 0o644)
	writeBenchFixtureFile(t, filepath.Join(root, "adapters", "patch-demo", "score"), `#!/usr/bin/env python3
import json, os, sys
req = json.load(sys.stdin)
expected = open(os.path.join(req["private"], "expected.txt"), encoding="utf-8").read().strip()
ans_path = os.path.join(req["submission"], "answer.txt")
got = open(ans_path, encoding="utf-8").read().strip() if os.path.isfile(ans_path) else ""
score = 1.0 if got == expected else 0.0
open(os.path.join(req["output"], "verdict.json"), "w").write("{}\n")
json.dump({"schema": 1, "status": "scored", "score": score, "evidence": ["verdict.json"], "execution": {"cwd": "/work", "services": [{"name": "judge", "argv": ["cmp"], "exit_code": 0}]}}, sys.stdout)
`, 0o755)
	packDir := filepath.Join(root, "packs", "patch-demo")
	makeWritableBenchTree(packDir)
	if err := os.RemoveAll(packDir); err != nil {
		t.Fatal(err)
	}
	pk, err := benchmark.Prepare(t.Context(), filepath.Join(root, "adapters", "patch-demo"), filepath.Join(root, "raw-data"), packDir, benchmark.PrepareOptions{RequireDisjointGroups: true})
	if err != nil {
		t.Fatal(err)
	}

	rawProj, err := os.ReadFile(filepath.Join(root, "project.toml"))
	if err != nil {
		t.Fatal(err)
	}
	projReq := strings.Replace(string(rawProj), "[benchmark]\n", "[benchmark]\nrequire_conformance = true\n", 1)
	writeBenchFixtureFile(t, filepath.Join(root, "project.toml"), projReq, 0o600)

	armsDir := t.TempDir()
	for _, id := range []string{"a1", "a2"} {
		writeBenchFixtureFile(t, filepath.Join(armsDir, id, "MANIFEST.md"), id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(armsDir, id, "harness", "PROMPT.md"), id+"\n", 0o644)
	}
	specPath := filepath.Join(armsDir, "comparisons.toml")
	writeBenchFixtureFile(t, specPath, "split = \"practice\"\n[[arms]]\nid = \"a1\"\nproduct = \"portable\"\nharness = \"a1\"\n[[arms]]\nid = \"a2\"\nproduct = \"portable\"\nharness = \"a2\"\n[[comparisons]]\nid = \"ab\"\narms = [\"a1\", \"a2\"]\npool = \"pool-a\"\n", 0o644)

	plNative, err := plan.Resolve(root, "", pl.Method)
	if err != nil {
		t.Fatal(err)
	}
	// Verify proof using plNative.VerifierConformanceOptions().
	proofDir := filepath.Join(filepath.Dir(pk.Root), "proofs")
	confOpts, err := plNative.VerifierConformanceOptions()
	if err != nil {
		t.Fatal(err)
	}
	confOpts.ProofDir = proofDir
	rep, err := benchmark.CheckConformance(t.Context(), pk, confOpts)
	if err != nil || rep.Status != benchmark.ConformanceVerified {
		t.Fatalf("CheckConformance failed: rep=%+v err=%v", rep, err)
	}

	plVerified, err := plan.Resolve(root, "", pl.Method)
	if err != nil {
		t.Fatal(err)
	}
	cmpState := filepath.Join(t.TempDir(), "cmp-live-proof")
	t.Cleanup(func() { makeWritableTreeLocal(cmpState) })
	prev, err := Compare(t.Context(), plVerified, CompareOptions{State: cmpState, Action: "plan", Spec: specPath})
	if err != nil {
		t.Fatalf("Compare plan with verified proof failed: %v", err)
	}
	planID := prev["plan_id"].(string)

	// Switching verifier to docker invalidates native proof in Compare plan!
	projDockerV := strings.Replace(projReq, "[runtime.verifier]\nbackend = \"trusted-native\"",
		"[runtime.verifier]\nbackend = \"docker\"\nimage = \"sha256:"+strings.Repeat("4", 64)+"\"\nnetwork = \"none\"", 1)
	writeBenchFixtureFile(t, filepath.Join(root, "project.toml"), projDockerV, 0o600)
	plDockerV, err := plan.Resolve(root, "", pl.Method)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Compare(t.Context(), plDockerV, CompareOptions{State: filepath.Join(t.TempDir(), "cmp-dv"), Action: "plan", Spec: specPath}); err == nil || !strings.Contains(err.Error(), "CONFORMANCE_REQUIRED") {
		t.Fatalf("expected CONFORMANCE_REQUIRED when verifier switched to docker without docker proof, got %v", err)
	}

	// Restore project.toml, freeze compare state, then remove the conformance proof file on disk:
	// Compare run on an already-resolved Plan MUST live-check p.VerifierConformanceOptions() and fail closed with CONFORMANCE_REQUIRED!
	writeBenchFixtureFile(t, filepath.Join(root, "project.toml"), projReq, 0o600)
	if err := os.Remove(filepath.Join(proofDir, rep.ProofKey+".json")); err != nil {
		t.Fatal(err)
	}
	if _, err := Compare(t.Context(), plVerified, CompareOptions{
		State: cmpState, Action: "run", Spec: specPath, AcceptPlan: planID,
	}); err == nil || !strings.Contains(err.Error(), "CONFORMANCE_REQUIRED") {
		t.Fatalf("expected live Compare run to reject missing/invalidated proof for VerifierConformanceOptions, got %v", err)
	}
}
