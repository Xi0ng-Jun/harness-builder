package project

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"harness-builder/internal/site"
)

func pdWrite(t *testing.T, root, name, content string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverPackageFiles(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("HB_SITE", "")
	pdWrite(t, root, "runtime/main.sh", "#!/bin/sh\n", 0700)
	pdWrite(t, root, "runtime/notes.txt", "notes", 0600)
	pdWrite(t, root, "runtime/.hidden", "hidden", 0700)
	pdWrite(t, root, "runtime/bin/worker", "#!/bin/sh\n", 0700)
	pdWrite(t, root, "runtime/bin/not-exec", "data", 0600)
	if err := os.Symlink("main.sh", filepath.Join(root, "runtime", "link")); err != nil {
		t.Fatal(err)
	}
	pdWrite(t, root, "grading/rules.md", "Score it.\n", 0600)
	pdWrite(t, root, "grading/extra.MD", "Another rule", 0600)
	pdWrite(t, root, "grading/blank.txt", " \n\t\r\v\f", 0600)
	pdWrite(t, root, "grading/grade.py", "print(1)\n", 0600)
	pdWrite(t, root, "grading/run.sh", "#!/bin/sh\n", 0700)
	pdWrite(t, root, "private/good/out.json", "{}", 0600)
	pdWrite(t, root, "private/bad/out.json", "{}", 0600)
	pdWrite(t, root, "private/bad/other.json", "{}", 0600)
	pdWrite(t, root, "private/.hidden/out.json", "{}", 0600)
	pdWrite(t, root, "cases/a/instruction.md", "Do a", 0600)
	pdWrite(t, root, "cases/a/input/value.txt", "1", 0600)
	pdWrite(t, root, "cases/b/instruction.md", "Do b", 0600)
	pdWrite(t, root, "cases/b/input/value.txt", "2", 0600)
	pdWrite(t, root, "cases/bad name/instruction.md", "Hidden", 0600)
	pdWrite(t, root, "cases/.hidden/instruction.md", "Hidden", 0600)
	pdWrite(t, root, "config/key.txt", "x", 0600)
	pdWrite(t, root, "config.json", "{}", 0600)
	pdWrite(t, root, "prompt.txt", "prompt", 0600)
	pdWrite(t, root, "settings.toml", "x = 1\n", 0600)
	pdWrite(t, root, "notes.md", "notes", 0600)
	pdWrite(t, root, "plugins/a.txt", "a", 0600)
	pdWrite(t, root, "prompts/a.txt", "a", 0600)
	if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}

	row, err := DiscoverPackage(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if row["stage"] != "connect" || row["created"] != false || row["ready"] != false || row["next_action"] != "confirm_inputs" {
		t.Fatal(row)
	}
	if issues := row["issues"].([]Object); len(issues) != 0 {
		t.Fatal(issues)
	}
	if !slices.Equal(row["cases"].([]string), []string{"a", "b"}) {
		t.Fatal(row["cases"])
	}
	candidates := row["candidates"].(Object)
	check := func(key string, want []string) {
		t.Helper()
		got, ok := candidates[key].([]string)
		if !ok || !slices.Equal(got, want) {
			t.Fatalf("candidates[%s] = %#v, want %#v", key, candidates[key], want)
		}
	}
	check("programs", []string{"main.sh", "bin/worker"})
	check("rules", []string{"grading/extra.MD", "grading/rules.md"})
	check("graders", []string{"grade.py", "run.sh"})
	check("samples", []string{"private/bad/other.json", "private/bad/out.json", "private/good/out.json"})
	check("artifacts", []string{"out.json"})
	check("editable", []string{"config/", "config.json", "plugins/", "prompt.txt", "prompts/", "settings.toml"})

	draft := row["draft"].(Object)
	if draft["format"] != int64(2) || draft["name"] != filepath.Base(root) {
		t.Fatal(draft)
	}
	agent := draft["agent"].(Object)
	if agent["runtime"] != "runtime" || agent["model"] != "" || agent["command"].([]string) == nil || len(agent["command"].([]string)) != 0 || agent["editable"].([]string) == nil || len(agent["editable"].([]string)) != 0 {
		t.Fatal(agent)
	}
	tasks := draft["tasks"].(Object)
	if tasks["path"] != "cases" || tasks["practice"].([]string) == nil || len(tasks["practice"].([]string)) != 0 || tasks["exam"].([]string) == nil || len(tasks["exam"].([]string)) != 0 {
		t.Fatal(tasks)
	}
	evaluation := draft["evaluation"].(Object)
	if evaluation["rule"] != "" || evaluation["artifact"] != "" || evaluation["command"].([]string) == nil || len(evaluation["command"].([]string)) != 0 || len(evaluation["checks"].(Object)) != 0 {
		t.Fatal(evaluation)
	}
	developer := draft["developer"].(Object)
	if developer["product"] != "portable" || developer["model"] != "" || developer["method"] != "default" || developer["hours"] != 0.75 || developer["requests"] != int64(200) {
		t.Fatal(developer)
	}
	wantSite, err := filepath.EvalSymlinks(filepath.Join(root, "site.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if row["site"] != wantSite {
		t.Fatal(row["site"], wantSite)
	}
	sampleFields := row["sample_fields"].(Object)
	if sampleFields["reference"] != "" || sampleFields["wrong"] != "" || sampleFields["score"] != nil || sampleFields["wrong_score"] != nil || sampleFields["empty_score"] != nil {
		t.Fatal(sampleFields)
	}
	if !slices.Equal(row["requires_confirmation"].([]string), []string{"evaluation", "agent.command", "agent.editable", "tasks", "agent.model", "developer"}) {
		t.Fatal(row["requires_confirmation"])
	}
	if _, err := os.Lstat(filepath.Join(root, "project.toml")); !os.IsNotExist(err) {
		t.Fatal("wrote a project during discovery", err)
	}
}

func TestDiscoverPackageRejectsLinkedFolders(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("HB_SITE", "")
	pdWrite(t, root, "real-runtime/run", "#!/bin/sh\n", 0700)
	pdWrite(t, root, "real-runtime/bin/worker", "#!/bin/sh\n", 0700)
	if err := os.Symlink("real-runtime", filepath.Join(root, "runtime")); err != nil {
		t.Fatal(err)
	}
	pdWrite(t, root, "real-grading/rules.md", "Score", 0600)
	pdWrite(t, root, "real-grading/grade.py", "print(1)", 0600)
	if err := os.Symlink("real-grading", filepath.Join(root, "grading")); err != nil {
		t.Fatal(err)
	}
	row, err := DiscoverPackage(root, "")
	if err != nil {
		t.Fatal(err)
	}
	candidates := row["candidates"].(Object)
	for _, key := range []string{"programs", "rules", "graders"} {
		if got := candidates[key].([]string); len(got) != 0 {
			t.Fatalf("candidates[%s] = %#v", key, got)
		}
	}
	issues := row["issues"].([]Object)
	if len(issues) == 0 || issues[0]["code"] != "SCORING_RULE_REQUIRED" || issues[0]["path"] != "evaluation.rule" || issues[0]["requires_user"] != true {
		t.Fatal(issues)
	}
	if row["next_action"] != "request_scoring_rule" {
		t.Fatal(row["next_action"])
	}
	if row["site"] != nil || row["draft"].(Object)["developer"].(Object)["product"] != "claude-code" {
		t.Fatal(row["site"], row["draft"])
	}
}

func TestDiscoverPackageAdapterRequired(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("HB_SITE", "")
	pdWrite(t, root, "score.py", "print(1)", 0600)
	row, err := DiscoverPackage(root, "")
	if err != nil {
		t.Fatal(err)
	}
	issues := row["issues"].([]Object)
	if len(issues) == 0 || issues[0]["code"] != "ADAPTER_REQUIRED" || issues[0]["path"] != "evaluation.rule" || issues[0]["requires_user"] != false {
		t.Fatal(issues)
	}
	if row["next_action"] != "complete_inputs" {
		t.Fatal(row["next_action"])
	}
}

func TestDiscoverPackageInputIssues(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("HB_SITE", "")
	pdWrite(t, root, "runtime/run", "#!/bin/sh\n", 0700)
	pdWrite(t, root, "grading/rules.md", "Score", 0600)
	pdWrite(t, root, "grading/grade.py", "print(1)", 0600)
	pdWrite(t, root, "private/only/other.json", "{}", 0600)
	pdWrite(t, root, "cases/a/instruction.md", "Do a", 0600)
	pdWrite(t, root, "b.md", "linked", 0600)
	if err := os.MkdirAll(filepath.Join(root, "cases", "b"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../b.md", filepath.Join(root, "cases", "b", "instruction.md")); err != nil {
		t.Fatal(err)
	}
	pdWrite(t, root, "cases/c/instruction.md", "Do c", 0600)
	pdWrite(t, root, "real-input/value.txt", "x", 0600)
	if err := os.Symlink("../../real-input", filepath.Join(root, "cases", "c", "input")); err != nil {
		t.Fatal(err)
	}
	if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}
	row, err := DiscoverPackage(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(row["cases"].([]string), []string{"a", "c"}) {
		t.Fatal(row["cases"])
	}
	if got := row["candidates"].(Object)["artifacts"].([]string); len(got) != 0 {
		t.Fatal(got)
	}
	issues := row["issues"].([]Object)
	if len(issues) != 3 {
		t.Fatal(issues)
	}
	for i, want := range []struct{ code, path string }{
		{"PROGRAM_INPUT_REQUIRED", "evaluation.checks"},
		{"INPUT_REQUIRED", "cases/a/input"},
		{"INPUT_REQUIRED", "cases/c/input"},
	} {
		if issues[i]["code"] != want.code || issues[i]["path"] != want.path || issues[i]["requires_user"] != false {
			t.Fatal(issues[i])
		}
	}
	if row["next_action"] != "complete_inputs" {
		t.Fatal(row["next_action"])
	}
}

func TestDiscoverPackageEmptyRoot(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "bad name")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", parent)
	t.Setenv("HB_SITE", "")
	row, err := DiscoverPackage(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if row["next_action"] != "request_scoring_rule" || row["site"] != nil {
		t.Fatal(row)
	}
	issues := row["issues"].([]Object)
	wantCodes := []string{"SCORING_RULE_REQUIRED", "PROGRAM_INPUT_REQUIRED", "PROGRAM_INPUT_REQUIRED", "PROGRAM_INPUT_REQUIRED", "TASKS_REQUIRED", "SITE_REQUIRED"}
	wantPaths := []string{"evaluation.rule", "agent.command", "evaluation.command", "evaluation.checks", "tasks.path", "site.toml"}
	if len(issues) != len(wantCodes) {
		t.Fatal(issues)
	}
	for i := range wantCodes {
		if issues[i]["code"] != wantCodes[i] || issues[i]["path"] != wantPaths[i] || issues[i]["requires_user"] != (i == 0) {
			t.Fatal(issues[i])
		}
	}
	if cases, ok := row["cases"].([]string); !ok || cases == nil || len(cases) != 0 {
		t.Fatal(row["cases"])
	}
	candidates := row["candidates"].(Object)
	for _, key := range []string{"programs", "rules", "graders", "samples", "artifacts", "editable"} {
		if got, ok := candidates[key].([]string); !ok || got == nil || len(got) != 0 {
			t.Fatalf("candidates[%s] = %#v", key, candidates[key])
		}
	}
	draft := row["draft"].(Object)
	if draft["format"] != int64(2) || draft["name"] != "experiment" {
		t.Fatal(draft)
	}
	agent := draft["agent"].(Object)
	if agent["runtime"] != "runtime" || agent["model"] != "" || agent["command"].([]string) == nil || len(agent["command"].([]string)) != 0 || agent["editable"].([]string) == nil || len(agent["editable"].([]string)) != 0 {
		t.Fatal(agent)
	}
	tasks := draft["tasks"].(Object)
	if tasks["path"] != "cases" || tasks["practice"].([]string) == nil || len(tasks["practice"].([]string)) != 0 || tasks["exam"].([]string) == nil || len(tasks["exam"].([]string)) != 0 {
		t.Fatal(tasks)
	}
	evaluation := draft["evaluation"].(Object)
	if evaluation["rule"] != "" || evaluation["artifact"] != "" || evaluation["command"].([]string) == nil || len(evaluation["command"].([]string)) != 0 || evaluation["checks"].(Object) == nil || len(evaluation["checks"].(Object)) != 0 {
		t.Fatal(evaluation)
	}
	developer := draft["developer"].(Object)
	if developer["product"] != "claude-code" || developer["model"] != "" || developer["method"] != "default" || developer["hours"] != 0.75 || developer["requests"] != int64(200) {
		t.Fatal(developer)
	}
	sampleFields := row["sample_fields"].(Object)
	if sampleFields["reference"] != "" || sampleFields["wrong"] != "" || sampleFields["score"] != nil || sampleFields["wrong_score"] != nil || sampleFields["empty_score"] != nil {
		t.Fatal(sampleFields)
	}
	if !slices.Equal(row["requires_confirmation"].([]string), []string{"evaluation", "agent.command", "agent.editable", "tasks", "agent.model", "developer"}) {
		t.Fatal(row["requires_confirmation"])
	}
}

func TestDiscoverPackageInvalidSite(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("HB_SITE", "")
	pdWrite(t, root, "site.toml", "backend = \"legacy\"\n", 0600)
	if _, err := DiscoverPackage(root, ""); err == nil {
		t.Fatal("expected invalid site error")
	}
}
