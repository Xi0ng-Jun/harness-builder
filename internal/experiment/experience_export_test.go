package experiment

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

type exportFixture struct {
	root     string
	state    string
	metas    map[string]Object
	seqs     map[string]int
	expID    string
	project  string
	guide0   string
	note1    string
	created0 string
	created1 string
}

func newExportFixture(t *testing.T) *exportFixture {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "project.toml"), []byte("name = \"demo-project\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, ".hb", "experiments", "000001", "state")
	if err := os.MkdirAll(filepath.Join(state, "ledger"), 0700); err != nil {
		t.Fatal(err)
	}
	f := &exportFixture{
		root: root, state: state, metas: map[string]Object{}, seqs: map[string]int{},
		expID: "000001", project: "demo-project",
		guide0:   "# Observation\n\nAlways lock inputs before editing.\n\n## Scope\n\nsmall projects\n\n## Recheck when\n\nschema changes\n",
		note1:    "Use a dry run first.\nSecond line",
		created0: "2024-01-01T00:00:00+00:00",
		created1: "2024-02-02T00:00:00+00:00",
	}
	expAppend(t, state, expEntry(t, "experiment_started", Object{
		"plan_id":    "plan-demo",
		"experiment": Object{"id": "000001", "seconds": 3600, "development_seconds": 3600},
		"deadline":   253402300799,
	}))
	seq := 1
	meta0 := exportSnapshot(t, state, "e0", map[string]string{"GUIDE.md": f.guide0}, Object{
		"created": f.created0,
		"note":    "",
	})
	f.metas["e0"], f.seqs["e0"] = meta0, seq
	expAppend(t, state, expEntry(t, "experience_saved", meta0))
	seq++
	meta1 := exportSnapshot(t, state, "e1", map[string]string{"GUIDE.md": "ignored because the metadata note exists"}, Object{
		"created":         f.created1,
		"note":            f.note1,
		"experience_type": "pitfall",
	})
	f.metas["e1"], f.seqs["e1"] = meta1, seq
	expAppend(t, state, expEntry(t, "experience_saved", meta1))
	seq++
	expAppend(t, state, expEntry(t, "experience_cited", Object{"version": "e0", "hash": meta0["hash"], "sources": []any{"r1"}}))
	return f
}

func exportSnapshot(t *testing.T, state, version string, files map[string]string, meta Object) Object {
	t.Helper()
	base := filepath.Join(state, "knowledge", "versions")
	dir := filepath.Join(base, version)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	hash, err := identity.Tree(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta["version"], meta["hash"] = version, hash
	if _, ok := meta["created"]; !ok {
		meta["created"] = "2024-01-01T00:00:00+00:00"
	}
	if _, ok := meta["note"]; !ok {
		meta["note"] = ""
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, version+".json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	return meta
}

func readExportRecords(t *testing.T, path string) ([]Object, []byte) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) == 0 {
		return []Object{}, raw
	}
	if !strings.HasSuffix(string(raw), "\n") {
		t.Fatalf("records.jsonl does not end with newline")
	}
	lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	records := make([]Object, 0, len(lines))
	for _, line := range lines {
		var record Object
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("invalid records.jsonl line %q: %v", line, err)
		}
		records = append(records, record)
	}
	return records, raw
}

func TestExperienceExportRecordsAndManifest(t *testing.T) {
	f := newExportFixture(t)
	dest := filepath.Join(t.TempDir(), "experience-export")
	result, err := ExportExperience(f.state, dest, "")
	expOK(t, err)

	records, raw := readExportRecords(t, filepath.Join(dest, "records.jsonl"))
	if len(records) != 2 {
		t.Fatalf("got %d records: %#v", len(records), records)
	}
	r0, r1 := records[0], records[1]
	if r0["record_id"] != "hb-000001-e0" || r1["record_id"] != "hb-000001-e1" {
		t.Fatalf("bad record ids: %#v %#v", r0["record_id"], r1["record_id"])
	}
	if r0["project"] != "demo-project" || r1["project"] != "demo-project" {
		t.Fatalf("bad projects: %#v %#v", r0["project"], r1["project"])
	}
	if r0["experience_type"] != "note" || r1["experience_type"] != "pitfall" {
		t.Fatalf("bad types: %#v %#v", r0["experience_type"], r1["experience_type"])
	}
	if r0["title"] != "Always lock inputs before editing." {
		t.Fatalf("bad title: %#v", r0["title"])
	}
	if r0["content"] != f.guide0 {
		t.Fatalf("bad content: %q", r0["content"])
	}
	if r1["title"] != "Use a dry run first." || r1["content"] != f.note1 {
		t.Fatalf("bad note mapping: %#v %#v", r1["title"], r1["content"])
	}
	if r0["created_at"] != f.created0 || r1["created_at"] != f.created1 {
		t.Fatalf("bad created_at: %#v %#v", r0["created_at"], r1["created_at"])
	}
	for _, key := range []string{"trigger", "steps", "error_signature", "resolution", "task_type", "granularity", "run_id"} {
		if _, ok := r0[key]; ok {
			t.Fatalf("unexpected optional field %s", key)
		}
	}
	for i, record := range records {
		version := []string{"e0", "e1"}[i]
		tags, ok := record["tags"].([]any)
		if !ok || len(tags) != 0 {
			t.Fatalf("tags must be an empty array: %#v", record["tags"])
		}
		evidence, ok := record["evidence"].([]any)
		if !ok || len(evidence) != 1 {
			t.Fatalf("bad evidence: %#v", record["evidence"])
		}
		e, ok := evidence[0].(map[string]any)
		if !ok || e["experiment"] != "000001" || e["record"] != float64(f.seqs[version]) || e["hash"] != "sha256:"+f.metas[version]["hash"].(string) {
			t.Fatalf("bad evidence entry: %#v", evidence[0])
		}
		if record["confidence"] != 0.5 || record["verified"] != false || record["source_experiment"] != "000001" {
			t.Fatalf("bad confidence/verified/source: %#v", record)
		}
	}

	var manifest Object
	manifestRaw, err := os.ReadFile(filepath.Join(dest, "manifest.json"))
	expOK(t, err)
	expOK(t, json.Unmarshal(manifestRaw, &manifest))
	sum := sha256.Sum256(raw)
	if manifest["schema_version"] != float64(1) || manifest["kind"] != "experience_export" ||
		manifest["experiment"] != "000001" || manifest["version"] != "all" ||
		manifest["records"] != float64(2) || manifest["records_sha256"] != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Fatalf("bad manifest: %#v", manifest)
	}
	created, err := time.Parse(time.RFC3339, manifest["created"].(string))
	if err != nil || created.Location() != time.UTC {
		t.Fatalf("bad manifest created: %#v (%v)", manifest["created"], err)
	}

	if result["schema_version"] != 1 || result["stage"] != "experience_export" || result["ready"] != true ||
		result["next_action"] == "" || result["export"] != dest || result["manifest"] != filepath.Join(dest, "manifest.json") ||
		result["records"] != 2 || result["version"] != "all" {
		t.Fatalf("bad envelope: %#v", result)
	}
	if issues, ok := result["issues"].([]any); !ok || len(issues) != 0 {
		t.Fatalf("bad issues: %#v", result["issues"])
	}

	existing := t.TempDir()
	if _, err := ExportExperience(f.state, existing, ""); err != nil {
		t.Fatalf("existing empty destination refused: %v", err)
	}
	if _, err := os.Stat(filepath.Join(existing, "records.jsonl")); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(t.TempDir(), "one", "two", "three")
	if _, err := ExportExperience(f.state, nested, "e0"); err != nil {
		t.Fatalf("nested destination failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(nested, "manifest.json")); err != nil {
		t.Fatal(err)
	}

	pure, err := ExperienceRecords(f.state)
	expOK(t, err)
	if len(pure) != 2 {
		t.Fatalf("ExperienceRecords returned %d", len(pure))
	}
	for i := range pure {
		if string(expRaw(t, pure[i])) != string(expRaw(t, records[i])) {
			t.Fatalf("ExperienceRecords differs at %d: %s != %s", i, expRaw(t, pure[i]), expRaw(t, records[i]))
		}
	}
}

func TestExperienceExportVersionSelection(t *testing.T) {
	f := newExportFixture(t)
	dest := filepath.Join(t.TempDir(), "one")
	result, err := ExportExperience(f.state, dest, "e1")
	expOK(t, err)
	records, _ := readExportRecords(t, filepath.Join(dest, "records.jsonl"))
	if len(records) != 1 || records[0]["record_id"] != "hb-000001-e1" {
		t.Fatalf("bad filtered records: %#v", records)
	}
	var manifest Object
	raw, err := os.ReadFile(filepath.Join(dest, "manifest.json"))
	expOK(t, err)
	expOK(t, json.Unmarshal(raw, &manifest))
	if manifest["version"] != "e1" || manifest["records"] != float64(1) || result["version"] != "e1" {
		t.Fatalf("bad filtered manifest/envelope: %#v %#v", manifest, result)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err := ExportExperience(f.state, missing, "e9"); err == nil {
		t.Fatal("exported unknown version")
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Fatal("unknown version left output")
	}
	if _, err := ExportExperience(f.state, missing, "bad"); err == nil {
		t.Fatal("accepted invalid version")
	}
}

func TestExperienceExportRefusesDestination(t *testing.T) {
	f := newExportFixture(t)
	nonempty := t.TempDir()
	expOK(t, os.WriteFile(filepath.Join(nonempty, "keep.txt"), []byte("keep"), 0600))
	if _, err := ExportExperience(f.state, nonempty, ""); err == nil || !strings.Contains(err.Error(), "empty or new") {
		t.Fatalf("accepted non-empty destination: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(nonempty, "keep.txt")); err != nil || string(raw) != "keep" {
		t.Fatalf("non-empty destination modified: %q %v", raw, err)
	}
	if _, err := os.Lstat(filepath.Join(nonempty, "manifest.json")); !os.IsNotExist(err) {
		t.Fatal("wrote into non-empty destination")
	}
	fileDest := filepath.Join(t.TempDir(), "file")
	expOK(t, os.WriteFile(fileDest, []byte("x"), 0600))
	if _, err := ExportExperience(f.state, fileDest, ""); err == nil {
		t.Fatal("accepted file destination")
	}
	linkDest := filepath.Join(t.TempDir(), "link")
	expOK(t, os.Symlink(t.TempDir(), linkDest))
	if _, err := ExportExperience(f.state, linkDest, ""); err == nil {
		t.Fatal("accepted linked destination")
	}
	insideState := filepath.Join(f.state, "export")
	if _, err := ExportExperience(f.state, insideState, ""); err == nil {
		t.Fatal("accepted destination inside state")
	}
	if _, err := os.Lstat(insideState); !os.IsNotExist(err) {
		t.Fatal("created destination inside state")
	}
	if _, err := ExportExperience(f.state, f.root, ""); err == nil {
		t.Fatal("accepted destination containing state")
	}
}

func TestExperienceExportEmptyState(t *testing.T) {
	state := t.TempDir()
	dest := filepath.Join(t.TempDir(), "empty")
	result, err := ExportExperience(state, dest, "")
	expOK(t, err)
	raw, err := os.ReadFile(filepath.Join(dest, "records.jsonl"))
	expOK(t, err)
	if len(raw) != 0 {
		t.Fatalf("expected empty records.jsonl, got %q", raw)
	}
	var manifest Object
	manifestRaw, err := os.ReadFile(filepath.Join(dest, "manifest.json"))
	expOK(t, err)
	expOK(t, json.Unmarshal(manifestRaw, &manifest))
	empty := sha256.Sum256(nil)
	if manifest["records"] != float64(0) || manifest["records_sha256"] != "sha256:"+hex.EncodeToString(empty[:]) || manifest["version"] != "all" {
		t.Fatalf("bad empty manifest: %#v", manifest)
	}
	if result["ready"] != true || result["records"] != 0 {
		t.Fatalf("bad empty envelope: %#v", result)
	}
	records, err := ExperienceRecords(state)
	expOK(t, err)
	if len(records) != 0 {
		t.Fatalf("expected no records: %#v", records)
	}
}

func TestExperienceExportReadOnlyStateAndNoPartialOutput(t *testing.T) {
	f := newExportFixture(t)
	before := exportTree(t, f.state)
	log := filepath.Join(f.state, "ledger")
	for _, name := range []string{"ledger.jsonl", "head.json", "lock"} {
		expOK(t, os.Chmod(filepath.Join(log, name), 0400))
	}
	expOK(t, os.Chmod(log, 0500))
	restore := func() {
		_ = os.Chmod(log, 0700)
		for _, name := range []string{"ledger.jsonl", "head.json", "lock"} {
			_ = os.Chmod(filepath.Join(log, name), 0600)
		}
	}
	defer restore()
	dest := filepath.Join(t.TempDir(), "readonly")
	if _, err := ExportExperience(f.state, dest, ""); err != nil {
		restore()
		t.Fatal(err)
	}
	restore()
	after := exportTree(t, f.state)
	if !sameExportTree(before, after) {
		t.Fatalf("export modified state:\nbefore=%v\nafter=%v", before, after)
	}

	tampered := newExportFixture(t)
	expOK(t, os.WriteFile(filepath.Join(tampered.state, "knowledge", "versions", "e0", "GUIDE.md"), []byte("changed"), 0600))
	missing := filepath.Join(t.TempDir(), "parent", "out")
	if _, err := ExportExperience(tampered.state, missing, ""); err == nil {
		t.Fatal("exported tampered snapshot")
	}
	if _, err := os.Lstat(missing); !os.IsNotExist(err) {
		t.Fatal("tampered export left output")
	}
	if _, err := os.Lstat(filepath.Dir(missing)); !os.IsNotExist(err) {
		t.Fatal("failed export created parent directories")
	}
	existing := t.TempDir()
	if _, err := ExportExperience(tampered.state, existing, ""); err == nil {
		t.Fatal("exported tampered snapshot to existing dir")
	}
	entries, err := os.ReadDir(existing)
	expOK(t, err)
	if len(entries) != 0 {
		t.Fatalf("failed export left partial files: %v", entries)
	}

	linked := newExportFixture(t)
	snapshot := filepath.Join(linked.state, "knowledge", "versions", "e0")
	expOK(t, os.Rename(filepath.Join(snapshot, "GUIDE.md"), filepath.Join(snapshot, "real.md")))
	expOK(t, os.Symlink("real.md", filepath.Join(snapshot, "GUIDE.md")))
	if _, err := ExportExperience(linked.state, filepath.Join(t.TempDir(), "linked"), ""); err == nil {
		t.Fatal("exported snapshot containing a link")
	}
}

func TestExperienceExportContentRules(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, "state")
	expOK(t, os.MkdirAll(filepath.Join(state, "ledger"), 0700))
	meta0 := exportSnapshot(t, state, "e0", map[string]string{"a.txt": "alpha", "b.txt": "beta", "blob.bin": "\x00\x01"}, Object{"note": ""})
	expAppend(t, state, expEntry(t, "experience_saved", meta0))
	long := strings.Repeat("é", 9000)
	meta1 := exportSnapshot(t, state, "e1", map[string]string{"GUIDE.md": long}, Object{"note": ""})
	expAppend(t, state, expEntry(t, "experience_saved", meta1))
	meta2 := exportSnapshot(t, state, "e2", map[string]string{"GUIDE.md": "# Observation\n\n" + strings.Repeat("t", 200) + "\n\n## Scope\n\nx"}, Object{"note": "", "project": "metadata-project"})
	expAppend(t, state, expEntry(t, "experience_saved", meta2))

	dest := filepath.Join(t.TempDir(), "rules")
	if _, err := ExportExperience(state, dest, ""); err != nil {
		t.Fatal(err)
	}
	records, _ := readExportRecords(t, filepath.Join(dest, "records.jsonl"))
	if len(records) != 3 {
		t.Fatalf("got %d records", len(records))
	}
	if records[0]["content"] != "alpha\n\nbeta" || records[0]["title"] != "alpha" {
		t.Fatalf("bad concatenation: %#v", records[0])
	}
	content := records[1]["content"].(string)
	title := records[1]["title"].(string)
	if len([]rune(content)) != 8000 || len([]rune(title)) != 120 {
		t.Fatalf("bad rune caps: content=%d title=%d", len([]rune(content)), len([]rune(title)))
	}
	if records[2]["title"] != strings.Repeat("t", 120) || records[2]["project"] != "metadata-project" {
		t.Fatalf("bad title/project override: %#v", records[2])
	}
}

func exportTree(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			tree[rel] = "d:" + info.Mode().String()
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		tree[rel] = info.Mode().String() + ":" + hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func sameExportTree(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		if b[key] != value {
			return false
		}
	}
	return true
}

func writeExportFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func ledgerEventForKind(t *testing.T, state, kind string) (int, string) {
	t.Helper()
	seq, hash := -1, ""
	_, err := ledger.Read(filepath.Join(state, "ledger"), func(e ledger.Record) error {
		if e.Kind == kind {
			seq, hash = e.Seq, e.Hash
		}
		return nil
	})
	expOK(t, err)
	if seq < 0 {
		t.Fatalf("missing ledger event %s", kind)
	}
	return seq, hash
}

func addDeliveredFixture(t *testing.T, f *exportFixture) (int, string, int, string) {
	t.Helper()
	writeExportFile(t, filepath.Join(f.state, "frozen", "scenario", "scenario.json"),
		`{"tasks":[{"id":"task_alpha"},{"id":"task_beta_long"}],"split":{"practice":["split_task_1"],"exam":[]}}`)
	writeExportFile(t, filepath.Join(f.state, "split.lock.json"),
		`{"hash":"lock-hash","split":{"practice":["split_task_1"],"exam":["exam_task_9"],"groups":{}}}`)
	writeExportFile(t, filepath.Join(f.state, "frozen", "practice", "practice_dir_task", "task.toml"), "x")

	writeExportFile(t, filepath.Join(f.state, "workspace", "experience", "00-dup.md"), f.guide0)
	writeExportFile(t, filepath.Join(f.state, "workspace", "experience", "01-empty.txt"), "  \n\t\n")
	writeExportFile(t, filepath.Join(f.state, "workspace", "experience", "02-note.md"),
		"# Notes\n\nFor task_alpha use sk-abcdefghijklmnop1234 and task_beta_long.\n")
	writeExportFile(t, filepath.Join(f.state, "workspace", "experience", "03-skip.json"), `{"a":1}`)
	writeExportFile(t, filepath.Join(f.state, "workspace", "real-target.md"), "linked body\n")
	expOK(t, os.Symlink(filepath.Join(f.state, "workspace", "real-target.md"), filepath.Join(f.state, "workspace", "experience", "04-link.md")))

	writeExportFile(t, filepath.Join(f.state, "researcher", "versions", "r0", "GUIDE.md"), "stock guide\n")
	writeExportFile(t, filepath.Join(f.state, "researcher", "versions", "r1", "GUIDE.md"),
		"# Researcher\n\nHandle split_task_1 carefully.\n")
	writeExportFile(t, filepath.Join(f.state, "harness", "versions", "v0", "MANIFEST.md"), "stock manifest\n")
	writeExportFile(t, filepath.Join(f.state, "harness", "versions", "v1", "MANIFEST.md"),
		"# Manifest\n\nBuilt for exam_task_9.\n")

	expAppend(t, f.state,
		expEntry(t, "researcher_saved", Object{"version": "r0", "hash": strings.Repeat("1", 64), "created": "2025-01-01T00:00:00+00:00"}),
		expEntry(t, "researcher_saved", Object{"version": "r1", "hash": strings.Repeat("2", 64), "created": "2025-01-02T00:00:00+00:00"}),
		expEntry(t, "harness_saved", Object{"version": "v1", "hash": strings.Repeat("3", 64), "created": "2025-01-03T00:00:00+00:00"}),
		expEntry(t, "delivery_designated", Object{"version": "v1", "hash": strings.Repeat("3", 64)}),
	)
	rSeq, rHash := ledgerEventForKind(t, f.state, "researcher_saved")
	dSeq, dHash := ledgerEventForKind(t, f.state, "delivery_designated")
	return rSeq, rHash, dSeq, dHash
}

func TestExperienceExportIncludeDelivered(t *testing.T) {
	f := newExportFixture(t)
	rSeq, rHash, dSeq, dHash := addDeliveredFixture(t, f)

	defaultDest := filepath.Join(t.TempDir(), "default")
	if _, err := ExportExperience(f.state, defaultDest, ""); err != nil {
		t.Fatal(err)
	}
	defaultRecords, _ := readExportRecords(t, filepath.Join(defaultDest, "records.jsonl"))
	if len(defaultRecords) != 2 {
		t.Fatalf("default export changed: %d records: %#v", len(defaultRecords), defaultRecords)
	}
	for _, record := range defaultRecords {
		if id := record["record_id"].(string); id != "hb-000001-e0" && id != "hb-000001-e1" {
			t.Fatalf("default export included delivered record: %#v", record)
		}
	}

	dest := filepath.Join(t.TempDir(), "included")
	result, err := ExportExperienceWithOptions(f.state, dest, ExportExperienceOptions{IncludeDelivered: true})
	expOK(t, err)
	records, raw := readExportRecords(t, filepath.Join(dest, "records.jsonl"))
	if len(records) != 5 {
		t.Fatalf("got %d records: %#v", len(records), records)
	}
	if result["records"] != 5 {
		t.Fatalf("bad envelope records: %#v", result)
	}
	for _, forbidden := range []string{"task_alpha", "task_beta_long", "split_task_1", "exam_task_9", "practice_dir_task", "sk-abcdefghijklmnop1234", "stock guide", "stock manifest"} {
		if strings.Contains(string(raw), forbidden) {
			t.Fatalf("records leaked %q: %s", forbidden, raw)
		}
	}

	ws := records[2]
	if ws["record_id"] != "hb-000001-workspace-01" || ws["experience_type"] != "note" ||
		ws["project"] != "demo-project" || ws["confidence"] != 0.5 || ws["verified"] != false ||
		ws["source_experiment"] != "000001" {
		t.Fatalf("bad workspace record: %#v", ws)
	}
	if tags, ok := ws["tags"].([]any); !ok || len(tags) != 1 || tags[0] != "workspace-experience" {
		t.Fatalf("bad workspace tags: %#v", ws["tags"])
	}
	wsContent := ws["content"].(string)
	if !strings.Contains(wsContent, "For <task> use [REDACTED] and <task>.") || ws["title"] != "# Notes" {
		t.Fatalf("bad workspace content/title: %#v %q", ws["title"], wsContent)
	}
	wsFile, err := os.ReadFile(filepath.Join(f.state, "workspace", "experience", "02-note.md"))
	expOK(t, err)
	wsSum := sha256.Sum256(wsFile)
	wsEvidence := ws["evidence"].([]any)[0].(map[string]any)
	if wsEvidence["experiment"] != "000001" || wsEvidence["record"] != float64(0) ||
		wsEvidence["hash"] != "sha256:"+hex.EncodeToString(wsSum[:]) {
		t.Fatalf("bad workspace evidence: %#v", wsEvidence)
	}

	res := records[3]
	if res["record_id"] != "hb-000001-researcher-r1" || res["created_at"] != "2025-01-02T00:00:00+00:00" {
		t.Fatalf("bad researcher record: %#v", res)
	}
	if tags, ok := res["tags"].([]any); !ok || len(tags) != 2 || tags[0] != "researcher-guide" || tags[1] != "r1" {
		t.Fatalf("bad researcher tags: %#v", res["tags"])
	}
	if !strings.Contains(res["content"].(string), "Handle <task> carefully.") {
		t.Fatalf("bad researcher content: %q", res["content"])
	}
	resEvidence := res["evidence"].([]any)[0].(map[string]any)
	if resEvidence["record"] != float64(rSeq) || resEvidence["hash"] != "sha256:"+rHash {
		t.Fatalf("bad researcher evidence: %#v (want seq=%d hash=%s)", resEvidence, rSeq, rHash)
	}

	del := records[4]
	if del["record_id"] != "hb-000001-delivered-v1" || del["created_at"] != "2025-01-03T00:00:00+00:00" {
		t.Fatalf("bad delivered record: %#v", del)
	}
	if tags, ok := del["tags"].([]any); !ok || len(tags) != 2 || tags[0] != "delivered-manifest" || tags[1] != "v1" {
		t.Fatalf("bad delivered tags: %#v", del["tags"])
	}
	if !strings.Contains(del["content"].(string), "Built for <task>.") {
		t.Fatalf("bad delivered content: %q", del["content"])
	}
	delEvidence := del["evidence"].([]any)[0].(map[string]any)
	if delEvidence["record"] != float64(dSeq) || delEvidence["hash"] != "sha256:"+dHash {
		t.Fatalf("bad delivered evidence: %#v (want seq=%d hash=%s)", delEvidence, dSeq, dHash)
	}
}

func TestExperienceExportIncludeDeliveredSkipsV0AndUsesFallback(t *testing.T) {
	f := newExportFixture(t)
	writeExportFile(t, filepath.Join(f.state, "harness", "versions", "v0", "MANIFEST.md"), "stock v0 manifest\n")
	expAppend(t, f.state, expEntry(t, "delivery_designated", Object{"version": "v0", "hash": strings.Repeat("4", 64)}))
	dest := filepath.Join(t.TempDir(), "v0-only")
	if _, err := ExportExperienceWithOptions(f.state, dest, ExportExperienceOptions{IncludeDelivered: true}); err != nil {
		t.Fatal(err)
	}
	records, raw := readExportRecords(t, filepath.Join(dest, "records.jsonl"))
	if len(records) != 2 || strings.Contains(string(raw), "stock v0 manifest") {
		t.Fatalf("v0 manifest exported: %d %s", len(records), raw)
	}

	fb := newExportFixture(t)
	writeExportFile(t, filepath.Join(fb.state, "harness", "versions", "v2", "MANIFEST.md"), "fallback manifest for task_alpha\n")
	writeExportFile(t, filepath.Join(fb.state, "frozen", "scenario", "scenario.json"), `{"tasks":[{"id":"task_alpha"}]}`)
	expAppend(t, fb.state, expEntry(t, "delivery_fallback", Object{"version": "v2", "hash": strings.Repeat("5", 64)}))
	fSeq, fHash := ledgerEventForKind(t, fb.state, "delivery_fallback")
	dest2 := filepath.Join(t.TempDir(), "fallback")
	if _, err := ExportExperienceWithOptions(fb.state, dest2, ExportExperienceOptions{IncludeDelivered: true}); err != nil {
		t.Fatal(err)
	}
	records, raw = readExportRecords(t, filepath.Join(dest2, "records.jsonl"))
	if len(records) != 3 {
		t.Fatalf("fallback not exported: %d %s", len(records), raw)
	}
	del := records[2]
	if del["record_id"] != "hb-000001-delivered-v2" || del["content"] != "fallback manifest for <task>" {
		t.Fatalf("bad fallback record: %#v", del)
	}
	ev := del["evidence"].([]any)[0].(map[string]any)
	if ev["record"] != float64(fSeq) || ev["hash"] != "sha256:"+fHash {
		t.Fatalf("bad fallback evidence: %#v", ev)
	}
}
