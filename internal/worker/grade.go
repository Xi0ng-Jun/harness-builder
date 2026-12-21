// Package worker runs a single trusted file task under the host scheduler.
package worker

import (
	"bytes"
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
	"unicode/utf8"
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
	if err = os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return false, err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return false, err
	}
	_, err = io.Copy(out, src)
	err = errors.Join(err, out.Close())
	return err == nil, err
}

// encoding/json normally keeps the last duplicate key. A score or any
// nested detail with two interpretations must fail verification instead.
func uniqueValue(d *json.Decoder) (any, error) {
	token, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch token {
	case json.Delim('{'):
		obj := map[string]any{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return nil, err
			}
			name := k.(string)
			if _, exists := obj[name]; exists {
				return nil, errors.New("ambiguous duplicate score or detail field")
			}
			obj[name], err = uniqueValue(d)
			if err != nil {
				return nil, err
			}
		}
		_, err = d.Token()
		return obj, err
	case json.Delim('['):
		for d.More() {
			if _, err := uniqueValue(d); err != nil {
				return nil, err
			}
		}
		_, err = d.Token()
		return nil, err
	}
	return token, nil
}

func parseScore(data []byte, field string) (json.Number, error) {
	if !utf8.Valid(data) || !json.Valid(data) {
		return "", errors.New("expected a single JSON result")
	}
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	value, err := uniqueValue(d)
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
	python := program == "python3" && len(g.Command) >= 2 && !strings.HasPrefix(g.Command[1], "-")
	if !python && (!strings.HasPrefix(program, "./") || !filepath.IsLocal(program) || filepath.Clean(program) != program[2:]) {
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
