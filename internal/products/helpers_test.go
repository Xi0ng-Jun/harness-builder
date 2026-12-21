package products

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// stubProgram records how it was started into $STUB_RECORD and echoes stdin.
const stubProgram = `#!/bin/sh
printf '%s\n' "$(basename "$0")" > "$STUB_RECORD/program"
for a in "$@"; do printf '%s\n' "$a"; done > "$STUB_RECORD/args"
env > "$STUB_RECORD/env"
tee "$STUB_RECORD/stdin"
`

func write(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// fakeRuntime makes a runtime folder whose bin/ holds stub programs.
func fakeRuntime(t *testing.T, dir string) string {
	t.Helper()
	for _, name := range []string{"claude", "codex", "dsh", "dsh-from-snapshot"} {
		write(t, filepath.Join(dir, "bin", name), stubProgram, 0o755)
	}
	return dir
}

func fixedFile(t *testing.T, dir, model string, settings map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"model": model, "settings": settings, "agent_seconds": 60})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "fixed.json")
	write(t, path, string(raw), 0o600)
	return path
}

// envMap turns a plan environment back into a map, failing on duplicates.
func envMap(t *testing.T, env []string) map[string]string {
	t.Helper()
	if !slices.IsSorted(env) {
		t.Fatalf("environment is not sorted: %v", env)
	}
	out := map[string]string{}
	for _, entry := range env {
		k, v, _ := strings.Cut(entry, "=")
		if _, dup := out[k]; dup {
			t.Fatalf("duplicate %s", k)
		}
		out[k] = v
	}
	return out
}

func mustFixed(t *testing.T, model string, settings map[string]any) Fixed {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"model": model, "settings": settings})
	if err != nil {
		t.Fatal(err)
	}
	f, err := ParseFixed(raw)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func wantError(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), substr) {
		t.Fatalf("want error containing %q, got %v", substr, err)
	}
}

// value returns the single argument after name, failing when it is repeated
// or also given as name=value.
func value(t *testing.T, args []string, name string) string {
	t.Helper()
	count := 0
	at := -1
	for i, a := range args {
		if a == name {
			count++
			at = i
		}
		if strings.HasPrefix(a, name+"=") {
			t.Fatalf("%s given as %s", name, a)
		}
	}
	if count != 1 || at+1 >= len(args) {
		t.Fatalf("%s given %d times in %v", name, count, args)
	}
	return args[at+1]
}
