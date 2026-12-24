package experiment

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"harness-builder/internal/plan"
	"harness-builder/internal/project"
)

func TestResearcherStartValidation(t *testing.T) {
	dir := t.TempDir()
	start := filepath.Join(dir, "start")
	if err := os.WriteFile(start, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HB_TRUSTED_NATIVE", "")
	if _, _, err := researcherTree(dir); err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("expected refusal without HB_TRUSTED_NATIVE=1, got %v", err)
	}

	t.Setenv("HB_TRUSTED_NATIVE", "1")
	if _, _, err := researcherTree(dir); err != nil {
		t.Fatalf("expected executable start to pass with HB_TRUSTED_NATIVE=1, got %v", err)
	}

	// Non-executable start must be rejected.
	if err := os.Chmod(start, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := researcherTree(dir); err == nil || !strings.Contains(err.Error(), "executable") {
		t.Fatalf("expected non-executable start refusal, got %v", err)
	}

	// Symlink start must be rejected.
	if err := os.Remove(start); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "real-start")
	if err := os.WriteFile(target, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, start); err != nil {
		t.Fatal(err)
	}
	if _, _, err := researcherTree(dir); err == nil {
		t.Fatal("expected symlink start refusal")
	}
}

func TestDeveloperDisabledToolRefusal(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopping, stop := context.WithCancel(context.Background())
	defer stop()
	d := &developer{
		Runtime: &Runtime{
			Session:  &Session{Plan: &plan.Plan{Project: &project.Project{}}},
			stopping: stopping,
		},
		ctx:          ctx,
		disabledTool: "score",
	}
	if _, err := d.Handle(ctx, "score", Object{"task": "t1"}); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected disabled tool error, got %v", err)
	}
}

func TestDeveloperLaunchExternalAndEnvScrub(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("HB_EXAM_SECRET", "must-not-leak")
	t.Setenv("MY_HOST_SECRET", "must-not-leak")

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	sessionDir := filepath.Join(state, "sessions", "s00001")
	workspace := filepath.Join(state, "workspace")
	tasks := filepath.Join(state, "practice")
	materials := filepath.Join(state, "materials")
	rDir := filepath.Join(state, "researcher/versions", "r1")
	for _, dir := range []string{sessionDir, workspace, tasks, materials, rDir, filepath.Join(state, "ledger")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	brief := filepath.Join(sessionDir, "BRIEF.md")
	if err := os.WriteFile(brief, []byte("hello brief"), 0600); err != nil {
		t.Fatal(err)
	}
	envDump := filepath.Join(sessionDir, "env.txt")
	respDump := filepath.Join(sessionDir, "resp.json")
	startScript := "#!/bin/sh\n" +
		"env > " + envDump + "\n" +
		"printf '{\"op\":\"score\",\"args\":{\"task\":\"t1\"}}' > \"$HB_OPS/requests/req-0001.json\"\n" +
		"i=0\n" +
		"while [ ! -f \"$HB_OPS/responses/req-0001.json\" ] && [ $i -lt 100 ]; do sleep 0.02; i=$((i+1)); done\n" +
		"cp \"$HB_OPS/responses/req-0001.json\" " + respDump + "\n" +
		"exit 0\n"
	if err := os.WriteFile(filepath.Join(rDir, "start"), []byte(startScript), 0755); err != nil {
		t.Fatal(err)
	}

	p := &project.Project{}
	p.Developer.Product = "portable"
	p.Developer.Model = "test-model"
	p.Limits.Parallel = 1
	pl := &plan.Plan{
		Executable: exe,
		Project:    p,
		Method:     Object{"name": "research-v2"},
		Inputs:     Object{"limits": Object{"dev_seconds": 60.0, "run_seconds": 30.0}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stopping, stop := context.WithCancel(context.Background())
	defer stop()
	rt := &Runtime{
		Session:  &Session{Plan: pl, State: state, Log: filepath.Join(state, "ledger")},
		scene:    state,
		url:      "http://127.0.0.1:1",
		stopping: stopping,
	}
	d := &developer{
		Runtime:      rt,
		ctx:          ctx,
		id:           "s00001",
		dir:          sessionDir,
		workspace:    workspace,
		materials:    materials,
		brief:        brief,
		researcher:   "r1",
		disabledTool: "score",
	}
	stderr, err := os.OpenFile(filepath.Join(sessionDir, "developer.stderr"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer stderr.Close()

	code, err := d.launchExternal(ctx, "hb-test-key", stderr)
	if err != nil || code != 0 {
		b, _ := os.ReadFile(filepath.Join(sessionDir, "developer.stderr"))
		t.Fatalf("launchExternal code=%d err=%v stderr=%s", code, err, b)
	}
	rawEnv, err := os.ReadFile(envDump)
	if err != nil {
		t.Fatal(err)
	}
	envText := string(rawEnv)
	for _, forbidden := range []string{"HB_EXAM_SECRET", "MY_HOST_SECRET", "must-not-leak"} {
		if strings.Contains(envText, forbidden) {
			t.Fatalf("environment leaked %q", forbidden)
		}
	}
	if !strings.Contains(envText, "HB_DISABLED_TOOL=score") {
		t.Fatalf("missing HB_DISABLED_TOOL=score in env:\n%s", envText)
	}
	if !strings.Contains(envText, "HB_RESEARCHER="+rDir) {
		t.Fatalf("missing HB_RESEARCHER in env:\n%s", envText)
	}
	if _, err := os.Stat(filepath.Join(sessionDir, "bin", "hb")); err != nil {
		t.Fatalf("expected installed hb shim in bin/: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(sessionDir, "bin", "hb-base")); err != nil {
		t.Fatalf("expected installed hb-base shim in bin/: %v", err)
	}
	if !strings.Contains(envText, "HB_BIN="+filepath.Join(sessionDir, "bin")) {
		t.Fatalf("missing HB_BIN in env:\n%s", envText)
	}
	baseRaw, err := os.ReadFile(filepath.Join(sessionDir, "bin", "base.json"))
	if err != nil {
		t.Fatalf("missing base.json: %v", err)
	}
	var baseArgv []string
	if err := json.Unmarshal(baseRaw, &baseArgv); err != nil || len(baseArgv) != 2 || baseArgv[0] != exe || baseArgv[1] != "_developer" {
		t.Fatalf("base.json = %s (err=%v)", baseRaw, err)
	}
	respBytes, err := os.ReadFile(respDump)
	if err != nil {
		t.Fatalf("missing ops response: %v", err)
	}
	var reply struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(respBytes, &reply); err != nil {
		t.Fatalf("invalid ops response %s: %v", respBytes, err)
	}
	if reply.OK || !strings.Contains(reply.Error, "disabled") {
		t.Fatalf("expected disabled tool refusal in ops response, got %s", respBytes)
	}
}
