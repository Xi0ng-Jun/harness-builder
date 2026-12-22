package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/plan"
)

func TestParseStudyOptions(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	inv, err := parseStudy([]string{"study", "plan"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if inv.options.Action != "plan" || inv.options.Pairs != 1 || inv.options.MinDelta != nil || inv.options.MaxRequests != nil {
		t.Fatalf("unexpected defaults: %#v", inv.options)
	}
	if inv.options.Root != filepath.Join(root, ".hb", "studies", "default") {
		t.Fatalf("unexpected default state: %q", inv.options.Root)
	}

	inv, err = parseStudy([]string{
		"--state", "relative-state", "--site", "site.toml", "study", "run",
		"--sandbox", "local", "--experience", "experience-dir", "--pairs", "2",
		"--min-delta", "-0.5", "--max-requests", "0", "--accept-plan", "plan-id",
	}, "")
	if err != nil {
		t.Fatal(err)
	}
	o := inv.options
	if inv.given != "site.toml" || o.Action != "run" || o.Root != filepath.Join(root, "relative-state") ||
		o.Experience != "experience-dir" || o.Researcher != "" || o.Accept != "plan-id" || o.Pairs != 2 {
		t.Fatalf("unexpected options: %#v given=%q", o, inv.given)
	}
	if delta, ok := o.MinDelta.(float64); !ok || delta != -0.5 {
		t.Fatalf("unexpected min delta: %#v", o.MinDelta)
	}
	if limit, ok := o.MaxRequests.(int); !ok || limit != 0 {
		t.Fatalf("unexpected max requests: %#v", o.MaxRequests)
	}

	inv, err = parseStudy([]string{"study", "--pairs=3", "status", "--researcher=revision", "--sandbox=local"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if inv.options.Action != "status" || inv.options.Pairs != 3 || inv.options.Researcher != "revision" {
		t.Fatalf("unexpected options: %#v", inv.options)
	}
}

func TestParseStudyInvalid(t *testing.T) {
	cases := [][]string{
		{"study"},
		{"study", "check"},
		{"study", "plan", "extra"},
		{"study", "plan", "--unknown"},
		{"study", "plan", "--pairs"},
		{"study", "plan", "--pairs", "x"},
		{"study", "plan", "--pairs", "1.5"},
		{"study", "plan", "--min-delta", "x"},
		{"study", "plan", "--max-requests", "1.5"},
		{"study", "plan", "--compare-tool"},
		{"study", "plan", "--compare-tool", "score", "--experience", "a"},
		{"study", "plan", "--compare-tool=score", "--researcher", "b"},
		{"study", "plan", "--compare-tool", "score", "--compare-tool", "diff"},
		{"study", "plan", "--sandbox", "docker"},
		{"study", "plan", "--experience", "a", "--researcher", "b"},
		{"study", "plan", "--pairs", "2", "--pairs", "3"},
		{"study", "plan", "--experience"},
		{"study", "--state", "state", "plan"},
		{"study", "plan", "--site", "site.toml"},
		{"--sandbox", "none", "study", "status"},
		{"--bogus", "study", "status"},
	}
	for _, args := range cases {
		if _, err := parseStudy(args, ""); err == nil || errors.Is(err, errNotStudy) {
			t.Errorf("args %q: got %v", args, err)
		}
	}
}

func TestStudyCLINotStudy(t *testing.T) {
	for _, args := range [][]string{nil, {"plan"}, {"--state"}, {"--state", "state", "status"}} {
		if code, handled := studyCLI(args, "", true); code != 0 || handled {
			t.Errorf("args %q: got %d, %t", args, code, handled)
		}
	}
}

func TestStudyCLIInvalidParsingJSON(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	code, handled := studyCLI([]string{"study", "plan", "--compare-tool", "score", "--experience", "a"}, "", true)
	w.Close()
	os.Stdout = old
	raw, err := io.ReadAll(r)
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	if code != 2 || !handled {
		t.Fatalf("got %d, %t: %s", code, handled, raw)
	}
	var row plan.Object
	if err = json.Unmarshal(raw, &row); err != nil {
		t.Fatal(err)
	}
	if row["stage"] != "arguments" || row["next_action"] != "check_usage" || row["ready"] != false {
		t.Fatalf("unexpected usage reply: %s", raw)
	}
	issues, ok := row["issues"].([]any)
	if !ok || len(issues) != 1 {
		t.Fatalf("unexpected issues: %s", raw)
	}
	issue := issues[0].(map[string]any)
	if issue["code"] != "USAGE_ERROR" || !strings.Contains(issue["message"].(string), "--compare-tool") {
		t.Fatalf("unexpected issue: %s", raw)
	}
}
