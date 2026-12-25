package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/ledger"
)

func captureArchiveRun(t *testing.T, fn func() (int, bool)) (string, int, bool) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	code, handled := fn()
	_ = w.Close()
	os.Stdout = old
	raw, err := io.ReadAll(r)
	_ = r.Close()
	if err != nil {
		t.Fatal(err)
	}
	return string(raw), code, handled
}

func TestArchiveStandaloneCLI(t *testing.T) {
	root := t.TempDir()
	state := rootExportFixture(t, root, "000009")
	oldWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(oldWd) }()

	// Usage error -> exit 2.
	_, code, handled := captureArchiveRun(t, func() (int, bool) {
		return standaloneCLI([]string{"--json", "archive"})
	})
	if !handled || code != 2 {
		t.Fatalf("expected usage exit 2, got handled=%v code=%d", handled, code)
	}

	dest := filepath.Join(t.TempDir(), "out-archive")
	stdout, code, handled := captureArchiveRun(t, func() (int, bool) {
		return standaloneCLI([]string{"--json", "archive", dest, "--experiment", "000009", "--with-artifacts"})
	})
	if !handled || code != 0 {
		t.Fatalf("handled=%v code=%d stdout=%s", handled, code, stdout)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatal(err)
	}
	if env["schema_version"] != float64(1) || env["stage"] != "archive" || env["ready"] != true || env["export"] != dest {
		t.Fatalf("bad archive CLI envelope: %#v", env)
	}
	if _, err := os.Stat(filepath.Join(dest, "manifest.json")); err != nil {
		t.Fatalf("missing manifest.json: %v", err)
	}
	// Non-empty dest -> exit 1.
	_, code, handled = captureArchiveRun(t, func() (int, bool) {
		return standaloneCLI([]string{"--json", "archive", dest, "--experiment", "000009"})
	})
	if !handled || code != 1 {
		t.Fatalf("expected refusal exit 1, got handled=%v code=%d", handled, code)
	}
	_ = state
}

func TestArchiveLegacyCLI(t *testing.T) {
	state := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(filepath.Join(state, "ledger"), 0o700); err != nil {
		t.Fatal(err)
	}
	start, _ := json.Marshal(map[string]any{"experiment": map[string]any{"id": "scenario", "seconds": 60, "development_seconds": 60}, "deadline": 1900000000})
	if _, err := ledger.Append(filepath.Join(state, "ledger"), []ledger.Entry{{Kind: "experiment_started", Data: start}}); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "legacy-archive")
	stdout, code, handled := captureArchiveRun(t, func() (int, bool) {
		return legacyCLI([]string{"--state", state, "archive", dest, "--with-artifacts"}, true)
	})
	if !handled || code != 0 {
		t.Fatalf("handled=%v code=%d stdout=%s", handled, code, stdout)
	}
	var env map[string]any
	if err := json.Unmarshal([]byte(stdout), &env); err != nil {
		t.Fatal(err)
	}
	if env["schema_version"] != float64(1) || env["stage"] != "archive" || env["ready"] != true || env["export"] != dest {
		t.Fatalf("bad legacy archive envelope: %#v", env)
	}
	if _, err := os.Stat(filepath.Join(dest, "manifest.json")); err != nil {
		t.Fatalf("missing manifest.json: %v", err)
	}
}
