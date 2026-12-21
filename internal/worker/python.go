package worker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"time"

	"harness-builder/internal/identity"
)

type PairedProgram struct {
	Python Python         `json:"python"`
	Tree   string         `json:"tree"`
	Prompt string         `json:"prompt"`
	Args   []string       `json:"args"`
	Env    map[string]any `json:"env"`
}

func (t task) entry() (string, error) {
	if err := t.Program.Python.Check(); err != nil {
		return "", err
	}
	root := filepath.Join(filepath.Dir(filepath.Dir(t.path)), "runtime")
	if got, err := identity.Tree(root); err != nil || got != t.Program.Tree {
		return "", errors.New("PLAN_CHANGED: program or dependencies changed")
	}
	return filepath.Join(root, "program.py"), nil
}

func (t task) checkEntry(tmp string) error {
	entry, err := t.entry()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, t.Program.Python.Path, "-I", "-B", "-S", "-c", `import sys; compile(open(sys.argv[1],'rb').read(),sys.argv[1],'exec')`, entry)
	cmd.Dir, cmd.Env = tmp, []string{"PATH=/no-tools"}
	return cmd.Run()
}

func (t task) programCommand(env []string) ([]string, []string, error) {
	entry, err := t.entry()
	if err != nil {
		return nil, nil, err
	}
	p := t.Program
	harness := os.Getenv("HB_HARNESS")
	if !filepath.IsLocal(p.Prompt) || !filepath.IsAbs(harness) {
		return nil, nil, errors.New("invalid prompt path")
	}
	values := map[string]string{"{harness}": harness, "{prompt}": filepath.Join(harness, p.Prompt), "{input}": "input.txt", "{output}": t.artifact}
	argv := []string{p.Python.Path, "-B", entry}
	for _, arg := range p.Args {
		if arg == "{stdin}" || arg == "{stdout}" {
			continue
		}
		if path, ok := values[arg]; ok {
			arg = path
		}
		argv = append(argv, arg)
	}
	for field, source := range map[string]string{"url": "HB_MODEL_URL", "key": "HB_MODEL_KEY", "model": "HB_MODEL"} {
		if alias, ok := p.Env[field].(string); ok {
			env = append(env, alias+"="+os.Getenv(source))
		}
	}
	return argv, env, nil
}

func (t task) redirects(token string) bool {
	return t.Program != nil && slices.Contains(t.Program.Args, token)
}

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
