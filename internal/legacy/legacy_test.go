package legacy

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/legacystate"
	"harness-builder/internal/scenario"
)

func writeExec(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func makeTestScenario(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	harness := filepath.Join(dir, "harness")
	writeExec(t, filepath.Join(harness, "start"), "#!/bin/sh\necho ok > \"$HB_OUT/result.txt\"\nexit 0\n")
	writeExec(t, filepath.Join(dir, "run.sh"), "#!/bin/sh\nmkdir -p \"$HB_OUT\"\n\"$HB_HARNESS/start\"\n")
	writeExec(t, filepath.Join(dir, "score.sh"), "#!/bin/sh\nmkdir -p \"$HB_OUT\"\necho 1.0 > \"$HB_OUT/score.txt\"\n")
	writeExec(t, filepath.Join(dir, "enter.sh"), "#!/bin/sh\nexec \"$@\"\n")
	dev := filepath.Join(dir, "dev.sh")
	writeExec(t, dev, "#!/bin/sh\necho v1 > \"$HB_WORKSPACE/harness/note.txt\"\nexit 0\n")
	cfg := map[string]any{
		"tasks": []map[string]any{
			{"id": "t1"},
			{"id": "e1"},
		},
		"split": map[string]any{
			"practice": []string{"t1"},
			"exam":     []string{"e1"},
		},
		"commands": map[string]any{
			"run":   []string{filepath.Join(dir, "run.sh")},
			"score": []string{filepath.Join(dir, "score.sh")},
			"enter": []string{filepath.Join(dir, "enter.sh")},
		},
		"score":           map[string]any{"file": "score.txt"},
		"initial_harness": "harness",
		"limits": map[string]any{
			"run_seconds":   30,
			"score_seconds": 30,
			"enter_seconds": 30,
			"run_budget":    map[string]any{"requests": 10},
			"dev_budget":    map[string]any{"requests": 10},
			"dev_seconds":   60,
			"parallel_runs": 1,
		},
		"models": map[string]any{
			"solver":           "test-solver",
			"developer":        "test-dev",
			"upstream_url":     "http://127.0.0.1:1",
			"upstream_key_env": "HB_TEST_MISSING_KEY",
		},
		"developer": map[string]any{
			"command": []string{dev},
			"memory":  "1g",
			"cpus":    1,
		},
		"exam": map[string]any{
			"compare":        map[string]any{},
			"repeats":        1,
			"aggregate":      "mean",
			"failure_score":  0,
			"invalid_reruns": 0,
			"uses":           1,
		},
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "scenario.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestLegacyEndToEndFlow(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	scenDir := makeTestScenario(t)
	sc, err := scenario.Load(scenDir)
	if err != nil {
		t.Fatalf("scenario.Load: %v", err)
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	t.Cleanup(func() {
		filepath.WalkDir(stateDir, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})
	s, err := legacystate.Open(stateDir, sc)
	if err != nil {
		t.Fatalf("legacystate.Open: %v", err)
	}
	if err := s.Lock("test"); err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Verify deterministic plan_id and RequirePlan enforcement.
	p, err := Plan(s)
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	pid, _ := p["plan_id"].(string)
	if len(pid) != 64 {
		t.Fatalf("expected 64-char plan_id, got %q", pid)
	}
	if err := RequirePlan(s, pid); err != nil {
		t.Fatalf("RequirePlan matching id failed: %v", err)
	}
	if err := RequirePlan(s, "bad-plan-id"); err == nil || !strings.Contains(err.Error(), "PLAN_CHANGED") {
		t.Fatalf("expected PLAN_CHANGED refusal, got %v", err)
	}

	// Refuse container sandbox and local blind exam.
	if _, err := Check(context.Background(), s, CheckOptions{Sandbox: "container"}); err == nil || !strings.Contains(err.Error(), "Docker") {
		t.Fatalf("expected Docker refusal, got %v", err)
	}
	if _, err := Go(context.Background(), s, GoOptions{Exam: true}); err == nil || !strings.Contains(err.Error(), "EXAM_NOT_ISOLATED") {
		t.Fatalf("expected EXAM_NOT_ISOLATED refusal, got %v", err)
	}

	// Add material before development.
	matFile := filepath.Join(t.TempDir(), "guide.txt")
	if err := os.WriteFile(matFile, []byte("tips"), 0o644); err != nil {
		t.Fatal(err)
	}
	added, err := legacystate.AddMaterials(s, []string{matFile}, "test")
	if err != nil || len(added) != 1 {
		t.Fatalf("AddMaterials: added=%v err=%v", added, err)
	}

	// Check steps 1-4.
	chk, err := Check(context.Background(), s, CheckOptions{Sandbox: "none"})
	if err != nil || chk["ok"] != true {
		t.Fatalf("Check: %v err=%v", chk, err)
	}

	// Go through baseline -> develop -> deliver.
	out, err := Go(context.Background(), s, GoOptions{Until: "deliver"})
	if err != nil {
		t.Fatalf("Go: %v out=%v", err, out)
	}

	// Materials must now be refused after dev_session_started.
	matFile2 := filepath.Join(t.TempDir(), "late.txt")
	_ = os.WriteFile(matFile2, []byte("late"), 0o644)
	if _, err := legacystate.AddMaterials(s, []string{matFile2}, "late"); err == nil {
		t.Fatal("expected material refusal after development started")
	}

	// Verify, report, export, stop.
	v, err := Verify(s)
	if err != nil || v["ok"] != true {
		t.Fatalf("Verify: %v err=%v", v, err)
	}
	rep, err := Report(s)
	if err != nil || !strings.Contains(rep, "Delivery: v0 (passed") {
		t.Fatalf("Report: %q err=%v", rep, err)
	}
	expDest := filepath.Join(t.TempDir(), "exported")
	if _, err := Export(s, expDest); err != nil {
		t.Fatalf("Export: %v", err)
	}
	if _, err := os.Stat(filepath.Join(expDest, "README.md")); err != nil {
		t.Fatalf("missing README.md in export: %v", err)
	}
	if _, err := Stop(s); err != nil || !s.Stopped() {
		t.Fatalf("Stop failed: %v", err)
	}
}
