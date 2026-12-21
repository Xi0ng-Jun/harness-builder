package project

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"harness-builder/internal/site"
)

func assessSite(t *testing.T, root string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HB_SITE", "")
	if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}
}

func assessDraft() Object {
	return Object{
		"agent":      Object{"product": "portable", "model": "solver"},
		"tasks":      Object{"path": "tasks", "practice": []string{"b"}, "exam": []string{"a"}},
		"developer":  Object{"product": "portable", "model": "developer"},
		"evaluation": Object{"rule": "rules.md"},
	}
}

func TestAssessCompleteAndHarbor(t *testing.T) {
	root := t.TempDir()
	assessSite(t, root)
	put(t, root, "rules.md", "Score exactly.\n")
	put(t, root, "tasks/a/instruction.md", "A")
	put(t, root, "tasks/b/instruction.md", "B")
	put(t, root, "tasks/a/task.toml", "x")
	put(t, root, "tasks/a/tests/test.sh", "exit 1")
	put(t, root, "tasks/b/task.toml", "x")
	put(t, root, "tasks/b/tests/test.sh", "exit 1")
	row, err := Assess(root, "", assessDraft())
	if err != nil {
		t.Fatal(err)
	}
	if row["schema_version"] != 1 || row["stage"] != "intake" || row["ready"] != false || row["plan_id"] != nil || row["evaluation_id"] != nil || row["next_action"] != "plan" {
		t.Fatal(row)
	}
	if !slices.Equal(row["cases"].([]string), []string{"a", "b"}) || len(row["issues"].([]Object)) != 0 {
		t.Fatal(row)
	}
	draft := assessDraft()
	delete(draft["evaluation"].(Object), "rule")
	row, err = Assess(root, "", draft)
	if err != nil || row["next_action"] != "plan" || len(row["issues"].([]Object)) != 0 {
		t.Fatal(row, err)
	}
}

func TestAssessRuleEarlyReturn(t *testing.T) {
	root := t.TempDir()
	assessSite(t, root)
	put(t, root, "tasks/a/instruction.md", "A")
	for _, rule := range []any{nil, "", " \n\t", "missing.md", "tasks"} {
		draft := assessDraft()
		draft["evaluation"].(Object)["rule"] = rule
		row, err := Assess(root, "", draft)
		if err != nil {
			t.Fatal(rule, err)
		}
		issues := row["issues"].([]Object)
		message := "Specify a nonempty scoring rule file."
		if rule == nil {
			message = "Provide the user scoring standard with --rule FILE."
		}
		if row["stage"] != "evaluation" || row["next_action"] != "request_scoring_rule" || len(issues) != 1 ||
			issues[0]["code"] != "SCORING_RULE_REQUIRED" || issues[0]["path"] != "evaluation.rule" ||
			issues[0]["message"] != message || issues[0]["requires_user"] != true ||
			!slices.Equal(row["cases"].([]string), []string{"a"}) {
			t.Fatal(rule, row)
		}
	}
	draft := assessDraft()
	delete(draft["evaluation"].(Object), "rule")
	put(t, root, "tasks/a/task.toml", "x")
	put(t, root, "tasks/a/tests/test.sh", "x")
	draft["tasks"].(Object)["practice"] = []any{"a"}
	draft["tasks"].(Object)["exam"] = []any{"a"}
	row, err := Assess(root, "", draft)
	if err != nil || len(row["issues"].([]Object)) != 0 {
		t.Fatal(row, err)
	}
	draft["agent"].(Object)["runtime"] = ""
	row, err = Assess(root, "", draft)
	if err != nil || row["issues"].([]Object)[0]["code"] != "SCORING_RULE_REQUIRED" ||
		row["issues"].([]Object)[0]["message"] != "Provide the user scoring standard with --rule FILE." {
		t.Fatal(row, err)
	}
}

func TestAssessFileProgramAndSamples(t *testing.T) {
	root := t.TempDir()
	assessSite(t, root)
	put(t, root, "rules.md", "Score.")
	put(t, root, "tasks/a/instruction.md", "A")
	draft := Object{
		"agent":      Object{"runtime": "runtime/app.py", "model": "solver"},
		"tasks":      Object{"path": "tasks", "practice": []any{"a"}, "exam": []any{"a"}},
		"developer":  Object{"product": "portable", "model": "developer"},
		"evaluation": Object{"rule": "rules.md", "command": []string{"python3", "score.py"}, "artifact": "result.json"},
	}
	row, err := Assess(root, "", draft)
	if err != nil {
		t.Fatal(err)
	}
	issues := row["issues"].([]Object)
	if len(issues) != 3 || issues[0]["code"] != "SAMPLES_REQUIRED" || issues[0]["path"] != "evaluation.checks" || issues[0]["requires_user"] != true {
		t.Fatal(issues)
	}
	for i, key := range []string{"agent.command", "agent.editable"} {
		if issues[i+1]["code"] != "PROGRAM_INPUT_REQUIRED" || issues[i+1]["path"] != key ||
			issues[i+1]["message"] != "Specify "+key+" for the file program." || issues[i+1]["requires_user"] != false {
			t.Fatal(issues)
		}
	}
	draft["agent"].(Object)["command"] = []string{"app.py"}
	draft["agent"].(Object)["editable"] = []string{"prompt.txt"}
	grading := draft["evaluation"].(Object)
	grading["checks"] = Object{
		"b": Object{"reference": "private/b", "wrong": "private/w", "score": int64(1), "wrong_score": 0.5, "empty_score": 0},
		"a": Object{"reference": "", "wrong": "private/w", "score": true, "wrong_score": math.NaN(), "empty_score": math.Inf(1)},
		"c": "bad",
	}
	row, err = Assess(root, "", draft)
	if err != nil {
		t.Fatal(err)
	}
	issues = row["issues"].([]Object)
	if len(issues) != 9 {
		t.Fatal(issues)
	}
	want := []struct {
		path, message string
		user          bool
	}{
		{"evaluation.checks.a.reference", "Specify a private sample folder.", false},
		{"evaluation.checks.a.score", "Confirm the expected numeric score.", true},
		{"evaluation.checks.a.wrong_score", "Confirm the expected numeric score.", true},
		{"evaluation.checks.a.empty_score", "Confirm the expected numeric score.", true},
		{"evaluation.checks.c.reference", "Specify a private sample folder.", false},
		{"evaluation.checks.c.wrong", "Specify a private sample folder.", false},
		{"evaluation.checks.c.score", "Confirm the expected numeric score.", true},
		{"evaluation.checks.c.wrong_score", "Confirm the expected numeric score.", true},
		{"evaluation.checks.c.empty_score", "Confirm the expected numeric score.", true},
	}
	for i, item := range want {
		if issues[i]["code"] != "SAMPLE_FIELD_REQUIRED" || issues[i]["path"] != item.path || issues[i]["message"] != item.message || issues[i]["requires_user"] != item.user {
			t.Fatal(i, issues[i])
		}
	}
}

func TestAssessIssuesAndProducts(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("HB_SITE", "")
	draft := Object{
		"agent":      Object{"model": "<choose>"},
		"tasks":      Object{"path": " tasks ", "practice": []string{}, "exam": "yes"},
		"developer":  Object{"model": "developer"},
		"evaluation": Object{"rule": "missing"},
	}
	row, err := Assess(root, "", draft)
	if err != nil {
		t.Fatal(err)
	}
	if row["next_action"] != "request_scoring_rule" {
		t.Fatal(row)
	}
	put(t, root, "rules.md", "Score.")
	draft["evaluation"].(Object)["rule"] = "rules.md"
	row, err = Assess(root, "", draft)
	if err != nil {
		t.Fatal(err)
	}
	issues := row["issues"].([]Object)
	want := []string{"TASKS_REQUIRED", "SPLIT_REQUIRED", "AGENT_REQUIRED", "SITE_REQUIRED", "SETTING_REQUIRED", "SETTING_REQUIRED"}
	if len(issues) != len(want) {
		t.Fatal(issues)
	}
	for i, code := range want {
		if issues[i]["code"] != code {
			t.Fatal(i, issues)
		}
	}
	if issues[0]["message"] != "Add cases with instruction.md under  tasks ." || issues[2]["path"] != "agent.product" ||
		issues[4]["path"] != "agent.model" || issues[5]["path"] != "developer.product" {
		t.Fatal(issues)
	}
	put(t, root, "tasks/c/instruction.md", "C")
	put(t, root, "tasks/x/instruction.md", "X")
	if err := os.Symlink(filepath.Join(root, "tasks", "x"), filepath.Join(root, "tasks", "link")); err != nil {
		t.Fatal(err)
	}
	put(t, root, "site.toml", `backend="trusted-native"
reserve_seconds=1
stop_grace_seconds=10
[models]
upstream_url="${SERVICE_URL}"
upstream_key_env="KEY"
[developer]
args=[]
[products.portable]
builtin=true
[products.dsh]
path="missing/dsh"
`)
	draft["tasks"].(Object)["path"] = "tasks"
	draft["tasks"].(Object)["practice"] = []string{"c"}
	draft["tasks"].(Object)["exam"] = []string{"x"}
	draft["agent"] = Object{"product": "dsh", "model": "solver"}
	draft["developer"] = Object{"product": "unknown", "model": "developer"}
	row, err = Assess(root, "", draft)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(row["cases"].([]string), []string{"c", "x"}) {
		t.Fatal(row)
	}
	issues = row["issues"].([]Object)
	if len(issues) != 2 || issues[0]["code"] != "PRODUCT_REQUIRED" || issues[0]["path"] != "site.products.dsh.path" ||
		!strings.Contains(issues[0]["message"].(string), "Install dsh at ") ||
		issues[1]["path"] != "site.products" {
		t.Fatal(issues)
	}
}

func TestAssessBoundariesAndLinks(t *testing.T) {
	for _, key := range []string{"agent", "tasks", "developer", "evaluation"} {
		data := assessDraft()
		data[key] = "bad"
		if _, err := Assess(t.TempDir(), "", data); err == nil || err.Error() != "["+key+"] must be a table" {
			t.Fatal(key, err)
		}
	}
	for _, path := range []any{nil, "", " ", int64(1), true} {
		data := assessDraft()
		data["tasks"].(Object)["path"] = path
		if _, err := Assess(t.TempDir(), "", data); err == nil || err.Error() != "[tasks] path must be a folder name" {
			t.Fatal(path, err)
		}
	}
	root, outside := t.TempDir(), t.TempDir()
	assessSite(t, root)
	put(t, outside, "secret/instruction.md", "secret")
	put(t, outside, "rule.md", "outside rule")
	if err := os.Symlink(filepath.Join(outside, "secret"), filepath.Join(root, "tasks")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "rule.md"), filepath.Join(root, "rules.md")); err != nil {
		t.Fatal(err)
	}
	draft := assessDraft()
	row, err := Assess(root, "", draft)
	if err != nil {
		t.Fatal(err)
	}
	if len(row["cases"].([]string)) != 0 || row["issues"].([]Object)[0]["code"] != "SCORING_RULE_REQUIRED" {
		t.Fatal(row)
	}
	if err := os.Remove(filepath.Join(root, "tasks")); err != nil {
		t.Fatal(err)
	}
	put(t, root, "tasks/a/instruction.md", "A")
	if err := os.MkdirAll(filepath.Join(root, "tasks", "a", "tests"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "rules.md")); err != nil {
		t.Fatal(err)
	}
	put(t, root, "rules.md", "Score.")
	if err := os.Symlink(filepath.Join(outside, "rule.md"), filepath.Join(root, "tasks", "a", "task.toml")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "rule.md"), filepath.Join(root, "tasks", "a", "tests", "test.sh")); err != nil {
		t.Fatal(err)
	}
	row, err = Assess(root, "", draft)
	if err != nil || !slices.Equal(row["cases"].([]string), []string{"a"}) || len(row["issues"].([]Object)) != 0 {
		t.Fatal(row, err)
	}
	draft["tasks"].(Object)["path"] = "../outside"
	row, err = Assess(root, "", draft)
	if err != nil || len(row["cases"].([]string)) != 0 || row["issues"].([]Object)[0]["code"] != "TASKS_REQUIRED" {
		t.Fatal(row, err)
	}
}
