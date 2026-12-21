package project

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/identity"
	"harness-builder/internal/site"
)

func packageFixture(t *testing.T) (string, Object) {
	t.Helper()
	if py, err := exec.LookPath("python3"); err != nil || !filepath.IsAbs(py) {
		t.Skip("requires an absolute python3")
	} else {
		t.Setenv("HB_PROJECT_PYTHON", py)
	}
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("HB_SITE", "")
	for _, folder := range []string{"runtime/bin", "grading", "private/good", "private/bad"} {
		if err := os.MkdirAll(filepath.Join(root, folder), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"a", "b"} {
		put(t, root, "cases/"+id+"/instruction.md", "Check "+id)
		put(t, root, "cases/"+id+"/input/value.txt", id)
		put(t, root, "cases/"+id+"/private/limit", "10")
	}
	put(t, root, "config.json", "{}")
	pdWrite(t, root, "runtime/bin/runner", "#!/bin/sh\n", 0700)
	pdWrite(t, root, "grading/rules.md", "Report values above the limit.\n", 0600)
	pdWrite(t, root, "grading/grade.py", "print('{\"score\": 1}')\n", 0600)
	pdWrite(t, root, "private/good/out.json", `{"value":11,"over":true}`, 0600)
	pdWrite(t, root, "private/bad/out.json", `{"value":11,"over":false}`, 0600)
	if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}
	check := func() Object {
		return Object{"reference": "private/good", "wrong": "private/bad", "score": 1, "wrong_score": 0, "empty_score": 0}
	}
	return root, Object{
		"format": 2,
		"name":   "package",
		"agent": Object{
			"runtime": "runtime", "model": "solver",
			"command": []string{"bin/runner", "{harness}"}, "editable": []string{"config.json"},
		},
		"tasks": Object{"path": "cases", "practice": []string{"a"}, "exam": []string{"b"}},
		"evaluation": Object{
			"rule": "grading/rules.md", "command": []string{"python3", "grade.py"},
			"artifact": "out.json", "checks": Object{"a": check(), "b": check()},
		},
		"developer": Object{"product": "portable", "model": "dev", "hours": 0.75, "requests": 200},
	}
}

func parsePackage(t *testing.T, root string, draft Object) (*Project, error) {
	t.Helper()
	p, _, err := parseProject(root, "", encode(t, draft), 0, true)
	return p, err
}

func stagePackage(t *testing.T, root string, draft Object) (*Project, *TaskLayout, string) {
	t.Helper()
	p, err := parsePackage(t, root, draft)
	if err != nil || p == nil {
		t.Fatal(p, err)
	}
	layout, err := p.Layout()
	if err != nil {
		t.Fatal(err)
	}
	dest, err := layout.Stage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return p, layout, dest
}

func TestPackageRejectsMalformedGradingCommands(t *testing.T) {
	for _, command := range [][]string{
		{},
		{"python3", " "},
		{"python3"},
		{"python3", "-c", "pass"},
		{"python3", "../grade.py"},
		{"judge"},
		{"/bin/true"},
		{"./../runtime/bin/runner"},
		{"./rules.md"},
	} {
		name := strings.Join(command, "_")
		if name == "" {
			name = "empty"
		}
		t.Run(name, func(t *testing.T) {
			root, draft := packageFixture(t)
			draft["evaluation"].(Object)["command"] = command
			if p, err := parsePackage(t, root, draft); err == nil || p != nil {
				t.Fatalf("accepted grading command %q", command)
			}
		})
	}
}

func TestPackageRejectsMissingHarnessPlaceholder(t *testing.T) {
	for _, command := range [][]string{
		{"bin/runner"},
		{"bin/runner", "--flag"},
		{"{harness}", "arg"},
	} {
		root, draft := packageFixture(t)
		draft["agent"].(Object)["command"] = command
		if p, err := parsePackage(t, root, draft); err == nil || p != nil || !strings.Contains(err.Error(), "Include {harness}") {
			t.Fatalf("accepted agent command %q: %v", command, err)
		}
	}
}

func TestPackageRejectsOverlapAndLinks(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, root string, draft Object)
		want  string
	}{
		{"tasks-private", func(t *testing.T, root string, draft Object) {
			draft["tasks"].(Object)["path"] = "private"
		}, "overlapping project inputs"},
		{"editable-private", func(t *testing.T, root string, draft Object) {
			draft["agent"].(Object)["editable"] = []string{"private/good/"}
		}, "overlapping project inputs"},
		{"editable-input", func(t *testing.T, root string, draft Object) {
			draft["agent"].(Object)["editable"] = []string{"cases/a/input/"}
		}, "overlapping project inputs"},
		{"runtime-grading", func(t *testing.T, root string, draft Object) {
			draft["agent"].(Object)["runtime"] = "grading"
		}, "overlapping project inputs"},
		{"symlink-runtime", func(t *testing.T, root string, draft Object) {
			if err := os.Symlink(filepath.Join(root, "grading", "grade.py"), filepath.Join(root, "runtime", "leak")); err != nil {
				t.Fatal(err)
			}
		}, "not a regular file"},
		{"hardlink-runtime", func(t *testing.T, root string, draft Object) {
			if err := os.Link(filepath.Join(root, "grading", "grade.py"), filepath.Join(root, "runtime", "leak")); err != nil {
				t.Fatal(err)
			}
		}, "Keep linked files"},
		{"symlink-input", func(t *testing.T, root string, draft Object) {
			if err := os.Symlink(filepath.Join(root, "private", "good", "out.json"), filepath.Join(root, "cases", "a", "input", "leak")); err != nil {
				t.Fatal(err)
			}
		}, "not a regular file"},
		{"hardlink-input", func(t *testing.T, root string, draft Object) {
			if err := os.Link(filepath.Join(root, "private", "good", "out.json"), filepath.Join(root, "cases", "a", "input", "leak")); err != nil {
				t.Fatal(err)
			}
		}, "Keep linked files"},
		{"symlink-sample", func(t *testing.T, root string, draft Object) {
			real := filepath.Join(root, "private", "real")
			if err := os.Rename(filepath.Join(root, "private", "good"), real); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(real, filepath.Join(root, "private", "good")); err != nil {
				t.Fatal(err)
			}
		}, "missing or unsafe path"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, draft := packageFixture(t)
			test.setup(t, root, draft)
			if p, err := parsePackage(t, root, draft); err == nil || p != nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("accepted linked or overlapping input: %v", err)
			}
		})
	}
}

func TestPackageRejectsConflictingTasks(t *testing.T) {
	for _, test := range []struct {
		name  string
		setup func(t *testing.T, root string, draft Object)
		want  string
	}{
		{"duplicate-id", func(t *testing.T, root string, draft Object) {
			draft["tasks"].(Object)["exam"] = []string{"a"}
		}, "duplicate or invalid task ID"},
		{"group-split", func(t *testing.T, root string, draft Object) {
			draft["tasks"].(Object)["groups"] = Object{"a": "shared", "b": "shared"}
		}, "related tasks must be on one side"},
		{"shared-instruction", func(t *testing.T, root string, draft Object) {
			put(t, root, "cases/b/instruction.md", "Check a")
		}, "shared practice and exam instruction"},
		{"unknown-check", func(t *testing.T, root string, draft Object) {
			checks := draft["evaluation"].(Object)["checks"].(Object)
			checks["c"] = checks["a"]
		}, "Unknown task in evaluation.checks"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, draft := packageFixture(t)
			test.setup(t, root, draft)
			if p, err := parsePackage(t, root, draft); err == nil || p != nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("accepted conflicting tasks: %v", err)
			}
		})
	}
}

func TestPackageEmptyInputAllowed(t *testing.T) {
	root, draft := packageFixture(t)
	if err := os.Remove(filepath.Join(root, "cases", "b", "input", "value.txt")); err != nil {
		t.Fatal(err)
	}
	_, _, dest := stagePackage(t, root, draft)
	entries, err := os.ReadDir(filepath.Join(dest, "tasks", "b", "environment"))
	if err != nil || len(entries) != 0 {
		t.Fatal(entries, err)
	}
}

func TestPackageSparseChecks(t *testing.T) {
	root, draft := packageFixture(t)
	delete(draft["evaluation"].(Object)["checks"].(Object), "b")
	_, layout, dest := stagePackage(t, root, draft)
	if len(layout.Checks) != 1 || layout.Checks["a"] == nil || layout.Checks["b"] != nil {
		t.Fatal(layout.Checks)
	}
	if _, err := os.Lstat(filepath.Join(dest, "private", "b")); !os.IsNotExist(err) {
		t.Fatal("staged a private sample for an unchecked task", err)
	}
	if _, err := os.Lstat(filepath.Join(dest, "tasks", "b", "task.toml")); err != nil {
		t.Fatal(err)
	}
}

func TestPackageNestedStaging(t *testing.T) {
	root, draft := packageFixture(t)
	put(t, root, "cases/a/input/sub/value.txt", "nested")
	put(t, root, "cases/a/private/sub/limit", "10")
	put(t, root, "grading/nested/helper.txt", "helper")
	p, err := parsePackage(t, root, draft)
	if err != nil || p == nil {
		t.Fatal(p, err)
	}
	layout, err := p.Layout()
	if err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(t.TempDir(), "nested", "stage")
	if err := os.MkdirAll(parent, 0700); err != nil {
		t.Fatal(err)
	}
	dest, err := layout.Stage(parent)
	if err != nil || filepath.Dir(dest) != parent {
		t.Fatal(dest, err)
	}
	for name, want := range map[string]string{
		"tasks/a/instruction.md":                      "Check a",
		"tasks/a/environment/value.txt":               "a",
		"tasks/a/environment/sub/value.txt":           "nested",
		"tasks/a/tests/grading/rules.md":              "Report values above the limit.\n",
		"tasks/a/tests/grading/grade.py":              "print('{\"score\": 1}')\n",
		"tasks/a/tests/grading/nested/helper.txt":     "helper",
		"tasks/a/tests/case/limit":                    "10",
		"tasks/a/tests/case/sub/limit":                "10",
		"private/a/reference/artifacts/work/out.json": `{"value":11,"over":true}`,
		"private/a/wrong/artifacts/work/out.json":     `{"value":11,"over":false}`,
	} {
		got, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil || string(got) != want {
			t.Fatalf("%s = %q, %v", name, got, err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(dest, "tasks", "a", "tests", "grading.json"))
	if err != nil {
		t.Fatal(err)
	}
	settings, err := identity.Decode(raw)
	if err != nil || settings.(Object)["artifact"] != "out.json" || len(settings.(Object)["command"].([]any)) != 2 {
		t.Fatal(string(raw), err)
	}
	if len(p.Cases) != 2 || layout.Tasks["a"] == nil || layout.Tasks["b"] == nil || layout.Checks["b"] == nil {
		t.Fatal(p.Cases, layout.Tasks, layout.Checks)
	}
}
