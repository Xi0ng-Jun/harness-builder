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
