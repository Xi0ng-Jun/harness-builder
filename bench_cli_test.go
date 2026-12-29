package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/plan"
	"harness-builder/internal/site"
)

func makeWritableCLITree(root string) {
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type()&fs.ModeSymlink == 0 {
			if info, ierr := d.Info(); ierr == nil {
				os.Chmod(path, info.Mode().Perm()|0o700)
			}
		}
		return nil
	})
}

func writeCLIBenchFile(t *testing.T, path, content string, mode os.FileMode) {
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

func createCLIBenchInputs(t *testing.T, root string, withPrepare bool, overlapGroup bool) (adapterDir, sourceDir string) {
	t.Helper()
	adapterDir = filepath.Join(root, "adapters", "file-answer")
	prepLine := ""
	if withPrepare {
		prepLine = "prepare = [\"./prepare\"]\n"
	}
	writeCLIBenchFile(t, filepath.Join(adapterDir, "adapter.toml"), `schema = 1
id = "file-answer"
revision = "r1"
source = "official"
capabilities = ["workspace", "offline"]
[submission]
kind = "tree"
paths = ["answer.txt"]
max_bytes = 4096
max_files = 10
[score]
direction = "higher"
min = 0
max = 1
failure = 0
pass_at = 1
[commands]
`+prepLine+`score = ["./score"]
oracle = ["./official"]
`, 0o644)

	scoreScript := `#!/bin/sh
req=$(cat)
sub=$(printf '%s' "$req" | sed -n 's/.*"submission":"\([^"]*\)".*/\1/p')
priv=$(printf '%s' "$req" | sed -n 's/.*"private":"\([^"]*\)".*/\1/p')
out=$(printf '%s' "$req" | sed -n 's/.*"output":"\([^"]*\)".*/\1/p')
score=0
if [ -f "$sub/answer.txt" ] && cmp -s "$sub/answer.txt" "$priv/expected.txt"; then score=1; fi
echo ok > "$out/result.txt"
printf '{"schema":1,"status":"scored","score":%s,"evidence":["result.txt"],"execution":{"cwd":"%s","services":[{"name":"grade","argv":["cmp"],"exit_code":0}]}}' "$score" "$sub"
`
	writeCLIBenchFile(t, filepath.Join(adapterDir, "score"), scoreScript, 0o755)
	writeCLIBenchFile(t, filepath.Join(adapterDir, "official"), scoreScript, 0o755)
	if withPrepare {
		prepScript := `#!/bin/sh
req=$(cat)
src=$(printf '%s' "$req" | sed -n 's/.*"source":"\([^"]*\)".*/\1/p')
dst=$(printf '%s' "$req" | sed -n 's/.*"dest":"\([^"]*\)".*/\1/p')
cp -R "$src"/. "$dst"/
printf '{"schema":1,"catalog":"catalog.json"}'
`
		writeCLIBenchFile(t, filepath.Join(adapterDir, "prepare"), prepScript, 0o755)
	}

	sourceDir = filepath.Join(root, "source")
	resGroup := "g2"
	if overlapGroup {
		resGroup = "g1"
	}
	writeCLIBenchFile(t, filepath.Join(sourceDir, "catalog.json"), `{"schema":1,"dataset_id":"demo-set","revision":"v1",
"environments":{"env-a":{"profile":"plain"}},
"tasks":[
{"id":"p1","split":"practice","group":"g1","public":{"instruction":"tasks/p1/instruction.md","workspace":"tasks/p1/workspace"},"private":"private/p1","environment":"env-a",
 "checks":{"reference":"checks/p1/ref","wrong":"checks/p1/wrong","expected":{"reference":1,"wrong":0}}},
{"id":"r1","split":"reserved","group":"`+resGroup+`","public":{"instruction":"tasks/r1/instruction.md","workspace":"tasks/r1/workspace"},"private":"private/r1","environment":"env-a"}
]}`, 0o644)
	for _, id := range []string{"p1", "r1"} {
		writeCLIBenchFile(t, filepath.Join(sourceDir, "tasks", id, "instruction.md"), "Solve "+id+"\n", 0o644)
		writeCLIBenchFile(t, filepath.Join(sourceDir, "tasks", id, "workspace", "README.md"), "ws "+id+"\n", 0o644)
		writeCLIBenchFile(t, filepath.Join(sourceDir, "private", id, "expected.txt"), "42-"+id+"\n", 0o644)
	}
	writeCLIBenchFile(t, filepath.Join(sourceDir, "checks", "p1", "ref", "README.md"), "ws p1\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(sourceDir, "checks", "p1", "ref", "answer.txt"), "42-p1\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(sourceDir, "checks", "p1", "wrong", "README.md"), "ws p1\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(sourceDir, "checks", "p1", "wrong", "answer.txt"), "0\n", 0o644)
	return adapterDir, sourceDir
}

func captureStdoutJSON(t *testing.T, fn func() int) (int, map[string]any, string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = outW, errW
	defer func() { os.Stdout, os.Stderr = oldOut, oldErr }()

	code := fn()
	outW.Close()
	errW.Close()
	outBytes, _ := io.ReadAll(outR)
	errBytes, _ := io.ReadAll(errR)
	outR.Close()
	errR.Close()

	var obj map[string]any
	if len(bytes.TrimSpace(outBytes)) > 0 {
		_ = json.Unmarshal(outBytes, &obj)
	}
	return code, obj, string(outBytes) + string(errBytes)
}

func issueCodeOf(t *testing.T, obj map[string]any) string {
	t.Helper()
	issues, ok := obj["issues"].([]any)
	if !ok || len(issues) == 0 {
		t.Fatalf("expected non-empty issues in %v", obj)
	}
	first, _ := issues[0].(map[string]any)
	code, _ := first["code"].(string)
	return code
}

func TestBenchCLI(t *testing.T) {
	if !strings.Contains(help, "bench prepare") || !strings.Contains(help, "bench check") || !strings.Contains(help, "bench rescore") {
		t.Fatalf("main help text missing bench commands:\n%s", help)
	}

	t.Run("bench prepare static, dynamic, disjoint groups, and existing dest", func(t *testing.T) {
		root := t.TempDir()
		t.Cleanup(func() { makeWritableCLITree(root) })
		adapterDir, sourceDir := createCLIBenchInputs(t, root, false, false)
		packOut := filepath.Join(root, "packs", "demo")

		t.Setenv("HB_TRUSTED_NATIVE", "")
		code, obj, raw := captureStdoutJSON(t, func() int {
			c, handled := benchCLI([]string{"--json", "bench", "prepare", "--adapter", adapterDir, "--source", sourceDir, "--out", packOut})
			if !handled {
				t.Fatal("benchCLI did not handle bench prepare")
			}
			return c
		})
		if code != 0 || obj["ready"] != true || len(obj["pack_id"].(string)) != 64 || len(obj["public_pack_id"].(string)) != 64 {
			t.Fatalf("bench prepare failed: code=%d obj=%v raw=%s", code, obj, raw)
		}

		// Refuses existing destination.
		code, obj, _ = captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "prepare", "--adapter", adapterDir, "--source", sourceDir, "--out", packOut})
			return c
		})
		if code == 0 || issueCodeOf(t, obj) != "DEST_EXISTS" {
			t.Fatalf("expected DEST_EXISTS, got code=%d obj=%v", code, obj)
		}

		// Disjoint groups enforcement.
		ovRoot := t.TempDir()
		t.Cleanup(func() { makeWritableCLITree(ovRoot) })
		ovAdapter, ovSource := createCLIBenchInputs(t, ovRoot, false, true)
		code, obj, _ = captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "prepare", "--adapter", ovAdapter, "--source", ovSource, "--out", filepath.Join(ovRoot, "pack"), "--require-disjoint-groups"})
			return c
		})
		if code == 0 || issueCodeOf(t, obj) != "CATALOG_GROUP_OVERLAP" {
			t.Fatalf("expected CATALOG_GROUP_OVERLAP, got code=%d obj=%v", code, obj)
		}

		// Dynamic prepare requires --allow-dynamic AND HB_TRUSTED_NATIVE=1.
		dynRoot := t.TempDir()
		t.Cleanup(func() { makeWritableCLITree(dynRoot) })
		dynAdapter, dynSource := createCLIBenchInputs(t, dynRoot, true, false)
		dynOut := filepath.Join(dynRoot, "packs", "dyn")

		code, obj, _ = captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "prepare", "--adapter", dynAdapter, "--source", dynSource, "--out", dynOut})
			return c
		})
		if code == 0 || issueCodeOf(t, obj) != "PREPARE_UNTRUSTED" {
			t.Fatalf("expected PREPARE_UNTRUSTED without --allow-dynamic, got code=%d obj=%v", code, obj)
		}

		t.Setenv("HB_TRUSTED_NATIVE", "")
		code, obj, _ = captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "prepare", "--adapter", dynAdapter, "--source", dynSource, "--out", dynOut, "--allow-dynamic"})
			return c
		})
		if code == 0 || issueCodeOf(t, obj) != "TRUSTED_NATIVE_REQUIRED" {
			t.Fatalf("expected TRUSTED_NATIVE_REQUIRED without HB_TRUSTED_NATIVE=1, got code=%d obj=%v", code, obj)
		}

		t.Setenv("HB_TRUSTED_NATIVE", "1")
		code, obj, raw = captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "prepare", "--adapter", dynAdapter, "--source", dynSource, "--out", dynOut, "--allow-dynamic"})
			return c
		})
		if code != 0 || obj["ready"] != true {
			t.Fatalf("dynamic prepare failed with --allow-dynamic and HB_TRUSTED_NATIVE=1: code=%d obj=%v raw=%s", code, obj, raw)
		}
	})

	t.Run("bench check static, conformance all, sample manifest, and mismatch error codes", func(t *testing.T) {
		root := t.TempDir()
		t.Cleanup(func() { makeWritableCLITree(root) })
		adapterDir, sourceDir := createCLIBenchInputs(t, root, false, false)
		packOut := filepath.Join(root, "packs", "demo")

		code, _, _ := captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "prepare", "--adapter", adapterDir, "--source", sourceDir, "--out", packOut})
			return c
		})
		if code != 0 {
			t.Fatal("prepare failed")
		}

		// Static check (--conformance none default) works without HB_TRUSTED_NATIVE.
		t.Setenv("HB_TRUSTED_NATIVE", "")
		code, obj, _ := captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "check", "--pack", packOut})
			return c
		})
		if code != 0 || obj["ready"] != true || obj["conformance"] != "unverified" || len(obj["proof_key"].(string)) != 64 {
			t.Fatalf("bench check static failed: code=%d obj=%v", code, obj)
		}

		// --conformance all requires HB_TRUSTED_NATIVE=1 when running host oracle.
		code, obj, _ = captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "check", "--pack", packOut, "--conformance", "all"})
			return c
		})
		if code == 0 || issueCodeOf(t, obj) != "TRUSTED_NATIVE_REQUIRED" {
			t.Fatalf("expected TRUSTED_NATIVE_REQUIRED, got code=%d obj=%v", code, obj)
		}

		// --conformance all with extra --sample FILE and HB_TRUSTED_NATIVE=1.
		t.Setenv("HB_TRUSTED_NATIVE", "1")
		extraWS := filepath.Join(root, "extra-ws")
		writeCLIBenchFile(t, filepath.Join(extraWS, "README.md"), "ws p1\n", 0o644)
		writeCLIBenchFile(t, filepath.Join(extraWS, "answer.txt"), "42-p1\n", 0o644)
		sampleFile := filepath.Join(root, "sample.json")
		writeCLIBenchFile(t, sampleFile, `{"task":"p1","kind":"extra-ref","workspace":"extra-ws"}`, 0o644)

		code, obj, raw := captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "check", "--pack", packOut, "--conformance", "all", "--sample", sampleFile, "--allow-dynamic"})
			return c
		})
		if code != 0 || obj["ready"] != true || obj["conformance"] != "verified" {
			t.Fatalf("bench check --conformance all failed: code=%d obj=%v raw=%s", code, obj, raw)
		}
		for _, k := range []string{"conformance", "proof_key", "uncovered", "mismatch", "ready", "issues"} {
			if _, ok := obj[k]; !ok {
				t.Errorf("missing required envelope key %q in %v", k, obj)
			}
		}
		if len(obj["uncovered"].([]any)) != 0 || len(obj["mismatch"].([]any)) != 0 || len(obj["issues"].([]any)) != 0 {
			t.Fatalf("expected empty uncovered/mismatch/issues, got %v", obj)
		}

		// Mismatched oracle produces CONFORMANCE_MISMATCH.
		misRoot := t.TempDir()
		t.Cleanup(func() { makeWritableCLITree(misRoot) })
		misAdapter, misSource := createCLIBenchInputs(t, misRoot, false, false)
		origOfficial, _ := os.ReadFile(filepath.Join(misAdapter, "official"))
		writeCLIBenchFile(t, filepath.Join(misAdapter, "official"), strings.Replace(string(origOfficial), `"cwd":"%s"`, `"cwd":"/wrong%s"`, 1), 0o755)
		misPack := filepath.Join(misRoot, "packs", "mis")
		captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "prepare", "--adapter", misAdapter, "--source", misSource, "--out", misPack})
			return c
		})
		code, obj, _ = captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "check", "--pack", misPack, "--conformance", "all"})
			return c
		})
		if code == 0 || obj["ready"] != false || obj["conformance"] != "mismatch" || len(obj["mismatch"].([]any)) == 0 || issueCodeOf(t, obj) != "CONFORMANCE_MISMATCH" {
			t.Fatalf("expected CONFORMANCE_MISMATCH envelope, got code=%d obj=%v", code, obj)
		}
	})

	t.Run("bench rescore stub and Wave 2B handler seam", func(t *testing.T) {
		code, obj, _ := captureStdoutJSON(t, func() int {
			c, handled := benchCLI([]string{"--json", "bench", "rescore"})
			if !handled {
				t.Fatal("benchCLI did not handle bench rescore")
			}
			return c
		})
		if code != 2 || issueCodeOf(t, obj) != "USAGE_ERROR" {
			t.Fatalf("expected USAGE_ERROR (code 2), got code=%d obj=%v", code, obj)
		}

		prev := benchRescoreHandler
		defer func() { benchRescoreHandler = prev }()
		benchRescoreHandler = nil
		code, obj, _ = captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "rescore", "--source-state", "comparisons/ab", "--pack", "packs/repair", "--out", "audits/repair"})
			return c
		})
		if code == 0 || issueCodeOf(t, obj) != "NOT_IMPLEMENTED" {
			t.Fatalf("expected NOT_IMPLEMENTED default stub, got code=%d obj=%v", code, obj)
		}

		var gotOpts BenchRescoreOptions
		benchRescoreHandler = func(_ context.Context, opts BenchRescoreOptions) (plan.Object, string, error) {
			gotOpts = opts
			return plan.Object{"stage": "bench_rescore", "ready": true, "issues": []plan.Object{}, "audit_id": "a123"}, "Rescore ready", nil
		}
		code, obj, _ = captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "rescore", "--source-state", "comparisons/ab", "--pack", "packs/repair", "--out", "audits/repair", "--accept-plan", "plan-xyz"})
			return c
		})
		if code != 0 || obj["ready"] != true || obj["audit_id"] != "a123" || gotOpts.SourceState != "comparisons/ab" || gotOpts.Pack != "packs/repair" || gotOpts.Out != "audits/repair" || gotOpts.AcceptPlan != "plan-xyz" {
			t.Fatalf("rescore seam failed: code=%d obj=%v opts=%+v", code, obj, gotOpts)
		}
	})

	t.Run("standalone plan, plan --test-one, plan --test, optimize and go preview on benchmark project", func(t *testing.T) {
		root := t.TempDir()
		t.Cleanup(func() { makeWritableCLITree(root) })
		t.Chdir(root)
		t.Setenv("HB_TRUSTED_NATIVE", "1")
		t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:1")
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "test-key")

		if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "offline-m"}); err != nil {
			t.Fatal(err)
		}
		adapterDir, sourceDir := createCLIBenchInputs(t, root, false, false)
		packOut := filepath.Join(root, "packs", "demo")
		if code, _, raw := captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "prepare", "--adapter", adapterDir, "--source", sourceDir, "--out", packOut})
			return c
		}); code != 0 {
			t.Fatalf("bench prepare: %s", raw)
		}
		if code, _, raw := captureStdoutJSON(t, func() int {
			c, _ := benchCLI([]string{"--json", "bench", "check", "--pack", packOut, "--conformance", "all"})
			return c
		}); code != 0 {
			t.Fatalf("bench check: %s", raw)
		}
		writeCLIBenchFile(t, filepath.Join(root, "harness", "prompt.md"), "Solve tasks.\n", 0o644)
		writeCLIBenchFile(t, filepath.Join(root, "project.toml"), `format = 2
name = "cli-bench"
mode = "benchmark"
[benchmark]
adapter = "adapters/file-answer/adapter.toml"
pack = "packs/demo/pack.lock.json"
[agent]
product = "portable"
model = "offline-m"
editable = ["harness"]
hours_per_task = 0.25
[developer]
product = "portable"
model = "offline-m"
hours = 0.5
requests = 10
`, 0o600)

		// 1. plan preview (JSON + text)
		code, obj, _ := captureStdoutJSON(t, func() int {
			c, _ := standaloneCLI([]string{"--json", "plan"})
			return c
		})
		if code != 0 || obj["ready"] != false || obj["mode"] != "benchmark" {
			t.Fatalf("plan preview JSON: code=%d obj=%v", code, obj)
		}
		code, _, textOut := captureStdoutJSON(t, func() int {
			c, _ := standaloneCLI([]string{"plan"})
			return c
		})
		if code != 0 || !strings.Contains(textOut, "adapter:file-answer@r1") {
			t.Fatalf("plan preview text: code=%d text=%s", code, textOut)
		}

		// 2. plan --test-one p1
		code, obj, raw := captureStdoutJSON(t, func() int {
			c, _ := standaloneCLI([]string{"--json", "plan", "--test-one", "p1"})
			return c
		})
		if code != 0 || obj["sample"].(map[string]any)["passed"] != true {
			t.Fatalf("plan --test-one p1 failed: code=%d obj=%v raw=%s", code, obj, raw)
		}

		// 3. plan --test
		code, obj, raw = captureStdoutJSON(t, func() int {
			c, _ := standaloneCLI([]string{"--json", "plan", "--test"})
			return c
		})
		if code != 0 || obj["ready"] != true || obj["launch_ready"] != true {
			t.Fatalf("plan --test failed: code=%d obj=%v raw=%s", code, obj, raw)
		}

		// 4. optimize preview & go preview (prepareOnly=true)
		code, obj, raw = captureStdoutJSON(t, func() int {
			c, _ := standaloneCLI([]string{"--json", "optimize", "--time-limit", "10m"})
			return c
		})
		if code != 0 || obj["ready"] != true || obj["launch_ready"] != true {
			t.Fatalf("optimize preview failed: code=%d obj=%v raw=%s", code, obj, raw)
		}
		code, _, textOut = captureStdoutJSON(t, func() int {
			c, _ := runStandalone([]string{"go"}, bufio.NewReader(strings.NewReader("")), true, nil)
			return c
		})
		if code != 0 || !strings.Contains(textOut, "Prepared. No experiment started.") {
			t.Fatalf("go prepareOnly preview failed: code=%d text=%s", code, textOut)
		}
		if _, err := os.Stat(filepath.Join(root, ".hb", "experiments")); !os.IsNotExist(err) {
			t.Fatal("preview created .hb/experiments")
		}
	})
}

func TestConformanceProofInvalidatedByEnvAndSamples(t *testing.T) {
	root := t.TempDir()
	t.Cleanup(func() { makeWritableCLITree(root) })
	t.Setenv("HB_TRUSTED_NATIVE", "1")

	if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "offline-m"}); err != nil {
		t.Fatal(err)
	}
	adapterDir, sourceDir := createCLIBenchInputs(t, root, false, false)
	// Mark adapter as adapted so conformance proof is required by plan gate, and inspect scratch perms mid-grading.
	rawManifest, err := os.ReadFile(filepath.Join(adapterDir, "adapter.toml"))
	if err != nil {
		t.Fatal(err)
	}
	writeCLIBenchFile(t, filepath.Join(adapterDir, "adapter.toml"),
		strings.Replace(string(rawManifest), `source = "official"`, `source = "adapted"`, 1), 0o644)

	permLog := filepath.Join(root, "scratch-perms.log")
	permProbe := `#!/usr/bin/env python3
import json, os, stat, sys
req = json.loads(sys.stdin.read())
for key in ("base", "submission", "output"):
    p = req[key]
    mode = stat.S_IMODE(os.lstat(p).st_mode)
    with open(` + fmtQuote(permLog) + `, "a") as lf:
        lf.write(f"{key}:{oct(mode)}\n")
sub_ans = os.path.join(req["submission"], "answer.txt")
exp_ans = os.path.join(req["private"], "expected.txt")
sc = 1 if (os.path.isfile(sub_ans) and open(sub_ans).read() == open(exp_ans).read()) else 0
open(os.path.join(req["output"], "result.txt"), "w").write("ok\n")
print(json.dumps({"schema": 1, "status": "scored", "score": sc, "evidence": ["result.txt"], "execution": {"cwd": req["submission"], "services": [{"name": "grade", "argv": ["cmp"], "exit_code": 0}]}}))
`
	writeCLIBenchFile(t, filepath.Join(adapterDir, "score"), permProbe, 0o755)
	writeCLIBenchFile(t, filepath.Join(adapterDir, "official"), permProbe, 0o755)

	packOut := filepath.Join(root, "packs", "demo")
	if code, _, raw := captureStdoutJSON(t, func() int {
		c, _ := benchCLI([]string{"--json", "bench", "prepare", "--adapter", adapterDir, "--source", sourceDir, "--out", packOut})
		return c
	}); code != 0 {
		t.Fatalf("bench prepare failed: %s", raw)
	}

	// Run native bench check --conformance all first.
	code, chkNative, raw := captureStdoutJSON(t, func() int {
		c, _ := benchCLI([]string{"--json", "bench", "check", "--pack", packOut, "--conformance", "all"})
		return c
	})
	if code != 0 || chkNative["conformance"] != "verified" {
		t.Fatalf("native bench check failed: code=%d raw=%s", code, raw)
	}

	// Verify 0700 scratch permissions mid-grading (zero group/other bits).
	permBytes, _ := os.ReadFile(permLog)
	for _, line := range strings.Split(strings.TrimSpace(string(permBytes)), "\n") {
		if line != "" && !strings.HasSuffix(line, ":0o700") {
			t.Errorf("expected 0700 scratch/output dir mid-grading, got %s", line)
		}
	}

	// Configure project with docker verifier: native proof MUST NOT satisfy docker verifier plan!
	writeCLIBenchFile(t, filepath.Join(root, "harness", "prompt.md"), "Solve.\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(root, "project.toml"), `format = 2
name = "proof-invalidation"
mode = "benchmark"
[benchmark]
adapter = "adapters/file-answer/adapter.toml"
pack = "packs/demo/pack.lock.json"
require_conformance = true
[runtime.solver]
backend = "trusted-native"
[runtime.developer]
backend = "trusted-native"
[runtime.verifier]
backend = "docker"
image = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
network = "none"
[agent]
product = "portable"
model = "offline-m"
editable = ["harness"]
hours_per_task = 0.25
[developer]
product = "portable"
model = "offline-m"
hours = 0.5
requests = 10
`, 0o600)

	method, err := packagedMethod("default")
	if err != nil {
		t.Fatal(err)
	}
	plDocker, err := plan.Resolve(root, "", method)
	if err != nil {
		t.Fatalf("Resolve docker verifier project: %v", err)
	}
	if err := plDocker.CheckBenchmarkConformance(); err == nil || !strings.Contains(err.Error(), "CONFORMANCE_REQUIRED") {
		t.Errorf("expected CONFORMANCE_REQUIRED when verifier switched from native to docker, got err=%v", err)
	}

	// bench check --project must select DockerVerifierRunner (failing closed without docker rather than running NativeRunner).
	t.Setenv("PATH", "/nonexistent-bin")
	code, chkProj, _ := captureStdoutJSON(t, func() int {
		c, _ := benchCLI([]string{"--json", "bench", "check", "--project", root, "--pack", packOut, "--conformance", "all"})
		return c
	})
	if code == 0 || chkProj["conformance"] == "verified" || issueCodeOf(t, chkProj) != "DOCKER_UNAVAILABLE" {
		t.Fatalf("expected bench check --project with docker verifier to fail closed with DOCKER_UNAVAILABLE, got code=%d obj=%v", code, chkProj)
	}

	// Now provide fake docker CLI and run bench check --project without HB_TRUSTED_NATIVE.
	dockerCalls := filepath.Join(root, "docker-verifier.calls")
	fakeDockerDir := installCLIFakeDocker(t, dockerCalls)
	t.Setenv("PATH", fakeDockerDir+":/usr/bin:/bin")
	t.Setenv("HB_TRUSTED_NATIVE", "")
	os.Remove(permLog)

	code, chkDockerOK, raw := captureStdoutJSON(t, func() int {
		c, _ := benchCLI([]string{"--json", "bench", "check", "--project", root, "--conformance", "all"})
		return c
	})
	if code != 0 || chkDockerOK["conformance"] != "verified" || chkDockerOK["ready"] != true {
		t.Fatalf("bench check --project with docker verifier failed: code=%d obj=%v raw=%s", code, chkDockerOK, raw)
	}
	dockerProofKey, _ := chkDockerOK["proof_key"].(string)
	if dockerProofKey == "" || dockerProofKey == chkNative["proof_key"] {
		t.Fatalf("expected distinct docker proof_key, got docker=%q native=%v", dockerProofKey, chkNative["proof_key"])
	}
	callsText, _ := os.ReadFile(dockerCalls)
	if !strings.Contains(string(callsText), "create ") || !strings.Contains(string(callsText), "start -a ") {
		t.Fatalf("expected DockerVerifierRunner create/start calls, got:\n%s", callsText)
	}
	// Re-verify 0700 scratch permissions mid-grading during DockerVerifierRunner check!
	permBytes, _ = os.ReadFile(permLog)
	if len(strings.TrimSpace(string(permBytes))) == 0 {
		t.Fatal("expected mid-grading permission probe records from DockerVerifierRunner")
	}
	for _, line := range strings.Split(strings.TrimSpace(string(permBytes)), "\n") {
		if line != "" && !strings.HasSuffix(line, ":0o700") {
			t.Fatalf("expected 0700 scratch/output dir during DockerVerifierRunner bench check, got %s", line)
		}
	}

	// Resolved plan now binds the docker conformance proof and passes gate!
	plVerified, err := plan.Resolve(root, "", method)
	if err != nil {
		t.Fatal(err)
	}
	if err := plVerified.CheckBenchmarkConformance(); err != nil {
		t.Fatalf("expected verified docker proof to satisfy plan gate, got: %v", err)
	}
	baseTOMLBytes, _ := os.ReadFile(filepath.Join(root, "project.toml"))
	baseTOML := string(baseTOMLBytes)
	pkLoaded, err := benchmark.LoadPack(packOut)
	if err != nil {
		t.Fatal(err)
	}

	// Extra sample fixture for required samples invalidation check.
	extraWS := filepath.Join(root, "extra-sample-ws")
	writeCLIBenchFile(t, filepath.Join(extraWS, "README.md"), "ws p1\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(extraWS, "answer.txt"), "42-p1\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(root, "extra-samples.json"), `{"task":"p1","kind":"extra-ref","workspace":"extra-sample-ws"}`, 0o644)

	// Mutating verifier image_id, backend, entrypoint, platform/workdir/user/env,
	// task env (workdir/entrypoint/env), or required samples MUST change ProofKey
	// and make plan reject the old proof with CONFORMANCE_REQUIRED!
	mutations := map[string]string{
		"verifier_image_id": strings.Replace(baseTOML, "33333333", "44444444", 1),
		"verifier_entrypoint": strings.Replace(baseTOML, "[runtime.verifier]\n",
			"[runtime.verifier]\nentrypoint = [\"./score\", \"--strict\"]\n", 1),
		"verifier_platform": strings.Replace(baseTOML, "[runtime.verifier]\n",
			"[runtime.verifier]\nplatform = \"linux/arm64\"\n", 1),
		"verifier_workdir": strings.Replace(baseTOML, "[runtime.verifier]\n",
			"[runtime.verifier]\nworkdir = \"/hb/custom-adapter\"\n", 1),
		"verifier_user": strings.Replace(baseTOML, "[runtime.verifier]\n",
			"[runtime.verifier]\nuser = \"agent\"\n", 1),
		"verifier_env": strings.Replace(baseTOML, "[runtime.verifier]\n",
			"[runtime.verifier]\nenv = { VERIFIER_FLAG = \"1\" }\n", 1),
		"task_env_workdir": strings.Replace(baseTOML, "[benchmark]\n",
			"[benchmark.environments.env-a]\nworkdir = \"/workspace-alt\"\n[benchmark]\n", 1),
		"task_env_entrypoint": strings.Replace(baseTOML, "[benchmark]\n",
			"[benchmark.environments.env-a]\nentrypoint = [\"/usr/local/bin/task-entry\"]\n[benchmark]\n", 1),
		"task_env_env": strings.Replace(baseTOML, "[benchmark]\n",
			"[benchmark.environments.env-a]\nenv = { TASK_ENV_VAR = \"v2\" }\n[benchmark]\n", 1),
		"required_samples": strings.Replace(baseTOML, "require_conformance = true\n",
			"require_conformance = true\nsamples = [\"extra-samples.json\"]\n", 1),
	}
	for name, doc := range mutations {
		t.Run("invalidate_"+name, func(t *testing.T) {
			writeCLIBenchFile(t, filepath.Join(root, "project.toml"), doc, 0o600)
			plMut, err := plan.Resolve(root, "", method)
			if err != nil {
				t.Fatalf("%s: Resolve failed: %v", name, err)
			}
			mutOpts, err := plMut.VerifierConformanceOptions()
			if err != nil {
				t.Fatalf("%s: VerifierConformanceOptions failed: %v", name, err)
			}
			mutKey, err := benchmark.ProofKey(pkLoaded, mutOpts)
			if err != nil {
				t.Fatalf("%s: ProofKey failed: %v", name, err)
			}
			if mutKey == dockerProofKey {
				t.Fatalf("%s: ProofKey did not change (%s)", name, mutKey)
			}
			if err := plMut.CheckBenchmarkConformance(); err == nil || !strings.Contains(err.Error(), "CONFORMANCE_REQUIRED") {
				t.Fatalf("%s: expected CONFORMANCE_REQUIRED after mutation, got %v", name, err)
			}
		})
	}
}

func fmtQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func installCLIFakeDocker(t *testing.T, markerFile string) string {
	t.Helper()
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	imgA := "sha256:" + strings.Repeat("a", 64)
	script := "#!/usr/bin/env python3\nimport json, os, subprocess, sys\n" +
		"state_dir = " + fmtQuote(stateDir) + "\n" +
		"marker = " + fmtQuote(markerFile) + "\n" +
		"default_id = " + fmtQuote(imgA) + "\n" +
		`with open(marker, "a") as mf:
    mf.write(" ".join(sys.argv[1:]) + "\n")
args = sys.argv[1:]
if args[:2] == ["image", "inspect"]:
    q = args[-1]
    img_id = q if (q.startswith("sha256:") and len(q) == 71) else default_id
    print(json.dumps([{"Id": img_id, "Os": "linux", "Architecture": "amd64"}]))
    sys.exit(0)
cmd = args[0]
if cmd == "create":
    cid = "%064x" % (len(os.listdir(state_dir)) + 1)
    doc = {
        "Id": cid, "Name": "/hb", "Image": "", "Platform": "",
        "State": {"Running": False, "ExitCode": 0, "StartedAt": "0001-01-01T00:00:00Z", "FinishedAt": ""},
        "Config": {"User": "", "Labels": {}, "WorkingDir": "", "Entrypoint": [], "Cmd": []},
        "HostConfig": {
            "NetworkMode": "none", "Privileged": False, "NanoCpus": 0, "Memory": 0, "MemorySwap": 0, "PidsLimit": 0,
            "ReadonlyRootfs": False, "CapAdd": [], "CapDrop": [], "SecurityOpt": [],
            "PidMode": "", "IpcMode": "", "UsernsMode": "", "UTSMode": "", "Devices": []
        },
        "Mounts": []
    }
    positional = []
    for a in args[1:]:
        if a.startswith("--name="): doc["Name"] = "/" + a.split("=", 1)[1]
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
        elif a.startswith("--mount="):
            kv = dict(p.split("=", 1) if "=" in p else (p, "true") for p in a.split("=", 1)[1].split(","))
            doc["Mounts"].append({"Type": kv.get("type", "bind"), "Source": kv["source"], "Destination": kv["target"], "RW": "readonly" not in kv})
        elif not a.startswith("--"):
            positional.append(a)
    doc["Image"] = positional[0]
    doc["Config"]["Cmd"] = positional[1:]
    with open(os.path.join(state_dir, cid + ".json"), "w") as f:
        json.dump(doc, f)
    print(cid)
    sys.exit(0)
elif cmd == "inspect":
    p = os.path.join(state_dir, args[-1] + ".json")
    if not os.path.exists(p):
        print("[]"); sys.exit(1)
    with open(p) as f:
        print(json.dumps([json.load(f)]))
    sys.exit(0)
elif cmd == "start":
    p = os.path.join(state_dir, args[-1] + ".json")
    with open(p) as f:
        doc = json.load(f)
    mounts = sorted(doc["Mounts"], key=lambda m: len(m["Destination"]), reverse=True)
    def to_host(cp):
        for m in mounts:
            d = m["Destination"]
            if cp == d: return m["Source"]
            if cp.startswith(d + "/"): return m["Source"] + cp[len(d):]
        return cp
    req_obj = json.loads(sys.stdin.buffer.read().decode("utf-8"))
    for k in ("base", "submission", "private", "output"):
        if k in req_obj and isinstance(req_obj[k], str):
            req_obj[k] = to_host(req_obj[k])
    argv = [to_host(x) for x in (doc["Config"]["Entrypoint"] + doc["Config"]["Cmd"])]
    cwd = to_host(doc["Config"]["WorkingDir"]) if doc["Config"]["WorkingDir"] else None
    proc = subprocess.run(argv, input=json.dumps(req_obj).encode("utf-8"), cwd=cwd)
    doc["State"]["StartedAt"] = "2026-12-28T10:00:00Z"
    doc["State"]["FinishedAt"] = "2026-12-28T10:00:01Z"
    doc["State"]["ExitCode"] = proc.returncode
    with open(p, "w") as f:
        json.dump(doc, f)
    sys.exit(proc.returncode)
elif cmd in ("rm", "kill"):
    p = os.path.join(state_dir, args[-1] + ".json")
    if cmd == "rm" and os.path.exists(p): os.remove(p)
    sys.exit(0)
sys.exit(64)
`
	writeCLIBenchFile(t, filepath.Join(dir, "docker"), script, 0o755)
	return dir
}

func TestBenchLockImagesCLI(t *testing.T) {
	root := t.TempDir()
	t.Cleanup(func() { makeWritableCLITree(root) })
	if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "offline-m"}); err != nil {
		t.Fatal(err)
	}
	adapterDir, sourceDir := createCLIBenchInputs(t, root, false, false)
	packOut := filepath.Join(root, "packs", "demo")
	if code, _, raw := captureStdoutJSON(t, func() int {
		c, _ := benchCLI([]string{"--json", "bench", "prepare", "--adapter", adapterDir, "--source", sourceDir, "--out", packOut})
		return c
	}); code != 0 {
		t.Fatalf("prepare: %s", raw)
	}
	writeCLIBenchFile(t, filepath.Join(root, "harness", "prompt.md"), "Solve.\n", 0o644)
	writeCLIBenchFile(t, filepath.Join(root, "project.toml"), `format = 2
name = "lock-demo"
mode = "benchmark"
[benchmark]
adapter = "adapters/file-answer/adapter.toml"
pack = "packs/demo/pack.lock.json"
[benchmark.environments.env-a]
backend = "docker"
image_ref = "python:3.12-slim"
workdir = "/workspace"
user = "agent"
[runtime.solver]
backend = "docker"
image = "python:3.12-slim"
network = "none"
[runtime.developer]
backend = "trusted-native"
[runtime.verifier]
backend = "trusted-native"
[agent]
product = "portable"
model = "offline-m"
editable = ["harness"]
hours_per_task = 0.25
[developer]
product = "portable"
model = "offline-m"
hours = 0.5
requests = 10
`, 0o600)

	method, err := packagedMethod("default")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := plan.Resolve(root, "", method); !benchmark.IsEnvironmentError(err, benchmark.ErrCodeImageUnlocked) {
		t.Fatalf("expected IMAGE_UNLOCKED before bench lock-images, got %v", err)
	}

	// Fails closed cleanly when Docker daemon / CLI is unavailable and no lockfile exists.
	t.Setenv("PATH", "/nonexistent-bin")
	code, failObj, _ := captureStdoutJSON(t, func() int {
		c, _ := benchCLI([]string{"--json", "bench", "lock-images", "--project", root, "--apply"})
		return c
	})
	if code == 0 || issueCodeOf(t, failObj) != "DOCKER_UNAVAILABLE" {
		t.Fatalf("expected DOCKER_UNAVAILABLE when docker missing, got code=%d obj=%v", code, failObj)
	}

	// Freezes image_id and platform via local docker inspect and unlocks plan.Resolve!
	fakeDockerDir := installCLIFakeDocker(t, filepath.Join(root, "lock.calls"))
	t.Setenv("PATH", fakeDockerDir+":/usr/bin:/bin")
	code, lockObj, raw := captureStdoutJSON(t, func() int {
		c, _ := benchCLI([]string{"--json", "bench", "lock-images", "--project", root, "--apply"})
		return c
	})
	if code != 0 || lockObj["ready"] != true || lockObj["applied"] != true {
		t.Fatalf("bench lock-images --apply failed: code=%d obj=%v raw=%s", code, lockObj, raw)
	}
	pl, err := plan.Resolve(root, "", method)
	if err != nil {
		t.Fatalf("expected plan.Resolve to succeed after bench lock-images --apply, got %v", err)
	}
	ep, err := pl.ResolveTaskExecution("p1", "portable", "solver")
	if err != nil || ep.ImageID != "sha256:"+strings.Repeat("a", 64) || ep.Platform != "linux/amd64" {
		t.Fatalf("unexpected locked solver profile: err=%v ep=%+v", err, ep)
	}
}
