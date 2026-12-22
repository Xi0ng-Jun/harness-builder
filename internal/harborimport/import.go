// Package harborimport converts Docker-free Harbor task directories into
// native Harness Builder file-case layouts. Tasks that require a Docker image,
// Dockerfile, or docker-compose environment are refused cleanly.
package harborimport

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
)

// ErrDockerRequired indicates a Harbor task requires a container image or build.
var ErrDockerRequired = errors.New("docker required")

var idPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

const defaultsName = "defaults.toml"

// Options controls Harbor-to-native conversion.
type Options struct {
	// TaskID overrides the target directory name (defaults to filepath.Base(src)).
	TaskID string
}

// Result reports the converted native file-case task.
type Result struct {
	TaskID    string   `json:"task_id"`
	Source    string   `json:"source"`
	Dest      string   `json:"dest"`
	Artifacts []string `json:"artifacts,omitempty"`
	Files     []string `json:"files"`
}

func table(m map[string]any, key string) map[string]any {
	v, _ := m[key].(map[string]any)
	return v
}

func hasNonEmptyString(m map[string]any, key string) (string, bool) {
	s, ok := m[key].(string)
	if !ok || strings.TrimSpace(s) == "" {
		return "", false
	}
	return s, true
}

func isRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular()
}

func existsNoFollow(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// Check verifies read-only that src is a valid, Docker-free, offline,
// single-step Linux Harbor task directory. It never modifies files.
func Check(src string) error {
	_, err := inspect(src)
	return err
}

func inspect(src string) ([]string, error) {
	cleanSrc, err := filepath.Abs(src)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(cleanSrc)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("%s: expected an unlinked Harbor task directory", cleanSrc)
	}
	taskTOML := filepath.Join(cleanSrc, "task.toml")
	raw, err := os.ReadFile(taskTOML)
	if err != nil {
		return nil, fmt.Errorf("task.toml: %w", err)
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("task.toml: not UTF-8 text")
	}
	var spec map[string]any
	if err = toml.Unmarshal(raw, &spec); err != nil {
		return nil, fmt.Errorf("task.toml: TOML syntax error: %v", err)
	}
	// Refuse any Docker build or image requirement before inspecting further.
	for _, rel := range []string{
		"environment/Dockerfile",
		"environment/docker-compose.yaml",
		"environment/docker-compose.yml",
		"tests/Dockerfile",
		"tests/docker-compose.yaml",
		"tests/docker-compose.yml",
	} {
		if existsNoFollow(filepath.Join(cleanSrc, filepath.FromSlash(rel))) {
			return nil, fmt.Errorf("%w: %s requires a container build and cannot be imported to a native file-case layout", ErrDockerRequired, rel)
		}
	}
	env := table(spec, "environment")
	if img, ok := hasNonEmptyString(env, "docker_image"); ok {
		return nil, fmt.Errorf("%w: task.toml [environment] docker_image = %q requires a container image and cannot be imported natively", ErrDockerRequired, img)
	}
	verifier := table(spec, "verifier")
	vEnv := table(verifier, "environment")
	if img, ok := hasNonEmptyString(vEnv, "docker_image"); ok {
		return nil, fmt.Errorf("%w: task.toml [verifier.environment] docker_image = %q requires a container image and cannot be imported natively", ErrDockerRequired, img)
	}
	if steps, ok := spec["steps"].([]any); ok && len(steps) > 0 {
		return nil, errors.New("task.toml has steps; only single-step tasks (instruction.md) are supported")
	}
	if osVal, ok := env["os"].(string); ok && strings.ToLower(osVal) != "linux" {
		return nil, fmt.Errorf("task.toml [environment] os = %q: only Linux tasks are supported", osVal)
	}
	for _, sec := range []struct {
		label string
		data  map[string]any
	}{
		{"environment", env},
		{"agent", table(spec, "agent")},
		{"verifier", verifier},
		{"verifier.environment", vEnv},
	} {
		for _, k := range []string{"allow_internet", "allowed_hosts", "mcp_servers"} {
			if isTruthy(sec.data[k]) {
				return nil, fmt.Errorf("task.toml [%s] %s requires network or external services", sec.label, k)
			}
		}
		if mode, ok := sec.data["network_mode"]; ok && mode != "no-network" {
			return nil, fmt.Errorf("task.toml [%s] network_mode = %q requires network access", sec.label, mode)
		}
	}
	instr := filepath.Join(cleanSrc, "instruction.md")
	if !isRegularFile(instr) {
		return nil, errors.New("instruction.md: missing or not a regular file")
	}
	instrRaw, err := os.ReadFile(instr)
	if err != nil {
		return nil, fmt.Errorf("instruction.md: %w", err)
	}
	if !utf8.Valid(instrRaw) || strings.TrimSpace(string(instrRaw)) == "" {
		return nil, errors.New("instruction.md is empty or not UTF-8 text")
	}
	testsDir := filepath.Join(cleanSrc, "tests")
	tInfo, err := os.Lstat(testsDir)
	if err != nil || !tInfo.IsDir() || tInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("tests/: missing or not an unlinked directory")
	}
	solDir := filepath.Join(cleanSrc, "solution")
	if sInfo, err := os.Lstat(solDir); err == nil && (!sInfo.IsDir() || sInfo.Mode()&os.ModeSymlink != 0) {
		return nil, errors.New("solution/: expected an unlinked directory")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if eInfo, err := os.Lstat(filepath.Join(cleanSrc, "environment")); err == nil && (!eInfo.IsDir() || eInfo.Mode()&os.ModeSymlink != 0) {
		return nil, errors.New("environment/: expected an unlinked directory")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var artifacts []string
	if rawArts, ok := spec["artifacts"].([]any); ok {
		for _, a := range rawArts {
			if s, ok := a.(string); ok && strings.TrimSpace(s) != "" {
				artifacts = append(artifacts, s)
			}
		}
	}
	return artifacts, nil
}

func isTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case int64:
		return x != 0
	case float64:
		return x != 0
	default:
		return true
	}
}

// Import converts a Docker-free Harbor task directory into a native file-case
// layout created at filepath.Join(destRoot, taskID). Tasks requiring Docker
// images or Dockerfiles are refused before creating any target files.
func Import(src, destRoot string, opts Options) (*Result, error) {
	cleanSrc, err := filepath.Abs(src)
	if err != nil {
		return nil, err
	}
	artifacts, err := inspect(cleanSrc)
	if err != nil {
		return nil, err
	}
	taskID := opts.TaskID
	if taskID == "" {
		taskID = filepath.Base(cleanSrc)
	}
	if !idPattern.MatchString(taskID) {
		return nil, fmt.Errorf("task id %q: use letters, digits, ., _, -", taskID)
	}
	if taskID == defaultsName {
		return nil, fmt.Errorf("task id %q is reserved for shared task defaults", taskID)
	}
	if strings.TrimSpace(destRoot) == "" {
		return nil, errors.New("destination directory is required")
	}
	cleanDest, err := filepath.Abs(destRoot)
	if err != nil {
		return nil, err
	}
	if info, statErr := os.Lstat(cleanDest); statErr == nil && !info.IsDir() {
		return nil, fmt.Errorf("%s: exists and is not a directory", cleanDest)
	}
	if err = os.MkdirAll(cleanDest, 0700); err != nil {
		return nil, err
	}
	target := filepath.Join(cleanDest, taskID)
	if err = os.Mkdir(target, 0700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("%s already exists; choose another task id", target)
		}
		return nil, err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(target)
		}
	}()
	var files []string
	copyOne := func(srcFile, rel string, private bool) error {
		dstFile := filepath.Join(target, filepath.FromSlash(rel))
		if err := copyRegular(srcFile, dstFile, private); err != nil {
			return err
		}
		files = append(files, rel)
		return nil
	}
	if err = copyOne(filepath.Join(cleanSrc, "instruction.md"), "instruction.md", false); err != nil {
		return nil, err
	}
	inputDir := filepath.Join(target, "input")
	if err = os.MkdirAll(inputDir, 0700); err != nil {
		return nil, err
	}
	envDir := filepath.Join(cleanSrc, "environment")
	if existsNoFollow(envDir) {
		copied, err := copyTree(envDir, inputDir, "input", false)
		if err != nil {
			return nil, err
		}
		files = append(files, copied...)
	}
	if err = copyOne(filepath.Join(cleanSrc, "task.toml"), "private/task.toml", true); err != nil {
		return nil, err
	}
	copiedTests, err := copyTree(filepath.Join(cleanSrc, "tests"), filepath.Join(target, "private", "tests"), "private/tests", true)
	if err != nil {
		return nil, err
	}
	files = append(files, copiedTests...)
	solDir := filepath.Join(cleanSrc, "solution")
	if existsNoFollow(solDir) {
		copiedSol, err := copyTree(solDir, filepath.Join(target, "private", "solution"), "private/solution", true)
		if err != nil {
			return nil, err
		}
		files = append(files, copiedSol...)
	}
	slices.Sort(files)
	cleanup = false
	return &Result{
		TaskID:    taskID,
		Source:    cleanSrc,
		Dest:      target,
		Artifacts: artifacts,
		Files:     files,
	}, nil
}

func copyTree(srcDir, dstDir, relPrefix string, private bool) ([]string, error) {
	if err := os.MkdirAll(dstDir, 0700); err != nil {
		return nil, err
	}
	var copied []string
	err := filepath.WalkDir(srcDir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s: refusing symbolic link during Harbor import", path)
		}
		target := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		if err = copyRegular(path, target, private); err != nil {
			return err
		}
		copied = append(copied, relPrefix+"/"+filepath.ToSlash(rel))
		return nil
	})
	return copied, err
}

func copyRegular(src, dst string, private bool) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s: expected a regular file", src)
	}
	if err = os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
		return err
	}
	execBit := info.Mode()&0111 != 0
	var mode os.FileMode = 0644
	if private {
		mode = 0600
		if execBit {
			mode = 0700
		}
	} else if execBit {
		mode = 0755
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, in)
	chmodErr := out.Chmod(mode)
	closeErr := out.Close()
	return errors.Join(copyErr, chmodErr, closeErr)
}
