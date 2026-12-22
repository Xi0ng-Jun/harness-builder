package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/site"
	"harness-builder/internal/taskbank"
)

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	fn()
	_ = w.Close()
	os.Stdout = orig
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	_ = r.Close()
	return buf.String()
}

func TestTasksCLIUnhandled(t *testing.T) {
	for _, args := range [][]string{
		{},
		{"tasks", "new", "foo"},
		{"new", "demo", "--example", "tickets"},
		{"plan"},
	} {
		if _, handled := tasksCLI(args, "", false); handled {
			t.Fatalf("expected handled=false for %v", args)
		}
	}
}

func TestTasksCLISetupUsageAndProjectRequired(t *testing.T) {
	t.Chdir(t.TempDir())
	var code int
	var handled bool
	out := captureStdout(t, func() {
		code, handled = tasksCLI([]string{"setup"}, "", true)
	})
	if !handled || code != 1 {
		t.Fatalf("missing project.toml: got code=%d handled=%v out=%s, want 1 true", code, handled, out)
	}
	badOut := captureStdout(t, func() {
		code, handled = tasksCLI([]string{"setup", "--bad-flag"}, "", true)
	})
	if !handled || code != 2 || !strings.Contains(badOut, "USAGE_ERROR") {
		t.Fatalf("bad flag: got code=%d handled=%v out=%s, want 2 true USAGE_ERROR", code, handled, badOut)
	}
}

func TestTasksCLIList(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("HB_SITE", "")
	row, err := site.Prepare(tmp, site.Options{Local: true, Apply: true, Model: "offline"})
	if err != nil {
		t.Fatal(err)
	}
	sitePath := row["site"].(string)
	raw, err := os.ReadFile(sitePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sitePath, append([]byte("task_bank = \"bank\"\n"), raw...), 0600); err != nil {
		t.Fatal(err)
	}
	bankDir := filepath.Join(filepath.Dir(sitePath), "bank")
	if err := os.MkdirAll(bankDir, 0700); err != nil {
		t.Fatal(err)
	}
	var code int
	var handled bool
	out := captureStdout(t, func() {
		code, handled = tasksCLI([]string{"tasks", "list"}, sitePath, false)
	})
	if !handled || code != 0 || out != "alw/reserve  14 tasks, used by 0 project(s)\n" {
		t.Fatalf("text list got code=%d handled=%v out=%q", code, handled, out)
	}
	jsonOut := captureStdout(t, func() {
		code, handled = tasksCLI([]string{"tasks", "list"}, sitePath, true)
	})
	if !handled || code != 0 {
		t.Fatalf("json list got code=%d handled=%v out=%q", code, handled, jsonOut)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(jsonOut), &payload); err != nil {
		t.Fatal(err)
	}
	groups, _ := payload["groups"].([]any)
	if len(groups) != 1 {
		t.Fatalf("unexpected groups: %v", payload)
	}
}

func TestTasksCLINewTinyConnectAndPlan(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("HB_SITE", "")
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	var code int
	var handled bool
	out := captureStdout(t, func() {
		code, handled = tasksCLI([]string{"new", "my-tiny", "--example", "tiny"}, "", true)
	})
	if !handled || code != 0 || !strings.Contains(out, `"created":true`) {
		t.Fatalf("new tiny got code=%d handled=%v out=%q", code, handled, out)
	}
	tinyDir := filepath.Join(tmp, "my-tiny")
	if _, err := site.Prepare(tinyDir, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}
	discovered, err := project.DiscoverPortable(tinyDir, "")
	if err != nil {
		t.Fatal(err)
	}
	draft := discovered["draft"].(project.Object)
	draft["evaluation"].(project.Object)["scores"] = []int{1, 0, 0}
	raw, err := json.Marshal(draft)
	if err != nil {
		t.Fatal(err)
	}
	row, fallback, err := project.Connect(tinyDir, "", bytes.NewReader(raw), true)
	if err != nil || fallback != nil || row["created"] != true {
		t.Fatalf("Connect failed: row=%v fallback=%q err=%v", row, fallback, err)
	}
	p, err := project.Load(tinyDir, "")
	if err != nil || p == nil {
		t.Fatalf("project.Load failed: p=%v err=%v", p, err)
	}
	method, err := packagedMethod(p.Developer.Method)
	if err != nil {
		t.Fatal(err)
	}
	pl, err := plan.Resolve(tinyDir, "", method)
	if err != nil {
		t.Fatalf("plan.Resolve failed: %v", err)
	}
	if len(pl.Session.Order) != 2 {
		t.Fatalf("expected 2 cases in plan, got %v", pl.Session.Order)
	}
	// Run tasks check in the connected tiny project.
	if err := os.Chdir(tinyDir); err != nil {
		t.Fatal(err)
	}
	checkOut := captureStdout(t, func() {
		code, handled = tasksCLI([]string{"tasks", "check"}, "", false)
	})
	if !handled || code != 0 || !strings.Contains(checkOut, "2 tasks, 0 with problems") {
		t.Fatalf("tasks check got code=%d handled=%v out=%q", code, handled, checkOut)
	}
	// Ensure CreateTinyExample check agrees.
	report, err := taskbank.CheckProject(tinyDir, nil)
	if err != nil || report.Bad != 0 {
		t.Fatalf("CheckProject failed: %+v err=%v", report, err)
	}
}
