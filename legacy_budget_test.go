package main

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"harness-builder/internal/ledger"
)

func cleanStateDir(t *testing.T, state string) {
	t.Helper()
	t.Cleanup(func() {
		_ = filepath.WalkDir(state, func(p string, d os.DirEntry, err error) error {
			if err != nil || d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			if d.IsDir() {
				_ = os.Chmod(p, 0o700)
			} else {
				_ = os.Chmod(p, 0o600)
			}
			return nil
		})
	})
}

func TestLegacyDeliveryStaticAndInvalidRetries(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("STUB_UPSTREAM_KEY", "test-secret")
	var calls atomic.Int64
	srv := startAnthropicStub(t, &calls, nil)
	t.Setenv("STUB_UPSTREAM_URL", srv.URL)

	// Static delivery passes with zero delivery runs, fails if MANIFEST.md empty.
	sc := copyStubScenario(t, func(cfg map[string]any, dir string) {
		cfg["developer"].(map[string]any)["delivery_check"] = "static"
		dev := filepath.Join(dir, "dev.sh")
		writeFile(t, dev, "#!/bin/sh\necho '# updated' >> \"$HB_WORKSPACE/harness/MANIFEST.md\"\nhb deliver\n")
		_ = os.Chmod(dev, 0o755)
		cfg["developer"].(map[string]any)["command"] = []string{dev}
	})
	state := filepath.Join(t.TempDir(), "static-state")
	cleanStateDir(t, state)
	if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "plan", "--test"); code != 0 || obj["ready"] != true {
		t.Fatalf("static plan --test: %d %v", code, obj)
	}
	id := legacyPlanID(t, sc, state)
	if code, _ := runLegacyJSON(t, "--scenario", sc, "--state", state, "develop", "--accept-plan", id); code != 0 {
		t.Fatal("static develop failed")
	}
	before := calls.Load()
	if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "deliver", "--accept-plan", id); code != 0 || obj["outcome"] != "passed" || obj["mode"] != "static" {
		t.Fatalf("static deliver: %d %v", code, obj)
	}
	if calls.Load() != before {
		t.Fatalf("static delivery made %d model calls, want 0", calls.Load()-before)
	}

	// Empty MANIFEST.md must be refused at nomination (never delivered).
	scBad := copyStubScenario(t, func(cfg map[string]any, dir string) {
		cfg["developer"].(map[string]any)["delivery_check"] = "static"
		dev := filepath.Join(dir, "dev.sh")
		writeFile(t, dev, "#!/bin/sh\n: > \"$HB_WORKSPACE/harness/MANIFEST.md\"\nhb deliver > \"$HB_WORKSPACE/del.out\" 2>&1 || true\n")
		_ = os.Chmod(dev, 0o755)
		cfg["developer"].(map[string]any)["command"] = []string{dev}
	})
	stateBad := filepath.Join(t.TempDir(), "static-bad")
	cleanStateDir(t, stateBad)
	runLegacyJSON(t, "--scenario", scBad, "--state", stateBad, "plan", "--test")
	idBad := legacyPlanID(t, scBad, stateBad)
	runLegacyJSON(t, "--scenario", scBad, "--state", stateBad, "develop", "--accept-plan", idBad)
	if delOut, _ := os.ReadFile(filepath.Join(stateBad, "workspace/del.out")); !strings.Contains(string(delOut), "MANIFEST.md") {
		t.Fatalf("expected hb deliver to refuse empty MANIFEST.md, got %q", string(delOut))
	}
	if code, obj := runLegacyJSON(t, "--scenario", scBad, "--state", stateBad, "deliver", "--accept-plan", idBad); code != 1 || obj["issues"].([]any)[0].(map[string]any)["code"] != "DELIVERY_REFUSED" {
		t.Fatalf("empty manifest static deliver: %d %v", code, obj)
	}

	// Invalid verdict retries up to 1 + invalid_reruns and stops go on exhaustion.
	scInv := copyStubScenario(t, func(cfg map[string]any, dir string) {
		cfg["exam"].(map[string]any)["invalid_reruns"] = 1
		dev := filepath.Join(dir, "dev.sh")
		writeFile(t, dev, "#!/bin/sh\nprintf '{\"answer\":\"unreachable\"}\\n' > \"$HB_WORKSPACE/harness/settings.json\"\ncurl -s -o /dev/null -X POST \"$HB_MODEL_URL/v1/messages\" -H \"x-api-key: $HB_MODEL_KEY\" -H 'content-type: application/json' -d \"{\\\"model\\\":\\\"$HB_MODEL\\\",\\\"max_tokens\\\":4,\\\"messages\\\":[{\\\"role\\\":\\\"user\\\",\\\"content\\\":\\\"d\\\"}]}\"\nhb deliver\n")
		_ = os.Chmod(dev, 0o755)
		cfg["developer"].(map[string]any)["command"] = []string{dev}
	})
	stateInv := filepath.Join(t.TempDir(), "inv-state")
	cleanStateDir(t, stateInv)
	runLegacyJSON(t, "--scenario", scInv, "--state", stateInv, "plan", "--test")
	idInv := legacyPlanID(t, scInv, stateInv)
	code, goObj := runLegacyJSON(t, "--scenario", scInv, "--state", stateInv, "go", "--accept-plan", idInv)
	if code != 1 || goObj["stopped_at"] != "deliver" || !strings.Contains(goObj["reason"].(string), "returned invalid 2 time(s)") {
		t.Fatalf("expected invalid retry exhaustion at deliver, got %d %v", code, goObj)
	}
}

func TestLegacyModelsBudgetsAndEnterOp(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("STUB_UPSTREAM_KEY", "sol-key")
	t.Setenv("DEV_UPSTREAM_KEY", "dev-key")

	var mu sync.Mutex
	var solModels, devModels []string
	solSrv := startAnthropicStub(t, nil, func(_ string, hdr http.Header, body map[string]any) {
		if hdr.Get("x-api-key") != "sol-key" {
			t.Errorf("solver key wrong: %q", hdr.Get("x-api-key"))
		}
		mu.Lock()
		solModels = append(solModels, body["model"].(string))
		mu.Unlock()
	})
	devSrv := startAnthropicStub(t, nil, func(_ string, hdr http.Header, body map[string]any) {
		if hdr.Get("x-api-key") != "dev-key" {
			t.Errorf("dev key wrong: %q", hdr.Get("x-api-key"))
		}
		mu.Lock()
		devModels = append(devModels, body["model"].(string))
		mu.Unlock()
	})
	t.Setenv("STUB_UPSTREAM_URL", solSrv.URL)
	t.Setenv("DEV_UPSTREAM_URL", devSrv.URL)

	sc := copyStubScenario(t, func(cfg map[string]any, dir string) {
		models := cfg["models"].(map[string]any)
		models["solver"] = "sol-model-a"
		models["developer"] = "dev-model-b"
		models["developer_upstream_url"] = devSrv.URL
		models["developer_upstream_key_env"] = "DEV_UPSTREAM_KEY"
		// Tight dev_budget: 2 requests total (1 developer + 1 solver run in dev).
		cfg["limits"].(map[string]any)["dev_budget"] = map[string]any{"requests": 2}
		dev := filepath.Join(dir, "dev.sh")
		writeFile(t, dev, `#!/bin/sh
set -e
hb enter p1 -- sh -c 'test -f task.json && echo enter-ok' > "$HB_WORKSPACE/enter.out"
curl -s -o /dev/null -X POST "$HB_MODEL_URL/v1/messages" \
  -H "x-api-key: $HB_MODEL_KEY" -H 'content-type: application/json' \
  -d "{\"model\":\"$HB_MODEL\",\"max_tokens\":8,\"messages\":[{\"role\":\"user\",\"content\":\"plan\"}]}"
printf '{"answer":"correct"}\n' > "$HB_WORKSPACE/harness/settings.json"
hb run p1 > "$HB_WORKSPACE/run.out"
hb deliver > "$HB_WORKSPACE/del.out"
`)
		_ = os.Chmod(dev, 0o755)
		cfg["developer"].(map[string]any)["command"] = []string{dev}
	})
	state := filepath.Join(t.TempDir(), "models-state")
	cleanStateDir(t, state)
	runLegacyJSON(t, "--scenario", sc, "--state", state, "plan", "--test")
	id := legacyPlanID(t, sc, state)
	if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "develop", "--accept-plan", id); code != 0 {
		t.Fatalf("develop failed: %d %v", code, obj)
	}
	// Truncating model-requests.jsonl before delivery must refuse resume instead of resetting budget.
	origLog, err := os.ReadFile(filepath.Join(state, "model-requests.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "model-requests.jsonl"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "develop", "--accept-plan", id); code != 1 || !strings.Contains(obj["issues"].([]any)[0].(map[string]any)["message"].(string), "missing settled") {
		t.Fatalf("expected truncated usage log refused, got %d %v", code, obj)
	}
	if err := os.WriteFile(filepath.Join(state, "model-requests.jsonl"), origLog, 0o600); err != nil {
		t.Fatal(err)
	}
	// Dev budget (2 requests) is now exhausted, yet deliver MUST succeed on its own pool.
	if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "develop", "--accept-plan", id); code != 1 || !strings.Contains(obj["issues"].([]any)[0].(map[string]any)["message"].(string), "used up") {
		t.Fatalf("expected exhausted dev budget refused, got %d %v", code, obj)
	}
	if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "deliver", "--accept-plan", id); code != 0 || obj["outcome"] != "passed" {
		t.Fatalf("delivery must use its own pool: %d %v", code, obj)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(devModels) != 1 || devModels[0] != "dev-model-b" {
		t.Fatalf("developer requests wrong: %v", devModels)
	}
	if len(solModels) != 2 || solModels[0] != "sol-model-a" || solModels[1] != "sol-model-a" {
		t.Fatalf("solver requests wrong: %v", solModels)
	}
	enterOut, _ := os.ReadFile(filepath.Join(state, "workspace/enter.out"))
	if !strings.Contains(string(enterOut), "enter-ok") {
		t.Fatalf("hb enter did not succeed: %q", string(enterOut))
	}
}

func TestScenarioOnDemandPractice(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("STUB_UPSTREAM_KEY", "test-secret")
	var calls atomic.Int64
	t.Setenv("STUB_UPSTREAM_URL", startAnthropicStub(t, &calls, nil).URL)
	sc := copyStubScenario(t, func(cfg map[string]any, dir string) {
		dev := cfg["developer"].(map[string]any)
		dev["method"], dev["delivery_check"] = "research-v2", "static"
		writeFile(t, filepath.Join(dir, "dev.sh"), `hb run p1 --version v0 || exit 1
printf '{"answer":"correct"}\n' > "$HB_WORKSPACE/harness/settings.json"
hb run p1 || exit 1
hb run p2 || exit 1
hb deliver
`)
		dev["command"] = []string{"sh", filepath.Join(dir, "dev.sh")}
	})
	state := filepath.Join(t.TempDir(), "state")
	cleanStateDir(t, state)
	base := []string{"--scenario", sc, "--state", state}
	code, preview := runLegacyJSON(t, append(base, "plan", "--test")...)
	if code != 0 || preview["budget"].(map[string]any)["baseline"].(map[string]any)["max_runs"] != float64(0) {
		t.Fatal(code, preview)
	}
	id := preview["plan_id"].(string)
	if code, _ := runLegacyJSON(t, append(base, "baseline", "--accept-plan", id)...); code != 1 || calls.Load() != 0 {
		t.Fatal("a zero-baseline approval must not authorize a full baseline")
	}
	if code, run := runLegacyJSON(t, append(base, "go", "--accept-plan", id)...); code != 0 || run["reached"] != true || calls.Load() != 4 {
		t.Fatal(code, run, calls.Load())
	}
	code, result := runLegacyJSON(t, append(base, "results")...)
	if code != 0 || result["development_runs"] != float64(3) || result["baseline"].(map[string]any)["covered"] != float64(0) {
		t.Fatal(code, result)
	}
	pair := result["practice"].(map[string]any)
	if pair["common"] != float64(1) || pair["delta"] != float64(1) || pair["tasks"].(map[string]any)["p1"] == nil {
		t.Fatal(pair)
	}
}

func TestLegacyBaselineGapsAndHistoricalReadOnly(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("STUB_UPSTREAM_KEY", "test-secret")
	var calls atomic.Int64
	srv := startAnthropicStub(t, &calls, nil)
	t.Setenv("STUB_UPSTREAM_URL", srv.URL)

	sc := copyStubScenario(t, nil)
	state := filepath.Join(t.TempDir(), "base-state")
	cleanStateDir(t, state)
	runLegacyJSON(t, "--scenario", sc, "--state", state, "plan", "--test")
	idP1 := legacyPlanID(t, sc, state, "--task", "p1")
	idBase := legacyPlanID(t, sc, state, "--until", "baseline")
	idRep2 := legacyPlanID(t, sc, state, "--task", "p1", "--repeats", "2")
	idDev := legacyPlanID(t, sc, state, "--until", "develop")

	// Partial baseline runs only p1 (1 call).
	if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "baseline", "--task", "p1", "--accept-plan", idP1); code != 0 || calls.Load() != 1 {
		t.Fatalf("baseline p1: code=%d calls=%d obj=%v", code, calls.Load(), obj)
	}
	// go --until baseline runs access check (1 call) + p2, p3 (2 calls) => 4 total.
	if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "go", "--until", "baseline", "--accept-plan", idBase); code != 0 || obj["reached"] != true || calls.Load() != 4 {
		t.Fatalf("go --until baseline: code=%d calls=%d obj=%v", code, calls.Load(), obj)
	}
	// Repeating baseline p1 adds 0 calls.
	if code, _ := runLegacyJSON(t, "--scenario", sc, "--state", state, "baseline", "--task", "p1", "--accept-plan", idP1); code != 0 || calls.Load() != 4 {
		t.Fatalf("repeat baseline p1 added calls: code=%d calls=%d", code, calls.Load())
	}
	// Widening repeats to 2 runs only repeat 2 for p1 (1 new call => 5 total).
	if code, _ := runLegacyJSON(t, "--scenario", sc, "--state", state, "baseline", "--task", "p1", "--repeats", "2", "--accept-plan", idRep2); code != 0 || calls.Load() != 5 {
		t.Fatalf("widened repeats: code=%d calls=%d", code, calls.Load())
	}
	// Narrow approval cannot launch develop.
	if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "develop", "--accept-plan", idBase); code != 1 || obj["issues"].([]any)[0].(map[string]any)["code"] != "PLAN_CHANGED" {
		t.Fatalf("narrow approval allowed develop: %d %v", code, obj)
	}
	// Check refuses exam task and seconds > run_seconds.
	if code, _ := runLegacyJSON(t, "--scenario", sc, "--state", state, "check", "--task", "e1"); code != 1 {
		t.Fatalf("check accepted exam task: %d", code)
	}
	if code, _ := runLegacyJSON(t, "--scenario", sc, "--state", state, "check", "--seconds", "999"); code != 1 {
		t.Fatalf("check accepted seconds > limit: %d", code)
	}
	_ = idDev

	// Historical Python ledger (no experiment_started) is read-only and refuses writes.
	hist := filepath.Join(t.TempDir(), "hist")
	logDir := filepath.Join(hist, "ledger")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Append(logDir, []ledger.Entry{
		{Kind: "split_locked", Data: []byte(`{"hash":"abc","split":{"practice":["p1"],"exam":["e1"]}}`)},
		{Kind: "scenario", Data: []byte(`{"path":"` + sc + `","hash":"def","config":{"models":{"solver":"m","developer":"d"},"split":{"practice":["p1"],"exam":["e1"]},"limits":{"dev_seconds":60,"dev_budget":null},"exam":{"repeats":1}}}`)},
	}); err != nil {
		t.Fatal(err)
	}
	beforeHash := mustTreeHash(t, logDir)
	for _, cmd := range []string{"status", "results", "verify"} {
		if code, obj := runLegacyJSON(t, "--state", hist, cmd); code != 0 {
			t.Fatalf("historical %s failed: %d %v", cmd, code, obj)
		}
	}
	if got := mustTreeHash(t, logDir); got != beforeHash {
		t.Fatalf("read-only historical command modified ledger")
	}
	if code, obj := runLegacyJSON(t, "--state", hist, "export", filepath.Join(t.TempDir(), "e")); code != 1 || obj["issues"].([]any)[0].(map[string]any)["code"] != "LEGACY_READ_ONLY" {
		t.Fatalf("historical export should refuse LEGACY_READ_ONLY: %d %v", code, obj)
	}
	if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", hist, "baseline"); code != 1 || obj["issues"].([]any)[0].(map[string]any)["code"] != "LEGACY_READ_ONLY" {
		t.Fatalf("historical baseline should refuse LEGACY_READ_ONLY: %d %v", code, obj)
	}
}

func mustTreeHash(t *testing.T, dir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "head.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
