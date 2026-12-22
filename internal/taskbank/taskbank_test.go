package taskbank

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"harness-builder/internal/identity"
)

func putFile(t *testing.T, root, rel, content string, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
}

func TestCatalogLoadExpandAndBankGroup(t *testing.T) {
	cat := fstest.MapFS{
		"alw.toml": &fstest.MapFile{
			Data: []byte(`
reference = "saved_artifact"
status = "established"
[options]
artifacts = ["/alb-workspace/submission"]
[sets]
practice = ["p1", "p2"]
exam = ["e1"]
reserve = ["r1", "r2"]
[groups]
p1 = "gp1"
p2 = "gp2"
e1 = "ge1"
r1 = "gr1"
r2 = "gr2"
`),
		},
		"prop.toml": &fstest.MapFile{
			Data: []byte(`
reference = "oracle"
status = "proposed"
[sets]
practice = ["a"]
exam = ["b"]
[groups]
a = "ga"
b = "gb"
`),
		},
		"bad.toml": &fstest.MapFile{
			Data: []byte(`
reference = "oracle"
status = "established"
[sets]
practice = ["a"]
exam = ["b"]
[groups]
a = "same"
b = "same"
`),
		},
	}
	m, err := Load(cat, "alw")
	if err != nil {
		t.Fatal(err)
	}
	if m.Reference != "saved_artifact" || m.Status != "established" || len(m.Digest) != 64 {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	setName, members, _, err := BankGroup(cat, "alw/reserve")
	if err != nil || setName != "alw" || !slices.Equal(members, []string{"r1", "r2"}) {
		t.Fatalf("BankGroup: %v %q %v", err, setName, members)
	}
	if _, _, _, err := BankGroup(cat, "adb/reserve"); err == nil {
		t.Fatal("expected unknown bank group error")
	}
	exp, err := Expand(cat, map[string]any{"taskset": "alw", "practice": []any{"p1"}, "exam": "exam"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(exp.Practice, []string{"p1"}) || !slices.Equal(exp.Exam, []string{"e1"}) {
		t.Fatalf("unexpected expansion: %+v", exp)
	}
	if _, has := exp.Tasks["taskset"]; has {
		t.Fatal("taskset should be removed")
	}
	if _, err := Expand(cat, map[string]any{"taskset": "alw", "practice": []any{"e1"}, "exam": "exam"}); err == nil {
		t.Fatal("expected cross-split subset error")
	}
	if _, err := Load(cat, "bad"); err == nil || !strings.Contains(err.Error(), "spans sets") {
		t.Fatalf("expected group spanning error, got %v", err)
	}
	if !strings.Contains(Proposal("prop"), `tasksets/prop.toml`) {
		t.Fatalf("unexpected proposal note: %s", Proposal("prop"))
	}
}

func TestUsageRecordAndListGroups(t *testing.T) {
	cat := fstest.MapFS{
		"alw.toml": &fstest.MapFile{
			Data: []byte(`
reference = "saved_artifact"
status = "established"
[sets]
practice = ["p1"]
exam = ["e1"]
reserve = ["r1", "r2", "r3"]
[groups]
p1 = "gp1"
e1 = "ge1"
r1 = "gr1"
r2 = "gr2"
r3 = "gr3"
`),
		},
	}
	bank := t.TempDir()
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	wrote, err := RecordUse(bank, "alw/reserve", "projA", "/tmp/projA/project.toml", now)
	if err != nil || !wrote {
		t.Fatalf("RecordUse: %v %v", wrote, err)
	}
	wrote, err = RecordUse(bank, "alw/reserve", "projA", "/tmp/projA/project.toml", now)
	if err != nil || wrote {
		t.Fatalf("duplicate RecordUse should be no-op: %v %v", wrote, err)
	}
	wrote, err = RecordUse(bank, "alw/reserve", "projB", "/tmp/projB/project.toml", now)
	if err != nil || !wrote {
		t.Fatalf("second project RecordUse: %v %v", wrote, err)
	}
	listing, err := ListGroups(cat, bank)
	if err != nil {
		t.Fatal(err)
	}
	if len(listing.Groups) != 1 || listing.Groups[0] != (GroupUse{ID: "alw/reserve", Tasks: 3, Uses: 2}) {
		t.Fatalf("unexpected listing: %+v", listing)
	}
}

func TestCheckProjectFileCasesAndExposure(t *testing.T) {
	root := t.TempDir()
	putFile(t, root, "project.toml", `
format = 2
name = "demo"
[tasks]
path = "cases"
practice = ["p1"]
exam = ["e1"]
[evaluation]
artifact = "out.json"
[evaluation.checks.p1]
reference = "private/ref"
wrong = "private/wrong"
score = 1
wrong_score = 0
empty_score = 0
`, 0600)
	putFile(t, root, "cases/p1/instruction.md", "Do p1\n", 0600)
	putFile(t, root, "cases/p1/input/data.txt", "1", 0600)
	putFile(t, root, "cases/e1/instruction.md", "Do e1\n", 0600)
	putFile(t, root, "cases/e1/input/data.txt", "2", 0600)
	putFile(t, root, "private/ref/out.json", `{"ok":true}`, 0600)
	putFile(t, root, "private/wrong/out.json", `{"ok":false}`, 0600)

	report, err := CheckProject(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if report.Mode != "file" || report.Total != 2 || report.Bad != 0 {
		t.Fatalf("unexpected report: %+v", report)
	}
	lines := CheckLines(report)
	if lines[len(lines)-1] != "2 tasks, 0 with problems" {
		t.Fatalf("unexpected lines: %v", lines)
	}
	// Unknown task ID returns error.
	if _, err := CheckProject(root, []string{"nope"}); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("expected unknown task error, got %v", err)
	}
	// Duplicate instruction across sides fails both.
	putFile(t, root, "cases/e1/instruction.md", "Do p1\n", 0600)
	report, err = CheckProject(root, nil)
	if err != nil || report.Bad != 2 {
		t.Fatalf("expected duplicate instruction failure: %+v %v", report, err)
	}
	// Restore and introduce reserved Dockerfile + credential file.
	putFile(t, root, "cases/e1/instruction.md", "Do e1\n", 0600)
	putFile(t, root, "cases/e1/input/Dockerfile", "FROM scratch\n", 0600)
	putFile(t, root, "cases/e1/input/.env", "SECRET=1\n", 0600)
	report, err = CheckProject(root, []string{"e1"})
	if err != nil || report.Bad != 1 {
		t.Fatalf("expected Dockerfile/.env failure: %+v %v", report, err)
	}
	joined := strings.Join(report.Tasks[0].Problems, "; ")
	if !strings.Contains(joined, "Dockerfile") || !strings.Contains(joined, "credential") {
		t.Fatalf("unexpected problems: %s", joined)
	}
}

func TestCheckProjectPairedAndExposureLog(t *testing.T) {
	root := t.TempDir()
	putFile(t, root, "project.toml", `
format = 2
name = "paired"
mode = "paired"
[tasks]
path = "inputs"
labels = "answers"
practice_dir = "dev"
exam_dir = "holdout"
practice = ["p1"]
exam = ["e1"]
[tasks.groups]
p1 = "g1"
e1 = "g2"
[evaluation]
wrong = "wrong.json"
`, 0600)
	putFile(t, root, "inputs/dev/p1.txt", "one", 0600)
	putFile(t, root, "answers/dev/p1.json", `{"answer":"1"}`, 0600)
	putFile(t, root, "inputs/holdout/e1.txt", "two", 0600)
	putFile(t, root, "answers/holdout/e1.json", `{"answer":"2"}`, 0600)
	putFile(t, root, "wrong.json", `{"answer":"0"}`, 0600)

	report, err := CheckProject(root, nil)
	if err != nil || report.Bad != 0 || report.Mode != "paired" {
		t.Fatalf("expected ok paired report, got %+v err=%v", report, err)
	}
	// Expose e1 by digest.
	digest, err := identity.File(filepath.Join(root, "inputs/holdout/e1.txt"))
	if err != nil {
		t.Fatal(err)
	}
	row, _ := json.Marshal(map[string]any{
		"mode": "paired", "source": "other", "digest": digest,
		"group": nil, "time": "2026-01-01T00:00:00Z", "plan_id": "abc",
	})
	putFile(t, root, ".hb/exposures.jsonl", string(row)+"\n", 0600)
	report, err = CheckProject(root, []string{"e1"})
	if err != nil || report.Bad != 1 || !strings.Contains(strings.Join(report.Tasks[0].Problems, ";"), "EXAM_EXPOSED") {
		t.Fatalf("expected EXAM_EXPOSED, got %+v err=%v", report, err)
	}
}

func TestCreateTinyExample(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "tiny")
	if err := CreateTinyExample(dir); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		"README.md",
		"prompt.txt",
		"weights.score.json",
		"wrong.json",
		"inputs/dev/example-practice.txt",
		"inputs/holdout/example-exam.txt",
		"answers/dev/example-practice.json",
		"answers/holdout/example-exam.json",
	} {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("missing %s: %v", rel, err)
		}
	}
	if err := CreateTinyExample(dir); err == nil {
		t.Fatal("expected non-empty directory error")
	}
}
