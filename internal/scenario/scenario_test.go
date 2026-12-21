package scenario

import (
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

var testModel = RunOptions{
	ModelURL: "http://127.0.0.1:9",
	ModelKey: "key-test",
	Model:    "stub-model",
}

var practiceFields = map[string]int{"p1": 2, "p2": 3, "p3": 1}

func stubSource() string {
	return filepath.Join("testdata", "stub_scenario")
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("copyDir(%s -> %s): %v", src, dst, err)
	}
}

func newStubDir(t *testing.T) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "scenario")
	copyDir(t, stubSource(), dst)
	return dst
}

func editConfig(t *testing.T, dir string, change func(map[string]any)) {
	t.Helper()
	path := filepath.Join(dir, ConfigName)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read scenario.json: %v", err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unmarshal scenario.json: %v", err)
	}
	change(cfg)
	out, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal scenario.json: %v", err)
	}
	if err := os.WriteFile(path, out, 0644); err != nil {
		t.Fatalf("write scenario.json: %v", err)
	}
}

func makeHarness(t *testing.T, base, mode string) string {
	t.Helper()
	dst := filepath.Join(base, "harness-"+mode)
	if _, err := os.Stat(dst); err == nil {
		return dst
	}
	copyDir(t, filepath.Join(stubSource(), "harness"), dst)
	data, _ := json.Marshal(map[string]string{"answer": mode})
	if err := os.WriteFile(filepath.Join(dst, "settings.json"), data, 0644); err != nil {
		t.Fatalf("write settings.json: %v", err)
	}
	return dst
}

func runAndScore(t *testing.T, s *Scenario, task, harness, base string) (CommandResult, CommandResult) {
	t.Helper()
	run, err := s.Run(task, harness, filepath.Join(base, "out"), base, testModel)
	if err != nil {
		t.Fatalf("Run(%s): %v", task, err)
	}
	score, err := s.Score(task, filepath.Join(base, "out"), filepath.Join(base, "score"), base, ScoreOptions{})
	if err != nil {
		t.Fatalf("Score(%s): %v", task, err)
	}
	return run, score
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func rawScore(t *testing.T, base string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(base, "score", "score.json"))), &out); err != nil {
		t.Fatalf("parse score.json: %v", err)
	}
	return out
}

func requireScenarioError(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected ScenarioError containing %q, got nil", substr)
	}
	var se *ScenarioError
	if !errors.As(err, &se) {
		t.Fatalf("expected *ScenarioError, got %T: %v", err, err)
	}
	if !strings.Contains(se.Error(), substr) {
		t.Fatalf("expected error containing %q, got %q", substr, se.Error())
	}
}

func waitGone(pid int, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	statPath := filepath.Join("/proc", strconv.Itoa(pid), "stat")
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(statPath)
		if err != nil {
			return true
		}
		text := string(data)
		idx := strings.LastIndexByte(text, ')')
		if idx >= 0 {
			fields := strings.Fields(text[idx+1:])
			if len(fields) > 0 && fields[0] == "Z" {
				return true
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func TestLoadStub(t *testing.T) {
	dir := newStubDir(t)
	s, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if s.Root != resolvePath(dir) {
		t.Fatalf("Root = %q, want %q", s.Root, resolvePath(dir))
	}
	if !reflect.DeepEqual(s.Practice, []string{"p1", "p2", "p3"}) {
		t.Fatalf("Practice = %v", s.Practice)
	}
	if !reflect.DeepEqual(s.Exam, []string{"e1", "e2", "e3"}) {
		t.Fatalf("Exam = %v", s.Exam)
	}
	if s.Tasks["p1"].Group != "p1" || s.Tasks["p2"].Group != "g1" || s.Tasks["p3"].Group != "g1" {
		t.Fatalf("unexpected task groups: %+v", s.Tasks)
	}
	if s.Tasks["p1"].Files != filepath.Join(s.Root, "tasks", "p1") {
		t.Fatalf("p1 files = %q", s.Tasks["p1"].Files)
	}
	if s.InitialHarness != filepath.Join(s.Root, "harness") {
		t.Fatalf("InitialHarness = %q", s.InitialHarness)
	}
	if len(s.Commands) != 4 {
		t.Fatalf("Commands = %v", s.Commands)
	}
	wantLimits := map[string]any{
		"run_seconds": 60.0, "score_seconds": 60.0, "enter_seconds": 60.0,
		"run_budget": map[string]int{"requests": 5}, "dev_budget": map[string]int{},
		"dev_seconds": 600.0, "parallel_runs": 2,
	}
	if !reflect.DeepEqual(s.Limits, wantLimits) {
		t.Fatalf("Limits = %#v, want %#v", s.Limits, wantLimits)
	}
	if s.Models["solver"] != "stub-solver" {
		t.Fatalf("Models[solver] = %v", s.Models["solver"])
	}
	wantSettings := map[string]string{"thinking": "high", "max_output_tokens": "4096"}
	if !reflect.DeepEqual(s.SolverSettings, wantSettings) {
		t.Fatalf("SolverSettings = %#v", s.SolverSettings)
	}
	folder, err := s.CompareFolder("general")
	if err != nil || folder != s.InitialHarness {
		t.Fatalf("CompareFolder = %q, %v", folder, err)
	}
	wantExam := map[string]any{
		"compare": map[string]string{"general": filepath.Join(s.Root, "harness")},
		"repeats": 2, "aggregate": "mean", "failure_score": 0.0,
		"invalid_reruns": 1, "uses": 1,
	}
	if !reflect.DeepEqual(s.ExamSettings, wantExam) {
		t.Fatalf("ExamSettings = %#v, want %#v", s.ExamSettings, wantExam)
	}
}

func TestLoadRejects(t *testing.T) {
	cases := []struct {
		name   string
		change func(map[string]any)
		substr string
	}{
		{"unknown key", func(c map[string]any) { c["extra"] = 1 }, "unknown keys"},
		{"missing key", func(c map[string]any) { delete(c, "score") }, "missing keys"},
		{"task on neither side", func(c map[string]any) {
			s := c["split"].(map[string]any)
			s["exam"] = []any{"e1", "e2"}
		}, "neither side"},
		{"task on both sides", func(c map[string]any) {
			s := c["split"].(map[string]any)
			s["exam"] = append(s["exam"].([]any), "p1")
		}, "listed twice"},
		{"unknown task in split", func(c map[string]any) {
			s := c["split"].(map[string]any)
			s["exam"] = append(s["exam"].([]any), "zz")
		}, "unknown task"},
		{"related tasks split up", func(c map[string]any) {
			tasks := c["tasks"].([]any)
			tasks[3].(map[string]any)["group"] = "g1"
		}, "both sides"},
		{"empty side", func(c map[string]any) {
			c["split"].(map[string]any)["exam"] = []any{}
		}, "non-empty"},
		{"bad id", func(c map[string]any) {
			c["tasks"] = append(c["tasks"].([]any), map[string]any{"id": "../x"})
		}, "bad id"},
		{"duplicate id", func(c map[string]any) {
			c["tasks"] = append(c["tasks"].([]any), "p1")
		}, "duplicate"},
		{"files dir missing", func(c map[string]any) {
			c["tasks"].([]any)[0].(map[string]any)["files"] = "tasks/nope"
		}, "not found"},
		{"practice files hold exam files", func(c map[string]any) {
			c["tasks"].([]any)[0].(map[string]any)["files"] = "tasks"
		}, "overlaps exam"},
		{"practice files hold the scenario", func(c map[string]any) {
			c["tasks"].([]any)[0].(map[string]any)["files"] = "."
		}, "scenario directory"},
		{"missing command", func(c map[string]any) { delete(c["commands"].(map[string]any), "enter") }, "commands"},
		{"empty command", func(c map[string]any) { c["commands"].(map[string]any)["run"] = []any{} }, "commands"},
		{"unknown command", func(c map[string]any) { c["commands"].(map[string]any)["foo"] = []any{"x"} }, "commands"},
		{"limit missing", func(c map[string]any) { delete(c["limits"].(map[string]any), "enter_seconds") }, "limits"},
		{"limit not positive", func(c map[string]any) { c["limits"].(map[string]any)["run_seconds"] = 0 }, "limits"},
		{"limit not a number", func(c map[string]any) { c["limits"].(map[string]any)["run_seconds"] = "1h" }, "limits"},
		{"unknown budget counter", func(c map[string]any) {
			c["limits"].(map[string]any)["dev_budget"] = map[string]any{"dollars": 5}
		}, "limits"},
		{"budget not an integer", func(c map[string]any) {
			c["limits"].(map[string]any)["run_budget"] = map[string]any{"requests": 1.5}
		}, "limits"},
		{"models missing solver", func(c map[string]any) { delete(c["models"].(map[string]any), "solver") }, "models"},
		{"models unknown key", func(c map[string]any) { c["models"].(map[string]any)["temperature"] = 0 }, "models"},
		{"models bad port", func(c map[string]any) { c["models"].(map[string]any)["listen_port"] = "80" }, "models"},
		{"parallel runs zero", func(c map[string]any) { c["limits"].(map[string]any)["parallel_runs"] = 0 }, "parallel_runs"},
		{"developer without command", func(c map[string]any) { delete(c["developer"].(map[string]any), "command") }, "developer"},
		{"developer bad cpus", func(c map[string]any) { c["developer"].(map[string]any)["cpus"] = "2" }, "developer"},
		{"score file outside output", func(c map[string]any) { c["score"] = map[string]any{"file": "../x"} }, "score"},
		{"score spec extra key", func(c map[string]any) { c["score"] = map[string]any{"file": "s", "k": 1} }, "score"},
		{"harness without start", func(c map[string]any) { c["initial_harness"] = "tasks" }, "initial_harness"},
		{"exam key missing", func(c map[string]any) { delete(c["exam"].(map[string]any), "uses") }, "exam"},
		{"exam unknown key", func(c map[string]any) { c["exam"].(map[string]any)["p_value"] = 0.05 }, "exam"},
		{"exam repeats zero", func(c map[string]any) { c["exam"].(map[string]any)["repeats"] = 0 }, "repeats"},
		{"exam repeats not whole", func(c map[string]any) { c["exam"].(map[string]any)["repeats"] = 1.5 }, "repeats"},
		{"exam unknown aggregate", func(c map[string]any) { c["exam"].(map[string]any)["aggregate"] = "best" }, "aggregate"},
		{"exam failure score missing", func(c map[string]any) { c["exam"].(map[string]any)["failure_score"] = nil }, "failure_score"},
		{"exam reruns negative", func(c map[string]any) { c["exam"].(map[string]any)["invalid_reruns"] = -1 }, "invalid_reruns"},
		{"exam uses zero", func(c map[string]any) { c["exam"].(map[string]any)["uses"] = 0 }, "uses"},
		{"compared object called delivered", func(c map[string]any) {
			c["exam"].(map[string]any)["compare"] = map[string]any{"delivered": "harness"}
		}, "compare"},
		{"compared object called delivered-without-model", func(c map[string]any) {
			c["exam"].(map[string]any)["compare"] = map[string]any{"delivered-without-model": "harness"}
		}, "compare"},
		{"exam without_model not a flag", func(c map[string]any) { c["exam"].(map[string]any)["without_model"] = "yes" }, "without_model"},
		{"compared folder outside scenario", func(c map[string]any) {
			c["exam"].(map[string]any)["compare"] = map[string]any{"other": "../elsewhere"}
		}, "not inside"},
		{"compare not a mapping", func(c map[string]any) { c["exam"].(map[string]any)["compare"] = []any{"harness"} }, "compare"},
		{"solver setting not a string", func(c map[string]any) { c["solver_settings"].(map[string]any)["thinking"] = 3 }, "solver_settings"},
		{"solver setting bad name", func(c map[string]any) { c["solver_settings"].(map[string]any)["max-out"] = "1" }, "solver_settings"},
		{"solver settings nested", func(c map[string]any) {
			c["solver_settings"] = map[string]any{"a": map[string]any{"b": "c"}}
		}, "solver_settings"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := newStubDir(t)
			editConfig(t, dir, tc.change)
			_, err := Load(dir)
			requireScenarioError(t, err, tc.substr)
		})
	}
}

func TestLoadRejectsStartNotExecutable(t *testing.T) {
	dir := newStubDir(t)
	if err := os.Chmod(filepath.Join(dir, "harness", "start"), 0644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(dir)
	requireScenarioError(t, err, "not executable")
}

func TestLoadRejectsMissingOrBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	_, err := Load(dir)
	requireScenarioError(t, err, "scenario.json")
	if err := os.WriteFile(filepath.Join(dir, ConfigName), []byte("{not json"), 0644); err != nil {
		t.Fatal(err)
	}
	_, err = Load(dir)
	requireScenarioError(t, err, "not valid JSON")
}

func TestScoresMatchSolverMode(t *testing.T) {
	cases := []struct {
		mode     string
		expected float64
	}{
		{"correct", 1.0},
		{"wrong", 0.0},
		{"none", 0.0},
	}
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	harnessRoot := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			harness := makeHarness(t, harnessRoot, tc.mode)
			for task, nFields := range practiceFields {
				base := filepath.Join(t.TempDir(), task)
				run, score := runAndScore(t, s, task, harness, base)
				if run.ExitCode == nil || *run.ExitCode != 0 || run.TimedOut {
					t.Fatalf("%s run failed: %+v stderr=%s", task, run, readFile(t, run.Stderr))
				}
				if score.ExitCode == nil || *score.ExitCode != 0 {
					t.Fatalf("%s score failed: %+v stderr=%s", task, score, readFile(t, score.Stderr))
				}
				raw := rawScore(t, base)
				if raw["score"].(float64) != tc.expected {
					t.Fatalf("%s score = %v, want %v", task, raw["score"], tc.expected)
				}
				fields := raw["fields"].(map[string]any)
				if len(fields) != nFields {
					t.Fatalf("%s fields len = %d, want %d", task, len(fields), nFields)
				}
				for k, v := range fields {
					if v.(bool) != (tc.mode == "correct") {
						t.Fatalf("%s field %s = %v, want %v", task, k, v, tc.mode == "correct")
					}
				}
				val, ok := s.ScoreValue(filepath.Join(base, "score"))
				if !ok || val != tc.expected {
					t.Fatalf("%s ScoreValue = (%v, %v), want (%v, true)", task, val, ok, tc.expected)
				}
				_, statErr := os.Stat(filepath.Join(base, "out", "answer.json"))
				if (statErr == nil) != (tc.mode != "none") {
					t.Fatalf("%s answer.json exists=%v, mode=%s", task, statErr == nil, tc.mode)
				}
			}
		})
	}
}

func TestInitialHarnessScoresZero(t *testing.T) {
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	run, score := runAndScore(t, s, "p1", s.InitialHarness, base)
	if run.ExitCode == nil || *run.ExitCode != 0 || score.ExitCode == nil || *score.ExitCode != 0 {
		t.Fatalf("unexpected exits: run=%+v score=%+v", run, score)
	}
	val, ok := s.ScoreValue(filepath.Join(base, "score"))
	if !ok || val != 0.0 {
		t.Fatalf("ScoreValue = (%v, %v), want (0, true)", val, ok)
	}
}

func TestRunPassesInputsAndKeepsLogs(t *testing.T) {
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	run, _ := runAndScore(t, s, "p2", makeHarness(t, t.TempDir(), "correct"), base)
	if !strings.Contains(readFile(t, filepath.Join(base, "out", "agent.log")), "mode=correct model=stub-model") {
		t.Fatalf("missing agent log line")
	}
	if run.Stdout != filepath.Join(base, "run.stdout") {
		t.Fatalf("Stdout = %q", run.Stdout)
	}
	if !strings.Contains(readFile(t, run.Stdout), "agent exited with 0") {
		t.Fatalf("stdout = %q", readFile(t, run.Stdout))
	}
	d := run.ToDict()
	if !reflect.DeepEqual(d["argv"], []any{"sh", "run.sh"}) || d["exit_code"] != 0 {
		t.Fatalf("ToDict = %#v", d)
	}
	if !strings.HasSuffix(d["started"].(string), "+00:00") {
		t.Fatalf("started = %q, want +00:00 suffix", d["started"])
	}
}

func TestRunPassesSolverSettingsOnly(t *testing.T) {
	t.Setenv("HB_SETTING_thinking", "from the outside environment")
	t.Setenv("HB_SETTING_extra", "x")
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	runAndScore(t, s, "p1", makeHarness(t, t.TempDir(), "correct"), base)
	var got map[string]string
	if err := json.Unmarshal([]byte(readFile(t, filepath.Join(base, "out", "solver_settings.json"))), &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"thinking": "high", "max_output_tokens": "4096"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("solver_settings.json = %#v, want %#v", got, want)
	}
	r, err := s.Enter("p1", []string{"sh", "-c", `echo "${HB_SETTING_thinking:-unset}"`},
		filepath.Join(base, "w"), filepath.Join(base, "logs"), EnterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(readFile(t, r.Stdout)) != "unset" {
		t.Fatalf("enter saw HB_SETTING_thinking = %q", readFile(t, r.Stdout))
	}
}

func TestComparedFolderCheckedWhenAsked(t *testing.T) {
	dir := newStubDir(t)
	editConfig(t, dir, func(c map[string]any) {
		c["exam"].(map[string]any)["compare"] = map[string]any{"later": "not_there_yet"}
	})
	s, err := Load(dir)
	if err != nil {
		t.Fatalf("Load should defer compare folder check: %v", err)
	}
	_, err = s.CompareFolder("later")
	requireScenarioError(t, err, "exam: compare: later")
}

func TestFailedRunReportedAndScorable(t *testing.T) {
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	run, score := runAndScore(t, s, "p1", makeHarness(t, t.TempDir(), "crash"), base)
	if run.ExitCode == nil || *run.ExitCode != 3 || run.TimedOut {
		t.Fatalf("run = %+v, want exit 3", run)
	}
	if !strings.Contains(readFile(t, filepath.Join(base, "out", "agent.log")), "crashing on purpose") {
		t.Fatalf("missing crash message")
	}
	if score.ExitCode == nil || *score.ExitCode != 0 {
		t.Fatalf("score = %+v", score)
	}
	if val, ok := s.ScoreValue(filepath.Join(base, "score")); !ok || val != 0.0 {
		t.Fatalf("ScoreValue = (%v, %v), want (0, true)", val, ok)
	}
}

func TestScorerErrorReportedAndNoScore(t *testing.T) {
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	run, score := runAndScore(t, s, "p1", makeHarness(t, t.TempDir(), "break_scorer"), base)
	if run.ExitCode == nil || *run.ExitCode != 0 {
		t.Fatalf("run = %+v", run)
	}
	if score.ExitCode == nil || *score.ExitCode != 2 {
		t.Fatalf("score = %+v, want exit 2", score)
	}
	if !strings.Contains(readFile(t, score.Stderr), "failing on purpose") {
		t.Fatalf("stderr = %q", readFile(t, score.Stderr))
	}
	if _, ok := s.ScoreValue(filepath.Join(base, "score")); ok {
		t.Fatalf("expected no score")
	}
}

func TestScoreProductBuiltByHand(t *testing.T) {
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	product := filepath.Join(base, "product")
	if err := os.MkdirAll(product, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(product, "answer.json"), []byte(`{"shape": "square", "sides": 5}`), 0644); err != nil {
		t.Fatal(err)
	}
	score, err := s.Score("p2", product, filepath.Join(base, "score"), base, ScoreOptions{})
	if err != nil || score.ExitCode == nil || *score.ExitCode != 0 {
		t.Fatalf("Score = %+v, %v", score, err)
	}
	wantFields := map[string]any{"shape": true, "sides": false, "closed": false}
	if !reflect.DeepEqual(rawScore(t, base)["fields"], wantFields) {
		t.Fatalf("fields = %#v, want %#v", rawScore(t, base)["fields"], wantFields)
	}
	val, ok := s.ScoreValue(filepath.Join(base, "score"))
	if !ok || math.Abs(val-1.0/3.0) > 1e-6 {
		t.Fatalf("ScoreValue = (%v, %v), want 1/3", val, ok)
	}
}

func TestUnknownTaskRefused(t *testing.T) {
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	_, err = s.Run("zz", makeHarness(t, t.TempDir(), "correct"), filepath.Join(base, "out"), base, testModel)
	requireScenarioError(t, err, "unknown task")
}

func TestEnterRunsInTaskEnvironment(t *testing.T) {
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	work := filepath.Join(base, "work")
	r, err := s.Enter("p1", []string{"sh", "-c", "cat task.json; echo hi > made.txt; exit 7"},
		work, filepath.Join(base, "logs"), EnterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r.ExitCode == nil || *r.ExitCode != 7 {
		t.Fatalf("ExitCode = %v, want 7", r.ExitCode)
	}
	if !strings.Contains(readFile(t, r.Stdout), `"color": "red"`) {
		t.Fatalf("stdout = %q", readFile(t, r.Stdout))
	}
	if readFile(t, filepath.Join(work, "made.txt")) != "hi\n" {
		t.Fatalf("made.txt = %q", readFile(t, filepath.Join(work, "made.txt")))
	}
}

func TestEnterRejectsBadCommand(t *testing.T) {
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	_, err = s.Enter("p1", nil, filepath.Join(base, "work"), filepath.Join(base, "logs"), EnterOptions{})
	requireScenarioError(t, err, "non-empty list")
}

func TestCommandsSeeOnlyOwnHBVariables(t *testing.T) {
	t.Setenv("HB_LEFTOVER", "x")
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	r, err := s.Enter("p1", []string{"sh", "-c", `echo "${HB_LEFTOVER:-unset} $HB_TASK $HB_SCENARIO"`},
		filepath.Join(base, "work"), filepath.Join(base, "logs"), EnterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(readFile(t, r.Stdout))
	want := []string{"unset", "p1", s.Root}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestTimeoutKillsWholeProcessGroup(t *testing.T) {
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	s.KillGrace = 500 * time.Millisecond
	base := t.TempDir()
	work := filepath.Join(base, "work")
	t0 := time.Now()
	r, err := s.Enter("p1", []string{"sh", "-c", "echo $$ > pid; sleep 60"},
		work, filepath.Join(base, "logs"), EnterOptions{Timeout: Seconds(0.5)})
	if err != nil {
		t.Fatal(err)
	}
	if !r.TimedOut {
		t.Fatalf("expected TimedOut=true, got %+v", r)
	}
	if time.Since(t0) >= 10*time.Second {
		t.Fatalf("timeout took too long: %v", time.Since(t0))
	}
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, filepath.Join(work, "pid"))))
	if err != nil {
		t.Fatal(err)
	}
	if !waitGone(pid, 5*time.Second) {
		t.Fatalf("process %d still alive after timeout", pid)
	}
}

func TestLeftoverProcessesAreKilled(t *testing.T) {
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	work := filepath.Join(base, "work")
	r, err := s.Enter("p1", []string{"sh", "-c", "sleep 60 & echo $! > pid"},
		work, filepath.Join(base, "logs"), EnterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r.ExitCode == nil || *r.ExitCode != 0 || r.TimedOut {
		t.Fatalf("unexpected result: %+v", r)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(readFile(t, filepath.Join(work, "pid"))))
	if err != nil {
		t.Fatal(err)
	}
	if !waitGone(pid, 5*time.Second) {
		t.Fatalf("leftover process %d still alive", pid)
	}
}

func TestCommandThatCannotStartIsReported(t *testing.T) {
	dir := newStubDir(t)
	editConfig(t, dir, func(c map[string]any) {
		c["commands"].(map[string]any)["score"] = []any{"./no-such-scorer"}
	})
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	product := filepath.Join(base, "product")
	if err := os.MkdirAll(product, 0755); err != nil {
		t.Fatal(err)
	}
	r, err := s.Score("p1", product, filepath.Join(base, "score"), base, ScoreOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r.ExitCode != nil || r.Error == "" {
		t.Fatalf("expected nil ExitCode and non-empty Error, got %+v", r)
	}
	if !strings.Contains(readFile(t, r.Stderr), "could not start") {
		t.Fatalf("stderr = %q", readFile(t, r.Stderr))
	}
}

func TestScoreValueReadsConfiguredPlace(t *testing.T) {
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	d := filepath.Join(t.TempDir(), "raw")
	if err := os.MkdirAll(d, 0755); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.ScoreValue(d); ok {
		t.Fatalf("expected no score when file missing")
	}
	cases := []struct {
		text string
		want float64
		ok   bool
	}{
		{`{"score": 0.5}`, 0.5, true},
		{`{"score": true}`, 1.0, true},
		{`{"score": "high"}`, 0, false},
		{`{"other": 1}`, 0, false},
		{`not json`, 0, false},
		{`{"score": NaN}`, 0, false},
	}
	for _, tc := range cases {
		if err := os.WriteFile(filepath.Join(d, "score.json"), []byte(tc.text), 0644); err != nil {
			t.Fatal(err)
		}
		got, ok := s.ScoreValue(d)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Fatalf("%s: ScoreValue = (%v, %v), want (%v, %v)", tc.text, got, ok, tc.want, tc.ok)
		}
	}
}

func TestScoreValuePlainNumberAndNestedKey(t *testing.T) {
	dir := newStubDir(t)
	d := filepath.Join(t.TempDir(), "raw")
	if err := os.MkdirAll(filepath.Join(d, "verifier"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "verifier", "reward.txt"), []byte("1\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "out.json"), []byte(`{"a": {"b": 0.25}}`), 0644); err != nil {
		t.Fatal(err)
	}
	editConfig(t, dir, func(c map[string]any) {
		c["score"] = map[string]any{"file": "verifier/reward.txt"}
	})
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := s.ScoreValue(d); !ok || v != 1.0 {
		t.Fatalf("plain score = (%v, %v), want (1, true)", v, ok)
	}
	editConfig(t, dir, func(c map[string]any) {
		c["score"] = map[string]any{"file": "out.json", "key": "a.b"}
	})
	s, err = Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := s.ScoreValue(d); !ok || v != 0.25 {
		t.Fatalf("nested score = (%v, %v), want (0.25, true)", v, ok)
	}
}

func TestDeveloperOptionalAdapterAndDualUpstreamSecrets(t *testing.T) {
	t.Setenv("STUB_UPSTREAM_KEY", "sol-secret")
	t.Setenv("STUB_DEV_KEY", "dev-secret")
	dir := newStubDir(t)
	editConfig(t, dir, func(c map[string]any) {
		m := c["models"].(map[string]any)
		m["developer_upstream_url"] = "http://127.0.0.1:99"
		m["developer_upstream_key_env"] = "STUB_DEV_KEY"
		m["developer_upstream_auth_header"] = "x-api-key"
		m["developer_upstream_auth_prefix"] = ""
	})
	s, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	r, err := s.Enter("p1", []string{"sh", "-c", `echo "${STUB_UPSTREAM_KEY:-unset}:${STUB_DEV_KEY:-unset}"`},
		filepath.Join(base, "w"), filepath.Join(base, "logs"), EnterOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(readFile(t, r.Stdout)) != "unset:unset" {
		t.Fatalf("secrets leaked: %q", readFile(t, r.Stdout))
	}

	devDir := filepath.Join(dir, "developer")
	if err := os.MkdirAll(devDir, 0755); err != nil {
		t.Fatal(err)
	}
	prodFile := filepath.Join(devDir, "product.json")
	if err := os.WriteFile(prodFile, []byte(`{"name": "stub"}`), 0644); err != nil {
		t.Fatal(err)
	}
	editConfig(t, dir, func(c map[string]any) {
		d := c["developer"].(map[string]any)
		d["product"] = "stub"
		d["adapter"] = "developer"
	})
	s, err = Load(dir)
	if err != nil || s.Developer["adapter"] != "developer" {
		t.Fatalf("valid adapter failed: %v", err)
	}
	editConfig(t, dir, func(c map[string]any) {
		c["developer"].(map[string]any)["adapter"] = "../outside"
	})
	_, err = Load(dir)
	requireScenarioError(t, err, "adapter")

	if err := os.Remove(prodFile); err != nil {
		t.Fatal(err)
	}
	editConfig(t, dir, func(c map[string]any) {
		c["developer"].(map[string]any)["adapter"] = "developer"
	})
	_, err = Load(dir)
	requireScenarioError(t, err, "product.json")
}

func TestCheckInvalidNoModelHashLimitsAndGrace(t *testing.T) {
	s, err := Load(newStubDir(t))
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	harness := makeHarness(t, t.TempDir(), "unreachable")
	opts := testModel
	opts.Timeout = Seconds(5)
	run, err := s.Run("p1", harness, filepath.Join(base, "out"), base, opts)
	if err != nil {
		t.Fatal(err)
	}
	if run.ExitCode == nil || *run.ExitCode != 5 {
		t.Fatalf("run exit = %+v, want 5", run)
	}
	if readFile(t, filepath.Join(base, "out", "seconds.txt")) != "5.0" {
		t.Fatalf("HB_SECONDS = %q, want 5.0", readFile(t, filepath.Join(base, "out", "seconds.txt")))
	}
	inv, err := s.CheckInvalid("p1", base, base, InvalidOptions{})
	if err != nil {
		t.Fatal(err)
	}
	reason, isInvalid := InvalidReason(inv)
	if !isInvalid || reason != "the model service was unreachable during the run" {
		t.Fatalf("InvalidReason = (%q, %v)", reason, isInvalid)
	}

	// With NoModel=true, run sets HB_NO_MODEL=1 and invalid check ignores unreachable.
	baseNM := t.TempDir()
	nmOpts := testModel
	nmOpts.NoModel = true
	if _, err := s.Run("p1", harness, filepath.Join(baseNM, "out"), baseNM, nmOpts); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(baseNM, "out", "no_model.txt")); err != nil {
		t.Fatalf("expected no_model.txt when NoModel=true: %v", err)
	}
	invNM, err := s.CheckInvalid("p1", baseNM, baseNM, InvalidOptions{NoModel: true})
	if err != nil {
		t.Fatal(err)
	}
	if invNM.ExitCode == nil || *invNM.ExitCode != 0 {
		t.Fatalf("expected exit 0 with NoModel=true, got %+v", invNM)
	}
	if _, isInvalid := InvalidReason(invNM); isInvalid {
		t.Fatalf("expected valid under NoModel=true")
	}

	// Hash returns a 64-hex SHA-256 digest.
	h, err := s.Hash()
	if err != nil || len(h) != 64 {
		t.Fatalf("Hash = (%q, %v)", h, err)
	}

	// CheckLimits accepts valid maps and rejects invalid ones.
	if _, err := CheckLimits(map[string]any{
		"run_seconds": 10, "score_seconds": nil, "enter_seconds": 5.5,
		"run_budget": nil, "dev_budget": map[string]any{"requests": 3},
		"dev_seconds": 60, "parallel_runs": 1,
	}); err != nil {
		t.Fatalf("CheckLimits rejected valid limits: %v", err)
	}
	_, err = CheckLimits(map[string]any{"run_seconds": 0})
	requireScenarioError(t, err, "limits")

	// KillGrace gives a SIGTERM-trapping process time to finish before SIGKILL.
	s.KillGrace = 2 * time.Second
	work := filepath.Join(t.TempDir(), "work")
	r, err := s.Enter("p1", []string{"sh", "-c", `trap 'echo caught > sig; exit 42' TERM; sleep 60 & wait`},
		work, filepath.Join(t.TempDir(), "logs"), EnterOptions{Timeout: Seconds(0.3)})
	if err != nil {
		t.Fatal(err)
	}
	if !r.TimedOut || r.ExitCode == nil || *r.ExitCode != 42 {
		t.Fatalf("grace SIGTERM result = %+v, want TimedOut=true ExitCode=42", r)
	}
	if strings.TrimSpace(readFile(t, filepath.Join(work, "sig"))) != "caught" {
		t.Fatalf("SIGTERM handler did not run")
	}
}
