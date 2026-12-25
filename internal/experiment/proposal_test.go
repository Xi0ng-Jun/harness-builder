package experiment

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

func TestProposalIngestionRefusalExportAndResearcherPackage(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, ".hb/experiments/000088/state")
	t.Cleanup(func() {
		_ = filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
			if err == nil && e.IsDir() {
				_ = os.Chmod(path, 0o700)
			}
			return nil
		})
	})
	workspace := filepath.Join(state, "workspace")
	sessionDir := filepath.Join(state, "sessions/s0001")
	for _, rel := range []string{"ledger", "harness/versions/v0", "harness/versions/v1", "researcher/versions/r0", "workspace/researcher", "workspace/tools/analog-debug", "workspace/tools/bad-skill", "sessions/s0001"} {
		if err := os.MkdirAll(filepath.Join(state, filepath.FromSlash(rel)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	v0Hash := archiveTestSnapshotDir(t, filepath.Join(state, "harness/versions/v0"), map[string]string{"start": "#!/bin/sh\necho 0\n", "MANIFEST.md": "v0\n"})
	v1Hash := archiveTestSnapshotDir(t, filepath.Join(state, "harness/versions/v1"), map[string]string{"start": "#!/bin/sh\necho 1\n", "MANIFEST.md": "v1\n"})
	for v, h := range map[string]string{"v0": v0Hash, "v1": v1Hash} {
		raw, _ := json.Marshal(Object{"version": v, "hash": h, "note": v, "created": "2026-12-25T00:00:00Z"})
		_ = os.WriteFile(filepath.Join(state, "harness/versions", v+".json"), raw, 0o600)
	}
	r0Dir := filepath.Join(state, "researcher/versions/r0")
	_ = os.WriteFile(filepath.Join(r0Dir, "GUIDE.md"), []byte("initial guide\n"), 0o600)
	r0Hash, _ := identity.Tree(r0Dir)
	r0Meta := Object{"version": "r0", "hash": r0Hash, "created": "2026-12-25T00:00:00Z", "note": "original developer"}
	_ = store(r0Dir+".json", r0Meta)

	// Draft researcher change + valid skill + invalid skill (no SKILL.md) in workspace.
	_ = os.WriteFile(filepath.Join(workspace, "researcher/GUIDE.md"), []byte("sweep params before changing topology\n"), 0o600)
	_ = os.WriteFile(filepath.Join(workspace, "researcher/notes.txt"), []byte("extra\n"), 0o600)
	_ = os.WriteFile(filepath.Join(workspace, "tools/analog-debug/SKILL.md"), []byte("---\nname: analog-failure-diagnosis\n---\n# Analog Debug\n"), 0o600)
	_ = os.MkdirAll(filepath.Join(workspace, "tools/analog-debug/scripts"), 0o700)
	_ = os.WriteFile(filepath.Join(workspace, "tools/analog-debug/scripts/cmp.py"), []byte("print('diff')\n"), 0o600)
	_ = os.WriteFile(filepath.Join(workspace, "tools/bad-skill/run.py"), []byte("print('missing SKILL.md')\n"), 0o600)

	entries := []ledger.Entry{
		deEntry(t, "experiment_started", Object{"deadline": time.Now().Add(time.Hour).Unix(), "experiment": Object{"id": "000088", "seconds": 600, "development_seconds": 600}}),
		deEntry(t, "split_locked", Object{"split": Object{"practice": []any{"p1"}, "exam": []any{"e1"}, "groups": Object{}}, "hash": strings.Repeat("1", 64)}),
		deEntry(t, "scenario", Object{"hash": strings.Repeat("2", 64), "path": filepath.Join(state, "frozen/scenario"), "config": Object{"models": Object{"solver": "s", "developer": "d"}, "limits": Object{}, "exam": Object{}, "split": Object{"practice": []any{"p1"}, "exam": []any{"e1"}}}}),
		deEntry(t, "harness_saved", Object{"version": "v0", "hash": v0Hash, "note": "v0", "created": "2026-12-25T00:00:00Z"}),
		deEntry(t, "evaluation_frozen", Object{"program": nil, "snapshot_hash": strings.Repeat("3", 64), "evaluation_id": "eid", "method_id": "mid"}),
		deEntry(t, "plan_accepted", Object{"plan_id": strings.Repeat("4", 64), "target": "deliver", "budget_change": Object{}, "inputs": Object{"limits": Object{"dev_budget": Object{}, "dev_seconds": 600, "run_seconds": 60}, "materials": []any{}, "material_files": []any{}}}),
		deEntry(t, "researcher_saved", r0Meta),
		deEntry(t, "harness_saved", Object{"version": "v1", "hash": v1Hash, "note": "v1", "created": "2026-12-25T00:01:00Z"}),
		deEntry(t, "run_finished", Object{"area": "dev", "pool": "dev", "task": "p1", "run": "r0001", "version": "v1", "condition_id": "c1", "harness_hash": v1Hash, "model_allowed": true, "shortened": false, "invalid": Object{"verdict": "valid"}, "score": 0.85, "run_result": Object{"seconds": 4.0, "exit_code": 0, "timed_out": false}}),
	}
	if _, err := ledger.Append(filepath.Join(state, "ledger"), entries); err != nil {
		t.Fatal(err)
	}
	runSeq := len(entries) - 1

	proposal := Object{
		"schema_version":     1,
		"unexpected_key":     "should_be_refused",
		"nominated_harness":  "v1",
		"researcher_change":  Object{"note": "sweep params first"},
		"skills": []any{
			Object{"path": "tools/analog-debug", "name": "analog-failure-diagnosis", "description": "compare waveforms", "dependencies": []any{"python3"}, "task_type": []any{"analog.amplifier"}, "evidence": []any{Object{"record": runSeq}}},
			Object{"path": "tools/bad-skill", "name": "bad-skill"},
			Object{"path": "../escape", "name": "escape-skill"},
		},
		"experience": []any{
			Object{
				"experience_type": "pitfall",
				"title":           "Miller cap starvation",
				"content":         "Tail current drops when Cc is oversized.",
				"trigger":         "phase margin < 45 deg",
				"error_signature": "PM_BELOW_SPEC",
				"resolution":      "Increase second-stage gm before raising Cc.",
				"task_type":       []any{"analog.amplifier"},
				"run_id":          "r0001",
				"evidence":        []any{Object{"record": runSeq, "kind": "run"}},
			},
			Object{
				"experience_type": "pitfall",
				"title":           "Missing resolution pitfall",
				"content":         "Should be refused because resolution is missing.",
				"error_signature": "ERR_ONLY",
			},
			Object{
				"experience_type": "note",
				"title":           "Bogus evidence seq",
				"content":         "Cites nonexistent ledger seq.",
				"evidence":        []any{Object{"record": 9999}},
			},
		},
		"negative_results": []any{
			Object{"hypothesis": "Optimize TT corner only", "outcome": "rejected", "reason": "SS corner regressed"},
		},
	}
	propRaw, _ := json.MarshalIndent(proposal, "", "  ")
	if err := os.WriteFile(filepath.Join(workspace, "proposal.json"), propRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	sess := &Session{State: state, Log: filepath.Join(state, "ledger")}
	out, err := sess.IngestProposal(workspace, "s0001", sessionDir)
	if err != nil {
		t.Fatal(err)
	}
	refused := out["refused"].([]Object)
	if len(refused) != 5 { // unexpected_key + bad-skill + escape-skill + missing-resolution + bogus-evidence
		t.Fatalf("expected 5 refused items, got %d: %#v", len(refused), refused)
	}
	// workspace/proposal.json consumed, sessions/s0001/proposal.json archived.
	if _, err := os.Stat(filepath.Join(workspace, "proposal.json")); !os.IsNotExist(err) {
		t.Fatalf("workspace/proposal.json should be removed after ingestion")
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "proposal.json")); err != nil {
		t.Fatalf("sessionDir/proposal.json should be archived: %v", err)
	}

	// Experience JSONL export preserves rich structured fields from proposal.
	expDest := filepath.Join(t.TempDir(), "exp-out")
	if _, err := ExportExperience(state, expDest, ""); err != nil {
		t.Fatal(err)
	}
	recBytes, err := os.ReadFile(filepath.Join(expDest, "records.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var memRec Object
	if err := json.Unmarshal(bytes.TrimSpace(recBytes), &memRec); err != nil {
		t.Fatal(err)
	}
	if memRec["experience_type"] != "pitfall" || memRec["error_signature"] != "PM_BELOW_SPEC" ||
		memRec["resolution"] == "" || memRec["run_id"] != "r0001" || memRec["confidence"] != float64(0.6) {
		t.Fatalf("structured fields missing from exported MemoryRecord: %#v", memRec)
	}

	// Researcher Package export for r1 includes parent=r0 and diff.
	resDest := filepath.Join(t.TempDir(), "res-r1")
	resRow, err := ExportResearcher(state, resDest, "r1")
	if err != nil || resRow["version"] != "r1" {
		t.Fatalf("ExportResearcher r1: %#v err=%v", resRow, err)
	}
	resManifest := readArchiveJSONTest(t, filepath.Join(resDest, "manifest.json"))
	if resManifest["kind"] != "researcher_package" || resManifest["parent"] != "r0" {
		t.Fatalf("bad researcher manifest: %#v", resManifest)
	}
	diffObj := resManifest["diff"].(Object)
	if len(diffObj["added"].([]any)) != 1 || len(diffObj["changed"].([]any)) != 1 {
		t.Fatalf("unexpected researcher diff: %#v", diffObj)
	}

	// Archive exports skills/, assets/skills/, proposals/summary.json, and sessions/s0001/proposal.json.
	archDest := filepath.Join(t.TempDir(), "arch-proposal")
	if _, err := Archive(state, archDest, false); err != nil {
		t.Fatal(err)
	}
	assertArchiveManifest(t, archDest)
	for _, rel := range []string{
		"skills/analog-failure-diagnosis/SKILL.md",
		"assets/skills/analog-failure-diagnosis.json",
		"proposals/summary.json",
		"sessions/s0001/proposal.json",
	} {
		if _, err := os.Stat(filepath.Join(archDest, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("missing %s in archive: %v", rel, err)
		}
	}

	// ListAssets sees researchers (r0, r1), experience (e0), and skills (analog-failure-diagnosis).
	assetsSummary, err := ListAssets("", state)
	if err != nil {
		t.Fatal(err)
	}
	if len(assetsSummary["researchers"].([]Object)) != 2 || len(assetsSummary["experience"].([]Object)) != 1 {
		t.Fatalf("unexpected ListAssets counts: %#v", assetsSummary)
	}
}
