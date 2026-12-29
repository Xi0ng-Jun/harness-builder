package project

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/site"
)

func makeWritableTree(root string) {
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type()&fs.ModeSymlink == 0 {
			if info, ierr := d.Info(); ierr == nil {
				os.Chmod(path, info.Mode().Perm()|0o700)
			}
		}
		return nil
	})
}

func writeBenchFile(t *testing.T, path, content string, mode os.FileMode) {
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

func setupBenchProjectFixture(t *testing.T, sentinel string) string {
	t.Helper()
	root := t.TempDir()
	t.Cleanup(func() { makeWritableTree(root) })

	if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "offline-model"}); err != nil {
		t.Fatal(err)
	}

	adapterDir := filepath.Join(root, "adapters", "repo-repair")
	writeBenchFile(t, filepath.Join(adapterDir, "adapter.toml"), `schema = 1
id = "repo-repair"
revision = "r1"
source = "custom"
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
score = ["./score"]
oracle = ["./official"]
`, 0o644)
	markerCmd := ""
	if sentinel != "" {
		markerCmd = "echo invoked >> " + sentinel + "\n"
	}
	script := "#!/bin/sh\n" + markerCmd + `req=$(cat)
sub=$(printf '%s' "$req" | sed -n 's/.*"submission":"\([^"]*\)".*/\1/p')
priv=$(printf '%s' "$req" | sed -n 's/.*"private":"\([^"]*\)".*/\1/p')
out=$(printf '%s' "$req" | sed -n 's/.*"output":"\([^"]*\)".*/\1/p')
score=0
if [ -f "$sub/answer.txt" ] && cmp -s "$sub/answer.txt" "$priv/expected.txt"; then score=1; fi
echo ok > "$out/result.txt"
printf '{"schema":1,"status":"scored","score":%s,"evidence":["result.txt"],"execution":{"cwd":"%s","services":[{"name":"check","argv":["test"],"exit_code":0}]}}' "$score" "$sub"
`
	writeBenchFile(t, filepath.Join(adapterDir, "score"), script, 0o755)
	writeBenchFile(t, filepath.Join(adapterDir, "official"), script, 0o755)

	sourceDir := filepath.Join(root, "raw-source")
	writeBenchFile(t, filepath.Join(sourceDir, "catalog.json"), `{"schema":1,"dataset_id":"repair-set","revision":"v1",
"environments":{"env-a":{"profile":"base"}},
"tasks":[
{"id":"p1","split":"practice","group":"g1","public":{"instruction":"tasks/p1/instruction.md","workspace":"tasks/p1/workspace"},"private":"private/p1","environment":"env-a",
 "checks":{"reference":"checks/p1/ref","wrong":"checks/p1/wrong","expected":{"reference":1,"wrong":0}}},
{"id":"r1","split":"reserved","group":"g2","public":{"instruction":"tasks/r1/instruction.md","workspace":"tasks/r1/workspace"},"private":"private/r1","environment":"env-a"}
]}`, 0o644)
	for _, id := range []string{"p1", "r1"} {
		writeBenchFile(t, filepath.Join(sourceDir, "tasks", id, "instruction.md"), "Solve "+id+"\n", 0o644)
		writeBenchFile(t, filepath.Join(sourceDir, "tasks", id, "workspace", "README.md"), "base "+id+"\n", 0o644)
		writeBenchFile(t, filepath.Join(sourceDir, "private", id, "expected.txt"), "ok-"+id+"\n", 0o644)
	}
	writeBenchFile(t, filepath.Join(sourceDir, "checks", "p1", "ref", "README.md"), "base p1\n", 0o644)
	writeBenchFile(t, filepath.Join(sourceDir, "checks", "p1", "ref", "answer.txt"), "ok-p1\n", 0o644)
	writeBenchFile(t, filepath.Join(sourceDir, "checks", "p1", "wrong", "README.md"), "base p1\n", 0o644)
	writeBenchFile(t, filepath.Join(sourceDir, "checks", "p1", "wrong", "answer.txt"), "bad\n", 0o644)

	packDir := filepath.Join(root, "packs", "repair")
	if err := os.MkdirAll(filepath.Dir(packDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := benchmark.Prepare(context.Background(), adapterDir, sourceDir, packDir, benchmark.PrepareOptions{}); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	os.RemoveAll(sourceDir)

	writeBenchFile(t, filepath.Join(root, "protocols", "comparison.toml"), `schedule = "paired"
seed = 41
repeats = 3
parallel_runs = 4
max_start_skew_ms = 5000
stop_skew_ms = 30000
max_skew_breaches_per_pool = 10
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_success"
`, 0o644)
	writeBenchFile(t, filepath.Join(root, "harness", "prompt.md"), "Initial solver instructions\n", 0o644)
	writeBenchFile(t, filepath.Join(root, "configs", "solver-a.json"), `{"mode":"fast"}`, 0o644)
	writeBenchFile(t, filepath.Join(root, "notes", "guide.md"), "Helpful domain notes\n", 0o644)
	return root
}

func TestBenchmarkProject(t *testing.T) {
	sentinel := filepath.Join(t.TempDir(), "adapter-ran.marker")
	root := setupBenchProjectFixture(t, sentinel)
	// Ensure no docker probe occurs during project.Load even when PATH has no docker.
	t.Setenv("PATH", "/nonexistent-bin")

	validTOML := `format = 2
name = "repair-bench"
mode = "benchmark"

[benchmark]
adapter = "adapters/repo-repair/adapter.toml"
pack = "packs/repair/pack.lock.json"
protocol = "protocols/comparison.toml"
require_conformance = true

[benchmark.products.solver-a]
product = "claude-code"
entrypoint = ["/usr/local/bin/claude-entry"]
config = "configs/solver-a.json"
image = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
settings = { reasoning_effort = "high", max_output_tokens = "4096" }

[runtime.solver]
backend = "docker"
image = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
cpus = 2
memory_mib = 4096
pids = 256
network = "none"

[runtime.developer]
backend = "docker"
image = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
network = "none"

[runtime.verifier]
backend = "docker"
image = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
network = "none"

[agent]
product = "claude-code"
model = "solver-m1"
editable = ["harness"]
hours_per_task = 0.5

[developer]
product = "portable"
model = "dev-m1"
hours = 1.0
requests = 50

[materials]
paths = ["notes"]
`
	writeBenchFile(t, filepath.Join(root, "project.toml"), validTOML, 0o600)

	p, err := Load(root, "")
	if err != nil {
		t.Fatalf("Load valid benchmark project: %v", err)
	}
	if p == nil || !p.IsBenchmark() {
		t.Fatalf("expected benchmark project, got %+v", p)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatal("adapter script was executed during project.Load")
	}
	if p.Pack == nil || p.Benchmark == nil || p.Protocol == nil || p.Runtime == nil || !p.Benchmark.RequireConformance {
		t.Fatalf("missing benchmark/pack/protocol/runtime/require_conformance fields: %+v", p)
	}
	if len(p.Tasks.Practice) != 1 || p.Tasks.Practice[0] != "p1" || len(p.Tasks.Exam) != 1 || p.Tasks.Exam[0] != "r1" {
		t.Fatalf("unexpected tasks split: practice=%v exam=%v", p.Tasks.Practice, p.Tasks.Exam)
	}
	if p.Tasks.Groups["p1"] != "g1" || p.Tasks.Groups["r1"] != "g2" {
		t.Fatalf("unexpected task groups: %v", p.Tasks.Groups)
	}
	// Adopted from comparison.toml when omitted in [limits] and [exam].
	if p.Limits.Parallel != 4 || p.Exam.Repeats != 3 {
		t.Fatalf("expected protocol parallel_runs=4 repeats=3, got parallel=%d repeats=%d", p.Limits.Parallel, p.Exam.Repeats)
	}
	// Pure docker across all 3 roles must NOT require HB_TRUSTED_NATIVE=1.
	if p.RequiresTrustedNative() {
		t.Fatal("pure-docker roles should not require HB_TRUSTED_NATIVE=1")
	}
	if p.RequiresTrustedNative("verifier") || p.RequiresTrustedNative("solver", "developer", "verifier") {
		t.Fatal("pure-docker role subsets should not require HB_TRUSTED_NATIVE=1")
	}

	t.Run("default script product uses the declared entrypoint instead of site registration", func(t *testing.T) {
		doc := strings.Replace(validTOML, `product = "claude-code"`, `product = "hb-file-program"`, 1)
		doc = strings.Replace(doc, `product = "claude-code"`, `product = "solver-a"`, 1)
		doc = strings.Replace(doc, `settings = { reasoning_effort = "high", max_output_tokens = "4096" }`, "", 1)
		writeBenchFile(t, filepath.Join(root, "project.toml"), doc, 0o600)
		q, err := Load(root, "")
		if err != nil || q.BenchmarkSolverBaseProduct() != "hb-file-program" || q.RequiresTrustedNative() {
			t.Fatalf("mapped Docker file program: %v", err)
		}
		for name, invalid := range map[string]string{
			"bare reserved name": strings.Replace(doc, `product = "solver-a"`, `product = "hb-file-program"`, 1),
			"no entrypoint":      strings.Replace(doc, `entrypoint = ["/usr/local/bin/claude-entry"]`, "", 1),
			"no editable":        strings.Replace(doc, `editable = ["harness"]`, "", 1),
		} {
			writeBenchFile(t, filepath.Join(root, "project.toml"), invalid, 0o600)
			if _, err := Load(root, ""); err == nil || !strings.Contains(err.Error(), "BENCHMARK_CONFIG") {
				t.Errorf("%s: expected benchmark configuration error, got %v", name, err)
			}
		}
	})

	t.Run("HB_TRUSTED_NATIVE required for trusted-native, official-runner, or omitted role", func(t *testing.T) {
		for name, repl := range map[string]string{
			"trusted-native verifier":  strings.Replace(validTOML, "[runtime.verifier]\nbackend = \"docker\"\nimage = \"sha256:3333333333333333333333333333333333333333333333333333333333333333\"\nnetwork = \"none\"", "[runtime.verifier]\nbackend = \"trusted-native\"", 1),
			"official-runner verifier": strings.Replace(validTOML, "[runtime.verifier]\nbackend = \"docker\"\nimage = \"sha256:3333333333333333333333333333333333333333333333333333333333333333\"\nnetwork = \"none\"", "[runtime.verifier]\nbackend = \"official-runner\"", 1),
			"omitted developer role":   strings.Replace(validTOML, "[runtime.developer]\nbackend = \"docker\"\nimage = \"sha256:2222222222222222222222222222222222222222222222222222222222222222\"\nnetwork = \"none\"", "", 1),
		} {
			writeBenchFile(t, filepath.Join(root, "project.toml"), repl, 0o600)
			q, err := Load(root, "")
			if err != nil {
				t.Fatalf("%s: Load failed: %v", name, err)
			}
			if !q.RequiresTrustedNative() {
				t.Errorf("%s: expected RequiresTrustedNative() == true", name)
			}
		}
	})

	t.Run("rejects conflicting sections and invalid runtime or product configs", func(t *testing.T) {
		badCases := map[string]string{
			"conflicting tasks":       validTOML + "\n[tasks]\npath = \"cases\"\npractice = [\"p1\"]\nexam = [\"r1\"]\n",
			"conflicting evaluation":  validTOML + "\n[evaluation]\nrule = \"r.md\"\n",
			"official-runner solver":  strings.Replace(validTOML, "[runtime.solver]\nbackend = \"docker\"", "[runtime.solver]\nbackend = \"official-runner\"", 1),
			"docker without image":    strings.Replace(validTOML, "image = \"sha256:2222222222222222222222222222222222222222222222222222222222222222\"\n", "", 1),
			"docker bridge network":   strings.Replace(validTOML, "network = \"none\"", "network = \"host\"", 1),
			"unknown bench product":   strings.Replace(validTOML, "product = \"claude-code\"", "product = \"nonexistent-prod\"", 1),
			"invalid bench setting":   strings.Replace(validTOML, "reasoning_effort = \"high\"", "effort = \"high\"", 1),
			"missing product config":  strings.Replace(validTOML, "config = \"configs/solver-a.json\"", "config = \"configs/missing.json\"", 1),
			"protocol limit clash":    validTOML + "\n[limits]\nparallel_runs = 2\n",
			"protocol exam clash":     validTOML + "\n[exam]\nrepeats = 1\n",
			"editable overlaps pack":  strings.Replace(validTOML, "editable = [\"harness\"]", "editable = [\"packs/repair\"]", 1),
			"bad require_conformance": strings.Replace(validTOML, "require_conformance = true", "require_conformance = \"yes\"", 1),
		}
		for name, doc := range badCases {
			writeBenchFile(t, filepath.Join(root, "project.toml"), doc, 0o600)
			if _, err := Load(root, ""); err == nil {
				t.Errorf("%s: expected Load error, got nil", name)
			}
		}
	})
}

func TestBenchmarkEnvironmentsAndMatrixSchema(t *testing.T) {
	root := setupBenchProjectFixture(t, "")
	t.Setenv("PATH", "/nonexistent-bin")

	matrixTOML := `format = 2
name = "repair-matrix"
mode = "benchmark"

[benchmark]
adapter = "adapters/repo-repair/adapter.toml"
pack = "packs/repair/pack.lock.json"
protocol = "protocols/comparison.toml"
require_conformance = true

[benchmark.environments.env-a]
backend = "docker"
image_ref = "local/repair-env:1.0"
image_id = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
platform = "linux/amd64"
workdir = "/workspace"
user = "agent"
env = { REPAIR_MODE = "strict" }

[benchmark.products.solver-a]
product = "claude-code"
entrypoint = ["/usr/local/bin/claude-entry"]
config = "configs/solver-a.json"
image_ref = "local/claude:1.0"
image_id = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
settings = { reasoning_effort = "high", max_output_tokens = "4096" }

[benchmark.matrix.env-a.solver-a]
image_ref = "local/repair-claude:1.0"
image_id = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
platform = "linux/amd64"
workdir = "/workspace"
user = "agent"

[benchmark.matrix.env-a.solver-a.verifier]
image_id = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
workdir = "/hb/adapter"
user = "1000:1000"

[runtime.solver]
backend = "docker"
image_id = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
network = "none"

[runtime.developer]
backend = "trusted-native"

[runtime.verifier]
backend = "docker"
image_id = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
network = "none"

[agent]
product = "solver-a"
model = "solver-m1"
editable = ["harness"]
hours_per_task = 0.5

[developer]
product = "portable"
model = "dev-m1"
hours = 1.0
requests = 50
`
	writeBenchFile(t, filepath.Join(root, "project.toml"), matrixTOML, 0o600)

	p, err := Load(root, "")
	if err != nil {
		t.Fatalf("Load matrix benchmark project failed: %v", err)
	}
	if p.Benchmark.Environments["env-a"].User != "agent" || p.Benchmark.Matrix["env-a"]["solver-a"].Verifier == nil {
		t.Fatalf("parsed environments/matrix missing expected fields: %+v", p.Benchmark)
	}
	_, bCfg, rtCfg, _, packDir, err := LoadBenchmarkConfigOnly(root)
	if err != nil || bCfg == nil || rtCfg == nil || packDir == "" {
		t.Fatalf("LoadBenchmarkConfigOnly failed: err=%v bCfg=%v rtCfg=%v packDir=%q", err, bCfg, rtCfg, packDir)
	}
}
