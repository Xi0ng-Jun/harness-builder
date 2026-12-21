package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

type viewTestBuilder struct {
	root string
	seq  int64
}

func viewTestMkdir(t *testing.T, root string, parts ...string) string {
	t.Helper()
	path := filepath.Join(append([]string{root}, parts...)...)
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func viewTestWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func viewTestJSON(t *testing.T, value any) string {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (b *viewTestBuilder) entry(t *testing.T, kind string, data map[string]any) {
	t.Helper()
	b.seq++
	stamp := "2025-01-01T00:00:" + fmt.Sprintf("%02d", int(b.seq%60)) + "+00:00"
	line := viewTestJSON(t, map[string]any{"seq": b.seq, "time": stamp, "kind": kind, "data": data})
	path := filepath.Join(b.root, "ledger", "ledger.jsonl")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteString(line + "\n"); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err = file.Close(); err != nil {
		t.Fatal(err)
	}
}

func viewTestSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		var raw []byte
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			raw = []byte(target)
		} else if info.Mode().IsRegular() {
			raw, err = os.ReadFile(path)
			if err != nil {
				return err
			}
		}
		sum := sha256.Sum256(raw)
		out[rel] = fmt.Sprintf("%v|%d|%d|%s", info.Mode(), info.Size(), info.ModTime().UnixNano(), hex.EncodeToString(sum[:]))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func viewTestCap(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	fn()
	w.Close()
	os.Stdout = old
	raw := make([]byte, 0, 4096)
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		raw = append(raw, buf[:n]...)
		if err != nil {
			break
		}
	}
	r.Close()
	return string(raw)
}

func viewTestRun(t *testing.T, args ...string) (int, bool, string) {
	t.Helper()
	var code int
	var handled bool
	out := viewTestCap(t, func() { code, handled = viewCLI(args, false) })
	return code, handled, out
}

func viewTestRows(page string) [][]string {
	rowRE := regexp.MustCompile(`(?s)<tr>(.*?)</tr>`)
	cellRE := regexp.MustCompile(`(?s)<t[dh][^>]*>(.*?)</t[dh]>`)
	tagRE := regexp.MustCompile(`(?s)<[^>]*>`)
	spaceRE := regexp.MustCompile(`\s+`)
	rows := [][]string{}
	for _, rm := range rowRE.FindAllStringSubmatch(page, -1) {
		row := []string{}
		for _, cm := range cellRE.FindAllStringSubmatch(rm[1], -1) {
			text := html.UnescapeString(tagRE.ReplaceAllString(cm[1], " "))
			row = append(row, strings.TrimSpace(spaceRE.ReplaceAllString(text, " ")))
		}
		rows = append(rows, row)
	}
	return rows
}

func viewTestCard(page, version string) string {
	marker := `<details class="ver`
	for _, part := range strings.Split(page, marker)[1:] {
		if strings.Contains(part, `id="ver-`+version+`"`) {
			return html.UnescapeString(regexp.MustCompile(`(?s)<[^>]*>`).ReplaceAllString(strings.Split(part, "</details>")[0], " "))
		}
	}
	return ""
}

func viewTestState(t *testing.T) *viewTestBuilder {
	t.Helper()
	root := filepath.Join(t.TempDir(), "project", "state")
	if err := os.MkdirAll(filepath.Join(root, "ledger"), 0700); err != nil {
		t.Fatal(err)
	}
	return &viewTestBuilder{root: root}
}

func TestViewCompleteReadOnlyPage(t *testing.T) {
	b := viewTestState(t)
	root := b.root
	payload := "<script>alert(1)</script>"
	cfg := map[string]any{
		"models": map[string]any{"solver": "solver-x", "developer": "dev-x"},
		"limits": map[string]any{"dev_seconds": 600, "dev_budget": map[string]any{"requests": 41}},
		"score":  map[string]any{"file": "score.json", "key": "score"},
		"split":  map[string]any{"practice": []any{"p1"}, "exam": []any{"e1"}, "hash": "split-hash"},
		"exam":   map[string]any{"repeats": 1, "aggregate": "mean", "failure_score": 0},
	}
	b.entry(t, "scenario", map[string]any{"path": "/scenario", "hash": "scenario-hash", "config": cfg})
	b.entry(t, "split_locked", map[string]any{"split": map[string]any{"practice": []any{"p1"}, "exam": []any{"e1"}, "hash": "split-hash"}})
	b.entry(t, "harness_saved", map[string]any{"version": "v0", "hash": "0123456789abcdef0123", "note": "initial harness"})
	b.entry(t, "harness_saved", map[string]any{"version": "v1", "hash": "1111111111111111111", "note": "First attempt"})
	b.entry(t, "harness_saved", map[string]any{"version": "v2", "hash": "2222222222222222222", "note": "Review note: " + payload})
	for _, version := range []string{"v0", "v1", "v2"} {
		viewTestWrite(t, filepath.Join(root, "harness", "versions", version, "MANIFEST.md"), "Manifest "+version+"\n")
	}
	viewTestWrite(t, filepath.Join(root, "harness", "versions", "v1", "changes.txt"), "First draft\n")
	viewTestWrite(t, filepath.Join(root, "harness", "versions", "v2", "changes.txt"), "Check all answer fields\nFile example: "+payload+"\n")
	viewTestWrite(t, filepath.Join(root, "harness", "versions", "v2", "MANIFEST.md"), "Manifest: correct solver\nManifest example: "+payload+"\n")
	b.entry(t, "dev_session_started", map[string]any{"session": "s0001", "remaining_seconds": 600})
	runs := []struct {
		run, task, version, pool string
		score                    any
	}{
		{"r0001", "p1", "v0", "baseline", json.Number("0.0")},
		{"r0002", "p1", "v1", "dev", json.Number("0.0")},
		{"r0003", "p1", "v2", "dev", json.Number("1.0")},
	}
	for _, run := range runs {
		data := map[string]any{"area": "dev", "pool": run.pool, "run": run.run, "task": run.task,
			"version": run.version, "harness_hash": "h-" + run.version, "condition_id": "c-" + run.version,
			"model_allowed": true, "invalid": map[string]any{"verdict": "valid"},
			"run_result":   map[string]any{"seconds": 1, "exit_code": 0},
			"score_result": map[string]any{"exit_code": 0, "timed_out": false},
			"usage":        map[string]any{}, "score": run.score}
		if run.version == "v0" {
			data["condition_id"], data["harness_hash"], data["version"] = "c-v0", "h-v2", "v2"
		}
		b.entry(t, "run_finished", data)
		viewTestWrite(t, filepath.Join(root, "dev", "runs", run.run, "score", "score.json"), viewTestJSON(t, map[string]any{"score": run.score}))
	}
	b.entry(t, "delivery_designated", map[string]any{"version": "v1", "hash": "1111111111111111111"})
	b.entry(t, "delivery_designated", map[string]any{"version": "v2", "hash": "2222222222222222222"})
	b.entry(t, "delivery_checked", map[string]any{"outcome": "passed", "version": "v2", "hash": "2222222222222222222"})
	b.entry(t, "score_finished", map[string]any{"area": "dev", "score": "s0001", "task": "p1", "source": "/partial-product",
		"score_result": map[string]any{"exit_code": 0, "timed_out": false}})
	viewTestWrite(t, filepath.Join(root, "dev", "scores", "s0001", "score", "score.json"), viewTestJSON(t, map[string]any{"score": 0.5}))
	b.entry(t, "dev_session_finished", map[string]any{"session": "s0001", "seconds": 73,
		"usage": map[string]any{"pool": "dev", "requests": 7, "input_tokens": 210, "output_tokens": 42, "total_tokens": 252}})
	b.entry(t, "exam_started", map[string]any{"exam": "x0001",
		"objects": []any{map[string]any{"name": "delivered", "version": "v2", "hash": "h2"}, map[string]any{"name": "general", "version": "v0", "hash": "h0"}},
		"tasks":   []any{"e1"}, "settings": map[string]any{"repeats": 1, "aggregate": "mean", "failure_score": 0}})
	b.entry(t, "exam_run", map[string]any{"exam": "x0001", "object": "delivered", "task": "e1", "repeat": 1, "attempt": 1,
		"area": "exam/x0001", "run": "r0101", "outcome": "scored", "score": json.Number("1.0")})
	b.entry(t, "exam_run", map[string]any{"exam": "x0001", "object": "general", "task": "e1", "repeat": 1, "attempt": 1,
		"area": "exam/x0001", "run": "r0102", "outcome": "scored", "score": json.Number("0.0")})
	for _, run := range []struct {
		run, version string
		tokens       int64
	}{{"r0101", "v2", 100}, {"r0102", "v0", 0}} {
		b.entry(t, "run_finished", map[string]any{"area": "exam/x0001", "pool": "exam", "run": run.run, "task": "e1", "version": run.version,
			"run_result": map[string]any{"seconds": 1, "exit_code": 0},
			"usage":      map[string]any{"requests": 3, "total_tokens": run.tokens},
			"invalid":    map[string]any{"verdict": "valid"}})
	}
	b.entry(t, "exam_finished", map[string]any{"exam": "x0001", "results": map[string]any{
		"delivered": map[string]any{"aggregate": json.Number("1.0"), "counted": 1, "no_score": 0, "without_valid_run": []any{}},
		"general":   map[string]any{"aggregate": json.Number("0.0"), "counted": 1, "no_score": 0, "without_valid_run": []any{}},
	}, "changed_since_start": []any{}})

	before := viewTestSnapshot(t, root)
	out := filepath.Join(t.TempDir(), "page.html")
	code, handled, stdout := viewTestRun(t, "--state", root, "view", "--out", out)
	if code != 0 || !handled {
		t.Fatalf("view failed: code=%d handled=%v stdout=%q", code, handled, stdout)
	}
	if !reflect.DeepEqual(before, viewTestSnapshot(t, root)) {
		t.Fatal("view modified the state directory")
	}
	if info, err := os.Stat(out); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("output permissions: %v %v", info, err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	decoded := html.UnescapeString(page)
	for _, text := range []string{"现在", "版本", "练习题", "考试", "花费", "去哪里看"} {
		if !strings.Contains(page, text) {
			t.Fatalf("missing text %q", text)
		}
	}
	for _, anchor := range []string{"overview", "versions", "practice", "exam", "costs", "runs"} {
		if !strings.Contains(page, `href="#`+anchor+`"`) || !strings.Contains(page, `<section id="`+anchor+`">`) {
			t.Fatalf("missing anchor %q", anchor)
		}
	}
	if strings.Contains(page, payload) {
		t.Fatal("unescaped payload in page")
	}
	for _, prefix := range []string{"Review note: ", "Manifest example: ", "File example: "} {
		if !strings.Contains(decoded, prefix+payload) {
			t.Fatalf("payload missing after unescape: %q", prefix)
		}
	}
	if !strings.Contains(page, `<span class="da">`) || !strings.Contains(page, `<span class="dd">`) {
		t.Fatal("diff coloring missing")
	}
	if !strings.Contains(page, "+Check all answer fields") || !strings.Contains(page, "-First draft") {
		t.Fatal("diff content missing")
	}
	for _, version := range []string{"v0", "v1", "v2"} {
		if viewTestCard(page, version) == "" {
			t.Fatalf("missing version card %s", version)
		}
	}
	v1, v2 := viewTestCard(page, "v1"), viewTestCard(page, "v2")
	if !strings.Contains(v1, "曾提名") || strings.Contains(v1, "最后提名") || !strings.Contains(v1, "First attempt") {
		t.Fatalf("bad v1 card: %s", v1)
	}
	if !strings.Contains(v2, "最后提名") || !strings.Contains(v2, "交付检查：passed") || !strings.Contains(v2, "交付版本") {
		t.Fatalf("bad v2 card: %s", v2)
	}
	if !strings.Contains(page, "▲ +1.0 相对基线") || !strings.Contains(page, "✓ 交付检查通过") {
		t.Fatal("summary tiles missing delta or delivery")
	}
	rows := viewTestRows(page)
	requests := false
	seconds := false
	costs := false
	partial := false
	for _, row := range rows {
		if len(row) > 0 && row[0] == "requests" && len(row) > 2 && row[1] == "7" && row[2] == "41" {
			requests = true
		}
		if len(row) > 0 && row[0] == "开发时间（秒）" && len(row) > 2 && row[1] == "73" && row[2] == "600" {
			seconds = true
		}
		if len(row) > 0 && row[0] == "开发 agent" && len(row) >= 7 && row[1] == "7" && row[len(row)-1] == "252" {
			costs = true
		}
		if len(row) > 1 && row[0] == "dev/s0001" && row[2] == "p1" && row[4] == "0.5" {
			partial = true
		}
		for _, cell := range row {
			if strings.Contains(cell, "0.5") && row[0] == "p1" && len(row) <= 4 {
				t.Fatal("partial scoring leaked into practice matrix")
			}
		}
	}
	if !requests || !seconds || !costs || !partial {
		t.Fatalf("table rows missing: requests=%v seconds=%v costs=%v partial=%v", requests, seconds, costs, partial)
	}
	if !strings.Contains(decoded, "harbor view") || !strings.Contains(decoded, "dev/runs/r0003") || !strings.Contains(decoded, "x0001") {
		t.Fatal("run details missing")
	}
	if strings.Contains(page, "@import") || strings.Contains(page, "url(") || regexp.MustCompile(`(?i)(?:src|href)\s*=\s*["'](?:https?:)?//`).MatchString(page) {
		t.Fatal("page loads external resources")
	}
}

func TestViewLivePartialLedgerAndDefaultOutput(t *testing.T) {
	b := viewTestState(t)
	root := b.root
	b.entry(t, "scenario", map[string]any{"config": map[string]any{"models": map[string]any{"solver": "s", "developer": "d"},
		"split": map[string]any{"practice": []any{"p1", "p2"}, "exam": []any{}}, "limits": map[string]any{}}})
	b.entry(t, "split_locked", map[string]any{"split": map[string]any{"practice": []any{"p1", "p2"}, "exam": []any{}}})
	b.entry(t, "harness_saved", map[string]any{"version": "v0", "hash": "abc"})
	viewTestWrite(t, filepath.Join(root, "harness", "versions", "v0", "MANIFEST.md"), "initial harness\n")
	b.entry(t, "dev_session_started", map[string]any{"session": "s0042"})
	b.entry(t, "op_request", map[string]any{"id": "pending-probe", "op": "run", "args": map[string]any{"task": "p2"}})
	b.entry(t, "run_started", map[string]any{"area": "dev", "pool": "dev", "run": "r0042", "task": "p2", "version": "v0"})
	logRows := []any{
		map[string]any{"pool": "dev", "owner": "developer/s0042", "requests": 1},
		map[string]any{"pool": "dev", "owner": "dev/runs/r0042", "requests": 1},
		map[string]any{"pool": "baseline", "owner": "dev/runs/r0020", "requests": 18},
	}
	var logText strings.Builder
	for _, row := range logRows {
		logText.WriteString(viewTestJSON(t, row) + "\n")
	}
	viewTestWrite(t, filepath.Join(root, "model-requests.jsonl"), logText.String())
	ledgerPath := filepath.Join(root, "ledger", "ledger.jsonl")
	file, err := os.OpenFile(ledgerPath, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteString(`{"seq":999,"kind":"run_finished"`); err != nil {
		t.Fatal(err)
	}
	file.Close()
	viewTestWrite(t, filepath.Join(root, "busy.lock"), viewTestJSON(t, map[string]any{"what": "development session", "pid": os.Getpid()})+"\n")
	cwd := t.TempDir()
	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	before := viewTestSnapshot(t, root)
	code, handled, _ := viewTestRun(t, "--scenario", filepath.Join(cwd, "absent"), "--state", root, "view")
	if code != 0 || !handled {
		t.Fatalf("live view failed: %d %v", code, handled)
	}
	if !reflect.DeepEqual(before, viewTestSnapshot(t, root)) {
		t.Fatal("live view modified state")
	}
	raw, err := os.ReadFile(filepath.Join(cwd, "hb-view.html"))
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	for _, term := range []string{"正在进行", "initial harness", "development session", "pid " + strconv.Itoa(os.Getpid()), "不测试锁", "此 PID 在本机存在"} {
		if !strings.Contains(page, term) {
			t.Fatalf("missing live term %q", term)
		}
	}
	rows := viewTestRows(page)
	foundOp, foundRun, foundRequests := false, false, false
	for _, row := range rows {
		joined := strings.Join(row, " | ")
		if strings.Contains(joined, "pending-probe") && strings.Contains(joined, "p2") {
			foundOp = true
		}
		if strings.Contains(joined, "dev/r0042") && strings.Contains(joined, "p2") && strings.Contains(joined, "v0") {
			foundRun = true
		}
		if len(row) >= 2 && row[0] == "requests" && row[1] == "2" {
			foundRequests = true
		}
	}
	if !foundOp || !foundRun || !foundRequests {
		t.Fatalf("missing live rows: op=%v run=%v requests=%v", foundOp, foundRun, foundRequests)
	}
}

func TestViewRefusesUnsafeOutputAndCorruptLedger(t *testing.T) {
	b := viewTestState(t)
	root := b.root
	b.entry(t, "scenario", map[string]any{"config": map[string]any{}})
	out := filepath.Join(t.TempDir(), "page.html")
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	before := viewTestSnapshot(t, root)
	for _, target := range []string{filepath.Join(root, "nested", "page.html"), filepath.Join(alias, "ledger", "head.json")} {
		code, handled, _ := viewTestRun(t, "--state", root, "view", "--out", target)
		if code != 1 || !handled {
			t.Fatalf("accepted output %s: %d %v", target, code, handled)
		}
		if _, err := os.Stat(target); err == nil {
			t.Fatalf("created refused output %s", target)
		}
	}
	if !reflect.DeepEqual(before, viewTestSnapshot(t, root)) {
		t.Fatal("refused output changed state")
	}
	if code, _, _ := viewTestRun(t, "--state", root, "view", "--out", out); code != 0 {
		t.Fatal("normal view failed")
	}
	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(root, "ledger", "ledger.jsonl"), out); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := viewTestRun(t, "--state", root, "view", "--out", out); code != 1 {
		t.Fatal("accepted hard-linked output")
	}
	if err := os.Remove(out); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(out, []byte("previous snapshot"), 0600); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(filepath.Join(root, "ledger", "ledger.jsonl"), os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = file.WriteString("broken record\n"); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if code, _, _ := viewTestRun(t, "--state", root, "view", "--out", out); code != 1 {
		t.Fatal("accepted corrupt ledger")
	}
	if raw, err := os.ReadFile(out); err != nil || string(raw) != "previous snapshot" {
		t.Fatalf("existing output damaged: %q %v", raw, err)
	}
	if code, _, _ := viewTestRun(t, "--state", filepath.Join(t.TempDir(), "missing"), "view", "--out", out); code != 1 {
		t.Fatal("accepted missing state")
	}
}

func TestViewFailsClosedForLinkedInputsAndSecrets(t *testing.T) {
	b := viewTestState(t)
	root := b.root
	b.entry(t, "scenario", map[string]any{"config": map[string]any{"score": map[string]any{"file": "score.json", "key": "score"},
		"split": map[string]any{"practice": []any{"p1"}, "exam": []any{}}}})
	b.entry(t, "split_locked", map[string]any{"split": map[string]any{"practice": []any{"p1"}, "exam": []any{}}})
	b.entry(t, "dev_session_started", map[string]any{"session": "s1"})
	b.entry(t, "run_finished", map[string]any{"area": "dev", "pool": "dev", "run": "r1", "task": "p1", "version": "v0",
		"invalid": map[string]any{"verdict": "valid"}, "score_result": map[string]any{"exit_code": 0}})
	outside := t.TempDir()
	viewTestWrite(t, filepath.Join(outside, "secret.txt"), "SECRET-DO-NOT-LEAK\n")
	viewTestWrite(t, filepath.Join(root, "dev", "runs", "r1", "score", "real.json"), `{"score": 1.0}`)
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "dev", "runs", "r1", "score", "score.json")); err != nil {
		t.Fatal(err)
	}
	viewTestWrite(t, filepath.Join(root, "harness", "versions", "v0", "MANIFEST.md"), "manifest\n")
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "harness", "versions", "v0", "link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "model-requests.jsonl")); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "view.html")
	if code, _, _ := viewTestRun(t, "--state", root, "view", "--out", out); code != 0 {
		t.Fatal("view should render with unsafe records degraded, not leak")
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	if strings.Contains(page, "SECRET-DO-NOT-LEAK") {
		t.Fatal("secret content leaked through linked input")
	}
	if !strings.Contains(page, "无法读取分数") {
		t.Fatal("linked score file was not refused")
	}
	// A linked ledger must fail closed.
	state2 := t.TempDir()
	if err := os.MkdirAll(filepath.Join(state2, "ledger"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "ledger", "ledger.jsonl"), filepath.Join(state2, "ledger", "ledger.jsonl")); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := viewTestRun(t, "--state", state2, "view", "--out", filepath.Join(t.TempDir(), "x.html")); code != 1 {
		t.Fatal("accepted linked ledger")
	}
}

func TestViewMissingAndUnreadableScores(t *testing.T) {
	b := viewTestState(t)
	root := b.root
	b.entry(t, "scenario", map[string]any{"config": map[string]any{"score": map[string]any{"file": "score.json", "key": "score"},
		"split": map[string]any{"practice": []any{"p1", "p2"}, "exam": []any{}}}})
	b.entry(t, "split_locked", map[string]any{"split": map[string]any{"practice": []any{"p1", "p2"}, "exam": []any{}}})
	b.entry(t, "harness_saved", map[string]any{"version": "v0", "hash": "h0"})
	viewTestWrite(t, filepath.Join(root, "harness", "versions", "v0", "MANIFEST.md"), "initial\n")
	for i, task := range []string{"p1", "p2"} {
		run := fmt.Sprintf("r%04d", i+1)
		b.entry(t, "run_finished", map[string]any{"area": "dev", "pool": "dev", "run": run, "task": task, "version": "v0",
			"run_result": map[string]any{"seconds": 1, "exit_code": 0}, "score_result": map[string]any{"exit_code": 0, "timed_out": false},
			"usage": nil, "invalid": map[string]any{"verdict": "valid"}})
		scoreDir := viewTestMkdir(t, root, "dev", "runs", run, "score")
		if i == 1 {
			viewTestWrite(t, filepath.Join(scoreDir, "score.json"), "not JSON")
		}
	}
	out := filepath.Join(t.TempDir(), "scores.html")
	if code, _, _ := viewTestRun(t, "--state", root, "view", "--out", out); code != 0 {
		t.Fatal("view failed")
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	rows := viewTestRows(string(raw))
	for task, status := range map[string]string{"p1": "缺失", "p2": "无法读取分数"} {
		found := false
		for _, row := range rows {
			if len(row) > 1 && row[0] == task && strings.Contains(strings.Join(row[1:], " "), status) {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing row status for %s: %q", task, status)
		}
	}
}

func TestViewVersionClosestBaseAndFallback(t *testing.T) {
	b := viewTestState(t)
	root := b.root
	b.entry(t, "scenario", map[string]any{"config": map[string]any{"split": map[string]any{"practice": []any{"p1"}, "exam": []any{}}}})
	b.entry(t, "split_locked", map[string]any{"split": map[string]any{"practice": []any{"p1"}, "exam": []any{}}})
	notes := strings.Builder{}
	for i := 0; i < 30; i++ {
		notes.WriteString(fmt.Sprintf("rule %d\n", i))
	}
	// Create files and matching harness_saved events with explicit versions.
	versions := []struct {
		name  string
		files map[string]string
	}{
		{"v1", map[string]string{"start": "run\n", "notes.md": notes.String()}},
		{"v2", map[string]string{"start": "something else\n", "tool.py": "x = 1\n", "more.txt": "y\n"}},
		{"v3", map[string]string{"start": "run\n", "notes.md": notes.String() + "rule 30\n"}},
	}
	// v0 is only the initial saved version.
	b.entry(t, "harness_saved", map[string]any{"version": "v0", "hash": "h0"})
	viewTestWrite(t, filepath.Join(root, "harness", "versions", "v0", "MANIFEST.md"), "initial\n")
	for _, v := range versions {
		b.entry(t, "harness_saved", map[string]any{"version": v.name, "hash": "hash-" + v.name})
		for name, content := range v.files {
			viewTestWrite(t, filepath.Join(root, "harness", "versions", v.name, name), content)
		}
	}
	out := filepath.Join(t.TempDir(), "branch.html")
	if code, _, _ := viewTestRun(t, "--state", root, "view", "--out", out); code != 0 {
		t.Fatal("view failed")
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	card := viewTestCard(page, "v3")
	for _, want := range []string{"v1 → v3", "最接近 v1（不是上一编号）", "1 个文件不同", "系统不记录版本之间的派生关系", "+rule 30"} {
		if !strings.Contains(card, want) {
			t.Fatalf("v3 card missing %q: %s", want, card)
		}
	}
	if strings.Contains(card, "v2 → v3") || strings.Contains(card, "tool.py") {
		t.Fatal("v3 compared with the wrong base")
	}
	for i := 0; i <= viewVersionLimits.treeEntries; i++ {
		p := filepath.Join(root, "harness/versions/v3", fmt.Sprintf("entry-%d", i))
		if err := os.WriteFile(p, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	out2 := filepath.Join(t.TempDir(), "large.html")
	if code, _, _ := viewTestRun(t, "--state", root, "view", "--out", out2); code != 0 {
		t.Fatal("fallback view failed")
	}
	raw, err = os.ReadFile(out2)
	if err != nil {
		t.Fatal(err)
	}
	card = viewTestCard(string(raw), "v3")
	for _, want := range []string{"v2 → v3", "退回与上一编号 v2", "目录过大，未比较"} {
		if !strings.Contains(card, want) {
			t.Fatalf("fallback card missing %q: %s", want, card)
		}
	}
}

func TestViewExamComparisonAndUpstreamErrors(t *testing.T) {
	b := viewTestState(t)
	root := b.root
	b.entry(t, "scenario", map[string]any{"config": map[string]any{
		"split": map[string]any{"practice": []any{}, "exam": []any{"e1", "e2"}},
		"exam":  map[string]any{"aggregate": "mean", "repeats": 1, "failure_score": 0},
	}})
	b.entry(t, "split_locked", map[string]any{"split": map[string]any{"practice": []any{}, "exam": []any{"e1", "e2"}}})
	b.entry(t, "harness_saved", map[string]any{"version": "v1", "hash": "h1"})
	viewTestWrite(t, filepath.Join(root, "harness", "versions", "v1", "MANIFEST.md"), "v1\n")
	b.entry(t, "exam_started", map[string]any{"exam": "x0001",
		"objects":  []any{map[string]any{"name": "delivered", "version": "v1", "hash": "h1"}, map[string]any{"name": "general", "version": "v0", "hash": "h0"}, map[string]any{"name": "delivered-without-model", "version": "v0", "hash": "h0", "model": false}},
		"tasks":    []any{"e1", "e2"},
		"settings": map[string]any{"repeats": 1, "aggregate": "mean", "failure_score": 0}})
	for _, spec := range []struct {
		run, task, object, version string
		errN                       int64
		score                      string
	}{{"r0001", "e1", "delivered", "v1", 2, "1.0"}, {"r0002", "e2", "delivered", "v1", 0, "1.0"},
		{"r0003", "e1", "general", "v0", 0, "0.0"}, {"r0004", "e2", "general", "v0", 0, "0.0"},
		{"r0005", "e1", "delivered-without-model", "v0", 0, "0.0"}, {"r0006", "e2", "delivered-without-model", "v0", 0, "0.0"}} {
		score := json.Number(spec.score)
		b.entry(t, "exam_run", map[string]any{"exam": "x0001", "object": spec.object, "task": spec.task, "repeat": 1, "attempt": 1,
			"area": "exam/x0001", "run": spec.run, "outcome": "scored", "score": score})
		requests := int64(1)
		tokens := int64(100)
		if spec.object != "delivered" {
			requests, tokens = 0, 0
		}
		b.entry(t, "run_finished", map[string]any{"area": "exam/x0001", "pool": "exam", "run": spec.run, "task": spec.task, "version": spec.version,
			"run_result": map[string]any{"seconds": 1, "exit_code": 0},
			"usage":      map[string]any{"requests": requests, "total_tokens": tokens, "upstream_errors": spec.errN},
			"invalid":    map[string]any{"verdict": "valid"}})
	}
	b.entry(t, "exam_finished", map[string]any{"exam": "x0001", "results": map[string]any{
		"delivered":               map[string]any{"aggregate": json.Number("1.0"), "counted": 2, "no_score": 0, "without_valid_run": []any{}},
		"general":                 map[string]any{"aggregate": json.Number("0.0"), "counted": 2, "no_score": 0, "without_valid_run": []any{}},
		"delivered-without-model": map[string]any{"aggregate": json.Number("0.0"), "counted": 2, "no_score": 0, "without_valid_run": []any{}},
	}, "changed_since_start": []any{}})
	out := filepath.Join(t.TempDir(), "view-err.html")
	if code, _, _ := viewTestRun(t, "--state", root, "view", "--out", out); code != 0 {
		t.Fatal("view failed")
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	page := string(raw)
	rows := viewTestRows(page)
	var header, delivered, general, without []string
	for _, row := range rows {
		if len(row) > 0 && row[0] == "对象" {
			header = row
		}
		switch {
		case len(row) > 0 && row[0] == "delivered":
			delivered = row
		case len(row) > 0 && row[0] == "general":
			general = row
		case len(row) > 0 && row[0] == "delivered-without-model":
			without = row
		}
	}
	wantHeader := []string{"对象", "版本", "模型", "汇总（mean）", "相对基线", "e1", "e2", "耗时", "请求数", "Token"}
	if !reflect.DeepEqual(header, wantHeader) {
		t.Fatalf("header %#v", header)
	}
	if len(delivered) < 8 {
		t.Fatalf("delivered row %#v", delivered)
	}
	if delivered[5] != "第 1 次 / 尝试 1：1.0（scored） · 上游错误 2" || delivered[6] != "第 1 次 / 尝试 1：1.0（scored）" {
		t.Fatalf("delivered cells %#v", delivered)
	}
	if strings.Contains(page, "上游错误 0") {
		t.Fatal("zero upstream errors should not be shown")
	}
	if len(general) < 5 || general[3] != "0.0" || general[4] != "—" {
		t.Fatalf("general row %#v", general)
	}
	if len(without) < 8 || without[2] != "禁用" || without[3] != "0.0" || without[4] != "0" || without[8] != "0" || without[9] != "0" {
		t.Fatalf("without-model row %#v", without)
	}
	if len(delivered) < 10 || delivered[8] != "2" || delivered[9] != "200" {
		t.Fatalf("cost joining %#v", delivered)
	}
}

func TestViewProjectAndExperimentResolution(t *testing.T) {
	project := t.TempDir()
	b := &viewTestBuilder{root: filepath.Join(project, "mystate")}
	if err := os.MkdirAll(filepath.Join(b.root, "ledger"), 0700); err != nil {
		t.Fatal(err)
	}
	b.entry(t, "scenario", map[string]any{"config": map[string]any{}})
	viewTestWrite(t, filepath.Join(project, "project.toml"), "state = \"mystate\"\n")
	cwd := t.TempDir()
	old, _ := os.Getwd()
	if err := os.Chdir(cwd); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	if code, _, _ := viewTestRun(t, "view", "--out", filepath.Join(cwd, "x.html")); code != 2 {
		t.Fatal("missing project.toml should be a usage error")
	}
	if err := os.Chdir(project); err != nil {
		t.Fatal(err)
	}
	// Remove project state so latest experiment selection can be tested separately.
	if err := os.WriteFile(filepath.Join(project, "project.toml"), []byte("state = \"mystate\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "proj.html")
	if code, _, _ := viewTestRun(t, "view", "--out", out); code != 0 {
		t.Fatal("project view failed")
	}
	expRoot := filepath.Join(project, ".hb", "experiments", "000001", "state")
	if err := os.MkdirAll(filepath.Join(expRoot, "ledger"), 0700); err != nil {
		t.Fatal(err)
	}
	eb := &viewTestBuilder{root: expRoot}
	eb.entry(t, "scenario", map[string]any{"config": map[string]any{"models": map[string]any{"solver": "latest-model"}}})
	if code, _, _ := viewTestRun(t, "view", "--out", out); code != 0 {
		t.Fatal("latest experiment view failed")
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "latest-model") {
		t.Fatal("latest experiment was not selected")
	}
	if code, _, _ := viewTestRun(t, "--state", b.root, "view", "--experiment", "000001", "--out", out); code != 1 {
		t.Fatal("expected conflict between --state and --experiment")
	}
}
