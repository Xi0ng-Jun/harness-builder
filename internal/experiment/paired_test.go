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
		defer mu.Unlock()
		idx := blockStarts[blockID]
		blockStarts[blockID] = idx + 1
		if idx == 1 {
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
