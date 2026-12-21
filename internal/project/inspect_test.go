package project

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestInspectBoundaries(t *testing.T) {
	root := fixture(t)
	for name, text := range map[string]string{
		"fields.csv":                 "\ufeff第二列,first\r\nsecret,private\r\n",
		"large.py":                   strings.Repeat("a", (1<<20)+1),
		"brief.md":                   "one\r\ntwo",
		"large.txt":                  strings.Repeat("a", 32769),
		"private/secret.jsonl":       "{\"data\":1}",
		"answers/holdout/secret.csv": "data\n",
		".env":                       "private",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("fields.csv", filepath.Join(root, "linked.csv")); err != nil {
		t.Fatal(err)
	}
	row, err := (Inspection{Tables: []string{"fields.csv"}}).Inspect(root, "", "test", 0)
	if err != nil {
		t.Fatal(err)
	}
	names := row["columns"].(Object)["fields.csv"].([]string)
	raw, _ := json.Marshal(row)
	if !slices.Equal(names, []string{"第二列", "first"}) || strings.Contains(string(raw), "secret") || row["next_action"] != "prepare" {
		t.Fatal(string(raw))
	}
	for _, name := range []string{"linked.csv", "../fields.csv", "private/secret.jsonl", "answers/holdout/secret.csv", ".env"} {
		if err := (Inspection{Tables: []string{name}}).details(root, Object{}); err == nil {
			t.Fatal(name)
		}
	}
	if err := (Inspection{Scripts: []string{"large.py"}}).details(root, Object{}); err == nil || !strings.Contains(err.Error(), "1 MiB") {
		t.Fatal(err)
	}
	data, err := IntakeContext(root, "brief.md")
	if err != nil || data["description"] != "one\ntwo" {
		t.Fatal(data, err)
	}
	for _, name := range []string{"private", "state", ".env", "linked.csv"} {
		if slices.Contains(data["names"].([]string), name) {
			t.Fatal(name)
		}
	}
	for _, name := range []string{"../brief.md", ".env", "large.txt", "fields.csv", "notes/经验.txt"} {
		if _, err := IntakeContext(root, name); err == nil {
			t.Fatal(name)
		}
	}
}

func TestRejectInvalidHeaders(t *testing.T) {
	root := t.TempDir()
	for _, row := range []struct{ file, text string }{
		{"a.csv", "a,a\n"}, {"a.csv", "a,,b\n"}, {"a.csv", "x,y-z\n"},
		{"a.jsonl", `{"x":1,"x":2}`}, {"a.jsonl", `[1]`}, {"a.jsonl", `{}`},
		{"a.csv", strings.Repeat("a", 65537)}, {"a.csv", "\xff\n"},
	} {
		path := filepath.Join(root, row.file)
		if err := os.WriteFile(path, []byte(row.text), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := columns(path); err == nil {
			t.Fatalf("accepted invalid %s header", row.file)
		}
	}
}
