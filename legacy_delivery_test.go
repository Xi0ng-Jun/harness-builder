package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"harness-builder/internal/identity"
	"harness-builder/internal/scenario"
)

func copyStubScenario(t *testing.T, edit func(cfg map[string]any, dir string)) string {
	t.Helper()
	src, err := filepath.Abs("internal/scenario/testdata/stub_scenario")
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "sc")
	if err := os.CopyFS(dst, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
	// Preserve executable bits on copied scripts.
	for _, rel := range []string{"run.sh", "score.sh", "invalid.sh", "enter.sh", "harness/start"} {
		_ = os.Chmod(filepath.Join(dst, rel), 0o755)
	}
	for _, d := range []string{"private/reference", "private/wrong"} {
		if err := os.MkdirAll(filepath.Join(dst, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dst, "private/reference/answer.json"), `{"color": "red", "count": 3}`+"\n")
	writeFile(t, filepath.Join(dst, "private/wrong/answer.json"), `{"color": "blue"}`+"\n")
	writeFile(t, filepath.Join(dst, "evaluation.toml"), `rule = "Exact fraction of correct fields per task"
[checks.p1]
reference = "private/reference"
score = 1
empty_score = 0
wrong = "private/wrong"
wrong_score = 0
`)
	// Replace harness/start with a curl-backed metered solver matching stub_scenario.
	writeFile(t, filepath.Join(dst, "harness/start"), `#!/bin/sh
here=$(dirname "$0")
answer=$(sed -n 's/.*"answer"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$here/settings.json" | head -n 1)
[ -n "$answer" ] || answer=wrong
code=$(curl -s -o /dev/null -w '%{http_code}' -X POST "$HB_MODEL_URL/v1/messages" \
  -H "x-api-key: $HB_MODEL_KEY" -H 'content-type: application/json' \
  -d "{\"model\":\"$HB_MODEL\",\"max_tokens\":8,\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}]}" || echo 000)
printf 'solver: mode=%s model=%s status=%s\n' "$answer" "${HB_MODEL:-}" "$code"
if [ "$answer" = "unreachable" ]; then echo 'solver: model unreachable' >&2; exit 5; fi
if [ "$answer" = "unreachable_once" ]; then
  marker="${HB_UNREACH_MARKER:-}"
  if [ -n "$marker" ] && [ ! -f "$marker" ]; then
    : > "$marker"
    echo 'solver: model unreachable' >&2
    exit 5
  fi
  answer=wrong
fi
fields=$(sed -n 's/^[[:space:]]*"fields"[[:space:]]*:[[:space:]]*//p' task.json | head -n 1)
case $answer in
  correct) printf '%s\n' "$fields" > answer.json ;;
  wrong) printf '{}\n' > answer.json ;;
  crash) echo 'solver: crashing on purpose' >&2; exit 3 ;;
  break_scorer) printf '{"break_scorer": true}\n' > answer.json ;;
  hang) sleep 30 ;;
esac
`)
	_ = os.Chmod(filepath.Join(dst, "harness/start"), 0o755)
	writeFile(t, filepath.Join(dst, "harness/settings.json"), `{"answer":"wrong"}`+"\n")
	raw, err := os.ReadFile(filepath.Join(dst, "scenario.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	if edit != nil {
		edit(cfg, dst)
	}
	out, _ := json.MarshalIndent(cfg, "", "  ")
	writeFile(t, filepath.Join(dst, "scenario.json"), string(out)+"\n")
	return dst
}

func startAnthropicStub(t *testing.T, count *atomic.Int64, hook func(path string, hdr http.Header, body map[string]any)) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		if count != nil {
			count.Add(1)
		}
		if hook != nil {
			hook(r.URL.Path, r.Header, body)
		}
		model, _ := body["model"].(string)
		if model == "" {
			model = "stub"
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_1", "type": "message", "role": "assistant", "model": model,
			"content": []map[string]any{{"type": "text", "text": "ok"}},
			"usage":   map[string]any{"input_tokens": 10, "output_tokens": 5},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func legacyTestBinary(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	link := filepath.Join(t.TempDir(), "hb-host")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatalf("symlink hb-host: %v", err)
	}
	return link
}

func runLegacyJSON(t *testing.T, args ...string) (int, map[string]any) {
	t.Helper()
	bin := legacyTestBinary(t)
	cmd := exec.Command(bin, append([]string{"--json"}, args...)...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			t.Fatalf("exec %v: %v", args, err)
		}
	}
	var obj map[string]any
	if err := json.Unmarshal(outBuf.Bytes(), &obj); err != nil {
		t.Fatalf("bad JSON for %v (code=%d stderr=%q): %q (%v)", args, code, errBuf.String(), outBuf.String(), err)
	}
	return code, obj
}

func legacyPlanID(t *testing.T, sc, state string, extra ...string) string {
	t.Helper()
	args := append([]string{"--scenario", sc, "--state", state, "plan"}, extra...)
	code, obj := runLegacyJSON(t, args...)
	if code != 0 {
		t.Fatalf("plan %v failed (%d): %v", extra, code, obj)
	}
	id, _ := obj["plan_id"].(string)
	if len(id) != 64 {
		t.Fatalf("bad plan_id for %v: %v", extra, obj)
	}
	return id
}

func TestLegacyDeliveryOutcomesAndExport(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("STUB_UPSTREAM_KEY", "test-secret")
	for _, tc := range []struct {
		name, mode, wantOutcome string
		wantCode                int
		runSecs                 float64
	}{
		{"zero_score_passes", "wrong", "passed", 0, 15},
		{"break_scorer_fails", "break_scorer", "failed", 1, 15},
		{"crash_fails", "crash", "failed", 1, 15},
		{"timeout_fails", "hang", "failed", 1, 0.4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			srv := startAnthropicStub(t, &calls, nil)
			t.Setenv("STUB_UPSTREAM_URL", srv.URL)
			sc := copyStubScenario(t, func(cfg map[string]any, dir string) {
				cfg["limits"].(map[string]any)["run_seconds"] = tc.runSecs
				dev := filepath.Join(dir, "dev.sh")
				writeFile(t, dev, "#!/bin/sh\nprintf '{\"answer\":\""+tc.mode+"\"}\\n' > \"$HB_WORKSPACE/harness/settings.json\"\nhb deliver\n")
				_ = os.Chmod(dev, 0o755)
				cfg["developer"].(map[string]any)["command"] = []string{dev}
			})
			state := filepath.Join(t.TempDir(), "state")
			t.Cleanup(func() {
				_ = filepath.WalkDir(state, func(p string, d os.DirEntry, err error) error {
					if err != nil || d.Type()&os.ModeSymlink != 0 {
						return nil
					}
					if d.IsDir() {
						_ = os.Chmod(p, 0o700)
					} else {
						_ = os.Chmod(p, 0o600)
					}
					return nil
				})
			})
			if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "plan", "--test"); code != 0 || obj["ready"] != true {
				t.Fatalf("plan --test: %d %v", code, obj)
			}
			// Unapproved deliver refused and leaves state dir untouched.
			if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "deliver"); code != 1 || obj["issues"].([]any)[0].(map[string]any)["code"] != "PLAN_CONFIRMATION_REQUIRED" {
				t.Fatalf("unapproved deliver: %d %v", code, obj)
			}
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Fatalf("unapproved deliver created state dir")
			}
			id := legacyPlanID(t, sc, state)
			// Approved deliver with no nomination must refuse (never pass v0).
			if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "deliver", "--accept-plan", id); code != 1 || !strings.Contains(obj["issues"].([]any)[0].(map[string]any)["message"].(string), "no version has been delivered") {
				t.Fatalf("unnominated deliver: %d %v", code, obj)
			}
			if code, st := runLegacyJSON(t, "--state", state, "status"); code != 0 || st["delivery"].(map[string]any)["delivered"] != nil {
				t.Fatalf("status after unnominated deliver: %d %v", code, st)
			}
			if code, obj := runLegacyJSON(t, "--scenario", sc, "--state", state, "develop", "--accept-plan", id); code != 0 {
				t.Fatalf("develop: %d %v", code, obj)
			}
			code, del := runLegacyJSON(t, "--scenario", sc, "--state", state, "deliver", "--accept-plan", id)
			if code != tc.wantCode || del["outcome"] != tc.wantOutcome {
				t.Fatalf("deliver: want (%d,%s), got (%d,%v)", tc.wantCode, tc.wantOutcome, code, del)
			}
			exportDir := filepath.Join(t.TempDir(), "out")
			ecode, eobj := runLegacyJSON(t, "--state", state, "export", exportDir)
			if tc.wantOutcome == "passed" {
				if ecode != 0 {
					t.Fatalf("export failed: %d %v", ecode, eobj)
				}
				gotHash, err := identity.Tree(filepath.Join(exportDir, "harness"))
				if err != nil || gotHash != del["hash"] {
					t.Fatalf("exported hash mismatch: got %q want %q err=%v", gotHash, del["hash"], err)
				}
				if _, err := os.Stat(filepath.Join(exportDir, "README.md")); err != nil {
					t.Fatalf("missing exported README.md: %v", err)
				}
				// Non-empty export dir must be refused.
				if rc, _ := runLegacyJSON(t, "--state", state, "export", exportDir); rc != 1 {
					t.Fatalf("expected non-empty export dir refused, got %d", rc)
				}
				// Overlapping export dir must be refused.
				if rc, _ := runLegacyJSON(t, "--state", state, "export", filepath.Join(state, "nested")); rc != 1 {
					t.Fatalf("expected overlapping export dir refused, got %d", rc)
				}
			} else if ecode != 1 {
				t.Fatalf("export should fail on %s delivery, got %d %v", tc.wantOutcome, ecode, eobj)
			}
			_ = scenario.ConfigName
		})
	}
}
