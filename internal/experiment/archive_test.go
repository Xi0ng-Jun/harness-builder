package experiment

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

func archiveTestSnapshotDir(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for rel, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(0o600)
		if rel == "start" {
			mode = 0o700
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	hash, err := identity.Tree(dir)
	if err != nil {
		t.Fatal(err)
	}
	return hash
}

func archiveTestStateHash(t *testing.T, root string) string {
	t.Helper()
	entries := []string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, _ := os.Readlink(path)
			entries = append(entries, "L:"+filepath.ToSlash(rel)+"->"+target)
			return nil
		}
		if d.IsDir() {
			entries = append(entries, "D:"+filepath.ToSlash(rel))
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		entries = append(entries, "F:"+filepath.ToSlash(rel)+":"+hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(entries)
	sum := sha256.Sum256([]byte(strings.Join(entries, "\n")))
	return hex.EncodeToString(sum[:])
}

func archiveRichFixture(t *testing.T) (string, string, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "project.toml"), []byte("name = \"archive-proj\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, ".hb/experiments/000042/state")
	if err := os.MkdirAll(filepath.Join(state, "ledger"), 0o700); err != nil {
		t.Fatal(err)
	}

	v0Hash := archiveTestSnapshotDir(t, filepath.Join(state, "harness/versions/v0"), map[string]string{"start": "#!/bin/sh\necho v0\n", "MANIFEST.md": "v0\n"})
	v1Hash := archiveTestSnapshotDir(t, filepath.Join(state, "harness/versions/v1"), map[string]string{"start": "#!/bin/sh\necho v1\n", "MANIFEST.md": "v1\n"})
	v2Hash := archiveTestSnapshotDir(t, filepath.Join(state, "harness/versions/v2"), map[string]string{"start": "#!/bin/sh\necho v2\n", "MANIFEST.md": "v2\n"})
	for v, h := range map[string]string{"v0": v0Hash, "v1": v1Hash, "v2": v2Hash} {
		raw, _ := json.Marshal(Object{"version": v, "hash": h, "note": "note " + v, "created": "2026-12-25T00:00:00Z"})
		if err := os.WriteFile(filepath.Join(state, "harness/versions", v+".json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	v2ManifestHash, err := identity.File(filepath.Join(state, "harness/versions/v2/MANIFEST.md"))
	if err != nil {
		t.Fatal(err)
	}

	// Private dirs that must never leak into the archive.
	for _, p := range []string{"private-scoring/secret.json", "exam/holdout.json"} {
		full := filepath.Join(state, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(`{"secret":"TOP_SECRET_EXAM"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Experience snapshot e0.
	e0Meta := exportSnapshot(t, state, "e0", map[string]string{"GUIDE.md": "# Observation\n\nArchive note.\n\n## Scope\n\nall\n"}, Object{"created": "2026-12-25T00:05:00Z", "note": ""})

	// Run r0001 with claude-config trace, inline artifact, external >64KB artifact, secrets, and symlink.
	r1 := filepath.Join(state, "dev/runs/r0001")
	if err := os.MkdirAll(filepath.Join(r1, "out/claude-config/projects/proj"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(r1, "out/waveforms"), 0o700); err != nil {
		t.Fatal(err)
	}
	claudeLog := strings.Join([]string{
		`{"type":"user","timestamp":"2026-12-25T00:01:00Z","message":{"role":"user","content":"solve p1"}}`,
		`{"type":"assistant","timestamp":"2026-12-25T00:01:05Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"Bash","input":{"command":"ls"}}],"usage":{"input_tokens":10,"output_tokens":5}}}`,
		`{"type":"user","timestamp":"2026-12-25T00:01:06Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1","content":"ok"}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(r1, "out/claude-config/projects/proj/session.jsonl"), []byte(claudeLog), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r1, "out/claude-config/auth.json"), []byte(`{"token":"sk-secret1234567890"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r1, "out/netlist.sp"), []byte("* small netlist\nR1 a b 1k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 70*1024)
	for i := range big {
		big[i] = byte(i % 251)
	}
	if err := os.WriteFile(filepath.Join(r1, "out/waveforms/op.bin"), big, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r1, "out/.env"), []byte("API_KEY=sk-neverleak123456\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r1, "out/auth.json"), []byte(`{"secret":"never"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(r1, "out/link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r1, "run.stdout"), []byte("Bearer supersecret12345678\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Developer session s0001 (claude transcript) and s0002 (no candidate saved).
	s1 := filepath.Join(state, "sessions/s0001/home/.claude/projects/dev")
	if err := os.MkdirAll(s1, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s1, "dev.jsonl"), []byte(claudeLog), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "sessions/s0002/home"), 0o700); err != nil {
		t.Fatal(err)
	}

	// Build ledger.
	entries := []ledger.Entry{}
	add := func(kind string, data Object) int {
		seq := len(entries)
		entries = append(entries, deEntry(t, kind, data))
		return seq
	}
	add("experiment_started", Object{"deadline": time.Now().Add(time.Hour).Unix(), "experiment": Object{"id": "000042", "seconds": 3600, "development_seconds": 3600}})
	add("split_locked", Object{"split": Object{"practice": []any{"p1"}, "exam": []any{"e1"}, "groups": Object{}}, "hash": strings.Repeat("1", 64)})
	add("scenario", Object{
		"hash": strings.Repeat("2", 64),
		"path": filepath.Join(state, "frozen/scenario"),
		"config": Object{
			"models":          Object{"solver": "solver-m", "developer": "dev-m"},
			"solver_settings": Object{},
			"limits":          Object{"dev_seconds": 3600, "run_seconds": 120, "dev_budget": Object{"requests": 50}},
			"exam":            Object{"url": "https://secret-exam.invalid", "token": "sk-examtoken123456"},
			"split":           Object{"practice": []any{"p1"}, "exam": []any{"e1"}},
		},
	})
	add("harness_saved", Object{"version": "v0", "hash": v0Hash, "note": "initial", "created": "2026-12-25T00:00:00Z"})
	add("evaluation_frozen", Object{"program": nil, "snapshot_hash": strings.Repeat("3", 64), "evaluation_id": strings.Repeat("a", 64), "hb_version": "test", "method_id": "default", "protocol": 1, "developer_command": []any{}, "source": state})
	add("plan_accepted", Object{"plan_id": strings.Repeat("4", 64), "target": "deliver", "budget_change": Object{},
		"inputs": Object{"limits": Object{"dev_budget": Object{"requests": 50}, "dev_seconds": 3600, "run_seconds": 120, "run_budget": Object{}}, "materials": []any{}, "material_files": []any{}}})
	add("dev_session_started", Object{"session": "s0001", "model": "dev-m"})
	add("run_finished", Object{"area": "dev", "pool": "baseline", "task": "p1", "run": "r0001", "version": "v0", "condition_id": "c1", "harness_hash": v0Hash,
		"model_allowed": true, "shortened": false, "invalid": Object{"verdict": "valid"}, "score": 0.5, "run_result": Object{"seconds": 10.0, "exit_code": 0, "timed_out": false}})
	add("harness_saved", Object{"version": "v1", "hash": v1Hash, "note": "tried v1", "created": "2026-12-25T00:02:00Z"})
	d1 := add("delivery_designated", Object{"version": "v1", "hash": v1Hash})
	add("delivery_checked", Object{"version": "v1", "hash": v1Hash, "designation": d1, "outcome": "failed"})
	add("dev_session_finished", Object{"session": "s0001", "seconds": 15.0, "agent_result": Object{"timed_out": false, "exit_code": 0}, "usage": Object{"requests": 1, "total_tokens": 20}})
	add("dev_session_started", Object{"session": "s0002", "model": "dev-m"})
	add("dev_session_finished", Object{"session": "s0002", "seconds": 5.0, "agent_result": Object{"timed_out": true, "exit_code": 1}, "usage": Object{"requests": 0, "total_tokens": 0}})
	add("harness_saved", Object{"version": "v2", "hash": v2Hash, "note": "final v2", "created": "2026-12-25T00:04:00Z"})
	add("run_finished", Object{"area": "dev", "pool": "dev", "task": "p1", "run": "r0002", "version": "v2", "condition_id": "c1", "harness_hash": v2Hash,
		"model_allowed": true, "shortened": false, "invalid": Object{"verdict": "valid"}, "score": 0.9, "run_result": Object{"seconds": 8.0, "exit_code": 0, "timed_out": false}})
	add("experience_saved", e0Meta)
	d2 := add("delivery_designated", Object{"version": "v2", "hash": v2Hash})
	add("delivery_checked", Object{"version": "v2", "hash": v2Hash, "designation": d2, "outcome": "passed", "mode": "static",
		"manifest_sha256": v2ManifestHash, "problems": []any{}, "area": nil, "task": nil, "run": nil})
	if _, err := ledger.Append(filepath.Join(state, "ledger"), entries); err != nil {
		t.Fatal(err)
	}
	return root, state, v2Hash
}

func readArchiveJSONTest(t *testing.T, path string) Object {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var obj Object
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return obj
}

func assertArchiveManifest(t *testing.T, dest string) Object {
	t.Helper()
	manifest := readArchiveJSONTest(t, filepath.Join(dest, "manifest.json"))
	if manifest["schema_version"] != float64(1) || manifest["kind"] != "experiment_archive" {
		t.Fatalf("bad manifest header: %#v", manifest)
	}
	listed := map[string]Object{}
	for _, raw := range manifest["files"].([]any) {
		entry := raw.(Object)
		rel := entry["path"].(string)
		listed[rel] = entry
	}
	actual := map[string]bool{}
	err := filepath.WalkDir(dest, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == dest {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			t.Fatalf("symlink leaked into archive: %s", path)
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dest, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if relSlash == "manifest.json" {
			return nil
		}
		actual[relSlash] = true
		entry, ok := listed[relSlash]
		if !ok {
			t.Fatalf("file missing from manifest: %s", relSlash)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		wantHash := "sha256:" + hex.EncodeToString(sum[:])
		if entry["sha256"] != wantHash || int64(entry["bytes"].(float64)) != int64(len(raw)) {
			t.Fatalf("manifest mismatch for %s: got %#v, want hash=%s bytes=%d", relSlash, entry, wantHash, len(raw))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != len(actual) {
		t.Fatalf("manifest file count %d != actual %d", len(listed), len(actual))
	}
	return manifest
}

func assertTraceMonotonic(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected normalized trace events in %s, got %d lines", path, len(lines))
	}
	prev := -1
	for _, line := range lines {
		var ev Object
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("bad trace jsonl line in %s: %v", path, err)
		}
		step := int(ev["step"].(float64))
		if step <= prev {
			t.Fatalf("non-monotonic step in %s: %d after %d", path, step, prev)
		}
		prev = step
	}
}

func TestArchiveFullContractAndImmutability(t *testing.T) {
	_, state, _ := archiveRichFixture(t)
	before := archiveTestStateHash(t, state)
	dest := filepath.Join(t.TempDir(), "archive-out")
	row, err := Archive(state, dest, false)
	if err != nil {
		t.Fatal(err)
	}
	if row["stage"] != "archive" || row["ready"] != true || row["experiment"] != "000042" || row["export"] != dest {
		t.Fatalf("bad archive envelope: %#v", row)
	}
	// State must be completely untouched (no report/ dir created).
	if after := archiveTestStateHash(t, state); after != before {
		t.Fatalf("state modified by Archive: before=%s after=%s", before, after)
	}
	if _, err := os.Stat(filepath.Join(state, "report")); !os.IsNotExist(err) {
		t.Fatalf("Archive must not create state/report")
	}
	assertArchiveManifest(t, dest)

	// Verify config scrubbed.
	cfg := readArchiveJSONTest(t, filepath.Join(dest, "config.json"))
	if exam, ok := cfg["exam"].(Object); ok {
		if _, hasURL := exam["url"]; hasURL {
			t.Fatalf("exam url leaked in config.json: %#v", exam)
		}
		if _, hasTok := exam["token"]; hasTok {
			t.Fatalf("exam token leaked in config.json: %#v", exam)
		}
	}
	// Verify lock.json and plan.json.
	lock := readArchiveJSONTest(t, filepath.Join(dest, "lock.json"))
	if lock["kind"] != "run_lock" || lock["experiment"] != "000042" {
		t.Fatalf("bad lock.json: %#v", lock)
	}
	plan := readArchiveJSONTest(t, filepath.Join(dest, "plan.json"))
	if plan["target"] != "deliver" {
		t.Fatalf("bad plan.json: %#v", plan)
	}
	// Verify versions/index.json DAG statuses.
	vIndex := readArchiveJSONTest(t, filepath.Join(dest, "versions/index.json"))
	if vIndex["reference"] != "v0" {
		t.Fatalf("bad reference: %#v", vIndex)
	}
	statuses := map[string]string{}
	for _, raw := range vIndex["candidates"].([]any) {
		c := raw.(Object)
		statuses[c["version"].(string)] = c["status"].(string)
	}
	if statuses["v0"] != "reference" || statuses["v1"] != "rejected" || statuses["v2"] != "accepted" {
		t.Fatalf("bad version statuses: %#v", statuses)
	}
	// Verify iterations include rejected candidate and timed-out session with candidate=null.
	sawRejectedSession := false
	iterEntries, err := os.ReadDir(filepath.Join(dest, "iterations"))
	if err != nil || len(iterEntries) < 3 {
		t.Fatalf("expected >=3 iterations, got %d err=%v", len(iterEntries), err)
	}
	for _, e := range iterEntries {
		meta := readArchiveJSONTest(t, filepath.Join(dest, "iterations", e.Name(), "meta.json"))
		if meta["candidate"] == nil && meta["accepted"] == false && meta["session"] == "s0002" {
			sawRejectedSession = true
		}
	}
	if !sawRejectedSession {
		t.Fatalf("missing rejected session iteration for s0002")
	}
	// Verify normalized traces.
	assertTraceMonotonic(t, filepath.Join(dest, "runs/r0001/trace.jsonl"))
	assertTraceMonotonic(t, filepath.Join(dest, "sessions/s0001/trace.jsonl"))
	// Verify artifacts tiered (inline copied, external NOT copied without flag).
	if _, err := os.Stat(filepath.Join(dest, "runs/r0001/artifacts/netlist.sp")); err != nil {
		t.Fatalf("expected inline artifact netlist.sp: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dest, "runs/r0001/artifacts/waveforms/op.bin")); !os.IsNotExist(err) {
		t.Fatalf("external artifact should not be copied without --with-artifacts")
	}
	// Verify secret log scrubbed.
	stdoutRaw, err := os.ReadFile(filepath.Join(dest, "runs/r0001/agent/run.stdout"))
	if err != nil || strings.Contains(string(stdoutRaw), "supersecret12345678") {
		t.Fatalf("secret not scrubbed in run.stdout: %q err=%v", string(stdoutRaw), err)
	}
	// Verify ledger byte-identical.
	wantLedger, _ := os.ReadFile(filepath.Join(state, "ledger/ledger.jsonl"))
	gotLedger, _ := os.ReadFile(filepath.Join(dest, "ledger/events.jsonl"))
	if string(wantLedger) != string(gotLedger) {
		t.Fatalf("ledger/events.jsonl differs from source")
	}
	// Verify experience/records.jsonl has e0.
	expRaw, err := os.ReadFile(filepath.Join(dest, "experience/records.jsonl"))
	if err != nil || !strings.Contains(string(expRaw), "hb-000042-e0") {
		t.Fatalf("bad experience/records.jsonl: %q err=%v", string(expRaw), err)
	}
	// Verify evaluations/practice.json, report.json, report.md exist.
	for _, rel := range []string{"evaluations/practice.json", "report.json", "report.md"} {
		if _, err := os.Stat(filepath.Join(dest, rel)); err != nil {
			t.Fatalf("missing %s: %v", rel, err)
		}
	}
	// Ensure no auth/env/private-scoring/exam files leaked.
	_ = filepath.WalkDir(dest, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() {
			return nil
		}
		base := strings.ToLower(d.Name())
		if base == ".env" || base == "auth.json" || base == "secret.json" || base == "holdout.json" || base == "link.txt" {
			t.Fatalf("forbidden file leaked into archive: %s", path)
		}
		return nil
	})
}

func TestArchiveWithArtifactsAndRefusals(t *testing.T) {
	_, state, _ := archiveRichFixture(t)
	dest := filepath.Join(t.TempDir(), "archive-full")
	if _, err := Archive(state, dest, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, "runs/r0001/artifacts/waveforms/op.bin")); err != nil {
		t.Fatalf("expected external artifact with --with-artifacts: %v", err)
	}
	assertArchiveManifest(t, dest)

	// Non-empty dest refused.
	nonEmpty := t.TempDir()
	if err := os.WriteFile(filepath.Join(nonEmpty, "keep.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Archive(state, nonEmpty, false); err == nil {
		t.Fatalf("expected non-empty dest refusal")
	}
	if entries, _ := os.ReadDir(nonEmpty); len(entries) != 1 || entries[0].Name() != "keep.txt" {
		t.Fatalf("non-empty dest was altered: %v", entries)
	}
	// Overlapping dest refused.
	if _, err := Archive(state, filepath.Join(state, "inside-archive"), false); err == nil {
		t.Fatalf("expected overlapping dest refusal")
	}
	// Symlink dest refused.
	realDir := t.TempDir()
	symDest := filepath.Join(t.TempDir(), "sym-archive")
	if err := os.Symlink(realDir, symDest); err != nil {
		t.Fatal(err)
	}
	if _, err := Archive(state, symDest, false); err == nil {
		t.Fatalf("expected symlink dest refusal")
	}
}

func TestArchiveIncompleteExperiment(t *testing.T) {
	state := filepath.Join(t.TempDir(), "000007", "state")
	if err := os.MkdirAll(filepath.Join(state, "ledger"), 0o700); err != nil {
		t.Fatal(err)
	}
	entries := []ledger.Entry{
		deEntry(t, "experiment_started", Object{"deadline": time.Now().Add(time.Hour).Unix(), "experiment": Object{"id": "000007", "seconds": 60, "development_seconds": 60}}),
	}
	if _, err := ledger.Append(filepath.Join(state, "ledger"), entries); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "incomplete-archive")
	row, err := Archive(state, dest, false)
	if err != nil {
		t.Fatal(err)
	}
	if row["ready"] != true || row["experiment"] != "000007" {
		t.Fatalf("bad incomplete archive envelope: %#v", row)
	}
	assertArchiveManifest(t, dest)
}
