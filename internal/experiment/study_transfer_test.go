package experiment

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
)

func studyTransferTestPlan(root string) *plan.Plan {
	p := &project.Project{Root: root}
	p.Tasks.Path = "tasks"
	p.Evaluation.Rule = "evaluation.toml"
	return &plan.Plan{Project: p, Inputs: Object{
		"harness":        "initial-harness",
		"scope":          Object{"sandbox": "local"},
		"material_files": []any{},
	}}
}

func studyTransferTestWrite(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func studyTransferTestEntry(t *testing.T, kind string, data Object) ledger.Entry {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return ledger.Entry{Kind: kind, Data: raw}
}

func studyTransferTestAppend(t *testing.T, dir string, entries ...ledger.Entry) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Append(dir, entries); err != nil {
		t.Fatal(err)
	}
}

func studyTransferTestRecord(t *testing.T, dir, kind, version string) string {
	t.Helper()
	var hash string
	if _, err := ledger.Read(dir, func(entry ledger.Record) error {
		if entry.Kind != kind {
			return nil
		}
		decoded, err := identity.Decode(entry.Data)
		if err != nil {
			return err
		}
		data, ok := decoded.(Object)
		if ok && data["version"] == version {
			hash = entry.Hash
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if hash == "" {
		t.Fatalf("missing %s record for %s", kind, version)
	}
	return hash
}

func studyTransferTestResearcher(t *testing.T, state, version string, files map[string]string, prepare func(string), record bool) (string, string) {
	t.Helper()
	dir := filepath.Join(state, "researcher/versions", version)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		studyTransferTestWrite(t, filepath.Join(dir, name), body, 0600)
	}
	if prepare != nil {
		prepare(dir)
	}
	hash, err := identity.Tree(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta := Object{"version": version, "hash": hash, "created": "2024-01-01T00:00:00+00:00", "note": ""}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	studyTransferTestWrite(t, dir+".json", string(raw), 0600)
	if record {
		studyTransferTestAppend(t, filepath.Join(state, "ledger"), studyTransferTestEntry(t, "researcher_saved", meta))
	}
	return dir, hash
}

func studyTransferTestWritable(t *testing.T, roots ...string) {
	t.Helper()
	t.Cleanup(func() {
		for _, root := range roots {
			_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
				if err == nil && entry.IsDir() {
					_ = os.Chmod(path, 0700)
				}
				return nil
			})
			_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
				if err == nil && !entry.IsDir() {
					_ = os.Chmod(path, 0600)
				}
				return nil
			})
		}
	})
}

func TestExperimentStudyTransferPriorAndExperienceInfo(t *testing.T) {
	projectRoot := filepath.Join(t.TempDir(), "project")
	root := filepath.Join(t.TempDir(), "study")
	p := studyTransferTestPlan(projectRoot)

	got, err := studyTransfer(p, root, "", "", Object{"compare_tool": "replay"})
	if err != nil || len(got) != 0 {
		t.Fatalf("compare_tool prior leaked: %#v, %v", got, err)
	}
	prior := Object{"experience": Object{"name": "experience", "hash": "prior-hash"}, "compare_tool": "replay"}
	got, err = studyTransfer(p, root, "", "", prior)
	if err != nil || len(got) != 1 || got["experience"].(Object)["hash"] != "prior-hash" {
		t.Fatalf("prior transfer not retained: %#v, %v", got, err)
	}
	if _, err := studyTransfer(p, root, projectRoot, projectRoot, nil); err == nil {
		t.Fatal("accepted both transfer inputs")
	}

	exp := filepath.Join(t.TempDir(), "reviewed")
	studyTransferTestWrite(t, filepath.Join(exp, "GUIDE.md"), "Compare traces.", 0644)
	info, err := studyTransfer(p, root, exp, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := info["experience"].(Object)
	if !ok || entry["name"] != "experience" || len(entry) != 2 {
		t.Fatalf("unexpected experience info: %#v", info)
	}
	hash, err := identity.Tree(exp)
	if err != nil {
		t.Fatal(err)
	}
	if entry["hash"] != hash {
		t.Fatalf("hash = %v, want %s", entry["hash"], hash)
	}
	if _, ok := entry["files"]; ok {
		t.Fatal("plain experience info should not carry a file inventory")
	}
	if _, err := identity.Digest(info); err != nil {
		t.Fatalf("transfer info is not digestible: %v", err)
	}

	duplicate := studyTransferTestPlan(projectRoot)
	duplicate.Inputs["harness"] = hash
	if _, err := studyTransfer(duplicate, root, exp, "", nil); err == nil {
		t.Fatal("accepted experience duplicating the initial solver")
	}
	duplicate = studyTransferTestPlan(projectRoot)
	duplicate.Inputs["material_files"] = []any{Object{"name": "m", "hash": hash}}
	if _, err := studyTransfer(duplicate, root, exp, "", nil); err == nil {
		t.Fatal("accepted experience duplicating a shared material")
	}
}

func TestExperimentStudyTransferDisjointSources(t *testing.T) {
	root := filepath.Join(t.TempDir(), "study")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	projectRoot := filepath.Join(t.TempDir(), "project")
	p := studyTransferTestPlan(projectRoot)
	p.Project.Materials.Paths = []string{"notes/material"}
	for _, path := range []string{
		root,
		filepath.Join(root, "inside"),
		filepath.Dir(root),
		filepath.Join(projectRoot, "private", "samples"),
		filepath.Join(projectRoot, "tasks", "case"),
		filepath.Join(projectRoot, "notes", "material", "sub"),
	} {
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		studyTransferTestWrite(t, filepath.Join(path, "GUIDE.md"), "private data", 0600)
		if _, err := studyTransfer(p, root, path, "", nil); err == nil {
			t.Fatalf("accepted transfer overlapping %s", path)
		}
	}

	file := filepath.Join(t.TempDir(), "file.txt")
	studyTransferTestWrite(t, file, "not a folder", 0600)
	if _, err := studyTransfer(p, root, file, "", nil); err == nil {
		t.Fatal("accepted a file as experience")
	}

	exp := filepath.Join(t.TempDir(), "reviewed")
	studyTransferTestWrite(t, filepath.Join(exp, "GUIDE.md"), "ok", 0600)
	if err := os.Symlink(filepath.Join(projectRoot, "private"), filepath.Join(exp, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := studyTransfer(p, root, exp, "", nil); err == nil {
		t.Fatal("accepted an experience containing a link")
	}

	plain := filepath.Join(t.TempDir(), "plain")
	studyTransferTestWrite(t, filepath.Join(plain, "GUIDE.md"), "ok", 0600)
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(plain, alias); err != nil {
		t.Fatal(err)
	}
	if _, err := studyTransfer(p, root, alias, "", nil); err == nil {
		t.Fatal("accepted a linked experience path")
	}
}

func TestExperimentStudyTransferRecordedExperience(t *testing.T) {
	state := expState(t)
	meta := expSaved(t, state, "e0", map[string]string{"GUIDE.md": "recorded experience"})
	source := filepath.Join(state, "knowledge", "versions", "e0")
	p := studyTransferTestPlan(filepath.Join(t.TempDir(), "project"))
	root := filepath.Join(t.TempDir(), "study")

	info, err := studyTransfer(p, root, source, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	entry := info["experience"].(Object)
	if entry["name"] != "experience" || entry["version"] != "e0" || entry["hash"] != meta["hash"] {
		t.Fatalf("recorded experience info: %#v", entry)
	}
	if entry["record"] != studyTransferTestRecord(t, filepath.Join(state, "ledger"), "experience_saved", "e0") {
		t.Fatalf("record mismatch: %#v", entry)
	}
	if _, err := identity.Digest(info); err != nil {
		t.Fatalf("recorded experience info is not digestible: %v", err)
	}

	expSnapshot(t, state, "e1", map[string]string{"GUIDE.md": "unrecorded"}, nil)
	if _, err := studyTransfer(p, root, filepath.Join(state, "knowledge", "versions", "e1"), "", nil); err == nil {
		t.Fatal("accepted unrecorded experience snapshot")
	}
	studyTransferTestWrite(t, filepath.Join(state, "knowledge", "versions", "draft", "GUIDE.md"), "bad name", 0600)
	if _, err := studyTransfer(p, root, filepath.Join(state, "knowledge", "versions", "draft"), "", nil); err == nil {
		t.Fatal("accepted a non-version directory under knowledge/versions")
	}
	if err := os.WriteFile(filepath.Join(source, "GUIDE.md"), []byte("tampered"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := studyTransfer(p, root, source, "", nil); err == nil {
		t.Fatal("accepted a tampered recorded snapshot")
	}
}

func TestExperimentStudyTransferResearcherSnapshot(t *testing.T) {
	state := expState(t)
	dir, hash := studyTransferTestResearcher(t, state, "r1", map[string]string{"GUIDE.md": "reviewed guide"}, nil, true)
	p := studyTransferTestPlan(filepath.Join(t.TempDir(), "project"))
	root := filepath.Join(t.TempDir(), "study")

	info, err := studyTransfer(p, root, "", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry := info["researcher"].(Object)
	if entry["version"] != "r1" || entry["hash"] != hash {
		t.Fatalf("researcher info: %#v", entry)
	}
	if entry["record"] != studyTransferTestRecord(t, filepath.Join(state, "ledger"), "researcher_saved", "r1") {
		t.Fatalf("record mismatch: %#v", entry)
	}
	files, ok := entry["files"].([]any)
	if !ok || len(files) != 1 {
		t.Fatalf("files must be a JSON list: %#v", entry["files"])
	}
	if _, ok := entry["files"].([]Object); ok {
		t.Fatal("returned []Object in transfer info")
	}
	file := files[0].(Object)
	if file["path"] != "GUIDE.md" || file["executable"] != false {
		t.Fatalf("unexpected researcher file: %#v", file)
	}
	if _, err := identity.Digest(info); err != nil {
		t.Fatalf("researcher info is not digestible: %v", err)
	}

	r0, _ := studyTransferTestResearcher(t, state, "r0", map[string]string{"GUIDE.md": "x"}, nil, true)
	if _, err := studyTransfer(p, root, "", r0, nil); err == nil {
		t.Fatal("accepted r0 researcher snapshot")
	}
	extra, _ := studyTransferTestResearcher(t, state, "r2", map[string]string{"GUIDE.md": "x", "tools/run.sh": "echo ok"}, nil, true)
	if _, err := studyTransfer(p, root, "", extra, nil); err == nil {
		t.Fatal("accepted local researcher with extra files")
	}
	executable, _ := studyTransferTestResearcher(t, state, "r3", map[string]string{"GUIDE.md": "x"}, func(dir string) {
		if err := os.Chmod(filepath.Join(dir, "GUIDE.md"), 0700); err != nil {
			t.Fatal(err)
		}
	}, true)
	if _, err := studyTransfer(p, root, "", executable, nil); err == nil {
		t.Fatal("accepted executable researcher GUIDE.md")
	}
	unrecorded, _ := studyTransferTestResearcher(t, state, "r4", map[string]string{"GUIDE.md": "x"}, nil, false)
	if _, err := studyTransfer(p, root, "", unrecorded, nil); err == nil {
		t.Fatal("accepted unrecorded researcher snapshot")
	}
	if _, err := studyTransfer(p, root, "", filepath.Join(dir, "GUIDE.md"), nil); err == nil {
		t.Fatal("accepted a researcher file instead of a snapshot folder")
	}

	duplicate := studyTransferTestPlan(filepath.Join(t.TempDir(), "project"))
	duplicate.Inputs["harness"] = hash
	if _, err := studyTransfer(duplicate, root, "", dir, nil); err == nil {
		t.Fatal("accepted researcher duplicating the initial solver")
	}

	other := expState(t)
	otherDir, _ := studyTransferTestResearcher(t, other, "r1", map[string]string{"GUIDE.md": "x"}, nil, true)
	lock := filepath.Join(other, "ledger", "lock")
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	if _, err := studyTransfer(p, root, "", otherDir, nil); err == nil {
		t.Fatal("accepted researcher without a readable history lock")
	}
	if _, err := os.Lstat(lock); !os.IsNotExist(err) {
		t.Fatalf("studyTransfer recreated the source lock: %v", err)
	}
}

func TestExperimentStudyTransferFreezeAndVerify(t *testing.T) {
	base := t.TempDir()
	exp := filepath.Join(base, "reviewed")
	studyTransferTestWrite(t, filepath.Join(exp, "GUIDE.md"), "frozen guide", 0644)
	studyTransferTestWrite(t, filepath.Join(exp, "script.sh"), "#!/bin/sh\n", 0700)
	root := filepath.Join(base, "study")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	studyTransferTestWritable(t, root)
	p := studyTransferTestPlan(filepath.Join(base, "project"))
	info, err := studyTransfer(p, root, exp, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	reg := Object{"experience": info["experience"]}

	if err := freezeTransfer(root, exp, "", reg); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || entries[0].Name() != "experience" {
		t.Fatalf("unexpected study root after freeze: %v, %v", entries, err)
	}
	if err := verifyTransfer(root, reg); err != nil {
		t.Fatal(err)
	}
	frozen := filepath.Join(root, "experience")
	gotHash, err := identity.Tree(frozen)
	if err != nil {
		t.Fatal(err)
	}
	if gotHash != info["experience"].(Object)["hash"] {
		t.Fatalf("frozen hash = %s", gotHash)
	}
	guide, err := os.Lstat(filepath.Join(frozen, "GUIDE.md"))
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.Lstat(filepath.Join(frozen, "script.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if guide.Mode().Perm()&0222 != 0 || script.Mode().Perm()&0222 != 0 {
		t.Fatalf("frozen copy remains writable: %v %v", guide.Mode(), script.Mode())
	}
	if script.Mode().Perm()&0111 == 0 {
		t.Fatalf("frozen copy lost executable bit: %v", script.Mode())
	}
	if err := freezeTransfer(root, exp, "", reg); err == nil {
		t.Fatal("overwrote an existing frozen snapshot")
	}
	if err := os.Chmod(filepath.Join(frozen, "GUIDE.md"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(frozen, "GUIDE.md"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := verifyTransfer(root, reg); err == nil {
		t.Fatal("accepted changed frozen experience")
	}

	emptyRoot := filepath.Join(base, "empty")
	if err := os.MkdirAll(emptyRoot, 0700); err != nil {
		t.Fatal(err)
	}
	if err := freezeTransfer(emptyRoot, "", "", Object{}); err != nil {
		t.Fatal(err)
	}
	if err := verifyTransfer(emptyRoot, Object{}); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(emptyRoot); err != nil || len(entries) != 0 {
		t.Fatalf("empty transfer registration wrote files: %v, %v", entries, err)
	}
	if err := verifyTransfer(root, Object{"experience": reg["experience"], "researcher": Object{"hash": "x"}}); err == nil {
		t.Fatal("accepted multiple registered transfer inputs")
	}
}

func TestExperimentStudyTransferFreezeRefusesChanges(t *testing.T) {
	base := t.TempDir()
	exp := filepath.Join(base, "reviewed")
	studyTransferTestWrite(t, filepath.Join(exp, "GUIDE.md"), "first", 0600)
	root := filepath.Join(base, "study")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	studyTransferTestWritable(t, root)
	p := studyTransferTestPlan(filepath.Join(base, "project"))
	info, err := studyTransfer(p, root, exp, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	reg := Object{"experience": info["experience"]}
	if err := os.WriteFile(filepath.Join(exp, "GUIDE.md"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := freezeTransfer(root, exp, "", reg); err == nil {
		t.Fatal("froze a changed source")
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("failed freeze left staging entries: %v, %v", entries, err)
	}

	state := expState(t)
	dir, _ := studyTransferTestResearcher(t, state, "r1", map[string]string{"GUIDE.md": "researcher guide"}, nil, true)
	p = studyTransferTestPlan(filepath.Join(base, "project2"))
	root = filepath.Join(base, "study2")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	studyTransferTestWritable(t, root)
	info, err = studyTransfer(p, root, "", dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	reg = Object{"researcher": info["researcher"]}
	if err := freezeTransfer(root, "", dir, reg); err != nil {
		t.Fatal(err)
	}
	frozen := filepath.Join(root, "initial-researcher")
	if err := verifyTransfer(root, reg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(frozen, "GUIDE.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(frozen, 0700); err != nil {
		t.Fatal(err)
	}
	studyTransferTestWrite(t, filepath.Join(frozen, "extra.txt"), "changed", 0600)
	if err := verifyTransfer(root, reg); err == nil {
		t.Fatal("accepted changed frozen researcher")
	}
}
