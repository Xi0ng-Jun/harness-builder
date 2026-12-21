package experiment

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

func sharingDeveloper(t *testing.T) *developer {
	t.Helper()
	state := expState(t)
	t.Cleanup(func() {
		filepath.WalkDir(state, func(path string, e os.DirEntry, err error) error {
			if err == nil && e.IsDir() {
				return os.Chmod(path, 0700)
			}
			return err
		})
	})
	expAppend(t, state, expEntry(t, "split_locked", sourcesSplit(t)),
		expEntry(t, "run_finished", sourcesRun("D01", "r1", "v0", "baseline", nil)),
		expEntry(t, "run_finished", sourcesRun("D02", "r2", "v1", "dev", nil)))
	s := &Session{State: state, Log: filepath.Join(state, "ledger"), Plan: &plan.Plan{Method: Object{"name": "research-v2"}}}
	r := &Runtime{Session: s, stopping: t.Context(), ctx: t.Context()}
	return &developer{Runtime: r, ctx: t.Context(), workspace: filepath.Join(state, "workspace")}
}

func TestExperienceShareDeduplicatesAndRechecks(t *testing.T) {
	d := sharingDeveloper(t)
	args := Object{"action": "share", "note": " test one change ", "scope": "small datasets", "recheck": "after scaling", "sources": []any{"r1"}}
	for _, id := range []string{"r1", "r1", "r2"} {
		args["sources"] = []any{id}
		meta, err := d.operate("researcher", args)
		expOK(t, err)
		if meta["version"] != "e0" {
			t.Fatal(meta)
		}
	}
	row := expGet(t, d.State, "e0")
	if len(row["citations"].([]Object)) != 2 {
		t.Fatal(row)
	}
	file := filepath.Join(row["directory"].(string), "GUIDE.md")
	raw, err := os.ReadFile(file)
	expOK(t, err)
	if string(raw) != "# Observation\n\ntest one change\n\n## Scope\n\nsmall datasets\n\n## Recheck when\n\nafter scaling\n" {
		t.Fatal(string(raw))
	}
	expOK(t, os.Chmod(file, 0600))
	expOK(t, os.WriteFile(file, []byte("changed"), 0600))
	if _, err = d.operate("researcher", args); err == nil {
		t.Fatal("reused changed snapshot")
	}
	if count := len(expGet(t, d.State, "")["versions"].([]Object)); count != 1 {
		t.Fatal(count)
	}
}

func TestExperienceDraftBoundary(t *testing.T) {
	d := sharingDeveloper(t)
	draft := filepath.Join(d.workspace, "experience")
	expOK(t, os.MkdirAll(draft, 0700))
	private := filepath.Join(d.workspace, "private.txt")
	expOK(t, os.WriteFile(private, []byte("not selected"), 0600))
	args := Object{"action": "share"}
	reject := func() {
		t.Helper()
		if _, err := d.operate("researcher", args); err == nil {
			t.Fatal("accepted invalid experience")
		}
	}
	reject()
	file := filepath.Join(draft, "entry")
	for _, link := range []func(string, string) error{os.Symlink, os.Link} {
		expOK(t, link(private, file))
		reject()
		expOK(t, os.Remove(file))
	}
	for _, name := range []string{".env", ".git", "__pycache__", "credentials.json"} {
		p := filepath.Join(draft, name)
		expOK(t, os.WriteFile(p, []byte("private"), 0600))
		reject()
		expOK(t, os.Remove(p))
	}
	expOK(t, os.WriteFile(file, []byte("selected"), 0700))
	for _, name := range []string{"default", "research-v1"} {
		d.Plan.Method["name"] = name
		reject()
	}
	d.Plan.Method["name"] = "research-v2"
	for _, invalid := range []Object{{"action": "share", "scope": "partial"}, {"action": "share", "sources": []any{"r3"}}, {"action": "share", "path": "../"}} {
		if _, err := d.operate("researcher", invalid); err == nil {
			t.Fatal(invalid)
		}
	}
	if len(expGet(t, d.State, "")["versions"].([]Object)) != 0 {
		t.Fatal("rejected drafts were recorded")
	}
	meta, err := d.operate("researcher", args)
	expOK(t, err)
	if meta["version"] != "e0" {
		t.Fatal(meta)
	}
	sameJSON(t, expGet(t, d.State, "e0")["files"], []Object{{"path": "entry", "bytes": 8, "executable": true}})
}

func expOK(t *testing.T, err error) {
	if err != nil {
		t.Fatal(err)
	}
}
func expRaw(t *testing.T, v any) json.RawMessage {
	b, err := json.Marshal(v)
	expOK(t, err)
	return b
}
func expEntry(t *testing.T, kind string, data Object) ledger.Entry {
	return ledger.Entry{Kind: kind, Data: expRaw(t, data)}
}
func expGet(t *testing.T, state, version string) Object {
	got, err := Experience(state, version)
	expOK(t, err)
	return got
}
func expFails(t *testing.T, state, version, what string) {
	if _, err := Experience(state, version); err == nil {
		t.Fatal(what)
	}
}
func sameJSON(t *testing.T, got, want any) {
	if g, w := string(expRaw(t, got)), string(expRaw(t, want)); g != w {
		t.Fatalf("got %s, want %s", g, w)
	}
}
func expState(t *testing.T) string {
	state := t.TempDir()
	expOK(t, os.Mkdir(filepath.Join(state, "ledger"), 0700))
	return state
}
func expAppend(t *testing.T, state string, entries ...ledger.Entry) {
	_, err := ledger.Append(filepath.Join(state, "ledger"), entries)
	expOK(t, err)
}
func expSnapshot(t *testing.T, state, version string, files map[string]string, setup func(string)) Object {
	base := filepath.Join(state, "knowledge", "versions")
	dir := filepath.Join(base, version)
	expOK(t, os.MkdirAll(dir, 0700))
	for name, body := range files {
		expOK(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0600))
	}
	if setup != nil {
		setup(dir)
	}
	hash, err := identity.Tree(dir)
	expOK(t, err)
	meta := Object{"version": version, "hash": hash, "note": "note " + version, "created": "2024-01-01T00:00:00+00:00"}
	expOK(t, os.WriteFile(filepath.Join(base, version+".json"), expRaw(t, meta), 0600))
	return meta
}
func expSaved(t *testing.T, state, version string, files map[string]string) Object {
	meta := expSnapshot(t, state, version, files, nil)
	expAppend(t, state, expEntry(t, "experience_saved", meta))
	return meta
}
func TestExperienceListing(t *testing.T) {
	state := expState(t)
	expAppend(t, state, expEntry(t, "experience_cited", Object{"version": "e9", "hash": "0000000000000000000000000000000000000000000000000000000000000000", "sources": []any{}}))
	sameJSON(t, expGet(t, state, ""), Object{"versions": []any{}, "next_action": "none"})
	m0 := expSaved(t, state, "e0", map[string]string{"GUIDE.md": "first"})
	m1 := expSaved(t, state, "e1", map[string]string{"GUIDE.md": "second"})
	sameJSON(t, expGet(t, state, ""), Object{"versions": []any{m0, m1}, "next_action": "review_experience"})
	expSnapshot(t, state, "e9", map[string]string{"GUIDE.md": "unrecorded"}, nil)
	expFails(t, state, "e9", "listed unrecorded version")
	expFails(t, state, "e2", "accepted unknown version")
	expFails(t, state, "v0", "accepted invalid version")
	expOK(t, os.RemoveAll(filepath.Join(state, "knowledge", "versions", "e0")))
	expFails(t, state, "e0", "accepted missing snapshot")
}
func TestExperienceDetailAndTamper(t *testing.T) {
	state := expState(t)
	m0 := expSaved(t, state, "e0", map[string]string{"GUIDE.md": "Inspect a trace."})
	m1 := expSaved(t, state, "e1", map[string]string{"GUIDE.md": "Other"})
	expAppend(t, state,
		expEntry(t, "experience_cited", Object{"version": "e0", "hash": m0["hash"], "sources": []any{"kept"}}),
		expEntry(t, "experience_cited", Object{"version": "e0", "hash": "stale", "sources": []any{"dropped"}}),
		expEntry(t, "experience_cited", Object{"version": "e1", "hash": m1["hash"], "sources": []any{"other"}}),
	)
	var recs []ledger.Record
	_, err := ledger.Read(filepath.Join(state, "ledger"), func(r ledger.Record) error { recs = append(recs, r); return nil })
	expOK(t, err)
	sameJSON(t, expGet(t, state, "e0"), Object{
		"version": "e0", "hash": m0["hash"], "note": m0["note"], "created": m0["created"],
		"directory":   filepath.Join(state, "knowledge", "versions", "e0"),
		"files":       []any{Object{"path": "GUIDE.md", "bytes": len("Inspect a trace."), "executable": false}},
		"record":      recs[0].Hash,
		"citations":   []any{Object{"record": recs[2].Seq, "sources": []any{"kept"}}},
		"next_action": "review_files",
	})
	base := filepath.Join(state, "knowledge", "versions")
	guide := filepath.Join(base, "e0", "GUIDE.md")
	expOK(t, os.WriteFile(guide, []byte("changed"), 0600))
	expFails(t, state, "e0", "accepted modified content")
	expOK(t, os.WriteFile(guide, []byte("Inspect a trace."), 0600))
	metaPath := filepath.Join(base, "e0.json")
	expOK(t, os.WriteFile(metaPath, expRaw(t, Object{"version": "e0", "hash": m0["hash"], "note": "not on ledger", "created": m0["created"]}), 0600))
	expFails(t, state, "e0", "accepted modified metadata")
}
func TestExperienceLinks(t *testing.T) {
	linked := expState(t)
	meta := expSnapshot(t, linked, "e0", map[string]string{"GUIDE.md": "x"}, func(dir string) {
		expOK(t, os.Symlink("GUIDE.md", filepath.Join(dir, "link")))
	})
	expAppend(t, linked, expEntry(t, "experience_saved", meta))
	expFails(t, linked, "e0", "accepted content link")
	state := expState(t)
	expSaved(t, state, "e0", map[string]string{"GUIDE.md": "x"})
	expSaved(t, state, "e1", map[string]string{"GUIDE.md": "y"})
	base := filepath.Join(state, "knowledge", "versions")
	expOK(t, os.Rename(filepath.Join(base, "e0"), filepath.Join(base, "real")))
	expOK(t, os.Symlink("real", filepath.Join(base, "e0")))
	expFails(t, state, "e0", "accepted folder link")
	expOK(t, os.Rename(filepath.Join(base, "e1.json"), filepath.Join(base, "meta")))
	expOK(t, os.Symlink("meta", filepath.Join(base, "e1.json")))
	expFails(t, state, "e1", "accepted metadata link")
}
func TestExperienceReadOnlyLedger(t *testing.T) {
	state := expState(t)
	meta := expSaved(t, state, "e0", map[string]string{"GUIDE.md": "x"})
	log := filepath.Join(state, "ledger")
	for _, name := range []string{"ledger.jsonl", "head.json", "lock"} {
		expOK(t, os.Chmod(filepath.Join(log, name), 0400))
	}
	expOK(t, os.Chmod(log, 0500))
	defer os.Chmod(log, 0700)
	got := expGet(t, state, "e0")
	if got["version"] != "e0" || got["hash"] != meta["hash"] {
		t.Fatal(got)
	}
	expGet(t, state, "")
	if _, err := os.Lstat(filepath.Join(log, "pending.jsonl")); !os.IsNotExist(err) {
		t.Fatal("wrote to read-only ledger")
	}
}
