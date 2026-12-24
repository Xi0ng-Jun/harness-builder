package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestHBBaseExecsRecordedCommand(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(bin, "hb-base")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out.txt")
	argv := []string{"/bin/sh", "-c", "printf '%s' \"$HB_MARKER\" > " + out}
	raw, err := json.Marshal(argv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "base.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(bin, "hb-base"))
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HB_BIN=" + bin, "HB_MARKER=base-ok"}
	if outRaw, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("hb-base failed: %v\n%s", err, outRaw)
	}
	body, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "base-ok" {
		t.Fatalf("base output = %q", body)
	}
}
