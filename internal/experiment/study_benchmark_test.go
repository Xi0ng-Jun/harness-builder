package experiment

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/site"
)

func writeBenchStudyFile(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func makeWritableBenchStudyTree(root string) {
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type()&os.ModeSymlink == 0 {
			if info, iErr := d.Info(); iErr == nil {
				_ = os.Chmod(path, info.Mode().Perm()|0o700)
			}
		}
		return nil
	})
}

func buildBenchStudyMethod(name string) (Object, error) {
	templates := Object{
		"brief.md": "Benchmark study brief for {practice} in {workspace} materials={materials}",
	}
	if name != "default" {
		templates["progress.md"] = "# Progress\n"
		templates["engineering.md"] = "# Engineering\n"
		templates["researcher.md"] = "# Researcher\n"
	}
	doc := Object{
		"name":      name,
		"protocol":  "v1",
		"templates": templates,
	}
	mid, err := identity.Digest(doc)
	if err != nil {
		return nil, err
	}
	doc["method_id"] = mid
	return doc, nil
}

func createBenchStudyPack(t *testing.T, root, datasetID, answerPrefix string) *benchmark.Pack {
	t.Helper()
	adapterDir := filepath.Join(root, "adapters", datasetID)
	writeBenchStudyFile(t, filepath.Join(adapterDir, "adapter.toml"), fmt.Sprintf(`schema = 1
id = %q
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
`, datasetID), 0o644)

	scoreScript := "#!/bin/sh\n" +
		"req=$(cat)\n" +
		"sub=$(printf '%s' \"$req\" | sed -n 's/.*\"submission\":\"\\([^\"]*\\)\".*/\\1/p')\n" +
		"priv=$(printf '%s' \"$req\" | sed -n 's/.*\"private\":\"\\([^\"]*\\)\".*/\\1/p')\n" +
		"out=$(printf '%s' \"$req\" | sed -n 's/.*\"output\":\"\\([^\"]*\\)\".*/\\1/p')\n" +
		"score=0\n" +
		"if [ -f \"$sub/answer.txt\" ] && cmp -s \"$sub/answer.txt\" \"$priv/expected.txt\"; then score=1; fi\n" +
		"echo ok > \"$out/verdict.txt\"\n" +
		"printf '{\"schema\":1,\"status\":\"scored\",\"score\":%s,\"evidence\":[\"verdict.txt\"]}' \"$score\"\n"
	writeBenchStudyFile(t, filepath.Join(adapterDir, "score"), scoreScript, 0o755)

	srcDir := filepath.Join(root, "src-"+datasetID)
	writeBenchStudyFile(t, filepath.Join(srcDir, "catalog.json"), fmt.Sprintf(`{"schema":1,"dataset_id":%q,"revision":"v1",
"environments":{"env-a":{"profile":"plain"}},
"tasks":[
{"id":"p1","split":"practice","group":"g1","public":{"instruction":"tasks/p1/instruction.md","workspace":"tasks/p1/workspace"},"private":"private/p1","environment":"env-a",
 "checks":{"reference":"checks/p1/ref","wrong":"checks/p1/wrong","expected":{"reference":1,"wrong":0}}},
{"id":"p2","split":"practice","group":"g2","public":{"instruction":"tasks/p2/instruction.md","workspace":"tasks/p2/workspace"},"private":"private/p2","environment":"env-a"},
{"id":"r1","split":"reserved","group":"g3","public":{"instruction":"tasks/r1/instruction.md","workspace":"tasks/r1/workspace"},"private":"private/r1","environment":"env-a"},
{"id":"r2","split":"reserved","group":"g4","public":{"instruction":"tasks/r2/instruction.md","workspace":"tasks/r2/workspace"},"private":"private/r2","environment":"env-a"}
]}`, datasetID), 0o644)

	for _, id := range []string{"p1", "p2", "r1", "r2"} {
		ans := answerPrefix + "-" + id + "-SECRET_ANS"
		writeBenchStudyFile(t, filepath.Join(srcDir, "tasks", id, "instruction.md"), "Solve "+datasetID+" task "+id+"\n", 0o644)
		writeBenchStudyFile(t, filepath.Join(srcDir, "tasks", id, "workspace", "README.md"), "workspace "+id+"\n", 0o644)
		writeBenchStudyFile(t, filepath.Join(srcDir, "private", id, "expected.txt"), ans+"\n", 0o644)
	}
	writeBenchStudyFile(t, filepath.Join(srcDir, "checks", "p1", "ref", "README.md"), "workspace p1\n", 0o644)
	writeBenchStudyFile(t, filepath.Join(srcDir, "checks", "p1", "ref", "answer.txt"), answerPrefix+"-p1-SECRET_ANS\n", 0o644)
	writeBenchStudyFile(t, filepath.Join(srcDir, "checks", "p1", "wrong", "README.md"), "workspace p1\n", 0o644)
	writeBenchStudyFile(t, filepath.Join(srcDir, "checks", "p1", "wrong", "answer.txt"), "wrong\n", 0o644)

	packDir := filepath.Join(root, "packs", datasetID)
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
	return pk
}

func setupBenchStudyProject(t *testing.T, root, datasetID, answerPrefix, upstreamURL, devProduct string, extraProducts map[string]string, runtimeBackends map[string]string) (*plan.Plan, *benchmark.Pack) {
	t.Helper()
	t.Cleanup(func() { makeWritableBenchStudyTree(root) })

	pk := createBenchStudyPack(t, root, datasetID, answerPrefix)
	writeBenchStudyFile(t, filepath.Join(root, "harness", "PROMPT.md"), "STOCK_PROMPT\n", 0o644)
	writeBenchStudyFile(t, filepath.Join(root, "protocols", "comparison.toml"), `schedule = "paired"
seed = 29
repeats = 1
parallel_runs = 2
max_start_skew_ms = 5000
stop_skew_ms = 20000
max_skew_breaches_per_pool = 3
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_success"
`, 0o644)

	roleToml := func(role string) string {
		b := "trusted-native"
		if v := runtimeBackends[role]; v != "" {
			b = v
		}
		if b == "docker" {
			return fmt.Sprintf("[runtime.%s]\nbackend = %q\nimage_ref = \"local/mock-%s:locked\"\nimage_id = %q\nnetwork = \"none\"\n",
				role, b, role, "sha256:"+strings.Repeat("a", 64))
		}
		return fmt.Sprintf("[runtime.%s]\nbackend = %q\n", role, b)
	}
	if devProduct == "" {
		devProduct = "portable"
	}
	projToml := fmt.Sprintf(`format = 2
name = %q
mode = "benchmark"

[benchmark]
adapter = %q
pack = %q
protocol = "protocols/comparison.toml"

%s
%s
%s
[agent]
runtime = "@portable"
model = "mock-model"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.05

[developer]
product = %q
model = "mock-model"
hours = 0.2
requests = 4

[limits]
parallel_runs = 2
score_seconds = 30
enter_seconds = 30

[limits.run_budget]
requests = 15
`, datasetID+"-proj", "adapters/"+datasetID, "packs/"+datasetID,
		roleToml("solver"), roleToml("developer"), roleToml("verifier"), devProduct)
	writeBenchStudyFile(t, filepath.Join(root, "project.toml"), projToml, 0o600)

	if _, err := site.Prepare(root, site.Options{
		Local:         true,
		Apply:         true,
		Model:         "mock-model",
		ExtraProducts: extraProducts,
	}); err != nil {
		t.Fatal(err)
	}
	method, err := buildBenchStudyMethod("default")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := project.Load(root, "")
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.ResolveDraft(proj, method)
	if err != nil {
		t.Fatal(err)
	}
	return p, pk
}

func buildBenchStudyDevRuntime(t *testing.T) string {
	t.Helper()
	rtDir := filepath.Join(t.TempDir(), "bench-study-claude")
	script := `#!/usr/bin/env python3
import json, os, subprocess, sys, urllib.request

base_url = os.environ["ANTHROPIC_BASE_URL"].rstrip("/") + "/v1/messages"
api_key = os.environ["ANTHROPIC_API_KEY"]
model = os.environ["HB_MODEL"]
ws = os.environ["HB_WORKSPACE"]
mat_dir = os.environ.get("HB_MATERIALS", "")

mat_files = []
mat_texts = {}
if mat_dir and os.path.isdir(mat_dir):
    for r, _, files in os.walk(mat_dir):
        for fn in sorted(files):
            fp = os.path.join(r, fn)
            rel = os.path.relpath(fp, mat_dir)
            mat_files.append(rel)
            try:
                mat_texts[rel] = open(fp, encoding="utf-8").read()
            except Exception:
                pass

payload = json.dumps({
    "model": model,
    "max_tokens": 1024,
    "system": "BENCH_STUDY_DEV",
    "messages": [{"role": "user", "content": json.dumps({
        "workspace": ws,
        "materials_dir": mat_dir,
        "material_files": mat_files,
        "material_texts": mat_texts,
        "home": os.environ.get("HOME", ""),
    })}],
}).encode()
req = urllib.request.Request(base_url, data=payload, headers={
    "Content-Type": "application/json",
    "X-Api-Key": api_key,
    "Anthropic-Version": "2023-06-01",
})
with urllib.request.urlopen(req, timeout=60) as resp:
    reply_doc = json.loads(resp.read().decode())
action = json.loads(reply_doc["content"][0]["text"])
if "prompt" in action:
    dst = os.path.join(ws, "harness", "harness", "PROMPT.md")
    os.makedirs(os.path.dirname(dst), exist_ok=True)
    with open(dst, "w", encoding="utf-8") as f:
        f.write(action["prompt"])
if action.get("trial_task"):
    p = subprocess.run(["hb", "run", action["trial_task"]], capture_output=True, text=True)
    if p.returncode != 0:
        sys.stderr.write(f"hb run failed: {p.stdout} {p.stderr}\n")
        sys.exit(1)
if action.get("deliver"):
    p = subprocess.run(["hb", "deliver"], capture_output=True, text=True)
    if p.returncode != 0:
        sys.stderr.write(f"hb deliver failed: {p.stdout} {p.stderr}\n")
        sys.exit(1)
`
	writeBenchStudyFile(t, filepath.Join(rtDir, "bin", "claude"), script, 0o755)
	return rtDir
}

func TestBenchmarkStudyTrustPolicy(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:9")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "test-token")

	// 1. trusted-native / official-runner roles MUST fail closed without HB_TRUSTED_NATIVE=1.
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	nativeRoot := filepath.Join(t.TempDir(), "native-proj")
	pNative, _ := setupBenchStudyProject(t, nativeRoot, "trust-native", "ANS", "http://127.0.0.1:9", "portable", nil, map[string]string{
		"solver": "docker", "developer": "docker", "verifier": "official-runner",
	})
	if _, err := pNative.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	studyDir1 := filepath.Join(t.TempDir(), "study-native")
	prop1, err := Study(t.Context(), pNative, StudyOptions{Root: studyDir1, Action: "plan", Pairs: 1, Method: buildBenchStudyMethod})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HB_TRUSTED_NATIVE", "")
	_, err = Study(t.Context(), pNative, StudyOptions{
		Root: studyDir1, Action: "run", Pairs: 1, Accept: prop1["plan_id"].(string), Method: buildBenchStudyMethod,
	})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "hb_trusted_native=1") {
		t.Fatalf("expected official-runner role to fail closed without HB_TRUSTED_NATIVE=1, got %v", err)
	}

	// 2. Pure-Docker benchmark project MUST NOT fail on HB_TRUSTED_NATIVE=1 gate in Study!
	// (We pre-qualify with native verifier or mock qualification report, or check pure-docker study run fails later on docker image inspect, NOT HB_TRUSTED_NATIVE=1.)
	dockerRoot := filepath.Join(t.TempDir(), "docker-proj")
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	pPre, _ := setupBenchStudyProject(t, dockerRoot, "trust-docker", "ANS", "http://127.0.0.1:9", "portable", nil, nil)
	if _, err := pPre.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	// Switch all 3 roles to docker and copy qualification task-check binding? No, re-resolve pure docker with fake docker CLI on PATH!
	fakeBin := t.TempDir()
	writeBenchStudyFile(t, filepath.Join(fakeBin, "docker"), "#!/bin/sh\nif [ \"$1\" = \"image\" ] && [ \"$2\" = \"inspect\" ]; then echo sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa; exit 0; fi\nexit 1\n", 0o755)
	t.Setenv("PATH", fakeBin+":"+os.Getenv("PATH"))
	t.Setenv("HB_TRUSTED_NATIVE", "")

	pureRoot := filepath.Join(t.TempDir(), "pure-docker")
	pDocker, _ := setupBenchStudyProject(t, pureRoot, "pure-docker", "ANS", "http://127.0.0.1:9", "portable", nil, map[string]string{
		"solver": "docker", "developer": "docker", "verifier": "docker",
	})
	// Fake docker CLI fails at `docker create` during qualify or study freeze/run, never on HB_TRUSTED_NATIVE=1.
	_, qErr := pDocker.Qualify(t.Context(), "", nil)
	if qErr != nil && strings.Contains(strings.ToLower(qErr.Error()), "hb_trusted_native") {
		t.Fatalf("pure-docker qualify falsely required HB_TRUSTED_NATIVE=1: %v", qErr)
	}
	if pDocker.Project.RequiresTrustedNative() {
		t.Fatal("pure-docker project reported RequiresTrustedNative() == true")
	}
}

type devRoundObs struct {
	Workspace     string
	MaterialsDir  string
	MaterialFiles []string
	HasExperience bool
	Home          string
}

func TestBenchmarkTransfer(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "bench-transfer-token")

	var obsMu sync.Mutex
	var devObs []devRoundObs
	roundByWS := map[string]int{}

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			System   string `json:"system"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reply := `{}`
		if body.System == "BENCH_STUDY_DEV" {
			var payload struct {
				Workspace     string            `json:"workspace"`
				MaterialsDir  string            `json:"materials_dir"`
				MaterialFiles []string          `json:"material_files"`
				MaterialTexts map[string]string `json:"material_texts"`
				Home          string            `json:"home"`
			}
			if len(body.Messages) > 0 {
				_ = json.Unmarshal([]byte(body.Messages[0].Content), &payload)
			}
			hasExp := false
			for rel, txt := range payload.MaterialTexts {
				if strings.Contains(rel, "experience") && strings.Contains(txt, "REVIEWED_TRANSFER_STRATEGY") {
					hasExp = true
				}
			}
			obsMu.Lock()
			idx, seen := roundByWS[payload.Workspace]
			if !seen {
				idx = len(roundByWS) + 1
				roundByWS[payload.Workspace] = idx
				devObs = append(devObs, devRoundObs{
					Workspace:     payload.Workspace,
					MaterialsDir:  payload.MaterialsDir,
					MaterialFiles: payload.MaterialFiles,
					HasExperience: hasExp,
					Home:          payload.Home,
				})
			}
			obsMu.Unlock()

			// 4 rounds across 2 pairs:
			// Pair 1: r001 (fresh) -> delivers; r002 (inherited) -> delivers
			// Pair 2: r003 (inherited) -> delivers; r004 (fresh) -> deliberately UNDELIVERED!
			deliver := idx != 4
			if !deliver {
				act := map[string]any{"deliver": false}
				raw, _ := json.Marshal(act)
				reply = string(raw)
			} else {
				prompt := "SOLVE_FRESH_MODE\n"
				if hasExp {
					prompt = "SOLVE_INHERITED_MODE\n"
				}
				act := map[string]any{"prompt": prompt, "trial_task": "p1", "deliver": true}
				raw, _ := json.Marshal(act)
				reply = string(raw)
			}
		} else {
			var udoc struct {
				Instruction string `json:"instruction"`
			}
			if len(body.Messages) > 0 {
				_ = json.Unmarshal([]byte(body.Messages[0].Content), &udoc)
			}
			taskID := "p1"
			for _, id := range []string{"p2", "r1", "r2"} {
				if strings.Contains(udoc.Instruction, "task "+id) {
					taskID = id
				}
			}
			ans := "wrong\n"
			if strings.Contains(body.System, "SOLVE_INHERITED_MODE") {
				ans = "TGT-" + taskID + "-SECRET_ANS\n"
			} else if strings.Contains(body.System, "SOLVE_FRESH_MODE") && taskID == "p1" {
				ans = "TGT-p1-SECRET_ANS\n"
			}
			reply = fmt.Sprintf(`{"files":{"answer.txt":%q},"done":true}`, ans)
		}
		_ = json.NewEncoder(w).Encode(Object{
			"model":   "mock-model",
			"content": []Object{{"type": "text", "text": reply}},
			"usage":   Object{"input_tokens": 12, "output_tokens": 6},
		})
	}))
	defer upstream.Close()
	t.Setenv("ANTHROPIC_BASE_URL", upstream.URL)

	devRT := buildBenchStudyDevRuntime(t)
	extraProds := map[string]string{"claude-code": devRT}

	// 1. Source project on dataset "src-pack" produces recorded + reviewed experience.
	srcRoot := filepath.Join(t.TempDir(), "source-project")
	pSrc, srcPack := setupBenchStudyProject(t, srcRoot, "src-pack", "SRC", upstream.URL, "claude-code", extraProds, nil)
	if _, err := pSrc.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	if err := pSrc.Configure("10m", "5m"); err != nil {
		t.Fatal(err)
	}
	srcExpState, err := Open(t.Context(), pSrc, pSrc.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	expMeta := exportSnapshot(t, srcExpState.State, "e0", map[string]string{
		"GUIDE.md": "# Reviewed Strategy\n\nREVIEWED_TRANSFER_STRATEGY: verify invariant before writing answer.txt.\n",
		"review.json": fmt.Sprintf(`{"review_status":"approved","reviewer":"human-auditor","source_project":%q,"source_dataset_id":%q,"source_pack_id":%q}`,
			pSrc.Project.Name, srcPack.Lock.DatasetID, srcPack.Lock.PackID),
	}, Object{"note": "reviewed transfer guide"})
	expAppend(t, srcExpState.State, expEntry(t, "experience_saved", expMeta))
	srcStateDir := srcExpState.State
	srcExpState.Close()
	reviewedExpDir := filepath.Join(srcStateDir, "knowledge", "versions", "e0")

	// 2. Target project on DIFFERENT dataset "target-pack".
	tgtRoot := filepath.Join(t.TempDir(), "target-project")
	pTgt, tgtPack := setupBenchStudyProject(t, tgtRoot, "target-pack", "TGT", upstream.URL, "claude-code", extraProds, nil)
	if _, err := pTgt.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}

	// 3. Overlap guards: refuse experience overlapping source private answers OR target private tasks,
	// and flag unverifiable experience as manual_review_required without claiming zero-leak proof.
	leakSrcExp := filepath.Join(t.TempDir(), "leak-src-exp")
	writeBenchStudyFile(t, filepath.Join(leakSrcExp, "GUIDE.md"), "Leaked source answer: SRC-r1-SECRET_ANS\n", 0o644)
	writeBenchStudyFile(t, filepath.Join(leakSrcExp, "review.json"), fmt.Sprintf(`{"source_pack_path":%q,"review_status":"approved"}`, srcPack.Root), 0o644)
	if _, err := Study(t.Context(), pTgt, StudyOptions{
		Root: filepath.Join(t.TempDir(), "study-leak-src"), Action: "plan", Pairs: 1, Experience: leakSrcExp, Method: buildBenchStudyMethod,
	}); err == nil || !strings.Contains(err.Error(), "TRANSFER_OVERLAP") {
		t.Fatalf("expected TRANSFER_OVERLAP on source answer leak, got %v", err)
	}

	leakTgtExp := filepath.Join(t.TempDir(), "leak-tgt-exp")
	writeBenchStudyFile(t, filepath.Join(leakTgtExp, "GUIDE.md"), "Leaked target holdout answer: TGT-r2-SECRET_ANS\n", 0o644)
	if _, err := Study(t.Context(), pTgt, StudyOptions{
		Root: filepath.Join(t.TempDir(), "study-leak-tgt"), Action: "plan", Pairs: 1, Experience: leakTgtExp, Method: buildBenchStudyMethod,
	}); err == nil || !strings.Contains(err.Error(), "TRANSFER_OVERLAP") {
		t.Fatalf("expected TRANSFER_OVERLAP on target private task leak, got %v", err)
	}

	leakRevSrcExp := filepath.Join(t.TempDir(), "leak-rev-src-exp")
	writeBenchStudyFile(t, filepath.Join(leakRevSrcExp, "GUIDE.md"), "Clean transfer guide without answers\n", 0o644)
	writeBenchStudyFile(t, filepath.Join(leakRevSrcExp, "review.json"), fmt.Sprintf(
		`{"source_pack_path":%q,"review_status":"approved","notes":"embedded \"SRC-r1-SECRET_ANS\" inside review.json"}`, srcPack.Root), 0o644)
	if _, err := Study(t.Context(), pTgt, StudyOptions{
		Root: filepath.Join(t.TempDir(), "study-leak-rev-src"), Action: "plan", Pairs: 1, Experience: leakRevSrcExp, Method: buildBenchStudyMethod,
	}); err == nil || !strings.Contains(err.Error(), "TRANSFER_OVERLAP") {
		t.Fatalf("expected TRANSFER_OVERLAP on source answer leaked inside review.json, got %v", err)
	}

	leakRevTgtExp := filepath.Join(t.TempDir(), "leak-rev-tgt-exp")
	writeBenchStudyFile(t, filepath.Join(leakRevTgtExp, "GUIDE.md"), "Clean transfer guide without answers\n", 0o644)
	writeBenchStudyFile(t, filepath.Join(leakRevTgtExp, "review.json"),
		`{"review_status":"approved","reviewer_comment":"target reserved leak TGT-r2-SECRET_ANS"}`, 0o644)
	if _, err := Study(t.Context(), pTgt, StudyOptions{
		Root: filepath.Join(t.TempDir(), "study-leak-rev-tgt"), Action: "plan", Pairs: 1, Experience: leakRevTgtExp, Method: buildBenchStudyMethod,
	}); err == nil || !strings.Contains(err.Error(), "TRANSFER_OVERLAP") {
		t.Fatalf("expected TRANSFER_OVERLAP on target reserved content leaked inside review.json, got %v", err)
	}

	unverExp := filepath.Join(t.TempDir(), "unverifiable-exp")
	writeBenchStudyFile(t, filepath.Join(unverExp, "GUIDE.md"), "Plain unlinked notes without source pack\n", 0o644)
	unverProp, err := Study(t.Context(), pTgt, StudyOptions{
		Root: filepath.Join(t.TempDir(), "study-unver"), Action: "plan", Pairs: 1, Experience: unverExp, Method: buildBenchStudyMethod,
	})
	if err != nil {
		t.Fatalf("unverifiable experience plan failed: %v", err)
	}
	unverInfo, _ := unverProp["experience"].(Object)
	unverOverlap, _ := unverInfo["overlap_check"].(Object)
	if unverInfo["review_status"] != "manual_review_required" || unverOverlap["status"] != "manual_review_required" || unverOverlap["zero_leak_proven"] != false {
		t.Fatalf("expected manual_review_required & zero_leak_proven=false, got info=%v", unverInfo)
	}

	// 4. Plan & run 2-pair cross-project transfer study (4 rounds, alternating fresh/inherited).
	studyRoot := filepath.Join(t.TempDir(), "transfer-study")
	t.Cleanup(func() { makeWritableBenchStudyTree(studyRoot) })
	prop, err := Study(t.Context(), pTgt, StudyOptions{
		Root: studyRoot, Action: "plan", Pairs: 2, Experience: reviewedExpDir, Method: buildBenchStudyMethod,
	})
	if err != nil {
		t.Fatalf("study plan failed: %v", err)
	}
	expInfo, _ := prop["experience"].(Object)
	srcIdentity, _ := expInfo["source"].(Object)
	if srcIdentity["dataset_id"] != "src-pack" || srcIdentity["pack_id"] != srcPack.Lock.PackID || expInfo["review_status"] != "approved" {
		t.Fatalf("expected cross-project source pack identity & approved review_status, got %v", expInfo)
	}

	// Post-approval change to experience before run must fail PLAN_CHANGED.
	tamperExp := filepath.Join(t.TempDir(), "tamper-exp")
	writeBenchStudyFile(t, filepath.Join(tamperExp, "GUIDE.md"), "before\n", 0o644)
	tProp, err := Study(t.Context(), pTgt, StudyOptions{
		Root: filepath.Join(t.TempDir(), "study-tamper"), Action: "plan", Pairs: 1, Experience: tamperExp, Method: buildBenchStudyMethod,
	})
	if err != nil {
		t.Fatal(err)
	}
	writeBenchStudyFile(t, filepath.Join(tamperExp, "GUIDE.md"), "after-approval-edit\n", 0o644)
	if _, err := Study(t.Context(), pTgt, StudyOptions{
		Root: filepath.Join(t.TempDir(), "study-tamper"), Action: "run", Pairs: 1, Experience: tamperExp, Accept: tProp["plan_id"].(string), Method: buildBenchStudyMethod,
	}); err == nil || !strings.Contains(err.Error(), "PLAN_CHANGED") {
		t.Fatalf("expected PLAN_CHANGED after experience modification, got %v", err)
	}

	// Run the 2-pair study.
	planID := prop["plan_id"].(string)
	if _, err := Study(t.Context(), pTgt, StudyOptions{
		Root: studyRoot, Action: "run", Pairs: 2, Experience: reviewedExpDir, Accept: planID, Method: buildBenchStudyMethod,
	}); err != nil {
		t.Fatalf("study run failed: %v", err)
	}
	verifyBenchmarkTransferStudyState(t, pTgt, tgtPack, studyRoot, devObs)
}

func verifyBenchmarkTransferStudyState(t *testing.T, pTgt *plan.Plan, tgtPack *benchmark.Pack, studyRoot string, devObs []devRoundObs) {
	t.Helper()
	// Assert 4 independent workspaces, sessions, homes/writable caches, and only 2 rounds saw experience (alternating fresh/inherited).
	if len(devObs) != 4 {
		t.Fatalf("expected 4 developer rounds, got %d", len(devObs))
	}
	seenWS := map[string]bool{}
	seenHome := map[string]bool{}
	expCount := 0
	// Pair 1: r001=fresh, r002=inherited; Pair 2: r003=inherited, r004=fresh
	wantExp := []bool{false, true, true, false}
	for i, obs := range devObs {
		if obs.Workspace == "" || seenWS[obs.Workspace] {
			t.Fatalf("round %d did not get an isolated workspace: %q", i+1, obs.Workspace)
		}
		seenWS[obs.Workspace] = true
		if obs.Home == "" || seenHome[obs.Home] {
			t.Fatalf("round %d did not get an isolated writable home/cache: %q", i+1, obs.Home)
		}
		seenHome[obs.Home] = true
		if obs.HasExperience != wantExp[i] {
			t.Fatalf("round %d HasExperience=%v, want %v (files=%v)", i+1, obs.HasExperience, wantExp[i], obs.MaterialFiles)
		}
		if obs.HasExperience {
			expCount++
		}
	}
	if expCount != 2 {
		t.Fatalf("expected exactly 2 rounds to see experience, got %d", expCount)
	}
	// Verify all 4 rounds received identical budgets and completely separate round directories.
	var firstLimits []byte
	for i := 1; i <= 4; i++ {
		scRaw, rErr := os.ReadFile(filepath.Join(studyRoot, "rounds", fmt.Sprintf("r%03d", i), "frozen", "scenario", "scenario.json"))
		if rErr != nil {
			t.Fatal(rErr)
		}
		var sc map[string]any
		if json.Unmarshal(scRaw, &sc) != nil {
			t.Fatal("invalid round scenario.json")
		}
		limBytes, _ := identity.Canonical(sc["limits"])
		if i == 1 {
			firstLimits = limBytes
		} else if string(limBytes) != string(firstLimits) {
			t.Fatalf("round %d budget limits differ from round 1: %s vs %s", i, limBytes, firstLimits)
		}
	}

	// Seal the study: Pair 1 is complete (r001, r002), Pair 2 is incomplete (r003 delivered, r004 undelivered).
	// Also note r002 and r003 produced identical harness hash ("SOLVE_INHERITED_MODE\n"): blob storage deduplicates, slots never deduplicate!
	sealed, err := Study(t.Context(), pTgt, StudyOptions{Root: studyRoot, Action: "seal", Method: buildBenchStudyMethod})
	if err != nil {
		t.Fatalf("study seal failed: %v", err)
	}
	sealedRounds, _ := sealed["rounds"].([]any)
	if len(sealedRounds) != 4 {
		t.Fatalf("expected all 4 rounds retained in sealed rounds table, got %d", len(sealedRounds))
	}
	for i, raw := range sealedRounds {
		ro, _ := raw.(Object)
		if ro["dev_window"] == nil {
			t.Fatalf("round %d missing recorded dev_window: %v", i+1, ro)
		}
	}
	start, _ := sealed["start"].(Object)
	comps, _ := start["comparisons"].([]any)
	if len(comps) != 1 {
		t.Fatalf("expected ONLY the 1 complete pair scheduled in comparisons (never pairing r003 with v0 or r001!), got %v", comps)
	}
	c0, _ := comps[0].(Object)
	if c0["id"] != "pair-1" || !slices.Equal(toStringSliceTest(c0["arms"]), []string{"r001", "r002"}) {
		t.Fatalf("unexpected scheduled comparison group: %v", c0)
	}
	// Baseline v0 is an identity anchor consuming 0 slots: 1 complete pair (width 2) x 2 exam tasks x 1 repeat = 4 slots!
	if fmt.Sprint(sealed["runs"]) != "4" {
		t.Fatalf("expected 4 scheduled slots (1 complete pair x 2 holdouts x 1 repeat, v0 consumes 0 slots), got %v", sealed["runs"])
	}

	// Check study status & pre-exam results preserve 2-pair denominator and delivery rates (fresh 1/2, inherited 2/2).
	resPre, err := Study(t.Context(), nil, StudyOptions{Root: studyRoot, Action: "results"})
	if err != nil {
		t.Fatalf("study results pre-exam failed: %v", err)
	}
	transferPre, _ := resPre["transfer"].(Object)
	if fmt.Sprint(transferPre["total_pairs"]) != "2" || fmt.Sprint(resPre["started"]) != "4" || fmt.Sprint(resPre["delivered"]) != "3" {
		t.Fatalf("expected total_pairs=2 started=4 delivered=3, got res=%v", resPre)
	}

	// Post-seal version tampering MUST be refused by re-seal AND by compare!
	v1Prompt := filepath.Join(studyRoot, "harness", "versions", "v1", "harness", "PROMPT.md")
	origPrompt, err := os.ReadFile(v1Prompt)
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(filepath.Dir(v1Prompt), 0o700)
	_ = os.Chmod(v1Prompt, 0o600)
	if err := os.WriteFile(v1Prompt, []byte("TAMPERED_AFTER_SEAL\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Study(t.Context(), pTgt, StudyOptions{Root: studyRoot, Action: "seal", Method: buildBenchStudyMethod}); err == nil {
		t.Fatal("expected re-seal to refuse tampered post-seal version")
	}
	if _, err := Compare(t.Context(), pTgt, CompareOptions{
		State: filepath.Join(t.TempDir(), "cmp-tampered"), Action: "plan", Spec: studyRoot,
	}); err == nil {
		t.Fatal("expected compare to refuse tampered post-seal study version")
	}
	// Restore sealed version bytes and permissions.
	if err := os.WriteFile(v1Prompt, origPrompt, 0o400); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(filepath.Dir(v1Prompt), 0o500)

	// Compare MUST refuse reserved split when reading sealed study delivery manifest!
	if _, err := Compare(t.Context(), pTgt, CompareOptions{
		State: filepath.Join(t.TempDir(), "cmp-reserved"), Action: "plan", Spec: studyRoot, Split: "reserved",
	}); err == nil {
		t.Fatal("expected compare to refuse reserved split on sealed study")
	}
	// Also refuse split="replay" on a raw ScopeLocal pack (reserved tasks must never open without DeriveReplayPack!).
	if _, err := Compare(t.Context(), pTgt, CompareOptions{
		State: filepath.Join(t.TempDir(), "cmp-raw-replay"), Action: "plan", Spec: studyRoot, Split: "replay",
	}); err == nil {
		t.Fatal("expected compare to refuse replay split on raw non-derived pack")
	}

	// Compare MUST succeed reading sealed study local delivery manifest for non-blind practice!
	cmpPracState := filepath.Join(t.TempDir(), "cmp-practice")
	t.Cleanup(func() { makeWritableBenchStudyTree(cmpPracState) })
	cmpPrev, err := Compare(t.Context(), pTgt, CompareOptions{
		State: cmpPracState, Action: "plan", Spec: filepath.Join(studyRoot, "deliveries", "manifest.json"),
	})
	if err != nil {
		t.Fatalf("compare plan from sealed study delivery manifest failed: %v", err)
	}
	cmpRun, err := Compare(t.Context(), pTgt, CompareOptions{
		State: cmpPracState, Action: "run", Spec: filepath.Join(studyRoot, "deliveries", "manifest.json"),
		AcceptPlan: cmpPrev["plan_id"].(string),
	})
	if err != nil || cmpRun["ready"] != true {
		t.Fatalf("compare run on practice from sealed study deliveries failed: %v %v", cmpRun, err)
	}

	// Derive an authorized read-only ScopeReplay pack (blind=false, previously_used=true) and verify compare runs replay!
	replayPackDir := filepath.Join(pTgt.Project.Root, "packs", "replay-derived")
	if _, err := benchmark.DeriveReplayPack(tgtPack, replayPackDir, benchmark.ReplayOptions{
		Tasks: []string{"r1", "r2"}, Purpose: "historical_replay_audit",
	}); err != nil {
		t.Fatal(err)
	}
	rawToml, err := os.ReadFile(filepath.Join(pTgt.Project.Root, "project.toml"))
	if err != nil {
		t.Fatal(err)
	}
	replayToml := strings.Replace(string(rawToml), `pack = "packs/target-pack"`, `pack = "packs/replay-derived"`, 1)
	writeBenchStudyFile(t, filepath.Join(pTgt.Project.Root, "project.toml"), replayToml, 0o600)
	method, _ := buildBenchStudyMethod("default")
	replayProj, err := project.Load(pTgt.Project.Root, "")
	if err != nil {
		t.Fatal(err)
	}
	pReplay, err := plan.ResolveDraft(replayProj, method)
	if err != nil {
		t.Fatal(err)
	}
	cmpReplayState := filepath.Join(t.TempDir(), "cmp-replay")
	t.Cleanup(func() { makeWritableBenchStudyTree(cmpReplayState) })
	repPrev, err := Compare(t.Context(), pReplay, CompareOptions{
		State: cmpReplayState, Action: "plan", Spec: studyRoot, Split: "replay",
	})
	if err != nil {
		t.Fatalf("compare plan on derived ScopeReplay pack failed: %v", err)
	}
	if repPrev["blind"] != false || repPrev["previously_used"] != true {
		t.Fatalf("expected blind=false previously_used=true on replay preview, got %v", repPrev)
	}
	repRun, err := Compare(t.Context(), pReplay, CompareOptions{
		State: cmpReplayState, Action: "run", Spec: studyRoot, Split: "replay", AcceptPlan: repPrev["plan_id"].(string),
	})
	if err != nil || repRun["ready"] != true {
		t.Fatalf("compare run on derived ScopeReplay pack failed: %v %v", repRun, err)
	}
}

func toStringSliceTest(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, item := range list {
		out = append(out, fmt.Sprint(item))
	}
	return out
}

func TestBenchmarkStudyZeroCompletePairsAndIdenticalArmHashes(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "bench-study-extra")

	var mode atomic.Int32 // 1 = zero complete pairs (only inherited delivers), 2 = both arms deliver identical hash
	mode.Store(1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			System   string `json:"system"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reply := `{}`
		if body.System == "BENCH_STUDY_DEV" {
			var payload struct {
				MaterialTexts map[string]string `json:"material_texts"`
			}
			if len(body.Messages) > 0 {
				_ = json.Unmarshal([]byte(body.Messages[0].Content), &payload)
			}
			hasExp := len(payload.MaterialTexts) > 0
			if mode.Load() == 1 && !hasExp {
				raw, _ := json.Marshal(map[string]any{"deliver": false})
				reply = string(raw)
			} else {
				// Identical prompt bytes across fresh and inherited in mode 2!
				raw, _ := json.Marshal(map[string]any{"prompt": "IDENTICAL_SHARED_HARNESS\n", "trial_task": "p1", "deliver": true})
				reply = string(raw)
			}
		} else {
			reply = `{"files":{"answer.txt":"EX-p1-SECRET_ANS\n"},"done":true}`
		}
		_ = json.NewEncoder(w).Encode(Object{
			"model":   "mock-model",
			"content": []Object{{"type": "text", "text": reply}},
			"usage":   Object{"input_tokens": 8, "output_tokens": 4},
		})
	}))
	defer upstream.Close()
	t.Setenv("ANTHROPIC_BASE_URL", upstream.URL)

	devRT := buildBenchStudyDevRuntime(t)
	root := filepath.Join(t.TempDir(), "proj")
	p, _ := setupBenchStudyProject(t, root, "extra-pack", "EX", upstream.URL, "claude-code", map[string]string{"claude-code": devRT}, nil)
	if _, err := p.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	expDir := filepath.Join(t.TempDir(), "exp")
	writeBenchStudyFile(t, filepath.Join(expDir, "GUIDE.md"), "reviewed tip\n", 0o644)

	// Case 1: 0 complete pairs (1 arm delivered, 1 arm undelivered) -> runs=0, plan_id=nil, exam refused.
	studyZero := filepath.Join(t.TempDir(), "study-zero")
	t.Cleanup(func() { makeWritableBenchStudyTree(studyZero) })
	propZ, err := Study(t.Context(), p, StudyOptions{Root: studyZero, Action: "plan", Pairs: 1, Experience: expDir, Method: buildBenchStudyMethod})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Study(t.Context(), p, StudyOptions{Root: studyZero, Action: "run", Pairs: 1, Experience: expDir, Accept: propZ["plan_id"].(string), Method: buildBenchStudyMethod}); err != nil {
		t.Fatal(err)
	}
	sealedZ, err := Study(t.Context(), p, StudyOptions{Root: studyZero, Action: "seal", Method: buildBenchStudyMethod})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(sealedZ["runs"]) != "0" || sealedZ["plan_id"] != nil || sealedZ["next_action"] != "results" {
		t.Fatalf("expected 0 scheduled runs and nil plan_id when 0 complete pairs exist, got %v", sealedZ)
	}

	// Case 2: Identical harness hashes across fresh & inherited -> deduplicates blob storage (both v1) ONLY, schedules 4 independent slots!
	mode.Store(2)
	studyDup := filepath.Join(t.TempDir(), "study-dup-hash")
	t.Cleanup(func() { makeWritableBenchStudyTree(studyDup) })
	propD, err := Study(t.Context(), p, StudyOptions{Root: studyDup, Action: "plan", Pairs: 1, Experience: expDir, Method: buildBenchStudyMethod})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Study(t.Context(), p, StudyOptions{Root: studyDup, Action: "run", Pairs: 1, Experience: expDir, Accept: propD["plan_id"].(string), Method: buildBenchStudyMethod}); err != nil {
		t.Fatal(err)
	}
	sealedD, err := Study(t.Context(), p, StudyOptions{Root: studyDup, Action: "seal", Method: buildBenchStudyMethod})
	if err != nil {
		t.Fatal(err)
	}
	objs, _ := sealedD["start"].(Object)["objects"].([]any)
	if len(objs) != 3 {
		t.Fatalf("expected baseline + r001 + r002 objects, got %v", objs)
	}
	r1Obj, r2Obj := objs[1].(Object), objs[2].(Object)
	if r1Obj["hash"] != r2Obj["hash"] || r1Obj["version"] != "v1" || r2Obj["version"] != "v1" {
		t.Fatalf("expected blob deduplication to version v1 for identical arm hashes, got %v %v", r1Obj, r2Obj)
	}
	if fmt.Sprint(sealedD["runs"]) != "4" {
		t.Fatalf("identical arm hashes must NOT deduplicate execution slots: want 4 slots, got %v", sealedD["runs"])
	}
}

func TestBenchmarkStudyStatusInvalidFirstAttemptWithReruns(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "bench-reruns-status")

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			System string `json:"system"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		reply := `{"files":{"answer.txt":"RR-p1-SECRET_ANS\n"},"done":true}`
		if body.System == "BENCH_STUDY_DEV" {
			raw, _ := json.Marshal(map[string]any{"prompt": "SOLVE_RERUN_STATUS\n", "trial_task": "p1", "deliver": true})
			reply = string(raw)
		}
		_ = json.NewEncoder(w).Encode(Object{
			"model":   "mock-model",
			"content": []Object{{"type": "text", "text": reply}},
			"usage":   Object{"input_tokens": 6, "output_tokens": 3},
		})
	}))
	defer upstream.Close()
	t.Setenv("ANTHROPIC_BASE_URL", upstream.URL)

	devRT := buildBenchStudyDevRuntime(t)
	root := filepath.Join(t.TempDir(), "proj-reruns")
	setupBenchStudyProject(t, root, "reruns-pack", "RR", upstream.URL, "claude-code", map[string]string{"claude-code": devRT}, nil)

	// Update protocol to invalid_reruns = 2 (permitted by ComparisonProtocol, while PairedSitting runs strictly 1 attempt per slot).
	protoPath := filepath.Join(root, "protocols", "comparison.toml")
	rawProto, err := os.ReadFile(protoPath)
	if err != nil {
		t.Fatal(err)
	}
	writeBenchStudyFile(t, protoPath, strings.Replace(string(rawProto), "invalid_reruns = 0", "invalid_reruns = 2", 1), 0o644)
	method, err := buildBenchStudyMethod("default")
	if err != nil {
		t.Fatal(err)
	}
	proj, err := project.Load(root, "")
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.ResolveDraft(proj, method)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}

	expDir := filepath.Join(t.TempDir(), "exp-reruns")
	writeBenchStudyFile(t, filepath.Join(expDir, "GUIDE.md"), "reviewed tip\n", 0o644)
	studyRoot := filepath.Join(t.TempDir(), "study-reruns")
	t.Cleanup(func() { makeWritableBenchStudyTree(studyRoot) })

	prop, err := Study(t.Context(), p, StudyOptions{Root: studyRoot, Action: "plan", Pairs: 1, Experience: expDir, Method: buildBenchStudyMethod})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Study(t.Context(), p, StudyOptions{
		Root: studyRoot, Action: "run", Pairs: 1, Experience: expDir, Accept: prop["plan_id"].(string), Method: buildBenchStudyMethod,
	}); err != nil {
		t.Fatal(err)
	}
	sealed, err := Study(t.Context(), p, StudyOptions{Root: studyRoot, Action: "seal", Method: buildBenchStudyMethod})
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(sealed["runs"]) != "4" || fmt.Sprint(sealed["max_runs"]) != "4" {
		t.Fatalf("expected benchmark study seal max_runs == runs == 4 even when invalid_reruns=2, got runs=%v max_runs=%v", sealed["runs"], sealed["max_runs"])
	}

	// Simulate a completed 4-slot benchmark paired exam where 1 slot settled as first-attempt "invalid" without retry.
	sess := studySession(p, studyRoot)
	h, err := sess.studyLog()
	if err != nil {
		t.Fatal(err)
	}
	sealedRec := h.last["study_sealed"]
	start := sealedRec["start"].(Object)
	planID := sealedRec["plan_id"].(string)
	_, blocks, err := ReconstructBenchmarkExamSpec(start)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.append(
		event{"study_exam_approved", Object{"plan_id": planID, "start": start}},
		event{"exam_started", start},
	); err != nil {
		t.Fatal(err)
	}
	var examRuns []Object
	slotIdx := 0
	for _, b := range blocks {
		for _, arm := range b.OrderedArms {
			slotIdx++
			runID := fmt.Sprintf("r%04d", slotIdx)
			outcome := "scored"
			var scoreVal any = float64(1)
			validity := "valid"
			gradeStatus := "scored"
			if slotIdx == 1 {
				outcome = "invalid"
				scoreVal = nil
				validity = "invalid"
				gradeStatus = "no_score"
			}
			runRec := Object{
				"area":             "exam/x0001",
				"pool":             "exam",
				"run":              runID,
				"task":             b.Task,
				"version":          "v1",
				"arm":              arm,
				"block_id":         b.ID,
				"comparison":       b.Comparison,
				"repeat":           b.Repeat,
				"attempt":          1,
				"execution_status": "completed",
				"infra_ok":         true,
				"validity":         validity,
				"grade_status":     gradeStatus,
				"run_result":       Object{"exit_code": 0, "timed_out": false, "seconds": 0.1},
				"score_result":     Object{"exit_code": 0, "timed_out": false, "seconds": 0.05},
				"usage":            Object{"requests": 1, "input_tokens": 5, "output_tokens": 5, "total_tokens": 10},
			}
			examRow := Object{
				"exam":             "x0001",
				"area":             "exam/x0001",
				"run":              runID,
				"repeat":           b.Repeat,
				"task":             b.Task,
				"object":           arm,
				"arm":              arm,
				"version":          "v1",
				"block_id":         b.ID,
				"comparison":       b.Comparison,
				"attempt":          1,
				"outcome":          outcome,
				"score":            scoreVal,
				"raw_score":        scoreVal,
				"execution_status": "completed",
				"validity":         validity,
				"grade_status":     gradeStatus,
				"infra_ok":         true,
			}
			if err := sess.append(event{"run_finished", runRec}, event{"exam_run", examRow}); err != nil {
				t.Fatal(err)
			}
			examRuns = append(examRuns, examRow)
		}
	}
	legRes, pairedRep, settled, planned, err := VerifyAndSummarizeBenchmarkExam(start, examRuns, false, nil)
	if err != nil || settled != 4 || planned != 4 {
		t.Fatalf("VerifyAndSummarizeBenchmarkExam failed: settled=%d planned=%d err=%v", settled, planned, err)
	}
	if err := sess.append(event{"exam_finished", Object{
		"exam":                "x0001",
		"results":             legRes,
		"paired_report":       pairedRep,
		"protocol_failed":     false,
		"changed_since_start": []any{},
	}}); err != nil {
		t.Fatal(err)
	}

	stOut, err := StudyStatus(studyRoot)
	if err != nil {
		t.Fatalf("StudyStatus failed: %v", err)
	}
	examStat, _ := stOut["exam"].(Object)
	if fmt.Sprint(examStat["finished"]) != "4" || fmt.Sprint(examStat["total"]) != "4" {
		t.Fatalf("StudyStatus undercounted settled invalid slot under invalid_reruns=2: got exam=%v", examStat)
	}

	eh := &examHistory{}
	if _, err := ledger.Read(sess.Log, func(r ledger.Record) error {
		val, dErr := identity.Decode(r.Data)
		if dErr != nil {
			return dErr
		}
		return eh.observe(r, val.(Object))
	}); err != nil {
		t.Fatal(err)
	}
	verifiedExams, err := eh.verified()
	if err != nil || len(verifiedExams) != 1 {
		t.Fatalf("examHistory.verified failed: len=%d err=%v", len(verifiedExams), err)
	}
	prog, _ := verifiedExams[0].(Object)["progress"].(Object)
	if fmt.Sprint(prog["finished"]) != "4" || fmt.Sprint(prog["total"]) != "4" {
		t.Fatalf("examHistory.exam undercounted settled invalid slot under invalid_reruns=2: got progress=%v", prog)
	}
}
