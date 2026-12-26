package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/experiment"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

func rootExportFixture(t *testing.T, root, id string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "project.toml"), []byte("name = \"cli-project\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, ".hb", "experiments", id, "state")
	dir := filepath.Join(state, "knowledge", "versions", "e0")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(state, "ledger"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "GUIDE.md"), []byte("# Observation\n\nCLI note body\n\n## Scope\n\nall\n"), 0600); err != nil {
		t.Fatal(err)
	}
	hash, err := identity.Tree(dir)
	if err != nil {
		t.Fatal(err)
	}
	meta := map[string]any{"version": "e0", "hash": hash, "note": "", "created": "2024-01-01T00:00:00+00:00"}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "knowledge", "versions", "e0.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Append(filepath.Join(state, "ledger"), []ledger.Entry{{Kind: "experience_saved", Data: raw}}); err != nil {
		t.Fatal(err)
	}
	return state
}

func captureExperienceCLI(t *testing.T, args []string) (string, int, bool) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = writer
	code, handled := experienceCLI(args)
	_ = writer.Close()
	os.Stdout = old
	raw, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	return string(raw), code, handled
}

func TestExperienceExportCLIJSONAndFormat(t *testing.T) {
	root := t.TempDir()
	state := rootExportFixture(t, root, "000001")
	dest := filepath.Join(t.TempDir(), "cli-out")
	stdout, code, handled := captureExperienceCLI(t, []string{"--json", "--state", state, "experience", "export", dest, "--format", "jsonl"})
	if !handled || code != 0 {
		t.Fatalf("handled=%v code=%d stdout=%s", handled, code, stdout)
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(stdout), &row); err != nil {
		t.Fatal(err)
	}
	if row["schema_version"] != float64(1) || row["stage"] != "experience_export" || row["ready"] != true ||
		row["export"] != dest || row["manifest"] != filepath.Join(dest, "manifest.json") ||
		row["records"] != float64(1) || row["version"] != "all" || row["next_action"] == "" {
		t.Fatalf("bad envelope: %#v", row)
	}
	if issues, ok := row["issues"].([]any); !ok || len(issues) != 0 {
		t.Fatalf("bad issues: %#v", row["issues"])
	}
	if _, err := os.Stat(filepath.Join(dest, "records.jsonl")); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dest, "records.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	if record["record_id"] != "hb-000001-e0" || record["project"] != "cli-project" || record["title"] != "CLI note body" {
		t.Fatalf("bad record: %#v", record)
	}

	old, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(root); err != nil {
		t.Fatal(err)
	}
	dest2 := filepath.Join(t.TempDir(), "cli-out-2")
	stdout, code, handled = captureExperienceCLI(t, []string{"--json", "experience", "export", dest2, "--experiment", "000001"})
	_ = os.Chdir(old)
	if !handled || code != 0 {
		t.Fatalf("experiment flag failed: handled=%v code=%d stdout=%s", handled, code, stdout)
	}
	if err := json.Unmarshal([]byte(stdout), &row); err != nil {
		t.Fatal(err)
	}
	if row["ready"] != true || row["records"] != float64(1) || row["export"] != dest2 {
		t.Fatalf("bad experiment flag envelope: %#v", row)
	}
}

func TestExperienceExportCLIUsageAndRefusal(t *testing.T) {
	root := t.TempDir()
	state := rootExportFixture(t, root, "000001")
	dest := filepath.Join(t.TempDir(), "bad-format")
	stdout, code, handled := captureExperienceCLI(t, []string{"--json", "--state", state, "experience", "export", dest, "--format", "csv"})
	if !handled || code != 2 {
		t.Fatalf("unknown format: handled=%v code=%d stdout=%s", handled, code, stdout)
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(stdout), &row); err != nil {
		t.Fatal(err)
	}
	if row["ready"] != false || row["stage"] != "arguments" {
		t.Fatalf("bad usage envelope: %#v", row)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatal("usage error created destination")
	}
	for _, args := range [][]string{
		{"--state", state, "experience", "export"},
		{"--state", state, "experience", "export", dest, "extra"},
		{"--state", state, "experience", "export", dest, "--experiment", "bad"},
		{"--state", state, "experience", "export", dest, "--format"},
	} {
		if _, code, handled := captureExperienceCLI(t, args); !handled || code != 2 {
			t.Fatalf("expected usage error for %v, got handled=%v code=%d", args, handled, code)
		}
	}
	nonempty := t.TempDir()
	if err := os.WriteFile(filepath.Join(nonempty, "keep.txt"), []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	stdout, code, handled = captureExperienceCLI(t, []string{"--json", "--state", state, "experience", "export", nonempty})
	if !handled || code != 1 {
		t.Fatalf("non-empty dest: handled=%v code=%d stdout=%s", handled, code, stdout)
	}
	row = nil
	if err := json.Unmarshal([]byte(stdout), &row); err != nil {
		t.Fatal(err)
	}
	issues, ok := row["issues"].([]any)
	if !ok || len(issues) != 1 || row["stage"] != "experience_export" || row["ready"] != false {
		t.Fatalf("bad refusal envelope: %#v", row)
	}
	if issue := issues[0].(map[string]any); issue["code"] != "EXPORT_REFUSED" {
		t.Fatalf("bad refusal issue: %#v", issue)
	}
}

func TestExperienceListAndInspectUnchanged(t *testing.T) {
	root := t.TempDir()
	state := rootExportFixture(t, root, "000001")
	stdout, code, handled := captureExperienceCLI(t, []string{"--json", "--state", state, "experience"})
	if !handled || code != 0 {
		t.Fatalf("list failed: handled=%v code=%d stdout=%s", handled, code, stdout)
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(stdout), &row); err != nil {
		t.Fatal(err)
	}
	if row["stage"] != "experience" || row["ready"] != true {
		t.Fatalf("bad list envelope: %#v", row)
	}
	versions, ok := row["versions"].([]any)
	if !ok || len(versions) != 1 {
		t.Fatalf("bad versions: %#v", row["versions"])
	}
	stdout, code, handled = captureExperienceCLI(t, []string{"--json", "--state", state, "experience", "e0"})
	if !handled || code != 0 {
		t.Fatalf("inspect failed: handled=%v code=%d stdout=%s", handled, code, stdout)
	}
	row = nil
	if err := json.Unmarshal([]byte(stdout), &row); err != nil {
		t.Fatal(err)
	}
	if row["stage"] != "experience" || row["version"] != "e0" || row["next_action"] != "review_files" {
		t.Fatalf("bad inspect envelope: %#v", row)
	}
	if _, err := experiment.Experience(state, "e0"); err != nil {
		t.Fatal(err)
	}
}

func TestExperienceExportCLIIncludeDelivered(t *testing.T) {
	root := t.TempDir()
	state := rootExportFixture(t, root, "000001")
	if err := os.MkdirAll(filepath.Join(state, "workspace", "experience"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "split.lock.json"),
		[]byte(`{"hash":"h","split":{"practice":["cvdp_task_17"],"exam":[],"groups":{}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "workspace", "experience", "note.md"),
		[]byte("# Note\n\nRun cvdp_task_17 with sk-abcdefghijklmnop1234.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifestDir := filepath.Join(state, "harness", "versions", "v1")
	if err := os.MkdirAll(manifestDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(manifestDir, "MANIFEST.md"), []byte("# Delivered\n\nFor cvdp_task_17.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Append(filepath.Join(state, "ledger"), []ledger.Entry{
		{Kind: "delivery_designated", Data: []byte(`{"version":"v1","hash":"` + strings.Repeat("a", 64) + `"}`)},
	}); err != nil {
		t.Fatal(err)
	}

	plain := filepath.Join(t.TempDir(), "plain")
	stdout, code, handled := captureExperienceCLI(t, []string{"--json", "--state", state, "experience", "export", plain})
	if !handled || code != 0 {
		t.Fatalf("plain export failed: handled=%v code=%d stdout=%s", handled, code, stdout)
	}
	var row map[string]any
	if err := json.Unmarshal([]byte(stdout), &row); err != nil {
		t.Fatal(err)
	}
	if row["records"] != float64(1) {
		t.Fatalf("default export included delivered records: %#v", row)
	}

	included := filepath.Join(t.TempDir(), "included")
	stdout, code, handled = captureExperienceCLI(t, []string{"--json", "--state", state, "experience", "export", included, "--include-delivered"})
	if !handled || code != 0 {
		t.Fatalf("include-delivered export failed: handled=%v code=%d stdout=%s", handled, code, stdout)
	}
	row = nil
	if err := json.Unmarshal([]byte(stdout), &row); err != nil {
		t.Fatal(err)
	}
	if row["ready"] != true || row["records"] != float64(3) || row["export"] != included {
		t.Fatalf("bad include-delivered envelope: %#v", row)
	}
	raw, err := os.ReadFile(filepath.Join(included, "records.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, forbidden := range []string{"cvdp_task_17", "sk-abcdefghijklmnop1234"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("records leaked %q: %s", forbidden, text)
		}
	}
	lines := strings.Split(strings.TrimSpace(text), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 records: %s", text)
	}
	var wsRec, delRec map[string]any
	if err := json.Unmarshal([]byte(lines[1]), &wsRec); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(lines[2]), &delRec); err != nil {
		t.Fatal(err)
	}
	if wsRec["record_id"] != "hb-000001-workspace-01" || wsRec["content"] != "# Note\n\nRun <task> with [REDACTED]." {
		t.Fatalf("bad workspace record: %#v", wsRec)
	}
	if delRec["record_id"] != "hb-000001-delivered-v1" || delRec["content"] != "# Delivered\n\nFor <task>." {
		t.Fatalf("bad delivered record: %#v", delRec)
	}

	dupDest := filepath.Join(t.TempDir(), "dup")
	if _, code, handled := captureExperienceCLI(t, []string{"--state", state, "experience", "export", dupDest, "--include-delivered", "--include-delivered"}); !handled || code != 2 {
		t.Fatalf("duplicate flag accepted: handled=%v code=%d", handled, code)
	}
}
