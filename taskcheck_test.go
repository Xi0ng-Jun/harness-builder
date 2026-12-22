package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"

	"harness-builder/internal/scenario"
	"harness-builder/internal/site"
)

// Mirrors tests/test_tasks_check_run.py and the setup cases of
// tests/test_project_setup.py with a native file project instead of Harbor.

const checkGrader = `#!/bin/sh
ans=""
if [ -f "$HB_SUBMISSION_DIR/answer.txt" ]; then read -r ans < "$HB_SUBMISSION_DIR/answer.txt"; fi
case "$ans" in
ok) echo '{"score": 1}' ;;
half) echo '{"score": 0.5}' ;;
*) echo '{"score": 0}' ;;
esac
`

const checkProject = `format = 2
name = "check"

[tasks]
path = "cases"
practice = ["p1", "p2"]
exam = ["e1"]

[agent]
runtime = "runtime"
model = "offline"
command = ["bin/agent", "{harness}"]
editable = ["config.json"]
hours_per_task = 0.05

[evaluation]
rule = "grading/rules.md"
command = ["./grade"]
artifact = "answer.txt"

[evaluation.checks.p1]
reference = "private/good"
wrong = "private/bad"
score = 1
wrong_score = 0
empty_score = 0

[evaluation.checks.e1]
reference = "private/good"
wrong = "private/bad"
score = 1
wrong_score = WRONG_SCORE
empty_score = 0

[materials]
paths = ["materials"]

[developer]
product = "portable"
model = "offline"
hours = 0.05
requests = 10
`

func checkFixture(t *testing.T, e1Wrong string) string {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", root)
	t.Setenv("HB_SITE", "")
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	files := map[string]string{
		"config.json": "{}", "grading/rules.md": "Answer ok.\n", "private/good/answer.txt": "ok",
		"private/bad/answer.txt": "no", "materials/notes.md": "notes",
	}
	for _, id := range []string{"p1", "p2", "e1"} {
		files["cases/"+id+"/instruction.md"] = "Write ok to answer.txt for " + id + ".\n"
		files["cases/"+id+"/input/input.txt"] = id
	}
	for rel, body := range files {
		putFile(t, root, rel, body, 0600)
	}
	putFile(t, root, "grading/grade", checkGrader, 0700)
	putFile(t, root, "runtime/bin/agent", "#!/bin/sh\necho agent 1.0\n", 0700)
	putFile(t, root, "project.toml", strings.Replace(checkProject, "WRONG_SCORE", e1Wrong, 1), 0600)
	if _, err := site.Prepare(root, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}
	return root
}

func putFile(t *testing.T, root, rel, body string, mode os.FileMode) {
	t.Helper()
	path := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// runTasks runs a tasks/setup command and returns its exit code, stdout and stderr.
func runTasks(t *testing.T, jsonMode bool, args ...string) (int, string, string) {
	t.Helper()
	outR, outW, _ := os.Pipe()
	errR, errW, _ := os.Pipe()
	outC, errC := make(chan string), make(chan string)
	go func() { b, _ := io.ReadAll(outR); outC <- string(b) }()
	go func() { b, _ := io.ReadAll(errR); errC <- string(b) }()
	oldOut, oldErr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = outW, errW
	code, handled := tasksCLI(args, "", jsonMode)
	os.Stdout, os.Stderr = oldOut, oldErr
	outW.Close()
	errW.Close()
	stdout, stderr := <-outC, <-errC
	if !handled {
		t.Fatalf("%v not handled", args)
	}
	return code, stdout, stderr
}

func checkRun(t *testing.T, code int, args ...string) ([]string, string) {
	t.Helper()
	got, out, errText := runTasks(t, false, append([]string{"tasks", "check", "--run"}, args...)...)
	if got != code {
		t.Fatalf("%v: exit %d, want %d\nstdout: %s\nstderr: %s", args, got, code, out, errText)
	}
	return strings.Split(strings.TrimRight(out, "\n"), "\n"), errText
}

func readSummary(t *testing.T, out string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(out, "summary.json"))
	if err != nil {
		t.Fatal(err)
	}
	var summary map[string]any
	if err = json.Unmarshal(raw, &summary); err != nil {
		t.Fatal(err)
	}
	return summary
}

func TestTaskCheckEveryTaskRunsAndEachFailureSaysWhere(t *testing.T) {
	root := checkFixture(t, "0.5")
	lines, errText := checkRun(t, 1)
	if errText != "" {
		t.Fatal(errText)
	}
	out := strings.TrimPrefix(lines[0], "results: ")
	if filepath.Dir(out) != filepath.Join(root, "task-check") || !regexp.MustCompile(`^\d{8}T\d{6}Z$`).MatchString(filepath.Base(out)) {
		t.Fatal(lines[0])
	}
	want := []string{
		"ok       practice  p1  reference 1  nop 0  replay 1  wrong 0  product ok",
		"PROBLEM  practice  p2  not run: this task has no reference sample; check this task alone with --run --reference DIR --score N",
	}
	if lines[1] != want[0] || lines[2] != want[1] {
		t.Fatalf("%q", lines)
	}
	if !strings.HasPrefix(lines[3], "PROBLEM  exam      e1  reference 1  nop 0  replay 1  wrong 0  product ok  failed at wrong: wrong: expected 0.5, got 0 (see e1/result.json)") {
		t.Fatalf("%q", lines[3])
	}
	if lines[4] != "3 tasks, 2 with problems; details in "+out {
		t.Fatal(lines[4])
	}
	summary := readSummary(t, out)
	if summary["project"] != filepath.Join(root, "project.toml") || summary["scenario"] != nil || summary["reference"] != nil {
		t.Fatal(summary)
	}
	tasks := summary["tasks"].([]any)
	first, last := tasks[0].(map[string]any), tasks[2].(map[string]any)
	if first["ok"] != true || first["passed"] != true || first["product"] != "ok" || last["ok"] != false || last["step"] != "wrong" {
		t.Fatal(tasks)
	}
	if _, err := os.Stat(filepath.Join(out, "p1", "result.json")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".hb")); !os.IsNotExist(err) {
		t.Fatal("tasks check must not create experiment state", err)
	}
}

func TestTaskCheckNamedTaskOutAndMaterials(t *testing.T) {
	root := checkFixture(t, "0")
	mine := filepath.Join(t.TempDir(), "mine")
	lines, _ := checkRun(t, 0, "p1", "--out", mine)
	want := []string{"results: " + mine, "ok       practice  p1  reference 1  nop 0  replay 1  wrong 0  product ok", "1 tasks, 0 with problems; details in " + mine}
	if strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%q", lines)
	}
	if tasks := readSummary(t, mine)["tasks"].([]any); len(tasks) != 1 || tasks[0].(map[string]any)["id"] != "p1" {
		t.Fatal(tasks)
	}
	if _, errText := checkRun(t, 1, "p1", "--out="+mine); !strings.Contains(errText, "is not empty") {
		t.Fatal(errText)
	}
	// The results hold exam tasks' reference outputs: not inside the materials ...
	if _, errText := checkRun(t, 1, "p1", "--out", filepath.Join(root, "materials/check")); !strings.Contains(errText, "materials") || !strings.Contains(errText, "the task check results") {
		t.Fatal(errText)
	}
	if _, err := os.Stat(filepath.Join(root, "materials/check")); !os.IsNotExist(err) {
		t.Fatal("results folder created inside materials")
	}
	// ... and the materials not inside the default results folder.
	putFile(t, root, "task-check/old/x", "x", 0600)
	raw, _ := os.ReadFile("project.toml")
	putFile(t, root, "project.toml", strings.Replace(string(raw), `paths = ["materials"]`, `paths = ["task-check/old"]`, 1), 0600)
	if code, _, errText := runTasks(t, false, "tasks", "check"); code != 1 || (!strings.Contains(errText, "the task check results") && !strings.Contains(errText, "task-check")) {
		t.Fatal(code, errText)
	}
	// JSON mode reports one object with the results folder and rows.
	putFile(t, root, "project.toml", string(raw), 0600)
	code, stdout, _ := runTasks(t, true, "tasks", "check", "--run", "p1", "e1")
	var row map[string]any
	if code != 0 || json.Unmarshal([]byte(stdout), &row) != nil || row["ready"] != true || row["bad"] != float64(0) || row["results"] == nil {
		t.Fatal(code, stdout)
	}
}

func TestTaskCheckChangedProjectAsksForSetup(t *testing.T) {
	root := checkFixture(t, "0")
	if code, out, errText := runTasks(t, false, "setup"); code != 0 || !strings.Contains(out, "(new)") {
		t.Fatal(code, out, errText)
	}
	raw, _ := os.ReadFile("project.toml")
	putFile(t, root, "project.toml", string(raw)+"\n# edited\n", 0600)
	if _, errText := checkRun(t, 1, "p1"); !strings.Contains(errText, "changed since the last setup; run hb-host setup again") {
		t.Fatal(errText)
	}
	if code, out, _ := runTasks(t, false, "setup"); code != 0 || !strings.Contains(out, "(rebuilt)") {
		t.Fatal(code, out)
	}
	putFile(t, root, "cases/p1/instruction.md", "revised", 0600)
	if _, errText := checkRun(t, 1, "p1"); !strings.Contains(errText, "task p1") || !strings.Contains(errText, "run hb-host setup again") {
		t.Fatal(errText)
	}
	if _, err := os.Stat(filepath.Join(root, "task-check")); !os.IsNotExist(err) {
		t.Fatal("refused check created a results folder")
	}
	// A current scenario is recorded in the summary.
	putFile(t, root, "cases/p1/instruction.md", "Write ok to answer.txt for p1.\n", 0600)
	out := filepath.Join(t.TempDir(), "r")
	checkRun(t, 0, "p1", "--out", out)
	if readSummary(t, out)["scenario"] != filepath.Join(root, "scenario") {
		t.Fatal(readSummary(t, out))
	}
}

func TestTaskCheckWithoutSetupRunsOnFreshStaging(t *testing.T) {
	checkFixture(t, "0")
	// Deliberate difference: native checks stage privately, so setup is optional.
	checkRun(t, 0, "p1")
}

func savedProduct(t *testing.T, answer string) string {
	t.Helper()
	dir := t.TempDir()
	putFile(t, dir, "artifacts/work/answer.txt", answer, 0600)
	return dir
}

func TestTaskCheckSavedReference(t *testing.T) {
	checkFixture(t, "0")
	product := savedProduct(t, "ok")
	lines, _ := checkRun(t, 0, "p2", "--reference", product, "--score", "1")
	if lines[1] != "ok       practice  p2  reference 1  nop 0  replay 1  product ok" {
		t.Fatalf("%q", lines)
	}
	out := strings.TrimPrefix(lines[0], "results: ")
	task := readSummary(t, out)["tasks"].([]any)[0].(map[string]any)
	if task["saved_reference"] != product || task["passed"] != true {
		t.Fatal(task)
	}
	// A wrong known score is refused at the reference step.
	lines, _ = checkRun(t, 1, "p2", "--reference", product, "--score", "0.5")
	if !strings.Contains(lines[1], "failed at reference: reference: expected 0.5, got 1") {
		t.Fatal(lines[1])
	}
	// Without --reference nothing can run for p2.
	lines, _ = checkRun(t, 1, "p2")
	if !strings.Contains(lines[1], "not run: this task has no reference sample") {
		t.Fatal(lines)
	}
}

func TestTaskCheckSavedReferenceMisuse(t *testing.T) {
	root := checkFixture(t, "0")
	product := savedProduct(t, "ok")
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"p2", "p1", "--reference", product, "--score", "1"}, "name exactly one TASK"},
		{[]string{"p2", "--reference", product}, "give --reference DIR and --score N together"},
		{[]string{"p2", "--score", "1"}, "give --reference DIR and --score N together"},
		{[]string{"p2", "--reference", root, "--score", "1"}, "no artifacts/ folder"},
		{[]string{"p2", "--reference", product, "--score", "nan"}, "give the score this product is known to get"},
		{[]string{"p1", "--reference", product, "--score", "1"}, "task p1 has its own reference sample"},
	} {
		if _, errText := checkRun(t, 1, c.args...); !strings.Contains(errText, c.want) {
			t.Fatal(c.args, errText)
		}
	}
	if code, _, errText := runTasks(t, false, "tasks", "check", "--run", "p2", "--reference", product, "--score", "high"); code != 2 || !strings.Contains(errText, "invalid float value") {
		t.Fatal(code, errText)
	}
	if _, err := os.Stat(filepath.Join(root, "task-check")); !os.IsNotExist(err) {
		t.Fatal("refused runs created a results folder")
	}
}

func TestTaskCheckWrongSamplePassesAndFails(t *testing.T) {
	checkFixture(t, "0")
	wrong := savedProduct(t, "half")
	okOut := filepath.Join(t.TempDir(), "out-ok")
	lines, errText := checkRun(t, 0, "p1", "--wrong", wrong, "--out", okOut)
	want := []string{"results: " + okOut, "ok       practice  p1  reference 1  nop 0  replay 1  wrong 0.5  product ok", "1 tasks, 0 with problems; details in " + okOut}
	if errText != "" || strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%q %s", lines, errText)
	}
	summary := readSummary(t, okOut)
	task := summary["tasks"].([]any)[0].(map[string]any)
	if summary["wrong"] != wrong || task["wrong_product"] != wrong || task["ok"] != true {
		t.Fatal(summary)
	}
	// A wrong sample scoring at or above the reference fails at step wrong.
	putFile(t, wrong, "artifacts/work/answer.txt", "ok", 0600)
	failOut := filepath.Join(t.TempDir(), "out-fail")
	lines, _ = checkRun(t, 1, "p1", "--wrong", wrong, "--out", failOut)
	if !strings.Contains(lines[1], "failed at wrong: the wrong sample scored 1, not below the reference score 1") || !strings.Contains(lines[1], "(see p1/result.json)") {
		t.Fatal(lines[1])
	}
	task = readSummary(t, failOut)["tasks"].([]any)[0].(map[string]any)
	if task["ok"] != false || task["step"] != "wrong" {
		t.Fatal(task)
	}
}

func TestTaskCheckWrongCombinedWithSavedReference(t *testing.T) {
	checkFixture(t, "0")
	lines, _ := checkRun(t, 0, "p2", "--reference", savedProduct(t, "ok"), "--score", "1", "--wrong", savedProduct(t, "no"))
	if lines[1] != "ok       practice  p2  reference 1  nop 0  replay 1  wrong 0  product ok" {
		t.Fatalf("%q", lines)
	}
}

func TestTaskCheckWrongMisuseAndUpfrontChecks(t *testing.T) {
	root := checkFixture(t, "0")
	tmp := t.TempDir()
	if _, errText := checkRun(t, 1, "p1", "e1", "--wrong", tmp); !strings.Contains(errText, "--wrong is for one task; name exactly one TASK") {
		t.Fatal(errText)
	}
	noArt := filepath.Join(tmp, "no-art")
	os.Mkdir(noArt, 0700)
	if _, errText := checkRun(t, 1, "p1", "--wrong", noArt, "--out", filepath.Join(tmp, "o1")); !strings.Contains(errText, "no artifacts/ folder") {
		t.Fatal(errText)
	}
	missing := filepath.Join(tmp, "missing-out")
	putFile(t, missing, "artifacts/answer.txt", "no", 0600)
	if _, errText := checkRun(t, 1, "p1", "--wrong", missing, "--out", filepath.Join(tmp, "o2")); !strings.Contains(errText, "missing declared output /work/answer.txt at artifacts/work/answer.txt") {
		t.Fatal(errText)
	}
	wrong := filepath.Join(tmp, "samples/wrong")
	putFile(t, wrong, "artifacts/work/answer.txt", "no", 0600)
	if _, errText := checkRun(t, 1, "p1", "--wrong", wrong, "--out", filepath.Join(wrong, "sub")); !strings.Contains(errText, "overlap") {
		t.Fatal(errText)
	}
	inTasks := filepath.Join(root, "cases/wrong-in-tasks")
	putFile(t, inTasks, "artifacts/work/answer.txt", "no", 0600)
	if _, errText := checkRun(t, 1, "p1", "--wrong", inTasks, "--out", filepath.Join(tmp, "o3")); !strings.Contains(errText, "overlaps task folder") {
		t.Fatal(errText)
	}
	inMaterials := filepath.Join(root, "materials/wrong-in-mat")
	putFile(t, inMaterials, "artifacts/work/answer.txt", "no", 0600)
	if _, errText := checkRun(t, 1, "p1", "--wrong", inMaterials, "--out", filepath.Join(tmp, "o4")); !strings.Contains(errText, "materials") || !strings.Contains(errText, "the wrong sample") {
		t.Fatal(errText)
	}
	for _, name := range []string{"o1", "o2", "o3", "o4", "samples/wrong/sub"} {
		if _, err := os.Stat(filepath.Join(tmp, name)); !os.IsNotExist(err) {
			t.Fatal(name, "created by a refused run")
		}
	}
}

func TestTaskCheckRunOptionsNeedRun(t *testing.T) {
	checkFixture(t, "0")
	for _, args := range [][]string{{"--out", "x"}, {"--reference", "x"}, {"--score", "1"}, {"--wrong", "x"}} {
		code, _, errText := runTasks(t, false, append([]string{"tasks", "check"}, args...)...)
		if code != 1 || !strings.Contains(errText, "--out, --reference, --score and --wrong are used with --run") {
			t.Fatal(args, code, errText)
		}
	}
	for _, args := range [][]string{{"--run", "--out", "a", "--out", "b"}, {"--run", "--run"}, {"--run", "--out"}, {"--run", "--bogus"}} {
		if code, _, _ := runTasks(t, false, append([]string{"tasks", "check"}, args...)...); code != 2 {
			t.Fatal(args, code)
		}
	}
	t.Setenv("HB_TRUSTED_NATIVE", "")
	if code, _, errText := runTasks(t, false, "tasks", "check", "--run", "p1"); code != 1 || !strings.Contains(errText, "HB_TRUSTED_NATIVE") {
		t.Fatal(code, errText)
	}
}

func TestSetupBuildsAScenarioTheCoreLoads(t *testing.T) {
	root := checkFixture(t, "0")
	code, stdout, _ := runTasks(t, true, "setup")
	var row map[string]any
	if code != 0 || json.Unmarshal([]byte(stdout), &row) != nil {
		t.Fatal(code, stdout)
	}
	scene := filepath.Join(root, "scenario")
	if row["scenario"] != scene || row["replaced"] != false || row["next_action"] != "plan" || row["site"] != filepath.Join(root, "site.toml") {
		t.Fatal(row)
	}
	raw, err := os.ReadFile(filepath.Join(scene, "site.json"))
	if err != nil || !bytes.Contains(raw, []byte(`"generated_by": "hb-host setup"`)) {
		t.Fatal(string(raw), err)
	}
	sc, err := scenario.Load(scene)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(sc.Practice, ",") != "p1,p2" || strings.Join(sc.Exam, ",") != "e1" {
		t.Fatal(sc.Practice, sc.Exam)
	}
	// Practice copies carry no private test data.
	if _, err := os.Stat(filepath.Join(scene, "practice/p1/tests")); !os.IsNotExist(err) {
		t.Fatal("practice copy exposes tests", err)
	}
	if _, err := os.Stat(filepath.Join(scene, "practice/e1")); !os.IsNotExist(err) {
		t.Fatal("exam task published as practice", err)
	}
	// Running again replaces only its own scenario.
	if code, stdout, _ = runTasks(t, true, "setup"); code != 0 || !strings.Contains(stdout, `"replaced":true`) {
		t.Fatal(code, stdout)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(root, ".hb-setup-*")); len(leftovers) != 0 {
		t.Fatal(leftovers)
	}
}

func TestSetupReplacesOnlyItsOwnScenario(t *testing.T) {
	root := checkFixture(t, "0")
	scene := filepath.Join(root, "scenario")
	for _, c := range []struct {
		make func()
		want string
	}{
		{func() { putFile(t, root, "scenario", "x", 0600) }, "exists and is a file"},
		{func() { os.Symlink(t.TempDir(), scene) }, "exists and is a symbolic link to"},
		{func() { putFile(t, root, "scenario/site.json", "{}", 0600) }, "a folder that hb-host setup did not make"},
	} {
		os.RemoveAll(scene)
		c.make()
		code, _, errText := runTasks(t, false, "setup")
		if code != 1 || !strings.Contains(errText, c.want) || !strings.Contains(errText, "move it away first") {
			t.Fatal(code, errText)
		}
	}
}

func TestSetupMaterialsAndRunningState(t *testing.T) {
	root := checkFixture(t, "0")
	raw, _ := os.ReadFile("project.toml")
	putFile(t, root, "scenario/x", "x", 0600)
	os.RemoveAll(filepath.Join(root, "scenario"))
	os.MkdirAll(filepath.Join(root, "scenario"), 0700)
	putFile(t, root, "project.toml", strings.Replace(string(raw), `paths = ["materials"]`, `paths = ["scenario"]`, 1), 0600)
	if code, _, errText := runTasks(t, false, "setup"); code != 1 || (!strings.Contains(errText, "the scenario") && !strings.Contains(errText, "overlapping project inputs")) {
		t.Fatal(code, errText)
	}
	putFile(t, root, "project.toml", string(raw), 0600)
	os.RemoveAll(filepath.Join(root, "scenario"))
	lock := filepath.Join(root, ".hb/experiments/000001/state/go.lock")
	putFile(t, root, ".hb/experiments/000001/state/go.lock", `{"pid":1,"what":"go"}`, 0600)
	f, err := os.Open(lock)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if code, _, errText := runTasks(t, false, "setup"); code != 1 || !strings.Contains(errText, "in use by a running optimization") {
		t.Fatal(code, errText)
	}
	syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	if code, _, errText := runTasks(t, false, "setup"); code != 0 {
		t.Fatal(code, errText)
	}
}

func TestSetupRefusesContainerTasksAndArguments(t *testing.T) {
	root := checkFixture(t, "0")
	if code, _, errText := runTasks(t, false, "setup", "--sandbox", "container"); code != 2 || !strings.Contains(errText, "container-only") {
		t.Fatal(code, errText)
	}
	putFile(t, root, "cases/p1/environment/Dockerfile", "FROM scratch\n", 0600)
	if code, _, errText := runTasks(t, false, "setup"); code != 1 || !strings.Contains(errText, "needs a container image") {
		t.Fatal(code, errText)
	}
	if code, _, errText := runTasks(t, false, "tasks", "check", "--run", "p2"); code != 1 || !strings.Contains(errText, "needs a container image") {
		t.Fatal(code, errText)
	}
}
