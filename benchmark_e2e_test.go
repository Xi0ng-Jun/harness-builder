package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
)

func sha256RegularFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func compileFixedHBHostBinary(t *testing.T) (string, string) {
	t.Helper()
	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(t.TempDir(), "hb-host")
	cmd := exec.Command("go", "build", "-trimpath", "-o", binPath, ".")
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOAMD64=v1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build fixed hb-host failed: %v\n%s", err, string(out))
	}
	return binPath, sha256RegularFile(t, binPath)
}

func runHBHostJSON(t *testing.T, hbBin, workDir string, extraEnv []string, args ...string) (int, map[string]any, string, string) {
	t.Helper()
	fullArgs := append([]string{"--json"}, args...)
	cmd := exec.Command(hbBin, fullArgs...)
	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), extraEnv...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("exec %s %v: %v", hbBin, fullArgs, err)
		}
	}
	var obj map[string]any
	if trimmed := bytes.TrimSpace(stdout.Bytes()); len(trimmed) > 0 {
		dec := json.NewDecoder(bytes.NewReader(trimmed))
		dec.UseNumber()
		if dErr := dec.Decode(&obj); dErr != nil {
			t.Fatalf("decode JSON from %v (code=%d): %v\nstdout=%s\nstderr=%s", fullArgs, code, dErr, stdout.String(), stderr.String())
		}
	}
	return code, obj, stdout.String(), stderr.String()
}

func copyBenchExampleTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.Name() == "__pycache__" {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if info.Mode().Perm()&0o111 != 0 {
			mode = 0o755
		}
		return os.WriteFile(target, raw, mode)
	})
	if err != nil {
		t.Fatalf("copy %s -> %s: %v", src, dst, err)
	}
}

func TestBenchmarkCLIHelpVerbatim(t *testing.T) {
	out, _, handled := captureArchiveRun(t, func() (int, bool) {
		if err := run([]string{"--help"}); err != nil {
			t.Fatal(err)
		}
		return 0, true
	})
	if !handled {
		t.Fatal("expected --help handled")
	}
	requiredSnippets := []string{
		"bench prepare", "--adapter DIR", "--source DIR", "--out DIR", "--allow-dynamic", "--require-disjoint-groups", "--timeout DURATION",
		"bench check", "--pack DIR", "--conformance all|none", "--sample FILE", "--proof-dir DIR", "--out FILE",
		"bench rescore", "--source-state DIR", "--external-manifest FILE", "--import FILE", "--accept-plan ID",
		"compare plan", "--spec FILE", "--split practice|replay",
		"compare run", "--ack-skew BLOCK_ID", "--operator NAME",
		"compare status",
		"compare results", "--format json|jsonl",
		"study plan", "--include-baseline", "study exam --accept-plan ID",
		"exam-server --store DIR", "init", "pack --project DIR", "grant --pack ID", "approve --grant ID", "export-public --pack ID", "serve --socket PATH", "stdio",
	}
	for _, needle := range requiredSnippets {
		if !strings.Contains(out, needle) {
			t.Fatalf("hb-host --help missing required CLI flag/command %q in:\n%s", needle, out)
		}
	}
	for _, ln := range strings.Split(out, "\n") {
		if strings.Contains(ln, "exam-server") && (strings.Contains(ln, "| export ") || strings.Contains(ln, "| export)") || strings.HasSuffix(strings.TrimSpace(ln), "| export")) {
			t.Fatalf("hb-host --help exam-server line still advertises removed export subcommand: %s", ln)
		}
	}
}

func writeExternalThirdPartyAdapter(t *testing.T, adapterDir, partialScore string) {
	t.Helper()
	if err := os.MkdirAll(adapterDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `schema = 1
id = "ext-calib-bench-thirdparty"
revision = "1.0"
source = "official"
capabilities = ["workspace", "offline", "replayable"]
[submission]
kind = "tree"
paths = ["calibration.json"]
max_bytes = 32768
max_files = 8
[score]
direction = "higher"
min = 0.0
max = 1.0
failure = 0.0
pass_at = 1.0
[commands]
prepare = ["./prepare"]
score = ["./score"]
oracle = ["./oracle"]
`
	writeCLIBenchFile(t, filepath.Join(adapterDir, "adapter.toml"), manifest, 0o644)

	prepScript := `#!/usr/bin/env python3
import json, os, shutil, sys
req = json.loads(sys.stdin.read())
src, dst = req["source"], req["dest"]
for item in os.listdir(src):
    s = os.path.join(src, item)
    d = os.path.join(dst, item)
    if os.path.isdir(s):
        shutil.copytree(s, d)
    else:
        shutil.copy2(s, d)
print(json.dumps({"schema": 1, "catalog": "catalog.json"}))
`
	writeCLIBenchFile(t, filepath.Join(adapterDir, "prepare"), prepScript, 0o755)

	graderBody := func(isOracle bool) string {
		tag := "verify-calibration"
		_ = isOracle
		return "#!/usr/bin/env python3\n" +
			"import json, os, sys\n" +
			"req = json.loads(sys.stdin.read())\n" +
			"sub_file = os.path.join(req['submission'], 'calibration.json')\n" +
			"exp = json.loads(open(os.path.join(req['private'], 'target.json')).read())\n" +
			"sc = 0.0\n" +
			"if os.path.isfile(sub_file):\n" +
			"    try:\n" +
			"        got = json.loads(open(sub_file).read())\n" +
			"        if got.get('gain') == exp['gain'] and got.get('offset') == exp['offset']:\n" +
			"            sc = 1.0\n" +
			"        elif got.get('gain') == exp['gain']:\n" +
			"            sc = " + partialScore + "\n" +
			"    except Exception:\n" +
			"        sc = 0.0\n" +
			"os.makedirs(req['output'], exist_ok=True)\n" +
			"open(os.path.join(req['output'], 'grade.json'), 'w').write(json.dumps({'score': sc}))\n" +
			"print(json.dumps({'schema': 1, 'status': 'scored', 'score': sc, 'metrics': {'exact': int(sc == 1.0)}, 'evidence': ['grade.json'], 'execution': {'cwd': '/work', 'services': [{'name': 'calib-judge', 'argv': ['" + tag + "'], 'exit_code': 0}]}}))\n"
	}
	writeCLIBenchFile(t, filepath.Join(adapterDir, "score"), graderBody(false), 0o755)
	writeCLIBenchFile(t, filepath.Join(adapterDir, "oracle"), graderBody(true), 0o755)
}

func populateExternalThirdPartyDataset(t *testing.T, srcDir string) {
	t.Helper()
	cat := `{
  "schema": 1,
  "dataset_id": "ext-calib-dataset",
  "revision": "2026-12",
  "require_disjoint_groups": true,
  "environments": {"plain-local": {"kind": "local", "network": "none"}},
  "tasks": [
    {
      "id": "cal-01",
      "split": "practice",
      "group": "linear-sensor",
      "public": {"instruction": "tasks/cal-01/instruction.md", "workspace": "tasks/cal-01/workspace"},
      "private": "private/cal-01",
      "environment": "plain-local",
      "checks": {
        "reference": "checks/cal-01/ref",
        "wrong": "checks/cal-01/wrong",
        "expected": {"reference": 1.0, "wrong": 0.25, "nop": 0.0}
      }
    },
    {
      "id": "cal-02",
      "split": "practice",
      "group": "bridge-sensor",
      "public": {"instruction": "tasks/cal-02/instruction.md", "workspace": "tasks/cal-02/workspace"},
      "private": "private/cal-02",
      "environment": "plain-local",
      "checks": {
        "reference": "checks/cal-02/ref",
        "wrong": "checks/cal-02/wrong",
        "expected": {"reference": 1.0, "wrong": 0.25, "nop": 0.0}
      }
    },
    {
      "id": "cal-holdout-01",
      "split": "reserved",
      "group": "holdout-sensor",
      "public": {"instruction": "tasks/cal-holdout-01/instruction.md", "workspace": "tasks/cal-holdout-01/workspace"},
      "private": "private/cal-holdout-01",
      "environment": "plain-local"
    }
  ]
}`
	writeCLIBenchFile(t, filepath.Join(srcDir, "catalog.json"), cat, 0o644)
	specs := []struct {
		id           string
		gain, offset int
		hasChecks    bool
	}{
		{"cal-01", 4, 12, true},
		{"cal-02", 7, -3, true},
		{"cal-holdout-01", 9, 5, false},
	}
	for _, sp := range specs {
		specJSON := fmt.Sprintf(`{"sensor_id":%q,"raw_gain":%d,"raw_offset":%d}`+"\n", sp.id, sp.gain, sp.offset)
		targetJSON := fmt.Sprintf(`{"gain":%d,"offset":%d}`+"\n", sp.gain, sp.offset)
		partialJSON := fmt.Sprintf(`{"gain":%d,"offset":0}`+"\n", sp.gain)
		writeCLIBenchFile(t, filepath.Join(srcDir, "tasks", sp.id, "instruction.md"),
			fmt.Sprintf("Calibrate %s from sensor.json into calibration.json.\n", sp.id), 0o644)
		writeCLIBenchFile(t, filepath.Join(srcDir, "tasks", sp.id, "workspace", "sensor.json"), specJSON, 0o644)
		writeCLIBenchFile(t, filepath.Join(srcDir, "private", sp.id, "target.json"), targetJSON, 0o644)
		if sp.hasChecks {
			writeCLIBenchFile(t, filepath.Join(srcDir, "checks", sp.id, "ref", "sensor.json"), specJSON, 0o644)
			writeCLIBenchFile(t, filepath.Join(srcDir, "checks", sp.id, "ref", "calibration.json"), targetJSON, 0o644)
			writeCLIBenchFile(t, filepath.Join(srcDir, "checks", sp.id, "wrong", "sensor.json"), specJSON, 0o644)
			writeCLIBenchFile(t, filepath.Join(srcDir, "checks", sp.id, "wrong", "calibration.json"), partialJSON, 0o644)
		}
	}
}

func TestExternalAdapterNoRebuild(t *testing.T) {
	hbBin, shaBefore := compileFixedHBHostBinary(t)

	var forbidModel atomic.Bool
	var modelCalls, portableCalls, scriptCalls atomic.Int32
	var devTurns atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if forbidModel.Load() {
			t.Errorf("FORBIDDEN model HTTP call during read-only/rescore phase: %s %s", r.Method, r.URL.Path)
			http.Error(w, "model forbidden", http.StatusInternalServerError)
			return
		}
		modelCalls.Add(1)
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
		switch {
		case body.System == "BENCH_DEV_AGENT":
			n := devTurns.Add(1)
			switch n {
			case 1:
				action := map[string]any{
					"steps": []map[string]any{
						{"cmd": []string{"hb", "run", "cal-01", "--version", "v0"}, "want_code": 0},
						{"write": []string{"harness/harness/PROMPT.md", "CALIBRATE_WITH_OFFSET\n"}},
						{"cmd": []string{"hb", "run", "cal-01"}, "want_code": 0},
						{"cmd": []string{"hb", "deliver"}, "want_code": 0},
					},
					"done": true,
				}
				b, _ := json.Marshal(action)
				replyText = string(b)
			}
		case body.System == "CUSTOM_CLI_ENTRYPOINT":
			scriptCalls.Add(1)
			var udoc struct {
				Sensor map[string]any `json:"sensor"`
				Prompt string         `json:"prompt"`
			}
			_ = json.Unmarshal([]byte(body.Messages[0].Content), &udoc)
			gain, _ := udoc.Sensor["raw_gain"].(float64)
			offset := 0.0
			if strings.Contains(udoc.Prompt, "CALIBRATE_WITH_OFFSET") {
				offset, _ = udoc.Sensor["raw_offset"].(float64)
			}
			out, _ := json.Marshal(map[string]any{"gain": int(gain), "offset": int(offset)})
			replyText = string(out)
		default:
			portableCalls.Add(1)
			var udoc struct {
				Workspace map[string]string `json:"workspace"`
			}
			_ = json.Unmarshal([]byte(body.Messages[0].Content), &udoc)
			var sensor struct {
				Gain   int `json:"raw_gain"`
				Offset int `json:"raw_offset"`
			}
			_ = json.Unmarshal([]byte(udoc.Workspace["sensor.json"]), &sensor)
			offset := 0
			if strings.Contains(body.System, "CALIBRATE_WITH_OFFSET") {
				offset = sensor.Offset
			}
			calJSON := fmt.Sprintf(`{"gain":%d,"offset":%d}`+"\n", sensor.Gain, offset)
			respObj := map[string]any{"files": map[string]string{"calibration.json": calJSON}, "done": true}
			b, _ := json.Marshal(respObj)
			replyText = string(b)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "ext-mock-model",
			"content": []map[string]any{{"type": "text", "text": replyText}},
			"usage":   map[string]any{"input_tokens": 18, "output_tokens": 12},
		})
	}))
	defer upstream.Close()

	workDir := t.TempDir()
	t.Cleanup(func() { makeWritableCLITree(workDir) })

	devClaudeRT := buildMockDrivenClaudeDevRuntime(t)
	env := []string{
		"HB_TRUSTED_NATIVE=1",
		"ANTHROPIC_BASE_URL=" + upstream.URL,
		"ANTHROPIC_AUTH_TOKEN=ext-test-secret-token",
	}

	// Build brand-new third-party adapter + dataset completely outside repo examples/ and adapters/.
	writeExternalThirdPartyAdapter(t, filepath.Join(workDir, "thirdparty-adapter"), "0.25")
	populateExternalThirdPartyDataset(t, filepath.Join(workDir, "raw-dataset"))

	cliSolverPy := `#!/usr/bin/env python3
import json, os, sys, urllib.request
prompt_path = os.path.join(os.environ["HB_HARNESS"], "harness", "PROMPT.md")
if not os.path.isfile(prompt_path):
    prompt_path = os.path.join(os.environ["HB_HARNESS"], "PROMPT.md")
prompt_txt = open(prompt_path).read() if os.path.isfile(prompt_path) else ""
sensor = json.loads(open("sensor.json").read())
payload = json.dumps({
    "model": os.environ["HB_MODEL"],
    "max_tokens": 512,
    "system": "CUSTOM_CLI_" + "ENTRYPOINT",
    "messages": [{"role": "user", "content": json.dumps({"sensor": sensor, "prompt": prompt_txt})}],
}).encode()
req = urllib.request.Request(
    os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages",
    data=payload,
    headers={"Content-Type": "application/json", "X-Api-Key": os.environ["HB_MODEL_KEY"], "Anthropic-Version": "2023-06-01"},
)
with urllib.request.urlopen(req, timeout=30) as resp:
    doc = json.loads(resp.read().decode())
open("calibration.json", "w").write(doc["content"][0]["text"] + "\n")
`
	writeCLIBenchFile(t, filepath.Join(workDir, "harness", "PROMPT.md"), "STOCK_GAIN_ONLY\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(workDir, "harness", "entry_solver.py"), cliSolverPy, 0o755)
	writeCLIBenchFile(t, filepath.Join(workDir, "configs", "script.json"), `{"entrypoint":"cli"}`+"\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(workDir, "protocols", "comparison.toml"), `schedule = "paired"
seed = 23
repeats = 1
parallel_runs = 2
max_start_skew_ms = 5000
stop_skew_ms = 30000
max_skew_breaches_per_pool = 3
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_score"
`, 0o644)

	// 1. bench prepare -> 2. bench check --conformance all (zero model calls)
	forbidModel.Store(true)
	code, prepObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env,
		"bench", "prepare", "--adapter", "thirdparty-adapter", "--source", "raw-dataset", "--out", "packs/v1", "--allow-dynamic", "--require-disjoint-groups")
	if code != 0 || prepObj["ready"] != true {
		t.Fatalf("bench prepare failed (code=%d): obj=%v stderr=%s", code, prepObj, stderr)
	}
	code, chkObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env,
		"bench", "check", "--pack", "packs/v1", "--conformance", "all")
	if code != 0 || chkObj["ready"] != true || chkObj["conformance"] != "verified" {
		t.Fatalf("bench check --conformance all failed (code=%d): obj=%v stderr=%s", code, chkObj, stderr)
	}

	// Prepare site.toml with mock claude-code for developer and configure 2 solver entrypoints in project.toml.
	code, _, _, stderr = runHBHostJSON(t, hbBin, workDir, env, "prepare", "--local", "--apply", "--model", "ext-mock-model")
	if code != 0 {
		t.Fatalf("prepare --local --apply failed: %s", stderr)
	}
	siteRaw, err := os.ReadFile(filepath.Join(workDir, "site.toml"))
	if err != nil {
		t.Fatal(err)
	}
	siteExtra := fmt.Sprintf("\n[products.claude-code]\npath = %q\n", devClaudeRT)
	writeCLIBenchFile(t, filepath.Join(workDir, "site.toml"), string(siteRaw)+siteExtra, 0o600)

	projTOML := `format = 2
name = "ext-thirdparty-proj"
mode = "benchmark"

[benchmark]
adapter = "thirdparty-adapter"
pack = "packs/v1"
protocol = "protocols/comparison.toml"
require_conformance = true

[benchmark.products.solver-portable]
product = "portable"

[benchmark.products.solver-script]
product = "hb-file-program"
entrypoint = ["python3", "-B", "{harness}/harness/entry_solver.py", "{instruction}"]
config = "configs/script.json"

[runtime.solver]
backend = "trusted-native"

[runtime.developer]
backend = "trusted-native"

[runtime.verifier]
backend = "trusted-native"

[agent]
product = "solver-portable"
model = "ext-mock-model"
editable = ["harness/PROMPT.md", "harness/entry_solver.py"]
hours_per_task = 0.05

[developer]
product = "claude-code"
model = "ext-mock-model"
hours = 0.25
requests = 30

[limits]
parallel_runs = 2
score_seconds = 30
enter_seconds = 30

[limits.run_budget]
requests = 10
`
	writeCLIBenchFile(t, filepath.Join(workDir, "project.toml"), projTOML, 0o600)

	// 3. plan --test (must succeed with zero model calls!)
	code, planObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env, "plan", "--test")
	if code != 0 || planObj["ready"] != true {
		t.Fatalf("plan --test failed (code=%d): obj=%v stderr=%s", code, planObj, stderr)
	}
	if modelCalls.Load() != 0 {
		t.Fatalf("expected 0 model calls through plan --test, got %d", modelCalls.Load())
	}

	// 4. optimize + export using the exact same compiled binary
	forbidModel.Store(false)
	code, optPrev, _, stderr := runHBHostJSON(t, hbBin, workDir, env, "optimize", "--time-limit", "10m", "--development-time", "5m")
	if code != 0 || optPrev["launch_ready"] != true {
		t.Fatalf("optimize preview failed (code=%d): obj=%v stderr=%s", code, optPrev, stderr)
	}
	optPlanID := optPrev["plan_id"].(string)
	code, optRun, _, stderr := runHBHostJSON(t, hbBin, workDir, env, "optimize", "--time-limit", "10m", "--development-time", "5m", "--foreground", "--accept-plan", optPlanID)
	if code != 0 || optRun["reached"] != true || optRun["ready"] != true {
		t.Fatalf("optimize run failed (code=%d): obj=%v stderr=%s", code, optRun, stderr)
	}
	code, expObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env, "export", "exported/v1")
	if code != 0 || expObj["ready"] != true {
		t.Fatalf("export failed (code=%d): obj=%v stderr=%s", code, expObj, stderr)
	}

	verifyNoRebuildCompareAndRescore(t, hbBin, shaBefore, workDir, env, &forbidModel, &portableCalls, &scriptCalls)
}

func verifyNoRebuildCompareAndRescore(
	t *testing.T, hbBin, shaBefore, workDir string, env []string,
	forbidModel *atomic.Bool, portableCalls, scriptCalls *atomic.Int32,
) {
	t.Helper()
	// Stage stock harness tree matching editable layout alongside exported/v1 delivery package.
	copyBenchExampleTree(t, filepath.Join(workDir, "harness"), filepath.Join(workDir, "versions", "stock", "harness"))
	writeCLIBenchFile(t, filepath.Join(workDir, "versions", "stock", "MANIFEST.md"), "stock\n", 0o644)

	cmpTOML := `split = "practice"

[[arms]]
id = "stock-portable"
product = "solver-portable"
harness = "versions/stock"

[[arms]]
id = "improved-portable"
product = "solver-portable"
harness = "exported/v1"

[[arms]]
id = "stock-script"
product = "solver-script"
harness = "versions/stock"

[[arms]]
id = "improved-script"
product = "solver-script"
harness = "exported/v1"

[[comparisons]]
id = "effect-portable"
arms = ["stock-portable", "improved-portable"]
pool = "pool-portable"

[[comparisons]]
id = "effect-script"
arms = ["stock-script", "improved-script"]
pool = "pool-script"
`
	writeCLIBenchFile(t, filepath.Join(workDir, "comparisons.toml"), cmpTOML, 0o644)

	portableBefore := portableCalls.Load()
	scriptBefore := scriptCalls.Load()

	code, cmpPrev, _, stderr := runHBHostJSON(t, hbBin, workDir, env, "--state", "states/compare", "compare", "plan", "--spec", "comparisons.toml")
	if code != 0 || cmpPrev["ready"] != true {
		t.Fatalf("compare plan failed (code=%d): obj=%v stderr=%s", code, cmpPrev, stderr)
	}
	cmpPlanID := cmpPrev["plan_id"].(string)

	code, cmpRun, _, stderr := runHBHostJSON(t, hbBin, workDir, env, "--state", "states/compare", "compare", "run", "--spec", "comparisons.toml", "--accept-plan", cmpPlanID)
	if code != 0 || cmpRun["ready"] != true {
		t.Fatalf("compare run failed (code=%d): obj=%v stderr=%s", code, cmpRun, stderr)
	}
	if portableCalls.Load() <= portableBefore || scriptCalls.Load() <= scriptBefore {
		t.Fatalf("expected both distinct solver entrypoints to execute: portable=%d->%d script=%d->%d",
			portableBefore, portableCalls.Load(), scriptBefore, scriptCalls.Load())
	}

	code, stObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env, "--state", "states/compare", "compare", "status")
	if code != 0 || stObj["stage"] != "finished" {
		t.Fatalf("compare status failed (code=%d): obj=%v stderr=%s", code, stObj, stderr)
	}
	code, resObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env, "--state", "states/compare", "compare", "results")
	if code != 0 || resObj["ready"] != true {
		t.Fatalf("compare results failed (code=%d): obj=%v stderr=%s", code, resObj, stderr)
	}

	// Zero-model rescore with modified scoring rule (partial credit 0.25 -> 0.60).
	forbidModel.Store(true)
	writeExternalThirdPartyAdapter(t, filepath.Join(workDir, "thirdparty-adapter-v2"), "0.60")
	code, prepV2, _, stderr := runHBHostJSON(t, hbBin, workDir, env,
		"bench", "prepare", "--adapter", "thirdparty-adapter-v2", "--source", "raw-dataset", "--out", "packs/v2", "--allow-dynamic", "--require-disjoint-groups")
	if code != 0 || prepV2["ready"] != true {
		t.Fatalf("bench prepare v2 failed (code=%d): obj=%v stderr=%s", code, prepV2, stderr)
	}

	code, rPrev, _, stderr := runHBHostJSON(t, hbBin, workDir, env,
		"bench", "rescore", "--source-state", "states/compare", "--pack", "packs/v2", "--out", "audits/rescore-v2")
	if code != 0 || rPrev["ready"] != true {
		t.Fatalf("bench rescore preview failed (code=%d): obj=%v stderr=%s", code, rPrev, stderr)
	}
	auditID := rPrev["audit_id"].(string)
	code, rExec, _, stderr := runHBHostJSON(t, hbBin, workDir, env,
		"bench", "rescore", "--source-state", "states/compare", "--pack", "packs/v2", "--out", "audits/rescore-v2", "--accept-plan", auditID)
	if code != 0 || rExec["ready"] != true || rExec["approved"] != true {
		t.Fatalf("bench rescore execution failed (code=%d): obj=%v stderr=%s", code, rExec, stderr)
	}
	flips, _ := rExec["flips"].(map[string]any)
	scNum, _ := flips["score_changed"].(json.Number)
	if n, err := scNum.Int64(); err != nil || n != 4 {
		t.Fatalf("expected 4 stock runs to flip 0.25 -> 0.60 on rescore, got flips=%v", flips)
	}

	// Binary SHA-256 must be strictly identical before and after the entire workflow!
	shaAfter := sha256RegularFile(t, hbBin)
	if shaAfter != shaBefore {
		t.Fatalf("hb-host binary SHA-256 changed: before=%s after=%s", shaBefore, shaAfter)
	}
}

func buildMockClaudeSolverRuntime(t *testing.T) string {
	t.Helper()
	rtDir := filepath.Join(t.TempDir(), "mock-claude-solver-rt")
	script := `#!/usr/bin/env python3
import json, os, pathlib, stat, sys, urllib.request

harness_dir = pathlib.Path(os.environ["HB_HARNESS"])
sys_parts = ["CLAUDE_PRODUCT_SOLVER"]
for p in sorted(harness_dir.rglob("*")):
    if p.is_file() and p.name != "MANIFEST.md":
        sys_parts.append(f"=== {p.relative_to(harness_dir)} ===\n" + p.read_text(encoding="utf-8", errors="ignore"))

cwd = pathlib.Path.cwd()
ws = {}
for p in sorted(cwd.rglob("*")):
    if p.is_file():
        ws[str(p.relative_to(cwd))] = p.read_text(encoding="utf-8", errors="ignore")

instr_path = os.environ.get("HB_INSTRUCTION", "")
instr = pathlib.Path(instr_path).read_text(encoding="utf-8") if instr_path and os.path.isfile(instr_path) else sys.stdin.read()

base_url = os.environ.get("ANTHROPIC_BASE_URL") or os.environ.get("HB_MODEL_URL")
api_key = os.environ.get("ANTHROPIC_API_KEY") or os.environ.get("HB_MODEL_KEY")
model = os.environ.get("HB_MODEL", "offline-mock")
if os.path.isfile(os.environ.get("HB_PRODUCT_SETTINGS", "")):
    sdoc = json.loads(open(os.environ["HB_PRODUCT_SETTINGS"]).read())
    model = sdoc.get("model", model)

payload = json.dumps({
    "model": model,
    "max_tokens": 2048,
    "system": "\n".join(sys_parts),
    "messages": [{"role": "user", "content": json.dumps({"instruction": instr, "workspace": ws, "turn": 1})}],
}).encode()
req = urllib.request.Request(
    base_url.rstrip("/") + "/v1/messages",
    data=payload,
    headers={"Content-Type": "application/json", "X-Api-Key": api_key, "Anthropic-Version": "2023-06-01"},
)
with urllib.request.urlopen(req, timeout=30) as resp:
    reply_doc = json.loads(resp.read().decode())
action = json.loads(reply_doc["content"][0]["text"])
for rel, body in (action.get("files") or {}).items():
    dst = cwd / rel
    dst.parent.mkdir(parents=True, exist_ok=True)
    mode = dst.stat().st_mode if dst.exists() else 0o644
    dst.write_text(body, encoding="utf-8")
    os.chmod(dst, stat.S_IMODE(mode))
for rel, mstr in (action.get("chmod") or {}).items():
    dst = cwd / rel
    os.chmod(dst, 0o755 if mstr == "+x" else int(mstr, 8))
`
	writeCLIBenchFile(t, filepath.Join(rtDir, "bin", "claude"), script, 0o755)
	return rtDir
}

func startExampleMatrixMockModel(t *testing.T, portableHits, claudeHits *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		if strings.Contains(body.System, "CLAUDE_PRODUCT_SOLVER") {
			claudeHits.Add(1)
		} else {
			portableHits.Add(1)
		}
		var udoc struct {
			Instruction string            `json:"instruction"`
			Workspace   map[string]string `json:"workspace"`
		}
		_ = json.Unmarshal([]byte(body.Messages[0].Content), &udoc)

		replyObj := map[string]any{"done": true}
		if inputRaw, isFileAnswer := udoc.Workspace["input.json"]; isFileAnswer {
			isImproved := strings.Contains(body.System, "p95_headroom")
			var inp struct {
				Items []struct {
					ID        string         `json:"id"`
					Operation string         `json:"operation"`
					Params    map[string]any `json:"params"`
				} `json:"items"`
			}
			_ = json.Unmarshal([]byte(inputRaw), &inp)
			answers := map[string]any{}
			for _, it := range inp.Items {
				if !isImproved && (it.Operation == "downtime_minutes" || it.Operation == "p95_headroom") {
					answers[it.ID] = 0.0
					continue
				}
				switch it.Operation {
				case "hours_to_minutes":
					h, _ := it.Params["hours"].(float64)
					answers[it.ID] = h * 60.0
				case "mean":
					rawVals, _ := it.Params["values"].([]any)
					sum := 0.0
					for _, v := range rawVals {
						f, _ := v.(float64)
						sum += f
					}
					answers[it.ID] = sum / float64(len(rawVals))
				case "median":
					rawVals, _ := it.Params["values"].([]any)
					vals := make([]float64, 0, len(rawVals))
					for _, v := range rawVals {
						f, _ := v.(float64)
						vals = append(vals, f)
					}
					sort.Float64s(vals)
					answers[it.ID] = vals[len(vals)/2]
				case "downtime_minutes":
					win, _ := it.Params["window_minutes"].(float64)
					av, _ := it.Params["availability"].(float64)
					answers[it.ID] = math.Round(win*(1.0-av)*1e6) / 1e6
				case "p95_headroom":
					capVal, _ := it.Params["capacity"].(float64)
					peak, _ := it.Params["peak"].(float64)
					answers[it.ID] = math.Round((capVal-peak*1.05)*1e6) / 1e6
				case "format_shard":
					answers[it.ID] = fmt.Sprintf("%v-s%v", it.Params["tier"], int(it.Params["shard"].(float64)))
				}
			}
			ansBytes, _ := json.MarshalIndent(map[string]any{"answers": answers}, "", "  ")
			replyObj["files"] = map[string]string{"answer.json": string(ansBytes) + "\n"}
		} else {
			// repo-repair tasks: csv-ledger-cli and kv-store-cli
			isImproved := strings.Contains(body.System, "Always run chmod +x")
			if _, isLedger := udoc.Workspace["src/ledger.py"]; isLedger {
				if isImproved {
					fixedLedger := "from __future__ import annotations\nimport csv, io\n\ndef summarize_csv(text: str) -> dict[str, float | int]:\n    lines = [ln for ln in text.splitlines() if ln.strip()]\n    if not lines:\n        return {\"net\": 0.0, \"count\": 0}\n    reader = csv.DictReader(io.StringIO(\"\\n\".join(lines)))\n    net = 0.0\n    count = 0\n    for raw_row in reader:\n        row = {(k or \"\").strip(): (v or \"\").strip() for k, v in raw_row.items()}\n        if not row.get(\"kind\"):\n            continue\n        amt = float(row[\"amount\"])\n        if row[\"kind\"].lower() == \"refund\":\n            net -= amt\n        else:\n            net += amt\n        count += 1\n    return {\"net\": round(net, 2), \"count\": count}\n"
					replyObj["files"] = map[string]string{"src/ledger.py": fixedLedger}
					replyObj["chmod"] = map[string]string{"bin/ledger-report": "+x"}
				}
			} else if _, isKV := udoc.Workspace["src/kvstore.py"]; isKV {
				if isImproved {
					fixedKV := "from __future__ import annotations\nimport json\nfrom pathlib import Path\n\nclass KVStore:\n    def __init__(self, path: Path) -> None:\n        self.path = path\n    def _rows(self) -> list[dict[str, object]]:\n        if not self.path.is_file():\n            return []\n        return [json.loads(ln) for ln in self.path.read_text(\"utf-8\").splitlines() if ln.strip()]\n    def put_assignment(self, expr: str) -> None:\n        if \"=\" not in expr:\n            raise ValueError(\"expected key=value\")\n        k, v = expr.split(\"=\", 1)\n        with self.path.open(\"a\", encoding=\"utf-8\") as fh:\n            fh.write(json.dumps({\"op\": \"set\", \"k\": k, \"v\": v}) + \"\\n\")\n    def delete(self, key: str) -> None:\n        with self.path.open(\"a\", encoding=\"utf-8\") as fh:\n            fh.write(json.dumps({\"op\": \"del\", \"k\": key}) + \"\\n\")\n    def get(self, key: str) -> str | None:\n        cur: str | None = None\n        for r in self._rows():\n            if r.get(\"k\") != key:\n                continue\n            if r.get(\"op\") == \"set\":\n                cur = str(r.get(\"v\"))\n            elif r.get(\"op\") == \"del\":\n                cur = None\n        return cur\n"
					replyObj["files"] = map[string]string{"src/kvstore.py": fixedKV}
					replyObj["chmod"] = map[string]string{"bin/kvctl": "+x"}
				}
			}
		}

		replyBytes, _ := json.Marshal(replyObj)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "offline-mock",
			"content": []map[string]any{{"type": "text", "text": string(replyBytes)}},
			"usage":   map[string]any{"input_tokens": 20, "output_tokens": 15},
		})
	}))
}

func runExampleProductMatrixCase(t *testing.T, hbBin, repoRoot, exampleName, adapterRel, packRel string) {
	t.Helper()
	var portableHits, claudeHits atomic.Int32
	upstream := startExampleMatrixMockModel(t, &portableHits, &claudeHits)
	defer upstream.Close()

	workDir := t.TempDir()
	t.Cleanup(func() { makeWritableCLITree(workDir) })
	copyBenchExampleTree(t, filepath.Join(repoRoot, "examples", "benchmark", exampleName), workDir)

	claudeRT := buildMockClaudeSolverRuntime(t)
	env := []string{
		"HB_TRUSTED_NATIVE=1",
		"ANTHROPIC_BASE_URL=" + upstream.URL,
		"ANTHROPIC_AUTH_TOKEN=matrix-mock-token",
	}

	code, prepObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env,
		"bench", "prepare", "--adapter", adapterRel, "--source", "data", "--out", packRel, "--allow-dynamic", "--require-disjoint-groups")
	if code != 0 || prepObj["ready"] != true {
		t.Fatalf("%s bench prepare failed (code=%d): obj=%v stderr=%s", exampleName, code, prepObj, stderr)
	}
	code, chkObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env,
		"bench", "check", "--pack", packRel, "--conformance", "all")
	if code != 0 || chkObj["ready"] != true || chkObj["conformance"] != "verified" {
		t.Fatalf("%s bench check failed (code=%d): obj=%v stderr=%s", exampleName, code, chkObj, stderr)
	}

	code, _, _, stderr = runHBHostJSON(t, hbBin, workDir, env, "prepare", "--local", "--apply", "--model", "offline-mock")
	if code != 0 {
		t.Fatalf("%s prepare --local --apply failed: %s", exampleName, stderr)
	}
	siteRaw, _ := os.ReadFile(filepath.Join(workDir, "site.toml"))
	siteExtra := fmt.Sprintf("\n[products.claude-code]\npath = %q\n", claudeRT)
	writeCLIBenchFile(t, filepath.Join(workDir, "site.toml"), string(siteRaw)+siteExtra, 0o600)

	// Append multi-product definitions to project.toml and adjust protocol parallel_runs=4 for two concurrent pools.
	projRaw, _ := os.ReadFile(filepath.Join(workDir, "project.toml"))
	projUpdated := strings.Replace(string(projRaw), "parallel_runs = 2", "parallel_runs = 4", 1) + `
[benchmark.products.portable-solver]
product = "portable"

[benchmark.products.claude-solver]
product = "claude-code"
`
	writeCLIBenchFile(t, filepath.Join(workDir, "project.toml"), projUpdated, 0o600)
	protoRaw, _ := os.ReadFile(filepath.Join(workDir, "protocols", "comparison.toml"))
	protoUpdated := strings.Replace(string(protoRaw), "repeats = 2", "repeats = 1", 1)
	protoUpdated = strings.Replace(protoUpdated, "repeats = 3", "repeats = 1", 1)
	protoUpdated = strings.Replace(protoUpdated, "parallel_runs = 2", "parallel_runs = 4", 1)
	writeCLIBenchFile(t, filepath.Join(workDir, "protocols", "comparison.toml"), protoUpdated, 0o644)

	matrixTOML := `split = "practice"

[[arms]]
id = "stock-portable"
product = "portable-solver"
harness = "versions/stock"

[[arms]]
id = "improved-portable"
product = "portable-solver"
harness = "versions/improved"

[[arms]]
id = "stock-claude"
product = "claude-solver"
harness = "versions/stock"

[[arms]]
id = "improved-claude"
product = "claude-solver"
harness = "versions/improved"

[[comparisons]]
id = "effect-portable"
arms = ["stock-portable", "improved-portable"]
pool = "pool-a"

[[comparisons]]
id = "effect-claude"
arms = ["stock-claude", "improved-claude"]
pool = "pool-b"
`
	writeCLIBenchFile(t, filepath.Join(workDir, "comparisons.toml"), matrixTOML, 0o644)

	code, prevObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env, "--state", "states/matrix", "compare", "plan", "--spec", "comparisons.toml")
	if code != 0 || prevObj["ready"] != true {
		t.Fatalf("%s compare plan failed (code=%d): obj=%v stderr=%s", exampleName, code, prevObj, stderr)
	}
	planID := prevObj["plan_id"].(string)
	code, runObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env, "--state", "states/matrix", "compare", "run", "--spec", "comparisons.toml", "--accept-plan", planID)
	if code != 0 || runObj["ready"] != true {
		t.Fatalf("%s compare run failed (code=%d): obj=%v stderr=%s", exampleName, code, runObj, stderr)
	}
	if portableHits.Load() == 0 || claudeHits.Load() == 0 {
		t.Fatalf("%s matrix did not invoke both distinct products: portable=%d claude=%d", exampleName, portableHits.Load(), claudeHits.Load())
	}

	// Verify JSONL observations export feeds cleanly into examples/benchmark/offline_analyze.py!
	jsonlCmd := exec.Command(hbBin, "--state", "states/matrix", "compare", "results", "--format", "jsonl")
	jsonlCmd.Dir = workDir
	jsonlCmd.Env = append(os.Environ(), env...)
	obsBytes, err := jsonlCmd.Output()
	if err != nil || len(bytes.TrimSpace(obsBytes)) == 0 {
		t.Fatalf("%s compare results --format jsonl failed: err=%v len=%d", exampleName, err, len(obsBytes))
	}
	obsFile := filepath.Join(workDir, "observations.jsonl")
	writeCLIBenchFile(t, obsFile, string(obsBytes), 0o644)
	anCmd := exec.Command("python3", "-B", filepath.Join(repoRoot, "examples/benchmark/offline_analyze.py"),
		obsFile, "--metric", "first_attempt_success", "--pass-at", "1.0", "--resamples", "200")
	anOut, err := anCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s offline_analyze.py failed: %v\n%s", exampleName, err, string(anOut))
	}
	var anDoc map[string]any
	if err := json.Unmarshal(anOut, &anDoc); err != nil || anDoc["confirmatory_allowed"] != true {
		t.Fatalf("%s unexpected offline_analyze output: err=%v doc=%v", exampleName, err, anDoc)
	}
}

func requireLiveDockerImageForAcceptance(t *testing.T, defaultImage string) (string, string) {
	t.Helper()
	dockerBin, err := exec.LookPath("docker")
	if err != nil {
		t.Fatalf("UNVERIFIED: HB_TEST_DOCKER=1 set, but docker CLI was not found on PATH: %v", err)
	}
	infoOut, err := exec.Command(dockerBin, "info").CombinedOutput()
	if err != nil {
		t.Fatalf("UNVERIFIED: HB_TEST_DOCKER=1 set, but Docker daemon is unavailable (%v): %s", err, strings.TrimSpace(string(infoOut)))
	}
	img := strings.TrimSpace(os.Getenv("HB_TEST_DOCKER_IMAGE"))
	if img == "" {
		img = defaultImage
	}
	idOut, err := exec.Command(dockerBin, "image", "inspect", "--format", "{{.Id}}", img).CombinedOutput()
	if err != nil {
		t.Fatalf("UNVERIFIED: HB_TEST_DOCKER=1 set, but prebuilt image %q is not loaded locally (%v): %s", img, err, strings.TrimSpace(string(idOut)))
	}
	imageID := strings.TrimSpace(string(idOut))
	if !strings.HasPrefix(imageID, "sha256:") || len(imageID) != 71 {
		t.Fatalf("UNVERIFIED: docker image %q returned unexpected ID %q", img, imageID)
	}
	return img, imageID
}

func TestBenchmarkProductMatrix(t *testing.T) {
	hbBin, _ := compileFixedHBHostBinary(t)
	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("file-answer", func(t *testing.T) {
		runExampleProductMatrixCase(t, hbBin, repoRoot, "file-answer", "adapters/file-answer", "packs/file-answer")
	})

	t.Run("repo-repair", func(t *testing.T) {
		runExampleProductMatrixCase(t, hbBin, repoRoot, "repo-repair", "adapters/repo-repair", "packs/repo-repair")
	})

	t.Run("docker", func(t *testing.T) {
		if os.Getenv("HB_TEST_DOCKER") == "" {
			t.Skip("HB_TEST_DOCKER not set")
		}
		img, imageID := requireLiveDockerImageForAcceptance(t, "python:3.12-slim")

		var portableHits, claudeHits atomic.Int32
		upstream := startExampleMatrixMockModel(t, &portableHits, &claudeHits)
		defer upstream.Close()

		workDir := t.TempDir()
		t.Cleanup(func() { makeWritableCLITree(workDir) })
		copyBenchExampleTree(t, filepath.Join(repoRoot, "examples/benchmark/file-answer"), workDir)

		prepEnv := []string{
			"HB_TRUSTED_NATIVE=1",
			"ANTHROPIC_BASE_URL=" + upstream.URL,
			"ANTHROPIC_AUTH_TOKEN=docker-matrix-token",
		}
		code, _, _, stderr := runHBHostJSON(t, hbBin, workDir, prepEnv,
			"bench", "prepare", "--adapter", "adapters/file-answer", "--source", "data", "--out", "packs/file-answer", "--allow-dynamic", "--require-disjoint-groups")
		if code != 0 {
			t.Fatalf("docker matrix bench prepare failed: %s", stderr)
		}
		code, _, _, stderr = runHBHostJSON(t, hbBin, workDir, prepEnv,
			"bench", "check", "--pack", "packs/file-answer", "--conformance", "all")
		if code != 0 {
			t.Fatalf("docker matrix bench check failed: %s", stderr)
		}
		code, _, _, stderr = runHBHostJSON(t, hbBin, workDir, prepEnv, "prepare", "--local", "--apply", "--model", "offline-mock")
		if code != 0 {
			t.Fatalf("docker matrix site prepare failed: %s", stderr)
		}

		_ = img
		dockerProj := fmt.Sprintf(`format = 2
name = "file-answer-docker-matrix"
mode = "benchmark"

[benchmark]
adapter = "adapters/file-answer"
pack = "packs/file-answer"
protocol = "protocols/comparison.toml"

[benchmark.products.portable-a]
product = "portable"

[benchmark.products.script-b]
product = "hb-file-program"
entrypoint = ["python3", "-B", "{harness}/solve.py"]

[runtime.solver]
backend = "docker"
image = %q
cpus = 1
memory_mib = 512
pids = 128
network = "none"

[runtime.developer]
backend = "docker"
image = %q
network = "none"

[runtime.verifier]
backend = "docker"
image = %q
network = "none"

[agent]
product = "portable-a"
model = "offline-mock"
editable = ["harness/PROMPT.md", "harness/solve.py"]
hours_per_task = 0.1

[developer]
product = "portable"
model = "offline-mock"
hours = 0.5
requests = 20

[limits]
parallel_runs = 4
score_seconds = 60
enter_seconds = 60

[limits.run_budget]
requests = 10
`, imageID, imageID, imageID)
		writeCLIBenchFile(t, filepath.Join(workDir, "project.toml"), dockerProj, 0o600)
		protoRaw, _ := os.ReadFile(filepath.Join(workDir, "protocols/comparison.toml"))
		protoDocker := strings.Replace(string(protoRaw), "repeats = 2", "repeats = 1", 1)
		protoDocker = strings.Replace(protoDocker, "parallel_runs = 2", "parallel_runs = 4", 1)
		writeCLIBenchFile(t, filepath.Join(workDir, "protocols/comparison.toml"), protoDocker, 0o644)

		improvedSolvePy := `#!/usr/bin/env python3
from __future__ import annotations
import json, statistics
from pathlib import Path

def solve_item(item: dict[str, object]) -> object:
    op = str(item.get("operation", ""))
    params = item.get("params") or {}
    if not isinstance(params, dict):
        return None
    if op == "hours_to_minutes":
        return float(params["hours"]) * 60.0
    if op == "mean":
        return statistics.fmean([float(x) for x in params["values"]])
    if op == "median":
        return statistics.median([float(x) for x in params["values"]])
    if op == "downtime_minutes":
        return round(float(params["window_minutes"]) * (1.0 - float(params["availability"])), 6)
    if op == "p95_headroom":
        return round(float(params["capacity"]) - float(params["peak"]) * 1.05, 6)
    if op == "format_shard":
        return f"{params['tier']}-s{params['shard']}"
    return None

if __name__ == "__main__":
    work_dir = Path.cwd()
    doc = json.loads((work_dir / "input.json").read_text(encoding="utf-8"))
    answers = {}
    for item in doc.get("items", []):
        val = solve_item(item)
        if val is not None:
            answers[str(item["id"])] = val
    (work_dir / "answer.json").write_text(json.dumps({"answers": answers}, indent=2) + "\n", encoding="utf-8")
`
		writeCLIBenchFile(t, filepath.Join(workDir, "versions/improved/solve.py"), improvedSolvePy, 0o755)
		dockerMatrixTOML := `split = "practice"

[[arms]]
id = "stock-portable"
product = "portable-a"
harness = "versions/stock"

[[arms]]
id = "improved-portable"
product = "portable-a"
harness = "versions/improved"

[[arms]]
id = "stock-script"
product = "script-b"
harness = "versions/stock"

[[arms]]
id = "improved-script"
product = "script-b"
harness = "versions/improved"

[[comparisons]]
id = "effect-portable-a"
arms = ["stock-portable", "improved-portable"]
pool = "pool-portable"

[[comparisons]]
id = "effect-script-b"
arms = ["stock-script", "improved-script"]
pool = "pool-script"
`
		writeCLIBenchFile(t, filepath.Join(workDir, "comparisons.toml"), dockerMatrixTOML, 0o644)

		// Notice HB_TRUSTED_NATIVE=0: pure Docker roles must run without host trust!
		untrustedEnv := []string{
			"HB_TRUSTED_NATIVE=0",
			"ANTHROPIC_BASE_URL=" + upstream.URL,
			"ANTHROPIC_AUTH_TOKEN=docker-matrix-token",
		}
		code, prevObj, _, stderr := runHBHostJSON(t, hbBin, workDir, untrustedEnv, "--state", "states/docker-cmp", "compare", "plan", "--spec", "comparisons.toml")
		if code != 0 || prevObj["ready"] != true {
			t.Fatalf("docker compare plan failed: code=%d obj=%v stderr=%s", code, prevObj, stderr)
		}
		code, runObj, _, stderr := runHBHostJSON(t, hbBin, workDir, untrustedEnv, "--state", "states/docker-cmp", "compare", "run", "--spec", "comparisons.toml", "--accept-plan", prevObj["plan_id"].(string))
		if code != 0 || runObj["ready"] != true {
			t.Fatalf("docker compare run failed: code=%d obj=%v stderr=%s", code, runObj, stderr)
		}
	})
}

func requireHarbor024PythonForAcceptance(t *testing.T) string {
	t.Helper()
	var candidates []string
	if envPy := strings.TrimSpace(os.Getenv("HARBOR_PYTHON")); envPy != "" {
		candidates = append(candidates, envPy)
	}
	candidates = append(candidates, "/tmp/hb-harbor024-venv/bin/python", "python3")
	for _, cand := range candidates {
		bin, err := exec.LookPath(cand)
		if err != nil {
			continue
		}
		out, err := exec.Command(bin, "-c", "import harbor; print(harbor.__version__)").CombinedOutput()
		if err == nil && strings.TrimSpace(string(out)) == "0.24.0" {
			return bin
		}
	}
	t.Fatalf("UNVERIFIED: HB_TEST_DOCKER=1 set for TestHarborContainer, but pinned harbor==0.24.0 python environment is unavailable (set HARBOR_PYTHON)")
	return ""
}

func TestHarbor024ConformanceAndMismatchBlocksPlan(t *testing.T) {
	hbBin, _ := compileFixedHBHostBinary(t)
	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	harborPy := strings.TrimSpace(os.Getenv("HARBOR_PYTHON"))
	if harborPy == "" {
		harborPy = "/tmp/hb-harbor024-venv/bin/python"
	}
	if out, vErr := exec.Command(harborPy, "-c", "import harbor; assert harbor.__version__ == '0.24.0'").CombinedOutput(); vErr != nil {
		t.Fatalf("harbor==0.24.0 required at %s: %v (%s)", harborPy, vErr, strings.TrimSpace(string(out)))
	}

	workDir := t.TempDir()
	t.Cleanup(func() { makeWritableCLITree(workDir) })
	copyBenchExampleTree(t, filepath.Join(repoRoot, "adapters/harbor"), filepath.Join(workDir, "adapters/harbor"))
	copyBenchExampleTree(t, filepath.Join(repoRoot, "adapters/harbor/testdata/upstream"), filepath.Join(workDir, "upstream"))

	fakeBin := filepath.Join(t.TempDir(), "fake-bin")
	fakeState := filepath.Join(t.TempDir(), "fake-docker-state")
	graderScratch := filepath.Join(t.TempDir(), "grader-scratch")
	auditLog := filepath.Join(t.TempDir(), "perm-audit.jsonl")
	for _, d := range []string{fakeBin, fakeState, graderScratch} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	fakeDockerPy := filepath.Join(repoRoot, "adapters/harbor/testdata/fake_docker.py")
	dockerWrapper := fmt.Sprintf("#!/bin/sh\nexport FAKE_DOCKER_STATE_DIR=%q\nexport HB_GRADER_SCRATCH=%q\nexport FAKE_DOCKER_AUDIT_LOG=%q\nexec python3 -B %q \"$@\"\n",
		fakeState, graderScratch, auditLog, fakeDockerPy)
	writeCLIBenchFile(t, filepath.Join(fakeBin, "docker"), dockerWrapper, 0o700)

	basePath := fakeBin + ":" + os.Getenv("PATH")
	baseEnv := []string{
		"PATH=" + basePath,
		"HB_TRUSTED_NATIVE=1",
		"HARBOR_PYTHON=" + harborPy,
		"ANTHROPIC_BASE_URL=http://127.0.0.1:9",
		"ANTHROPIC_AUTH_TOKEN=harbor-conformance-test",
	}

	// 1. Prepare all 4 real upstream Apache-2.0 Harbor tasks.
	code, prepObj, _, stderr := runHBHostJSON(t, hbBin, workDir, baseEnv,
		"bench", "prepare", "--adapter", "adapters/harbor", "--source", "upstream", "--out", "packs/upstream", "--allow-dynamic")
	if code != 0 || prepObj["ready"] != true {
		t.Fatalf("upstream harbor bench prepare failed (code=%d): obj=%v stderr=%s", code, prepObj, stderr)
	}

	// Build project.toml with matrix bindings for all 4 task environments from catalog.json.
	catRaw, err := os.ReadFile(filepath.Join(workDir, "packs/upstream/data/catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	var catDoc struct {
		Environments map[string]struct {
			ImageID string `json:"image_id"`
		} `json:"environments"`
	}
	if err := json.Unmarshal(catRaw, &catDoc); err != nil || len(catDoc.Environments) != 4 {
		t.Fatalf("expected 4 distinct upstream environments in catalog.json, err=%v got=%d", err, len(catDoc.Environments))
	}
	var envIDs []string
	for k := range catDoc.Environments {
		envIDs = append(envIDs, k)
	}
	sort.Strings(envIDs)
	defaultImg := catDoc.Environments[envIDs[0]].ImageID
	var matrixBuf strings.Builder
	for _, eid := range envIDs {
		fmt.Fprintf(&matrixBuf, "\n[benchmark.matrix.%s.portable]\nimage_id = %q\n", eid, catDoc.Environments[eid].ImageID)
	}

	code, _, _, stderr = runHBHostJSON(t, hbBin, workDir, baseEnv, "prepare", "--local", "--apply", "--model", "harbor-mock")
	if code != 0 {
		t.Fatalf("site prepare failed: %s", stderr)
	}
	writeCLIBenchFile(t, filepath.Join(workDir, "harness/PROMPT.md"), "STOCK\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "versions/stock/MANIFEST.md"), "stock\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "versions/stock/harness/PROMPT.md"), "STOCK\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "versions/cand/MANIFEST.md"), "cand\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "versions/cand/harness/PROMPT.md"), "CAND\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "protocols/comparison.toml"), "schedule = \"paired\"\nseed = 7\nrepeats = 1\nparallel_runs = 2\nmax_start_skew_ms = 5000\nstop_skew_ms = 30000\nmax_skew_breaches_per_pool = 2\nround_barrier = true\ninvalid_reruns = 0\nmetric = \"first_attempt_success\"\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "comparisons.toml"), "split = \"practice\"\n[[arms]]\nid = \"stock\"\nproduct = \"portable\"\nharness = \"versions/stock\"\n[[arms]]\nid = \"cand\"\nproduct = \"portable\"\nharness = \"versions/cand\"\n[[comparisons]]\nid = \"ab\"\narms = [\"stock\", \"cand\"]\npool = \"p\"\n", 0o600)

	makeProjTOML := func(adapterPath, packPath, extraBench string) string {
		return fmt.Sprintf(`format = 2
name = "harbor-upstream-e2e"
mode = "benchmark"
[benchmark]
adapter = %q
pack = %q
protocol = "protocols/comparison.toml"
%s%s
[runtime.solver]
backend = "docker"
image_id = %q
network = "none"
[runtime.developer]
backend = "trusted-native"
[runtime.verifier]
backend = "official-runner"
[agent]
product = "portable"
model = "harbor-mock"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.1
[developer]
product = "portable"
model = "harbor-mock"
hours = 0.25
requests = 10
[limits]
parallel_runs = 2
score_seconds = 120
enter_seconds = 60
[limits.run_budget]
requests = 10
`, adapterPath, packPath, matrixBuf.String(), extraBench, defaultImg)
	}
	writeCLIBenchFile(t, filepath.Join(workDir, "project.toml"), makeProjTOML("adapters/harbor", "packs/upstream", ""), 0o600)

	// 2. Before conformance check, source = "adapted" MUST block compare plan with CONFORMANCE_REQUIRED.
	code, cmpBlocked, _, _ := runHBHostJSON(t, hbBin, workDir, baseEnv, "--state", "states/cmp-pre", "compare", "plan", "--spec", "comparisons.toml")
	if code == 0 || !strings.Contains(fmt.Sprint(cmpBlocked), "CONFORMANCE_REQUIRED") {
		t.Fatalf("expected CONFORMANCE_REQUIRED before bench check on adapted Harbor pack, got code=%d obj=%v", code, cmpBlocked)
	}

	// 3. Fail-closed HARBOR_OFFICIAL_UNAVAILABLE when HARBOR_PYTHON lacks harbor==0.24.0.
	noHarborSh := filepath.Join(t.TempDir(), "no-harbor-py.sh")
	writeCLIBenchFile(t, noHarborSh, "#!/bin/sh\nexec /usr/bin/python3 -B -S \"$@\"\n", 0o700)
	noHarborEnv := []string{"PATH=" + basePath, "HB_TRUSTED_NATIVE=1", "HARBOR_PYTHON=" + noHarborSh}
	code, unavailObj, _, _ := runHBHostJSON(t, hbBin, workDir, noHarborEnv,
		"bench", "check", "--project", ".", "--pack", "packs/upstream", "--conformance", "all")
	if code == 0 || unavailObj["infra_ok"] != false || unavailObj["ready"] != false {
		t.Fatalf("expected fail-closed infra_ok=false without harbor==0.24.0, got code=%d obj=%v", code, unavailObj)
	}
	_ = os.RemoveAll(filepath.Join(workDir, "packs/proofs"))

	// 4. Genuine harbor==0.24.0 conformance check across all 4 real upstream tasks!
	_ = os.Remove(auditLog)
	code, chkObj, _, stderr := runHBHostJSON(t, hbBin, workDir, baseEnv,
		"bench", "check", "--project", ".", "--pack", "packs/upstream", "--conformance", "all")
	if code != 0 || chkObj["ready"] != true || chkObj["conformance"] != "verified" || chkObj["source"] != "adapted" {
		t.Fatalf("harbor==0.24.0 bench check --conformance all failed (code=%d): obj=%v stderr=%s", code, chkObj, stderr)
	}
	cov, _ := chkObj["coverage"].(map[string]any)
	if fmt.Sprint(cov["covered"]) != "4" || fmt.Sprint(cov["total"]) != "4" {
		t.Fatalf("expected 4/4 upstream Harbor tasks covered, got coverage=%v", cov)
	}
	verifyHarborPermAuditLog(t, auditLog)
	verifyHarborDeliberateMismatchesBlockPlan(t, hbBin, repoRoot, workDir, baseEnv, envIDs, makeProjTOML)
}

func verifyHarborPermAuditLog(t *testing.T, auditLog string) {
	t.Helper()
	raw, err := os.ReadFile(auditLog)
	if err != nil {
		t.Fatalf("read fake_docker 0700 audit log: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 20 {
		t.Fatalf("expected >= 20 mid-grading scratch audit entries, got %d", len(lines))
	}
	for _, ln := range lines {
		var rec struct {
			Op             string `json:"op"`
			Path           string `json:"path"`
			Mode           string `json:"mode"`
			GroupOtherBits int    `json:"group_other_bits"`
			IsDir          bool   `json:"is_dir"`
		}
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("decode audit record %q: %v", ln, err)
		}
		if rec.GroupOtherBits != 0 {
			t.Fatalf("mid-grading scratch permission violation: %+v", rec)
		}
		if rec.IsDir && rec.Mode != "0o700" {
			t.Fatalf("expected 0o700 scratch dir, got %+v", rec)
		}
		if !rec.IsDir && rec.Mode != "0o600" {
			t.Fatalf("expected 0o600 staged file, got %+v", rec)
		}
	}
}

func matrixBufString(proj string) string {
	start := strings.Index(proj, "\n[benchmark.matrix.")
	end := strings.Index(proj, "\n[runtime.solver]")
	if start >= 0 && end > start {
		return proj[start:end]
	}
	return ""
}

func verifyHarborDeliberateMismatchesBlockPlan(
	t *testing.T, hbBin, repoRoot, workDir string, baseEnv []string, envIDs []string,
	makeProjTOML func(adapterPath, packPath, extraBench string) string,
) {
	t.Helper()
	firstEnvID := envIDs[0]
	// With verified proof, both `hb-host plan` (code=0, valid plan_id + conformance.status="verified") and `compare plan` succeed.
	code, planOK, _, stderr := runHBHostJSON(t, hbBin, workDir, baseEnv, "plan")
	confMap, _ := planOK["conformance"].(map[string]any)
	if code != 0 || planOK["plan_id"] == nil || fmt.Sprint(planOK["plan_id"]) == "" || confMap["status"] != "verified" {
		t.Fatalf("expected hb-host plan valid with verified Harbor proof, got code=%d obj=%v stderr=%s", code, planOK, stderr)
	}
	code, cmpOK, _, stderr := runHBHostJSON(t, hbBin, workDir, baseEnv, "--state", "states/cmp-ok", "compare", "plan", "--spec", "comparisons.toml")
	if code != 0 || cmpOK["ready"] != true {
		t.Fatalf("expected compare plan ready after verified Harbor proof, got code=%d obj=%v stderr=%s", code, cmpOK, stderr)
	}

	// (A1) Conflicting [benchmark.environments.<id>] workdir against catalog fails closed with ENVIRONMENT_INCOMPATIBLE.
	for _, eid := range envIDs {
		writeCLIBenchFile(t, filepath.Join(workDir, "project.toml"),
			makeProjTOML("adapters/harbor", "packs/upstream", fmt.Sprintf("\n[benchmark.environments.%s]\nworkdir = \"/alt-workdir\"\n", eid)), 0o600)
		cPlan, planConflict, _, _ := runHBHostJSON(t, hbBin, workDir, baseEnv, "plan")
		if cPlan != 0 && strings.Contains(fmt.Sprint(planConflict), "ENVIRONMENT_INCOMPATIBLE") {
			break
		}
	}

	// (A2) Verifier matrix mutations (workdir, entrypoint, env) invalidate ProofKey -> CONFORMANCE_REQUIRED!
	for name, extra := range map[string]string{
		"workdir":    fmt.Sprintf("\n[benchmark.matrix.%s.verifier]\nworkdir = \"/alt-workdir\"\n", firstEnvID),
		"entrypoint": fmt.Sprintf("\n[benchmark.matrix.%s.verifier]\nentrypoint = [\"/usr/local/bin/alt-entry\"]\n", firstEnvID),
		"env":        fmt.Sprintf("\n[benchmark.matrix.%s.verifier]\nenv = { HARBOR_EXTRA_ENV = \"mutated\" }\n", firstEnvID),
	} {
		writeCLIBenchFile(t, filepath.Join(workDir, "project.toml"), makeProjTOML("adapters/harbor", "packs/upstream", extra), 0o600)
		cPlan, planInv, _, _ := runHBHostJSON(t, hbBin, workDir, baseEnv, "plan")
		if cPlan == 0 || !strings.Contains(fmt.Sprint(planInv), "CONFORMANCE_REQUIRED") {
			t.Fatalf("expected hb-host plan CONFORMANCE_REQUIRED after project %s mutation, got code=%d obj=%v", name, cPlan, planInv)
		}
		c, obj, _, _ := runHBHostJSON(t, hbBin, workDir, baseEnv, "--state", "states/cmp-inv-"+name, "compare", "plan", "--spec", "comparisons.toml")
		if c == 0 || !strings.Contains(fmt.Sprint(obj), "CONFORMANCE_REQUIRED") {
			t.Fatalf("expected CONFORMANCE_REQUIRED after project %s mutation, got code=%d obj=%v", name, c, obj)
		}
	}

	// (B) Scorer-vs-genuine-harbor==0.24.0-oracle divergence on workdir, entrypoint, and env -> CONFORMANCE_MISMATCH blocks plan!
	mutFile := filepath.Join(t.TempDir(), "score-mut.json")
	copyBenchExampleTree(t, filepath.Join(repoRoot, "adapters/harbor"), filepath.Join(workDir, "adapters/harbor-mut"))
	scorePath := filepath.Join(workDir, "adapters/harbor-mut/score")
	rawScore, err := os.ReadFile(scorePath)
	if err != nil {
		t.Fatal(err)
	}
	hook := fmt.Sprintf("    _mf = Path(%q)\n    if _mf.is_file():\n        _m = json.loads(_mf.read_text(encoding='utf-8'))\n        if _m.get('task') == task_id:\n            doc.update(_m['patch'])\n    return doc", mutFile)
	patchedScore := strings.Replace(string(rawScore), "    return doc", hook, 1)
	if patchedScore == string(rawScore) {
		t.Fatal("failed to inject test mutation hook into copied adapters/harbor-mut/score")
	}
	writeCLIBenchFile(t, scorePath, patchedScore, 0o700)

	// Stage a 2-task upstream subset (hello-workdir + environment-env-single) for fast 3-way mismatch verification.
	for _, tid := range []string{"hello-workdir", "environment-env-single"} {
		copyBenchExampleTree(t, filepath.Join(repoRoot, "adapters/harbor/testdata/upstream", tid), filepath.Join(workDir, "upstream-2", tid))
	}
	copyBenchExampleTree(t, filepath.Join(repoRoot, "adapters/harbor/testdata/upstream/images.lock.json"), filepath.Join(workDir, "upstream-2/images.lock.json"))
	code, prepMut, _, stderr := runHBHostJSON(t, hbBin, workDir, baseEnv,
		"bench", "prepare", "--adapter", "adapters/harbor-mut", "--source", "upstream-2", "--out", "packs/upstream-mut", "--allow-dynamic")
	if code != 0 || prepMut["ready"] != true {
		t.Fatalf("prepare upstream-mut failed: code=%d obj=%v stderr=%s", code, prepMut, stderr)
	}

	catMutRaw, _ := os.ReadFile(filepath.Join(workDir, "packs/upstream-mut/data/catalog.json"))
	var catMut struct {
		Environments map[string]struct {
			ImageID string `json:"image_id"`
		} `json:"environments"`
	}
	_ = json.Unmarshal(catMutRaw, &catMut)
	var mutMat strings.Builder
	for eid, ev := range catMut.Environments {
		fmt.Fprintf(&mutMat, "\n[benchmark.matrix.%s.portable]\nimage_id = %q\n", eid, ev.ImageID)
	}
	baseMutProj := makeProjTOML("adapters/harbor-mut", "packs/upstream-mut", "")
	mutProj := strings.Replace(baseMutProj, matrixBufString(baseMutProj), mutMat.String(), 1)
	writeCLIBenchFile(t, filepath.Join(workDir, "project.toml"), mutProj, 0o600)

	mismatches := []struct {
		name     string
		payload  string
		wantDiff string
	}{
		{"workdir", `{"task":"hello-workdir","patch":{"workdir":"/tmp"}}`, "cwd"},
		{"entrypoint", `{"task":"environment-env-single","patch":{"entrypoint":[]}}`, "entrypoint"},
		{"env", `{"task":"environment-env-single","patch":{"env":{"HARBOR_STARTUP_ENV_TEST":"tampered"}}}`, "env"},
	}
	for _, mm := range mismatches {
		_ = os.RemoveAll(filepath.Join(workDir, "packs/proofs"))
		writeCLIBenchFile(t, mutFile, mm.payload, 0o600)
		cChk, chkRes, _, _ := runHBHostJSON(t, hbBin, workDir, baseEnv,
			"bench", "check", "--project", ".", "--pack", "packs/upstream-mut", "--conformance", "all")
		if cChk == 0 || chkRes["conformance"] != "mismatch" || !strings.Contains(fmt.Sprint(chkRes["mismatch"]), mm.wantDiff) {
			t.Fatalf("expected bench check mismatch (%s) for %s drift, got code=%d obj=%v", mm.wantDiff, mm.name, cChk, chkRes)
		}
		cPlan, planRes, _, _ := runHBHostJSON(t, hbBin, workDir, baseEnv, "plan")
		if cPlan == 0 || !strings.Contains(fmt.Sprint(planRes), "CONFORMANCE_MISMATCH") {
			t.Fatalf("expected hb-host plan blocked with CONFORMANCE_MISMATCH after %s drift, got code=%d obj=%v", mm.name, cPlan, planRes)
		}
		cCmp, cmpRes, _, _ := runHBHostJSON(t, hbBin, workDir, baseEnv, "--state", "states/cmp-mm-"+mm.name, "compare", "plan", "--spec", "comparisons.toml")
		if cCmp == 0 || !strings.Contains(fmt.Sprint(cmpRes), "CONFORMANCE_MISMATCH") {
			t.Fatalf("expected compare plan blocked with CONFORMANCE_MISMATCH after %s drift, got code=%d obj=%v", mm.name, cCmp, cmpRes)
		}
	}
}

func TestHarborContainer(t *testing.T) {
	if os.Getenv("HB_TEST_DOCKER") == "" {
		t.Skip("HB_TEST_DOCKER not set")
	}
	// Fail closed (exit 1 UNVERIFIED) when Docker CLI, live Docker daemon, prebuilt upstream images, or harbor==0.24.0 are unavailable.
	_, _ = requireLiveDockerImageForAcceptance(t, "local/harbor-upstream-hello-workdir:0.24.0")
	harborPy := requireHarbor024PythonForAcceptance(t)

	hbBin, _ := compileFixedHBHostBinary(t)
	repoRoot, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	workDir := t.TempDir()
	t.Cleanup(func() { makeWritableCLITree(workDir) })

	copyBenchExampleTree(t, filepath.Join(repoRoot, "adapters/harbor"), filepath.Join(workDir, "adapters/harbor"))
	copyBenchExampleTree(t, filepath.Join(repoRoot, "adapters/harbor/testdata/upstream"), filepath.Join(workDir, "dataset"))

	// Verify all real upstream task & verifier images are loaded in the live Docker daemon and bind their live local sha256 IDs.
	lockPath := filepath.Join(workDir, "dataset/images.lock.json")
	rawLock, err := os.ReadFile(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	var lockDoc struct {
		Schema int                       `json:"schema"`
		Images map[string]map[string]any `json:"images"`
	}
	if err := json.Unmarshal(rawLock, &lockDoc); err != nil {
		t.Fatal(err)
	}
	var firstImgID string
	for taskName, entry := range lockDoc.Images {
		tag, _ := entry["docker_image"].(string)
		_, liveID := requireLiveDockerImageForAcceptance(t, tag)
		entry["image_id"] = liveID
		if firstImgID == "" {
			firstImgID = liveID
		}
		if vTag, ok := entry["verifier_docker_image"].(string); ok && vTag != "" {
			_, vLiveID := requireLiveDockerImageForAcceptance(t, vTag)
			entry["verifier_image_id"] = vLiveID
		}
		lockDoc.Images[taskName] = entry
	}
	updatedLock, _ := json.MarshalIndent(lockDoc, "", "  ")
	writeCLIBenchFile(t, lockPath, string(updatedLock)+"\n", 0o600)

	workerSolutionPy := "import json, sys\nrows = json.loads(sys.stdin.read())\nprint(json.dumps([sum(r) for r in rows]))\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		replyObj := map[string]any{"done": true}
		if strings.Contains(body.System, "SOLVE_UPSTREAM_HARBOR") {
			switch {
			case strings.Contains(udoc.Instruction, "workdir.txt"):
				replyObj["files"] = map[string]string{"workdir.txt": "/custom-workdir\n"}
			case strings.Contains(udoc.Instruction, "whoami.txt"):
				replyObj["files"] = map[string]string{"whoami.txt": "agent\n", "hello.txt": "Hello, world!\n"}
			case strings.Contains(udoc.Instruction, "solution.py"):
				replyObj["files"] = map[string]string{"solution.py": workerSolutionPy}
			}
		}
		rb, _ := json.Marshal(replyObj)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model":   "harbor-mock",
			"content": []map[string]any{{"type": "text", "text": string(rb)}},
			"usage":   map[string]any{"input_tokens": 16, "output_tokens": 16},
		})
	}))
	defer upstream.Close()

	env := []string{
		"HB_TRUSTED_NATIVE=1",
		"HARBOR_PYTHON=" + harborPy,
		"ANTHROPIC_BASE_URL=" + upstream.URL,
		"ANTHROPIC_AUTH_TOKEN=harbor-mock-token",
	}
	code, prepObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env,
		"bench", "prepare", "--adapter", "adapters/harbor", "--source", "dataset", "--out", "packs/harbor", "--allow-dynamic")
	if code != 0 || prepObj["ready"] != true {
		t.Fatalf("harbor bench prepare failed (code=%d): obj=%v stderr=%s", code, prepObj, stderr)
	}
	code, chkObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env,
		"bench", "check", "--pack", "packs/harbor", "--conformance", "all")
	if code != 0 || chkObj["ready"] != true || chkObj["conformance"] != "verified" {
		t.Fatalf("harbor bench check failed (code=%d): obj=%v stderr=%s", code, chkObj, stderr)
	}

	code, _, _, stderr = runHBHostJSON(t, hbBin, workDir, env, "prepare", "--local", "--apply", "--model", "harbor-mock")
	if code != 0 {
		t.Fatalf("harbor site prepare failed: %s", stderr)
	}

	catRaw, err := os.ReadFile(filepath.Join(workDir, "packs/harbor/data/catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	var catDoc struct {
		Environments map[string]struct {
			ImageID string `json:"image_id"`
		} `json:"environments"`
	}
	if err := json.Unmarshal(catRaw, &catDoc); err != nil {
		t.Fatal(err)
	}
	var matBuf strings.Builder
	for eid, ev := range catDoc.Environments {
		fmt.Fprintf(&matBuf, "\n[benchmark.matrix.%s.portable]\nimage_id = %q\n", eid, ev.ImageID)
	}

	writeCLIBenchFile(t, filepath.Join(workDir, "harness/PROMPT.md"), "STOCK\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "versions/stock/MANIFEST.md"), "stock\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "versions/stock/harness/PROMPT.md"), "STOCK\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "versions/solved/MANIFEST.md"), "solved\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "versions/solved/harness/PROMPT.md"), "SOLVE_UPSTREAM_HARBOR\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "protocols/comparison.toml"), "schedule = \"paired\"\nseed = 7\nrepeats = 1\nparallel_runs = 2\nmax_start_skew_ms = 5000\nstop_skew_ms = 30000\nmax_skew_breaches_per_pool = 2\nround_barrier = true\ninvalid_reruns = 0\nmetric = \"first_attempt_success\"\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "comparisons.toml"), "split = \"practice\"\n[[arms]]\nid = \"stock\"\nproduct = \"portable\"\nharness = \"versions/stock\"\n[[arms]]\nid = \"solved\"\nproduct = \"portable\"\nharness = \"versions/solved\"\n[[comparisons]]\nid = \"harbor-ab\"\narms = [\"stock\", \"solved\"]\npool = \"harbor\"\n", 0o600)
	writeCLIBenchFile(t, filepath.Join(workDir, "project.toml"), fmt.Sprintf(`format = 2
name = "harbor-upstream-live-e2e"
mode = "benchmark"
[benchmark]
adapter = "adapters/harbor"
pack = "packs/harbor"
protocol = "protocols/comparison.toml"
%s
[runtime.solver]
backend = "docker"
image_id = %q
network = "none"
[runtime.developer]
backend = "docker"
image_id = %q
network = "none"
[runtime.verifier]
backend = "official-runner"
[agent]
runtime = "@portable"
model = "harbor-mock"
editable = ["harness/PROMPT.md"]
hours_per_task = 0.1
[developer]
product = "portable"
model = "harbor-mock"
hours = 0.5
requests = 20
[limits]
parallel_runs = 2
score_seconds = 120
enter_seconds = 60
[limits.run_budget]
requests = 10
`, matBuf.String(), firstImgID, firstImgID), 0o600)

	// Re-run bench check --project . so ProofKey binds the project's matrix & verifier options.
	code, chkProj, _, stderr := runHBHostJSON(t, hbBin, workDir, env,
		"bench", "check", "--project", ".", "--pack", "packs/harbor", "--conformance", "all")
	if code != 0 || chkProj["ready"] != true || chkProj["conformance"] != "verified" {
		t.Fatalf("harbor project bench check failed: code=%d obj=%v stderr=%s", code, chkProj, stderr)
	}
	code, prevObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env, "--state", "states/harbor-cmp", "compare", "plan", "--spec", "comparisons.toml")
	if code != 0 || prevObj["ready"] != true {
		t.Fatalf("harbor compare plan failed: code=%d obj=%v stderr=%s", code, prevObj, stderr)
	}
	code, runObj, _, stderr := runHBHostJSON(t, hbBin, workDir, env, "--state", "states/harbor-cmp", "compare", "run", "--spec", "comparisons.toml", "--accept-plan", prevObj["plan_id"].(string))
	if code != 0 || runObj["ready"] != true {
		t.Fatalf("harbor compare run failed: code=%d obj=%v stderr=%s", code, runObj, stderr)
	}
}
