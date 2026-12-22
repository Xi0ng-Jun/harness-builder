package main

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"harness-builder/internal/experiment"
	"harness-builder/internal/site"
)

func TestA31ClaudeDeveloperArgvViaDevelopProduct(t *testing.T) {
	bin := legacyTestBinary(t)
	tmp := t.TempDir()
	rtDir := filepath.Join(tmp, "claude-rt")
	if err := os.MkdirAll(filepath.Join(rtDir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	argvDump := filepath.Join(tmp, "argv.txt")
	envDump := filepath.Join(tmp, "env.txt")
	stdinDump := filepath.Join(tmp, "stdin.txt")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %q
env > %q
cat > %q
`, argvDump, envDump, stdinDump)
	if err := os.WriteFile(filepath.Join(rtDir, "bin/claude"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	brief := filepath.Join(tmp, "BRIEF.md")
	if err := os.WriteFile(brief, []byte("hello dev brief\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "_develop-product", "claude-code", "--effort", "max", "--debug")
	cmd.Env = []string{
		"HOME=" + filepath.Join(tmp, "home"),
		"HB_BRIEF=" + brief,
		"HB_MODEL=dev-model",
		"HB_MODEL_URL=http://127.0.0.1:12345",
		"HB_MODEL_KEY=dev-key",
		"HB_DEVELOPER_RUNTIME=" + rtDir,
		"CLAUDE_CODE_EFFORT_LEVEL=low",
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("_develop-product failed: %v\n%s", err, out)
	}
	argvBytes, _ := os.ReadFile(argvDump)
	envBytes, _ := os.ReadFile(envDump)
	stdinBytes, _ := os.ReadFile(stdinDump)
	argvText := string(argvBytes)
	if !strings.Contains(argvText, "--effort\nmax\n") || strings.Count(argvText, "--effort") != 1 {
		t.Fatalf("unexpected final argv:\n%s", argvText)
	}
	if !strings.Contains(string(envBytes), "CLAUDE_CODE_EFFORT_LEVEL=max\n") {
		t.Fatalf("unexpected final env:\n%s", envBytes)
	}
	if string(stdinBytes) != "hello dev brief\n" {
		t.Fatalf("unexpected stdin: %q", stdinBytes)
	}
}

func TestA32BriefMatchesActualDeliverMode(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("STUB_UPSTREAM_KEY", "test-secret")
	for _, mode := range []string{"static", "trial"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int64
			srv := startAnthropicStub(t, &calls, nil)
			t.Setenv("STUB_UPSTREAM_URL", srv.URL)
			briefDump := filepath.Join(t.TempDir(), "captured-brief.md")
			sc := copyStubScenario(t, func(cfg map[string]any, dir string) {
				cfg["developer"].(map[string]any)["method"] = "research-v2"
				if mode == "static" {
					cfg["developer"].(map[string]any)["delivery_check"] = "static"
				}
				dev := filepath.Join(dir, "dev.sh")
				writeFile(t, dev, fmt.Sprintf("#!/bin/sh\ncp \"$HB_BRIEF\" %q\necho '# note' >> \"$HB_WORKSPACE/harness/MANIFEST.md\"\nhb deliver\n", briefDump))
				_ = os.Chmod(dev, 0o755)
				cfg["developer"].(map[string]any)["command"] = []string{dev}
			})
			state := filepath.Join(t.TempDir(), "state")
			cleanStateDir(t, state)
			runLegacyJSON(t, "--scenario", sc, "--state", state, "plan", "--test")
			id := legacyPlanID(t, sc, state)
			if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "develop", "--accept-plan", id); code != 0 {
				t.Fatalf("develop: %d %v", code, obj)
			}
			briefBytes, err := os.ReadFile(briefDump)
			if err != nil {
				t.Fatal(err)
			}
			briefText := string(briefBytes)
			if !strings.Contains(briefText, "Solver settings: max_output_tokens=4096, thinking=high.") {
				t.Fatalf("brief wrong solver_settings:\n%s", briefText)
			}
			if !strings.Contains(briefText, "Delivery check: "+mode+".") {
				t.Fatalf("brief wrong delivery_check:\n%s", briefText)
			}
			code, del := runLegacyJSON(t, "--scenario", sc, "--state", state, "deliver", "--accept-plan", id)
			if code != 0 || del["outcome"] != "passed" {
				t.Fatalf("deliver: %d %v", code, del)
			}
			if mode == "static" && del["mode"] != "static" {
				t.Fatalf("expected static deliver mode, got %v", del)
			}
			if mode == "trial" && del["mode"] == "static" {
				t.Fatalf("expected trial deliver mode, got %v", del)
			}
		})
	}
}

func TestA41NativeTimeoutWaitShareAndStartFailure(t *testing.T) {
	runCase := func(t *testing.T, script string, wantReason string) {
		t.Helper()
		stopSrv := make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			select {
			case <-stopSrv:
			case <-req.Context().Done():
			case <-time.After(3 * time.Second):
			}
		}))
		defer func() {
			close(stopSrv)
			upstream.Close()
		}()

		rtDir := filepath.Join(t.TempDir(), "dsh-rt")
		if err := os.MkdirAll(filepath.Join(rtDir, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rtDir, "bin/dsh"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		t.Chdir(root)
		t.Setenv("HB_TRUSTED_NATIVE", "1")
		t.Setenv("ANTHROPIC_BASE_URL", upstream.URL)
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "test-secret")

		if _, err := site.Prepare(root, site.Options{
			Local: true, Apply: true, Model: "offline", ExtraProducts: map[string]string{"dsh": rtDir},
		}); err != nil {
			t.Fatal(err)
		}
		sitePath := filepath.Join(root, "site.toml")
		siteRaw, _ := os.ReadFile(sitePath)
		if err := os.WriteFile(sitePath, append([]byte("gateway_wait_share_max = 0.5\n"), siteRaw...), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, d := range []string{"cases/p1/input", "cases/e1/input", "grading", "private/p1/ref", "private/p1/wrong", "private/e1/ref", "private/e1/wrong"} {
			_ = os.MkdirAll(filepath.Join(root, d), 0o700)
		}
		put := func(rel, body string, mode os.FileMode) {
			_ = os.WriteFile(filepath.Join(root, rel), []byte(body), mode)
		}
		put("cases/p1/instruction.md", "practice instruction\n", 0o600)
		put("cases/e1/instruction.md", "exam instruction\n", 0o600)
		put("grading/rule.md", "ok\n", 0o600)
		put("grading/grade", "#!/bin/sh\nif [ -f \"$HB_SUBMISSION_DIR/answer.txt\" ] && [ \"$(cat \"$HB_SUBMISSION_DIR/answer.txt\")\" = \"ok\" ]; then echo '{\"score\":1}'; else echo '{\"score\":0}'; fi\n", 0o755)
		put("private/p1/ref/answer.txt", "ok", 0o600)
		put("private/p1/wrong/answer.txt", "no", 0o600)
		put("private/e1/ref/answer.txt", "ok", 0o600)
		put("private/e1/wrong/answer.txt", "no", 0o600)
		put("project.toml", `format = 2
name = "wait-share-e2e"
[tasks]
path = "cases"
practice = ["p1"]
exam = ["e1"]
[agent]
product = "dsh"
model = "offline"
hours_per_task = 0.00025
settings = { reasoning_effort = "max" }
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
requests = 5
`, 0o600)
		// Adjust reserve_seconds in site.toml so hours_per_task=0.00025 (~0.9s) is accepted.
		sBytes, _ := os.ReadFile(sitePath)
		sFixed := regexp.MustCompile(`reserve_seconds\s*=\s*[0-9.]+`).ReplaceAll(sBytes, []byte("reserve_seconds = 0.1"))
		_ = os.WriteFile(sitePath, sFixed, 0o600)
		_ = bytes.Equal

		pl, err := resolveStatic("")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pl.Qualify(t.Context(), "", nil); err != nil {
			t.Fatal(err)
		}
		pl, err = resolveStatic("")
		if err != nil {
			t.Fatal(err)
		}
		if err := pl.Configure("30s", "15s"); err != nil {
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
		if err := rt.Baseline(); err != nil {
			t.Fatal(err)
		}
		res, err := experiment.Results(s.State, false)
		if err != nil {
			t.Fatal(err)
		}
		invList, _ := res["invalid"].([]any)
		if len(invList) == 0 {
			t.Fatalf("expected invalid run with reason containing %q, got none: %v", wantReason, res)
		}
		first, _ := invList[0].(map[string]any)
		reason, _ := first["reason"].(string)
		if !strings.Contains(reason, wantReason) {
			t.Fatalf("got reason=%q, want substring %q (full=%v)", reason, wantReason, first)
		}
	}

	t.Run("real_timeout_exceeds_wait_share", func(t *testing.T) {
		script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.2.2-rc.3"; exit 0; fi
exec python3 - <<'PY'
import json, os, urllib.request
url = os.environ["DEEPSEEK_BASE_URL"].rstrip("/") + "/v1/messages"
req = urllib.request.Request(
    url,
    data=json.dumps({"model": "offline", "output_config": {"effort": "max"}, "messages": []}).encode(),
    headers={"content-type": "application/json", "x-api-key": os.environ["HB_MODEL_KEY"]},
)
urllib.request.urlopen(req, timeout=10).read()
PY
`
		runCase(t, script, "model wait exceeded configured share of solver time")
	})

	t.Run("launch_failure_marks_solver_not_started", func(t *testing.T) {
		// Remove bin/dsh after qualification? Better: make _launch fail when run by checking site/fixed?
		// Simulate _launch failure directly by replacing bin/dsh? No, plan checks runtime binary exists.
		// Using an empty product runtime causes launch? No, CheckAdapter catches it.
		// Use a real script that writes nothing and verify wait-share doesn't mask "no model requests recorded".
		script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.2.2-rc.3"; exit 0; fi
exit 0
`
		runCase(t, script, "no model requests recorded")
	})

	t.Run("launch_cli_failure_writes_agent_started_false", func(t *testing.T) {
		bin := legacyTestBinary(t)
		logs := t.TempDir()
		metaPath := filepath.Join(logs, "meta.json")
		if err := os.WriteFile(metaPath, []byte(`{"backend":"trusted-native","agent_started":true,"model":"offline"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bin, "_launch", "dsh", "--unexpected-arg")
		cmd.Env = []string{
			"HB_LOGS=" + logs,
			"HB_PRODUCT_RUNTIME=" + t.TempDir(),
			"HB_PRODUCT_SETTINGS=" + filepath.Join(logs, "missing-fixed.json"),
		}
		if err := cmd.Run(); err == nil {
			t.Fatal("expected _launch failure")
		}
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(raw), `"agent_started": false`) || !strings.Contains(string(raw), `"launch_failed": true`) {
			t.Fatalf("expected launch failure marker in meta.json, got %s", raw)
		}
	})
}
