package project

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("HB_SITE", "")
	for _, name := range []string{"inputs/dev/订单.txt", "inputs/holdout/H01.txt", "answers/dev/订单.json", "answers/holdout/H01.json", "private/score.py", "state/program.py", "notes/经验.txt", "prompt.txt", "wrong.json", "weights.score.json"} {
		file := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte("hidden-content"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestPairedDiscovery(t *testing.T) {
	root := fixture(t)
	if err := os.Symlink("private/score.py", filepath.Join(root, "score.py")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "private/score.py"), filepath.Join(root, "grader.py")); err != nil {
		t.Fatal(err)
	}
	row, err := DiscoverPortable(root, "")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(row)
	if strings.Contains(string(raw), "hidden-content") || strings.Contains(string(raw), ".py\"") {
		t.Fatal(string(raw))
	}
	draft := row["draft"].(Object)
	if draft["evaluation"].(Object)["rule"] != "weights.score.json" || draft["agent"].(Object)["runtime"] != "@portable" || len(row["issues"].([]Object)) != 2 {
		t.Fatal(row)
	}
	cases := row["cases"].([]string)
	if len(cases) != 2 || !strings.HasPrefix(cases[0], "case-") || cases[1] != "H01" {
		t.Fatal(cases)
	}
	if _, err = os.Stat(filepath.Join(root, "project.toml")); !os.IsNotExist(err) {
		t.Fatal("wrote a project during discovery")
	}
}

func TestNoSilentGraderChoice(t *testing.T) {
	root := fixture(t)
	if err := os.WriteFile(filepath.Join(root, "score.py"), []byte("raise RuntimeError()"), 0600); err != nil {
		t.Fatal(err)
	}
	row, err := DiscoverPortable(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if row["issues"].([]Object)[0]["code"] != "SCORER_UNRESOLVED" || row["draft"].(Object)["evaluation"].(Object)["rule"] != "" {
		t.Fatal(row)
	}
}

func TestExplicitMapping(t *testing.T) {
	root, _ := prepared(t)
	for _, name := range []string{"raw/tune/prompt.txt", "expected-files/tune/grade.py", "raw/sealed/other.py", "expected-files/sealed/answer.txt"} {
		put(t, root, name, "private data")
	}
	args := strings.Fields("--inputs raw --labels expected-files --practice-value tune --exam-value sealed")
	opts := Discovery{Inputs: "raw", Labels: "expected-files", Practice: "tune", Exam: "sealed", Arguments: args}
	row, err := Discover(root, "", opts)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(row["agent_options"].([][]string)[0], " "); got != "hb-host connect "+strings.Join(args, " ")+" --agent portable" {
		t.Fatal(got)
	}
	candidates := row["candidates"].(Object)
	if len(candidates["programs"].([]string)) != 0 || len(candidates["graders"].([]string)) != 1 || len(candidates["editable"].([]string)) != 1 {
		t.Fatal(candidates)
	}
	if err := os.Symlink("raw", filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "raw", "alias", "../raw", "raw/../raw"} {
		o := opts
		o.Labels = bad
		if _, err := Discover(root, "", o); err == nil {
			t.Fatal(bad)
		}
	}
	opts.Exam = opts.Practice
	if _, err := Discover(root, "", opts); err == nil {
		t.Fatal("accepted repeated split")
	}
}
