package worker

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"

	"harness-builder/internal/identity"
)

// Keep the invocation path (including a virtual environment's symlink) and
// bind the underlying executable without running it during a plan preview.
type Python struct {
	Path   string `json:"path"`
	Target string `json:"target"`
	SHA256 string `json:"sha256"`
}

func ProjectPython() (Python, error) {
	path, specified := os.LookupEnv("HB_PROJECT_PYTHON")
	if !specified {
		path, _ = exec.LookPath("python3")
	}
	return inspectPython(path)
}

func inspectPython(path string) (Python, error) {
	invalid := errors.New("PYTHON_REQUIRED: set HB_PROJECT_PYTHON to an absolute Python 3 executable for this project.")
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return Python{}, invalid
	}
	target, err := filepath.EvalSymlinks(path)
	if err != nil || syscall.Access(target, 1) != nil {
		return Python{}, invalid
	}
	digest, err := identity.File(target)
	if err != nil {
		return Python{}, invalid
	}
	return Python{path, target, digest}, nil
}

func (p Python) Check() error {
	current, err := inspectPython(p.Path)
	if err != nil || current != p {
		return errors.New("PLAN_CHANGED: project Python interpreter changed; review and validate again")
	}
	return nil
}
