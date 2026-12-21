package worker

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPythonBinding(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "python3")
	target := filepath.Join(dir, "interpreter")
	if err := os.WriteFile(target, []byte("original"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HB_PROJECT_PYTHON", path)
	runtime, err := ProjectPython()
	if err != nil || runtime.Path != path || runtime.Target != target || runtime.Check() != nil {
		t.Fatal(runtime, err)
	}
	if err = os.WriteFile(target, []byte("changed"), 0700); err != nil {
		t.Fatal(err)
	}
	if runtime.Check() == nil {
		t.Fatal("accepted replaced interpreter")
	}
	if err = os.Chmod(target, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = ProjectPython(); err == nil {
		t.Fatal("accepted non-executable interpreter")
	}
}
