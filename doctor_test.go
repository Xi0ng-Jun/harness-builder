package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/site"
)

func docTestCapture(t *testing.T, fn func()) (string, string) {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = outW, errW
	defer func() {
		os.Stdout, os.Stderr = oldOut, oldErr
	}()
	fn()
	outW.Close()
	errW.Close()
	os.Stdout, os.Stderr = oldOut, oldErr
	out, _ := io.ReadAll(outR)
	errOut, _ := io.ReadAll(errR)
	outR.Close()
	errR.Close()
	return string(out), string(errOut)
}

func docTestWorkspace(t *testing.T) string {
	t.Helper()
	parent := t.TempDir()
	t.Chdir(parent)
	t.Setenv("HOME", filepath.Join(parent, "home"))
	t.Setenv("HB_SITE", "")
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "doctor-test-token")
	work, err := createExample("demo", "tickets-native")
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	if _, err := site.Prepare(work, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}
	row, err := project.DiscoverPortable(work, "")
	if err != nil {
		t.Fatal(err)
	}
	draft := row["draft"].(plan.Object)
	draft["evaluation"].(plan.Object)["scores"] = []int{1, 0, 0}
	raw, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	if _, fallback, err := project.Connect(work, "", bytes.NewReader(raw), true); err != nil || fallback != nil {
		t.Fatalf("connect: %v", err)
	}
	return work
}

func TestDoctorLocalNativeSiteAndJSON(t *testing.T) {
	work := docTestWorkspace(t)
	var code int
	var handled bool
	out, errOut := docTestCapture(t, func() {
		code, handled = doctorCLI([]string{"doctor"}, "", false)
	})
	if !handled || code != 0 {
		t.Fatalf("code=%d handled=%v stderr=%q out=%q", code, handled, errOut, out)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) == 0 || lines[0] != "site file: "+filepath.Join(work, "site.toml") {
		t.Fatalf("unexpected first line: %q", out)
	}
	for _, want := range []string{
		"ok  trusted-native (no isolation):",
		"isolation': False",
		"network': 'host'",
		"ok  model key $ANTHROPIC_AUTH_TOKEN",
		"ok  model service address",
		"ok  project.toml",
		"ok  product portable",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(strings.ToLower(out), "docker") || strings.Contains(strings.ToLower(out), "harbor") {
		t.Fatalf("unexpected legacy check in:\n%s", out)
	}

	var raw string
	errOut = ""
	out, errOut = docTestCapture(t, func() {
		code, handled = doctorCLI([]string{"doctor"}, "", true)
	})
	if !handled || code != 0 || errOut != "" {
		t.Fatalf("code=%d handled=%v stderr=%q out=%q", code, handled, errOut, out)
	}
	raw = out
	var row map[string]any
	if err := json.Unmarshal([]byte(raw), &row); err != nil {
		t.Fatal(err, raw)
	}
	if row["schema_version"] != float64(1) || row["stage"] != "doctor" || row["ready"] != true ||
		row["next_action"] != "plan" || row["site"] != filepath.Join(work, "site.toml") {
		t.Fatal(row)
	}
	if issues, ok := row["issues"].([]any); !ok || len(issues) != 0 {
		t.Fatal(row)
	}
}

func TestDoctorLocalIntakeAndUsage(t *testing.T) {
	docTestWorkspace(t)
	t.Setenv("HB_INTAKE_DEADLINE", strconv.FormatInt(time.Now().Unix()+60, 10))
	var code int
	var out string
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor"}, "", true)
	})
	var row map[string]any
	if err := json.Unmarshal([]byte(out), &row); err != nil || code != 0 || row["ready"] != true {
		t.Fatalf("code=%d out=%q err=%v", code, out, err)
	}
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor", "--model", "offline"}, "", true)
	})
	if err := json.Unmarshal([]byte(out), &row); err != nil || code != 1 || row["ready"] != false {
		t.Fatalf("code=%d out=%q err=%v", code, out, err)
	}
	issues := row["issues"].([]any)
	if issues[0].(map[string]any)["code"] != "INTAKE_ONLY" {
		t.Fatal(row)
	}
	t.Setenv("HB_INTAKE_DEADLINE", "1")
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor"}, "", true)
	})
	if err := json.Unmarshal([]byte(out), &row); err != nil || code != 124 || row["next_action"] != "review_budget" {
		t.Fatalf("code=%d out=%q err=%v", code, out, err)
	}
	if row["issues"].([]any)[0].(map[string]any)["code"] != "TIME_LIMIT" {
		t.Fatal(row)
	}
	t.Setenv("HB_INTAKE_DEADLINE", "")
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor", "--unknown"}, "", true)
	})
	if err := json.Unmarshal([]byte(out), &row); err != nil || code != 2 || row["stage"] != "arguments" {
		t.Fatalf("code=%d out=%q err=%v", code, out, err)
	}
	if row["issues"].([]any)[0].(map[string]any)["code"] != "USAGE_ERROR" {
		t.Fatal(row)
	}
}

func TestDoctorLocalModelProbeAndSecrets(t *testing.T) {
	docTestWorkspace(t)
	secret := "top-secret-doctor-key-12345"
	t.Setenv("ANTHROPIC_AUTH_TOKEN", secret)
	var calls atomic.Int32
	status := atomic.Int32{}
	status.Store(200)
	echoSecret := atomic.Bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/messages" || r.Header.Get("x-api-key") != secret {
			t.Errorf("unexpected request %s %q", r.URL.Path, r.Header.Get("x-api-key"))
		}
		raw, _ := io.ReadAll(r.Body)
		if !bytes.Contains(raw, []byte(`"max_tokens":1`)) {
			t.Errorf("not a tiny probe: %s", raw)
		}
		w.Header().Set("Content-Type", "application/json")
		code := int(status.Load())
		w.WriteHeader(code)
		if code == 200 {
			io.WriteString(w, `{"id":"m1","content":[{"type":"text","text":"ok"}]}`)
		} else if echoSecret.Load() {
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "upstream failed with " + secret}})
		} else {
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": "bad key " + secret}})
		}
	}))
	defer server.Close()
	t.Setenv("ANTHROPIC_BASE_URL", server.URL)

	var code int
	out, _ := docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor"}, "", false)
	})
	if code != 0 || calls.Load() != 0 {
		t.Fatalf("default doctor made %d requests: %d %s", calls.Load(), code, out)
	}
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor", "--model"}, "", false)
	})
	if code != 0 || calls.Load() == 0 {
		t.Fatalf("code=%d calls=%d out=%s", code, calls.Load(), out)
	}
	if !strings.Contains(out, "ok  model offline (solver, developer)") {
		t.Fatalf("deduplicated probe missing:\n%s", out)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected one deduplicated probe, got %d", calls.Load())
	}

	status.Store(401)
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor", "--model", "custom-model"}, "", false)
	})
	if code != 1 || !strings.Contains(out, "check $ANTHROPIC_AUTH_TOKEN and [models] auth") || strings.Contains(out, secret) {
		t.Fatalf("code=%d out=%s", code, out)
	}
	status.Store(500)
	echoSecret.Store(true)
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor", "--model", "custom-model"}, "", false)
	})
	if code != 1 || !strings.Contains(out, "HTTP 500: upstream failed with ***") || strings.Contains(out, secret) {
		t.Fatalf("code=%d out=%s", code, out)
	}
	before := calls.Load()
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor", "--model", "custom-model"}, "", false)
	})
	if code != 1 || !strings.Contains(out, "not tried") || calls.Load() != before {
		t.Fatalf("code=%d calls=%d out=%s", code, calls.Load(), out)
	}
}

func TestDoctorLocalSeparateUpstreamAndProductAPI(t *testing.T) {
	work := docTestWorkspace(t)
	solSecret := "solver-secret-111111"
	devSecret := "developer-secret-222222"
	t.Setenv("HB_UPSTREAM_KEY", solSecret)
	t.Setenv("HB_DEV_KEY", devSecret)
	var solCalls, devCalls atomic.Int32
	var solPath, devPath atomic.Value
	solPath.Store("")
	devPath.Store("")
	sol := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		solCalls.Add(1)
		solPath.Store(r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer "+solSecret {
			t.Errorf("wrong solver auth %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"ok"}`)
	}))
	defer sol.Close()
	dev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		devCalls.Add(1)
		devPath.Store(r.URL.Path)
		if r.Header.Get("x-api-key") != devSecret {
			t.Errorf("wrong developer auth")
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"ok"}`)
	}))
	defer dev.Close()
	sitePath := filepath.Join(work, "site.toml")
	text := `backend = "trusted-native"
reserve_seconds = 1
stop_grace_seconds = 10

[models]
upstream_url = "` + sol.URL + `"
upstream_key_env = "HB_UPSTREAM_KEY"
auth = "bearer"
developer_upstream_url = "` + dev.URL + `"
developer_upstream_key_env = "HB_DEV_KEY"
developer_auth = "x-api-key"

[developer]
args = []

[products.portable]
builtin = true
`
	if err := os.WriteFile(sitePath, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	var code int
	var out string
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor", "--model", "shared"}, "", false)
	})
	if code != 0 || !strings.Contains(out, "ok  model shared (solver upstream)") ||
		!strings.Contains(out, "ok  model shared (developer upstream)") {
		t.Fatalf("code=%d out=%s", code, out)
	}
	if solCalls.Load() != 1 || devCalls.Load() != 1 || solPath.Load() != "/v1/messages" || devPath.Load() != "/v1/messages" {
		t.Fatalf("calls solver=%d dev=%d paths=%v/%v", solCalls.Load(), devCalls.Load(), solPath.Load(), devPath.Load())
	}
}

func TestDoctorLocalProductsAndPlaceholders(t *testing.T) {
	work := docTestWorkspace(t)
	sitePath := filepath.Join(work, "site.toml")
	raw, err := os.ReadFile(sitePath)
	if err != nil {
		t.Fatal(err)
	}
	extra := "\n[products.extra]\npath = \"<unused product dir>\"\nadapter = \"adapters/none\"\n"
	if err := os.WriteFile(sitePath, append(raw, []byte(extra)...), 0600); err != nil {
		t.Fatal(err)
	}
	var code int
	var out string
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor"}, "", false)
	})
	if code != 0 || strings.Contains(out, "extra") || !strings.Contains(out, "ok  project.toml") {
		t.Fatalf("code=%d out=%s", code, out)
	}
	projectPath := filepath.Join(work, "project.toml")
	proj, err := os.ReadFile(projectPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projectPath, []byte(strings.Replace(string(proj), "offline", "<做题模型名>", 1)), 0600); err != nil {
		t.Fatal(err)
	}
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor"}, "", false)
	})
	if code != 1 || !strings.Contains(out, "PROBLEM  project.toml:") || !strings.Contains(out, "<做题模型名>") || strings.Contains(out, "extra") {
		t.Fatalf("code=%d out=%s", code, out)
	}
}

func TestDoctorLocalAdapterRuntimeChecks(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HOME", filepath.Join(root, "home"))
	t.Setenv("HB_SITE", "")
	t.Setenv("UPSTREAM_KEY", "k")
	adapter := filepath.Join(root, "adapter")
	runtimeDir := filepath.Join(root, "runtime")
	for _, dir := range []string{filepath.Join(adapter, "harness"), filepath.Join(runtimeDir, "bin")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		filepath.Join(adapter, "launch.py"):        "# launcher\n",
		filepath.Join(adapter, "harness", "start"): "#!/bin/sh\n",
		filepath.Join(runtimeDir, "bin", "tool"):   "#!/bin/sh\n",
	} {
		if err := os.WriteFile(name, []byte(content), 0700); err != nil {
			t.Fatal(err)
		}
	}
	productJSON := `{"name":"my-agent","launcher":"launch.py","harness":"harness","api":"responses","version_command":["/opt/hb/product/bin/tool","--version"],"settings":{"effort":{"values":["low","high"],"request_path":"reasoning.effort"}}}`
	if err := os.WriteFile(filepath.Join(adapter, "product.json"), []byte(productJSON), 0600); err != nil {
		t.Fatal(err)
	}
	siteText := `backend = "trusted-native"
reserve_seconds = 1
stop_grace_seconds = 10

[models]
upstream_url = "https://example.invalid"
upstream_key_env = "UPSTREAM_KEY"

[developer]
args = []

[products.portable]
builtin = true

[products.my-agent]
path = "runtime"
adapter = "adapter"
`
	if err := os.WriteFile(filepath.Join(root, "site.toml"), []byte(siteText), 0600); err != nil {
		t.Fatal(err)
	}
	var code int
	var out string
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor"}, "", false)
	})
	if code != 0 || !strings.Contains(out, "ok  product my-agent") || !strings.Contains(out, "; adapter "+adapter) {
		t.Fatalf("code=%d out=%s", code, out)
	}
	if err := os.Chmod(filepath.Join(runtimeDir, "bin", "tool"), 0600); err != nil {
		t.Fatal(err)
	}
	out, _ = docTestCapture(t, func() {
		code, _ = doctorCLI([]string{"doctor"}, "", false)
	})
	if code != 1 || !strings.Contains(out, "PROBLEM  product my-agent") ||
		!strings.Contains(out, "not executable") || !strings.Contains(out, "[products.my-agent] path") {
		t.Fatalf("code=%d out=%s", code, out)
	}
}
