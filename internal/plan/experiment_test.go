package plan

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/project"
)

func TestDuration(t *testing.T) {
	for text, want := range map[string]int{"90s": 90, "30m": 1800, "2h": 7200, "9999999h": 35999996400} {
		if got, err := duration(text); err != nil || got != want {
			t.Fatalf("%q: %d %v", text, got, err)
		}
	}
	for _, text := range []string{"", "0s", "01m", "-1h", "1.5h", "1h30m", "10000000s", " 1s", "1s\n", "１s"} {
		if _, err := duration(text); err == nil {
			t.Fatalf("accepted %q", text)
		}
	}
}

func TestNumberReadOnly(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".hb", "experiments")
	if n, err := nextNumber(root); err != nil || n != "000001" {
		t.Fatal(n, err)
	}
	if _, err := os.Lstat(filepath.Dir(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("preview wrote .hb")
	}
	for _, name := range []string{"000008", "000003", "88888", "9999999", "000005.tmp"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := nextNumber(root); err != nil || n != "000009" {
		t.Fatal(n, err)
	}
	if err := os.Mkdir(filepath.Join(dir, "999999"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := nextNumber(root); err == nil {
		t.Fatal("number overflow")
	}
	for _, name := range []string{".hb", ".hb/experiments"} {
		tmp := t.TempDir()
		link := filepath.Join(tmp, name)
		if err := os.MkdirAll(filepath.Dir(link), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(t.TempDir(), link); err != nil {
			t.Fatal(err)
		}
		if _, err := nextNumber(tmp); err == nil {
			t.Fatalf("accepted %s link", name)
		}
	}
}

func TestTrialCannotOptimize(t *testing.T) {
	p := Plan{Project: &project.Project{Root: t.TempDir()}}
	if err := p.Configure("", ""); err == nil {
		t.Fatal("accepted trial")
	}
}
