package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/experiment"
)

const notBlind = "未隔离（同用户测试，非盲考）"

func examCaptureStdout(t *testing.T, fn func()) string {
	t.Helper()
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = wr
	done := make(chan []byte)
	go func() { b, _ := io.ReadAll(rd); done <- b }()
	defer func() { os.Stdout = old }()
	fn()
	wr.Close()
	os.Stdout = old
	return string(<-done)
}

func treeHas(t *testing.T, root, marker string) bool {
	t.Helper()
	found := false
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || found {
			return nil
		}
		if raw, err := os.ReadFile(path); err == nil && bytes.Contains(raw, []byte(marker)) {
			found = true
		}
		return nil
	})
	return found
}

func assertNoMarkers(t *testing.T, what, text string) {
	t.Helper()
	for _, c := range rigCanaries {
		if strings.Contains(text, c) {
			t.Errorf("holdout marker %q leaked into %s", c, what)
		}
	}
}

// TestExamKnownMarkersNeverReachDevelopmentSide places markers in holdout
// tasks, answers and private grading data and checks every development-side
// surface: the exported project, materials, experiment state, ledger, logs,
// reports, HTML view, history/results output, published and exported
// packages, command output, the bytes returned by the exam server and the
// development model inputs. The positive control proves the markers are
// live: they are present in the grader's store and in the exam solver's
// model inputs. Same-user exams are refused by default; the explicit test
// mode labels every result as non-blind.
func TestExamKnownMarkersNeverReachDevelopmentSide(t *testing.T) {
	r := newExamRig(t, false, 1)
	for _, c := range rigCanaries {
		if !treeHas(t, r.storeDir, c) {
			t.Fatalf("positive control: marker %s missing from the grader store", c)
		}
		if treeHas(t, r.devDir, c) {
			t.Fatalf("marker %s in the exported development project", c)
		}
	}
	ownerCalls := len(r.model.snapshot())
	r.develop()
	devBodies := r.model.snapshot()[ownerCalls:]
	if len(devBodies) == 0 {
		t.Fatal("development made no model requests")
	}
	assertNoMarkers(t, "development model inputs", strings.Join(devBodies, "\n"))

	run := func(args ...string) (int, string) {
		var code int
		out := examCaptureStdout(t, func() { code, _ = examCLI(args, "", true) })
		return code, out
	}
	// Default: same-account exam refused before anything is sent.
	code, preview := run("exam", "--experiment", "000001")
	var pv map[string]any
	if err := json.Unmarshal([]byte(preview), &pv); err != nil || code != 1 || pv["plan_id"] == nil {
		t.Fatalf("exam preview: %d %s", code, preview)
	}
	plan := pv["plan_id"].(string)
	code, refused := run("exam", "--experiment", "000001", "--accept-plan", plan)
	if code == 0 || !strings.Contains(refused, "EXAM_NOT_ISOLATED") {
		t.Fatalf("same-user exam not refused by default: %d %s", code, refused)
	}
	examStart := len(r.model.snapshot())
	t.Setenv("HB_EXAM_SAME_USER_TEST", "1")
	code, done := run("exam", "--experiment", "000001", "--accept-plan", plan)
	var out map[string]any
	if err := json.Unmarshal([]byte(done), &out); err != nil || code != 0 {
		t.Fatalf("exam: %d %s", code, done)
	}
	if out["blind"] != false || out["isolation"] != "same-user-test" || !strings.Contains(out["notice"].(string), notBlind) {
		t.Fatalf("exam output not labeled non-blind: %v", out)
	}
	examBodies := strings.Join(r.model.snapshot()[examStart:], "\n")
	if !strings.Contains(examBodies, rigTicketCanary) {
		t.Fatal("positive control: the exam solver never received the holdout ticket")
	}
	for _, b := range r.model.snapshot() {
		if strings.Contains(b, "This is the portable file editor.") {
			assertNoMarkers(t, "developer editor model input", b)
		}
	}
	_, again := run("exam", "--experiment", "000001", "--accept-plan", plan)

	// Every remaining development-side surface.
	state := filepath.Join(r.devDir, ".hb/experiments/000001/state")
	reportPaths, err := experiment.WriteReport(state)
	if err != nil {
		t.Fatal(err)
	}
	report, _ := os.ReadFile(reportPaths["json"].(string))
	var rep map[string]any
	if err := json.Unmarshal(report, &rep); err != nil {
		t.Fatal(err)
	}
	exams, _ := rep["exams"].([]any)
	if len(exams) != 1 || exams[0].(map[string]any)["blind"] != false || !strings.Contains(exams[0].(map[string]any)["notice"].(string), notBlind) {
		t.Fatalf("report.json exam row not labeled non-blind: %v", exams)
	}
	md, _ := os.ReadFile(reportPaths["text"].(string))
	if !strings.Contains(string(md), notBlind) {
		t.Fatal("report.md not labeled non-blind")
	}
	published, err := experiment.PublishState(state)
	if err != nil {
		t.Fatal(err)
	}
	pubs, _ := filepath.Glob(filepath.Join(published, "exam-*.json"))
	if len(pubs) != 1 {
		t.Fatalf("published exam record missing: %v", pubs)
	}
	exportDir := filepath.Join(t.TempDir(), "exported")
	if _, err := experiment.Export(state, exportDir); err != nil {
		t.Fatal(err)
	}
	html := filepath.Join(t.TempDir(), "view.html")
	viewOut := examCaptureStdout(t, func() {
		if c, _ := viewCLI([]string{"view", "--state", state, "--out", html}, true); c != 0 {
			t.Errorf("view failed: %d", c)
		}
	})
	if raw, err := os.ReadFile(html); err != nil || !strings.Contains(string(raw), notBlind) {
		t.Fatalf("HTML view not labeled non-blind: %v", err)
	}
	cli := func(args ...string) string {
		return examCaptureStdout(t, func() {
			runStandalone(append([]string{"--json"}, args...), bufio.NewReader(strings.NewReader("")), false, nil)
		})
	}
	results, list, status := cli("results"), cli("results", "--list"), cli("status")
	for what, text := range map[string]string{"exam preview": preview, "exam refusal": refused, "exam output": done, "exam reuse": again,
		"view output": viewOut, "results": results, "results --list": list, "status": status, "wire bytes": string(r.wireBytes())} {
		assertNoMarkers(t, what, text)
	}
	for what, dir := range map[string]string{"development project and state": r.devDir, "published results": published, "exported package": exportDir, "html": filepath.Dir(html)} {
		for _, c := range rigCanaries {
			if treeHas(t, dir, c) {
				t.Errorf("holdout marker %s leaked into %s", c, what)
			}
		}
	}
}
