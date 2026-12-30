package experiment

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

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
	// Solver start, elapsed and result are all on the StartFact timeline; the
	// container/process entry start and its startup overhead stay separate.
	exec1 := readWorkerJSON(t, filepath.Join(run1Dir, "execution.json"))
	runResult1 := readWorkerJSON(t, filepath.Join(run1Dir, "run_result.json"))
	agentAt, _ := time.Parse(time.RFC3339Nano, exec1["agent_started_at"].(string))
	startedP, _ := time.Parse(time.RFC3339, fmt.Sprint(runResult1["started"]))
	if exec1["agent_started_at"] == nil || !startedP.Equal(agentAt.Truncate(time.Second)) {
		t.Fatalf("run_result started %v is not the StartFact agent_started_at %v", runResult1["started"], exec1["agent_started_at"])
	}
	recRun, _ := rec1["run_result"].(Object)
	recStartedP, _ := time.Parse(time.RFC3339, fmt.Sprint(recRun["started"]))
	if !recStartedP.Equal(agentAt.Truncate(time.Second)) {
		t.Fatalf("record started %v disagrees with StartFact agent_started_at %v", recRun["started"], exec1["agent_started_at"])
	}
	processAt, _ := time.Parse(time.RFC3339Nano, exec1["process_started_at"].(string))
	if processAt.After(agentAt) {
		t.Fatalf("process_started_at %v after StartFact start %v", processAt, agentAt)
	}
	overhead, _ := exec1["container_start_overhead_seconds"].(float64)
	if overhead < 0 || math.Abs(overhead-agentAt.Sub(processAt).Seconds()) > 0.002 {
		t.Fatalf("container_start_overhead_seconds %v does not record agent start - process start (%v)", exec1["container_start_overhead_seconds"], agentAt.Sub(processAt))
	}
	if runResult1["elapsed_seconds"] != exec1["elapsed_seconds"] ||
		runResult1["container_start_overhead_seconds"] != exec1["container_start_overhead_seconds"] {
		t.Fatalf("run_result.json %v disagrees with execution.json %v", runResult1, exec1)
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

	// 2. Shared DockerVerifierRunner validation: reject unlocked tags, self-declared infra_ok, out-of-range score, non-string evidence, missing score, and stdout overflow.
	if _, err := benchmark.NewDockerVerifierRunner(benchmark.DockerVerifierOptions{
		Role: &benchmark.RuntimeRoleConfig{Backend: benchmark.BackendDocker, Image: "ubuntu:24.04"},
	}); !benchmark.IsEnvironmentError(err, benchmark.ErrCodeImageUnlocked) {
		t.Fatalf("expected IMAGE_UNLOCKED for mutable verifier tag, got %v", err)
	}
	vImg := "sha256:" + strings.Repeat("b", 64)
	vRig := installStatefulExpFakeDocker(t, map[string]fakeExpDockerImage{vImg: {ID: vImg, OS: "linux", Arch: "amd64"}})
	t.Setenv("PATH", vRig.binDir+":"+os.Getenv("PATH"))
	vAdDir := t.TempDir()
	writeBenchFixtureFile(t, filepath.Join(vAdDir, "adapter.toml"), "schema = 1\nid = \"vtest\"\nrevision = \"v1\"\nsource = \"custom\"\ncapabilities = [\"workspace\"]\n[submission]\nkind = \"patch\"\nmax_bytes = 4096\nmax_files = 4\n[score]\ndirection = \"higher\"\nmin = 0\nmax = 1\nfailure = 0\n[commands]\nscore = [\"./score\"]\n", 0o644)
	payloadFile := filepath.Join(vAdDir, "payload.txt")
	writeBenchFixtureFile(t, filepath.Join(vAdDir, "score"), "#!/bin/sh\ncat "+payloadFile+"\n", 0o755)
	vm, err := benchmark.LoadManifest(vAdDir)
	if err != nil {
		t.Fatal(err)
	}
	dr, err := benchmark.NewDockerVerifierRunner(benchmark.DockerVerifierOptions{
		Role:     &benchmark.RuntimeRoleConfig{Backend: benchmark.BackendDocker, Image: vImg},
		StateDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dr.Close()
	vScratch := t.TempDir()
	for _, sub := range []string{"base", "sub", "priv", "out"} {
		if err := os.MkdirAll(filepath.Join(vScratch, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	vReq := map[string]any{
		"task_id": "p1", "base": filepath.Join(vScratch, "base"), "submission": filepath.Join(vScratch, "sub"),
		"private": filepath.Join(vScratch, "priv"), "output": filepath.Join(vScratch, "out"), "empty": false,
	}
	for _, bad := range []string{
		`{"schema":1,"status":"scored","score":1,"infra_ok":true}`,
		`{"schema":1,"status":"scored","score":2.5}`,
		`{"schema":1,"status":"scored"}`,
		`{"schema":1,"status":"scored","score":1,"evidence":[123]}`,
		`{"schema":1,"status":"scored","score":1,"evidence":["../escape"]}`,
		strings.Repeat("x", 128),
	} {
		writeBenchFixtureFile(t, payloadFile, bad+"\n", 0o600)
		if _, err := dr.Call(t.Context(), vm, "score", vReq, benchmark.CallOptions{MaxStdout: 96}); err == nil {
			t.Fatalf("expected invalid/overflow verifier payload %q to be rejected", bad)
		}
	}
	writeBenchFixtureFile(t, payloadFile, `{"schema":1,"status":"scored","score":1,"evidence":["verdict.json"]}`+"\n", 0o600)
	if _, err := dr.Call(t.Context(), vm, "score", vReq, benchmark.CallOptions{}); err != nil {
		t.Fatalf("valid verifier payload rejected by DockerVerifierRunner: %v", err)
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

type fakeExpDockerImage struct {
	ID       string `json:"id"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Platform string `json:"platform,omitempty"`
}

type fakeExpDockerCallRecord struct {
	Op             string            `json:"op"`
	Args           []string          `json:"args"`
	Image          string            `json:"image,omitempty"`
	Platform       string            `json:"platform,omitempty"`
	WorkDir        string            `json:"workdir,omitempty"`
	User           string            `json:"user,omitempty"`
	Entrypoint     []string          `json:"entrypoint,omitempty"`
	Cmd            []string          `json:"cmd,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Mounts         map[string]string `json:"mounts,omitempty"`
	PermViolations []string          `json:"perm_violations,omitempty"`
}

type fakeExpDockerRig struct {
	binDir     string
	imagesFile string
	logFile    string
}

func (f *fakeExpDockerRig) setImages(t *testing.T, imgs map[string]fakeExpDockerImage) {
	t.Helper()
	raw, err := json.MarshalIndent(imgs, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.imagesFile, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeExpDockerRig) records(t *testing.T) []fakeExpDockerCallRecord {
	t.Helper()
	raw, err := os.ReadFile(f.logFile)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []fakeExpDockerCallRecord
	for _, ln := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if ln == "" {
			continue
		}
		var rec fakeExpDockerCallRecord
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("decode fake docker record %q: %v", ln, err)
		}
		out = append(out, rec)
	}
	return out
}

func installStatefulExpFakeDocker(t *testing.T, initial map[string]fakeExpDockerImage) *fakeExpDockerRig {
	t.Helper()
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rig := &fakeExpDockerRig{
		binDir:     dir,
		imagesFile: filepath.Join(dir, "images.json"),
		logFile:    filepath.Join(dir, "records.jsonl"),
	}
	rig.setImages(t, initial)
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	script := "#!/usr/bin/env python3\nimport json, os, secrets, stat, subprocess, sys\n" +
		"state_dir = " + q(stateDir) + "\n" +
		"images_file = " + q(rig.imagesFile) + "\n" +
		"log_file = " + q(rig.logFile) + "\n" +
		`def atomic_write_json(path, obj):
    tmp = path + "." + secrets.token_hex(6)
    with open(tmp, "w", encoding="utf-8") as f:
        json.dump(obj, f)
    os.replace(tmp, path)

def log_rec(obj):
    with open(log_file, "a", encoding="utf-8") as lf:
        lf.write(json.dumps(obj) + "\n")

def load_images():
    with open(images_file, encoding="utf-8") as f:
        return json.load(f)

def check_perms(root):
    bad = []
    if not os.path.exists(root):
        return bad
    targets = [root]
    if os.path.isdir(root) and not os.path.islink(root):
        for cur, dirs, files in os.walk(root):
            for n in dirs + files:
                targets.append(os.path.join(cur, n))
    for p in targets:
        try:
            st = os.lstat(p)
        except FileNotFoundError:
            continue
        if stat.S_ISLNK(st.st_mode):
            continue
        m = stat.S_IMODE(st.st_mode)
        if (m & 0o077) != 0:
            bad.append(f"{p}:{oct(m)}")
    return bad

args = sys.argv[1:]
if args[:2] == ["image", "inspect"]:
    qref = args[-1]
    log_rec({"op": "image_inspect", "args": args, "image": qref})
    imgs = load_images()
    if qref not in imgs:
        sys.stderr.write(f"Error: No such image: {qref}\n")
        sys.exit(1)
    entry = imgs[qref]
    if "--format" in args or "-f" in args or any(a.startswith("--format=") for a in args):
        print(entry["id"])
    else:
        print(json.dumps([{"Id": entry["id"], "Os": entry.get("os", "linux"), "Architecture": entry.get("arch", "amd64")}]))
    sys.exit(0)

cmd = args[0]
if cmd == "create":
    imgs = load_images()
    env_map = {}
    cid = secrets.token_hex(32)
    doc = {
        "Id": cid, "Name": "/hb", "Image": "", "Platform": "",
        "State": {"Running": False, "ExitCode": 0, "StartedAt": "0001-01-01T00:00:00Z", "FinishedAt": ""},
        "Config": {"User": "", "Labels": {}, "WorkingDir": "", "Entrypoint": [], "Cmd": [], "Env": []},
        "HostConfig": {
            "NetworkMode": "none", "Privileged": False, "NanoCpus": 0, "Memory": 0, "MemorySwap": 0, "PidsLimit": 0,
            "ReadonlyRootfs": False, "CapAdd": [], "CapDrop": [], "SecurityOpt": [],
            "PidMode": "", "IpcMode": "", "UsernsMode": "", "UTSMode": "", "Devices": []
        },
        "Mounts": []
    }
    positional = []
    for a in args[1:]:
        if positional:
            positional.append(a)
        elif a.startswith("--name="): doc["Name"] = "/" + a.split("=", 1)[1]
        elif a.startswith("--network="): doc["HostConfig"]["NetworkMode"] = a.split("=", 1)[1]
        elif a.startswith("--user="): doc["Config"]["User"] = a.split("=", 1)[1]
        elif a.startswith("--platform="): doc["Platform"] = a.split("=", 1)[1]
        elif a.startswith("--cpus="): doc["HostConfig"]["NanoCpus"] = int(round(float(a.split("=", 1)[1]) * 1e9))
        elif a.startswith("--memory="): doc["HostConfig"]["Memory"] = int(a.split("=", 1)[1][:-1]) * 1024 * 1024
        elif a.startswith("--memory-swap="): doc["HostConfig"]["MemorySwap"] = int(a.split("=", 1)[1][:-1]) * 1024 * 1024
        elif a.startswith("--pids-limit="): doc["HostConfig"]["PidsLimit"] = int(a.split("=", 1)[1])
        elif a == "--read-only": doc["HostConfig"]["ReadonlyRootfs"] = True
        elif a.startswith("--cap-drop="): doc["HostConfig"]["CapDrop"].append(a.split("=", 1)[1])
        elif a.startswith("--security-opt="): doc["HostConfig"]["SecurityOpt"].append(a.split("=", 1)[1])
        elif a.startswith("--label="):
            k, v = a.split("=", 1)[1].split("=", 1)
            doc["Config"]["Labels"][k] = v
        elif a.startswith("--workdir="): doc["Config"]["WorkingDir"] = a.split("=", 1)[1]
        elif a.startswith("--entrypoint="): doc["Config"]["Entrypoint"] = [a.split("=", 1)[1]]
        elif a.startswith("--env-file=/dev/fd/3"):
            with os.fdopen(3, "r", encoding="utf-8") as ef:
                for ln in ef.read().splitlines():
                    if "=" in ln:
                        ek, ev = ln.split("=", 1)
                        env_map[ek] = ev
                        doc["Config"]["Env"].append(ln)
        elif a.startswith("--mount="):
            kv = dict(p.split("=", 1) if "=" in p else (p, "true") for p in a.split("=", 1)[1].split(","))
            doc["Mounts"].append({"Type": kv.get("type", "bind"), "Source": kv["source"], "Destination": kv["target"], "RW": "readonly" not in kv})
        elif not a.startswith("--"):
            positional.append(a)
    img_arg = positional[0]
    if img_arg not in imgs:
        log_rec({"op": "create_missing_image", "args": args, "image": img_arg})
        sys.stderr.write(f"Error: No such image: {img_arg}\n")
        sys.exit(1)
    img_info = imgs[img_arg]
    doc["Image"] = img_info["id"]
    if not doc["Platform"]:
        doc["Platform"] = img_info.get("platform") or (img_info.get("os", "linux") + "/" + img_info.get("arch", "amd64"))
    doc["Config"]["Cmd"] = positional[1:]
    perm_bad = []
    mount_map = {}
    for m in doc["Mounts"]:
        mount_map[m["Destination"]] = m["Source"]
        if m["RW"] or "/.bin-ro" in m["Source"] or "/public" in m["Source"]:
            perm_bad.extend(check_perms(m["Source"]))
    log_rec({
        "op": "create", "args": args, "image": img_arg, "platform": doc["Platform"],
        "workdir": doc["Config"]["WorkingDir"], "user": doc["Config"]["User"],
        "entrypoint": doc["Config"]["Entrypoint"], "cmd": doc["Config"]["Cmd"],
        "env": env_map, "mounts": mount_map, "perm_violations": perm_bad
    })
    atomic_write_json(os.path.join(state_dir, cid + ".json"), doc)
    print(cid)
    sys.exit(0)
elif cmd == "inspect":
    p = os.path.join(state_dir, args[-1] + ".json")
    if not os.path.exists(p):
        sys.stderr.write(f"Error: No such container: {args[-1]}\n")
        sys.exit(1)
    with open(p, encoding="utf-8") as f:
        print(json.dumps([json.load(f)]))
    sys.exit(0)
elif cmd == "start":
    p = os.path.join(state_dir, args[-1] + ".json")
    with open(p, encoding="utf-8") as f:
        doc = json.load(f)
    mounts = sorted(doc["Mounts"], key=lambda m: len(m["Destination"]), reverse=True)
    def to_host(cp):
        if not isinstance(cp, str): return cp
        for m in mounts:
            d = m["Destination"]
            if cp == d: return m["Source"]
            if cp.startswith(d + "/"): return m["Source"] + cp[len(d):]
        return cp
    c_env = dict(os.environ)
    for kv in doc["Config"].get("Env", []):
        if "=" in kv:
            ek, ev = kv.split("=", 1)
            if ek == "PATH":
                parts = [to_host(seg) for seg in ev.split(":")]
                c_env[ek] = ":".join(parts)
            elif ek == "TMPDIR":
                for m in mounts:
                    if m["Destination"] == "/hb/scratch":
                        c_env[ek] = os.path.join(m["Source"], "tmp")
                        break
            else:
                c_env[ek] = to_host(ev)
    c_env["FAKE_CONTAINER_IMAGE"] = doc["Image"]
    c_env["FAKE_CONTAINER_PLATFORM"] = doc["Platform"]
    c_env["FAKE_CONTAINER_WORKDIR"] = doc["Config"]["WorkingDir"]
    c_env["FAKE_CONTAINER_USER"] = doc["Config"]["User"]
    argv = [to_host(x) for x in (doc["Config"]["Entrypoint"] + doc["Config"]["Cmd"])]
    cwd = to_host(doc["Config"]["WorkingDir"]) if doc["Config"]["WorkingDir"] else None
    stdin_bytes = None
    if "-i" in args or c_env.get("HB_OP") in ("score", "oracle"):
        raw_in = sys.stdin.buffer.read()
        if c_env.get("HB_OP") in ("score", "oracle") and raw_in.strip():
            req_obj = json.loads(raw_in.decode("utf-8"))
            for k in ("base", "submission", "private", "output"):
                if k in req_obj and isinstance(req_obj[k], str):
                    req_obj[k] = to_host(req_obj[k])
            raw_in = json.dumps(req_obj).encode("utf-8")
        stdin_bytes = raw_in
    doc["State"]["StartedAt"] = "2026-12-28T10:00:00Z"
    atomic_write_json(p, doc)
    proc = subprocess.run(argv, input=stdin_bytes, cwd=cwd, env=c_env)
    doc["State"]["FinishedAt"] = "2026-12-28T10:00:01Z"
    doc["State"]["ExitCode"] = proc.returncode
    atomic_write_json(p, doc)
    sys.exit(proc.returncode)
elif cmd in ("rm", "kill"):
    p = os.path.join(state_dir, args[-1] + ".json")
    if cmd == "rm" and os.path.exists(p): os.remove(p)
    sys.exit(0)
sys.exit(64)
`
	writeBenchFixtureFile(t, filepath.Join(dir, "docker"), script, 0o755)
	return rig
}

func TestDockerSolverProbe(t *testing.T) {
	if os.Geteuid() == 0 || os.Getegid() == 0 {
		t.Skip("simulated container runs as host user")
	}
	p := buildBenchTestProject(t, t.TempDir(), "http://127.0.0.1:1", "").Project
	if _, err := ProbeDockerSolver(context.Background(), p, "portable"); err == nil {
		t.Fatal("native solver accepted")
	}
	img := "sha256:" + strings.Repeat("3", 64)
	rig := installStatefulExpFakeDocker(t, map[string]fakeExpDockerImage{img: {ID: img}})
	t.Setenv("PATH", rig.binDir+":"+os.Getenv("PATH"))
	cfg := p.Runtime.Solver
	cfg.Backend, cfg.ImageID, cfg.User, cfg.WorkDir = "docker", img, "1005:1006", "/custom"
	cfg.Env = map[string]string{"STARTUP": "ok"}
	for _, tc := range []struct{ wrapper, want string }{
		{`test "$STARTUP" = ok && exec "$@"`, ""},
		{`echo 'secret-diagnostic: Permission denied' >&2; exit 2`, "permission denied"},
		{`exit 0`, "no bridge marker"},
	} {
		cfg.Entrypoint = []string{"/bin/sh", "-c", tc.wrapper, "probe"}
		n, err := ProbeDockerSolver(context.Background(), p, "portable")
		if n != 1 || tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret-diagnostic")) {
			t.Fatalf("%q: count=%d err=%v", tc.wrapper, n, err)
		}
	}
	calls := rig.records(t)
	if len(calls) != 3 {
		t.Fatalf("expected one probe per environment per invocation, got %d", len(calls))
	}
	for _, call := range calls {
		if call.User != cfg.User || call.WorkDir != cfg.WorkDir || call.Env["HB_MODEL_KEY"] != "" || call.Env["HB_NO_MODEL"] != "1" {
			t.Fatalf("unexpected probe: %+v", call)
		}
	}
}

func TestDockerSolverMatrixProfilesAndPostApprovalTagDrift(t *testing.T) {
	imgShared := "sha256:" + strings.Repeat("1", 64)
	imgProdB := "sha256:" + strings.Repeat("2", 64)
	imgMatrix := "sha256:" + strings.Repeat("3", 64)
	imgVerifier := "sha256:" + strings.Repeat("4", 64)
	imgDrifted := "sha256:" + strings.Repeat("9", 64)

	rig := installStatefulExpFakeDocker(t, map[string]fakeExpDockerImage{
		imgShared:             {ID: imgShared, OS: "linux", Arch: "amd64"},
		imgProdB:              {ID: imgProdB, OS: "linux", Arch: "arm64"},
		imgMatrix:             {ID: imgMatrix, OS: "linux", Arch: "arm64"},
		imgVerifier:           {ID: imgVerifier, OS: "linux", Arch: "amd64"},
		"local/solver:latest": {ID: imgShared, OS: "linux", Arch: "amd64"},
	})
	t.Setenv("PATH", rig.binDir+":"+os.Getenv("PATH"))
	t.Setenv("HB_TRUSTED_NATIVE", "")

	// Host wrapper entrypoint used by matrix binding to prove custom container Entrypoint wraps _bridge.
	wrapperScript := filepath.Join(t.TempDir(), "custom-matrix-entry.sh")
	writeBenchFixtureFile(t, wrapperScript, "#!/bin/sh\nexport MATRIX_WRAPPER_ACTIVE=yes\nexec \"$@\"\n", 0o755)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		var udoc struct {
			Instruction string `json:"instruction"`
		}
		if len(body.Messages) > 0 {
			_ = json.Unmarshal([]byte(body.Messages[0].Content), &udoc)
		}
		ans := "solved-p1"
		if strings.Contains(udoc.Instruction, "Task p2") {
			ans = "solved-p2"
		}
		_ = json.NewEncoder(w).Encode(Object{
			"model":   "mock-model",
			"content": []Object{{"type": "text", "text": `{"files":{"answer.txt":"` + ans + `"},"done":true}`}},
			"usage":   Object{"input_tokens": 10, "output_tokens": 5},
		})
	}))
	defer upstream.Close()

	root := t.TempDir()
	t.Cleanup(func() { makeWritableBenchTree(root) })

	// Build a 2-environment dataset where p1 and p2 share the SAME image_id with DIFFERENT workdirs, users, and envs!
	adapterDir := filepath.Join(root, "adapters", "matrix-demo")
	writeBenchFixtureFile(t, filepath.Join(adapterDir, "adapter.toml"), `schema = 1
id = "matrix-demo"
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
	writeBenchFixtureFile(t, filepath.Join(adapterDir, "score"), `#!/usr/bin/env python3
import json, os, sys
req = json.load(sys.stdin)
exp = open(os.path.join(req["private"], "expected.txt"), encoding="utf-8").read().strip()
ans_p = os.path.join(req["submission"], "answer.txt")
got = open(ans_p, encoding="utf-8").read().strip() if os.path.isfile(ans_p) else ""
sc = 1.0 if got == exp else 0.0
open(os.path.join(req["output"], "v.txt"), "w").write("ok\n")
json.dump({"schema": 1, "status": "scored", "score": sc, "evidence": ["v.txt"]}, sys.stdout)
`, 0o755)

	srcDir := filepath.Join(root, "raw-data")
	catJSON := `{
  "schema": 1,
  "dataset_id": "matrix-demo",
  "revision": "r1",
  "require_disjoint_groups": true,
  "environments": {
    "env-alpha": {
      "backend": "docker",
      "image_ref": "local/solver:latest",
      "image_id": "` + imgShared + `",
      "platform": "linux/amd64",
      "workdir": "/workspace/alpha",
      "user": "agent",
      "env": {"TASK_FLAVOR": "alpha"}
    },
    "env-beta": {
      "backend": "docker",
      "image_ref": "local/solver:latest",
      "image_id": "` + imgShared + `",
      "platform": "linux/amd64",
      "workdir": "/srv/beta/repo",
      "user": "1001:1001",
      "env": {"TASK_FLAVOR": "beta"}
    }
  },
  "tasks": [
    {
      "id": "p1", "split": "practice", "group": "g1",
      "public": {"instruction": "tasks/p1/instruction.md", "workspace": "tasks/p1/ws"},
      "private": "private/p1", "environment": "env-alpha",
      "checks": {"reference": "checks/p1/ref", "wrong": "checks/p1/wrong", "expected": {"reference": 1.0, "wrong": 0.0, "nop": 0.0}}
    },
    {
      "id": "p2", "split": "practice", "group": "g2",
      "public": {"instruction": "tasks/p2/instruction.md", "workspace": "tasks/p2/ws"},
      "private": "private/p2", "environment": "env-beta",
      "checks": {"reference": "checks/p2/ref", "wrong": "checks/p2/wrong", "expected": {"reference": 1.0, "wrong": 0.0, "nop": 0.0}}
    },
    {
      "id": "r1", "split": "reserved", "group": "gr1",
      "public": {"instruction": "tasks/r1/instruction.md", "workspace": "tasks/r1/ws"},
      "private": "private/r1", "environment": "env-alpha",
      "checks": {"reference": "checks/r1/ref", "wrong": "checks/r1/wrong", "expected": {"reference": 1.0, "wrong": 0.0, "nop": 0.0}}
    }
  ]
}`
	writeBenchFixtureFile(t, filepath.Join(srcDir, "catalog.json"), catJSON, 0o644)
	for _, id := range []string{"p1", "p2", "r1"} {
		writeBenchFixtureFile(t, filepath.Join(srcDir, "tasks", id, "instruction.md"), "Task "+id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(srcDir, "tasks", id, "ws", "seed.txt"), "seed-"+id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(srcDir, "private", id, "expected.txt"), "solved-"+id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(srcDir, "checks", id, "ref", "seed.txt"), "seed-"+id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(srcDir, "checks", id, "ref", "answer.txt"), "solved-"+id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(srcDir, "checks", id, "wrong", "seed.txt"), "seed-"+id+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(srcDir, "checks", id, "wrong", "answer.txt"), "wrong\n", 0o644)
	}
	packDir := filepath.Join(root, "packs", "matrix-demo")
	if err := os.MkdirAll(filepath.Dir(packDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := benchmark.Prepare(t.Context(), adapterDir, srcDir, packDir, benchmark.PrepareOptions{RequireDisjointGroups: true}); err != nil {
		t.Fatal(err)
	}
	writeBenchFixtureFile(t, filepath.Join(root, "protocols", "comparison.toml"), "schedule = \"paired\"\nseed = 11\nrepeats = 1\nparallel_runs = 4\nmax_start_skew_ms = 5000\nstop_skew_ms = 20000\nmax_skew_breaches_per_pool = 3\nround_barrier = true\ninvalid_reruns = 0\nmetric = \"first_attempt_score\"\n", 0o644)
	writeBenchFixtureFile(t, filepath.Join(root, "harness", "PROMPT.md"), "Initial\n", 0o644)
	if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "mock-model"}); err != nil {
		t.Fatal(err)
	}

	projTOML := `format = 2
name = "matrix-unit"
mode = "benchmark"

[benchmark]
adapter = "adapters/matrix-demo"
pack = "packs/matrix-demo"
protocol = "protocols/comparison.toml"

[benchmark.products.prod-shared]
product = "portable"

[benchmark.products.prod-arm64]
product = "portable"
image_ref = "local/prod-arm64:1.0"
image_id = "` + imgProdB + `"

[benchmark.matrix.env-alpha.prod-arm64]
image_id = "` + imgMatrix + `"
platform = "linux/amd64"
workdir = "/opt/matrix/alpha"
user = "rustacean:rustacean"
entrypoint = [` + "`" + wrapperScript + "`" + `]
env = { MATRIX_TOOLCHAIN = "rust-1.83", TASK_FLAVOR = "alpha-matrix" }

[benchmark.matrix.env-beta.prod-arm64]
image_id = "` + imgMatrix + `"
platform = "linux/amd64"
workdir = "/opt/matrix/beta"
user = "rustacean:rustacean"
entrypoint = [` + "`" + wrapperScript + "`" + `]
env = { MATRIX_TOOLCHAIN = "rust-1.83", TASK_FLAVOR = "beta-matrix" }

[runtime.solver]
backend = "docker"
image_ref = "local/solver:latest"
image_id = "` + imgShared + `"
network = "none"

[runtime.developer]
backend = "docker"
image_id = "` + imgShared + `"
network = "none"

[runtime.verifier]
backend = "docker"
image_id = "` + imgVerifier + `"
user = "verifier"
network = "none"

[agent]
product = "prod-shared"
model = "mock-model"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.1

[developer]
product = "portable"
model = "mock-model"
hours = 0.2
requests = 10

[limits]
parallel_runs = 4
score_seconds = 30
enter_seconds = 30

[limits.run_budget]
requests = 10
`
	writeBenchFixtureFile(t, filepath.Join(root, "project.toml"), strings.ReplaceAll(projTOML, "`"+wrapperScript+"`", `"`+wrapperScript+`"`), 0o600)
	t.Setenv("ANTHROPIC_BASE_URL", upstream.URL)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "secret-matrix-key")

	method, err := plan.LoadMethod(os.DirFS(filepath.Join("..", "..", "src/harness_builder/methods/default")), "default")
	if err != nil {
		t.Fatal(err)
	}
	pl, err := plan.Resolve(root, "", method)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pl.Qualify(t.Context(), "", nil); err != nil {
		t.Fatalf("pure-docker matrix Qualify failed: %v", err)
	}

	// POST-APPROVAL MUTABLE TAG DRIFT: retag "local/solver:latest" -> imgDrifted in fake docker!
	// Runtime MUST execute locked imgShared / imgMatrix ONLY and NEVER call `docker image inspect local/solver:latest`!
	rig.setImages(t, map[string]fakeExpDockerImage{
		imgShared:             {ID: imgShared, OS: "linux", Arch: "amd64"},
		imgProdB:              {ID: imgProdB, OS: "linux", Arch: "arm64"},
		imgMatrix:             {ID: imgMatrix, OS: "linux", Arch: "amd64"},
		imgVerifier:           {ID: imgVerifier, OS: "linux", Arch: "amd64"},
		imgDrifted:            {ID: imgDrifted, OS: "linux", Arch: "amd64"},
		"local/solver:latest": {ID: imgDrifted, OS: "linux", Arch: "amd64"},
	})
	_ = os.Remove(rig.logFile)

	armsDir := t.TempDir()
	for _, a := range []string{"s1", "s2", "m1", "m2"} {
		writeBenchFixtureFile(t, filepath.Join(armsDir, a, "MANIFEST.md"), a+"\n", 0o644)
		writeBenchFixtureFile(t, filepath.Join(armsDir, a, "harness", "PROMPT.md"), a+"\n", 0o644)
	}
	cmpSpec := filepath.Join(armsDir, "comparisons.toml")
	writeBenchFixtureFile(t, cmpSpec, `split = "practice"
[[arms]]
id = "s1"
product = "prod-shared"
harness = "s1"
[[arms]]
id = "s2"
product = "prod-shared"
harness = "s2"
[[arms]]
id = "m1"
product = "prod-arm64"
harness = "m1"
[[arms]]
id = "m2"
product = "prod-arm64"
harness = "m2"
[[comparisons]]
id = "cmp-shared"
arms = ["s1", "s2"]
pool = "pool-s"
[[comparisons]]
id = "cmp-matrix"
arms = ["m1", "m2"]
pool = "pool-m"
`, 0o644)

	plCmp, err := plan.Resolve(root, "", method)
	if err != nil {
		t.Fatal(err)
	}
	cmpState := filepath.Join(t.TempDir(), "cmp-matrix-state")
	t.Cleanup(func() { makeWritableTreeLocal(cmpState) })
	prev, err := Compare(t.Context(), plCmp, CompareOptions{State: cmpState, Action: "plan", Spec: cmpSpec})
	if err != nil {
		t.Fatalf("Compare plan failed: %v", err)
	}
	if _, err := Compare(t.Context(), plCmp, CompareOptions{
		State: cmpState, Action: "run", Spec: cmpSpec, AcceptPlan: prev["plan_id"].(string),
	}); err != nil {
		t.Fatalf("Compare run across multi-env / multi-product matrix failed: %v", err)
	}

	assertMatrixAndDriftRecords(t, rig, imgShared, imgMatrix, imgVerifier, imgDrifted, wrapperScript)

	// Verify frozen compare directory has zero group/other permission bits (0500/0400).
	_ = filepath.WalkDir(filepath.Join(cmpState, "frozen"), func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type()&fs.ModeSymlink == 0 {
			if info, iErr := d.Info(); iErr == nil && info.Mode().Perm()&0o077 != 0 {
				t.Fatalf("frozen compare path %s has group/other bits %04o", path, info.Mode().Perm())
			}
		}
		return nil
	})

	// Also exercise single-run benchmarkRunSolver (rt.run) and benchmarkEnter (d.enterOp) on locked profiles!
	if err := plCmp.Configure("10m", "5m"); err != nil {
		t.Fatal(err)
	}
	sess, err := Open(t.Context(), plCmp, plCmp.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := sess.Start(t.Context())
	if err != nil {
		sess.Close()
		t.Fatal(err)
	}
	if _, err := rt.run(t.Context(), rt.initial("dev", "dev", "p1")); err != nil {
		rt.Stop()
		sess.Close()
		t.Fatalf("rt.run on p1 (/workspace/alpha, user=agent) failed: %v", err)
	}
	dev := &developer{Runtime: rt, ctx: t.Context()}
	if err := dev.prepare(); err != nil {
		rt.Stop()
		sess.Close()
		t.Fatal(err)
	}
	entOut, err := dev.enterOp(Object{"task": "p1", "command": []string{"/bin/sh", "-c", "cat seed.txt"}})
	rt.Stop()
	sess.Close()
	if err != nil || !strings.Contains(entOut["stdout"].(string), "seed-p1") {
		t.Fatalf("docker enterOp on p1 (/workspace/alpha) failed: out=%v err=%v", entOut, err)
	}

	// ABSENT LOCKED DIGEST FAIL-CLOSED: remove imgShared from fake docker while leaving "local/solver:latest" -> imgDrifted!
	rig.setImages(t, map[string]fakeExpDockerImage{
		imgVerifier:           {ID: imgVerifier, OS: "linux", Arch: "amd64"},
		imgDrifted:            {ID: imgDrifted, OS: "linux", Arch: "amd64"},
		"local/solver:latest": {ID: imgDrifted, OS: "linux", Arch: "amd64"},
	})
	cmpFailState := filepath.Join(t.TempDir(), "cmp-missing-digest")
	t.Cleanup(func() { makeWritableTreeLocal(cmpFailState) })
	prevFail, err := Compare(t.Context(), plCmp, CompareOptions{State: cmpFailState, Action: "plan", Spec: cmpSpec})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Compare(t.Context(), plCmp, CompareOptions{
		State: cmpFailState, Action: "run", Spec: cmpSpec, AcceptPlan: prevFail["plan_id"].(string),
	}); err == nil {
		t.Fatal("expected fail-closed refusal when locked sha256 digest is absent locally (must never fall back to mutable tag)")
	}
}

func assertMatrixAndDriftRecords(
	t *testing.T, rig *fakeExpDockerRig,
	imgShared, imgMatrix, imgVerifier, imgDrifted, wrapperScript string,
) {
	t.Helper()
	recs := rig.records(t)
	if len(recs) == 0 {
		t.Fatal("expected docker create records")
	}
	seenWorkDirs := map[string]bool{}
	seenUsers := map[string]bool{}
	seenImages := map[string]bool{}
	sawWrapperEntry := false
	for _, rec := range recs {
		if rec.Op == "image_inspect" {
			t.Fatalf("FORBIDDEN runtime `docker image inspect` call detected: %+v", rec)
		}
		if rec.Image == imgDrifted || rec.Image == "local/solver:latest" {
			t.Fatalf("FORBIDDEN mutable tag or drifted image executed: %+v", rec)
		}
		if len(rec.PermViolations) > 0 {
			t.Fatalf("expected 0700/0600 staging permissions without group/other bits, got violations: %v", rec.PermViolations)
		}
		if rec.Op != "create" {
			continue
		}
		seenWorkDirs[rec.WorkDir] = true
		seenUsers[rec.User] = true
		seenImages[rec.Image] = true
		if rec.WorkDir == "/work" {
			t.Fatalf("hardcoded /work workdir used instead of profile.WorkDir: %+v", rec)
		}
		if _, mountedAtWork := rec.Mounts["/work"]; mountedAtWork {
			t.Fatalf("hardcoded /work mount target used instead of profile.WorkDir: %+v", rec.Mounts)
		}
		switch rec.WorkDir {
		case "/workspace/alpha":
			if rec.Image != imgShared || rec.User != "agent" || rec.Platform != "linux/amd64" || rec.Env["TASK_FLAVOR"] != "alpha" || rec.Mounts["/workspace/alpha"] == "" {
				t.Fatalf("env-alpha solver spec mismatch: %+v", rec)
			}
		case "/srv/beta/repo":
			if rec.Image != imgShared || rec.User != "1001:1001" || rec.Platform != "linux/amd64" || rec.Env["TASK_FLAVOR"] != "beta" || rec.Mounts["/srv/beta/repo"] == "" {
				t.Fatalf("env-beta solver spec mismatch: %+v", rec)
			}
		case "/opt/matrix/alpha", "/opt/matrix/beta":
			if rec.Image != imgMatrix || rec.User != "rustacean:rustacean" || rec.Platform != "linux/amd64" || rec.Env["MATRIX_TOOLCHAIN"] != "rust-1.83" || rec.Mounts[rec.WorkDir] == "" {
				t.Fatalf("matrix solver spec mismatch: %+v", rec)
			}
			if len(rec.Entrypoint) != 1 || rec.Entrypoint[0] != wrapperScript {
				t.Fatalf("expected custom matrix Entrypoint [%s], got %v", wrapperScript, rec.Entrypoint)
			}
			sawWrapperEntry = true
		}
	}
	for _, wd := range []string{"/workspace/alpha", "/srv/beta/repo", "/opt/matrix/alpha", "/opt/matrix/beta", "/hb/adapter"} {
		if !seenWorkDirs[wd] {
			t.Fatalf("expected container execution in WorkDir %q, seen=%v", wd, seenWorkDirs)
		}
	}
	for _, u := range []string{"agent", "1001:1001", "rustacean:rustacean", "verifier"} {
		if !seenUsers[u] {
			t.Fatalf("expected container execution as User %q, seen=%v", u, seenUsers)
		}
	}
	for _, img := range []string{imgShared, imgMatrix, imgVerifier} {
		if !seenImages[img] {
			t.Fatalf("expected container execution on locked ImageID %q, seen=%v", img, seenImages)
		}
	}
	if !sawWrapperEntry {
		t.Fatal("expected custom matrix Entrypoint to be invoked")
	}
}

func readWorkerJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return out
}
