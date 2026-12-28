package experiment

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/exam"
	"harness-builder/internal/executor"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

func buildArchiveTestBenchPack(t *testing.T, root, partialScore string) *benchmark.Pack {
	t.Helper()
	adapterDir := filepath.Join(root, "adapter-"+partialScore)
	if err := os.MkdirAll(adapterDir, 0o755); err != nil {
		t.Fatal(err)
	}
	adapterTOML := `schema = 1
id = "archive-bench"
revision = "v1"
source = "official"
capabilities = ["workspace", "offline", "replayable"]
[submission]
kind = "tree"
paths = ["answer.txt"]
max_bytes = 16384
max_files = 8
[score]
direction = "higher"
min = 0
max = 1
failure = 0
pass_at = 1
[commands]
score = ["./score"]
oracle = ["./oracle"]
`
	if err := os.WriteFile(filepath.Join(adapterDir, "adapter.toml"), []byte(adapterTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	makeGrader := func(name string) {
		script := "#!/usr/bin/env python3\n" +
			"import json, os, sys\n" +
			"req = json.loads(sys.stdin.read())\n" +
			"sub = os.path.join(req['submission'], 'answer.txt')\n" +
			"exp = open(os.path.join(req['private'], 'expected.txt')).read().strip()\n" +
			"got = open(sub).read().strip() if os.path.isfile(sub) else ''\n" +
			"if got.startswith(exp):\n" +
			"    sc = 1.0\n" +
			"elif got == 'partial':\n" +
			"    sc = " + partialScore + "\n" +
			"else:\n" +
			"    sc = 0.0\n" +
			"os.makedirs(req['output'], exist_ok=True)\n" +
			"sys.stderr.write('GRADER_STDERR CANARY_PRIVATE_RUBRIC_7788 ' + req['private'] + '\\n')\n" +
			"open(os.path.join(req['output'], 'verdict.txt'), 'w').write('CANARY_PRIVATE_RUBRIC_7788:' + exp)\n" +
			"print(json.dumps({'schema': 1, 'status': 'scored', 'score': sc, 'metrics': {'matched': int(sc == 1.0)}, 'evidence': ['verdict.txt'], 'execution': {'cwd': '/work', 'services': [{'name': 'judge', 'argv': ['verify-answer'], 'exit_code': 0}]}}))\n"
		if err := os.WriteFile(filepath.Join(adapterDir, name), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	makeGrader("score")
	makeGrader("oracle")

	srcDir := filepath.Join(root, "src-"+partialScore)
	cat := `{
  "schema": 1,
  "dataset_id": "archive-bench-set",
  "revision": "r1",
  "require_disjoint_groups": true,
  "environments": {"local-env": {"kind": "local"}},
  "tasks": [
    {
      "id": "p1",
      "split": "practice",
      "group": "grp-p1",
      "public": {"instruction": "tasks/p1/instruction.md", "workspace": "tasks/p1/workspace"},
      "private": "private/p1",
      "environment": "local-env",
      "checks": {
        "reference": "checks/p1/ref",
        "wrong": "checks/p1/wrong",
        "expected": {"reference": 1.0, "wrong": 0.0, "nop": 0.0}
      }
    },
    {
      "id": "secret_holdout_99",
      "split": "reserved",
      "group": "grp-secret",
      "source_id": "raw_holdout_source_99",
      "public": {"instruction": "tasks/secret_holdout_99/instruction.md", "workspace": "tasks/secret_holdout_99/workspace"},
      "private": "private/secret_holdout_99",
      "environment": "local-env"
    },
    {
      "id": "e1",
      "split": "reserved",
      "group": "grp-hex-reserved",
      "source_id": "src_reserved_e1",
      "public": {"instruction": "tasks/e1/instruction.md", "workspace": "tasks/e1/workspace"},
      "private": "private/e1",
      "environment": "local-env"
    }
  ]
}`
	writeTestFile := func(rel, body string) {
		p := filepath.Join(srcDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeTestFile("catalog.json", cat)
	writeTestFile("tasks/p1/instruction.md", "Solve practice task p1.\n")
	writeTestFile("tasks/p1/workspace/README.md", "public p1 workspace\n")
	writeTestFile("private/p1/expected.txt", "ans-p1-CANARY_PRIVATE_RUBRIC_7788\n")
	writeTestFile("checks/p1/ref/README.md", "public p1 workspace\n")
	writeTestFile("checks/p1/ref/answer.txt", "ans-p1-CANARY_PRIVATE_RUBRIC_7788\n")
	writeTestFile("checks/p1/wrong/README.md", "public p1 workspace\n")
	writeTestFile("checks/p1/wrong/answer.txt", "wrong\n")

	writeTestFile("tasks/secret_holdout_99/instruction.md", "CANARY_RESERVED_PROMPT_9911\n")
	writeTestFile("tasks/secret_holdout_99/workspace/README.md", "CANARY_RESERVED_PROMPT_9911\n")
	writeTestFile("private/secret_holdout_99/expected.txt", "ans-secret-CANARY_PRIVATE_RUBRIC_7788\n")

	writeTestFile("tasks/e1/instruction.md", "CANARY_RESERVED_HEX_E1\n")
	writeTestFile("tasks/e1/workspace/README.md", "CANARY_RESERVED_HEX_E1\n")
	writeTestFile("private/e1/expected.txt", "ans-e1-CANARY_PRIVATE_RUBRIC_7788\n")

	packDir := filepath.Join(root, "pack-"+partialScore)
	pk, err := benchmark.Prepare(context.Background(), adapterDir, srcDir, packDir, benchmark.PrepareOptions{
		RequireDisjointGroups: true,
		Timeout:               15 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return pk
}

func populateBenchRunArtifacts(t *testing.T, pack *benchmark.Pack, runDir, runID, runUID, taskID, answerBody string, requests, tokens int64) (*benchmark.SubmissionManifest, *benchmark.Grade, string, Object) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(runDir, "out"), 0o700); err != nil {
		t.Fatal(err)
	}
	tp, err := pack.TaskPaths(taskID)
	if err != nil {
		t.Fatal(err)
	}
	baseHash, err := pack.BaselineHash(taskID)
	if err != nil {
		t.Fatal(err)
	}
	work := filepath.Join(t.TempDir(), "work-"+runID)
	if err := replicateWritableTree(tp.Workspace, work); err != nil {
		t.Fatal(err)
	}
	if answerBody != "" {
		if err := os.WriteFile(filepath.Join(work, "answer.txt"), []byte(answerBody), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sub, err := benchmark.Capture(tp.Workspace, work, filepath.Join(runDir, "submission"), pack.Manifest.Submission, baseHash)
	if err != nil {
		t.Fatal(err)
	}
	stageGrade := filepath.Join(t.TempDir(), "grade-"+runID)
	g, err := benchmark.ScoreSubmission(context.Background(), pack, taskID, filepath.Join(runDir, "submission"), stageGrade, benchmark.GradeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := replicateWritableTree(filepath.Join(stageGrade, "score"), filepath.Join(runDir, "score")); err != nil {
		t.Fatal(err)
	}
	gradeDigest, err := identity.File(filepath.Join(runDir, benchmark.GradeFile))
	if err != nil {
		t.Fatal(err)
	}
	spec := executor.Spec{
		ID:      runUID,
		Role:    "solver",
		Backend: "trusted-native",
		WorkDir: tp.Workspace,
		Argv:    []string{"/tmp/hb-host", "_benchmark-solver"},
		Env:     []string{"HB_MODEL_KEY=hb_temp_lease_secret_987654", "ANTHROPIC_AUTH_TOKEN=sk-upstream-model-secret-987654321"},
		Mounts:  []executor.Mount{{Source: tp.Private, Target: "/never", ReadOnly: true}},
	}
	execDoc := Object{
		"schema":             1,
		"run":                runID,
		"run_uid":            runUID,
		"product":            "portable",
		"base_product":       "portable",
		"backend":            "trusted-native",
		"isolation_passed":   false,
		"agent_started":      true,
		"agent_started_at":   "2026-12-28T12:00:01Z",
		"agent_started_utc":  "2026-12-28T12:00:01Z",
		"clock_source":       "host_monotonic+bridge_marker",
		"process_started_at": "2026-12-28T12:00:00Z",
		"process_ended_at":   "2026-12-28T12:00:05Z",
		"elapsed_seconds":    5.0,
		"exit_code":          0,
		"timed_out":          false,
		"error":              nil,
		"spec":               spec.Redacted(),
	}
	rawExec, _ := json.MarshalIndent(execDoc, "", "  ")
	if err := os.WriteFile(filepath.Join(runDir, "execution.json"), append(rawExec, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	usage := Object{
		"requests":           requests,
		"input_tokens":       tokens - 10,
		"output_tokens":      int64(10),
		"cache_read_tokens":  int64(0),
		"cache_write_tokens": int64(0),
		"total_tokens":       tokens,
		"response_models":    []any{"mock-bench-model"},
		"seconds":            1.2,
		"wait_seconds":       0.1,
	}
	rawUsage, _ := json.MarshalIndent(usage, "", "  ")
	if err := os.WriteFile(filepath.Join(runDir, "usage.json"), append(rawUsage, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	recDoc := Object{
		"run":             runID,
		"run_uid":         runUID,
		"task":            taskID,
		"submission_hash": sub.Digest,
		"judge_hash":      g.JudgeHash,
		"grade_digest":    gradeDigest,
		"score":           g.RawScore,
		"usage":           usage,
	}
	rawRec, _ := json.MarshalIndent(recDoc, "", "  ")
	if err := os.WriteFile(filepath.Join(runDir, "record.json"), append(rawRec, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(runDir, "run.stdout"), []byte("Bearer hb_temp_lease_secret_987654 line1 digest=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde1\n"), 0o600)
	_ = os.WriteFile(filepath.Join(runDir, "score.stdout"), []byte("CANARY_PRIVATE_RUBRIC_7788 private/e1/expected.txt\n"), 0o600)
	_ = os.WriteFile(filepath.Join(runDir, "score.stderr"), []byte("CANARY_PRIVATE_RUBRIC_7788 private/p1/expected.txt\n"), 0o600)
	_ = os.WriteFile(filepath.Join(runDir, "out/.env"), []byte("API_KEY=sk-upstream-model-secret-987654321\n"), 0o600)
	if taskID == "p1" {
		_ = os.WriteFile(filepath.Join(runDir, "out/notes.txt"), []byte("line1\ndigest=0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde1\n"), 0o600)
		_ = os.WriteFile(filepath.Join(runDir, "out/leaked_reserved.txt"), []byte("saw task e1 in debug\n"), 0o600)
		ccDir := filepath.Join(runDir, "out/claude-config/projects/proj")
		_ = os.MkdirAll(ccDir, 0o700)
		claudeTranscript := strings.Join([]string{
			`{"type":"user","timestamp":"2026-12-28T12:00:01Z","message":{"role":"user","content":"solve p1 line1 hash=abcdef0123456789abcdef0123456789abcdef0123456789abcdef01234567e1"}}`,
			`{"type":"assistant","timestamp":"2026-12-28T12:00:02Z","message":{"role":"assistant","content":"auth hb_temp_lease_secret_987654 private/p1/expected.txt private-scoring/rubric.txt tasks/e1/instruction.md"}}`,
		}, "\n") + "\n"
		_ = os.WriteFile(filepath.Join(ccDir, "session.jsonl"), []byte(claudeTranscript), 0o600)
		_ = os.WriteFile(filepath.Join(runDir, "out/claude-config/auth.json"), []byte(`{"token":"sk-upstream-model-secret-987654321"}`), 0o600)
	}
	return sub, g, gradeDigest, usage
}

func assertNoPublicBenchLeaks(t *testing.T, root string, needles []string, shortBounded []string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, _ := filepath.Rel(root, path)
		relSlash := filepath.ToSlash(rel)
		for _, n := range needles {
			if strings.Contains(relSlash, n) {
				t.Fatalf("forbidden identifier %q leaked in archive path %s", n, relSlash)
			}
		}
		for _, sb := range shortBounded {
			if hasBoundedNeedle(relSlash, sb) {
				t.Fatalf("forbidden short reserved ID %q leaked in archive path %s", sb, relSlash)
			}
		}
		if d.IsDir() {
			return nil
		}
		base := strings.ToLower(d.Name())
		if base == ".env" || base == "auth.json" {
			t.Fatalf("forbidden credential file %s leaked into public archive", relSlash)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, n := range needles {
			if bytes.Contains(raw, []byte(n)) {
				t.Fatalf("forbidden secret/private marker %q leaked into %s", n, relSlash)
			}
		}
		text := string(raw)
		for _, sb := range shortBounded {
			if hasBoundedNeedle(text, sb) {
				t.Fatalf("forbidden short reserved ID %q leaked into %s:\n%s", sb, relSlash, text)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func assertNoArchiveDigestCorruption(t *testing.T, root string) {
	t.Helper()
	isHexLen := func(s string, n int) bool {
		if len(s) != n {
			return false
		}
		for i := 0; i < len(s); i++ {
			c := s[i]
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
				return false
			}
		}
		return true
	}
	var walkVal func(rel, key string, v any)
	walkVal = func(rel, key string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, child := range x {
				walkVal(rel, k, child)
			}
		case []any:
			for _, child := range x {
				walkVal(rel, key, child)
			}
		case string:
			lk := strings.ToLower(key)
			isDigestKey := lk == "sha256" || lk == "digest" || lk == "proof_key" ||
				lk == "public_pack_id" || lk == "condition_id" || lk == "evaluation_id" || lk == "plan_id" ||
				strings.HasSuffix(lk, "_hash") || strings.HasSuffix(lk, "_digest") || strings.HasSuffix(lk, "_sha256")
			if !isDigestKey || x == "" {
				return
			}
			if strings.Contains(x, "[REDACTED]") {
				t.Fatalf("corrupted digest key %q in %s: %q", key, rel, x)
			}
			trimmed := strings.TrimPrefix(x, "sha256:")
			if !isHexLen(trimmed, 64) && !(lk == "harness_hash" && isHexLen(trimmed, 16)) {
				t.Fatalf("malformed digest key %q in %s: %q", key, rel, x)
			}
		}
	}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return walkErr
		}
		rel, _ := filepath.Rel(root, path)
		relSlash := filepath.ToSlash(rel)
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext == ".json" {
			var doc any
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("invalid JSON in %s: %v", relSlash, err)
			}
			walkVal(relSlash, "", doc)
		} else if ext == ".jsonl" {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for _, ln := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
				if len(bytes.TrimSpace(ln)) == 0 {
					continue
				}
				var doc any
				if err := json.Unmarshal(ln, &doc); err != nil {
					t.Fatalf("invalid JSONL line in %s: %v", relSlash, err)
				}
				walkVal(relSlash, "", doc)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestBenchmarkArchive(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	workRoot := t.TempDir()
	t.Cleanup(func() { makeWritableTreeLocal(workRoot) })

	packV1 := buildArchiveTestBenchPack(t, workRoot, "0.0")
	packV2 := buildArchiveTestBenchPack(t, workRoot, "0.5")

	proofDir := filepath.Join(workRoot, "proofs")
	confRep, err := benchmark.CheckConformance(context.Background(), packV1, benchmark.ConformanceOptions{ProofDir: proofDir})
	if err != nil || confRep.Status != benchmark.ConformanceVerified || !confRep.InfraOK {
		t.Fatalf("CheckConformance failed: rep=%+v err=%v", confRep, err)
	}
	proofDigest, err := identity.File(filepath.Join(proofDir, confRep.ProofKey+".json"))
	if err != nil {
		t.Fatal(err)
	}

	state := filepath.Join(workRoot, ".hb/experiments/000088/state")
	if err := os.MkdirAll(filepath.Join(state, "ledger"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := replicateWritableTree(packV1.Root, filepath.Join(state, "frozen/pack")); err != nil {
		t.Fatal(err)
	}

	v0Hash := archiveTestSnapshotDir(t, filepath.Join(state, "harness/versions/v0"), map[string]string{"PROMPT.md": "v0\n", "MANIFEST.md": "v0\n"})
	v1Hash := archiveTestSnapshotDir(t, filepath.Join(state, "harness/versions/v1"), map[string]string{"PROMPT.md": "v1\n", "MANIFEST.md": "v1\n"})
	for v, h := range map[string]string{"v0": v0Hash, "v1": v1Hash} {
		raw, _ := json.Marshal(Object{"version": v, "hash": h, "note": v, "created": "2026-12-28T12:00:00Z"})
		_ = os.WriteFile(filepath.Join(state, "harness/versions", v+".json"), raw, 0o600)
	}
	v1ManifestHash, _ := identity.File(filepath.Join(state, "harness/versions/v1/MANIFEST.md"))

	// Secret files in state that must never appear in a public archive.
	for _, rel := range []string{"private-scoring/rubric.txt", "exam/secret_holdout_99.json"} {
		full := filepath.Join(state, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(full), 0o700)
		_ = os.WriteFile(full, []byte("CANARY_PRIVATE_RUBRIC_7788 CANARY_RESERVED_PROMPT_9911"), 0o600)
	}

	// Populate dev practice run r0001 ("partial" -> 0.0 under packV1, flips to 0.5 under packV2)
	// and paired compare runs r0001 (arm stock) and r0002 (arm cand).
	rDev := filepath.Join(state, "dev/runs/r0001")
	subDev, gradeDev, digestDev, usageDev := populateBenchRunArtifacts(t, packV1, rDev, "r0001", "dev-r0001", "p1", "partial\n", 2, 120)

	rCmp1 := filepath.Join(state, "compare/runs/r0001")
	subCmp1, gradeCmp1, digestCmp1, usageCmp1 := populateBenchRunArtifacts(t, packV1, rCmp1, "r0001", "compare-r0001", "p1", "partial\n", 1, 80)
	rCmp2 := filepath.Join(state, "compare/runs/r0002")
	subCmp2, gradeCmp2, digestCmp2, usageCmp2 := populateBenchRunArtifacts(t, packV1, rCmp2, "r0002", "compare-r0002", "p1", "ans-p1-CANARY_PRIVATE_RUBRIC_7788\n", 1, 90)
	// Note: replace public answer text in rCmp2 with non-canary match prefix? No: expected is ans-p1-CANARY_PRIVATE_RUBRIC_7788;
	// let's make rCmp2 also submit "partial\n" so public submission content has no private canary while private/p1/expected.txt still holds CANARY_PRIVATE_RUBRIC_7788!
	makeWritableTreeLocal(rCmp2)
	_ = os.RemoveAll(rCmp2)
	subCmp2, gradeCmp2, digestCmp2, usageCmp2 = populateBenchRunArtifacts(t, packV1, rCmp2, "r0002", "compare-r0002", "p1", "partial\n", 1, 90)

	// Also add a realistic ledger-backed exam run on short hex-valid reserved task "e1" (must stay out of public archive,
	// and must rescore cleanly offline in AuthorizedPrivate mode without EXAM_DOMAIN_UNAUTHORIZED).
	rExam := filepath.Join(state, "exam/ex1/runs/r0001")
	subExam, gradeExam, digestExam, usageExam := populateBenchRunArtifacts(t, packV1, rExam, "r0001", "exam-ex1-r0001", "e1", "partial\n", 1, 60)

	// Developer session s0001 and experience snapshot e0 containing secrets, reserved "e1" references, and 64-hex digests ending in "e1".
	devSessionDir := filepath.Join(state, "sessions/s0001/home/.claude/projects/dev")
	if err := os.MkdirAll(devSessionDir, 0o700); err != nil {
		t.Fatal(err)
	}
	devSessionLog := strings.Join([]string{
		`{"type":"user","timestamp":"2026-12-28T12:00:00Z","message":{"role":"user","content":"optimize p1 line1 sha=fedcba9876543210fedcba9876543210fedcba9876543210fedcba98765432e1"}}`,
		`{"type":"assistant","timestamp":"2026-12-28T12:00:03Z","message":{"role":"assistant","content":"key=hb_temp_lease_secret_987654 path=private/p1/expected.txt secret=secret_holdout_99 holdout=tasks/e1/workspace"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(devSessionDir, "dev.jsonl"), []byte(devSessionLog), 0o600); err != nil {
		t.Fatal(err)
	}
	e0Meta := exportSnapshot(t, state, "e0", map[string]string{
		"GUIDE.md": "# Observation\n\nKeep line1 intact with digest 1111222233334444555566667777888899990000aaaabbbbccccddddeeeee1e1; avoid sk-upstream-model-secret-987654321 and tasks/e1/workspace.\n\n## Scope\n\nall\n",
	}, Object{"created": "2026-12-28T12:03:00Z", "note": ""})

	condID := strings.Repeat("c", 64)
	evalID := strings.Repeat("e", 64)
	planID := strings.Repeat("b", 64)
	proofObj := Object{
		"proof_key": confRep.ProofKey,
		"status":    confRep.Status,
		"source":    confRep.Source,
		"infra_ok":  confRep.InfraOK,
		"digest":    proofDigest,
	}

	entries := []ledger.Entry{}
	add := func(kind string, data Object) int {
		seq := len(entries)
		entries = append(entries, deEntry(t, kind, data))
		return seq
	}
	add("experiment_started", Object{"deadline": time.Now().Add(time.Hour).Unix(), "experiment": Object{"id": "000088", "seconds": 3600, "development_seconds": 1800}})
	add("split_locked", Object{"split": Object{"practice": []any{"p1"}, "exam": []any{"secret_holdout_99", "e1"}, "groups": Object{"p1": "grp-p1", "secret_holdout_99": "grp-secret", "e1": "grp-hex-reserved"}}, "hash": strings.Repeat("1", 64)})
	add("scenario", Object{
		"hash": strings.Repeat("2", 64),
		"path": filepath.Join(state, "frozen/scenario"),
		"config": Object{
			"mode":           "benchmark",
			"pack_id":        packV1.Lock.PackID,
			"public_pack_id": packV1.Lock.PublicPackID,
			"tasks": []any{
				Object{"id": "p1", "group": "grp-p1", "files": "practice/p1"},
				Object{"id": "secret_holdout_99", "group": "grp-secret"},
				Object{"id": "e1", "group": "grp-hex-reserved"},
			},
			"split":  Object{"practice": []any{"p1"}, "exam": []any{"secret_holdout_99", "e1"}},
			"models": Object{"solver": "mock-bench-model", "developer": "mock-bench-model"},
			"limits": Object{"dev_seconds": 1800, "run_seconds": 120, "dev_budget": Object{"requests": 50}},
			"exam":   Object{"url": "https://exam.invalid", "token": "sk-examtoken-secret-987654"},
		},
	})
	add("harness_saved", Object{"version": "v0", "hash": v0Hash, "note": "v0", "created": "2026-12-28T12:00:00Z"})
	add("evaluation_frozen", Object{"program": Object{"mode": "benchmark", "product": "portable"}, "snapshot_hash": strings.Repeat("3", 64), "evaluation_id": evalID, "hb_version": "test", "method_id": "default", "protocol": 1})
	add("plan_accepted", Object{
		"plan_id": planID, "target": "deliver", "budget_change": Object{},
		"inputs": Object{
			"mode":              "benchmark",
			"condition_id":      condID,
			"evaluation_id":     evalID,
			"pack_id":           packV1.Lock.PackID,
			"public_pack_id":    packV1.Lock.PublicPackID,
			"conformance_proof": proofObj,
			"checks":            Object{"p1": Object{"score": 1.0}, "secret_holdout_99": Object{"score": 1.0}, "e1": Object{"score": 1.0}},
			"limits":            Object{"dev_budget": Object{"requests": 50}, "dev_seconds": 1800, "run_seconds": 120, "run_budget": Object{"requests": 10}},
			"materials":         []any{}, "material_files": []any{},
		},
	})
	add("dev_session_started", Object{"session": "s0001", "model": "mock-bench-model"})
	add("score_saved", Object{"evaluation_id": evalID, "run": "r0001", "run_uid": "dev-r0001", "submission_hash": subDev.Digest, "judge_hash": gradeDev.JudgeHash, "grade_digest": digestDev, "grade_status": gradeDev.GradeStatus, "validity": gradeDev.Validity, "raw_score": 0.0, "infra_ok": true})
	add("run_finished", Object{"area": "dev", "pool": "dev", "task": "p1", "run": "r0001", "run_uid": "dev-r0001", "version": "v0", "condition_id": condID, "harness_hash": v0Hash, "submission_hash": subDev.Digest, "judge_hash": gradeDev.JudgeHash, "grade_digest": digestDev, "model_allowed": true, "shortened": false, "invalid": Object{"verdict": "valid"}, "score": 0.0, "run_result": Object{"seconds": 5.0, "exit_code": 0, "timed_out": false}, "usage": usageDev})
	add("harness_saved", Object{"version": "v1", "hash": v1Hash, "note": "v1", "created": "2026-12-28T12:02:00Z"})
	add("dev_session_finished", Object{"session": "s0001", "seconds": 8.0, "agent_result": Object{"timed_out": false, "exit_code": 0}, "usage": Object{"requests": 1, "total_tokens": 40}})
	add("experience_saved", e0Meta)
	dSeq := add("delivery_designated", Object{"version": "v1", "hash": v1Hash})
	add("delivery_checked", Object{"version": "v1", "hash": v1Hash, "designation": dSeq, "outcome": "passed", "mode": "static", "manifest_sha256": v1ManifestHash, "problems": []any{}})

	// Paired comparison block settled on practice task p1.
	blockID := "ab/r1/p1"
	add("block_reserved", Object{"evaluation_id": evalID, "block_id": blockID, "pool": "local", "comparison": "ab", "task": "p1", "repeat": 1, "ordered_arms": []any{"stock", "cand"}})
	add("score_saved", Object{"evaluation_id": evalID, "block_id": blockID, "arm": "stock", "run": "r0001", "run_uid": "compare-r0001", "submission_hash": subCmp1.Digest, "judge_hash": gradeCmp1.JudgeHash, "grade_digest": digestCmp1, "grade_status": "graded", "validity": "valid", "raw_score": 0.0, "infra_ok": true})
	add("run_finished", Object{"area": "compare", "pool": "compare", "block_id": blockID, "comparison": "ab", "repeat": 1, "arm": "stock", "task": "p1", "run": "r0001", "run_uid": "compare-r0001", "version": "v0", "harness_hash": v0Hash, "submission_hash": subCmp1.Digest, "judge_hash": gradeCmp1.JudgeHash, "grade_digest": digestCmp1, "model_allowed": true, "invalid": Object{"verdict": "valid"}, "score": 0.0, "run_result": Object{"seconds": 5.0, "exit_code": 0, "timed_out": false}, "usage": usageCmp1})
	add("compare_run", Object{"evaluation_id": evalID, "block_id": blockID, "comparison": "ab", "pool": "local", "task": "p1", "task_group": "grp-p1", "repeat": 1, "arm": "stock", "version": "v0", "harness_hash": v0Hash, "area": "compare", "run": "r0001", "run_uid": "compare-r0001", "attempt": 1, "start_order": 1, "start_skew_ms": 12, "execution_status": "completed", "validity": "valid", "grade_status": "scored", "outcome": "scored", "raw_score": 0.0, "score": 0.0, "infra_ok": true, "requests": 1, "tokens_in": 70, "tokens_out": 10, "seconds": 5.0})
	add("score_saved", Object{"evaluation_id": evalID, "block_id": blockID, "arm": "cand", "run": "r0002", "run_uid": "compare-r0002", "submission_hash": subCmp2.Digest, "judge_hash": gradeCmp2.JudgeHash, "grade_digest": digestCmp2, "grade_status": "graded", "validity": "valid", "raw_score": 0.0, "infra_ok": true})
	add("run_finished", Object{"area": "compare", "pool": "compare", "block_id": blockID, "comparison": "ab", "repeat": 1, "arm": "cand", "task": "p1", "run": "r0002", "run_uid": "compare-r0002", "version": "v1", "harness_hash": v1Hash, "submission_hash": subCmp2.Digest, "judge_hash": gradeCmp2.JudgeHash, "grade_digest": digestCmp2, "model_allowed": true, "invalid": Object{"verdict": "valid"}, "score": 0.0, "run_result": Object{"seconds": 5.0, "exit_code": 0, "timed_out": false}, "usage": usageCmp2})
	add("compare_run", Object{"evaluation_id": evalID, "block_id": blockID, "comparison": "ab", "pool": "local", "task": "p1", "task_group": "grp-p1", "repeat": 1, "arm": "cand", "version": "v1", "harness_hash": v1Hash, "area": "compare", "run": "r0002", "run_uid": "compare-r0002", "attempt": 1, "start_order": 2, "start_skew_ms": 12, "execution_status": "completed", "validity": "valid", "grade_status": "scored", "outcome": "scored", "raw_score": 0.0, "score": 0.0, "infra_ok": true, "requests": 1, "tokens_in": 80, "tokens_out": 10, "seconds": 5.0})
	add("block_settled", Object{"evaluation_id": evalID, "block_id": blockID, "pool": "local", "actual_order": []any{"stock", "cand"}, "skew_ms": 12, "reversed": false})

	// Reserved block & skew events on short hex-valid reserved task "e1" (must never leak into public archive).
	resBlockID := "ab/r1/e1"
	add("block_reserved", Object{"evaluation_id": evalID, "block_id": resBlockID, "pool": "holdout", "comparison": "ab", "task": "e1", "repeat": 1, "ordered_arms": []any{"stock", "cand"}})
	add("skew_breach", Object{"evaluation_id": evalID, "block_id": resBlockID, "pool": "holdout", "skew_ms": 6000})
	add("skew_ack", Object{"evaluation_id": evalID, "block_id": resBlockID, "pool": "holdout", "operator": "auditor"})
	add("block_settled", Object{"evaluation_id": evalID, "block_id": resBlockID, "pool": "holdout", "actual_order": []any{"stock", "cand"}, "skew_ms": 6000, "reversed": false})

	// Ledger-backed blind exam sitting on reserved task "e1".
	examStart := examTestStart("ex1", []any{Object{"name": "delivered", "version": "v1", "hash": v1Hash}}, []any{"e1"}, 1, json.Number("0.0"), 0)
	examRunObj := examTestRun("ex1", 1, 1, "e1", "delivered", "r0001", "scored", json.Number("0.0"), "exam/ex1")
	examRunObj["version"] = "v1"
	decObj := func(o Object) Object {
		b, _ := json.Marshal(o)
		v, err := identity.Decode(b)
		if err != nil {
			t.Fatal(err)
		}
		return v.(Object)
	}
	examRes, err := exam.Results(decObj(examStart), []Object{decObj(examRunObj)})
	if err != nil {
		t.Fatal(err)
	}
	add("exam_started", examStart)
	add("score_saved", Object{"evaluation_id": evalID, "area": "exam/ex1", "run": "r0001", "run_uid": "exam-ex1-r0001", "submission_hash": subExam.Digest, "judge_hash": gradeExam.JudgeHash, "grade_digest": digestExam, "grade_status": gradeExam.GradeStatus, "validity": gradeExam.Validity, "raw_score": 0.0, "infra_ok": true})
	add("run_finished", Object{"area": "exam/ex1", "pool": "exam", "task": "e1", "run": "r0001", "run_uid": "exam-ex1-r0001", "version": "v1", "harness_hash": v1Hash, "submission_hash": subExam.Digest, "judge_hash": gradeExam.JudgeHash, "grade_digest": digestExam, "model_allowed": true, "invalid": Object{"verdict": "valid"}, "score": 0.0, "run_result": Object{"seconds": 4.0, "exit_code": 0, "timed_out": false}, "usage": usageExam})
	add("exam_run", examRunObj)
	examFinalRaw, err := identity.Canonical(Object{
		"exam":                "ex1",
		"results":             examRes,
		"changed_since_start": []any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	entries = append(entries, ledger.Entry{Kind: "exam_finished", Data: examFinalRaw})

	if _, err := ledger.Append(filepath.Join(state, "ledger"), entries); err != nil {
		t.Fatal(err)
	}

	verifyBenchmarkArchiveSurfaces(t, state, packV2, confRep.ProofKey, subDev.Digest, gradeDev.JudgeHash, digestDev)
}

func verifyBenchmarkArchiveSurfaces(t *testing.T, state string, packV2 *benchmark.Pack, proofKey, wantSubHash, wantJudgeHash, wantGradeDigest string) {
	t.Helper()

	// 1. Results & Report surface benchmark conformance, grade, and paired evidence.
	res, err := Results(state, false)
	if err != nil {
		t.Fatalf("Results on benchmark state failed: %v", err)
	}
	benchRes, ok := res["benchmark"].(Object)
	if !ok || benchRes["mode"] != "benchmark" {
		t.Fatalf("Results missing benchmark evidence object: %#v", res["benchmark"])
	}
	confObj, _ := benchRes["conformance"].(Object)
	if confObj["status"] != "verified" || confObj["proof_key"] != proofKey {
		t.Fatalf("Results missing conformance proof: %#v", confObj)
	}
	gradesObj, _ := benchRes["grades"].(Object)
	if gradesObj == nil || gradesObj["graded"] != 4 {
		t.Fatalf("Results unexpected grade summary: %#v", gradesObj)
	}
	pairedObj, _ := benchRes["paired"].(Object)
	if pairedObj == nil || pairedObj["blocks_settled"] != 2 || pairedObj["runs"] != 2 {
		t.Fatalf("Results unexpected paired summary: %#v", pairedObj)
	}

	report, md, _, _, err := buildReportData(state)
	if err != nil {
		t.Fatalf("buildReportData failed: %v", err)
	}
	if report["benchmark"] == nil || !strings.Contains(md, "Benchmark") || !strings.Contains(md, proofKey) {
		t.Fatalf("Report missing benchmark evidence: json=%#v md=%s", report["benchmark"], md)
	}

	// 2. Public archive export: strict whitelist, zero leaks (including short hex-valid reserved ID "e1"),
	// zero SHA-256 digest corruption, and offline receipt/plan/slot/grade linkage.
	beforeState := archiveTestStateHash(t, state)
	pubDest := filepath.Join(t.TempDir(), "public-archive")
	pubEnv, err := Archive(state, pubDest, true)
	if err != nil {
		t.Fatalf("Public Archive failed: %v", err)
	}
	if pubEnv["ready"] != true {
		t.Fatalf("bad public archive envelope: %#v", pubEnv)
	}
	if afterState := archiveTestStateHash(t, state); afterState != beforeState {
		t.Fatalf("Public Archive mutated source state")
	}
	assertArchiveManifest(t, pubDest)
	assertNoPublicBenchLeaks(t, pubDest, []string{
		"CANARY_PRIVATE_RUBRIC_7788",
		"CANARY_RESERVED_PROMPT_9911",
		"CANARY_RESERVED_HEX_E1",
		"secret_holdout_99",
		"raw_holdout_source_99",
		"grp-secret",
		"src_reserved_e1",
		"grp-hex-reserved",
		"private/p1",
		"private/e1",
		"sk-upstream-model-secret-987654321",
		"hb_temp_lease_secret_987654",
		"sk-examtoken-secret-987654",
		"rubric.txt",
		"leaked_reserved.txt",
	}, []string{"e1"})
	assertNoArchiveDigestCorruption(t, pubDest)

	// Offline verification of plan.json, lock.json, evaluations/paired.json, and run artifacts + receipts.
	planDoc := readArchiveJSONTest(t, filepath.Join(pubDest, "plan.json"))
	lockDoc := readArchiveJSONTest(t, filepath.Join(pubDest, "lock.json"))
	if planDoc["condition_id"] == nil || planDoc["public_pack_id"] == nil || lockDoc["inputs"] == nil {
		t.Fatalf("plan/lock missing benchmark linkage: plan=%#v lock=%#v", planDoc, lockDoc)
	}
	pairedEval := readArchiveJSONTest(t, filepath.Join(pubDest, "evaluations/paired.json"))
	slots, _ := pairedEval["slots"].([]any)
	settledBlocks, _ := pairedEval["blocks_settled"].([]any)
	if len(slots) != 2 || len(settledBlocks) != 1 {
		t.Fatalf("expected 2 practice paired slots and 1 practice settled block in evaluations/paired.json, got %#v", pairedEval)
	}

	r1Dir := filepath.Join(pubDest, "runs/r0001")
	if _, stErr := os.Lstat(filepath.Join(r1Dir, "verifier/score.stderr")); !os.IsNotExist(stErr) {
		t.Fatalf("public archive must omit verifier/score.stderr, got err=%v", stErr)
	}
	if _, stErr := os.Lstat(filepath.Join(r1Dir, "verifier/score.stdout")); !os.IsNotExist(stErr) {
		t.Fatalf("public archive must omit verifier/score.stdout, got err=%v", stErr)
	}
	notesRaw, err := os.ReadFile(filepath.Join(r1Dir, "artifacts/notes.txt"))
	if err != nil {
		t.Fatalf("expected safe public inline artifact notes.txt to be preserved: %v", err)
	}
	if !bytes.Contains(notesRaw, []byte("line1\n")) || !bytes.Contains(notesRaw, []byte("0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcde1")) {
		t.Fatalf("public inline artifact notes.txt had word or 64-hex digest corrupted: %q", string(notesRaw))
	}
	evRaw := readArchiveJSONTest(t, filepath.Join(r1Dir, "score/evidence.json"))
	if evRaw["pack_id"] != "" || evRaw["execution"] != nil || evRaw["infra"] != nil {
		t.Fatalf("public score/evidence.json must strip pack_id, execution, and infra: %#v", evRaw)
	}
	r1Result := readArchiveJSONTest(t, filepath.Join(r1Dir, "result.json"))
	r1Exec := readArchiveJSONTest(t, filepath.Join(r1Dir, "execution.json"))
	r1Sub := readArchiveJSONTest(t, filepath.Join(r1Dir, "submission/manifest.json"))
	r1Usage := readArchiveJSONTest(t, filepath.Join(r1Dir, "usage.json"))
	r1Grade, err := benchmark.ReadGrade(filepath.Join(r1Dir, "score/evidence.json"))
	if err != nil {
		t.Fatalf("ReadGrade on archived score/evidence.json failed: %v", err)
	}
	if r1Exec["run_uid"] != "dev-r0001" || r1Exec["agent_started"] != true {
		t.Fatalf("execution.json linkage mismatch: %#v", r1Exec)
	}
	if r1Sub["digest"] != wantSubHash || r1Grade.SubmissionHash != wantSubHash || r1Grade.JudgeHash != wantJudgeHash {
		t.Fatalf("submission/grade hash mismatch: sub=%v grade=%+v wantSub=%s wantJudge=%s", r1Sub["digest"], r1Grade, wantSubHash, wantJudgeHash)
	}
	if r1Usage["requests"] != float64(2) || r1Usage["total_tokens"] != float64(120) {
		t.Fatalf("usage.json receipt mismatch: %#v", r1Usage)
	}
	links, _ := r1Result["links"].(Object)
	if links["execution"] != "execution.json" || links["submission_manifest"] != "submission/manifest.json" || links["grade_evidence"] != "score/evidence.json" || links["usage_receipt"] != "usage.json" {
		t.Fatalf("result.json links missing or malformed: %#v", r1Result)
	}
	_ = wantGradeDigest

	// Public archive must NOT be directly rescorable as an authorized source state.
	if _, _, pErr := Rescore(context.Background(), RescoreOptions{
		SourceState: pubDest,
		Pack:        packV2.Root,
		Out:         filepath.Join(t.TempDir(), "pub-rescore-out"),
	}); pErr == nil {
		t.Fatalf("expected Rescore against public archive without ledger state to be refused")
	}

	// 3. Authorized private archive retains frozen submissions and rescores offline via Rescore!
	privDest := filepath.Join(t.TempDir(), "authorized-private-archive")
	privEnv, err := ArchiveWithOptions(state, privDest, ArchiveOptions{
		WithArtifacts:     true,
		AuthorizedPrivate: true,
	})
	if err != nil || privEnv["ready"] != true {
		t.Fatalf("AuthorizedPrivate archive failed: env=%#v err=%v", privEnv, err)
	}
	assertArchiveManifest(t, privDest)

	// Delete the original state completely so offline Rescore proves zero dependency on live state.
	makeWritableTreeLocal(state)
	if err := os.RemoveAll(state); err != nil {
		t.Fatal(err)
	}

	auditOut := filepath.Join(t.TempDir(), "offline-rescore-audit")
	previewDoc, _, err := Rescore(context.Background(), RescoreOptions{
		SourceState: privDest,
		Pack:        packV2.Root,
		Out:         auditOut,
	})
	if err != nil {
		t.Fatalf("offline Rescore preview from authorized private archive failed: %v", err)
	}
	auditID, _ := previewDoc["audit_id"].(string)
	if auditID == "" || previewDoc["available_count"] != 4 {
		t.Fatalf("unexpected offline Rescore preview (expected 3 practice + 1 reserved exam run = 4): %#v", previewDoc)
	}
	rescoreDoc, _, err := Rescore(context.Background(), RescoreOptions{
		SourceState: privDest,
		Pack:        packV2.Root,
		Out:         auditOut,
		AcceptPlan:  auditID,
	})
	if err != nil {
		t.Fatalf("offline Rescore execution from authorized private archive failed: %v", err)
	}
	flips, _ := rescoreDoc["flips"].(Object)
	if n, ok := int64Of(flips["score_changed"]); !ok || n != 4 {
		t.Fatalf("expected 4 score_changed flips (3 practice + 1 reserved exam 0.0 -> 0.5), got %#v", rescoreDoc)
	}
	affected, _ := rescoreDoc["affected_practice_feedback"].([]any)
	if len(affected) != 1 {
		t.Fatalf("expected 1 affected practice feedback item, got %#v", affected)
	}

	// Also verify rescore/manifest.json inside authorized private archive works via ExternalManifest!
	extAuditOut := filepath.Join(t.TempDir(), "offline-ext-rescore-audit")
	extPrev, _, err := Rescore(context.Background(), RescoreOptions{
		ExternalManifest: filepath.Join(privDest, "rescore/manifest.json"),
		Pack:             packV2.Root,
		Out:              extAuditOut,
	})
	if err != nil {
		t.Fatalf("offline ExternalManifest Rescore preview failed: %v", err)
	}
	extDoc, _, err := Rescore(context.Background(), RescoreOptions{
		ExternalManifest: filepath.Join(privDest, "rescore/manifest.json"),
		Pack:             packV2.Root,
		Out:              extAuditOut,
		AcceptPlan:       extPrev["audit_id"].(string),
	})
	if err != nil {
		t.Fatalf("offline ExternalManifest Rescore execution failed: %v", err)
	}
	if n, ok := int64Of(extDoc["flips"].(Object)["score_changed"]); !ok || n != 3 {
		t.Fatalf("expected 3 score_changed flips via ExternalManifest, got %#v", extDoc)
	}

	// 4. Legacy non-benchmark archives continue to verify cleanly.
	_, legacyState, _ := archiveRichFixture(t)
	legacyDest := filepath.Join(t.TempDir(), "legacy-compat-archive")
	if _, err := Archive(legacyState, legacyDest, false); err != nil {
		t.Fatalf("legacy archive failed: %v", err)
	}
	assertArchiveManifest(t, legacyDest)
}

func TestBenchmarkCompareStateArchiveAndReport(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	workRoot := t.TempDir()
	t.Cleanup(func() { makeWritableTreeLocal(workRoot) })

	packV1 := buildArchiveTestBenchPack(t, workRoot, "0.0")
	packV2 := buildArchiveTestBenchPack(t, workRoot, "0.5")

	cmpState := filepath.Join(workRoot, "comparisons/ab")
	if err := os.MkdirAll(filepath.Join(cmpState, "ledger"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := replicateWritableTree(packV1.Root, filepath.Join(cmpState, "frozen/pack")); err != nil {
		t.Fatal(err)
	}
	sub1, grade1, digest1, usage1 := populateBenchRunArtifacts(t, packV1, filepath.Join(cmpState, "compare/runs/r0001"), "r0001", "compare-r0001", "p1", "partial\n", 1, 50)
	v0Hash := strings.Repeat("a", 64)
	evalID := strings.Repeat("d", 64)
	planID := strings.Repeat("f", 64)
	schedDigest := strings.Repeat("9", 64)

	entries := []ledger.Entry{
		deEntry(t, "compare_registered", Object{"plan_id": planID, "evaluation_id": evalID, "schedule_digest": schedDigest, "pack_id": packV1.Lock.PackID, "split": "practice"}),
		deEntry(t, "block_reserved", Object{"evaluation_id": evalID, "block_id": "ab/r1/p1", "pool": "a", "comparison": "ab", "task": "p1", "repeat": 1}),
		deEntry(t, "score_saved", Object{"evaluation_id": evalID, "block_id": "ab/r1/p1", "arm": "stock", "run": "r0001", "run_uid": "compare-r0001", "submission_hash": sub1.Digest, "judge_hash": grade1.JudgeHash, "grade_digest": digest1, "grade_status": "graded", "validity": "valid", "raw_score": 0.0, "infra_ok": true}),
		deEntry(t, "run_finished", Object{"area": "compare", "pool": "compare", "task": "p1", "run": "r0001", "run_uid": "compare-r0001", "arm": "stock", "version": "stock", "harness_hash": v0Hash, "invalid": Object{"verdict": "valid"}, "score": 0.0, "run_result": Object{"seconds": 2.0, "exit_code": 0, "timed_out": false}, "usage": usage1}),
		deEntry(t, "compare_run", Object{"evaluation_id": evalID, "block_id": "ab/r1/p1", "comparison": "ab", "pool": "a", "task": "p1", "repeat": 1, "arm": "stock", "version": "stock", "harness_hash": v0Hash, "area": "compare", "run": "r0001", "run_uid": "compare-r0001", "attempt": 1, "execution_status": "completed", "validity": "valid", "grade_status": "scored", "outcome": "scored", "raw_score": 0.0, "score": 0.0, "infra_ok": true, "requests": 1, "tokens_in": 40, "tokens_out": 10, "seconds": 2.0}),
		deEntry(t, "block_settled", Object{"evaluation_id": evalID, "block_id": "ab/r1/p1", "pool": "a", "actual_order": []any{"stock"}, "skew_ms": 0, "reversed": false}),
		deEntry(t, "compare_finished", Object{"plan_id": planID, "evaluation_id": evalID, "report": Object{"confirmatory_allowed": true}}),
	}
	if _, err := ledger.Append(filepath.Join(cmpState, "ledger"), entries); err != nil {
		t.Fatal(err)
	}

	res, err := Results(cmpState, false)
	if err != nil || res["stage"] != "compare_finished" || res["benchmark"] == nil {
		t.Fatalf("Results on compare state failed: res=%#v err=%v", res, err)
	}
	privCmp := filepath.Join(t.TempDir(), "priv-cmp-archive")
	if _, err := ArchiveWithOptions(cmpState, privCmp, ArchiveOptions{WithArtifacts: true, AuthorizedPrivate: true}); err != nil {
		t.Fatalf("ArchiveWithOptions on compare state failed: %v", err)
	}
	assertArchiveManifest(t, privCmp)
	makeWritableTreeLocal(cmpState)
	_ = os.RemoveAll(cmpState)

	auditDir := filepath.Join(t.TempDir(), "cmp-rescore-out")
	prev, _, err := Rescore(context.Background(), RescoreOptions{SourceState: privCmp, Pack: packV2.Root, Out: auditDir})
	if err != nil {
		t.Fatalf("Rescore preview on archived compare state failed: %v", err)
	}
	doc, _, err := Rescore(context.Background(), RescoreOptions{SourceState: privCmp, Pack: packV2.Root, Out: auditDir, AcceptPlan: prev["audit_id"].(string)})
	if err != nil {
		t.Fatalf("Rescore execution on archived compare state failed: %v", err)
	}
	if n, ok := int64Of(doc["flips"].(Object)["score_changed"]); !ok || n != 1 {
		t.Fatalf("expected 1 score_changed flip on archived compare state, got %#v", doc)
	}
}
