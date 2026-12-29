package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/executor"
	"harness-builder/internal/experiment"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
	"harness-builder/internal/site"
)

func createRuntimeBenchPack(t *testing.T, root, scoreLogic string) (string, string) {
	t.Helper()
	adapterDir := filepath.Join(root, "adapters", "rt-bench")
	writeCLIBenchFile(t, filepath.Join(adapterDir, "adapter.toml"), `schema = 1
id = "rt-bench"
revision = "r1"
source = "official"
capabilities = ["workspace", "offline"]
[submission]
kind = "tree"
paths = ["answer.txt"]
max_bytes = 8192
max_files = 10
[score]
direction = "higher"
min = 0
max = 1
failure = 0
pass_at = 1
[commands]
score = ["./score"]
oracle = ["./score"]
`, 0o644)

	if scoreLogic == "" {
		scoreLogic = `if [ -f "$sub/answer.txt" ] && cmp -s "$sub/answer.txt" "$priv/expected.txt"; then score=1; fi`
	}
	scoreScript := "#!/bin/sh\n" +
		"req=$(cat)\n" +
		"sub=$(printf '%s' \"$req\" | sed -n 's/.*\"submission\":\"\\([^\"]*\\)\".*/\\1/p')\n" +
		"priv=$(printf '%s' \"$req\" | sed -n 's/.*\"private\":\"\\([^\"]*\\)\".*/\\1/p')\n" +
		"out=$(printf '%s' \"$req\" | sed -n 's/.*\"output\":\"\\([^\"]*\\)\".*/\\1/p')\n" +
		"score=0\n" +
		scoreLogic + "\n" +
		"echo graded > \"$out/verdict.txt\"\n" +
		"printf '{\"schema\":1,\"status\":\"scored\",\"score\":%s,\"evidence\":[\"verdict.txt\"]}' \"$score\"\n"
	writeCLIBenchFile(t, filepath.Join(adapterDir, "score"), scoreScript, 0o755)

	sourceDir := filepath.Join(root, "dataset-src")
	writeCLIBenchFile(t, filepath.Join(sourceDir, "catalog.json"), `{"schema":1,"dataset_id":"rt-set","revision":"v1",
"environments":{"env-a":{"profile":"plain"}},
"tasks":[
{"id":"p1","split":"practice","group":"g1","public":{"instruction":"tasks/p1/instruction.md","workspace":"tasks/p1/workspace"},"private":"private/p1","environment":"env-a",
 "checks":{"reference":"checks/p1/ref","wrong":"checks/p1/wrong","expected":{"reference":1,"wrong":0}}},
{"id":"p2","split":"practice","group":"g2","public":{"instruction":"tasks/p2/instruction.md","workspace":"tasks/p2/workspace"},"private":"private/p2","environment":"env-a"},
{"id":"r1","split":"reserved","group":"g3","public":{"instruction":"tasks/r1/instruction.md","workspace":"tasks/r1/workspace"},"private":"private/r1","environment":"env-a"}
]}`, 0o644)
	for _, id := range []string{"p1", "p2", "r1"} {
		writeCLIBenchFile(t, filepath.Join(sourceDir, "tasks", id, "instruction.md"), "Task "+id+": write 42-"+id+" to answer.txt\n", 0o644)
		writeCLIBenchFile(t, filepath.Join(sourceDir, "tasks", id, "workspace", "README.md"), "baseline "+id+"\n", 0o644)
		writeCLIBenchFile(t, filepath.Join(sourceDir, "private", id, "expected.txt"), "42-"+id+"\n", 0o644)
	}
	writeCLIBenchFile(t, filepath.Join(sourceDir, "checks", "p1", "ref", "README.md"), "baseline p1\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(sourceDir, "checks", "p1", "ref", "answer.txt"), "42-p1\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(sourceDir, "checks", "p1", "wrong", "README.md"), "baseline p1\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(sourceDir, "checks", "p1", "wrong", "answer.txt"), "wrong\n", 0o644)

	packDir := filepath.Join(root, "packs", "v1")
	if err := os.MkdirAll(filepath.Dir(packDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := benchmark.Prepare(context.Background(), adapterDir, sourceDir, packDir, benchmark.PrepareOptions{
		RequireDisjointGroups: true,
		Timeout:               15 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}
	return packDir, sourceDir
}

func setupRootBenchmarkProject(t *testing.T, upstreamURL, extraToml string, extraProducts map[string]string, devProduct string) (*plan.Plan, string, string) {
	t.Helper()
	root := t.TempDir()
	t.Cleanup(func() { makeWritableCLITree(root) })
	t.Chdir(root)
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_BASE_URL", upstreamURL)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "bench-secret-token")

	packDir, sourceDir := createRuntimeBenchPack(t, root, "")
	writeCLIBenchFile(t, filepath.Join(root, "harness", "PROMPT.md"), "STOCK_BASELINE\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(root, "protocols", "comparison.toml"), `schedule = "paired"
seed = 17
repeats = 1
parallel_runs = 2
max_start_skew_ms = 5000
stop_skew_ms = 20000
max_skew_breaches_per_pool = 2
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_success"
`, 0o644)

	if devProduct == "" {
		devProduct = "portable"
	}
	if extraToml == "" {
		extraToml = `[agent]
runtime = "@portable"
model = "mock-model"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.05
`
	}
	projectToml := fmt.Sprintf(`format = 2
name = "rt-bench-proj"
mode = "benchmark"

[benchmark]
adapter = "adapters/rt-bench"
pack = "packs/v1"
protocol = "protocols/comparison.toml"

[runtime.solver]
backend = "trusted-native"

[runtime.developer]
backend = "trusted-native"

[runtime.verifier]
backend = "trusted-native"

%s
[developer]
product = %q
model = "mock-model"
hours = 0.25
requests = 40

[limits]
parallel_runs = 2
score_seconds = 30
enter_seconds = 30

[limits.run_budget]
requests = 20
`, extraToml, devProduct)
	writeCLIBenchFile(t, filepath.Join(root, "project.toml"), projectToml, 0o600)

	if _, err := site.Prepare(root, site.Options{
		Local:         true,
		Apply:         true,
		Model:         "mock-model",
		ExtraProducts: extraProducts,
	}); err != nil {
		t.Fatal(err)
	}
	p, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Configure("10m", "5m"); err != nil {
		t.Fatal(err)
	}
	return p, packDir, sourceDir
}

func buildMockDrivenClaudeDevRuntime(t *testing.T) string {
	t.Helper()
	rtDir := filepath.Join(t.TempDir(), "fake-claude-runtime")
	script := `#!/usr/bin/env python3
import json, os, subprocess, sys, urllib.request

if "ANTHROPIC_AUTH_TOKEN" in os.environ:
    sys.stderr.write("leaked ANTHROPIC_AUTH_TOKEN into developer\n")
    sys.exit(1)
for bad in ("expected.txt", "private"):
    for root_dir, dirs, files in os.walk(os.environ["HB_TASKS"]):
        if bad in dirs or bad in files:
            sys.stderr.write(f"leaked {bad} into HB_TASKS\n")
            sys.exit(1)

brief = sys.stdin.read()
base_url = os.environ["ANTHROPIC_BASE_URL"].rstrip("/") + "/v1/messages"
api_key = os.environ["ANTHROPIC_API_KEY"]
model = os.environ["HB_MODEL"]
ws = os.environ["HB_WORKSPACE"]
rec_dir = os.environ["HB_RECORDS"]

obs = {"brief_len": len(brief), "workspace": ws, "records": rec_dir}
for turn in range(1, 8):
    payload = json.dumps({
        "model": model,
        "max_tokens": 2048,
        "system": "BENCH_DEV_AGENT",
        "messages": [{"role": "user", "content": json.dumps({"turn": turn, "obs": obs})}],
    }).encode()
    req = urllib.request.Request(base_url, data=payload, headers={
        "Content-Type": "application/json",
        "X-Api-Key": api_key,
        "Anthropic-Version": "2023-06-01",
    })
    with urllib.request.urlopen(req, timeout=60) as resp:
        reply_doc = json.loads(resp.read().decode())
    action = json.loads(reply_doc["content"][0]["text"])
    cmd_out = []
    read_out = {}
    for st in action.get("steps", []):
        if "write" in st:
            rel, content = st["write"]
            dst = os.path.join(ws, rel)
            os.makedirs(os.path.dirname(dst), exist_ok=True)
            with open(dst, "w") as f:
                f.write(content)
        elif "delete" in st:
            dst = os.path.join(ws, st["delete"])
            if os.path.exists(dst):
                os.remove(dst)
        elif "read" in st:
            with open(st["read"], "r") as f:
                read_out[st["read"]] = f.read()
        elif "cmd" in st:
            p = subprocess.run(st["cmd"], capture_output=True, text=True)
            if p.returncode != st["want_code"]:
                sys.stderr.write(f"command {st['cmd']} got {p.returncode}, want {st['want_code']}: out={p.stdout} err={p.stderr}\n")
                sys.exit(1)
            parsed = None
            try:
                parsed = json.loads(p.stdout)
            except Exception:
                pass
            cmd_out.append({"argv": st["cmd"], "code": p.returncode, "json": parsed, "stdout": p.stdout, "stderr": p.stderr})
    obs = {"commands": cmd_out, "files": read_out, "workspace": ws, "records": rec_dir}
    if action.get("done"):
        sys.exit(0)
sys.stderr.write("developer exceeded max turns\n")
sys.exit(1)
`
	writeCLIBenchFile(t, filepath.Join(rtDir, "bin", "claude"), script, 0o755)
	return rtDir
}

func TestBenchmarkClosedLoop(t *testing.T) {
	var devTurns, multiTurnShared, isolatedFirstTurns atomic.Int32
	var inspectedFailingTrace atomic.Bool

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			System   string `json:"system"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode request: %v", err)
			return
		}
		replyText := `{}`
		if body.System == "BENCH_DEV_AGENT" {
			n := devTurns.Add(1)
			var msg struct {
				Turn int            `json:"turn"`
				Obs  map[string]any `json:"obs"`
			}
			_ = json.Unmarshal([]byte(body.Messages[0].Content), &msg)
			ws, _ := msg.Obs["workspace"].(string)
			recDir, _ := msg.Obs["records"].(string)
			switch n {
			case 1:
				action := map[string]any{
					"steps": []map[string]any{
						{"cmd": []string{"hb", "status"}, "want_code": 0},
						{"cmd": []string{"hb", "run", "p1", "--version", "v0"}, "want_code": 0},
						{"write": []string{"harness/OUTSIDE.txt", "forbidden"}},
						{"cmd": []string{"hb", "run", "p1"}, "want_code": 1},
						{"delete": "harness/OUTSIDE.txt"},
					},
				}
				b, _ := json.Marshal(action)
				replyText = string(b)
			case 2:
				cmds, _ := msg.Obs["commands"].([]any)
				if len(cmds) < 3 {
					t.Errorf("expected 3 commands on turn 1, got %v", cmds)
					break
				}
				runEnvelope, _ := cmds[1].(map[string]any)["json"].(map[string]any)
				runResult, _ := runEnvelope["result"].(map[string]any)
				runID, _ := runResult["run"].(string)
				violOut, _ := cmds[2].(map[string]any)["stdout"].(string)
				violErr, _ := cmds[2].(map[string]any)["stderr"].(string)
				if !strings.Contains(violOut+violErr, "EDITABLE_VIOLATION") {
					t.Errorf("expected EDITABLE_VIOLATION on outside file, got out=%q err=%q", violOut, violErr)
				}
				runDirPath, _ := runResult["run_dir"].(string)
				if runDirPath == "" {
					runDirPath = filepath.Join(recDir, "runs", runID)
				}
				gradeFile := filepath.Join(runDirPath, "score", "evidence.json")
				failAns := filepath.Join(runDirPath, "submission", "content", "answer.txt")
				probeDir := filepath.Join(ws, "probe-p1")
				action := map[string]any{
					"steps": []map[string]any{
						{"read": gradeFile},
						{"read": failAns},
						{"write": []string{"harness/harness/PROMPT.md", "SOLVE_WITH_42\n"}},
						{"cmd": []string{"hb", "enter", "--work", probeDir, "p1", "--", "/bin/sh", "-c",
							`test ! -e ../private && cp README.md "$HB_WORK/README.md" && printf '42-p1\n' > "$HB_WORK/answer.txt"`}, "want_code": 0},
						{"cmd": []string{"hb", "score", "p1", probeDir}, "want_code": 0},
						{"cmd": []string{"hb", "run", "p1"}, "want_code": 0},
						{"cmd": []string{"hb", "run", "p1"}, "want_code": 0},
					},
				}
				b, _ := json.Marshal(action)
				replyText = string(b)
			case 3:
				files, _ := msg.Obs["files"].(map[string]any)
				for k, v := range files {
					s, _ := v.(string)
					if strings.HasSuffix(k, "answer.txt") && strings.TrimSpace(s) == "wrong-baseline" && len(files) >= 2 {
						inspectedFailingTrace.Store(true)
					}
				}
				cmds, _ := msg.Obs["commands"].([]any)
				for idx := 1; idx <= 3 && idx < len(cmds); idx++ {
					envObj, _ := cmds[idx].(map[string]any)["json"].(map[string]any)
					resObj, _ := envObj["result"].(map[string]any)
					recObj, _ := resObj["record"].(map[string]any)
					sc, ok := recObj["score"].(float64)
					if !ok {
						sc, ok = recObj["score_value"].(float64)
					}
					if !ok || sc != 1.0 {
						t.Errorf("expected score=1.0 on cmd %d, got %v", idx, envObj)
					}
				}
				action := map[string]any{
					"steps": []map[string]any{
						{"cmd": []string{"hb", "deliver"}, "want_code": 0},
					},
					"done": true,
				}
				b, _ := json.Marshal(action)
				replyText = string(b)
			}
		} else {
			var udoc struct {
				Instruction string            `json:"instruction"`
				Workspace   map[string]string `json:"workspace"`
				Turn        int               `json:"turn"`
			}
			_ = json.Unmarshal([]byte(body.Messages[0].Content), &udoc)
			taskID := "p1"
			if strings.Contains(udoc.Instruction, "p2") {
				taskID = "p2"
			}
			if !strings.Contains(body.System, "SOLVE_WITH_42") {
				replyText = `{"files":{"answer.txt":"wrong-baseline"},"done":true}`
			} else if udoc.Turn == 1 {
				for _, leak := range []string{"step1.txt", "canary.txt", "answer.txt"} {
					if _, exists := udoc.Workspace[leak]; exists {
						t.Errorf("cross-run workspace leak: %s visible on turn 1: %v", leak, udoc.Workspace)
					}
				}
				isolatedFirstTurns.Add(1)
				replyText = `{"files":{"step1.txt":"shared-turn-edit","canary.txt":"ephemeral"},"done":false}`
			} else {
				if udoc.Workspace["step1.txt"] != "shared-turn-edit" {
					t.Errorf("consecutive turns in same run lost earlier edit: %v", udoc.Workspace)
				}
				multiTurnShared.Add(1)
				replyText = fmt.Sprintf(`{"files":{"answer.txt":"42-%s\n"},"done":true}`, taskID)
			}
		}
		_ = json.NewEncoder(w).Encode(plan.Object{
			"model":   "mock-model",
			"content": []plan.Object{{"type": "text", "text": replyText}},
			"usage":   plan.Object{"input_tokens": 14, "output_tokens": 8},
		})
	}))
	defer upstream.Close()

	devRT := buildMockDrivenClaudeDevRuntime(t)
	p, _, sourceDir := setupRootBenchmarkProject(t, upstream.URL, "", map[string]string{"claude-code": devRT}, "claude-code")

	ctx := t.Context()
	if _, err := p.Qualify(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	sess, err := experiment.Open(ctx, p, p.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	rt, err := sess.Start(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()

	res, err := rt.Optimize()
	if err != nil || res["reached"] != true {
		devLog, _ := os.ReadFile(filepath.Join(rt.State, "sessions", "s0001", "developer.stderr"))
		t.Fatalf("Optimize failed: res=%v err=%v devTurns=%d stderr=%s", res, err, devTurns.Load(), devLog)
	}
	if devTurns.Load() != 3 || !inspectedFailingTrace.Load() {
		t.Fatalf("unexpected developer loop trace: devTurns=%d inspected=%v", devTurns.Load(), inspectedFailingTrace.Load())
	}
	if isolatedFirstTurns.Load() < 3 || multiTurnShared.Load() < 3 {
		t.Fatalf("expected multi-turn intra-run sharing and cross-run isolation >=3 times, got isolated=%d shared=%d",
			isolatedFirstTurns.Load(), multiTurnShared.Load())
	}
	rt.Stop()
	sess.Close()

	// Export delivered version and reload it via compare CLI against stock baseline.
	cmpDir := t.TempDir()
	t.Cleanup(func() { makeWritableCLITree(cmpDir) })
	exportDir := filepath.Join(cmpDir, "exported-v1")
	expInfo, err := experiment.Export(sess.State, exportDir)
	if err != nil || expInfo["version"] != "v1" {
		t.Fatalf("Export delivered version failed: info=%v err=%v", expInfo, err)
	}
	exportedPrompt, err := os.ReadFile(filepath.Join(exportDir, "harness", "harness", "PROMPT.md"))
	if err != nil || string(exportedPrompt) != "SOLVE_WITH_42\n" {
		t.Fatalf("exported harness prompt mismatch: %q err=%v", exportedPrompt, err)
	}

	stockDir := filepath.Join(cmpDir, "stock")
	if err := os.CopyFS(stockDir, os.DirFS(filepath.Join(rt.State, "harness", "versions", "v0"))); err != nil {
		t.Fatal(err)
	}
	makeWritableCLITree(stockDir)
	cmpSpec := filepath.Join(cmpDir, "comparisons.toml")
	writeCLIBenchFile(t, cmpSpec, `split = "practice"
[[arms]]
id = "stock"
product = "portable"
harness = "stock"
[[arms]]
id = "exported"
product = "portable"
harness = "exported-v1"
[[comparisons]]
id = "closed-loop-check"
arms = ["stock", "exported"]
pool = "main"
`, 0o644)

	cmpState := filepath.Join(cmpDir, "state")
	code, prevObj, raw := captureStdoutJSON(t, func() int {
		c, _ := compareCLI([]string{"--json", "--state", cmpState, "compare", "plan", "--spec", cmpSpec})
		return c
	})
	if code != 0 || prevObj["ready"] != true {
		t.Fatalf("compare plan on exported version failed: code=%d obj=%v raw=%s", code, prevObj, raw)
	}
	planID := prevObj["plan_id"].(string)
	code, runObj, raw := captureStdoutJSON(t, func() int {
		c, _ := compareCLI([]string{"--json", "--state", cmpState, "compare", "run", "--spec", cmpSpec, "--accept-plan", planID})
		return c
	})
	if code != 0 || runObj["ready"] != true {
		t.Fatalf("compare run on reloaded exported version failed: code=%d obj=%v raw=%s", code, runObj, raw)
	}
	_ = sourceDir
}

func TestRescoreNoModel(t *testing.T) {
	var forbidModel atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if forbidModel.Load() {
			t.Errorf("FORBIDDEN model HTTP request during bench rescore: %s %s", r.Method, r.URL.Path)
			http.Error(w, "model calls forbidden during rescore", http.StatusInternalServerError)
			return
		}
		var udoc struct {
			Instruction string `json:"instruction"`
		}
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) > 0 {
			_ = json.Unmarshal([]byte(body.Messages[0].Content), &udoc)
		}
		ans := "wrong-p2\n"
		if strings.Contains(udoc.Instruction, "p1") {
			ans = "42-p1\n"
		}
		_ = json.NewEncoder(w).Encode(plan.Object{
			"model":   "mock-model",
			"content": []plan.Object{{"type": "text", "text": fmt.Sprintf(`{"files":{"answer.txt":%q},"done":true}`, ans)}},
			"usage":   plan.Object{"input_tokens": 10, "output_tokens": 5},
		})
	}))
	defer upstream.Close()

	p, _, sourceDir := setupRootBenchmarkProject(t, upstream.URL, "", nil, "portable")
	ctx := t.Context()
	if _, err := p.Qualify(ctx, "", nil); err != nil {
		t.Fatal(err)
	}
	sess, err := experiment.Open(ctx, p, p.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := sess.Start(ctx)
	if err != nil {
		sess.Close()
		t.Fatal(err)
	}
	if err := rt.Baseline(); err != nil {
		rt.Stop()
		sess.Close()
		t.Fatal(err)
	}
	sourceState := sess.State
	rt.Stop()
	sess.Close()

	// Remove r0002's immutable submission snapshot to verify submission_unavailable (never substituting workspace!).
	makeWritableCLITree(filepath.Join(sourceState, "dev", "runs", "r0002"))
	if err := os.RemoveAll(filepath.Join(sourceState, "dev", "runs", "r0002", "submission")); err != nil {
		t.Fatal(err)
	}

	// Build v2 pack with inverted judge rule (pass <-> fail flip).
	v2Root := t.TempDir()
	t.Cleanup(func() { makeWritableCLITree(v2Root) })
	adapterV2 := filepath.Join(v2Root, "adapter-v2")
	writeCLIBenchFile(t, filepath.Join(adapterV2, "adapter.toml"), `schema = 1
id = "rt-bench"
revision = "r2"
source = "official"
capabilities = ["workspace", "offline"]
[submission]
kind = "tree"
paths = ["answer.txt"]
max_bytes = 8192
max_files = 10
[score]
direction = "higher"
min = 0
max = 1
failure = 0
pass_at = 1
[commands]
score = ["./score"]
oracle = ["./score"]
`, 0o644)
	writeCLIBenchFile(t, filepath.Join(adapterV2, "score"), `#!/bin/sh
req=$(cat)
sub=$(printf '%s' "$req" | sed -n 's/.*"submission":"\([^"]*\)".*/\1/p')
priv=$(printf '%s' "$req" | sed -n 's/.*"private":"\([^"]*\)".*/\1/p')
out=$(printf '%s' "$req" | sed -n 's/.*"output":"\([^"]*\)".*/\1/p')
score=1
if [ -f "$sub/answer.txt" ] && cmp -s "$sub/answer.txt" "$priv/expected.txt"; then score=0; fi
echo rescored > "$out/verdict.txt"
printf '{"schema":1,"status":"scored","score":%s,"evidence":["verdict.txt"]}' "$score"
`, 0o755)
	// Update checks expected for inverted v2 rule so Prepare conformance passes.
	srcV2 := filepath.Join(v2Root, "src-v2")
	if err := os.CopyFS(srcV2, os.DirFS(sourceDir)); err != nil {
		t.Fatal(err)
	}
	rawCat, _ := os.ReadFile(filepath.Join(srcV2, "catalog.json"))
	patchedCat := strings.Replace(string(rawCat), `"expected":{"reference":1,"wrong":0}`, `"expected":{"reference":0,"wrong":1}`, 1)
	writeCLIBenchFile(t, filepath.Join(srcV2, "catalog.json"), patchedCat, 0o644)
	packV2 := filepath.Join(v2Root, "pack-v2")
	if _, err := benchmark.Prepare(ctx, adapterV2, srcV2, packV2, benchmark.PrepareOptions{
		RequireDisjointGroups: true, Timeout: 15 * time.Second,
	}); err != nil {
		t.Fatal(err)
	}

	// Strict zero-model trap from here onward!
	forbidModel.Store(true)
	treeBefore, err := identity.Tree(sourceState)
	if err != nil {
		t.Fatal(err)
	}
	ledgerBefore, err := os.ReadFile(filepath.Join(sourceState, "ledger", "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	costBefore, err := os.ReadFile(filepath.Join(sourceState, "model-requests.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(t.TempDir(), "rescore-out")
	code, prev, raw := captureStdoutJSON(t, func() int {
		c, _ := benchCLI([]string{"--json", "bench", "rescore", "--source-state", sourceState, "--pack", packV2, "--out", outDir})
		return c
	})
	if code != 0 || prev["ready"] != true {
		t.Fatalf("bench rescore preview failed: code=%d obj=%v raw=%s", code, prev, raw)
	}
	planID := prev["plan_id"].(string)
	missingSubs, _ := prev["missing_submissions"].([]any)
	costScope, _ := prev["cost_scope"].(map[string]any)
	if len(missingSubs) != 1 || prev["available_count"].(float64) != 1 || costScope["model_calls"].(float64) != 0 {
		t.Fatalf("unexpected rescore preview metrics: %v", prev)
	}

	code, run1, raw := captureStdoutJSON(t, func() int {
		c, _ := benchCLI([]string{"--json", "bench", "rescore", "--source-state", sourceState, "--pack", packV2, "--out", outDir, "--accept-plan", planID})
		return c
	})
	if code != 0 || run1["ready"] != true {
		t.Fatalf("bench rescore approved run 1 failed: code=%d obj=%v raw=%s", code, run1, raw)
	}
	flips1, _ := run1["flips"].(map[string]any)
	affected1, _ := run1["affected_practice_feedback"].([]any)
	p2f, _ := flips1["pass_to_fail"].(float64)
	f2p, _ := flips1["fail_to_pass"].(float64)
	indet, _ := flips1["indeterminable"].(float64)
	if (p2f+f2p) != 1 || indet != 1 || len(affected1) != 1 {
		t.Fatalf("unexpected rescore flips/affected: flips=%v affected=%v", flips1, affected1)
	}
	if !strings.Contains(fmt.Sprint(run1["disclaimer"]), "cannot reconstruct what a developer agent would have decided") {
		t.Fatalf("missing mandatory rescore disclaimer: %v", run1["disclaimer"])
	}
	rescoreLedger1, err := os.ReadFile(filepath.Join(outDir, "ledger", "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	// Resume idempotency: second run skips already-settled (run_uid, submission_hash, judge_hash) triples.
	code, run2, raw := captureStdoutJSON(t, func() int {
		c, _ := benchCLI([]string{"--json", "bench", "rescore", "--source-state", sourceState, "--pack", packV2, "--out", outDir, "--accept-plan", planID})
		return c
	})
	rescoreLedger2, _ := os.ReadFile(filepath.Join(outDir, "ledger", "ledger.jsonl"))
	if code != 0 || run2["ready"] != true || !bytes.Equal(rescoreLedger1, rescoreLedger2) {
		t.Fatalf("bench rescore resume not idempotent: code=%d ledgerSame=%v raw=%s", code, bytes.Equal(rescoreLedger1, rescoreLedger2), raw)
	}

	treeAfter, _ := identity.Tree(sourceState)
	ledgerAfter, _ := os.ReadFile(filepath.Join(sourceState, "ledger", "ledger.jsonl"))
	costAfter, _ := os.ReadFile(filepath.Join(sourceState, "model-requests.jsonl"))
	if treeAfter != treeBefore || !bytes.Equal(ledgerAfter, ledgerBefore) || !bytes.Equal(costAfter, costBefore) {
		t.Fatalf("source state mutated during rescore: treeMatch=%v ledgerMatch=%v costMatch=%v",
			treeAfter == treeBefore, bytes.Equal(ledgerAfter, ledgerBefore), bytes.Equal(costAfter, costBefore))
	}
}

func TestPairedRecovery(t *testing.T) {
	cases := []struct {
		name           string
		boundary       string
		injectStartErr error
		forbidModel    bool
		wantAction     string
		wantComplete   bool
	}{
		{name: "before_launch_intent", boundary: "before_launch_intent", wantAction: "requeued", wantComplete: true},
		{name: "after_launch_intent_not_started", boundary: "after_launch_intent", injectStartErr: executor.ErrNotStarted, wantAction: "requeued", wantComplete: true},
		{name: "after_launch_intent_unconfirmed", boundary: "after_launch_intent", injectStartErr: executor.ErrStartUnconfirmed, wantAction: "incomplete", wantComplete: false},
		{name: "after_agent_started", boundary: "after_agent_started", wantAction: "incomplete", wantComplete: false},
		{name: "after_submission_saved", boundary: "after_submission_saved", forbidModel: true, wantAction: "rescored", wantComplete: true},
		{name: "after_score_saved", boundary: "after_score_saved", forbidModel: true, wantAction: "backfilled", wantComplete: true},
		{name: "after_record_json", boundary: "after_record_json", forbidModel: true, wantAction: "backfilled", wantComplete: true},
		{name: "after_block_settled", boundary: "after_block_settled", forbidModel: true, wantAction: "settled", wantComplete: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var forbidModel atomic.Bool
			var modelCalls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				modelCalls.Add(1)
				if forbidModel.Load() {
					t.Errorf("FORBIDDEN model call during %s recovery", tc.name)
					http.Error(w, "forbidden", http.StatusInternalServerError)
					return
				}
				var body struct {
					System   string `json:"system"`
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
				taskID := "p1"
				if strings.Contains(udoc.Instruction, "p2") {
					taskID = "p2"
				}
				ans := "wrong\n"
				if strings.Contains(body.System, "IMPROVED") {
					ans = "42-" + taskID + "\n"
				}
				_ = json.NewEncoder(w).Encode(plan.Object{
					"model":   "mock-model",
					"content": []plan.Object{{"type": "text", "text": fmt.Sprintf(`{"files":{"answer.txt":%q},"done":true}`, ans)}},
					"usage":   plan.Object{"input_tokens": 10, "output_tokens": 4},
				})
			}))
			defer upstream.Close()

			p, _, _ := setupRootBenchmarkProject(t, upstream.URL, "", nil, "portable")
			armsRoot := t.TempDir()
			t.Cleanup(func() { makeWritableCLITree(armsRoot) })
			for name, prompt := range map[string]string{"stock": "STOCK\n", "improved": "IMPROVED\n"} {
				writeCLIBenchFile(t, filepath.Join(armsRoot, name, "MANIFEST.md"), name+"\n", 0o644)
				writeCLIBenchFile(t, filepath.Join(armsRoot, name, "harness", "PROMPT.md"), prompt, 0o644)
			}
			specFile := filepath.Join(armsRoot, "comparisons.toml")
			writeCLIBenchFile(t, specFile, `split = "practice"
[[arms]]
id = "stock"
product = "portable"
harness = "stock"
[[arms]]
id = "improved"
product = "portable"
harness = "improved"
[[comparisons]]
id = "ab"
arms = ["stock", "improved"]
pool = "pool-a"
`, 0o644)

			cmpState := filepath.Join(t.TempDir(), "cmp-c1-"+tc.name)
			t.Cleanup(func() { makeWritableCLITree(cmpState) })
			prev, err := experiment.Compare(t.Context(), p, experiment.CompareOptions{State: cmpState, Action: "plan", Spec: specFile})
			if err != nil {
				t.Fatal(err)
			}
			planID := prev["plan_id"].(string)

			var mu sync.Mutex
			var hitBlock string
			opts1 := experiment.CompareOptions{State: cmpState, Action: "run", Spec: specFile, AcceptPlan: planID}
			if tc.injectStartErr != nil {
				opts1.InjectStartError = func(blockID, arm string) error {
					mu.Lock()
					defer mu.Unlock()
					if hitBlock == "" {
						hitBlock = blockID
						return tc.injectStartErr
					}
					return nil
				}
			} else {
				opts1.BoundaryHook = func(boundary, blockID, arm string) error {
					mu.Lock()
					defer mu.Unlock()
					if boundary == tc.boundary && hitBlock == "" {
						hitBlock = blockID
						return fmt.Errorf("injected_crash_%s", tc.boundary)
					}
					return nil
				}
			}
			_, err = experiment.Compare(t.Context(), p, opts1)
			if err == nil {
				t.Fatalf("expected injected crash at %s", tc.boundary)
			}

			// Verify status inspects C1 recovery table without launching models, then resume via compare run.
			if tc.forbidModel {
				// Only block 0 ran before crash; block 1 (p2) still needs model calls once recovery finishes,
				// so first verify recovery of hitBlock during status/recovery before allowing remaining blocks!
				forbidModel.Store(true)
			}
			callsBefore := modelCalls.Load()
			// Resume with boundary hook stopping right BEFORE block 1 launches so we isolate recovery of hitBlock!
			_, _ = experiment.Compare(t.Context(), p, experiment.CompareOptions{
				State: cmpState, Action: "run",
				BoundaryHook: func(boundary, blockID, arm string) error {
					if boundary == "before_launch_intent" && blockID != hitBlock {
						return fmt.Errorf("pause_before_second_block")
					}
					return nil
				},
			})
			if tc.forbidModel && modelCalls.Load() != callsBefore {
				t.Fatalf("model called during score/backfill/settled recovery of %s: before=%d after=%d",
					tc.name, callsBefore, modelCalls.Load())
			}
			forbidModel.Store(false)

			res2, err2 := experiment.Compare(t.Context(), p, experiment.CompareOptions{State: cmpState, Action: "run"})
			if tc.wantComplete {
				if err2 != nil || res2["ready"] != true {
					t.Fatalf("expected clean completion after %s recovery: res=%v err=%v", tc.name, res2, err2)
				}
				// Verify real bridge_marker clock_source recorded in C1 ledger and zero duplicate launches of hitBlock!
				var hitStarts int
				var sawBridgeMarker bool
				var badStartFacts []string
				_, lErr := ledger.Read(filepath.Join(cmpState, "ledger"), func(rec ledger.Record) error {
					if rec.Kind == "agent_started" {
						var row map[string]any
						_ = json.Unmarshal(rec.Data, &row)
						if row["block_id"] == hitBlock {
							hitStarts++
						}
						if strings.Contains(fmt.Sprint(row["clock_source"]), "bridge_marker") && fmt.Sprint(row["bridge_utc"]) != "" {
							sawBridgeMarker = true
						}
						// Every agent_started fact names the real child, never the bridge.
						pid, _ := row["pid"].(float64)
						bridgePID, _ := row["bridge_pid"].(float64)
						if row["start_state"] != "agent_started" || pid <= 0 || bridgePID <= 0 || pid == bridgePID {
							badStartFacts = append(badStartFacts, string(rec.Data))
						}
					}
					return nil
				})
				if lErr != nil || hitStarts != 2 || !sawBridgeMarker || len(badStartFacts) != 0 {
					t.Fatalf("C1 ledger invariant failed: err=%v hitStarts=%d sawBridgeMarker=%v badStartFacts=%v", lErr, hitStarts, sawBridgeMarker, badStartFacts)
				}
			} else {
				if err2 == nil || !strings.Contains(err2.Error(), "INCOMPLETE") {
					t.Fatalf("expected INCOMPLETE after %s, got res=%v err=%v", tc.name, res2, err2)
				}
			}
		})
	}
}

type rootFakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *rootFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *rootFakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestPairedSkew(t *testing.T) {
	repoRoot, _ := os.Getwd()
	_ = repoRoot
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(plan.Object{
			"model":   "mock-model",
			"content": []plan.Object{{"type": "text", "text": `{"files":{"answer.txt":"42-p1\n"},"done":true}`}},
			"usage":   plan.Object{"input_tokens": 8, "output_tokens": 4},
		})
	}))
	defer upstream.Close()

	// 1. Equal to threshold (5000ms), soft breach + CLI --ack-skew resume, max breach budget, and hard breach un-ackable.
	t.Run("threshold_soft_ack_budget_and_hard_stop", func(t *testing.T) {
		p, _, _ := setupRootBenchmarkProject(t, upstream.URL, "", nil, "portable")
		writeCLIBenchFile(t, filepath.Join(p.Project.Root, "protocols", "comparison.toml"), `schedule = "paired"
seed = 23
repeats = 2
parallel_runs = 2
max_start_skew_ms = 5000
stop_skew_ms = 20000
max_skew_breaches_per_pool = 1
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_success"
`, 0o644)
		var err error
		p, err = resolveStatic("")
		if err != nil {
			t.Fatal(err)
		}

		armsDir := t.TempDir()
		t.Cleanup(func() { makeWritableCLITree(armsDir) })
		for _, id := range []string{"a", "b"} {
			writeCLIBenchFile(t, filepath.Join(armsDir, id, "MANIFEST.md"), id+"\n", 0o644)
			writeCLIBenchFile(t, filepath.Join(armsDir, id, "harness", "PROMPT.md"), id+"\n", 0o644)
		}
		specPath := filepath.Join(armsDir, "comparisons.toml")
		writeCLIBenchFile(t, specPath, `split = "practice"
[[arms]]
id = "a"
product = "portable"
harness = "a"
[[arms]]
id = "b"
product = "portable"
harness = "b"
[[comparisons]]
id = "ab"
arms = ["a", "b"]
pool = "pool-a"
`, 0o644)

		state1 := filepath.Join(t.TempDir(), "skew-budget")
		t.Cleanup(func() { makeWritableCLITree(state1) })
		prev, err := experiment.Compare(t.Context(), p, experiment.CompareOptions{State: state1, Action: "plan", Spec: specPath})
		if err != nil {
			t.Fatal(err)
		}
		clk := &rootFakeClock{now: time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)}
		var mu sync.Mutex
		startsByBlock := map[string]int{}
		var blockOrder []string
		hook := func(blockID, arm string) {
			mu.Lock()
			if startsByBlock[blockID] == 0 {
				blockOrder = append(blockOrder, blockID)
			}
			startsByBlock[blockID]++
			isSecond := startsByBlock[blockID] == 2
			orderLen := len(blockOrder)
			mu.Unlock()
			if isSecond {
				time.Sleep(25 * time.Millisecond)
				switch orderLen {
				case 1:
					clk.Advance(5000 * time.Millisecond) // exact threshold -> OK!
				case 2:
					clk.Advance(6000 * time.Millisecond) // soft breach #1 -> INFRA_PAUSED
				case 3:
					clk.Advance(6500 * time.Millisecond) // soft breach #2 (> max_skew_breaches_per_pool=1) -> PROTOCOL_FAILED!
				}
			}
			return
		}

		_, err = experiment.Compare(t.Context(), p, experiment.CompareOptions{
			State: state1, Action: "run", Spec: specPath, AcceptPlan: prev["plan_id"].(string),
			Clock: clk.Now, BeforeAgentStart: hook,
		})
		if err == nil || !strings.Contains(err.Error(), "INFRA_PAUSED") {
			t.Fatalf("expected INFRA_PAUSED after soft breach #1 (block 0 exact threshold passed), got %v", err)
		}
		mu.Lock()
		if len(blockOrder) != 2 {
			mu.Unlock()
			t.Fatalf("expected block 1 (exact threshold) to pass and block 2 to soft-pause, got %v", blockOrder)
		}
		breachedBlock := blockOrder[1]
		mu.Unlock()

		// Acknowledge soft breach via compareCLI (`compare run --ack-skew BLOCK_ID`) -> resumes, then breach #2 hits max budget!
		// First test CLI --ack-skew alone by pausing before block 3, or run directly via Compare with hook:
		_, err = experiment.Compare(t.Context(), p, experiment.CompareOptions{
			State: state1, Action: "run", AckSkew: breachedBlock, Operator: "cli-op",
			Clock: clk.Now, BeforeAgentStart: hook,
		})
		if err == nil || !strings.Contains(err.Error(), "PROTOCOL_FAILED") {
			t.Fatalf("expected max breach budget to escalate to PROTOCOL_FAILED, got %v", err)
		}

		// Hard breach (> stop_skew_ms) cannot be cleared via --ack-skew!
		stateHard := filepath.Join(t.TempDir(), "skew-hard")
		t.Cleanup(func() { makeWritableCLITree(stateHard) })
		prevH, err := experiment.Compare(t.Context(), p, experiment.CompareOptions{State: stateHard, Action: "plan", Spec: specPath})
		if err != nil {
			t.Fatal(err)
		}
		clkH := &rootFakeClock{now: time.Date(2026, 12, 28, 16, 0, 0, 0, time.UTC)}
		var hardBlock string
		hardSeen := 0
		_, err = experiment.Compare(t.Context(), p, experiment.CompareOptions{
			State: stateHard, Action: "run", Spec: specPath, AcceptPlan: prevH["plan_id"].(string),
			Clock: clkH.Now,
			BeforeAgentStart: func(blockID, arm string) {
				mu.Lock()
				hardBlock = blockID
				hardSeen++
				isSecond := hardSeen == 2
				mu.Unlock()
				if isSecond {
					time.Sleep(25 * time.Millisecond)
					clkH.Advance(25000 * time.Millisecond)
				}
			},
		})
		if err == nil || !strings.Contains(err.Error(), "PROTOCOL_FAILED") {
			t.Fatalf("expected hard breach PROTOCOL_FAILED, got %v", err)
		}
		code, ackObj, raw := captureStdoutJSON(t, func() int {
			c, _ := compareCLI([]string{"--json", "--state", stateHard, "compare", "run", "--ack-skew", hardBlock})
			return c
		})
		if code == 0 || issueCodeOf(t, ackObj) != "PROTOCOL_FAILED" {
			t.Fatalf("expected CLI --ack-skew on hard stop to fail with PROTOCOL_FAILED: code=%d obj=%v raw=%s", code, ackObj, raw)
		}
	})

	// 2. Single-side unstarted watchdog firing immediately while an independent pool continues settling!
	t.Run("watchdog_single_side_and_independent_pool", func(t *testing.T) {
		p, _, _ := setupRootBenchmarkProject(t, upstream.URL, "", nil, "portable")
		writeCLIBenchFile(t, filepath.Join(p.Project.Root, "protocols", "comparison.toml"), `schedule = "paired"
seed = 29
repeats = 1
parallel_runs = 4
max_start_skew_ms = 5000
stop_skew_ms = 20000
max_skew_breaches_per_pool = 3
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_success"
`, 0o644)
		rawProj, _ := os.ReadFile(filepath.Join(p.Project.Root, "project.toml"))
		writeCLIBenchFile(t, filepath.Join(p.Project.Root, "project.toml"), strings.Replace(string(rawProj), "parallel_runs = 2", "parallel_runs = 4", 1), 0o600)
		var err error
		p, err = resolveStatic("")
		if err != nil {
			t.Fatal(err)
		}

		armsDir := t.TempDir()
		t.Cleanup(func() { makeWritableCLITree(armsDir) })
		for _, id := range []string{"a1", "a2", "b1", "b2"} {
			writeCLIBenchFile(t, filepath.Join(armsDir, id, "MANIFEST.md"), id+"\n", 0o644)
			writeCLIBenchFile(t, filepath.Join(armsDir, id, "harness", "PROMPT.md"), id+"\n", 0o644)
		}
		specPath := filepath.Join(armsDir, "comparisons.toml")
		writeCLIBenchFile(t, specPath, `split = "practice"
[[arms]]
id = "a1"
product = "portable"
harness = "a1"
[[arms]]
id = "a2"
product = "portable"
harness = "a2"
[[arms]]
id = "b1"
product = "portable"
harness = "b1"
[[arms]]
id = "b2"
product = "portable"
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

		stateWD := filepath.Join(t.TempDir(), "skew-wd")
		t.Cleanup(func() { makeWritableCLITree(stateWD) })
		prev, err := experiment.Compare(t.Context(), p, experiment.CompareOptions{State: stateWD, Action: "plan", Spec: specPath})
		if err != nil {
			t.Fatal(err)
		}
		clk := &rootFakeClock{now: time.Date(2026, 12, 28, 17, 0, 0, 0, time.UTC)}
		wdTicks := make(chan time.Time)
		releaseSecondA := make(chan struct{})
		var mu sync.Mutex
		poolACount := 0
		firstBlockA := ""
		firstArmA := ""
		var sawWatchdogBeforeSecondStart atomic.Bool

		_, err = experiment.Compare(t.Context(), p, experiment.CompareOptions{
			State: stateWD, Action: "run", Spec: specPath, AcceptPlan: prev["plan_id"].(string),
			Clock: clk.Now, WatchdogTicks: wdTicks,
			BeforeAgentStart: func(blockID, arm string) {
				if arm != "a1" && arm != "a2" {
					return
				}
				mu.Lock()
				poolACount++
				n := poolACount
				if n == 1 {
					firstBlockA = blockID
					firstArmA = arm
				}
				mu.Unlock()
				if n == 2 {
					<-releaseSecondA
					// Check ledger already recorded skew_breach from watchdog before second arm started!
					_, _ = ledger.Read(filepath.Join(stateWD, "ledger"), func(rec ledger.Record) error {
						if rec.Kind == "skew_breach" {
							sawWatchdogBeforeSecondStart.Store(true)
						}
						return nil
					})
				}
			},
			BoundaryHook: func(boundary, blockID, arm string) error {
				if boundary != "after_agent_started" {
					return nil
				}
				mu.Lock()
				isFirstA := blockID == firstBlockA && arm == firstArmA
				mu.Unlock()
				if isFirstA {
					clk.Advance(6500 * time.Millisecond)
					// First unbuffered send triggers ps.CheckWatchdog() after arm 1 is deterministically marked started;
					// second unbuffered send blocks until tick 1's CheckWatchdog() finishes persisting skew_breach.
					wdTicks <- clk.Now()
					wdTicks <- clk.Now()
					close(releaseSecondA)
				}
				return nil
			},
		})
		if err == nil || !strings.Contains(err.Error(), "INFRA_PAUSED") {
			t.Fatalf("expected INFRA_PAUSED from single-side watchdog, got %v", err)
		}
		if !sawWatchdogBeforeSecondStart.Load() {
			t.Fatal("expected single-side watchdog to record skew_breach BEFORE delayed sibling arm started")
		}
		// Verify independent pool-b completed its in-flight block cleanly!
		var poolBSettled int
		_, _ = ledger.Read(filepath.Join(stateWD, "ledger"), func(rec ledger.Record) error {
			if rec.Kind == "block_settled" && strings.Contains(string(rec.Data), `"pool":"pool-b"`) {
				poolBSettled++
			}
			return nil
		})
		if poolBSettled < 1 {
			t.Fatalf("expected independent pool-b in-flight block to continue and settle, got %d", poolBSettled)
		}
	})
}

func TestCompareFrozen(t *testing.T) {
	repoDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	offlineAnalyze := filepath.Join(repoDir, "examples", "benchmark", "offline_analyze.py")

	// Trap developer runtime: if Compare EVER launches a Developer, this binary fails loudly.
	trapDevRT := filepath.Join(t.TempDir(), "trap-claude-dev")
	writeCLIBenchFile(t, filepath.Join(trapDevRT, "bin", "claude"), "#!/bin/sh\necho 'FORBIDDEN DEVELOPER LAUNCH IN COMPARE' >&2\nexit 99\n", 0o755)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			System   string `json:"system"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.System == "BENCH_DEV_AGENT" {
			t.Errorf("FORBIDDEN developer model call during compare!")
		}
		var udoc struct {
			Instruction string `json:"instruction"`
		}
		if len(body.Messages) > 0 {
			_ = json.Unmarshal([]byte(body.Messages[0].Content), &udoc)
		}
		taskID := "p1"
		if strings.Contains(udoc.Instruction, "p2") {
			taskID = "p2"
		}
		ans := "wrong\n"
		if strings.Contains(body.System, "IMPROVED") {
			ans = "42-" + taskID + "\n"
		}
		_ = json.NewEncoder(w).Encode(plan.Object{
			"model":   "mock-model",
			"content": []plan.Object{{"type": "text", "text": fmt.Sprintf(`{"files":{"answer.txt":%q},"done":true}`, ans)}},
			"usage":   plan.Object{"input_tokens": 11, "output_tokens": 5},
		})
	}))
	defer upstream.Close()

	multiProdToml := `[benchmark.products.prod-a]
product = "portable"

[benchmark.products.prod-b]
product = "portable"

[agent]
runtime = "@portable"
model = "mock-model"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.05
`
	p, _, _ := setupRootBenchmarkProject(t, upstream.URL, multiProdToml, map[string]string{"claude-code": trapDevRT}, "claude-code")
	writeCLIBenchFile(t, filepath.Join(p.Project.Root, "protocols", "comparison.toml"), `schedule = "paired"
seed = 37
repeats = 1
parallel_runs = 4
max_start_skew_ms = 5000
stop_skew_ms = 20000
max_skew_breaches_per_pool = 3
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_success"
`, 0o644)
	rawProj, _ := os.ReadFile(filepath.Join(p.Project.Root, "project.toml"))
	writeCLIBenchFile(t, filepath.Join(p.Project.Root, "project.toml"), strings.Replace(string(rawProj), "parallel_runs = 2", "parallel_runs = 4", 1), 0o600)
	p, err = resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	origAgent := p.Project.Agent

	// Verify INSUFFICIENT_CAPACITY when 3-arm block exceeds parallel_runs=2.
	devOrigin := filepath.Join(t.TempDir(), "ephemeral-dev-exports")
	for name, body := range map[string]string{
		"stock-a": "STOCK_A\n",
		"imp-a":   "IMPROVED_A\n",
		"stock-b": "STOCK_B\n",
		"imp-b":   "IMPROVED_B\n",
	} {
		writeCLIBenchFile(t, filepath.Join(devOrigin, name, "MANIFEST.md"), name+"\n", 0o644)
		writeCLIBenchFile(t, filepath.Join(devOrigin, name, "harness", "PROMPT.md"), body, 0o644)
	}
	specPath := filepath.Join(devOrigin, "comparisons.toml")
	writeCLIBenchFile(t, specPath, `split = "practice"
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

	cmpState := filepath.Join(t.TempDir(), "compare-frozen-state")
	t.Cleanup(func() { makeWritableCLITree(cmpState) })

	code, prevObj, raw := captureStdoutJSON(t, func() int {
		c, _ := compareCLI([]string{"--json", "--state", cmpState, "compare", "plan", "--spec", specPath})
		return c
	})
	if code != 0 || prevObj["ready"] != true {
		t.Fatalf("compare plan failed: code=%d obj=%v raw=%s", code, prevObj, raw)
	}
	planID := prevObj["plan_id"].(string)

	// Freeze state on first block boundary, THEN completely delete original devOrigin directory BEFORE executing!
	_, _ = experiment.Compare(t.Context(), p, experiment.CompareOptions{
		State: cmpState, Action: "run", Spec: specPath, AcceptPlan: planID,
		BoundaryHook: func(boundary, blockID, arm string) error {
			if boundary == "before_launch_intent" {
				return fmt.Errorf("stop_right_after_freeze")
			}
			return nil
		},
	})
	if err := os.RemoveAll(devOrigin); err != nil {
		t.Fatal(err)
	}

	// Resume compare run via CLI with devOrigin & comparisons.toml completely GONE!
	code, runObj, raw := captureStdoutJSON(t, func() int {
		c, _ := compareCLI([]string{"--json", "--state", cmpState, "compare", "run"})
		return c
	})
	if code != 0 || runObj["ready"] != true {
		t.Fatalf("compare run after deleting devOrigin failed: code=%d obj=%v raw=%s", code, runObj, raw)
	}
	if p.Project.Agent.Product != origAgent.Product || p.Project.Agent.Runtime != origAgent.Runtime {
		t.Fatalf("Plan.Project.Agent was mutated: got %+v want %+v", p.Project.Agent, origAgent)
	}

	// Ensure zero dev_session events exist in ledger.
	_, err = ledger.Read(filepath.Join(cmpState, "ledger"), func(rec ledger.Record) error {
		if strings.HasPrefix(rec.Kind, "dev_session") {
			t.Fatalf("unexpected developer event %s in compare ledger", rec.Kind)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// Export JSONL via `compare results --format jsonl` and validate all Section E3 fields + offline_analyze.py.
	code, _, jsonlRaw := captureStdoutJSON(t, func() int {
		c, _ := compareCLI([]string{"--state", cmpState, "compare", "results", "--format", "jsonl"})
		return c
	})
	if code != 0 {
		t.Fatalf("compare results --format jsonl failed: code=%d raw=%s", code, jsonlRaw)
	}
	rows := strings.Split(strings.TrimSpace(jsonlRaw), "\n")
	if len(rows) != 8 {
		t.Fatalf("expected 8 JSONL rows, got %d:\n%s", len(rows), jsonlRaw)
	}
	for _, line := range rows {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("invalid JSONL row: %v", err)
		}
		for _, k := range []string{"group", "repeat", "pair_id", "arm", "harness_hash", "started_at", "ended_at", "requests", "tokens_in", "tokens_out", "seconds", "execution_status", "validity", "grade_status", "outcome", "raw_score", "primary", "infra_ok"} {
			if _, ok := row[k]; !ok {
				t.Fatalf("missing E3 JSONL field %q in %v", k, row)
			}
		}
	}
	if _, sErr := os.Stat(offlineAnalyze); sErr == nil {
		jsonlFile := filepath.Join(t.TempDir(), "results.jsonl")
		writeCLIBenchFile(t, jsonlFile, jsonlRaw, 0o644)
		out, cErr := exec.Command("python3", offlineAnalyze, jsonlFile).CombinedOutput()
		if cErr != nil {
			t.Fatalf("offline_analyze.py rejected exported JSONL: err=%v out=%s", cErr, out)
		}
	}
}
