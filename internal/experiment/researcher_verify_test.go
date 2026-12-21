package experiment

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"harness-builder/internal/identity"
)

func rvWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func rvSnapshot(t *testing.T, state, version string, files map[string]string) Object {
	t.Helper()
	dir := filepath.Join(state, "researcher/versions", version)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		rvWrite(t, filepath.Join(dir, name), body)
	}
	hash, err := identity.Tree(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta := Object{"version": version, "hash": hash, "note": "note " + version, "created": "2024-01-01T00:00:00+00:00"}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	rvWrite(t, dir+".json", string(raw))
	return meta
}

func TestNativeResearcherTreeValidation(t *testing.T) {
	base := t.TempDir()
	empty := filepath.Join(base, "r0")
	if err := os.MkdirAll(empty, 0700); err != nil {
		t.Fatal(err)
	}
	emptyHash, err := identity.Tree(empty)
	if err != nil {
		t.Fatal(err)
	}
	hash, guide, err := researcherTree(empty)
	if err != nil || hash != emptyHash || guide != "" {
		t.Fatalf("empty researcher: hash=%q guide=%q err=%v", hash, guide, err)
	}

	rvWrite(t, filepath.Join(empty, "GUIDE.md"), "read the trace")
	hash, guide, err = researcherTree(empty)
	if err != nil || guide != "read the trace" {
		t.Fatalf("GUIDE.md: hash=%q guide=%q err=%v", hash, guide, err)
	}
	add := func(name, body string) {
		t.Helper()
		rvWrite(t, filepath.Join(empty, name), body)
	}
	reject := func(what string) {
		t.Helper()
		if _, _, err := researcherTree(empty); err == nil {
			t.Fatalf("accepted %s", what)
		}
	}

	rvWrite(t, filepath.Join(empty, "GUIDE.md"), strings.Repeat("a", 32769))
	reject("oversized GUIDE.md")
	rvWrite(t, filepath.Join(empty, "GUIDE.md"), string([]byte{0xff, 0xfe}))
	reject("invalid UTF-8 GUIDE.md")
	rvWrite(t, filepath.Join(empty, "GUIDE.md"), strings.Repeat("a", 32768))
	if _, _, err := researcherTree(empty); err != nil {
		t.Fatalf("maximum GUIDE.md rejected: %v", err)
	}
	rvWrite(t, filepath.Join(empty, "GUIDE.md"), "ok")

	outside := filepath.Join(base, "outside")
	rvWrite(t, outside, "private")
	link := filepath.Join(empty, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	reject("content symlink")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(outside, link); err != nil {
		t.Fatal(err)
	}
	reject("hardlink")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(link, 0600); err != nil {
		t.Fatal(err)
	}
	reject("named pipe")
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".git", "__pycache__", ".env", ".env.local", "credentials.json", "site.toml", "id_rsa", "id_ed25519", "CREDENTIALS.JSON"} {
		add(name, "private")
		reject(name)
		if err := os.Remove(filepath.Join(empty, name)); err != nil {
			t.Fatal(err)
		}
	}
	add("start", "#!/bin/sh\n")
	reject("custom start")
	if err := os.Remove(filepath.Join(empty, "start")); err != nil {
		t.Fatal(err)
	}

	alias := filepath.Join(base, "alias")
	if err := os.Symlink(base, alias); err != nil {
		t.Fatal(err)
	}
	if _, _, err := researcherTree(filepath.Join(alias, "r0")); err == nil {
		t.Fatal("accepted symlink path component")
	}
	if _, _, err := researcherTree(alias); err == nil {
		t.Fatal("accepted symlink path")
	}
}

func TestNativeResearcherVerify(t *testing.T) {
	for _, version := range []string{"r0", "r1", "r12"} {
		if !researcherName.MatchString(version) {
			t.Fatalf("researcherName rejected %q", version)
		}
	}
	for _, version := range []string{"", "r", "r00", "r01", "R1", "v0", "r-1", "r1x"} {
		if researcherName.MatchString(version) {
			t.Fatalf("researcherName accepted %q", version)
		}
	}

	state := expState(t)
	meta := rvSnapshot(t, state, "r0", map[string]string{"GUIDE.md": "guide", "tools/run.sh": "echo ok"})
	guide, err := verifyResearcher(state, meta)
	if err != nil || guide != "guide" {
		t.Fatalf("verify empty r0: guide=%q err=%v", guide, err)
	}

	emptyState := expState(t)
	emptyMeta := rvSnapshot(t, emptyState, "r0", nil)
	guide, err = verifyResearcher(emptyState, emptyMeta)
	if err != nil || guide != "" {
		t.Fatalf("verify empty directory: guide=%q err=%v", guide, err)
	}

	// Ledger metadata must match the stored metadata file exactly.
	changed := Object{"version": "r0", "hash": meta["hash"], "note": "other", "created": meta["created"]}
	if _, err := verifyResearcher(state, changed); err == nil {
		t.Fatal("accepted changed note")
	}
	changed = Object{"version": "r0", "hash": meta["hash"], "note": meta["note"], "created": "2024-01-02T00:00:00+00:00"}
	if _, err := verifyResearcher(state, changed); err == nil {
		t.Fatal("accepted changed time")
	}
	extra := Object{"version": "r0", "hash": meta["hash"], "note": meta["note"], "created": meta["created"], "extra": true}
	if _, err := verifyResearcher(state, extra); err == nil {
		t.Fatal("accepted extra metadata")
	}

	// Metadata file tampering.
	dir := filepath.Join(state, "researcher/versions/r0")
	rvWrite(t, filepath.Join(dir, "GUIDE.md"), "changed")
	if _, err := verifyResearcher(state, meta); err == nil {
		t.Fatal("accepted modified directory")
	}
	rvWrite(t, filepath.Join(dir, "GUIDE.md"), "guide")

	metaPath := filepath.Join(state, "researcher/versions/r0.json")
	if err := os.Rename(metaPath, metaPath+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(metaPath+".real", metaPath); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyResearcher(state, meta); err == nil {
		t.Fatal("accepted metadata symlink")
	}
	if err := os.Remove(metaPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(metaPath+".real", metaPath); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyResearcher(state, meta); err == nil {
		t.Fatal("accepted metadata hardlink")
	}
	if err := os.Remove(metaPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(metaPath+".real", metaPath); err != nil {
		t.Fatal(err)
	}

	// Directory symlink.
	versions := filepath.Join(state, "researcher/versions")
	realDir := filepath.Join(versions, "real")
	if err := os.Rename(dir, realDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := verifyResearcher(state, meta); err == nil {
		t.Fatal("accepted directory symlink")
	}
}
