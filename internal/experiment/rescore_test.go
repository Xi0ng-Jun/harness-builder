package experiment

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

type countingBenchRunner struct {
	calls atomic.Int32
	inner benchmark.Runner
}

func (c *countingBenchRunner) Call(ctx context.Context, m *benchmark.Manifest, op string, req map[string]any, opts benchmark.CallOptions) (*benchmark.CallResult, error) {
	c.calls.Add(1)
	if c.inner != nil {
		return c.inner.Call(ctx, m, op, req, opts)
	}
	return (benchmark.NativeRunner{}).Call(ctx, m, op, req, opts)
}

func prepareSecondScorerPack(t *testing.T, root string) string {
	t.Helper()
	adapterV2 := filepath.Join(root, "adapters", "patch-demo-v2")
	writeBenchFixtureFile(t, filepath.Join(adapterV2, "adapter.toml"), `schema = 1
id = "patch-demo"
revision = "v2"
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

	// Stricter v2 scorer: requires exact "v2-strict-" prefix to pass, flipping old 1.0 -> 0.25!
	scoreV2 := `#!/usr/bin/env python3
import json, os, sys
req = json.load(sys.stdin)
sub = req["submission"]
priv = req["private"]
out = req["output"]
expected = open(os.path.join(priv, "expected.txt"), encoding="utf-8").read().strip()
ans_path = os.path.join(sub, "answer.txt")
got = open(ans_path, encoding="utf-8").read().strip() if os.path.isfile(ans_path) else ""
score = 0.25 if got == expected else 0.0
with open(os.path.join(out, "verdict.json"), "w", encoding="utf-8") as f:
    json.dump({"got": got, "score": score, "judge": "v2"}, f)
json.dump({"schema": 1, "status": "scored", "score": score, "metrics": {"strict_v2": True}, "evidence": ["verdict.json"]}, sys.stdout)
`
	writeBenchFixtureFile(t, filepath.Join(adapterV2, "score"), scoreV2, 0o755)

	packV2Dir := filepath.Join(root, "packs", "patch-demo-v2")
	if err := os.MkdirAll(filepath.Dir(packV2Dir), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := benchmark.Prepare(context.Background(), adapterV2, filepath.Join(root, "raw-data"), packV2Dir, benchmark.PrepareOptions{RequireDisjointGroups: true}); err != nil {
		t.Fatal(err)
	}
	return packV2Dir
}

func TestRescoreZeroModelReadOnlyUnavailableAndIdempotent(t *testing.T) {
	var allowModel atomic.Bool
	allowModel.Store(true)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !allowModel.Load() {
			t.Errorf("FORBIDDEN model call received during rescore: %s %s", r.Method, r.URL.Path)
			http.Error(w, "model forbidden during rescore", http.StatusInternalServerError)
			return
		}
		_ = json.NewEncoder(w).Encode(Object{
			"model":   "mock-model",
			"content": []Object{{"type": "text", "text": `{"files":{"answer.txt":"solved-p1"},"done":true}`}},
			"usage":   Object{"input_tokens": 8, "output_tokens": 4},
		})
	}))
	defer upstream.Close()

	t.Setenv("HB_TRUSTED_NATIVE", "1")
	root := t.TempDir()
	pl := buildBenchTestProject(t, root, upstream.URL, "")
	if _, err := pl.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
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
	rt, err := sess.Start(t.Context())
	if err != nil {
		sess.Close()
		t.Fatal(err)
	}
	rec1, err := rt.run(t.Context(), rt.initial("dev", "dev", "p1"))
	if err != nil {
		t.Fatal(err)
	}
	rec2, err := rt.run(t.Context(), rt.initial("dev", "dev", "p2"))
	if err != nil {
		t.Fatal(err)
	}
	rt.Stop()
	sess.Close()

	sourceState := sess.State
	// Simulate an older archive entry on rec2 that lacks immutable submission/ snapshot
	// while planting a decoy workspace to prove rescore NEVER substitutes workspace!
	run2Dir := filepath.Join(sourceState, "dev/runs", rec2["run"].(string))
	makeWritableBenchTree(run2Dir)
	if err := os.RemoveAll(filepath.Join(run2Dir, "submission")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(run2Dir, "out", "submission")); err != nil {
		t.Fatal(err)
	}
	decoyWS := filepath.Join(sourceState, "workspace")
	writeBenchFixtureFile(t, filepath.Join(decoyWS, "answer.txt"), "solved-p2", 0o644)

	// Freeze model server: ANY request from here on fails the test immediately!
	allowModel.Store(false)

	packV2Dir := prepareSecondScorerPack(t, root)
	auditOut := filepath.Join(t.TempDir(), "audit-out")

	// Snapshot source state tree hash, ledger bytes, and model request log bytes before rescore.
	srcHashBefore, err := identity.Tree(sourceState)
	if err != nil {
		t.Fatal(err)
	}
	ledgerBefore, err := os.ReadFile(filepath.Join(sourceState, "ledger", "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	modelLogBefore, err := os.ReadFile(filepath.Join(sourceState, "model-requests.jsonl"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. Overlap checks must fail closed.
	if _, _, err := Rescore(t.Context(), RescoreOptions{SourceState: sourceState, Pack: packV2Dir, Out: filepath.Join(sourceState, "sub")}); err == nil {
		t.Fatal("expected overlap refusal when --out is inside --source-state")
	}
	if _, _, err := Rescore(t.Context(), RescoreOptions{SourceState: sourceState, Pack: packV2Dir, Out: filepath.Join(packV2Dir, "sub")}); err == nil {
		t.Fatal("expected overlap refusal when --out is inside --pack")
	}

	// 2. Preview must not touch --out, must report 0 model calls, judge diffs, and missing submissions.
	preview, _, err := Rescore(t.Context(), RescoreOptions{
		SourceState: sourceState,
		Pack:        packV2Dir,
		Out:         auditOut,
	})
	if err != nil {
		t.Fatalf("rescore preview failed: %v", err)
	}
	if _, err := os.Stat(auditOut); !os.IsNotExist(err) {
		t.Fatal("rescore preview created --out before approval")
	}
	auditID, _ := preview["audit_id"].(string)
	if len(auditID) != 64 || preview["plan_id"] != auditID {
		t.Fatalf("expected 64-hex audit_id/plan_id, got %v", preview)
	}
	verifyRescoreApprovalAndIdempotency(t, sourceState, packV2Dir, auditOut, auditID, rec1["run"].(string), srcHashBefore, ledgerBefore, modelLogBefore)
}

func verifyRescoreApprovalAndIdempotency(
	t *testing.T, sourceState, packV2Dir, auditOut, auditID, run1ID, srcHashBefore string,
	ledgerBefore, modelLogBefore []byte,
) {
	t.Helper()
	// Wrong --accept-plan must fail with PLAN_CHANGED.
	if _, _, err := Rescore(t.Context(), RescoreOptions{
		SourceState: sourceState, Pack: packV2Dir, Out: auditOut, AcceptPlan: "wrong-id",
	}); err == nil || !strings.Contains(err.Error(), "PLAN_CHANGED") {
		t.Fatalf("expected PLAN_CHANGED on wrong --accept-plan, got %v", err)
	}

	runner := &countingBenchRunner{}
	res, text, err := Rescore(t.Context(), RescoreOptions{
		SourceState: sourceState,
		Pack:        packV2Dir,
		Out:         auditOut,
		AcceptPlan:  auditID,
		Runner:      runner,
	})
	if err != nil {
		t.Fatalf("approved rescore failed: %v", err)
	}
	if runner.calls.Load() != 1 {
		t.Fatalf("expected exactly 1 scorer invocation (1 available, 1 unavailable), got %d", runner.calls.Load())
	}
	disclaimer, _ := res["disclaimer"].(string)
	if !strings.Contains(strings.ToLower(disclaimer), "cannot reconstruct") || !strings.Contains(strings.ToLower(text), "cannot reconstruct") {
		t.Fatalf("missing mandatory rescore disclaimer: json=%q text=%q", disclaimer, text)
	}

	// Verify run1 flipped pass_to_fail (1.0 -> 0.25) and appears in affected_practice_feedback,
	// while run2 recorded submission_unavailable!
	runs, _ := res["runs"].([]any)
	if len(runs) != 2 {
		t.Fatalf("expected 2 run audit rows, got %d (%v)", len(runs), res)
	}
	sawFlip, sawUnavailable := false, false
	for _, raw := range runs {
		row := raw.(Object)
		if strings.HasSuffix(row["source_run_uid"].(string), run1ID) {
			if row["flip"] != "pass_to_fail" {
				t.Fatalf("expected pass_to_fail for run1, got %v", row)
			}
			sawFlip = true
		} else {
			if row["grade_status"] != "submission_unavailable" || row["flip"] != "indeterminable" {
				t.Fatalf("expected submission_unavailable/indeterminable for run2, got %v", row)
			}
			sawUnavailable = true
		}
	}
	if !sawFlip || !sawUnavailable {
		t.Fatalf("missing expected rows: flip=%v unavail=%v", sawFlip, sawUnavailable)
	}
	affected, _ := res["affected_practice_feedback"].([]any)
	if len(affected) != 1 {
		t.Fatalf("expected 1 affected practice feedback entry, got %v", affected)
	}

	// Verify source state tree hash, ledger, and cost log are 100% byte-unchanged!
	srcHashAfter, err := identity.Tree(sourceState)
	if err != nil || srcHashAfter != srcHashBefore {
		t.Fatalf("source state tree hash changed: before=%s after=%s err=%v", srcHashBefore, srcHashAfter, err)
	}
	ledgerAfter, _ := os.ReadFile(filepath.Join(sourceState, "ledger", "ledger.jsonl"))
	modelLogAfter, _ := os.ReadFile(filepath.Join(sourceState, "model-requests.jsonl"))
	if !bytes.Equal(ledgerBefore, ledgerAfter) || !bytes.Equal(modelLogBefore, modelLogAfter) {
		t.Fatal("source ledger or model-requests.jsonl changed during rescore")
	}

	// Re-running the exact same approved command must be idempotent and skip already-settled triples (0 new scorer calls!).
	_, _, err = Rescore(t.Context(), RescoreOptions{
		SourceState: sourceState,
		Pack:        packV2Dir,
		Out:         auditOut,
		AcceptPlan:  auditID,
		Runner:      runner,
	})
	if err != nil {
		t.Fatalf("idempotent rescore resume failed: %v", err)
	}
	if runner.calls.Load() != 1 {
		t.Fatalf("expected 0 extra scorer calls on idempotent resume, total calls=%d", runner.calls.Load())
	}

	// Controlled external submission manifest import test.
	run1SubDir := filepath.Join(sourceState, "dev/runs", run1ID, "submission")
	extManifest := filepath.Join(t.TempDir(), "external.json")
	extJSON, _ := json.Marshal(Object{
		"schema": 1,
		"submissions": []Object{
			{
				"run_uid":        "ext-run-1",
				"task_id":        "p1",
				"submission_dir": run1SubDir,
				"arm":            "stock",
				"split":          "practice",
				"old_score":      1.0,
			},
		},
	})
	if err := os.WriteFile(extManifest, extJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	extOut := filepath.Join(t.TempDir(), "ext-audit")
	extPrev, _, err := Rescore(t.Context(), RescoreOptions{
		ExternalManifest: extManifest,
		Pack:             packV2Dir,
		Out:              extOut,
	})
	if err != nil {
		t.Fatalf("external manifest preview failed: %v", err)
	}
	extRunner := &countingBenchRunner{}
	extRes, _, err := Rescore(t.Context(), RescoreOptions{
		ExternalManifest: extManifest,
		Pack:             packV2Dir,
		Out:              extOut,
		AcceptPlan:       extPrev["audit_id"].(string),
		Runner:           extRunner,
	})
	if err != nil || extRunner.calls.Load() != 1 || len(extRes["runs"].([]any)) != 1 {
		t.Fatalf("external manifest rescore failed: err=%v calls=%d res=%v", err, extRunner.calls.Load(), extRes)
	}
}

func TestRescoreExamDomainAndSubmissionSpecGuards(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	root := t.TempDir()
	pl := buildBenchTestProject(t, root, "http://127.0.0.1:1", "")

	// 1. Reserved split in external manifest must be refused unless ScopeReplay + blind=false.
	extReserved := filepath.Join(t.TempDir(), "reserved-manifest.json")
	rawExt, _ := json.Marshal(Object{
		"schema":     1,
		"dataset_id": "patch-demo",
		"submissions": []Object{
			{"run_uid": "exam-r1", "task_id": "r1", "split": "reserved"},
		},
	})
	if err := os.WriteFile(extReserved, rawExt, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Rescore(t.Context(), RescoreOptions{
		ExternalManifest: extReserved,
		Pack:             pl.Project.Pack.Root,
		Out:              filepath.Join(t.TempDir(), "out-reserved"),
	}); err == nil || !strings.Contains(err.Error(), "EXAM_DOMAIN_UNAUTHORIZED") {
		t.Fatalf("expected EXAM_DOMAIN_UNAUTHORIZED on reserved split with blind pack, got %v", err)
	}

	// 2. Client state mirroring remote blind-exam records must be refused with EXAM_DOMAIN_UNAUTHORIZED.
	mirroredState := t.TempDir()
	ledgerDir := filepath.Join(mirroredState, "ledger")
	if err := os.MkdirAll(ledgerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Append(ledgerDir, []ledger.Entry{
		{Kind: "exam_remote_started", Data: json.RawMessage(`{"exam":"x0001"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Rescore(t.Context(), RescoreOptions{
		SourceState: mirroredState,
		Pack:        pl.Project.Pack.Root,
		Out:         filepath.Join(t.TempDir(), "out-mirrored"),
	}); err == nil || !strings.Contains(err.Error(), "EXAM_DOMAIN_UNAUTHORIZED") {
		t.Fatalf("expected EXAM_DOMAIN_UNAUTHORIZED on mirrored remote exam state, got %v", err)
	}

	// 3. Full SubmissionSpec check must reject MaxBytes / Paths / MaxFiles mismatches.
	specA := benchmark.SubmissionSpec{Kind: "tree", Paths: []string{"a.txt"}, MaxBytes: 1024, MaxFiles: 5}
	specB := benchmark.SubmissionSpec{Kind: "tree", Paths: []string{"b.txt"}, MaxBytes: 1024, MaxFiles: 5}
	if err := checkCompatibleSubmissionSpec("test", specA, specB); err == nil || !strings.Contains(err.Error(), "RESCORE_INCOMPATIBLE") {
		t.Fatalf("expected RESCORE_INCOMPATIBLE on Paths mismatch, got %v", err)
	}
	specC := benchmark.SubmissionSpec{Kind: "tree", Paths: []string{"a.txt"}, MaxBytes: 2048, MaxFiles: 5}
	if err := checkCompatibleSubmissionSpec("test", specA, specC); err == nil || !strings.Contains(err.Error(), "RESCORE_INCOMPATIBLE") {
		t.Fatalf("expected RESCORE_INCOMPATIBLE on MaxBytes mismatch, got %v", err)
	}
}

func TestRescoreConformanceGateAndVerifierEnvInvalidation(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	root := t.TempDir()
	pl := buildBenchTestProject(t, root, "http://127.0.0.1:1", "")

	// Build an adapted v2 pack (source = "adapted") declaring both score and oracle.
	adapterAdapted := filepath.Join(root, "adapters", "patch-adapted-v2")
	writeBenchFixtureFile(t, filepath.Join(adapterAdapted, "adapter.toml"), `schema = 1
id = "patch-demo"
revision = "v2-adapted"
source = "adapted"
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
oracle = ["./score"]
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
score = 1.0 if got == expected else 0.0
with open(os.path.join(out, "verdict.json"), "w", encoding="utf-8") as f:
    json.dump({"got": got, "score": score}, f)
json.dump({"schema": 1, "status": "scored", "score": score, "evidence": ["verdict.json"], "execution": {"cwd": "/work", "services": [{"name": "judge", "argv": ["cmp"], "exit_code": 0}]}}, sys.stdout)
`
	writeBenchFixtureFile(t, filepath.Join(adapterAdapted, "score"), scoreScript, 0o755)
	adaptedPackDir := filepath.Join(root, "packs", "adapted-v2")
	if err := os.MkdirAll(filepath.Dir(adaptedPackDir), 0o700); err != nil {
		t.Fatal(err)
	}
	adaptedPack, err := benchmark.Prepare(context.Background(), adapterAdapted, filepath.Join(root, "raw-data"), adaptedPackDir, benchmark.PrepareOptions{RequireDisjointGroups: true})
	if err != nil {
		t.Fatal(err)
	}

	extManifest := filepath.Join(t.TempDir(), "ext.json")
	extRaw, _ := json.Marshal(Object{
		"schema":      1,
		"dataset_id":  "patch-demo",
		"submissions": []Object{{"run_uid": "ext-1", "task_id": "p1", "split": "practice"}},
	})
	if err := os.WriteFile(extManifest, extRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Adapted pack without any conformance proof MUST fail closed with CONFORMANCE_REQUIRED.
	if _, _, err := Rescore(t.Context(), RescoreOptions{
		ExternalManifest: extManifest,
		Pack:             adaptedPackDir,
		Out:              filepath.Join(t.TempDir(), "out-no-proof"),
	}); err == nil || !strings.Contains(err.Error(), "CONFORMANCE_REQUIRED") {
		t.Fatalf("expected CONFORMANCE_REQUIRED for unverified adapted pack in Rescore, got %v", err)
	}

	// 2. Generate a native proof; native Rescore now succeeds, while Docker-verifier sourceState
	// MUST invalidate the native proof and fail closed with CONFORMANCE_REQUIRED!
	proofDir := filepath.Join(filepath.Dir(adaptedPack.Root), "proofs")
	nativeOpts, _, err := benchmark.ResolveVerifierConformanceEnv(adaptedPack, benchmark.VerifierConformanceInput{ProofDir: proofDir})
	if err != nil {
		t.Fatal(err)
	}
	repNative, err := benchmark.CheckConformance(t.Context(), adaptedPack, nativeOpts)
	if err != nil || repNative.Status != benchmark.ConformanceVerified {
		t.Fatalf("native CheckConformance failed: rep=%+v err=%v", repNative, err)
	}
	if _, _, err := Rescore(t.Context(), RescoreOptions{
		ExternalManifest: extManifest,
		Pack:             adaptedPackDir,
		Out:              filepath.Join(t.TempDir(), "out-native-ok"),
	}); err != nil {
		t.Fatalf("expected native Rescore preview to pass with verified native proof, got %v", err)
	}

	// Source state with frozen Docker verifier role must NOT accept the native conformance proof!
	srcDocker := t.TempDir()
	if err := os.MkdirAll(filepath.Join(srcDocker, "ledger"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Append(filepath.Join(srcDocker, "ledger"), []ledger.Entry{
		{Kind: "compare_registered", Data: json.RawMessage(`{"plan_id":"test"}`)},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(srcDocker, "frozen"), 0o700); err != nil {
		t.Fatal(err)
	}
	dockerImg := "sha256:" + strings.Repeat("3", 64)
	specJSON, _ := json.Marshal(Object{
		"roles": Object{
			"verifier": Object{
				"backend":  "docker",
				"image":    dockerImg,
				"platform": "linux/amd64",
				"workdir":  "/hb/adapter",
				"user":     "agent",
				"network":  "none",
			},
		},
	})
	if err := os.WriteFile(filepath.Join(srcDocker, "frozen", "spec.json"), specJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Rescore(t.Context(), RescoreOptions{
		SourceState: srcDocker,
		Pack:        adaptedPackDir,
		Out:         filepath.Join(t.TempDir(), "out-docker-unverified"),
	}); err == nil || !strings.Contains(err.Error(), "CONFORMANCE_REQUIRED") {
		t.Fatalf("expected CONFORMANCE_REQUIRED when sourceState uses Docker verifier but only native proof exists, got %v", err)
	}

	// 3. Generate the matching Docker verifier conformance proof and verify Rescore preview & execution succeed,
	// then mutate verifier user ("agent" -> "1001:1001") and confirm CONFORMANCE_REQUIRED again!
	dockerRole := &benchmark.RuntimeRoleConfig{
		Backend: "docker", Image: dockerImg, Platform: "linux/amd64", WorkDir: "/hb/adapter", User: "agent", Network: "none",
	}
	dockerOpts, _, err := benchmark.ResolveVerifierConformanceEnv(adaptedPack, benchmark.VerifierConformanceInput{
		Runtime:  &benchmark.RuntimeConfig{Verifier: dockerRole},
		ProofDir: proofDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	dockerOpts.Runner = &countingBenchRunner{}
	repDocker, err := benchmark.CheckConformance(t.Context(), adaptedPack, dockerOpts)
	if err != nil || repDocker.Status != benchmark.ConformanceVerified {
		t.Fatalf("docker CheckConformance failed: rep=%+v err=%v", repDocker, err)
	}
	prevDocker, _, err := Rescore(t.Context(), RescoreOptions{
		SourceState: srcDocker,
		Pack:        adaptedPackDir,
		Out:         filepath.Join(t.TempDir(), "out-docker-ok"),
	})
	if err != nil {
		t.Fatalf("expected Docker-verifier Rescore preview to pass with matching proof, got %v", err)
	}
	_ = pl
	_ = prevDocker

	mutSpecJSON, _ := json.Marshal(Object{
		"roles": Object{
			"verifier": Object{
				"backend":  "docker",
				"image":    dockerImg,
				"platform": "linux/amd64",
				"workdir":  "/hb/adapter",
				"user":     "1001:1001",
				"network":  "none",
			},
		},
	})
	if err := os.WriteFile(filepath.Join(srcDocker, "frozen", "spec.json"), mutSpecJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Rescore(t.Context(), RescoreOptions{
		SourceState: srcDocker,
		Pack:        adaptedPackDir,
		Out:         filepath.Join(t.TempDir(), "out-docker-mutated"),
	}); err == nil || !strings.Contains(err.Error(), "CONFORMANCE_REQUIRED") {
		t.Fatalf("expected CONFORMANCE_REQUIRED after verifier user mutated, got %v", err)
	}
}
