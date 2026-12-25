package skills

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/identity"
)

func writeSkillFixture(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for rel, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestValidateDiscoverSaveExportAndLifecycle(t *testing.T) {
	src := writeSkillFixture(t, filepath.Join(t.TempDir(), "analog-failure-diagnosis"), map[string]string{
		"SKILL.md":         "---\nname: analog-failure-diagnosis\ndescription: Diagnose amplifier regressions\n---\n# Guide\nCompare waveforms.\n",
		"scripts/check.py": "print('ok')\n",
		"references/op.md": "Operating point notes\n",
	})
	wantHash, err := identity.Tree(src)
	if err != nil {
		t.Fatal(err)
	}

	found, err := Discover(src)
	if err != nil || len(found) != 1 || found[0].Name != "analog-failure-diagnosis" || found[0].Hash != wantHash {
		t.Fatalf("Discover single: %#v err=%v", found, err)
	}

	store := filepath.Join(t.TempDir(), "skills-store")
	entry, created, err := Save(store, SaveSpec{
		SourceDir:    src,
		Origin:       Object{"experiment": "000001", "record": 12},
		Dependencies: []string{"python3", "ngspice"},
		Scope:        Object{"task_type": []string{"analog.amplifier"}},
		Evidence:     []Object{{"experiment": "000001", "record": 12, "hash": "sha256:" + strings.Repeat("a", 64)}},
	})
	if err != nil || !created || entry["status"] != "candidate" || entry["version"] != 1 {
		t.Fatalf("Save v1: created=%v entry=%#v err=%v", created, entry, err)
	}
	// Idempotent save of identical tree.
	_, created2, err := Save(store, SaveSpec{SourceDir: src})
	if err != nil || created2 {
		t.Fatalf("expected idempotent save, created=%v err=%v", created2, err)
	}

	// Export keeps <name>/ unpolluted and writes sidecar skill.json.
	expDest := filepath.Join(t.TempDir(), "exported-skill")
	expOut, err := Export([]string{store}, "analog-failure-diagnosis", expDest)
	if err != nil {
		t.Fatal(err)
	}
	exportedTree := filepath.Join(expDest, "analog-failure-diagnosis")
	gotHash, err := identity.Tree(exportedTree)
	if err != nil || gotHash != wantHash {
		t.Fatalf("exported skill tree polluted or changed: got=%s want=%s err=%v", gotHash, wantHash, err)
	}
	if _, err := os.Stat(filepath.Join(exportedTree, "skill.json")); !os.IsNotExist(err) {
		t.Fatalf("skill.json must not be inside <name>/")
	}
	rawReg, err := os.ReadFile(filepath.Join(expDest, "skill.json"))
	if err != nil {
		t.Fatal(err)
	}
	var regDoc Object
	if err := json.Unmarshal(rawReg, &regDoc); err != nil || regDoc["hash"] != "sha256:"+wantHash {
		t.Fatalf("bad sidecar skill.json: %#v err=%v", regDoc, err)
	}
	_ = expOut

	// Non-empty export destination refused.
	if _, err := Export([]string{store}, "analog-failure-diagnosis", expDest); err == nil {
		t.Fatalf("expected non-empty dest refusal")
	}

	// Re-discovering exported bundle reads sidecar metadata and imports as candidate.
	reFound, err := Discover(expDest)
	if err != nil || len(reFound) != 1 || len(reFound[0].Dependencies) != 2 {
		t.Fatalf("Discover bundle: %#v err=%v", reFound, err)
	}

	// Save v2, promote v1 -> active, then promote v2 -> active (v1 becomes superseded).
	srcV2 := writeSkillFixture(t, filepath.Join(t.TempDir(), "v2"), map[string]string{
		"SKILL.md":         "---\nname: analog-failure-diagnosis\n---\n# Guide v2\n",
		"scripts/check.py": "print('v2')\n",
	})
	entry2, createdV2, err := Save(store, SaveSpec{Name: "analog-failure-diagnosis", SourceDir: srcV2})
	if err != nil || !createdV2 || entry2["version"] != 2 {
		t.Fatalf("Save v2: %#v err=%v", entry2, err)
	}
	if _, err := Promote(store, "analog-failure-diagnosis", 1, "active", "verified on reserved", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := Promote(store, "analog-failure-diagnosis", 2, "active", "v2 supersedes v1", nil); err != nil {
		t.Fatal(err)
	}
	listed, err := List(store)
	if err != nil || len(listed) != 2 {
		t.Fatalf("List: %#v err=%v", listed, err)
	}
	if listed[0]["status"] != "superseded" || listed[1]["status"] != "active" {
		t.Fatalf("expected v1=superseded, v2=active, got %#v", listed)
	}
}

func TestValidateRejectsHygieneViolations(t *testing.T) {
	// Missing SKILL.md
	noMD := writeSkillFixture(t, filepath.Join(t.TempDir(), "no-md"), map[string]string{"scripts/a.py": "1\n"})
	if _, _, _, err := ValidateDir(noMD); err == nil {
		t.Fatal("accepted directory without SKILL.md")
	}
	// Credential file
	withEnv := writeSkillFixture(t, filepath.Join(t.TempDir(), "with-env"), map[string]string{"SKILL.md": "# ok\n", ".env": "X=1\n"})
	if _, _, _, err := ValidateDir(withEnv); err == nil {
		t.Fatal("accepted .env in skill")
	}
	// Embedded secret token
	withKey := writeSkillFixture(t, filepath.Join(t.TempDir(), "with-key"), map[string]string{"SKILL.md": "token sk-secret1234567890abcd\n"})
	if _, _, _, err := ValidateDir(withKey); err == nil {
		t.Fatal("accepted embedded sk- secret in skill")
	}
	// Symlink inside skill
	withLink := writeSkillFixture(t, filepath.Join(t.TempDir(), "with-link"), map[string]string{"SKILL.md": "# ok\n"})
	if err := os.Symlink("/etc/hosts", filepath.Join(withLink, "hosts")); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ValidateDir(withLink); err == nil {
		t.Fatal("accepted symlink in skill")
	}
}
