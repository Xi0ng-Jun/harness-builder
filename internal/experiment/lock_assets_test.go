package experiment

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

func TestLockVerificationAndTamperDetection(t *testing.T) {
	state := t.TempDir()
	for _, rel := range []string{
		"ledger",
		"harness/versions/v0",
		"frozen/scenario",
		"frozen/materials",
		"frozen/assets/researcher",
		"frozen/assets/experience/000000-e0",
		"frozen/assets/skills/analog-debug",
	} {
		if err := os.MkdirAll(filepath.Join(state, filepath.FromSlash(rel)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	deWriteFiles(t, filepath.Join(state, "harness/versions/v0"), map[string]string{"start": "#!/bin/sh\n", "MANIFEST.md": "v0\n"}, map[string]bool{"start": true})
	v0Hash, err := identity.Tree(filepath.Join(state, "harness/versions/v0"))
	if err != nil {
		t.Fatal(err)
	}
	v0MetaRaw, _ := json.Marshal(Object{"version": "v0", "hash": v0Hash, "note": "initial", "created": "2026-12-25T00:00:00Z"})
	if err := os.WriteFile(filepath.Join(state, "harness/versions/v0.json"), v0MetaRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// Frozen assets
	deWriteFiles(t, filepath.Join(state, "frozen/assets/researcher"), map[string]string{"GUIDE.md": "researcher guide\n"}, nil)
	resHash, _ := identity.Tree(filepath.Join(state, "frozen/assets/researcher"))
	deWriteFiles(t, filepath.Join(state, "frozen/assets/experience/000000-e0"), map[string]string{"GUIDE.md": "# Observation\n\nexp\n"}, nil)
	expHash, _ := identity.Tree(filepath.Join(state, "frozen/assets/experience/000000-e0"))
	deWriteFiles(t, filepath.Join(state, "frozen/assets/skills/analog-debug"), map[string]string{"SKILL.md": "# Skill\n"}, nil)
	skHash, _ := identity.Tree(filepath.Join(state, "frozen/assets/skills/analog-debug"))

	mpBody := []byte(`{"pack_id":"pack_42","items":[{"record_id":"mem_1","content":"check phase margin"}]}`)
	if err := os.WriteFile(filepath.Join(state, "frozen/assets/memory_pack.json"), mpBody, 0o600); err != nil {
		t.Fatal(err)
	}
	mpHash, _ := identity.File(filepath.Join(state, "frozen/assets/memory_pack.json"))

	// Minimal frozen evaluation & method so identity.Check passes.
	evalObj := Object{"rule": "r"}
	evalID, _ := identity.Digest(evalObj)
	methodNoID := Object{"name": "default"}
	methodID, _ := identity.Digest(methodNoID)
	methodObj := Object{"name": "default", "method_id": methodID}
	evalRaw, _ := identity.Canonical(evalObj)
	methodRaw, _ := identity.Canonical(methodObj)
	_ = os.WriteFile(filepath.Join(state, "frozen/evaluation.json"), evalRaw, 0o600)
	_ = os.WriteFile(filepath.Join(state, "frozen/method.json"), methodRaw, 0o600)
	_ = os.WriteFile(filepath.Join(state, "frozen/scenario/scenario.json"), []byte(`{"models":{"solver":"s","developer":"d"},"limits":{},"exam":{},"split":{"practice":["p1"],"exam":[]}}`), 0o600)
	scenHash, _ := identity.Tree(filepath.Join(state, "frozen/scenario"))

	splitObj := identity.SplitLock([]string{"p1"}, []string{"e1"}, map[string]string{"p1": "p1", "e1": "e1"})
	splitRaw, _ := identity.Canonical(splitObj)
	_ = os.WriteFile(filepath.Join(state, "split.lock.json"), splitRaw, 0o600)

	assetsInput := Object{
		"researcher": Object{"version": "r1", "hash": "sha256:" + resHash, "source_experiment": "000001"},
		"experience": []any{Object{"version": "e0", "hash": "sha256:" + expHash, "source_experiment": "000001"}},
		"skills":     []any{Object{"name": "analog-debug", "hash": "sha256:" + skHash}},
		"memory_pack": Object{
			"pack_id": "pack_42",
			"hash":    "sha256:" + mpHash,
			"items":   []any{Object{"record_id": "mem_1", "content_hash": "sha256:" + strings.Repeat("c", 64)}},
		},
	}
	inputs := Object{
		"evaluation_id":  evalID,
		"method_id":      methodID,
		"harness":        v0Hash,
		"materials":      []any{},
		"material_files": []any{},
		"limits":         Object{"dev_budget": Object{"requests": 10}, "dev_seconds": 300, "run_seconds": 60},
		"assets":         assetsInput,
	}
	planID, _ := identity.Digest(inputs)
	snapHash, err := identity.Tree(filepath.Join(state, "frozen"))
	if err != nil {
		t.Fatal(err)
	}

	lockDoc := buildRunLockFromInputs("scenario", planID, scenHash, splitObj["hash"].(string), inputs, Object{"models": Object{"solver": "s", "developer": "d"}})
	lockRaw, _ := identity.Canonical(lockDoc)
	if err := os.WriteFile(filepath.Join(state, "lock.json"), append(lockRaw, '\n'), 0o400); err != nil {
		t.Fatal(err)
	}

	entries := []ledger.Entry{
		deEntry(t, "experiment_started", Object{"deadline": time.Now().Add(time.Hour).Unix(), "experiment": Object{"id": "scenario", "seconds": 300, "development_seconds": 300}}),
		deEntry(t, "split_locked", splitObj),
		deEntry(t, "scenario", Object{"hash": scenHash, "path": filepath.Join(state, "frozen/scenario"), "config": Object{"models": Object{"solver": "s", "developer": "d"}, "limits": Object{}, "exam": Object{}, "split": Object{"practice": []any{"p1"}, "exam": []any{"e1"}}}}),
		deEntry(t, "harness_saved", Object{"version": "v0", "hash": v0Hash, "note": "initial", "created": "2026-12-25T00:00:00Z"}),
		deEntry(t, "evaluation_frozen", Object{"evaluation_id": evalID, "method_id": methodID, "snapshot_hash": snapHash, "program": nil}),
		deEntry(t, "plan_accepted", Object{"plan_id": planID, "target": "deliver", "budget_change": Object{}, "inputs": inputs}),
	}
	if _, err := ledger.Append(filepath.Join(state, "ledger"), entries); err != nil {
		t.Fatal(err)
	}

	// Clean Verify must pass with zero frozen problems.
	problems, err := Verify(state)
	if err != nil {
		t.Fatal(err)
	}
	if frozenIssues, ok := problems["frozen"].([]string); ok && len(frozenIssues) > 0 {
		t.Fatalf("unexpected frozen problems on clean state: %v", frozenIssues)
	}

	// Archive must preserve full lock.json with memory_pack and assets.
	archDest := filepath.Join(t.TempDir(), "arch")
	if _, err := Archive(state, archDest, false); err != nil {
		t.Fatal(err)
	}
	archLock := readArchiveJSONTest(t, filepath.Join(archDest, "lock.json"))
	archAssets := archLock["inputs"].(Object)["assets"].(Object)
	if archAssets["memory_pack"].(Object)["pack_id"] != "pack_42" || len(archAssets["skills"].([]any)) != 1 {
		t.Fatalf("archive lock.json lost inherited assets: %#v", archLock)
	}

	// Tampering with frozen skill asset must make Verify report frozen issues.
	if err := os.WriteFile(filepath.Join(state, "frozen/assets/skills/analog-debug/SKILL.md"), []byte("# Tampered\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	problemsAfter, err := Verify(state)
	if err != nil {
		t.Fatal(err)
	}
	frozenAfter, _ := problemsAfter["frozen"].([]string)
	if len(frozenAfter) == 0 {
		t.Fatalf("expected Verify to detect tampered frozen skill asset, got %#v", problemsAfter)
	}
}
