package project

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewCaseFromProject(t *testing.T) {
	root := t.TempDir()
	put(t, root, "project.toml", "[tasks]\npath = \"local-tasks\"\npractice = []\nexam_group = \"shared\"\n")
	row, err := NewCase(root, "t1", "")
	if err != nil {
		t.Fatal(err)
	}
	canonicalRoot, err := newCaseResolve("", root)
	if err != nil {
		t.Fatal(err)
	}
	tasksRoot := filepath.Join(canonicalRoot, "local-tasks")
	folder := filepath.Join(tasksRoot, "t1")
	if row["task"] != "t1" || row["folder"] != folder || row["defaults"] != nil {
		t.Fatal(row)
	}
	files := row["files"].([]string)
	if len(files) != 3 || files[0] != "instruction.md" || files[1] != "input/input.txt" || files[2] != "private/label" {
		t.Fatal(files)
	}
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Task     string   `json:"task"`
		Folder   string   `json:"folder"`
		Files    []string `json:"files"`
		Defaults *string  `json:"defaults"`
	}
	if err = json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Task != "t1" || decoded.Folder != folder || decoded.Defaults != nil || len(decoded.Files) != 3 {
		t.Fatalf("%s", raw)
	}
	if !strings.Contains(string(raw), `"defaults":null`) {
		t.Fatalf("%s", raw)
	}
	for rel, wantMode := range map[string]os.FileMode{"instruction.md": 0644, "input/input.txt": 0644, "private/label": 0600} {
		path := filepath.Join(folder, rel)
		data, err := os.ReadFile(path)
		if err != nil || len(data) != 0 {
			t.Fatalf("%s: %q, %v", rel, data, err)
		}
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != wantMode {
			t.Fatalf("%s mode = %v, %v", rel, info, err)
		}
	}
	if _, err = os.Lstat(filepath.Join(folder, "environment")); !os.IsNotExist(err) {
		t.Fatal("unexpected environment folder")
	}
}

func TestNewCaseExplicitTasksDirAndDefaults(t *testing.T) {
	root := t.TempDir()
	custom := filepath.Join(root, "bank")
	put(t, custom, "defaults.toml", "schema_version = \"1.4\"\n[environment]\ncpus = 4\n")
	row, err := NewCase(root, "t1", custom)
	if err != nil {
		t.Fatal(err)
	}
	canonicalCustom, err := newCaseResolve("", custom)
	if err != nil {
		t.Fatal(err)
	}
	defaultsPath := filepath.Join(canonicalCustom, "defaults.toml")
	if row["defaults"] != defaultsPath {
		t.Fatal(row)
	}
	raw, err := json.Marshal(row)
	if err != nil || !strings.Contains(string(raw), `"defaults":"`+filepath.ToSlash(defaultsPath)+`"`) && !strings.Contains(string(raw), `"defaults":`) {
		t.Fatal(string(raw), err)
	}
	if _, err = NewCase(root, "t2", custom); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(root, "bad-bank")
	put(t, bad, "defaults.toml", "bad = = toml\n")
	if _, err = NewCase(root, "t3", bad); err == nil || !strings.Contains(err.Error(), "TOML syntax error") {
		t.Fatal(err)
	}
	if _, err = os.Lstat(filepath.Join(bad, "t3")); !os.IsNotExist(err) {
		t.Fatal("created target after invalid defaults")
	}
	if err = os.WriteFile(filepath.Join(bad, "defaults.toml"), []byte{0xff, 0xfe}, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = NewCase(root, "t3", bad); err == nil || !strings.Contains(err.Error(), "not UTF-8 text") {
		t.Fatal(err)
	}
	broken := filepath.Join(root, "broken-bank")
	if err = os.Mkdir(broken, 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(filepath.Join(root, "missing.toml"), filepath.Join(broken, "defaults.toml")); err != nil {
		t.Fatal(err)
	}
	if _, err = NewCase(root, "t3", broken); err == nil || !strings.Contains(err.Error(), "cannot read it") {
		t.Fatal(err)
	}
}

func TestNewCaseProjectAndIDErrors(t *testing.T) {
	root := t.TempDir()
	if _, err := NewCase(root, "t1", ""); err == nil || !strings.Contains(err.Error(), "no project.toml here") {
		t.Fatal(err)
	}
	put(t, root, "project.toml", "[tasks]\ntaskset = \"alw\"\npath = \"tasks\"\npractice = \"practice\"\nexam = \"exam\"\n")
	if _, err := NewCase(root, "t1", ""); err == nil || !strings.Contains(err.Error(), "taskset") || !strings.Contains(err.Error(), "--tasks DIR") {
		t.Fatal(err)
	}
	put(t, root, "project.toml", "[tasks]\npath = \" \"\n")
	if _, err := NewCase(root, "t1", ""); err == nil || !strings.Contains(err.Error(), "non-empty folder path") {
		t.Fatal(err)
	}
	put(t, root, "project.toml", "[tasks]\npath = \"tasks\"\npractice = []\n")
	for _, id := range []string{"../escape", "sub/task", ".hidden", "defaults.toml", ""} {
		if _, err := NewCase(root, id, filepath.Join(root, "fresh")); err == nil || !strings.Contains(err.Error(), "task id") {
			t.Fatalf("%q: %v", id, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, "fresh")); !os.IsNotExist(err) {
		t.Fatal("created tasks root for invalid id")
	}
	if _, err := NewCase(root, "t1", " \t "); err == nil || !strings.Contains(err.Error(), "expected a non-empty folder path") {
		t.Fatal(err)
	}
	put(t, root, "project.toml", "tasks = = broken\n")
	if _, err := NewCase(root, "t1", ""); err == nil || !strings.Contains(err.Error(), "TOML syntax error") {
		t.Fatal(err)
	}
}

func TestNewCaseNoOverwriteOrLinkedPaths(t *testing.T) {
	root := t.TempDir()
	tasks := filepath.Join(root, "tasks")
	if err := os.Mkdir(tasks, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(tasks, "existing-dir"), 0700); err != nil {
		t.Fatal(err)
	}
	put(t, tasks, "existing-file", "keep")
	if err := os.Symlink(filepath.Join(tasks, "existing-dir"), filepath.Join(tasks, "valid-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "missing-target"), filepath.Join(tasks, "dangling-link")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"existing-dir", "existing-file", "valid-link", "dangling-link"} {
		if _, err := NewCase(root, name, tasks); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if data, err := os.ReadFile(filepath.Join(tasks, "existing-file")); err != nil || string(data) != "keep" {
		t.Fatal(string(data), err)
	}
	if info, err := os.Lstat(filepath.Join(tasks, "valid-link")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatal("replaced valid link", info, err)
	}
	notDir := filepath.Join(root, "not-a-dir")
	put(t, root, "not-a-dir", "x")
	if _, err := NewCase(root, "t1", notDir); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatal(err)
	}
	realTasks := filepath.Join(root, "real-tasks")
	if err := os.Mkdir(realTasks, 0700); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(root, "tasks-link")
	if err := os.Symlink(realTasks, linkRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCase(root, "linked-root", filepath.Join(linkRoot, "subdir")); err == nil {
		t.Fatal("followed directory link")
	}
	if _, err := os.Lstat(filepath.Join(realTasks, "subdir")); !os.IsNotExist(err) {
		t.Fatal("wrote under linked directory")
	}
	put(t, root, "project.toml", "[tasks]\npath = '../outside'\n")
	if _, err := NewCase(root, "outside", ""); err == nil {
		t.Fatal("wrote outside project from config")
	}
	row, err := NewCase(root, "new", "relative")
	if err != nil {
		t.Fatal(err)
	}
	if row["folder"] != filepath.Join(root, "relative/new") {
		t.Fatal(row)
	}
}
