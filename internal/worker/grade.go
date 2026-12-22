// Package worker runs a single trusted file task under the host scheduler.
package worker

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"

	"harness-builder/internal/identity"
)

// Pin every component of a live submission. The leaf must be a single-link
// regular file; missing is a legitimate input to the user's scoring rule.
func collect(root string, parts []string, dst string) (bool, error) {
	const flags = syscall.O_RDONLY | syscall.O_CLOEXEC | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	fd, err := syscall.Open(root, flags|syscall.O_DIRECTORY, 0)
	if err != nil {
		return false, err
	}
	for i, name := range parts {
		mode := flags
		if i < len(parts)-1 {
			mode |= syscall.O_DIRECTORY
		}
		next, err := syscall.Openat(fd, name, mode, 0)
		syscall.Close(fd)
		if errors.Is(err, syscall.ENOENT) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		fd = next
	}
	src := os.NewFile(uintptr(fd), "submission")
	defer src.Close()
	var info syscall.Stat_t
	if err = syscall.Fstat(fd, &info); err != nil {
		return false, err
	}
	if info.Mode&syscall.S_IFMT != syscall.S_IFREG || info.Nlink != 1 {
		return false, errors.New("unsafe file in submission")
	}
	dir := filepath.Dir(dst)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return false, err
	}
	// Publish a complete copy only after the source has been fully read; a
	// failed copy must never leave a partial submission in place.
	tmp, err := os.CreateTemp(dir, ".collect-*")
	if err != nil {
		return false, err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err = io.Copy(tmp, src); err != nil {
		tmp.Close()
		return false, err
	}
	if err = tmp.Chmod(0600); err != nil {
		tmp.Close()
		return false, err
	}
	if err = tmp.Close(); err != nil {
		return false, err
	}
	if err = os.Link(tmpName, dst); err != nil {
		return false, err
	}
	if err = os.Remove(tmpName); err != nil {
		_ = os.Remove(dst)
		return false, err
	}
	return true, nil
}

func parseScore(data []byte, field string) (json.Number, error) {
	value, err := identity.Decode(data)
	if err != nil {
		return "", err
	}
	if field != "$" {
		obj, _ := value.(map[string]any)
		if field == "" {
			if len(obj) != 1 {
				return "", errors.New("expected exactly one score")
			}
			field = "score"
		}
		value = obj[field]
	}
	n, ok := value.(json.Number)
	if _, err := n.Float64(); !ok || err != nil {
		return "", errors.New("expected a finite numeric score")
	}
	return n, nil
}

func permissions(root string, readonly bool) error {
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if readonly {
				return os.Chmod(path, 0555)
			}
			return os.Chmod(path, 0700)
		}
		if readonly {
			return os.Chmod(path, 0444)
		}
		return nil
	})
}

type grading struct {
	Python   *Python  `json:"python"`
	Artifact string   `json:"artifact"`
	Command  []string `json:"command"`
	Field    *string  `json:"field"`
}

func (t task) score(product string, log io.Writer) (json.Number, error) {
	tests := filepath.Join(t.path, "tests")
	var g grading
	if err := read(filepath.Join(tests, "grading.json"), &g); err != nil {
		return "", err
	}
	if g.Artifact != t.artifact || len(g.Command) == 0 {
		return "", errors.New("invalid file grading configuration")
	}
	program := g.Command[0]
	weighted := program == "@weighted-strings-v1"
	if weighted && (len(g.Command) != 1 || g.Field != nil && *g.Field != "") {
		return "", errors.New("weighted scoring does not accept arguments or score fields")
	}
	python := program == "python3" && len(g.Command) >= 2 && !strings.HasPrefix(g.Command[1], "-")
	if !weighted && !python && (!strings.HasPrefix(program, "./") || !filepath.IsLocal(program) || filepath.Clean(program) != program[2:]) {
		return "", errors.New("expected a project-local executable or Python scorer")
	}
	root, err := os.MkdirTemp("", "hb-grade-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(root)
	caseDir, submitted := filepath.Join(root, "case"), filepath.Join(root, "submission")
	if err = os.CopyFS(caseDir, os.DirFS(filepath.Join(tests, "case"))); err != nil {
		return "", err
	}
	if err = os.Mkdir(submitted, 0700); err != nil {
		return "", err
	}
	output := filepath.Join(submitted, t.artifact)
	if _, err = collect(product, []string{"artifacts", "work", t.artifact}, output); err != nil {
		return "", err
	}
	if weighted {
		return weightedScore(filepath.Join(tests, "grading/rule.json"), filepath.Join(caseDir, "label"), output)
	}
	for _, dir := range []string{caseDir, submitted} {
		defer permissions(dir, false)
		if err = permissions(dir, true); err != nil {
			return "", err
		}
	}
	args := g.Command[1:]
	if g.Field != nil || (len(args) == 3 && args[0] == "score.py" && args[1] == "{label}" && args[2] == "{submission}") {
		for i, arg := range args {
			switch arg {
			case "{label}":
				args[i] = filepath.Join(caseDir, "label")
			case "{submission}":
				args[i] = output
			}
		}
	}
	env := []string{"HB_CASE_DIR=" + caseDir, "HB_SUBMISSION_DIR=" + submitted, "PYTHONDONTWRITEBYTECODE=1"}
	if python {
		if g.Python != nil {
			if err := g.Python.Check(); err != nil {
				return "", err
			}
			t.python = g.Python.Path
		}
		program, args = t.python, append([]string{"-B"}, args...)
		env = append(env, "PATH="+filepath.Dir(t.python)+":/bin:/usr/bin", "PYTHONNOUSERSITE=1", "PYTHONUTF8=1")
	} else {
		env = append(env, "PATH=/bin:/usr/bin")
	}
	cmd := exec.Command(program, args...)
	cmd.Dir = filepath.Join(tests, "grading")
	cmd.Env = env
	cmd.Stderr = log
	raw, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("grader: %w", err)
	}
	field := ""
	if g.Field != nil {
		field = *g.Field
	}
	return parseScore(raw, field)
}
