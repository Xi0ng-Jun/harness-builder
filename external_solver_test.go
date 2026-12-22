package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/site"
)

func makeFakeClaudeRuntime(t *testing.T, dir string) {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo "2.1.302"
  exit 0
fi
# Read stdin prompt so pipes do not fail.
cat >/dev/null
# Make one metered Messages call via the gateway using ANTHROPIC_BASE_URL + ANTHROPIC_AUTH_TOKEN.
python3 - <<'PY'
import json, os, urllib.request
url = os.environ["ANTHROPIC_BASE_URL"].rstrip("/") + "/v1/messages"
req = urllib.request.Request(
    url,
    data=json.dumps({"model": os.environ["ANTHROPIC_MODEL"], "max_tokens": 16, "messages": [{"role": "user", "content": "hi"}]}).encode(),
    headers={"content-type": "application/json", "x-api-key": os.environ["ANTHROPIC_API_KEY"]},
)
with urllib.request.urlopen(req, timeout=10) as resp:
    data = json.loads(resp.read())
with open("answer.txt", "w") as f:
    f.write(data["content"][0]["text"])
PY
`
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestExternalSolverProductEndToEnd(t *testing.T) {
	var solverCalls, devCalls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body struct {
			System string `json:"system"`
		}
		_ = json.NewDecoder(req.Body).Decode(&body)
		text := "ok"
		if strings.Contains(body.System, "This is the portable file editor.") {
			devCalls.Add(1)
			text = `{"files":{"guide.md":"Updated guide"},"reason":"nominate"}`
		} else {
			solverCalls.Add(1)
		}
		_ = json.NewEncoder(w).Encode(plan.Object{
			"model":   "offline",
			"content": []plan.Object{{"type": "text", "text": text}},
			"usage":   plan.Object{"input_tokens": 5, "output_tokens": 2},
		})
	}))
	defer upstream.Close()

	rtDir := filepath.Join(t.TempDir(), "claude-rt")
	makeFakeClaudeRuntime(t, rtDir)

	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_BASE_URL", upstream.URL)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "test-secret")

	// Prepare site with fake claude-code product registered.
	if _, err := site.Prepare(root, site.Options{
		Local:         true,
		Apply:         true,
		Model:         "offline",
		ExtraProducts: map[string]string{"claude-code": rtDir},
	}); err != nil {
		t.Fatal(err)
	}

	// Build minimal package project with [agent] product = "claude-code".
	for _, d := range []string{"cases/p1/input", "cases/e1/input", "grading", "private/p1/ref", "private/p1/wrong", "private/e1/ref", "private/e1/wrong"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	write := func(rel, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, rel), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("guide.md", "Initial guide.\n", 0o600)
	write("cases/p1/instruction.md", "Write ok to answer.txt.\n", 0o600)
	write("cases/e1/instruction.md", "Write ok to answer.txt (exam).\n", 0o600)
	write("grading/rule.md", "Exact match against ok.\n", 0o600)
	write("grading/grade", "#!/bin/sh\nif [ -f \"$HB_SUBMISSION_DIR/answer.txt\" ] && [ \"$(cat \"$HB_SUBMISSION_DIR/answer.txt\")\" = \"ok\" ]; then echo '{\"score\":1}'; else echo '{\"score\":0}'; fi\n", 0o755)
	write("private/p1/ref/answer.txt", "ok", 0o600)
	write("private/p1/wrong/answer.txt", "no", 0o600)
	write("private/e1/ref/answer.txt", "ok", 0o600)
	write("private/e1/wrong/answer.txt", "no", 0o600)

	proj := `format = 2
name = "ext-solver"

[tasks]
path = "cases"
practice = ["p1"]
exam = ["e1"]

[agent]
product = "claude-code"
model = "offline"
hours_per_task = 0.05
editable = ["guide.md"]

[evaluation]
rule = "grading/rule.md"
command = ["./grade"]
artifact = "answer.txt"

[evaluation.checks.p1]
reference = "private/p1/ref"
wrong = "private/p1/wrong"
score = 1
wrong_score = 0
empty_score = 0

[evaluation.checks.e1]
reference = "private/e1/ref"
wrong = "private/e1/wrong"
score = 1
wrong_score = 0
empty_score = 0

[developer]
product = "portable"
model = "offline"
hours = 0.05
requests = 10
`
	write("project.toml", proj, 0o600)

	// Invalid product settings must be rejected.
	write("project.toml", strings.Replace(proj, "hours_per_task = 0.05", "hours_per_task = 0.05\nsettings = { nonexistent = \"x\" }", 1), 0o600)
	if _, err := project.Load(root, ""); err == nil {
		t.Fatal("expected invalid product settings refusal")
	}
	write("project.toml", proj, 0o600)

	// Multi-task tasks check --run p1 e1 must succeed natively.
	code := tasksCheckCLI([]string{"--run", "p1", "e1"}, "", true)
	if code != 0 {
		t.Fatalf("tasksCheckCLI --run p1 e1 returned %d", code)
	}

	pl, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if err := pl.Configure("90s", "1m"); err != nil {
		t.Fatal(err)
	}
	if pl.Summary["solver"] != "claude-code" {
		t.Fatalf("expected solver=claude-code, got %v", pl.Summary["solver"])
	}
	// tasks check --run writes standalone task-check/<UTC>/ results and must NOT
	// bypass formal plan qualification (plan --test).
	if s, err := experiment.Open(t.Context(), pl, pl.ID, "test", nil); err == nil {
		s.Close()
		t.Fatal("expected VALIDATION_REQUIRED before pl.Qualify")
	} else if !strings.Contains(err.Error(), "VALIDATION_REQUIRED") {
		t.Fatalf("expected VALIDATION_REQUIRED, got %v", err)
	}
	if _, err := pl.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	pl, err = resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if err := pl.Configure("90s", "1m"); err != nil {
		t.Fatal(err)
	}
	s, err := experiment.Open(t.Context(), pl, pl.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writableTree(s.State) })
	defer s.Close()
	rt, err := s.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()
	out, err := rt.Optimize()
	if err != nil || out["reached"] != true {
		t.Fatalf("Optimize failed: out=%v err=%v", out, err)
	}
	if solverCalls.Load() == 0 || devCalls.Load() == 0 {
		t.Fatalf("expected both solver and dev model calls, got solver=%d dev=%d", solverCalls.Load(), devCalls.Load())
	}
}
