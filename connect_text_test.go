package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setupPairedProject(t *testing.T, withPortable, withClaude bool) string {
	t.Helper()
	dir := t.TempDir()
	mustWrite := func(rel, content string, mode os.FileMode) {
		t.Helper()
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite("inputs/dev/c1.txt", "input one\n", 0o600)
	mustWrite("inputs/test/c2.txt", "input two\n", 0o600)
	mustWrite("answers/dev/c1.txt", `{"label":"ok"}`, 0o600)
	mustWrite("answers/test/c2.txt", `{"label":"ok"}`, 0o600)
	mustWrite("rubric.score.json", `{"type":"weighted-strings-v1","weights":{"label":1}}`, 0o600)
	mustWrite("prompt.txt", "Solve the case.\n", 0o600)
	mustWrite("wrong.json", `{"label":"bad"}`, 0o600)
	mustWrite("README.md", "Public project readme.\n", 0o600)
	mustWrite(".env", "SECRET=canary\n", 0o600)
	mustWrite("private/secret.txt", "private-canary\n", 0o600)

	var siteBuf strings.Builder
	siteBuf.WriteString("backend = \"trusted-native\"\nreserve_seconds = 60\nstop_grace_seconds = 10\ndefault_model = \"m1\"\n\n[developer]\n\n[models]\nupstream_url = \"http://127.0.0.1:9999\"\nupstream_key_env = \"HB_TEST_KEY\"\n\n")
	if withPortable {
		siteBuf.WriteString("[products.portable]\nbuiltin = true\n\n")
	}
	if withClaude {
		pkg := filepath.Join(dir, "claude-pkg")
		mustWrite("claude-pkg/bin/claude", "#!/bin/sh\necho claude 1.0\n", 0o755)
		fmt.Fprintf(&siteBuf, "[products.claude-code]\npath = %q\n\n", pkg)
	}
	mustWrite("site.toml", siteBuf.String(), 0o600)
	return dir
}

func chdir(t *testing.T, dir string) {
	t.Helper()
	prev, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(prev) })
}

func captureIO(t *testing.T, stdinData string, fn func() (int, bool)) (int, bool, string, string) {
	t.Helper()
	oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
	rIn, wIn, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	rErr, wErr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if stdinData != "" {
		_, _ = io.WriteString(wIn, stdinData)
	}
	_ = wIn.Close()
	os.Stdin, os.Stdout, os.Stderr = rIn, wOut, wErr
	defer func() {
		os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr
		_ = rIn.Close()
		_ = rOut.Close()
		_ = rErr.Close()
	}()
	code, handled := fn()
	_ = wOut.Close()
	_ = wErr.Close()
	var outBuf, errBuf bytes.Buffer
	_, _ = io.Copy(&outBuf, rOut)
	_, _ = io.Copy(&errBuf, rErr)
	return code, handled, outBuf.String(), errBuf.String()
}

func TestConnectExtendedPassthroughJSON(t *testing.T) {
	for _, args := range [][]string{
		{"connect", "--agent", "portable"},
		{"connect"},
		{"connect", "--check"},
		{"connect", "--apply"},
	} {
		code, handled := connectExtendedCLI(args, "", true)
		if handled || code != 0 {
			t.Fatalf("args=%v: got code=%d handled=%v, want (0, false)", args, code, handled)
		}
	}
}

func TestConnectExtendedHandoffAndProtection(t *testing.T) {
	dir := setupPairedProject(t, true, false)
	chdir(t, dir)
	destParent := t.TempDir()
	dest := filepath.Join(destParent, "handoff-out")

	code, handled, out, errOut := captureIO(t, "", func() (int, bool) {
		return connectExtendedCLI([]string{"connect", "--handoff", dest, "--include", "README.md"}, "", true)
	})
	if !handled || code != 0 {
		t.Fatalf("handoff failed: code=%d handled=%v out=%s err=%s", code, handled, out, errOut)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, out)
	}
	if resp["next_action"] != "review_returned_draft" || resp["handoff"] != dest {
		t.Fatalf("unexpected handoff response: %v", resp)
	}
	for _, rel := range []string{"draft.json", "context.json", "public/README.md"} {
		if _, err := os.Stat(filepath.Join(dest, rel)); err != nil {
			t.Fatalf("missing exported file %s: %v", rel, err)
		}
	}
	ctxRaw, _ := os.ReadFile(filepath.Join(dest, "context.json"))
	if strings.Contains(string(ctxRaw), "private-canary") || strings.Contains(string(ctxRaw), "SECRET=canary") {
		t.Fatalf("secret leaked into context.json: %s", string(ctxRaw))
	}

	// Refuse protected, secret, inside-project, and existing targets.
	for _, badArgs := range [][]string{
		{"connect", "--include", "README.md"},
		{"connect", "--handoff", dest},
		{"connect", "--handoff", filepath.Join(dir, "inside-handoff")},
		{"connect", "--handoff", filepath.Join(destParent, "h1"), "--include", "answers/dev/c1.txt"},
		{"connect", "--handoff", filepath.Join(destParent, "h2"), "--include", "private/secret.txt"},
		{"connect", "--handoff", filepath.Join(destParent, "h3"), "--include", ".env"},
		{"connect", "--handoff", filepath.Join(destParent, "h4"), "--include", "site.toml"},
		{"connect", "--handoff", filepath.Join(destParent, "h5"), "--include", "../escape"},
	} {
		code, handled, _, _ := captureIO(t, "", func() (int, bool) {
			return connectExtendedCLI(badArgs, "", true)
		})
		if !handled || code == 0 {
			t.Fatalf("expected refusal for %v, got code=%d handled=%v", badArgs, code, handled)
		}
	}

	// Refuse handoff during active intake deadline.
	t.Setenv("HB_INTAKE_DEADLINE", "2000000000")
	code, handled, _, _ = captureIO(t, "", func() (int, bool) {
		return connectExtendedCLI([]string{"connect", "--handoff", filepath.Join(destParent, "h6")}, "", true)
	})
	if !handled || code == 0 {
		t.Fatalf("expected intake deadline refusal, got code=%d handled=%v", code, handled)
	}
}

func TestConnectExtendedAgentValidation(t *testing.T) {
	dir := setupPairedProject(t, true, true)
	chdir(t, dir)

	// claude-code is registered and executable -> available without PRODUCT_REQUIRED.
	code, handled, out, _ := captureIO(t, "", func() (int, bool) {
		return connectExtendedCLI([]string{"connect", "--agent", "claude-code"}, "", true)
	})
	if !handled {
		t.Fatal("expected claude-code handled=true")
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(out), &row); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, out)
	}
	if code != 0 || row["next_action"] != "confirm_inputs" {
		t.Fatalf("expected confirm_inputs with code=0, got code=%d row=%v", code, row)
	}
	draft := row["draft"].(map[string]any)
	agentSec := draft["agent"].(map[string]any)
	if agentSec["runtime"] != "@claude-code" {
		t.Fatalf("expected @claude-code runtime, got %v", agentSec["runtime"])
	}

	// dsh is NOT registered -> PRODUCT_REQUIRED issue, still handled=true.
	code, handled, out, _ = captureIO(t, "", func() (int, bool) {
		return connectExtendedCLI([]string{"connect", "--agent", "dsh"}, "", true)
	})
	if !handled || code == 0 {
		t.Fatalf("expected dsh PRODUCT_REQUIRED exit 1, got code=%d handled=%v out=%s", code, handled, out)
	}
	if !strings.Contains(out, "PRODUCT_REQUIRED") {
		t.Fatalf("expected PRODUCT_REQUIRED in output: %s", out)
	}

	// Unknown agent -> handled=true, exit 1.
	code, handled, _, _ = captureIO(t, "", func() (int, bool) {
		return connectExtendedCLI([]string{"connect", "--agent", "bogus"}, "", true)
	})
	if !handled || code == 0 {
		t.Fatalf("expected bogus agent refusal, got code=%d handled=%v", code, handled)
	}
}

func TestConnectExtendedTextSummaryAndApply(t *testing.T) {
	dir := setupPairedProject(t, true, false)
	chdir(t, dir)

	code, handled, out, _ := captureIO(t, "", func() (int, bool) {
		return connectExtendedCLI([]string{"connect", "--agent", "portable"}, "", false)
	})
	if !handled || code != 0 {
		t.Fatalf("text summary failed: code=%d handled=%v out=%s", code, handled, out)
	}
	if !strings.Contains(out, "Built-in scoring rule: rubric.score.json") || strings.Contains(out, "python3") {
		t.Fatalf("portable preview must describe native scoring: %s", out)
	}
	if !strings.Contains(out, "Paired cases (read only)") || !strings.Contains(out, "Practice (1): c1") || !strings.Contains(out, "Reserved (1): c2") {
		t.Fatalf("unexpected text summary:\n%s", out)
	}

	// Decline confirmation -> no project.toml.
	code, handled, out, errOut := captureIO(t, "\n\n1 0 0\nno\n", func() (int, bool) {
		return connectExtendedCLI([]string{"connect", "--agent", "portable", "--apply"}, "", false)
	})
	if !handled || code != 0 || !strings.Contains(out, "No project created.") {
		t.Fatalf("decline failed: code=%d handled=%v out=%s err=%s", code, handled, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "project.toml")); !os.IsNotExist(err) {
		t.Fatal("project.toml should not exist after declining")
	}

	// Confirm -> creates project.toml.
	code, handled, out, errOut = captureIO(t, "\n\n1 0 0\nyes\n", func() (int, bool) {
		return connectExtendedCLI([]string{"connect", "--agent", "portable", "--apply"}, "", false)
	})
	if !handled || code != 0 || !strings.Contains(out, "Created project.toml.") {
		t.Fatalf("apply failed: code=%d handled=%v out=%s err=%s", code, handled, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(dir, "project.toml")); err != nil {
		t.Fatalf("expected project.toml created: %v", err)
	}

	// Second apply refuses overwrite.
	code, handled, _, errOut = captureIO(t, "", func() (int, bool) {
		return connectExtendedCLI([]string{"connect", "--agent", "portable", "--apply"}, "", false)
	})
	if !handled || code == 0 || !strings.Contains(errOut, "PROJECT_EXISTS") {
		t.Fatalf("expected PROJECT_EXISTS, got code=%d handled=%v err=%s", code, handled, errOut)
	}
}
