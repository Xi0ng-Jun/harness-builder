package experiment

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/exam"
	"harness-builder/internal/plan"
	"harness-builder/internal/site"
)

func TestMain(m *testing.M) {
	if code, handled := DispatchBenchmarkHelperCLI(os.Args[0], os.Args[1:]); handled {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func makeWritableBenchTree(root string) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type()&fs.ModeSymlink == 0 {
			if info, ierr := d.Info(); ierr == nil {
				_ = os.Chmod(path, info.Mode().Perm()|0o700)
			}
		}
		return nil
	})
}

func writeBenchFixtureFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func buildBenchTestProject(t *testing.T, root, upstreamURL, solverToml string) *plan.Plan {
	t.Helper()
	t.Cleanup(func() { makeWritableBenchTree(root) })

	adapterDir := filepath.Join(root, "adapters", "patch-demo")
	writeBenchFixtureFile(t, filepath.Join(adapterDir, "adapter.toml"), `schema = 1
id = "patch-demo"
revision = "v1"
source = "custom"
capabilities = ["workspace", "offline"]
[submission]
kind = "patch"
max_bytes = 65536
max_files = 50
[score]
direction = "higher"
min = 0
max = 1
failure = 0
pass_at = 1
[commands]
score = ["./score"]
`, 0o644)

	scoreScript := `#!/usr/bin/env python3
import json, os, sys
req = json.load(sys.stdin)
sub = req["submission"]
priv = req["private"]
out = req["output"]
expected = open(os.path.join(priv, "expected.txt"), encoding="utf-8").read().strip()
ans_path = os.path.join(sub, "answer.txt")
got = open(ans_path, encoding="utf-8").read().strip() if os.path.isfile(ans_path) else ""
score = 1.0 if got == expected else (0.5 if got.startswith("partial:") else 0.0)
with open(os.path.join(out, "verdict.json"), "w", encoding="utf-8") as f:
    json.dump({"got": got, "expected": expected, "score": score}, f)
json.dump({"schema": 1, "status": "scored", "score": score, "metrics": {"matched": score == 1.0}, "evidence": ["verdict.json"]}, sys.stdout)
`
	writeBenchFixtureFile(t, filepath.Join(adapterDir, "score"), scoreScript, 0o755)

	srcDir := filepath.Join(root, "raw-data")
	writeBenchFixtureFile(t, filepath.Join(srcDir, "catalog.json"), `{
  "schema": 1,
  "dataset_id": "patch-demo",
  "revision": "r1",
  "require_disjoint_groups": true,
  "environments": {"default": {"kind": "local"}},
  "tasks": [
    {
      "id": "p1",
      "split": "practice",
      "group": "grp-p1",
      "public": {"instruction": "tasks/p1/instruction.md", "workspace": "tasks/p1/ws"},
      "private": "private/p1",
      "environment": "default",
      "checks": {"reference": "checks/p1/ref", "wrong": "checks/p1/wrong", "expected": {"reference": 1.0, "wrong": 0.0, "nop": 0.0}}
    },
    {
      "id": "p2",
      "split": "practice",
      "group": "grp-p2",
      "public": {"instruction": "tasks/p2/instruction.md", "workspace": "tasks/p2/ws"},
      "private": "private/p2",
      "environment": "default",
      "checks": {"reference": "checks/p2/ref", "wrong": "checks/p2/wrong", "expected": {"reference": 1.0, "wrong": 0.0, "nop": 0.0}}
    },
    {
      "id": "r1",
      "split": "reserved",
      "group": "grp-r1",
      "public": {"instruction": "tasks/r1/instruction.md", "workspace": "tasks/r1/ws"},
      "private": "private/r1",
      "environment": "default",
      "checks": {"reference": "checks/r1/ref", "wrong": "checks/r1/wrong", "expected": {"reference": 1.0, "wrong": 0.0, "nop": 0.0}}
    }
  ]
}`, 0o644)

	for _, id := range []string{"p1", "p2", "r1"} {
		writeBenchFixtureFile(t, filepath.Join(srcDir, "tasks", id, "instruction.md"), "Task "+id+": write answer.txt\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(srcDir, "tasks", id, "ws", "seed.txt"), "seed-"+id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(srcDir, "private", id, "expected.txt"), "solved-"+id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(srcDir, "checks", id, "ref", "seed.txt"), "seed-"+id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(srcDir, "checks", id, "ref", "answer.txt"), "solved-"+id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(srcDir, "checks", id, "wrong", "seed.txt"), "seed-"+id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(srcDir, "checks", id, "wrong", "answer.txt"), "wrong\n", 0o644)
	}

	packDir := filepath.Join(root, "packs", "patch-demo")
	if err := os.MkdirAll(filepath.Dir(packDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := benchmark.Prepare(context.Background(), adapterDir, srcDir, packDir, benchmark.PrepareOptions{RequireDisjointGroups: true}); err != nil {
		t.Fatal(err)
	}

	writeBenchFixtureFile(t, filepath.Join(root, "protocols", "comparison.toml"), `schedule = "paired"
seed = 17
repeats = 1
parallel_runs = 2
max_start_skew_ms = 5000
stop_skew_ms = 20000
max_skew_breaches_per_pool = 3
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_score"
`, 0o644)

	writeBenchFixtureFile(t, filepath.Join(root, "harness", "PROMPT.md"), "Initial prompt v0\n", 0o644)
	if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "mock-model"}); err != nil {
		t.Fatal(err)
	}
	if solverToml == "" {
		solverToml = `[agent]
runtime = "@portable"
model = "mock-model"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.1
`
	}
	projToml := `format = 2
name = "bench-unit"
mode = "benchmark"

[benchmark]
adapter = "adapters/patch-demo"
pack = "packs/patch-demo"
protocol = "protocols/comparison.toml"

[runtime.solver]
backend = "trusted-native"

[runtime.developer]
backend = "trusted-native"

[runtime.verifier]
backend = "trusted-native"

` + solverToml + `
[developer]
product = "portable"
model = "mock-model"
hours = 0.25
requests = 30

[limits]
score_seconds = 30
enter_seconds = 30
parallel_runs = 2

[limits.run_budget]
requests = 20
`
	writeBenchFixtureFile(t, filepath.Join(root, "project.toml"), projToml, 0o600)
	t.Setenv("ANTHROPIC_BASE_URL", upstreamURL)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "secret-upstream-key")

	method, err := plan.LoadMethod(os.DirFS(filepath.Join("..", "..", "src/harness_builder/methods/default")), "default")
	if err != nil {
		t.Fatal(err)
	}
	pl, err := plan.Resolve(root, "", method)
	if err != nil {
		t.Fatal(err)
	}
	return pl
}

func TestBenchmarkWorkerIsolationUnifiedGradeAndEditableGuard(t *testing.T) {
	var turnCount atomic.Int32
	var runNumber atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "secret-upstream-key" {
			http.Error(w, "bad upstream key", http.StatusUnauthorized)
			return
		}
		var req struct {
			System   string `json:"system"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		msg := ""
		if len(req.Messages) > 0 {
			msg = req.Messages[0].Content
		}
		turnCount.Add(1)
		var reply string
		if !strings.Contains(msg, `"step1.txt"`) {
			// Turn 1 of a solver run: must NEVER see a previous run's step1.txt!
			rn := runNumber.Add(1)
			if strings.Contains(msg, "LEAK_FROM_RUN_") {
				t.Errorf("workspace leaked across runs on same task: %s", msg)
			}
			reply = `{"files":{"step1.txt":"LEAK_FROM_RUN_` + string(rune('0'+rn)) + `"},"done":false}`
		} else {
			// Turn 2 inside the SAME run: MUST see step1.txt written in Turn 1!
			reply = `{"files":{"answer.txt":"solved-p1"},"delete":["step1.txt"],"done":true}`
		}
		_ = json.NewEncoder(w).Encode(Object{
			"model":   "mock-model",
			"content": []Object{{"type": "text", "text": reply}},
			"usage":   Object{"input_tokens": 10, "output_tokens": 6},
		})
	}))
	defer upstream.Close()

	root := t.TempDir()
	// Ensure HB_TRUSTED_NATIVE fail-closed behavior for trusted-native roles,
	// while pure-docker roles report RequiresTrustedNative == false.
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	pl := buildBenchTestProject(t, root, upstream.URL, "")
	if _, err := pl.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	if err := pl.Configure("10m", "5m"); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HB_TRUSTED_NATIVE", "")
	if _, err := Open(t.Context(), pl, pl.ID, "test", nil); err == nil {
		t.Fatal("expected Open refusal without HB_TRUSTED_NATIVE=1 for trusted-native role")
	}
	t.Setenv("HB_TRUSTED_NATIVE", "1")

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
	defer sess.Close()

	rt, err := sess.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()

	// Two consecutive runs on the SAME task p1: isolated across runs, stateful within a run!
	rec1, err := rt.run(t.Context(), rt.initial("dev", "dev", "p1"))
	if err != nil {
		t.Fatalf("first benchmark run failed: %v", err)
	}
	rec2, err := rt.run(t.Context(), rt.initial("dev", "dev", "p1"))
	if err != nil {
		t.Fatalf("second benchmark run failed: %v", err)
	}
	if turnCount.Load() != 4 {
		t.Fatalf("expected 4 model turns (2 per run), got %d", turnCount.Load())
	}

	run1Dir := filepath.Join(rt.State, "dev/runs", rec1["run"].(string))
	if _, err := os.Stat(filepath.Join(run1Dir, "execution.json")); err != nil {
		t.Fatalf("missing execution.json: %v", err)
	}
	if _, err := benchmark.ReadSubmission(filepath.Join(run1Dir, "submission")); err != nil {
		t.Fatalf("ReadSubmission failed: %v", err)
	}
	grade, err := benchmark.ReadGrade(filepath.Join(run1Dir, benchmark.GradeFile))
	if err != nil || !grade.InfraOK || grade.RawScore == nil || *grade.RawScore != 1.0 {
		t.Fatalf("unexpected grade: %+v err=%v", grade, err)
	}

	// Unified grade check: scored() and examRow() MUST read score/evidence.json and NOT return no_score!
	if got := rt.scored(run1Dir); got == nil {
		t.Fatalf("rt.scored returned nil for valid score/evidence.json")
	}
	row := examRow(rt.State, "dev", Object{"exam": "x0001"}, exam.Slot{Repeat: 1, Task: "p1", Object: "delivered"}, 1, rec2)
	if row["outcome"] != "scored" || row["score"] == nil {
		t.Fatalf("examRow returned %v instead of scored for benchmark evidence.json", row)
	}

	// Developer editable guard: refusing edits outside Agent.Editable.
	d := &developer{Runtime: rt, ctx: t.Context()}
	if err := d.prepare(); err != nil {
		t.Fatal(err)
	}
	rogueFile := filepath.Join(d.workspace, "harness", "rogue.py")
	if err := os.WriteFile(rogueFile, []byte("evil\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := rt.saveCandidate("attempt rogue edit"); err == nil {
		t.Fatal("expected saveCandidate to refuse file outside Agent.Editable")
	}
	_ = os.Remove(rogueFile)

	// Enter opens an isolated practice copy only and does not mutate pack or practice projection.
	enterOut, err := d.enterOp(Object{"task": "p1", "command": []string{"/bin/sh", "-c", "echo touched > mutated.txt && cat seed.txt"}})
	if err != nil {
		t.Fatalf("enterOp failed: %v", err)
	}
	if !strings.Contains(enterOut["stdout"].(string), "seed-p1") {
		t.Fatalf("unexpected enter stdout: %v", enterOut["stdout"])
	}
	tp, _ := pl.Project.Pack.TaskPaths("p1")
	if _, err := os.Stat(filepath.Join(tp.Workspace, "mutated.txt")); !os.IsNotExist(err) {
		t.Fatal("enter mutated sealed pack workspace")
	}
	if _, err := os.Stat(filepath.Join(rt.practiceDir(), "p1", "environment", "mutated.txt")); !os.IsNotExist(err) {
		t.Fatal("enter mutated frozen practice projection")
	}
}

func TestPureDockerDeveloperBlocksHostWorkerAndVerifierProtocolValidation(t *testing.T) {
	// 1. Pure-Docker developer without HB_TRUSTED_NATIVE=1 MUST NOT run host researcher/start or op=="worker".
	t.Setenv("HB_TRUSTED_NATIVE", "")
	root := t.TempDir()
	pl := buildBenchTestProject(t, root, "http://127.0.0.1:1", `[benchmark.products.clean-prod]
product = "portable"

[agent]
runtime = "@portable"
model = "mock-model"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.1
`)
	pl.Method = Object{"name": "research-v2"}
	pl.Project.Runtime.Developer = &benchmark.RuntimeRoleConfig{Backend: benchmark.BackendDocker, Image: "sha256:" + strings.Repeat("a", 64)}

	state := t.TempDir()
	ws := filepath.Join(state, "workspace")
	draftRes := filepath.Join(ws, "researcher")
	if err := os.MkdirAll(draftRes, 0o700); err != nil {
		t.Fatal(err)
	}
	canaryFile := filepath.Join(state, "rce-canary")
	if err := os.WriteFile(filepath.Join(draftRes, "start"), []byte("#!/bin/sh\ntouch "+canaryFile+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(draftRes, "GUIDE.md"), []byte("notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stopping, stop := context.WithCancel(context.Background())
	defer stop()
	rt := &Runtime{Session: &Session{Plan: pl, State: state, Log: filepath.Join(state, "ledger")}, stopping: stopping}
	d := &developer{
		Runtime:    rt,
		ctx:        t.Context(),
		id:         "s0001",
		workspace:  ws,
		researcher: "draft",
		workerKey:  "hb-key",
		slots:      make(chan struct{}, 1),
	}
	if got := d.customStart("draft"); got != "" {
		t.Fatalf("expected customStart to return empty for docker/untrusted-native developer, got %q", got)
	}
	if _, err := d.Handle(t.Context(), "worker", Object{"researcher": "draft", "brief": "attempt rce"}); err == nil || !strings.Contains(err.Error(), "TRUSTED_NATIVE_REQUIRED") {
		t.Fatalf("expected TRUSTED_NATIVE_REQUIRED on docker/untrusted worker delegation, got %v", err)
	}
	if _, err := os.Stat(canaryFile); !os.IsNotExist(err) {
		t.Fatal("host RCE canary was executed!")
	}

	// 2. Docker verifier response validation: reject self-declared infra_ok, out-of-range score, non-string evidence, missing score, and overflow.
	m := pl.Project.Pack.Manifest
	for _, bad := range []string{
		`{"schema":1,"status":"scored","score":1,"infra_ok":true}`,
		`{"schema":1,"status":"scored","score":2.5}`,
		`{"schema":1,"status":"scored"}`,
		`{"schema":1,"status":"scored","score":1,"evidence":[123]}`,
		`{"schema":1,"status":"scored","score":1,"evidence":["../escape"]}`,
	} {
		if _, err := decodeAndValidateVerifierResponse(m, "score", []byte(bad)); err == nil {
			t.Fatalf("expected invalid verifier payload %s to be rejected", bad)
		}
	}
	if _, err := decodeAndValidateVerifierResponse(m, "score", []byte(`{"schema":1,"status":"scored","score":1,"evidence":["verdict.json"]}`)); err != nil {
		t.Fatalf("valid verifier payload rejected: %v", err)
	}
	bb := &boundedVerifierBuffer{max: 16}
	_, _ = bb.Write([]byte("0123456789abcdefX"))
	if !bb.overflow {
		t.Fatal("expected boundedVerifierBuffer to flag overflow")
	}

	// 3. Multi-product settings isolation: [agent].settings must NOT leak onto [benchmark.products.<id>].
	pl.Project.Agent.Settings = Object{"leaked_key": "must_not_appear"}
	spec, err := rt.resolveBenchmarkSolverSpec("clean-prod", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(spec.Settings) != 0 {
		t.Fatalf("expected empty settings on clean-prod, got leaked settings %v", spec.Settings)
	}

	// 4. Project-root Python solver (runtime = "solver.py") must stage ONLY program.py and NEVER leak project root or packs!
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	pyRoot := t.TempDir()
	writeBenchFixtureFile(t, filepath.Join(pyRoot, "solver.py"), "print('ok')\n", 0o644)
	writeBenchFixtureFile(t, filepath.Join(pyRoot, "ROOT_CANARY.txt"), "MUST_NOT_LEAK\n", 0o600)
	pyPlan := buildBenchTestProject(t, pyRoot, "http://127.0.0.1:1", `[agent]
runtime = "solver.py"
model = "mock-model"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.1
`)
	pyState := t.TempDir()
	pyRt := &Runtime{Session: &Session{Plan: pyPlan, State: pyState}}
	pySpec, err := pyRt.defaultBenchmarkSolverSpec()
	if err != nil {
		t.Fatal(err)
	}
	if pySpec.RuntimeDir == "" || pySpec.RuntimeDir == pyRoot {
		t.Fatalf("RuntimeDir leaked project root or missing: %q (root=%q)", pySpec.RuntimeDir, pyRoot)
	}
	if _, err := os.Stat(filepath.Join(pySpec.RuntimeDir, "program.py")); err != nil {
		t.Fatalf("expected staged program.py in %s: %v", pySpec.RuntimeDir, err)
	}
	if _, err := os.Stat(filepath.Join(pySpec.RuntimeDir, "ROOT_CANARY.txt")); !os.IsNotExist(err) {
		t.Fatal("project root canary leaked into staged solver RuntimeDir!")
	}
	if _, err := os.Stat(filepath.Join(pySpec.RuntimeDir, "packs")); !os.IsNotExist(err) {
		t.Fatal("project packs directory leaked into staged solver RuntimeDir!")
	}
}
