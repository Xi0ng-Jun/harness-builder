package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
)

const newCaseDefaults = "defaults.toml"

type newCaseFile struct {
	rel, content string
	mode         os.FileMode
}

var newCaseSkeleton = []newCaseFile{
	{"instruction.md", "", 0644},
	{"input/input.txt", "", 0644},
	{"private/label", "", 0600},
}

// NewCase creates a file-program case under the project's tasks root or an
// explicit tasks directory. An empty tasksDir reads [tasks] path from
// project.toml under root.
func NewCase(root, id, tasksDir string) (Object, error) {
	if !identifier.MatchString(id) {
		return nil, fmt.Errorf("task id %s: use letters, digits, ., _, -", newCaseShow(id))
	}
	if id == newCaseDefaults {
		return nil, fmt.Errorf("task id %s is reserved for shared task defaults", newCaseShow(id))
	}
	if tasksDir != "" && strings.TrimSpace(tasksDir) == "" {
		return nil, errors.New("--tasks: expected a non-empty folder path")
	}
	var tasksRoot string
	var err error
	if tasksDir != "" {
		tasksRoot, err = newCaseResolve(root, tasksDir)
	} else {
		tasksRoot, err = tasksRootOf(root)
	}
	if err != nil {
		return nil, err
	}
	if info, statErr := os.Lstat(tasksRoot); statErr == nil && !info.IsDir() {
		return nil, fmt.Errorf("%s: exists and is not a directory", tasksRoot)
	}
	if err = os.MkdirAll(tasksRoot, 0700); err != nil {
		return nil, err
	}
	defaultsPath := filepath.Join(tasksRoot, newCaseDefaults)
	var defaults any
	if info, statErr := os.Lstat(defaultsPath); statErr == nil {
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("%s: cannot read it (expected a regular file)", defaultsPath)
		}
		if err = newCaseLoadDefaults(defaultsPath); err != nil {
			return nil, err
		}
		defaults = defaultsPath
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, statErr
	}
	target := filepath.Join(tasksRoot, id)
	if err = os.Mkdir(target, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("%s already exists; choose another task id", target)
		}
		return nil, err
	}
	files := make([]string, 0, len(newCaseSkeleton))
	for _, item := range newCaseSkeleton {
		dest := filepath.Join(target, filepath.FromSlash(item.rel))
		if err = os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
			return nil, err
		}
		if err = newCaseWrite(dest, item); err != nil {
			return nil, err
		}
		files = append(files, item.rel)
	}
	return Object{"task": id, "folder": target, "files": files, "defaults": defaults}, nil
}

func newCaseWrite(path string, item newCaseFile) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, item.mode)
	if err != nil {
		return err
	}
	if _, err = f.WriteString(item.content); err == nil {
		err = f.Chmod(item.mode)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

func newCaseLoadDefaults(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("%s: cannot read it (%s)", path, newCaseErrText(err))
	}
	if !utf8.Valid(raw) {
		return fmt.Errorf("%s: not UTF-8 text", path)
	}
	var data map[string]any
	if err = toml.Unmarshal(raw, &data); err != nil {
		return fmt.Errorf("%s: TOML syntax error: %v", path, err)
	}
	return nil
}

func tasksRootOf(root string) (string, error) {
	data, exists, err := inspectDraft(root)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", errors.New("no project.toml here; run inside a project folder or pass --tasks DIR")
	}
	tasks, ok := data["tasks"].(map[string]any)
	if !ok {
		return "", errors.New("project.toml [tasks]: missing or invalid [tasks] table")
	}
	if value, ok := tasks["taskset"]; ok {
		return "", fmt.Errorf("project.toml [tasks] uses taskset %s; pass --tasks DIR to create a task in a local folder", newCaseShow(value))
	}
	value, ok := tasks["path"].(string)
	if !ok || strings.TrimSpace(value) == "" {
		return "", errors.New("project.toml [tasks] path: expected a non-empty folder path")
	}
	if !filepath.IsLocal(value) || strings.HasPrefix(value, "~") {
		return "", errors.New("use --tasks DIR explicitly for an external folder")
	}
	return newCaseResolve(root, value)
}

func newCaseResolve(base, value string) (string, error) {
	if value == "~" || strings.HasPrefix(value, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		if value == "~" {
			value = home
		} else {
			value = filepath.Join(home, value[2:])
		}
	}
	if !filepath.IsAbs(value) {
		value = filepath.Join(base, value)
	}
	path, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	for dir := path; ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(dir)
		if errors.Is(err, os.ErrNotExist) && filepath.Dir(dir) != dir {
			continue
		}
		if err != nil {
			return "", err
		}
		real, err := filepath.EvalSymlinks(dir)
		if err != nil || real != dir || info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("refusing linked tasks directory")
		}
		return path, nil
	}
}

func newCaseShow(value any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return fmt.Sprint(value)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

func newCaseErrText(err error) string {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return err.Error()
}
