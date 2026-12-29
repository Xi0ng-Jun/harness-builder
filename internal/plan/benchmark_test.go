package plan

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/executor"
	"harness-builder/internal/identity"
	"harness-builder/internal/site"
)

func makeWritableBench(root string) {
	filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.Type()&fs.ModeSymlink == 0 {
			if info, ierr := d.Info(); ierr == nil {
				os.Chmod(path, info.Mode().Perm()|0o700)
			}
		}
		return nil
	})
}

func writePlanBenchFile(t *testing.T, path, content string, mode os.FileMode) {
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

type benchPlanFixture struct {
	root       string
	adapterSrc string
	dataSrc    string
	packDir    string
	sentinel   string
	dockerMark string
}

func newBenchPlanFixture(t *testing.T, runtimeTOML string) benchPlanFixture {
	t.Helper()
	outer := t.TempDir()
	t.Cleanup(func() { makeWritableBench(outer) })

	f := benchPlanFixture{
		root:       filepath.Join(outer, "proj"),
		adapterSrc: filepath.Join(outer, "raw", "adapter"),
		dataSrc:    filepath.Join(outer, "raw", "source"),
		sentinel:   filepath.Join(outer, "adapter-executed.sentinel"),
		dockerMark: filepath.Join(outer, "docker-executed.sentinel"),
	}
	f.packDir = filepath.Join(f.root, "packs", "repair")
	if err := os.MkdirAll(f.root, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := site.Prepare(f.root, site.Options{Local: true, Apply: true, Model: "offline-m"}); err != nil {
		t.Fatal(err)
	}

	writePlanBenchFile(t, filepath.Join(f.adapterSrc, "adapter.toml"), `schema = 1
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

	scoreScript := "#!/bin/sh\necho ran >> " + f.sentinel + "\n" + `req=$(cat)
sub=$(printf '%s' "$req" | sed -n 's/.*"submission":"\([^"]*\)".*/\1/p')
priv=$(printf '%s' "$req" | sed -n 's/.*"private":"\([^"]*\)".*/\1/p')
out=$(printf '%s' "$req" | sed -n 's/.*"output":"\([^"]*\)".*/\1/p')
score=0
if [ -f "$sub/answer.txt" ] && cmp -s "$sub/answer.txt" "$priv/expected.txt"; then score=1; fi
echo ok > "$out/result.txt"
printf '{"schema":1,"status":"scored","score":%s,"evidence":["result.txt"],"execution":{"cwd":"%s","services":[{"name":"verify","argv":["check"],"exit_code":0}]}}' "$score" "$sub"
`
	writePlanBenchFile(t, filepath.Join(f.adapterSrc, "score"), scoreScript, 0o755)
	writePlanBenchFile(t, filepath.Join(f.adapterSrc, "official"), scoreScript, 0o755)

	writePlanBenchFile(t, filepath.Join(f.dataSrc, "catalog.json"), `{"schema":1,"dataset_id":"repair-set","revision":"v1",
"environments":{"env-a":{"profile":"plain"}},
"tasks":[
{"id":"p1","split":"practice","group":"grp-1","public":{"instruction":"tasks/p1/instruction.md","workspace":"tasks/p1/workspace"},"private":"private/p1","environment":"env-a",
 "checks":{"reference":"checks/p1/ref","wrong":"checks/p1/wrong","expected":{"reference":1,"wrong":0}}},
{"id":"p2","split":"practice","group":"grp-2","public":{"instruction":"tasks/p2/instruction.md","workspace":"tasks/p2/workspace"},"private":"private/p2","environment":"env-a",
 "checks":{"reference":"checks/p2/ref","wrong":"checks/p2/wrong","expected":{"reference":1,"wrong":0}}},
{"id":"secret-reserved-99","split":"reserved","group":"secret-group-99","source_id":"secret-src-99","public":{"instruction":"tasks/r99/instruction.md","workspace":"tasks/r99/workspace"},"private":"private/r99","environment":"env-a"}
]}`, 0o644)
	for _, id := range []string{"p1", "p2", "r99"} {
		writePlanBenchFile(t, filepath.Join(f.dataSrc, "tasks", id, "instruction.md"), "Task "+id+"\n", 0o644)
		writePlanBenchFile(t, filepath.Join(f.dataSrc, "tasks", id, "workspace", "README.md"), "ws "+id+"\n", 0o644)
	}
	writePlanBenchFile(t, filepath.Join(f.dataSrc, "private", "p1", "expected.txt"), "ans-p1\n", 0o644)
	writePlanBenchFile(t, filepath.Join(f.dataSrc, "private", "p2", "expected.txt"), "ans-p2\n", 0o644)
	writePlanBenchFile(t, filepath.Join(f.dataSrc, "private", "r99", "expected.txt"), "TOP_SECRET_HOLDOUT_42\n", 0o644)
	for _, tc := range []struct{ id, ans string }{{"p1", "ans-p1\n"}, {"p2", "ans-p2\n"}} {
		writePlanBenchFile(t, filepath.Join(f.dataSrc, "checks", tc.id, "ref", "README.md"), "ws "+tc.id+"\n", 0o644)
		writePlanBenchFile(t, filepath.Join(f.dataSrc, "checks", tc.id, "ref", "answer.txt"), tc.ans, 0o644)
		writePlanBenchFile(t, filepath.Join(f.dataSrc, "checks", tc.id, "wrong", "README.md"), "ws "+tc.id+"\n", 0o644)
		writePlanBenchFile(t, filepath.Join(f.dataSrc, "checks", tc.id, "wrong", "answer.txt"), "wrong\n", 0o644)
	}

	f.reprepare(t)
	writePlanBenchFile(t, filepath.Join(f.root, "protocols", "comparison.toml"), `schedule = "paired"
seed = 41
repeats = 2
parallel_runs = 2
max_start_skew_ms = 5000
stop_skew_ms = 30000
max_skew_breaches_per_pool = 5
round_barrier = true
invalid_reruns = 0
metric = "first_attempt_success"
`, 0o644)
	writePlanBenchFile(t, filepath.Join(f.root, "harness", "prompt.md"), "Solve carefully.\n", 0o644)
	f.writeProjectTOML(t, runtimeTOML, "hours_per_task = 0.5")
	return f
}

func (f benchPlanFixture) reprepare(t *testing.T) *benchmark.Pack {
	t.Helper()
	makeWritableBench(f.packDir)
	os.RemoveAll(f.packDir)
	projAdapter := filepath.Join(f.root, "adapters", "repo-repair")
	makeWritableBench(projAdapter)
	os.RemoveAll(projAdapter)
	if err := os.CopyFS(projAdapter, os.DirFS(f.adapterSrc)); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(f.packDir), 0o755); err != nil {
		t.Fatal(err)
	}
	pk, err := benchmark.Prepare(context.Background(), projAdapter, f.dataSrc, f.packDir, benchmark.PrepareOptions{})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	return pk
}

func (f benchPlanFixture) writeProjectTOML(t *testing.T, runtimeTOML, agentExtra string) {
	t.Helper()
	doc := `format = 2
name = "repair-bench"
mode = "benchmark"

[benchmark]
adapter = "adapters/repo-repair/adapter.toml"
pack = "packs/repair/pack.lock.json"
protocol = "protocols/comparison.toml"

` + runtimeTOML + `

[agent]
product = "portable"
model = "solver-m1"
editable = ["harness"]
` + agentExtra + `

[developer]
product = "portable"
model = "dev-m1"
hours = 0.5
requests = 20
`
	writePlanBenchFile(t, filepath.Join(f.root, "project.toml"), doc, 0o600)
}

func testMethod(t *testing.T) Object {
	t.Helper()
	m := Object{"name": "default", "protocol": "v1", "brief": "Improve solver."}
	id, err := identity.Digest(m)
	if err != nil {
		t.Fatal(err)
	}
	m["method_id"] = id
	return m
}

func TestPlanReadOnly(t *testing.T) {
	dockerRuntime := `[runtime.solver]
backend = "docker"
image = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
network = "none"
[runtime.developer]
backend = "docker"
image = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
network = "none"
[runtime.verifier]
backend = "docker"
image = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
network = "none"`

	f := newBenchPlanFixture(t, dockerRuntime)
	fakeBin := t.TempDir()
	writePlanBenchFile(t, filepath.Join(fakeBin, "docker"), "#!/bin/sh\necho docker-called >> "+f.dockerMark+"\nexit 1\n", 0o755)
	t.Setenv("PATH", fakeBin+":/usr/bin:/bin")
	t.Setenv("HB_TRUSTED_NATIVE", "")

	method := testMethod(t)
	pl, err := Resolve(f.root, "", method)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	preview, _ := pl.Preview("", nil)
	if preview["plan_id"] != pl.ID || preview["evaluation_id"] != pl.Inputs["evaluation_id"] {
		t.Fatalf("preview ids mismatch: %v", preview)
	}
	condID, _ := pl.Inputs["condition_id"].(string)
	evalID, _ := pl.Inputs["evaluation_id"].(string)
	if len(condID) != 64 || len(evalID) != 64 || len(pl.ID) != 64 || condID == evalID || evalID == pl.ID {
		t.Fatalf("expected distinct 64-hex condition_id=%q evaluation_id=%q plan_id=%q", condID, evalID, pl.ID)
	}
	if pl.Inputs["target"] != "deliver" {
		t.Fatalf("expected target=deliver, got %v", pl.Inputs["target"])
	}

	// Assert 100% pure preview: no adapter execution, no docker call, no experiment or task-check dir.
	if _, err := os.Stat(f.sentinel); !os.IsNotExist(err) {
		t.Fatal("adapter script was executed during plan preview")
	}
	if _, err := os.Stat(f.dockerMark); !os.IsNotExist(err) {
		t.Fatal("docker was invoked during plan preview")
	}
	for _, forbidden := range []string{".hb/experiments", "task-check", "state"} {
		if _, err := os.Stat(filepath.Join(f.root, forbidden)); !os.IsNotExist(err) {
			t.Fatalf("plan preview created %s", forbidden)
		}
	}

	origPackID := pl.Project.Pack.Lock.PackID
	origPubPackID := pl.Project.Pack.Lock.PublicPackID
	origPlanID := pl.ID

	t.Run("moving project and pack directory preserves pack_id, public_pack_id, condition_id, evaluation_id, plan_id", func(t *testing.T) {
		moved := filepath.Join(t.TempDir(), "relocated", "bench-project")
		if err := os.MkdirAll(filepath.Dir(moved), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(f.root, moved); err != nil {
			t.Fatal(err)
		}
		defer os.Rename(moved, f.root)

		movedPlan, err := Resolve(moved, "", method)
		if err != nil {
			t.Fatalf("Resolve moved project: %v", err)
		}
		if movedPlan.Project.Pack.Lock.PackID != origPackID || movedPlan.Project.Pack.Lock.PublicPackID != origPubPackID {
			t.Fatalf("pack IDs changed on move: got %s / %s", movedPlan.Project.Pack.Lock.PackID, movedPlan.Project.Pack.Lock.PublicPackID)
		}
		if movedPlan.Inputs["condition_id"] != condID || movedPlan.Inputs["evaluation_id"] != evalID || movedPlan.ID != origPlanID {
			t.Fatalf("plan digests changed on move: cond=%v eval=%v plan=%s (want %s)", movedPlan.Inputs["condition_id"], movedPlan.Inputs["evaluation_id"], movedPlan.ID, origPlanID)
		}
	})

	t.Run("harness edit changes evaluation_id and plan_id while preserving condition_id", func(t *testing.T) {
		promptPath := filepath.Join(f.root, "harness", "prompt.md")
		writePlanBenchFile(t, promptPath, "Solve carefully v2.\n", 0o644)
		defer writePlanBenchFile(t, promptPath, "Solve carefully.\n", 0o644)

		p2, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if p2.Inputs["condition_id"] != condID {
			t.Fatalf("condition_id should exclude harness version diff: got %v want %s", p2.Inputs["condition_id"], condID)
		}
		if p2.Inputs["evaluation_id"] == evalID || p2.ID == origPlanID {
			t.Fatal("harness edit must change evaluation_id and plan_id")
		}
		if err := pl.Recheck(context.Background()); err == nil {
			t.Fatal("Recheck accepted modified harness")
		}
	})

	t.Run("1-byte script, task group, image ID, scoring rule, or limit invalidates old plan_id", func(t *testing.T) {
		// 1. Image ID change
		f.writeProjectTOML(t, strings.Replace(dockerRuntime, "33333333", "44444444", 1), "hours_per_task = 0.5")
		if pImg, err := Resolve(f.root, "", method); err != nil || pImg.ID == origPlanID || pImg.Inputs["condition_id"] == condID {
			t.Fatalf("image ID change did not invalidate plan_id: err=%v id=%v", err, pImg)
		}
		if err := pl.Recheck(context.Background()); err == nil {
			t.Fatal("Recheck accepted image ID change")
		}
		f.writeProjectTOML(t, dockerRuntime, "hours_per_task = 0.5")

		// 2. Project limit change
		f.writeProjectTOML(t, dockerRuntime, "hours_per_task = 0.75")
		if pLim, err := Resolve(f.root, "", method); err != nil || pLim.ID == origPlanID || pLim.Inputs["condition_id"] == condID {
			t.Fatalf("limit change did not invalidate plan_id: err=%v", err)
		}
		f.writeProjectTOML(t, dockerRuntime, "hours_per_task = 0.5")

		// 3. 1-byte adapter script change (both before and after re-prepare)
		origScore, _ := os.ReadFile(filepath.Join(f.adapterSrc, "score"))
		mutScore := strings.Replace(string(origScore), "echo ok >", "echo OK >", 1)
		writePlanBenchFile(t, filepath.Join(f.root, "adapters", "repo-repair", "score"), mutScore, 0o755)
		if _, err := Resolve(f.root, "", method); err == nil {
			t.Fatal("unprepared adapter drift should be rejected")
		}
		writePlanBenchFile(t, filepath.Join(f.adapterSrc, "score"), mutScore, 0o755)
		f.reprepare(t)
		if pScript, err := Resolve(f.root, "", method); err != nil || pScript.ID == origPlanID {
			t.Fatalf("1-byte script change did not invalidate plan_id: err=%v", err)
		}
		if err := pl.Recheck(context.Background()); err == nil {
			t.Fatal("Recheck accepted 1-byte script change")
		}
		writePlanBenchFile(t, filepath.Join(f.adapterSrc, "score"), string(origScore), 0o755)

		// 4. Scoring rule change in adapter.toml
		origManifest, _ := os.ReadFile(filepath.Join(f.adapterSrc, "adapter.toml"))
		writePlanBenchFile(t, filepath.Join(f.adapterSrc, "adapter.toml"), strings.Replace(string(origManifest), "pass_at = 1", "pass_at = 0.5", 1), 0o644)
		f.reprepare(t)
		if pRule, err := Resolve(f.root, "", method); err != nil || pRule.ID == origPlanID {
			t.Fatalf("scoring rule change did not invalidate plan_id: err=%v", err)
		}

		// 5. Submission limit change in adapter.toml
		writePlanBenchFile(t, filepath.Join(f.adapterSrc, "adapter.toml"), strings.Replace(string(origManifest), "max_files = 10", "max_files = 11", 1), 0o644)
		f.reprepare(t)
		if pSubLim, err := Resolve(f.root, "", method); err != nil || pSubLim.ID == origPlanID {
			t.Fatalf("submission limit change did not invalidate plan_id: err=%v", err)
		}
		writePlanBenchFile(t, filepath.Join(f.adapterSrc, "adapter.toml"), string(origManifest), 0o644)

		// 6. Task group change in catalog.json
		origCat, _ := os.ReadFile(filepath.Join(f.dataSrc, "catalog.json"))
		writePlanBenchFile(t, filepath.Join(f.dataSrc, "catalog.json"), strings.Replace(string(origCat), `"group":"grp-2"`, `"group":"grp-3"`, 1), 0o644)
		f.reprepare(t)
		if pGrp, err := Resolve(f.root, "", method); err != nil || pGrp.ID == origPlanID {
			t.Fatalf("task group change did not invalidate plan_id: err=%v", err)
		}
		writePlanBenchFile(t, filepath.Join(f.dataSrc, "catalog.json"), string(origCat), 0o644)
		f.reprepare(t)

		// Restoring exact original inputs restores exact original plan_id.
		restored, err := Resolve(f.root, "", method)
		if err != nil || restored.ID != origPlanID {
			t.Fatalf("restored plan_id=%v err=%v, want %s", restored, err, origPlanID)
		}
	})

	t.Run("references conformance proof when present without self-reference", func(t *testing.T) {
		os.Remove(f.sentinel)
		proofDir := filepath.Join(filepath.Dir(f.packDir), "proofs")
		pk, err := benchmark.LoadPack(f.packDir)
		if err != nil {
			t.Fatal(err)
		}
		// A native-only conformance proof must NOT satisfy a docker verifier plan.
		nativeRep, err := benchmark.CheckConformance(context.Background(), pk, benchmark.ConformanceOptions{ProofDir: proofDir})
		if err != nil || nativeRep.Status != benchmark.ConformanceVerified {
			t.Fatalf("native CheckConformance: %v %+v", err, nativeRep)
		}
		stalePlan, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if staleProof, _ := stalePlan.Inputs["conformance_proof"].(Object); staleProof != nil {
			t.Fatalf("docker verifier plan unexpectedly bound native proof: %v", staleProof)
		}

		// Produce a conformance proof matching the plan's docker verifier profile.
		verifyDockerBin := installFakeDockerForVerifier(t, filepath.Join(t.TempDir(), "verify-docker.mark"))
		confOpts, err := pl.VerifierConformanceOptions()
		if err != nil {
			t.Fatal(err)
		}
		confOpts.ProofDir = proofDir
		dr, err := benchmark.NewDockerVerifierRunner(benchmark.DockerVerifierOptions{
			Profile:   *confOpts.Verifier,
			DockerBin: filepath.Join(verifyDockerBin, "docker"),
		})
		if err != nil {
			t.Fatal(err)
		}
		defer dr.Close()
		confOpts.Runner = dr
		rep, err := benchmark.CheckConformance(context.Background(), pk, confOpts)
		if err != nil || rep.Status != benchmark.ConformanceVerified {
			t.Fatalf("CheckConformance: %v %+v", err, rep)
		}
		os.Remove(f.sentinel)
		os.Remove(f.dockerMark)

		withProof, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(f.sentinel); !os.IsNotExist(err) {
			t.Fatal("Resolve with proof executed adapter script")
		}
		if _, err := os.Stat(f.dockerMark); !os.IsNotExist(err) {
			t.Fatal("Resolve with proof executed docker CLI")
		}
		if withProof.ID == origPlanID {
			t.Fatal("binding conformance proof must update plan_id")
		}
		proofObj, ok := withProof.Inputs["conformance_proof"].(Object)
		if !ok || proofObj["proof_key"] != rep.ProofKey || proofObj["status"] != benchmark.ConformanceVerified {
			t.Fatalf("unexpected conformance_proof in Inputs: %v", withProof.Inputs["conformance_proof"])
		}
	})
}

func TestBenchmarkQualifyAndFreeze(t *testing.T) {
	method := testMethod(t)

	t.Run("trusted-native enforces HB_TRUSTED_NATIVE and preserves private pack scoring files on freeze", func(t *testing.T) {
		nativeRuntime := `[runtime.solver]
backend = "trusted-native"
[runtime.developer]
backend = "trusted-native"
[runtime.verifier]
backend = "trusted-native"`
		f := newBenchPlanFixture(t, nativeRuntime)
		pl, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}

		// Fail closed without HB_TRUSTED_NATIVE=1.
		t.Setenv("HB_TRUSTED_NATIVE", "")
		if _, err := pl.Qualify(context.Background(), "", nil); err == nil {
			t.Fatal("Qualify succeeded without HB_TRUSTED_NATIVE=1 on trusted-native verifier")
		}
		if _, err := os.Stat(f.sentinel); !os.IsNotExist(err) {
			t.Fatal("adapter script ran despite missing HB_TRUSTED_NATIVE=1")
		}

		// Succeed with HB_TRUSTED_NATIVE=1.
		t.Setenv("HB_TRUSTED_NATIVE", "1")
		oneSample, err := pl.Qualify(context.Background(), "p1", nil)
		if err != nil || oneSample["passed"] != true {
			t.Fatalf("Qualify --test-one p1 failed: err=%v sample=%v", err, oneSample)
		}
		if _, err := pl.Qualify(context.Background(), "", nil); err != nil {
			t.Fatalf("Qualify --test failed: %v", err)
		}
		preview, code := pl.Preview("", nil)
		if code != 0 || preview["ready"] != true {
			t.Fatalf("expected ready preview after Qualify, got code=%d preview=%v", code, preview)
		}

		// FreezePack preserves private scoring files and sealed pack integrity.
		packState := t.TempDir()
		t.Cleanup(func() { makeWritableBench(packState) })
		packSnap, err := pl.FreezePack(context.Background(), packState)
		if err != nil || len(packSnap) != 64 {
			t.Fatalf("FreezePack: %v %q", err, packSnap)
		}
		frozenPack, err := benchmark.LoadPack(filepath.Join(packState, "frozen", "pack"))
		if err != nil || frozenPack.Lock.PackID != pl.Project.Pack.Lock.PackID {
			t.Fatalf("LoadPack on frozen pack failed: %v", err)
		}

		// FreezeStudy + StudyRound compatibility.
		studyState := t.TempDir()
		t.Cleanup(func() { makeWritableBench(studyState) })
		if _, err := pl.FreezeStudy(context.Background(), studyState, Object{"inputs": pl.Inputs}); err != nil {
			t.Fatalf("FreezeStudy: %v", err)
		}
		roundMarker := Object{"name": "r001", "method": "default", "method_id": method["method_id"], "pair": 1, "arm": "fresh"}
		roundPlan, err := pl.StudyRound(method, roundMarker, "", "")
		if err != nil {
			t.Fatalf("StudyRound: %v", err)
		}
		roundState := t.TempDir()
		t.Cleanup(func() { makeWritableBench(roundState) })
		if _, err := roundPlan.Freeze(context.Background(), roundState, roundPlan.ID); err != nil {
			t.Fatalf("StudyRound Freeze: %v", err)
		}

		// Freeze optimization experiment and verify formal scoring still works from frozen pack.
		optPlan, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if err := optPlan.Configure("10m", "5m"); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HB_TRUSTED_NATIVE", "")
		if _, err := optPlan.Freeze(context.Background(), t.TempDir(), optPlan.ID); err == nil {
			t.Fatal("Freeze succeeded without HB_TRUSTED_NATIVE=1 on trusted-native project")
		}
		t.Setenv("HB_TRUSTED_NATIVE", "1")
		optState := t.TempDir()
		t.Cleanup(func() { makeWritableBench(optState) })
		snap, err := optPlan.Freeze(context.Background(), optState, optPlan.ID)
		if err != nil {
			t.Fatalf("Freeze optimization: %v", err)
		}
		if _, err := identity.Check(filepath.Join(optState, "frozen"), optPlan.Inputs, optPlan.ID, snap); err != nil {
			t.Fatalf("identity.Check: %v", err)
		}
		// Developer practice projection must NOT contain private expected.txt or reserved task r99.
		if _, err := os.Stat(filepath.Join(optState, "frozen", "scenario", "practice", "p1", "expected.txt")); !os.IsNotExist(err) {
			t.Fatal("private expected.txt leaked into scenario/practice")
		}
		if _, err := os.Stat(filepath.Join(optState, "frozen", "scenario", "practice", "secret-reserved-99")); !os.IsNotExist(err) {
			t.Fatal("reserved task leaked into scenario/practice")
		}
		// Frozen pack MUST still retain private scoring files required for formal grading.
		optFrozenPack, err := benchmark.LoadPack(filepath.Join(optState, "frozen", "pack"))
		if err != nil {
			t.Fatalf("frozen pack LoadPack failed: %v", err)
		}
		tp, _ := optFrozenPack.TaskPaths("p1")
		baseHash, _ := optFrozenPack.BaselineHash("p1")
		subDir := filepath.Join(t.TempDir(), "sub")
		t.Cleanup(func() { makeWritableBench(filepath.Dir(subDir)) })
		if _, err := benchmark.Capture(tp.Workspace, tp.Reference, subDir, optFrozenPack.Manifest.Submission, baseHash); err != nil {
			t.Fatal(err)
		}
		gradeOut := filepath.Join(t.TempDir(), "grade")
		g, err := benchmark.ScoreSubmission(context.Background(), optFrozenPack, "p1", subDir, gradeOut, benchmark.GradeOptions{})
		if err != nil || !g.InfraOK || g.RawScore == nil || *g.RawScore != 1 {
			t.Fatalf("formal grading from frozen pack failed: err=%v grade=%+v", err, g)
		}
	})

	t.Run("pure docker never downgrades to native and does not require HB_TRUSTED_NATIVE", func(t *testing.T) {
		dockerRuntime := `[runtime.solver]
backend = "docker"
image = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
network = "none"
[runtime.developer]
backend = "docker"
image = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
network = "none"
[runtime.verifier]
backend = "docker"
image = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
cpus = 1
memory_mib = 512
pids = 64
network = "none"`
		f := newBenchPlanFixture(t, dockerRuntime)
		t.Setenv("HB_TRUSTED_NATIVE", "")
		t.Setenv("PATH", "/nonexistent-bin")

		pl, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		// Without docker on PATH, Qualify MUST fail clearly with a Docker error and NEVER run native script!
		_, err = pl.Qualify(context.Background(), "", nil)
		if err == nil || strings.Contains(err.Error(), "HB_TRUSTED_NATIVE") {
			t.Fatalf("expected clear docker unavailable error (not HB_TRUSTED_NATIVE or silent native fallback), got: %v", err)
		}
		if _, statErr := os.Stat(f.sentinel); !os.IsNotExist(statErr) {
			t.Fatal("CRITICAL: docker verifier silently downgraded to native script execution!")
		}
	})

	t.Run("pure docker Freeze succeeds without HB_TRUSTED_NATIVE when pre-qualified via docker CLI", func(t *testing.T) {
		dockerRuntime := `[runtime.solver]
backend = "docker"
image = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
network = "none"
[runtime.developer]
backend = "docker"
image = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
network = "none"
[runtime.verifier]
backend = "docker"
image = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
cpus = 1
memory_mib = 512
pids = 64
network = "none"`
		f := newBenchPlanFixture(t, dockerRuntime)
		fakeBin := installFakeDockerForVerifier(t, f.dockerMark)
		t.Setenv("HB_TRUSTED_NATIVE", "")
		t.Setenv("PATH", fakeBin+":/usr/bin:/bin")

		pl, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pl.Qualify(context.Background(), "", nil); err != nil {
			t.Fatalf("pure-docker Qualify without HB_TRUSTED_NATIVE failed: %v", err)
		}
		if _, statErr := os.Stat(f.dockerMark); statErr != nil {
			t.Fatal("expected docker CLI to be used by docker verifier")
		}
		optPlan, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if err := optPlan.Configure("10m", "5m"); err != nil {
			t.Fatal(err)
		}
		optState := t.TempDir()
		t.Cleanup(func() { makeWritableBench(optState) })
		if _, err := optPlan.Freeze(context.Background(), optState, optPlan.ID); err != nil {
			t.Fatalf("pure-docker Freeze without HB_TRUSTED_NATIVE failed: %v", err)
		}
	})
}

func TestBenchmarkExamBinding(t *testing.T) {
	dockerRuntime := `[runtime.solver]
backend = "docker"
image = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
network = "none"
[runtime.developer]
backend = "docker"
image = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
network = "none"
[runtime.verifier]
backend = "docker"
image = "sha256:3333333333333333333333333333333333333333333333333333333333333333"
network = "none"`
	f := newBenchPlanFixture(t, dockerRuntime)
	method := testMethod(t)

	ownerPlan, err := Resolve(f.root, "", method)
	if err != nil {
		t.Fatal(err)
	}
	ownerBind, err := ownerPlan.ExamBinding()
	if err != nil {
		t.Fatalf("owner ExamBinding: %v", err)
	}

	// Build exported public project with ExportPublic pack.
	pubRoot := filepath.Join(t.TempDir(), "public-proj")
	t.Cleanup(func() { makeWritableBench(pubRoot) })
	if err := os.MkdirAll(filepath.Join(pubRoot, "packs"), 0o755); err != nil {
		t.Fatal(err)
	}
	pubPack, err := benchmark.ExportPublic(ownerPlan.Project.Pack, filepath.Join(pubRoot, "packs", "repair"))
	if err != nil {
		t.Fatalf("ExportPublic: %v", err)
	}
	if _, err := site.Prepare(pubRoot, site.Options{Local: true, Apply: true, Model: "offline-m"}); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"protocols/comparison.toml", "harness/prompt.md", "project.toml"} {
		raw, err := os.ReadFile(filepath.Join(f.root, rel))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Replace(string(raw), `adapter = "adapters/repo-repair/adapter.toml"`, `adapter = "packs/repair/adapter/adapter.toml"`, 1)
		writePlanBenchFile(t, filepath.Join(pubRoot, rel), text, 0o644)
	}
	_ = pubPack

	pubPlan, err := Resolve(pubRoot, "", method)
	if err != nil {
		t.Fatalf("Resolve public project: %v", err)
	}
	pubBind, err := pubPlan.ExamBinding()
	if err != nil {
		t.Fatalf("public ExamBinding: %v", err)
	}
	if ownerBind["digest"] != pubBind["digest"] {
		t.Fatalf("owner and public ExamBinding digests differ: %v != %v", ownerBind["digest"], pubBind["digest"])
	}

	// Ensure zero leakage of reserved IDs, reserved groups, or reserved answer digests.
	rawBind, _ := json.Marshal(ownerBind)
	for _, secret := range []string{"secret-reserved-99", "secret-group-99", "secret-src-99", "r99", "TOP_SECRET_HOLDOUT_42"} {
		if strings.Contains(string(rawBind), secret) {
			t.Errorf("ExamBinding leaked reserved secret %q: %s", secret, rawBind)
		}
	}
	for _, lt := range ownerPlan.Project.Pack.Lock.Tasks {
		if lt.Split == benchmark.SplitReserved && strings.Contains(string(rawBind), lt.Private) {
			t.Errorf("ExamBinding leaked reserved private hash %s", lt.Private)
		}
	}

	// Tampering with image, protocol, or reserved private content must alter ExamBinding digest.
	f.writeProjectTOML(t, strings.Replace(dockerRuntime, "11111111", "99999999", 1), "hours_per_task = 0.5")
	mutImgPlan, err := Resolve(f.root, "", method)
	if err != nil {
		t.Fatal(err)
	}
	if mb, err := mutImgPlan.ExamBinding(); err != nil || mb["digest"] == ownerBind["digest"] {
		t.Fatal("image tamper did not change ExamBinding digest")
	}
}

// installFakeDockerForVerifier writes a fake docker binary driven by python3 or
// sh/awk that parses `docker create`, `docker inspect`, `docker start -a`, and
// `docker rm`, translating container paths (/hb/...) to host bind-mount paths
// so executor.Docker exercises its real create/inspect/start/rm lifecycle!
func installFakeDockerForVerifier(t *testing.T, markerFile string) string {
	t.Helper()
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/usr/bin/env python3
import json, os, subprocess, sys
`
	script += "state_dir = " + strconvQuote(stateDir) + "\n"
	script += "marker = " + strconvQuote(markerFile) + "\n"
	script += `with open(marker, "a") as mf:
    mf.write(" ".join(sys.argv[1:]) + "\n")

args = sys.argv[1:]
if args[:2] == ["image", "inspect"]:
    print(args[-1])
    sys.exit(0)

cmd = args[0]
if cmd == "create":
    cid = "%064x" % (len(os.listdir(state_dir)) + 1)
    doc = {
        "Id": cid, "Name": "/hb", "Image": "",
        "State": {"Running": False, "ExitCode": 0, "StartedAt": "0001-01-01T00:00:00Z", "FinishedAt": ""},
        "Config": {"User": "", "Labels": {}, "WorkingDir": "", "Entrypoint": [], "Cmd": []},
        "HostConfig": {
            "NetworkMode": "none", "Privileged": False,
            "NanoCpus": 0, "Memory": 0, "MemorySwap": 0, "PidsLimit": 0,
            "ReadonlyRootfs": False, "CapAdd": [], "CapDrop": [], "SecurityOpt": [],
            "PidMode": "", "IpcMode": "", "UsernsMode": "", "UTSMode": "", "Devices": []
        },
        "Mounts": []
    }
    i = 1
    positional = []
    while i < len(args):
        a = args[i]
        if a.startswith("--name="): doc["Name"] = "/" + a.split("=", 1)[1]
        elif a.startswith("--network="): doc["HostConfig"]["NetworkMode"] = a.split("=", 1)[1]
        elif a.startswith("--user="): doc["Config"]["User"] = a.split("=", 1)[1]
        elif a.startswith("--platform="): doc["Platform"] = a.split("=", 1)[1]
        elif a.startswith("--cpus="): doc["HostConfig"]["NanoCpus"] = int(round(float(a.split("=", 1)[1]) * 1e9))
        elif a.startswith("--memory="):
            v = a.split("=", 1)[1]
            doc["HostConfig"]["Memory"] = int(v[:-1]) * 1024 * 1024
        elif a.startswith("--memory-swap="):
            v = a.split("=", 1)[1]
            doc["HostConfig"]["MemorySwap"] = int(v[:-1]) * 1024 * 1024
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
            kv = dict(part.split("=", 1) if "=" in part else (part, "true") for part in a.split("=", 1)[1].split(","))
            doc["Mounts"].append({"Type": kv.get("type", "bind"), "Source": kv["source"], "Destination": kv["target"], "RW": "readonly" not in kv})
        elif not a.startswith("--"):
            positional.append(a)
        i += 1
    doc["Image"] = positional[0]
    doc["Config"]["Cmd"] = positional[1:]
    with open(os.path.join(state_dir, cid + ".json"), "w") as f:
        json.dump(doc, f)
    print(cid)
    sys.exit(0)
elif cmd == "inspect":
    cid = args[-1]
    p = os.path.join(state_dir, cid + ".json")
    if not os.path.exists(p):
        print("[]")
        sys.exit(1)
    with open(p) as f:
        print(json.dumps([json.load(f)]))
    sys.exit(0)
elif cmd == "start":
    cid = args[-1]
    p = os.path.join(state_dir, cid + ".json")
    with open(p) as f:
        doc = json.load(f)
    mounts = sorted(doc["Mounts"], key=lambda m: len(m["Destination"]), reverse=True)
    def to_host(cpath):
        for m in mounts:
            d = m["Destination"]
            if cpath == d: return m["Source"]
            if cpath.startswith(d + "/"): return m["Source"] + cpath[len(d):]
        return cpath
    stdin_bytes = sys.stdin.buffer.read()
    text = stdin_bytes.decode("utf-8")
    for m in mounts:
        text = text.replace(m["Destination"], m["Source"])
    argv = [to_host(x) for x in (doc["Config"]["Entrypoint"] + doc["Config"]["Cmd"])]
    cwd = to_host(doc["Config"]["WorkingDir"]) if doc["Config"]["WorkingDir"] else None
    proc = subprocess.run(argv, input=text.encode("utf-8"), cwd=cwd)
    doc["State"]["StartedAt"] = "2026-12-28T10:00:00Z"
    doc["State"]["FinishedAt"] = "2026-12-28T10:00:01Z"
    doc["State"]["ExitCode"] = proc.returncode
    with open(p, "w") as f:
        json.dump(doc, f)
    sys.exit(proc.returncode)
elif cmd in ("rm", "kill"):
    cid = args[-1]
    p = os.path.join(state_dir, cid + ".json")
    if cmd == "rm" and os.path.exists(p): os.remove(p)
    sys.exit(0)
sys.exit(64)
`
	writePlanBenchFile(t, filepath.Join(dir, "docker"), script, 0o755)
	return dir
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestBenchmarkConformanceGate(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "stub-key")
	method := testMethod(t)
	nativeRuntime := `[runtime.solver]
backend = "trusted-native"
[runtime.developer]
backend = "trusted-native"
[runtime.verifier]
backend = "trusted-native"`

	t.Run("mismatch proof blocks Preview and Freeze even after Qualify passes", func(t *testing.T) {
		f := newBenchPlanFixture(t, nativeRuntime)
		origOfficial, _ := os.ReadFile(filepath.Join(f.adapterSrc, "official"))
		writePlanBenchFile(t, filepath.Join(f.adapterSrc, "official"), strings.Replace(string(origOfficial), `"cwd":"%s"`, `"cwd":"/mismatch%s"`, 1), 0o755)
		pk := f.reprepare(t)
		proofDir := filepath.Join(filepath.Dir(f.packDir), "proofs")
		rep, err := benchmark.CheckConformance(context.Background(), pk, benchmark.ConformanceOptions{ProofDir: proofDir})
		if err != nil || rep.Status != benchmark.ConformanceMismatch {
			t.Fatalf("expected mismatch report, got err=%v rep=%+v", err, rep)
		}

		pl, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pl.Qualify(context.Background(), "", nil); err != nil {
			t.Fatalf("Qualify: %v", err)
		}
		preview, code := pl.Preview("", nil)
		if code == 0 || preview["ready"] != false || preview["launch_ready"] != false {
			t.Fatalf("mismatch proof must block Preview: code=%d preview=%v", code, preview)
		}
		issues := preview["issues"].([]Object)
		if len(issues) == 0 || issues[0]["code"] != "CONFORMANCE_MISMATCH" {
			t.Fatalf("expected CONFORMANCE_MISMATCH issue, got %v", issues)
		}

		optPlan, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if err := optPlan.Configure("10m", "5m"); err != nil {
			t.Fatal(err)
		}
		state := t.TempDir()
		t.Cleanup(func() { makeWritableBench(state) })
		if _, err := optPlan.Freeze(context.Background(), state, optPlan.ID); err == nil || !strings.HasPrefix(err.Error(), "CONFORMANCE_MISMATCH:") {
			t.Fatalf("expected Freeze to block with CONFORMANCE_MISMATCH, got %v", err)
		}
	})

	t.Run("infra_ok=false proof blocks Preview and Freeze even after Qualify passes", func(t *testing.T) {
		f := newBenchPlanFixture(t, nativeRuntime)
		writePlanBenchFile(t, filepath.Join(f.adapterSrc, "official"), "#!/bin/sh\ncat >/dev/null\necho oracle-crash >&2\nexit 2\n", 0o755)
		pk := f.reprepare(t)
		proofDir := filepath.Join(filepath.Dir(f.packDir), "proofs")
		rep, err := benchmark.CheckConformance(context.Background(), pk, benchmark.ConformanceOptions{ProofDir: proofDir})
		if err != nil || rep.InfraOK {
			t.Fatalf("expected infra_ok=false report, got err=%v rep=%+v", err, rep)
		}

		pl, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pl.Qualify(context.Background(), "", nil); err != nil {
			t.Fatalf("Qualify: %v", err)
		}
		preview, code := pl.Preview("", nil)
		if code == 0 || preview["ready"] != false || preview["launch_ready"] != false {
			t.Fatalf("infra_ok=false proof must block Preview: code=%d preview=%v", code, preview)
		}
		issues := preview["issues"].([]Object)
		if len(issues) == 0 || issues[0]["code"] != "CONFORMANCE_INFRA_ERROR" {
			t.Fatalf("expected CONFORMANCE_INFRA_ERROR issue, got %v", issues)
		}

		optPlan, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if err := optPlan.Configure("10m", "5m"); err != nil {
			t.Fatal(err)
		}
		state := t.TempDir()
		t.Cleanup(func() { makeWritableBench(state) })
		if _, err := optPlan.Freeze(context.Background(), state, optPlan.ID); err == nil || !strings.HasPrefix(err.Error(), "CONFORMANCE_INFRA_ERROR:") {
			t.Fatalf("expected Freeze to block with CONFORMANCE_INFRA_ERROR, got %v", err)
		}
	})

	t.Run("require_conformance=true and source=adapted enforce verified proof and bind into condition and ExamBinding", func(t *testing.T) {
		f := newBenchPlanFixture(t, nativeRuntime)
		basePlan, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		baseBind, err := basePlan.ExamBinding()
		if err != nil {
			t.Fatal(err)
		}

		// Enable require_conformance = true in project.toml.
		rawTOML, _ := os.ReadFile(filepath.Join(f.root, "project.toml"))
		reqTOML := strings.Replace(string(rawTOML), "[benchmark]\n", "[benchmark]\nrequire_conformance = true\n", 1)
		writePlanBenchFile(t, filepath.Join(f.root, "project.toml"), reqTOML, 0o600)

		reqPlan, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatalf("Resolve with require_conformance=true: %v", err)
		}
		if reqPlan.Inputs["condition_id"] == basePlan.Inputs["condition_id"] {
			t.Fatal("require_conformance=true must alter condition_id")
		}
		reqBind, err := reqPlan.ExamBinding()
		if err != nil || reqBind["digest"] == baseBind["digest"] {
			t.Fatal("require_conformance=true must alter ExamBinding digest")
		}
		if _, err := reqPlan.Qualify(context.Background(), "", nil); err != nil {
			t.Fatalf("Qualify: %v", err)
		}
		preview, code := reqPlan.Preview("", nil)
		if code == 0 || preview["ready"] != false || preview["launch_ready"] != false {
			t.Fatalf("unverified require_conformance=true must block Preview: code=%d preview=%v", code, preview)
		}
		issues := preview["issues"].([]Object)
		if len(issues) == 0 || issues[0]["code"] != "CONFORMANCE_REQUIRED" {
			t.Fatalf("expected CONFORMANCE_REQUIRED, got %v", issues)
		}
		nextCmd, _ := preview["next_command"].([]string)
		wantNext := []string{"hb-host", "bench", "check", "--pack", "packs/repair", "--conformance", "all"}
		if strings.Join(nextCmd, " ") != strings.Join(wantNext, " ") {
			t.Fatalf("unexpected next_command: got %v want %v", nextCmd, wantNext)
		}

		optPlan, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if err := optPlan.Configure("10m", "5m"); err != nil {
			t.Fatal(err)
		}
		if _, err := optPlan.Freeze(context.Background(), t.TempDir(), optPlan.ID); err == nil || !strings.HasPrefix(err.Error(), "CONFORMANCE_REQUIRED:") {
			t.Fatalf("expected Freeze to block with CONFORMANCE_REQUIRED, got %v", err)
		}

		// Also check source = "adapted" without require_conformance = true in project.toml.
		f.writeProjectTOML(t, nativeRuntime, "hours_per_task = 0.5")
		origManifest, _ := os.ReadFile(filepath.Join(f.adapterSrc, "adapter.toml"))
		writePlanBenchFile(t, filepath.Join(f.adapterSrc, "adapter.toml"), strings.Replace(string(origManifest), `source = "custom"`, `source = "adapted"`, 1), 0o644)
		pk := f.reprepare(t)

		adaptedPlan, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := adaptedPlan.Qualify(context.Background(), "", nil); err != nil {
			t.Fatal(err)
		}
		preview, code = adaptedPlan.Preview("", nil)
		if code == 0 || preview["ready"] != false || preview["issues"].([]Object)[0]["code"] != "CONFORMANCE_REQUIRED" {
			t.Fatalf("adapted adapter without verified proof must block Preview: code=%d preview=%v", code, preview)
		}

		// Now produce a verified proof: both Preview and Freeze must succeed!
		proofDir := filepath.Join(filepath.Dir(f.packDir), "proofs")
		rep, err := benchmark.CheckConformance(context.Background(), pk, benchmark.ConformanceOptions{ProofDir: proofDir})
		if err != nil || rep.Status != benchmark.ConformanceVerified || !rep.InfraOK {
			t.Fatalf("CheckConformance: %v %+v", err, rep)
		}
		verifiedPlan, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := verifiedPlan.Qualify(context.Background(), "", nil); err != nil {
			t.Fatal(err)
		}
		preview, code = verifiedPlan.Preview("", nil)
		if code != 0 || preview["ready"] != true || preview["launch_ready"] != true {
			t.Fatalf("verified proof should unlock Preview: code=%d preview=%v", code, preview)
		}
		if err := verifiedPlan.Configure("10m", "5m"); err != nil {
			t.Fatal(err)
		}
		vState := t.TempDir()
		t.Cleanup(func() { makeWritableBench(vState) })
		if _, err := verifiedPlan.Freeze(context.Background(), vState, verifiedPlan.ID); err != nil {
			t.Fatalf("Freeze with verified proof failed: %v", err)
		}
	})
}

func TestUnlockedTagRefusedAndMatrixBinding(t *testing.T) {
	method := testMethod(t)

	t.Run("mutable_tag_without_image_id_fails_IMAGE_UNLOCKED", func(t *testing.T) {
		unlockedRuntime := `[runtime.solver]
backend = "docker"
image = "python:3.12-slim"
network = "none"
[runtime.developer]
backend = "trusted-native"
[runtime.verifier]
backend = "trusted-native"`
		f := newBenchPlanFixture(t, unlockedRuntime)
		_, err := Resolve(f.root, "", method)
		if err == nil || !strings.Contains(err.Error(), "IMAGE_UNLOCKED") {
			t.Errorf("expected IMAGE_UNLOCKED for mutable tag without image_id, got err=%v", err)
		}
	})

	t.Run("matrix_binds_into_condition_and_plan_id_and_rejects_conflicts", func(t *testing.T) {
		matrixSection := `[benchmark.environments.env-a]
backend = "docker"
image_ref = "local/task-toolchain:1.0"
image_id = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
platform = "linux/amd64"
workdir = "/workspace"
user = "agent"
env = { TOOLCHAIN = "v1" }

[benchmark.products.claude-a]
product = "portable"
image_ref = "local/product-runtime:1.0"
image_id = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

[benchmark.matrix.env-a.claude-a]
image_ref = "local/combined:1.0"
image_id = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
platform = "linux/amd64"
workdir = "/workspace"
user = "agent"
entrypoint = ["/usr/local/bin/combined-solver"]

[runtime.solver]
backend = "docker"
image = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
network = "none"
[runtime.developer]
backend = "trusted-native"
[runtime.verifier]
backend = "trusted-native"`
		f := newBenchPlanFixture(t, matrixSection)
		rawProj, _ := os.ReadFile(filepath.Join(f.root, "project.toml"))
		baseProj := strings.Replace(string(rawProj), "[agent]\nproduct = \"portable\"", "[agent]\nproduct = \"claude-a\"", 1)
		writePlanBenchFile(t, filepath.Join(f.root, "project.toml"), baseProj, 0o600)

		pl1, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatalf("expected locked matrix project to resolve, got err=%v", err)
		}
		ep, err := pl1.ResolveTaskExecution("p1", "claude-a", "solver")
		if err != nil {
			t.Fatalf("ResolveTaskExecution: %v", err)
		}
		if ep.ImageID != "sha256:"+strings.Repeat("c", 64) || ep.Platform != "linux/amd64" || ep.WorkDir != "/workspace" || ep.User != "agent" || ep.Env["TOOLCHAIN"] != "v1" || len(ep.Entrypoint) != 1 || ep.Entrypoint[0] != "/usr/local/bin/combined-solver" {
			t.Fatalf("unexpected resolved ExecutionProfile: %+v", ep)
		}
		bind1, err := pl1.ExamBinding()
		if err != nil {
			t.Fatal(err)
		}

		// Mutating matrix entrypoint must alter condition_id, evaluation_id, plan_id, and ExamBinding.
		mutProj := strings.Replace(baseProj, `combined-solver`, `combined-solver-v2`, 1)
		writePlanBenchFile(t, filepath.Join(f.root, "project.toml"), mutProj, 0o600)
		pl2, err := Resolve(f.root, "", method)
		if err != nil {
			t.Fatalf("expected mutated matrix project to resolve, got err=%v", err)
		}
		bind2, err := pl2.ExamBinding()
		if err != nil {
			t.Fatal(err)
		}
		if pl1.Inputs["condition_id"] == pl2.Inputs["condition_id"] || pl1.Inputs["evaluation_id"] == pl2.Inputs["evaluation_id"] || pl1.ID == pl2.ID || bind1["digest"] == bind2["digest"] {
			t.Fatalf("matrix binding did not alter condition_id/evaluation_id/plan_id/ExamBinding")
		}

		// Removing matrix binding when task env image != product image must fail with ENVIRONMENT_INCOMPATIBLE.
		noMatrixIdx := strings.Index(baseProj, "[benchmark.matrix.env-a.claude-a]")
		rtIdx := strings.Index(baseProj, "[runtime.solver]")
		noMatrixProj := baseProj[:noMatrixIdx] + baseProj[rtIdx:]
		writePlanBenchFile(t, filepath.Join(f.root, "project.toml"), noMatrixProj, 0o600)
		if _, err := Resolve(f.root, "", method); !benchmark.IsEnvironmentError(err, benchmark.ErrCodeEnvironmentIncompatible) {
			t.Errorf("expected ENVIRONMENT_INCOMPATIBLE when task toolchain image conflicts with product image without matrix, got err=%v", err)
		}

		// Conflicting platform without compatible resolution must fail with ENVIRONMENT_INCOMPATIBLE.
		conflictProj := strings.Replace(mutProj,
			"platform = \"linux/amd64\"\nworkdir = \"/workspace\"\nuser = \"agent\"\nentrypoint",
			"platform = \"linux/arm64\"\nworkdir = \"/workspace\"\nuser = \"agent\"\nentrypoint", 1)
		writePlanBenchFile(t, filepath.Join(f.root, "project.toml"), conflictProj, 0o600)
		if _, err := Resolve(f.root, "", method); !benchmark.IsEnvironmentError(err, benchmark.ErrCodeEnvironmentIncompatible) {
			t.Errorf("expected ENVIRONMENT_INCOMPATIBLE on platform conflict, got err=%v", err)
		}
	})

	t.Run("executor_platform_and_named_non_root_user_agent", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "docker.calls")
		dockerDir := installFakeDockerForVerifier(t, marker)
		stateDir := t.TempDir()
		workRoot := t.TempDir()
		workSub := filepath.Join(workRoot, "run1")
		if err := os.MkdirAll(workSub, 0o700); err != nil {
			t.Fatal(err)
		}
		baseSpec := executor.Spec{
			ID:        "matrix-exec-1",
			Role:      "solver",
			Backend:   "docker",
			ImageID:   "sha256:" + strings.Repeat("d", 64),
			Platform:  "linux/amd64",
			WorkDir:   "/workspace",
			User:      "agent",
			Argv:      []string{"/bin/true"},
			Mounts:    []executor.Mount{{Source: workSub, Target: "/workspace", ReadOnly: false}},
			CPUs:      1,
			MemoryMiB: 256,
			PIDs:      64,
			Timeout:   5_000_000_000,
			StateDir:  stateDir,
			Owner:     "hb-test",
			DockerBin: filepath.Join(dockerDir, "docker"),
			Policy:    executor.MountPolicy{WritableRoots: []string{workRoot}},
		}
		prep, err := (executor.Docker{Bin: baseSpec.DockerBin}).Prepare(context.Background(), baseSpec)
		if err != nil {
			t.Fatalf("Prepare with Platform=linux/amd64 and User=agent failed: %v", err)
		}
		_ = prep.Close(context.Background())
		callsRaw, _ := os.ReadFile(marker)
		if !strings.Contains(string(callsRaw), "--platform=linux/amd64") || !strings.Contains(string(callsRaw), "--user=agent") {
			t.Fatalf("expected --platform=linux/amd64 and --user=agent in docker create args, got:\n%s", callsRaw)
		}

		for _, badUser := range []string{"", "0", "0:1000", "root", "root:1000", "1000:0"} {
			bad := baseSpec
			bad.User = badUser
			if _, err := (executor.Docker{Bin: bad.DockerBin}).Prepare(context.Background(), bad); err == nil {
				t.Errorf("expected executor.Docker.Prepare to reject user %q", badUser)
			}
		}
	})
}
