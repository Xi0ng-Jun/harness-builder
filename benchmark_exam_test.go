package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/examproto"
	"harness-builder/internal/examserver"
	"harness-builder/internal/experiment"
	"harness-builder/internal/identity"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/site"
)

func createOwnerBenchmarkExamFixture(
	t *testing.T, root, upstreamURL string,
	canaries map[string]string, devProduct string, extraProds map[string]string,
) (*plan.Plan, *benchmark.Pack) {
	t.Helper()
	t.Cleanup(func() { makeWritableCLITree(root) })

	adapterDir := filepath.Join(root, "adapters", "exam-bench")
	writeCLIBenchFile(t, filepath.Join(adapterDir, "adapter.toml"), `schema = 1
id = "exam-bench"
revision = "r1"
source = "official"
capabilities = ["workspace", "offline", "replayable"]
[submission]
kind = "tree"
paths = ["answer.txt"]
max_bytes = 8192
max_files = 8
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

	scoreScript := `#!/usr/bin/env python3
import json, os, stat, sys
req = json.load(sys.stdin)
sub = req["submission"]
priv = req["private"]
out = req["output"]
for label, p in [("scratch", os.path.dirname(req["base"])), ("base", req["base"]), ("submission", sub), ("output", out)]:
    mode = stat.S_IMODE(os.lstat(p).st_mode)
    if (mode & 0o077) != 0:
        sys.stderr.write(f"PERM_VIOLATION:{label}:{oct(mode)}\n")
        sys.exit(97)
stderr_note = os.path.join(priv, "stderr_note.txt")
if os.path.isfile(stderr_note):
    sys.stderr.write(open(stderr_note, encoding="utf-8").read() + "\n")
    sys.stderr.flush()
inv_note = os.path.join(priv, "invalid_reason.txt")
exc_note = os.path.join(priv, "exception_note.txt")
exc_err_note = os.path.join(priv, "exception_err_note.txt")
ans_file = os.path.join(sub, "answer.txt")
got = open(ans_file, encoding="utf-8").read().strip() if os.path.isfile(ans_file) else ""
if os.path.isfile(exc_note) and got == "TRIGGER_EXCEPTION":
    msg = open(exc_note, encoding="utf-8").read().strip()
    sys.stderr.write("Traceback: ScorerCrashError: " + msg + "\n")
    sys.stderr.flush()
    sys.stdout.write(msg + "\n")
    sys.stdout.flush()
    sys.exit(2)
if os.path.isfile(exc_err_note) and got == "TRIGGER_PROTOCOL_EXCEPTION":
    msg = open(exc_err_note, encoding="utf-8").read().strip()
    json.dump({"schema": 1, "status": "scored", "score": 0, msg: "boom"}, sys.stdout)
    sys.exit(0)
if os.path.isfile(inv_note) and got == "TRIGGER_INVALID":
    reason = open(inv_note, encoding="utf-8").read().strip()
    json.dump({"schema": 1, "status": "invalid", "reason": reason}, sys.stdout)
    sys.exit(0)
exp = open(os.path.join(priv, "expected.txt"), encoding="utf-8").read().strip()
score = 1.0 if got == exp else 0.0
with open(os.path.join(out, "verdict.txt"), "w", encoding="utf-8") as f:
    f.write("graded\n")
json.dump({"schema": 1, "status": "scored", "score": score, "evidence": ["verdict.txt"]}, sys.stdout)
`
	writeCLIBenchFile(t, filepath.Join(adapterDir, "score"), scoreScript, 0o755)

	srcDir := filepath.Join(root, "dataset-src")
	writeCLIBenchFile(t, filepath.Join(srcDir, "catalog.json"), `{"schema":1,"dataset_id":"exam-bench-set","revision":"v1",
"environments":{"env-a":{"profile":"plain"}},
"tasks":[
{"id":"p1","split":"practice","group":"gp1","public":{"instruction":"tasks/p1/instruction.md","workspace":"tasks/p1/workspace"},"private":"private/p1","environment":"env-a",
 "checks":{"reference":"checks/p1/ref","wrong":"checks/p1/wrong","expected":{"reference":1,"wrong":0}}},
{"id":"p2","split":"practice","group":"gp2","public":{"instruction":"tasks/p2/instruction.md","workspace":"tasks/p2/workspace"},"private":"private/p2","environment":"env-a"},
{"id":"holdout_alpha","split":"reserved","group":"gr1","public":{"instruction":"tasks/holdout_alpha/instruction.md","workspace":"tasks/holdout_alpha/workspace"},"private":"private/holdout_alpha","environment":"env-a"},
{"id":"holdout_beta","split":"reserved","group":"gr2","public":{"instruction":"tasks/holdout_beta/instruction.md","workspace":"tasks/holdout_beta/workspace"},"private":"private/holdout_beta","environment":"env-a"}
]}`, 0o644)

	for _, id := range []string{"p1", "p2", "holdout_alpha", "holdout_beta"} {
		instr := "Solve task " + id + ": write ANS_" + id + " to answer.txt\n"
		wsText := "baseline " + id + "\n"
		expAns := "ANS_" + id + "\n"
		if id == "holdout_alpha" && canaries["input"] != "" {
			instr += "Private holdout prompt note: " + canaries["input"] + "\n"
			wsText += "Workspace holdout token: " + canaries["input"] + "\n"
		}
		if id == "holdout_alpha" && canaries["test"] != "" {
			writeCLIBenchFile(t, filepath.Join(srcDir, "private", id, "private_test_spec.txt"), canaries["test"]+"\n", 0o644)
		}
		if id == "holdout_alpha" && canaries["stderr"] != "" {
			writeCLIBenchFile(t, filepath.Join(srcDir, "private", id, "stderr_note.txt"), canaries["stderr"], 0o644)
		}
		if id == "holdout_alpha" && canaries["exception"] != "" {
			writeCLIBenchFile(t, filepath.Join(srcDir, "private", id, "exception_note.txt"), canaries["exception"], 0o644)
		}
		if id == "holdout_alpha" && canaries["exception_err"] != "" {
			writeCLIBenchFile(t, filepath.Join(srcDir, "private", id, "exception_err_note.txt"), canaries["exception_err"], 0o644)
		}
		if id == "holdout_beta" && canaries["reason"] != "" {
			writeCLIBenchFile(t, filepath.Join(srcDir, "private", id, "invalid_reason.txt"), canaries["reason"], 0o644)
		}
		writeCLIBenchFile(t, filepath.Join(srcDir, "tasks", id, "instruction.md"), instr, 0o644)
		writeCLIBenchFile(t, filepath.Join(srcDir, "tasks", id, "workspace", "README.md"), wsText, 0o644)
		writeCLIBenchFile(t, filepath.Join(srcDir, "private", id, "expected.txt"), expAns, 0o644)
	}
	writeCLIBenchFile(t, filepath.Join(srcDir, "checks", "p1", "ref", "README.md"), "baseline p1\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(srcDir, "checks", "p1", "ref", "answer.txt"), "ANS_p1\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(srcDir, "checks", "p1", "wrong", "README.md"), "baseline p1\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(srcDir, "checks", "p1", "wrong", "answer.txt"), "wrong\n", 0o644)

	packDir := filepath.Join(root, "packs", "v1")
	if err := os.MkdirAll(filepath.Dir(packDir), 0o755); err != nil {
		t.Fatal(err)
	}
	pk, err := benchmark.Prepare(context.Background(), adapterDir, srcDir, packDir, benchmark.PrepareOptions{
		RequireDisjointGroups: true,
		Timeout:               15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}

	writeCLIBenchFile(t, filepath.Join(root, "harness", "PROMPT.md"), "STOCK_EXAM_PROMPT\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(root, "protocols", "comparison.toml"), `schedule = "paired"
seed = 37
repeats = 1
parallel_runs = 2
max_start_skew_ms = 5000
stop_skew_ms = 20000
max_skew_breaches_per_pool = 3
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_success"
`, 0o644)
	if devProduct == "" {
		devProduct = "portable"
	}
	writeCLIBenchFile(t, filepath.Join(root, "project.toml"), fmt.Sprintf(`format = 2
name = "exam-bench-proj"
mode = "benchmark"

[benchmark]
adapter = "adapters/exam-bench"
pack = "packs/v1"
protocol = "protocols/comparison.toml"

[runtime.solver]
backend = "trusted-native"

[runtime.developer]
backend = "trusted-native"

[runtime.verifier]
backend = "trusted-native"

[agent]
runtime = "@portable"
model = "mock-model"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.05

[developer]
product = %q
model = "mock-model"
hours = 0.2
requests = 20

[limits]
parallel_runs = 2
score_seconds = 30
enter_seconds = 30

[limits.run_budget]
requests = 15

[exam]
uses = 3
`, devProduct), 0o600)

	if _, err := site.Prepare(root, site.Options{
		Local: true, Apply: true, Model: "mock-model", ExtraProducts: extraProds,
	}); err != nil {
		t.Fatal(err)
	}
	p, err := resolveOwnerPlan(root, "")
	if err != nil {
		t.Fatal(err)
	}
	return p, pk
}

func TestBenchmarkExamBinding(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:9")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "binding-token")

	ownerRoot := filepath.Join(t.TempDir(), "owner")
	ownerPlan, _ := createOwnerBenchmarkExamFixture(t, ownerRoot, "http://127.0.0.1:9", nil, "portable", nil)
	if _, err := ownerPlan.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	ownerBinding, err := ownerPlan.ExamBinding()
	if err != nil {
		t.Fatal(err)
	}

	storeDir := filepath.Join(t.TempDir(), "store")
	t.Cleanup(func() { makeWritableCLITree(storeDir) })
	store, err := examserver.Init(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := store.AddPack(t.Context(), ownerPlan, "test")
	if err != nil {
		t.Fatalf("AddPack for benchmark project failed: %v", err)
	}
	g, token, err := store.CreateGrant(examserver.GrantOptions{
		Pack: meta.ID, Uses: 2, AllowedUIDs: []int{os.Geteuid()},
	})
	if err != nil {
		t.Fatal(err)
	}
	tokFile := filepath.Join(t.TempDir(), "exam.token")
	writeCLIBenchFile(t, tokFile, token+"\n", 0o600)

	sockDir, err := os.MkdirTemp("", "hbb-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "e.sock")

	srvCtx, stopSrv := context.WithCancel(context.Background())
	defer stopSrv()
	srv := &examserver.Server{
		Store:   store,
		Resolve: func(r string) (*plan.Plan, error) { return resolveOwnerPlan(r, "") },
	}
	srvDone := make(chan error, 1)
	go func() { srvDone <- srv.ServeUnix(srvCtx, sockPath) }()
	for range 100 {
		if _, err := os.Stat(sockPath); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	pubDir := filepath.Join(t.TempDir(), "public-dev")
	t.Cleanup(func() { makeWritableCLITree(pubDir) })
	ownerProj, err := project.Load(ownerRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ExportPublic(ownerProj, examserver.ExportOptions{
		PackID: meta.ID, OutDir: pubDir, Backend: "unix:" + sockPath, GrantID: g.ID, TokenFile: tokFile,
	}); err != nil {
		t.Fatalf("ExportPublic for benchmark project failed: %v", err)
	}
	if _, err := site.Prepare(pubDir, site.Options{Local: true, Apply: true, Model: "mock-model"}); err != nil {
		t.Fatal(err)
	}
	pubPlan, err := resolveOwnerPlan(pubDir, "")
	if err != nil {
		t.Fatalf("resolve exported public benchmark project failed: %v", err)
	}
	pubBinding, err := pubPlan.ExamBinding()
	if err != nil {
		t.Fatal(err)
	}
	if pubBinding["digest"] != ownerBinding["digest"] {
		t.Fatalf("public vs private ExamBinding mismatch:\npub=%v\nown=%v", pubBinding, ownerBinding)
	}

	// Local tampering checks against signed exam descriptor:
	// 1) Initial harness hash tamper
	origHarness, _ := os.ReadFile(filepath.Join(pubDir, "harness", "PROMPT.md"))
	writeCLIBenchFile(t, filepath.Join(pubDir, "harness", "PROMPT.md"), "TAMPERED_INITIAL\n", 0o644)
	if _, err := resolveOwnerPlan(pubDir, ""); err == nil || !strings.Contains(err.Error(), "PLAN_CHANGED") {
		t.Fatalf("expected PLAN_CHANGED when initial harness hash tampered, got %v", err)
	}
	writeCLIBenchFile(t, filepath.Join(pubDir, "harness", "PROMPT.md"), string(origHarness), 0o644)

	// 2) Protocol / repeats tamper
	origProto, _ := os.ReadFile(filepath.Join(pubDir, "protocols", "comparison.toml"))
	writeCLIBenchFile(t, filepath.Join(pubDir, "protocols", "comparison.toml"), strings.Replace(string(origProto), "repeats = 1", "repeats = 3", 1), 0o644)
	writeCLIBenchFile(t, filepath.Join(pubDir, "project.toml"), strings.Replace(mustReadText(t, filepath.Join(pubDir, "project.toml")), "repeats = 1", "repeats = 3", 1), 0o600)
	if _, err := resolveOwnerPlan(pubDir, ""); err == nil || !strings.Contains(err.Error(), "PLAN_CHANGED") {
		t.Fatalf("expected PLAN_CHANGED when repeats/protocol tampered, got %v", err)
	}
	writeCLIBenchFile(t, filepath.Join(pubDir, "protocols", "comparison.toml"), string(origProto), 0o644)
	// Restore project.toml
	rawPubToml := strings.Replace(mustReadText(t, filepath.Join(pubDir, "project.toml")), "repeats = 3", "repeats = 1", 1)
	writeCLIBenchFile(t, filepath.Join(pubDir, "project.toml"), rawPubToml, 0o600)

	// 3) Runtime solver image ID tamper
	tamperedImgToml := strings.Replace(rawPubToml, `[runtime.solver]`, "[runtime.solver]\nimage = \"sha256:deadbeef\"", 1)
	writeCLIBenchFile(t, filepath.Join(pubDir, "project.toml"), tamperedImgToml, 0o600)
	if _, err := resolveOwnerPlan(pubDir, ""); err == nil || !strings.Contains(err.Error(), "PLAN_CHANGED") {
		t.Fatalf("expected PLAN_CHANGED when solver image tampered, got %v", err)
	}
	writeCLIBenchFile(t, filepath.Join(pubDir, "project.toml"), rawPubToml, 0o600)

	// Server-side protocol negotiation & start validation checks over real Unix socket!
	verifyServerBenchmarkValidationTampering(t, sockPath, token, g.ID, meta, pubPlan)
	stopSrv()
	<-srvDone
}

func findMarkerPath(root, marker string) string {
	found := ""
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || found != "" {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if target, lErr := os.Readlink(path); lErr == nil && strings.Contains(target, marker) {
				found = path + " -> " + target
			}
			return nil
		}
		if raw, err := os.ReadFile(path); err == nil && bytes.Contains(raw, []byte(marker)) {
			found = path
		}
		return nil
	})
	return found
}

func mustReadText(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func dialRawExamConn(t *testing.T, sockPath, token, grantID, examProtocol string) (*examproto.Conn, error) {
	t.Helper()
	rw, err := examproto.DialUnix(t.Context(), sockPath)
	if err != nil {
		return nil, err
	}
	conn := examproto.NewConn(rw)
	cn, _ := examproto.NewNonce()
	var hello examproto.HelloOK
	if err := conn.Call(t.Context(), examproto.TypeHello, examproto.HelloRequest{
		ClientNonce:  cn,
		ExamProtocol: examProtocol,
	}, &hello); err != nil {
		conn.Close()
		return nil, err
	}
	mac, err := examproto.ClientMAC(token, cn, hello.ServerNonce)
	if err != nil {
		conn.Close()
		return nil, err
	}
	var auth examproto.AuthOK
	if err := conn.Call(t.Context(), examproto.TypeAuth, examproto.AuthRequest{Grant: grantID, MAC: mac}, &auth); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func verifyServerBenchmarkValidationTampering(t *testing.T, sockPath, token, grantID string, meta examserver.PackMeta, pubPlan *plan.Plan) {
	t.Helper()
	// 1. Explicit protocol negotiation: unsupported version or missing benchmark protocol must be rejected!
	if conn, err := dialRawExamConn(t, sockPath, token, grantID, "benchmark-paired-v999"); err == nil {
		conn.Close()
		t.Fatal("expected server to reject unsupported exam_protocol version")
	}
	if conn, err := dialRawExamConn(t, sockPath, token, grantID, ""); err == nil {
		conn.Close()
		t.Fatal("expected server to reject legacy v1 client (empty exam_protocol) against benchmark pack")
	}

	// Build a valid benchmark StartRequest and test tampering of tasks, comparison groups, schedule, protocol, repeats, and harness hash.
	conn, err := dialRawExamConn(t, sockPath, token, grantID, examproto.ExamProtocolBenchmarkV1)
	if err != nil {
		t.Fatalf("valid benchmark exam_protocol negotiation failed: %v", err)
	}
	defer conn.Close()

	validStart, err := experiment.BuildBenchmarkExamStart(pubPlan, "x0001", "v1", strings.Repeat("a", 64))
	if err != nil {
		t.Fatalf("BuildBenchmarkExamStart failed: %v", err)
	}
	canonTrip := func(v any) map[string]any {
		raw, _ := identity.Canonical(v)
		dec, _ := identity.Decode(raw)
		return dec.(map[string]any)
	}
	makeReq := func(name string, edit func(start, planMap map[string]any)) examproto.StartRequest {
		st := canonTrip(validStart)
		pl := canonTrip(map[string]any{
			"plan_id":       pubPlan.ID,
			"purpose":       "exam",
			"exam_protocol": examproto.ExamProtocolBenchmarkV1,
			"binding":       meta.Binding,
			"pack":          meta.ID,
		})
		edit(st, pl)
		return examproto.StartRequest{Request: "req-tamper-" + name, Plan: canonTrip(pl), Start: canonTrip(st)}
	}

	tamperCases := []struct {
		name string
		edit func(start, planMap map[string]any)
	}{
		{"drop_holdout_task", func(st, _ map[string]any) { st["tasks"] = []any{"E01"} }},
		{"tamper_comparison_group", func(st, _ map[string]any) {
			st["comparisons"] = []any{map[string]any{"id": "rogue", "pool": "exam", "arms": []any{"baseline", "delivered"}}}
		}},
		{"tamper_schedule_order", func(st, _ map[string]any) {
			sched := st["schedule"].([]any)
			b0 := sched[0].(map[string]any)
			b0["ordered_arms"] = []any{"delivered", "delivered"}
		}},
		{"tamper_protocol_seed", func(st, _ map[string]any) {
			pr := st["protocol"].(map[string]any)
			pr["seed"] = 9999
		}},
		{"tamper_repeats", func(st, _ map[string]any) {
			pr := st["protocol"].(map[string]any)
			pr["repeats"] = 5
		}},
		{"tamper_initial_harness_hash", func(st, _ map[string]any) {
			objs := st["objects"].([]any)
			for _, raw := range objs {
				o := raw.(map[string]any)
				if o["name"] == "baseline" {
					o["hash"] = strings.Repeat("f", 64)
				}
			}
		}},
		{"tamper_binding", func(_, pl map[string]any) { pl["binding"] = strings.Repeat("e", 64) }},
	}

	for _, tc := range tamperCases {
		var out examproto.StartOK
		req := makeReq(tc.name, tc.edit)
		if err := conn.Call(t.Context(), examproto.TypeStart, req, &out); err == nil {
			t.Fatalf("server accepted tampered benchmark start %q!", tc.name)
		}
	}
}

func joinCanary(parts ...string) string {
	return strings.Join(parts, "_")
}

func TestBenchmarkExamLeak(t *testing.T) {
	canaries := map[string]string{
		"input":         joinCanary("CANARY", "BENCH", "PRIV", "INPUT", "88a1f0"),
		"test":          joinCanary("CANARY", "BENCH", "PRIV", "TEST", "44b2e9"),
		"stderr":        joinCanary("CANARY", "BENCH", "SCORER", "STDERR", "77c3d8"),
		"reason":        joinCanary("CANARY", "BENCH", "INVALID", "REASON", "22d4c7"),
		"exception":     joinCanary("CANARY", "BENCH", "SCORER", "EXCEPTION", "11e5b6"),
		"exception_err": joinCanary("CANARY", "BENCH", "SCORE", "ERRTEXT", "99f6a5"),
	}
	canaryList := []string{
		canaries["input"], canaries["test"], canaries["stderr"], canaries["reason"],
		canaries["exception"], canaries["exception_err"],
		joinCanary("holdout", "alpha"), joinCanary("holdout", "beta"),
	}

	var modelCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modelCalls.Add(1)
		var body struct {
			System   string `json:"system"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reply := `{}`
		if body.System == "BENCH_DEV_AGENT" {
			var msg struct {
				Turn int `json:"turn"`
				Obs  struct {
					Workspace string `json:"workspace"`
				} `json:"obs"`
			}
			if len(body.Messages) > 0 {
				_ = json.Unmarshal([]byte(body.Messages[0].Content), &msg)
			}
			var action map[string]any
			if msg.Turn == 1 {
				promptText := "IMPROVED_BENCH_SOLVER\n"
				if strings.Contains(msg.Obs.Workspace, "r001") {
					promptText = "IMPROVED_STUDY_R001\n"
				}
				action = map[string]any{
					"steps": []map[string]any{
						{"write": []string{"harness/harness/PROMPT.md", promptText}},
						{"cmd": []string{"hb", "run", "p1"}, "want_code": 0},
						{"cmd": []string{"hb", "deliver"}, "want_code": 0},
					},
					"done": true,
				}
			} else {
				action = map[string]any{"done": true}
			}
			raw, _ := json.Marshal(action)
			reply = string(raw)
		} else {
			var udoc struct {
				Instruction string `json:"instruction"`
			}
			if len(body.Messages) > 0 {
				_ = json.Unmarshal([]byte(body.Messages[0].Content), &udoc)
			}
			taskID := "p1"
			for _, id := range []string{"p2", "holdout_alpha", "holdout_beta"} {
				if strings.Contains(udoc.Instruction, "task "+id) {
					taskID = id
				}
			}
			ans := "wrong\n"
			switch {
			case taskID == "holdout_alpha" && !strings.Contains(body.System, "IMPROVED_"):
				// Baseline triggers non-zero scorer exit (sys.exit(2), InfraError) on holdout_alpha.
				ans = "TRIGGER_EXCEPTION\n"
			case taskID == "holdout_alpha" && strings.Contains(body.System, "IMPROVED_STUDY_R001"):
				// Study arm r001 triggers ADAPTER_PROTOCOL error embedding exception_err canary directly in score_result.error.
				ans = "TRIGGER_PROTOCOL_EXCEPTION\n"
			case taskID == "holdout_beta" && !strings.Contains(body.System, "IMPROVED_"):
				// Baseline triggers invalid reason canary on holdout_beta so invalid reason stripping is exercised live!
				ans = "TRIGGER_INVALID\n"
			case strings.Contains(body.System, "IMPROVED_"):
				ans = "ANS_" + taskID + "\n"
			}
			reply = fmt.Sprintf(`{"files":{"answer.txt":%q},"done":true}`, ans)
		}
		_ = json.NewEncoder(w).Encode(plan.Object{
			"model":   "mock-model",
			"content": []plan.Object{{"type": "text", "text": reply}},
			"usage":   plan.Object{"input_tokens": 10, "output_tokens": 5},
		})
	}))
	defer upstream.Close()

	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_BASE_URL", upstream.URL)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "leak-test-secret")
	t.Setenv("HB_EXAM_SAME_USER_TEST", "")

	devRT := buildMockDrivenClaudeDevRuntime(t)
	extraProds := map[string]string{"claude-code": devRT}

	ownerRoot := filepath.Join(t.TempDir(), "owner-bench")
	createOwnerBenchmarkExamFixture(t, ownerRoot, upstream.URL, canaries, "claude-code", extraProds)

	storeDir := filepath.Join(t.TempDir(), "grader-store")
	t.Cleanup(func() { makeWritableCLITree(storeDir) })
	var cliOutputs []string
	runExamServerJSON := func(args ...string) map[string]any {
		t.Helper()
		code, obj, raw := captureStdoutJSON(t, func() int {
			c, _ := examServerCLI(append([]string{"exam-server"}, args...), "", true)
			return c
		})
		if code != 0 || obj["ready"] != true {
			t.Fatalf("exam-server %v failed: code=%d raw=%s", args, code, raw)
		}
		cliOutputs = append(cliOutputs, raw)
		return obj
	}

	// Owner: qualify -> init -> pack -> grant1 (uses=1 for exam + disconnect resume) + grant2 (uses=1 for study exam) -> export-public
	ownerPlan, err := resolveOwnerPlan(ownerRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ownerPlan.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	runExamServerJSON("init", "--store", storeDir)
	packOut := runExamServerJSON("pack", "--store", storeDir, "--project", ownerRoot)
	packID := packOut["pack"].(string)
	grantOut := runExamServerJSON("grant", "--store", storeDir, "--pack", packID, "--uses", "1", "--uid", strconv.Itoa(os.Geteuid()))
	grantID := grantOut["grant"].(string)
	tokFile := filepath.Join(t.TempDir(), "dev.token")
	writeCLIBenchFile(t, tokFile, grantOut["token"].(string)+"\n", 0o600)

	studyGrantOut := runExamServerJSON("grant", "--store", storeDir, "--pack", packID, "--uses", "1", "--uid", strconv.Itoa(os.Geteuid()))
	studyGrantID := studyGrantOut["grant"].(string)
	studyTokFile := filepath.Join(t.TempDir(), "study.token")
	writeCLIBenchFile(t, studyTokFile, studyGrantOut["token"].(string)+"\n", 0o600)

	sockDir, err := os.MkdirTemp("", "hbl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(sockDir) })
	rig := &examRig{
		t: t, storeDir: storeDir,
		serverSock: filepath.Join(sockDir, "s.sock"),
		proxySock:  filepath.Join(sockDir, "p.sock"),
	}
	rig.startServer()
	t.Cleanup(func() { rig.stopSrv() })
	rig.startProxy(sockDir)

	devDir := filepath.Join(t.TempDir(), "public-dev-bench")
	t.Cleanup(func() { makeWritableCLITree(devDir) })
	runExamServerJSON("export-public", "--store", storeDir, "--pack", packID, "--out", devDir,
		"--backend", "unix:"+rig.proxySock, "--grant", grantID, "--token-file", tokFile)

	studyDevDir := filepath.Join(t.TempDir(), "public-study-bench")
	t.Cleanup(func() { makeWritableCLITree(studyDevDir) })
	runExamServerJSON("export-public", "--store", storeDir, "--pack", packID, "--out", studyDevDir,
		"--backend", "unix:"+rig.proxySock, "--grant", studyGrantID, "--token-file", studyTokFile)

	runBenchmarkLeakDevAndExamFlow(t, rig, storeDir, devDir, studyDevDir, extraProds, canaries, canaryList, &cliOutputs)
}

func runBenchmarkLeakDevAndExamFlow(
	t *testing.T, rig *examRig, storeDir, devDir, studyDevDir string, extraProds map[string]string,
	canaries map[string]string, canaryList []string, cliOutputs *[]string,
) {
	t.Helper()
	t.Chdir(devDir)
	if _, err := site.Prepare(devDir, site.Options{
		Local: true, Apply: true, Model: "mock-model", ExtraProducts: extraProds,
	}); err != nil {
		t.Fatal(err)
	}
	devPlan, err := resolveStatic("")
	if err != nil {
		t.Fatalf("resolveStatic on exported public benchmark project failed: %v", err)
	}
	if _, err := devPlan.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	if err := devPlan.Configure("5m", "2m"); err != nil {
		t.Fatal(err)
	}
	sess, err := experiment.Open(t.Context(), devPlan, devPlan.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := sess.Start(t.Context())
	if err != nil {
		sess.Close()
		t.Fatal(err)
	}
	optRes, err := rt.Optimize()
	rt.Stop()
	expStateDir := sess.State
	sess.Close()
	if err != nil || optRes["reached"] != true {
		t.Fatalf("benchmark optimize failed: %v %v", optRes, err)
	}

	// 1. Same-user exam MUST be refused by default without HB_EXAM_SAME_USER_TEST=1!
	code, prevObj, rawPrev := captureStdoutJSON(t, func() int {
		c, _ := examCLI([]string{"exam", "--experiment", "000001"}, "", true)
		return c
	})
	*cliOutputs = append(*cliOutputs, rawPrev)
	if code != 1 || prevObj["plan_id"] == nil {
		t.Fatalf("exam preview failed: code=%d raw=%s", code, rawPrev)
	}
	examApproval := prevObj["plan_id"].(string)

	t.Setenv("HB_EXAM_SAME_USER_TEST", "")
	code, _, rawRefused := captureStdoutJSON(t, func() int {
		c, _ := examCLI([]string{"exam", "--experiment", "000001", "--accept-plan", examApproval}, "", true)
		return c
	})
	*cliOutputs = append(*cliOutputs, rawRefused)
	if code == 0 || !strings.Contains(rawRefused, "EXAM_NOT_ISOLATED") {
		t.Fatalf("expected EXAM_NOT_ISOLATED on same-user-test without switch, got code=%d raw=%s", code, rawRefused)
	}

	// 2. Disconnect mid-exam after 1 slot event, restart server, and reconnect -> must resume SAME sitting without consuming an extra grant use!
	t.Setenv("HB_EXAM_SAME_USER_TEST", "1")
	rig.drainServer.Store(true)
	rig.cutAfter.Store(1)
	codeCut, _, rawCut := captureStdoutJSON(t, func() int {
		c, _ := examCLI([]string{"exam", "--experiment", "000001", "--accept-plan", examApproval}, "", true)
		return c
	})
	*cliOutputs = append(*cliOutputs, rawCut)
	if codeCut == 0 {
		t.Fatalf("expected cut stream to interrupt exam CLI, got 0: %s", rawCut)
	}
	rig.restartServer()

	codeDone, doneObj, rawDone := captureStdoutJSON(t, func() int {
		c, _ := examCLI([]string{"exam", "--experiment", "000001", "--accept-plan", examApproval}, "", true)
		return c
	})
	*cliOutputs = append(*cliOutputs, rawDone)
	if codeDone != 0 || doneObj["ready"] != true || doneObj["blind"] != false || doneObj["isolation"] != "same-user-test" {
		t.Fatalf("resumed benchmark exam failed or mislabeled blind: code=%d obj=%v raw=%s", codeDone, doneObj, rawDone)
	}

	// Verify grant1 (uses=1) is now exhausted so a second distinct sitting cannot run!
	codeExh, _, rawExh := captureStdoutJSON(t, func() int {
		c, _ := examCLI([]string{"exam", "--experiment", "000001", "--accept-plan", examApproval}, "", true)
		return c
	})
	*cliOutputs = append(*cliOutputs, rawExh)
	if codeExh == 0 || !strings.Contains(rawExh, "USES_EXHAUSTED") {
		t.Fatalf("expected USES_EXHAUSTED on second sitting against 1-use grant, got code=%d raw=%s", codeExh, rawExh)
	}

	// 3. Also run full `study plan -> run -> seal -> exam -> status -> results` on studyDevDir against its dedicated 1-use grant!
	t.Chdir(studyDevDir)
	if _, err := site.Prepare(studyDevDir, site.Options{
		Local: true, Apply: true, Model: "mock-model", ExtraProducts: extraProds,
	}); err != nil {
		t.Fatal(err)
	}
	stDevPlan, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := stDevPlan.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	studyDir := filepath.Join(t.TempDir(), "dev-study")
	t.Cleanup(func() { makeWritableCLITree(studyDir) })
	expSnap := filepath.Join(t.TempDir(), "reviewed-exp")
	writeCLIBenchFile(t, filepath.Join(expSnap, "GUIDE.md"), "Reviewed guide\n", 0o644)
	runStudyJSON := func(args ...string) map[string]any {
		t.Helper()
		c, obj, raw := captureStdoutJSON(t, func() int {
			rc, _ := studyCLI(append([]string{"--state", studyDir, "study"}, args...), "", true)
			return rc
		})
		*cliOutputs = append(*cliOutputs, raw)
		if c != 0 {
			t.Fatalf("study %v failed: code=%d raw=%s", args, c, raw)
		}
		return obj
	}
	stPlan := runStudyJSON("plan", "--pairs", "1", "--experience", expSnap)
	runStudyJSON("run", "--pairs", "1", "--experience", expSnap, "--accept-plan", stPlan["plan_id"].(string))
	stSealed := runStudyJSON("seal")
	stExam := runStudyJSON("exam", "--accept-plan", stSealed["plan_id"].(string))
	if stExam["blind"] != false {
		t.Fatalf("expected study exam blind=false on same-user-test, got %v", stExam)
	}
	runStudyJSON("status")
	stResults := runStudyJSON("results")
	if stResults["paired_report"] == nil {
		t.Fatalf("expected paired_report in benchmark study results, got %v", stResults)
	}

	// 4. Export experiment archive (public & private) and inspect all surfaces for ZERO canary substrings!
	archPubDir := filepath.Join(t.TempDir(), "bench-archive-pub")
	archPrivDir := filepath.Join(t.TempDir(), "bench-archive-priv")
	t.Cleanup(func() {
		makeWritableCLITree(archPubDir)
		makeWritableCLITree(archPrivDir)
	})
	if _, err := experiment.Archive(expStateDir, archPubDir, false); err != nil {
		t.Fatalf("public Archive failed: %v", err)
	}
	if _, err := experiment.Archive(expStateDir, archPrivDir, true); err != nil {
		t.Fatalf("withArtifacts Archive failed: %v", err)
	}

	// Positive controls: ALL canaries MUST exist inside the grader's private store, AND runtime stderr/reason/exception canaries MUST appear in sitting logs!
	for kind, marker := range canaries {
		if !treeHas(t, storeDir, marker) {
			t.Fatalf("positive control failed: %s canary %q was never materialized in grader store!", kind, marker)
		}
	}
	for _, runtimeKind := range []string{"stderr", "reason", "exception", "exception_err"} {
		marker := canaries[runtimeKind]
		if !treeHas(t, filepath.Join(storeDir, "sittings"), marker) && !treeHas(t, filepath.Join(storeDir, "packs"), marker) {
			t.Fatalf("positive control failed: runtime %s canary %q missing!", runtimeKind, marker)
		}
	}
	// Specifically verify sitting run logs recorded the live non-zero scorer crash AND score_result.error canary!
	foundExit2Stderr := false
	foundErrTextInRecord := false
	_ = filepath.WalkDir(storeDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		base := filepath.Base(path)
		if base == "score.stderr" {
			if raw, rErr := os.ReadFile(path); rErr == nil && bytes.Contains(raw, []byte(canaries["exception"])) {
				foundExit2Stderr = true
			}
		}
		if base == "record.json" {
			if raw, rErr := os.ReadFile(path); rErr == nil && bytes.Contains(raw, []byte(canaries["exception_err"])) {
				foundErrTextInRecord = true
			}
		}
		return nil
	})
	if !foundExit2Stderr || !foundErrTextInRecord {
		t.Fatalf("positive control failed: expected live non-zero scorer stderr (%v) and score_result.error canary in record.json (%v)",
			foundExit2Stderr, foundErrTextInRecord)
	}

	// Verify 0700/0600 isolation (zero group/other bits) across the entire grader store (packs, sittings, runs) and experiment runs!
	for _, isolatedRoot := range []string{storeDir, filepath.Join(expStateDir, "dev", "runs")} {
		_ = filepath.WalkDir(isolatedRoot, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.Type()&fs.ModeSymlink != 0 {
				return nil
			}
			info, iErr := d.Info()
			if iErr == nil && info.Mode().Perm()&0o077 != 0 {
				t.Errorf("PERM_VIOLATION: grader/run path %s has group/other bits %04o (want 0700/0600)", path, info.Mode().Perm())
			}
			return nil
		})
	}

	// Negative controls: ZERO canary or raw reserved ID anywhere in public project/pack, developer traces/states, study state, archive, CLI JSON, or signed wire bytes!
	wireDump := string(rig.wireBytes())
	for _, marker := range canaryList {
		for label, dir := range map[string]string{
			"exported public project & pack": devDir,
			"exported study public project":  studyDevDir,
			"study state & traces":           studyDir,
			"public experiment archive":      archPubDir,
			"full dev experiment archive":    archPrivDir,
		} {
			if hit := findMarkerPath(devDir, marker); hit != "" && label == "exported public project & pack" {
				t.Fatalf("LEAK DETECTED: holdout marker %q found inside %s at %s!", marker, label, hit)
			}
			if hit := findMarkerPath(dir, marker); hit != "" {
				t.Fatalf("LEAK DETECTED: holdout marker %q found inside %s at %s!", marker, label, hit)
			}
		}
		if strings.Contains(wireDump, marker) {
			t.Fatalf("LEAK DETECTED: holdout marker %q found in exam-server signed wire responses!", marker)
		}
		for i, out := range *cliOutputs {
			if strings.Contains(out, marker) {
				t.Fatalf("LEAK DETECTED: holdout marker %q found in CLI --json output #%d!", marker, i)
			}
		}
	}
}

func TestBenchmarkSharedDockerRefusesBlind(t *testing.T) {
	// Simulate a shared high-privilege Docker daemon socket accessible to the developer account:
	// when domain is separate-uid on the same machine, shared privileged Docker access MUST refuse blind = true!
	fakeSock := filepath.Join(t.TempDir(), "docker.sock")
	writeCLIBenchFile(t, fakeSock, "", 0o660)
	const devUID, graderUID = 61001, 61002
	if shared, detail := experiment.CheckSharedPrivilegedDockerForTest(examproto.DomainSeparateUID, devUID, graderUID, fakeSock, 0, true); !shared || detail == "" {
		t.Fatalf("expected shared root-owned Docker socket to be flagged as unisolated, got shared=%v detail=%q", shared, detail)
	}
	// Rootless Docker socket owned exclusively by developer's own non-root UID (and not grader's UID) does NOT read grader's 0700 files.
	if shared, _ := experiment.CheckSharedPrivilegedDockerForTest(examproto.DomainSeparateUID, devUID, graderUID, fakeSock, devUID, true); shared {
		t.Fatal("rootless Docker socket owned by developer's own non-root UID should not be flagged as shared rootful daemon")
	}
	if shared, _ := experiment.CheckSharedPrivilegedDockerForTest(examproto.DomainSeparateUID, devUID, graderUID, fakeSock, graderUID, true); !shared {
		t.Fatal("a writable grader-owned Docker socket must block blind grading")
	}
	// Remote machine domain does not share local host filesystem via local Docker socket.
	if shared, _ := experiment.CheckSharedPrivilegedDockerForTest(examproto.DomainRemote, devUID, graderUID, fakeSock, 0, true); shared {
		t.Fatal("remote machine domain should not be flagged for local Docker socket")
	}
}

func benchmarkExamIsolationConfig(t *testing.T) (isolationConfig, error) {
	t.Helper()
	var cfg isolationConfig
	cfg.user = strings.TrimSpace(os.Getenv("HB_TEST_GRADER"))
	if cfg.user == "" {
		cfg.user = strings.TrimSpace(os.Getenv("HB_EXAM_TEST_USER"))
	}
	if cfg.user == "" {
		return cfg, errors.New("UNVERIFIED: HB_TEST_BENCHMARK_EXAM=1 requires HB_TEST_GRADER set to a second Unix account")
	}
	u, err := user.Lookup(cfg.user)
	if err != nil {
		return cfg, fmt.Errorf("UNVERIFIED: HB_TEST_GRADER=%q lookup failed: %w", cfg.user, err)
	}
	if cfg.uid, err = strconv.Atoi(u.Uid); err != nil {
		return cfg, fmt.Errorf("UNVERIFIED: HB_TEST_GRADER=%q invalid uid %q: %w", cfg.user, u.Uid, err)
	}
	if cfg.uid == os.Geteuid() {
		return cfg, fmt.Errorf("UNVERIFIED: HB_TEST_GRADER=%q has developer's own uid %d (not a separate OS identity)", cfg.user, cfg.uid)
	}
	cfg.bin = strings.TrimSpace(os.Getenv("HB_EXAM_TEST_BIN"))
	if cfg.bin == "" {
		binDir, bErr := os.MkdirTemp("/tmp", "hbx-bench-bin-")
		if bErr != nil {
			return cfg, fmt.Errorf("UNVERIFIED: cannot stage hb-host binary: %w", bErr)
		}
		t.Cleanup(func() { os.RemoveAll(binDir) })
		_ = os.Chmod(binDir, 0o755)
		cfg.bin = filepath.Join(binDir, "hb-host")
		buildCmd := exec.Command("go", "build", "-trimpath", "-o", cfg.bin, ".")
		buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			return cfg, fmt.Errorf("UNVERIFIED: failed to build hb-host for grader: %v: %s", err, out)
		}
		_ = os.Chmod(cfg.bin, 0o755)
	}
	if !filepath.IsAbs(cfg.bin) {
		return cfg, fmt.Errorf("UNVERIFIED: HB_EXAM_TEST_BIN=%q must be an absolute path", cfg.bin)
	}
	if info, err := os.Stat(cfg.bin); err != nil || !info.Mode().IsRegular() {
		return cfg, fmt.Errorf("UNVERIFIED: HB_EXAM_TEST_BIN=%q unavailable: %v", cfg.bin, err)
	}
	cfg.runas = strings.Fields(os.Getenv("HB_EXAM_TEST_RUNAS"))
	if len(cfg.runas) == 0 {
		cfg.runas = []string{"sudo", "-n", "-u", cfg.user, "--"}
	}
	out, err := exec.Command(cfg.runas[0], append(cfg.runas[1:], "id", "-u")...).CombinedOutput()
	if err != nil {
		return cfg, fmt.Errorf("UNVERIFIED: cannot execute as grader %s via %q: %v (%s)", cfg.user, strings.Join(cfg.runas, " "), err, strings.TrimSpace(string(out)))
	}
	if got := strings.TrimSpace(string(out)); got != strconv.Itoa(cfg.uid) {
		return cfg, fmt.Errorf("UNVERIFIED: %q ran as uid %s, expected %d", strings.Join(cfg.runas, " "), got, cfg.uid)
	}
	if shared, detail := experiment.DetectSharedPrivilegedDocker(examproto.DomainSeparateUID, cfg.uid); shared {
		return cfg, fmt.Errorf("UNVERIFIED: developer shares a high-privilege Docker daemon (%s) able to read grader private files; blind isolation refused", detail)
	}
	return cfg, nil
}

func TestBenchmarkExamOSIsolationGate(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	runChild := func(extraEnv ...string) (int, string) {
		cmd := exec.Command(os.Args[0], "-test.run", "^TestBenchmarkExamOSIsolation$", "-test.v", "-test.count=1")
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "HB_TEST_BENCHMARK_EXAM=") &&
				!strings.HasPrefix(kv, "HB_TEST_GRADER=") &&
				!strings.HasPrefix(kv, "HB_EXAM_TEST_") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		cmd.Env = append(cmd.Env, extraEnv...)
		out, err := cmd.CombinedOutput()
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return exitErr.ExitCode(), string(out)
		}
		if err != nil {
			t.Fatal(err)
		}
		return 0, string(out)
	}

	if code, out := runChild(); code != 0 || !strings.Contains(out, "--- SKIP: TestBenchmarkExamOSIsolation") {
		t.Fatalf("unset HB_TEST_BENCHMARK_EXAM must skip cleanly: code=%d\n%s", code, out)
	}
	if code, out := runChild("HB_TEST_BENCHMARK_EXAM=1"); code == 0 || !strings.Contains(out, "UNVERIFIED:") {
		t.Fatalf("HB_TEST_BENCHMARK_EXAM=1 without HB_TEST_GRADER must fail non-zero with UNVERIFIED: code=%d\n%s", code, out)
	}
	if code, out := runChild("HB_TEST_BENCHMARK_EXAM=1", "HB_TEST_GRADER="+me.Username); code == 0 || !strings.Contains(out, "UNVERIFIED:") {
		t.Fatalf("HB_TEST_BENCHMARK_EXAM=1 with same UID must fail non-zero with UNVERIFIED: code=%d\n%s", code, out)
	}
}

func TestBenchmarkExamOSIsolation(t *testing.T) {
	if os.Getenv("HB_TEST_BENCHMARK_EXAM") != "1" {
		t.Skip("HB_TEST_BENCHMARK_EXAM not set; benchmark cross-account OS isolation not exercised")
	}
	cfg, err := benchmarkExamIsolationConfig(t)
	if err != nil {
		t.Fatalf("%s", err.Error())
	}
	t.Logf("EVIDENCE benchmark developer uid=%d grader=%s uid=%d", os.Geteuid(), cfg.user, cfg.uid)

	canaries := map[string]string{
		"input":  joinCanary("ISO", "BENCH", "CANARY", "INPUT", "9f1e"),
		"test":   joinCanary("ISO", "BENCH", "CANARY", "TEST", "8c2d"),
		"stderr": joinCanary("ISO", "BENCH", "CANARY", "STDERR", "7b3a"),
		"reason": joinCanary("ISO", "BENCH", "CANARY", "REASON", "6a49"),
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			System   string `json:"system"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reply := `{}`
		if strings.Contains(body.System, "This is the portable file editor.") {
			reply = `{"files":{"harness/PROMPT.md":"IMPROVED_ISO\n"},"reason":"dev"}`
		} else {
			var udoc struct {
				Instruction string `json:"instruction"`
			}
			if len(body.Messages) > 0 {
				_ = json.Unmarshal([]byte(body.Messages[0].Content), &udoc)
			}
			ans := "wrong\n"
			for _, id := range []string{"p1", "p2", "holdout_alpha", "holdout_beta"} {
				if strings.Contains(udoc.Instruction, "task "+id) && strings.Contains(body.System, "IMPROVED_ISO") {
					ans = "ANS_" + id + "\n"
				}
			}
			reply = fmt.Sprintf(`{"files":{"answer.txt":%q},"done":true}`, ans)
		}
		_ = json.NewEncoder(w).Encode(plan.Object{
			"model": "mock-model", "content": []plan.Object{{"type": "text", "text": reply}},
			"usage": plan.Object{"input_tokens": 8, "output_tokens": 4},
		})
	}))
	defer upstream.Close()

	ownerTmp := filepath.Join(t.TempDir(), "owner-stage-src")
	createOwnerBenchmarkExamFixture(t, ownerTmp, upstream.URL, canaries, "portable", nil)

	shared, err := os.MkdirTemp("/tmp", "hbx-biso-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shared) })
	_ = os.Chmod(shared, 0o777)
	staged := filepath.Join(shared, "owner-staged")
	if out, err := exec.Command("cp", "-rL", ownerTmp, staged).CombinedOutput(); err != nil {
		t.Fatalf("stage owner benchmark project: %v %s", err, out)
	}
	_ = exec.Command("chmod", "-R", "a+rX", staged).Run()

	private := strings.TrimSpace(string(cfg.run(t, nil, "", "mktemp", "-d", "/tmp/hbx-bgrader-XXXXXX")))
	t.Cleanup(func() { cfg.cmd(nil, "rm", "-rf", private).Run() })
	cfg.run(t, nil, "", "chmod", "0700", private)
	ownerCopy, store := filepath.Join(private, "owner"), filepath.Join(private, "store")
	cfg.run(t, nil, "", "cp", "-r", staged, ownerCopy)
	os.RemoveAll(staged)

	genv := []string{
		"ANTHROPIC_BASE_URL=" + upstream.URL,
		"ANTHROPIC_AUTH_TOKEN=grader-secret",
		"HB_TRUSTED_NATIVE=1",
		"HOME=" + private,
	}
	cfg.hb(t, genv, ownerCopy, "prepare", "--local", "--apply", "--model", "mock-model")
	cfg.hb(t, genv, ownerCopy, "plan", "--test")
	cfg.hb(t, genv, ownerCopy, "exam-server", "init", "--store", store)
	pack := cfg.hb(t, genv, ownerCopy, "exam-server", "pack", "--store", store, "--project", ownerCopy)["pack"].(string)
	grant := cfg.hb(t, genv, ownerCopy, "exam-server", "grant", "--store", store, "--pack", pack, "--uid", strconv.Itoa(os.Geteuid()), "--uses", "1")
	tokFile := filepath.Join(t.TempDir(), "exam.token")
	writeCLIBenchFile(t, tokFile, grant["token"].(string)+"\n", 0o600)
	sock, exportDir := filepath.Join(shared, "e.sock"), filepath.Join(shared, "export")
	cfg.hb(t, genv, ownerCopy, "exam-server", "export-public", "--store", store, "--pack", pack, "--out", exportDir,
		"--backend", "unix:"+sock, "--grant", grant["grant"].(string), "--token-file", tokFile)
	cfg.run(t, nil, "", "chmod", "-R", "a+rX", exportDir)

	srv := cfg.cmd(genv, "sh", "-c", `cd "$0" && exec "$@"`, ownerCopy, cfg.bin, "exam-server", "serve", "--store", store, "--socket", sock)
	var srvLog bytes.Buffer
	srv.Stdout, srv.Stderr = &srvLog, &srvLog
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = srv.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { _ = srv.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = srv.Process.Kill()
		}
	})
	for i := 0; ; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if i > 100 {
			t.Fatalf("grader benchmark server did not start: %s", srvLog.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	_, err = os.ReadDir(store)
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("developer read of grader store did not fail with EACCES: %v", err)
	}
	_, err = os.ReadFile(filepath.Join(store, "packs", pack, "meta.json"))
	if err == nil || !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("developer read of grader pack meta.json did not fail with EACCES: %v", err)
	}

	devDir := filepath.Join(t.TempDir(), "dev")
	t.Cleanup(func() { makeWritableCLITree(devDir) })
	if out, err := exec.Command("cp", "-r", exportDir, devDir).CombinedOutput(); err != nil {
		t.Fatalf("copy export: %v %s", err, out)
	}
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_BASE_URL", upstream.URL)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "dev-secret")
	t.Setenv("HB_EXAM_SAME_USER_TEST", "")
	t.Chdir(devDir)
	if _, err := site.Prepare(devDir, site.Options{Local: true, Apply: true, Model: "mock-model"}); err != nil {
		t.Fatal(err)
	}
	devPlan, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := devPlan.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	if err := devPlan.Configure("5m", "2m"); err != nil {
		t.Fatal(err)
	}
	s, err := experiment.Open(t.Context(), devPlan, devPlan.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := s.Start(t.Context())
	if err != nil {
		s.Close()
		t.Fatal(err)
	}
	outOpt, err := rt.Optimize()
	rt.Stop()
	s.Close()
	if err != nil || outOpt["reached"] != true {
		t.Fatalf("optimize failed: %v %v", outOpt, err)
	}

	es, err := experiment.OpenForExam(devPlan, "000001")
	if err != nil {
		t.Fatal(err)
	}
	defer es.Close()
	final, err := es.RunExam(t.Context(), nil, false)
	if err != nil {
		t.Fatalf("cross-account benchmark RunExam failed: %v", err)
	}
	if es.ExamIsolation() != examproto.DomainSeparateUID || final["paired_report"] == nil {
		t.Fatalf("expected separate-uid benchmark blind exam with paired_report, got iso=%q final=%v", es.ExamIsolation(), final)
	}
	for _, c := range canaries {
		if treeHas(t, devDir, c) {
			t.Fatalf("holdout canary %q leaked to developer directory", c)
		}
	}
}

func TestCompareCLISealedStudyReplaySplit(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			System   string `json:"system"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reply := `{}`
		if body.System == "BENCH_DEV_AGENT" {
			var msg struct {
				Turn int `json:"turn"`
			}
			if len(body.Messages) > 0 {
				_ = json.Unmarshal([]byte(body.Messages[0].Content), &msg)
			}
			var action map[string]any
			if msg.Turn == 1 {
				action = map[string]any{
					"steps": []map[string]any{
						{"write": []string{"harness/harness/PROMPT.md", "REPLAY_SOLVER\n"}},
						{"cmd": []string{"hb", "run", "p1"}, "want_code": 0},
						{"cmd": []string{"hb", "deliver"}, "want_code": 0},
					},
					"done": true,
				}
			} else {
				action = map[string]any{"done": true}
			}
			raw, _ := json.Marshal(action)
			reply = string(raw)
		} else {
			var udoc struct {
				Instruction string `json:"instruction"`
			}
			if len(body.Messages) > 0 {
				_ = json.Unmarshal([]byte(body.Messages[0].Content), &udoc)
			}
			taskID := "p1"
			for _, id := range []string{"p2", "holdout_alpha", "holdout_beta"} {
				if strings.Contains(udoc.Instruction, "task "+id) {
					taskID = id
				}
			}
			reply = fmt.Sprintf(`{"files":{"answer.txt":%q},"done":true}`, "ANS_"+taskID+"\n")
		}
		_ = json.NewEncoder(w).Encode(plan.Object{
			"model":   "mock-model",
			"content": []plan.Object{{"type": "text", "text": reply}},
			"usage":   plan.Object{"input_tokens": 8, "output_tokens": 4},
		})
	}))
	defer upstream.Close()

	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_BASE_URL", upstream.URL)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "compare-cli-replay")

	devRT := buildMockDrivenClaudeDevRuntime(t)
	root := filepath.Join(t.TempDir(), "owner-replay-cli")
	ownerPlan, ownerPack := createOwnerBenchmarkExamFixture(t, root, upstream.URL, nil, "claude-code", map[string]string{"claude-code": devRT})
	if _, err := ownerPlan.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}

	t.Chdir(root)
	studyDir := filepath.Join(t.TempDir(), "sealed-study-cli")
	t.Cleanup(func() { makeWritableCLITree(studyDir) })
	expDir := filepath.Join(t.TempDir(), "exp-cli")
	writeCLIBenchFile(t, filepath.Join(expDir, "GUIDE.md"), "Replay guide\n", 0o644)

	runStudy := func(args ...string) map[string]any {
		t.Helper()
		c, obj, raw := captureStdoutJSON(t, func() int {
			rc, _ := studyCLI(append([]string{"--state", studyDir, "study"}, args...), "", true)
			return rc
		})
		if c != 0 {
			t.Fatalf("study %v failed: code=%d raw=%s", args, c, raw)
		}
		return obj
	}
	stProp := runStudy("plan", "--pairs", "1", "--experience", expDir)
	runStudy("run", "--pairs", "1", "--experience", expDir, "--accept-plan", stProp["plan_id"].(string))
	runStudy("seal")

	// Derive a ScopeReplay pack containing ONLY historical reserved tasks (0 practice tasks!).
	replayPackDir := filepath.Join(root, "packs", "replay-v1")
	if _, err := benchmark.DeriveReplayPack(ownerPack, replayPackDir, benchmark.ReplayOptions{
		Tasks: []string{"holdout_alpha", "holdout_beta"}, Purpose: "cli_replay_audit",
	}); err != nil {
		t.Fatal(err)
	}
	rawToml := mustReadText(t, filepath.Join(root, "project.toml"))
	writeCLIBenchFile(t, filepath.Join(root, "project.toml"),
		strings.Replace(rawToml, `pack = "packs/v1"`, `pack = "packs/replay-v1"`, 1), 0o600)

	// 1. `hb-host compare plan --spec <sealed-study>` WITHOUT --split on a ScopeReplay pack must auto-select "replay".
	cmpAuto := filepath.Join(t.TempDir(), "cmp-cli-auto")
	t.Cleanup(func() { makeWritableCLITree(cmpAuto) })
	codeAuto, objAuto, rawAuto := captureStdoutJSON(t, func() int {
		c, _ := compareCLI([]string{"--json", "--state", cmpAuto, "compare", "plan", "--spec", studyDir})
		return c
	})
	if codeAuto != 0 || objAuto["split"] != "replay" || objAuto["blind"] != false || objAuto["previously_used"] != true {
		t.Fatalf("compare plan without --split on ScopeReplay pack failed: code=%d raw=%s", codeAuto, rawAuto)
	}

	// 2. `hb-host compare plan --spec <sealed-study> --split replay` must accept --split and propagate it into next_command.
	cmpExp := filepath.Join(t.TempDir(), "cmp-cli-explicit")
	t.Cleanup(func() { makeWritableCLITree(cmpExp) })
	codeExp, objExp, rawExp := captureStdoutJSON(t, func() int {
		c, _ := compareCLI([]string{"--json", "--state", cmpExp, "compare", "plan", "--spec", studyDir, "--split", "replay"})
		return c
	})
	if codeExp != 0 || objExp["ready"] != true || objExp["blind"] != false || objExp["previously_used"] != true {
		t.Fatalf("compare plan --split replay failed: code=%d raw=%s", codeExp, rawExp)
	}
	rawNext, _ := objExp["next_command"].([]any)
	nextArgs := make([]string, 0, len(rawNext))
	hasSplitFlag := false
	for i, item := range rawNext {
		s := fmt.Sprint(item)
		nextArgs = append(nextArgs, s)
		if s == "--split" && i+1 < len(rawNext) && fmt.Sprint(rawNext[i+1]) == "replay" {
			hasSplitFlag = true
		}
	}
	if !hasSplitFlag || len(nextArgs) < 2 {
		t.Fatalf("expected next_command to preserve --split replay, got %v", nextArgs)
	}
	// Run the exact next_command produced by preview!
	codeRun, objRun, rawRun := captureStdoutJSON(t, func() int {
		c, _ := compareCLI(append([]string{"--json"}, nextArgs[1:]...))
		return c
	})
	if codeRun != 0 || objRun["ready"] != true {
		t.Fatalf("compare run from next_command failed: code=%d raw=%s", codeRun, rawRun)
	}

	// 3. `--split reserved` via CLI must be refused with RESERVED_FORBIDDEN!
	cmpRes := filepath.Join(t.TempDir(), "cmp-cli-reserved")
	codeRes, _, rawRes := captureStdoutJSON(t, func() int {
		c, _ := compareCLI([]string{"--json", "--state", cmpRes, "compare", "plan", "--spec", studyDir, "--split", "reserved"})
		return c
	})
	if codeRes == 0 || !strings.Contains(rawRes, "RESERVED_FORBIDDEN") {
		t.Fatalf("expected RESERVED_FORBIDDEN for --split reserved, got code=%d raw=%s", codeRes, rawRes)
	}
}
