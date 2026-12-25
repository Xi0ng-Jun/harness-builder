package trace

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"syscall"
	"testing"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// Test helpers

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", path, err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeJSONL(t *testing.T, path string, lines ...any) {
	t.Helper()
	var b strings.Builder
	for _, line := range lines {
		switch x := line.(type) {
		case string:
			b.WriteString(x)
		default:
			raw, err := json.Marshal(x)
			if err != nil {
				t.Fatalf("marshal line: %v", err)
			}
			b.Write(raw)
		}
		b.WriteByte('\n')
	}
	writeFile(t, path, b.String())
}

func readTrace(t *testing.T, outDir string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(outDir, "trace.jsonl"))
	if err != nil {
		t.Fatalf("read trace.jsonl: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var events []map[string]any
	for {
		var ev map[string]any
		if err := dec.Decode(&ev); err != nil {
			if err == io.EOF {
				break
			}
			t.Fatalf("decode trace.jsonl: %v\n%s", err, raw)
		}
		events = append(events, ev)
	}
	return events
}

func mustNormalize(t *testing.T, opts Options) (Result, []map[string]any) {
	t.Helper()
	res, err := Normalize(opts)
	if err != nil {
		t.Fatalf("Normalize(%+v): %v", opts, err)
	}
	events := readTrace(t, opts.OutDir)
	if res.Events != len(events) {
		t.Fatalf("Result.Events = %d, trace has %d lines", res.Events, len(events))
	}
	if len(events) == 0 {
		t.Fatalf("trace.jsonl is empty")
	}
	if events[0]["event"] != "run_start" || events[len(events)-1]["event"] != "run_end" {
		return res, events // raw-only has a single trace_meta line
	}
	assertStepSchema(t, events)
	return res, events
}

func assertStepSchema(t *testing.T, events []map[string]any) {
	t.Helper()
	if len(events) < 2 {
		t.Fatalf("expected at least run_start/run_end, got %d events", len(events))
	}
	first := events[0]
	if first["event"] != "run_start" {
		t.Fatalf("first event = %v, want run_start", first["event"])
	}
	if v, ok := asInt64(first["schema_version"]); !ok || v != 1 {
		t.Fatalf("run_start schema_version = %v, want 1", first["schema_version"])
	}
	if v, ok := asInt64(first["step"]); !ok || v != 0 {
		t.Fatalf("run_start step = %v, want 0", first["step"])
	}
	if s, ok := first["time"].(string); !ok || strings.TrimSpace(s) == "" {
		t.Fatalf("run_start time = %v, want non-empty string", first["time"])
	}
	for i, ev := range events {
		name, ok := ev["event"].(string)
		if !ok || name == "" {
			t.Fatalf("event %d missing event name: %v", i, ev)
		}
		step, ok := asInt64(ev["step"])
		if !ok {
			t.Fatalf("event %d (%s) missing integer step: %v", i, name, ev["step"])
		}
		if step != int64(i) {
			t.Fatalf("event %d (%s) step = %d, want %d (steps must strictly increase)", i, name, step, i)
		}
	}
	last := events[len(events)-1]
	if last["event"] != "run_end" {
		t.Fatalf("last event = %v, want run_end", last["event"])
	}
}

func kinds(events []map[string]any) []string {
	out := make([]string, len(events))
	for i, ev := range events {
		s, _ := ev["event"].(string)
		out[i] = s
	}
	return out
}

func eventsOf(events []map[string]any, kind string) []map[string]any {
	var out []map[string]any
	for _, ev := range events {
		if ev["event"] == kind {
			out = append(out, ev)
		}
	}
	return out
}

func strField(t *testing.T, ev map[string]any, key string) string {
	t.Helper()
	s, ok := ev[key].(string)
	if !ok {
		t.Fatalf("field %q = %v (%T), want string", key, ev[key], ev[key])
	}
	return s
}

func intField(t *testing.T, ev map[string]any, key string) int64 {
	t.Helper()
	n, ok := asInt64(ev[key])
	if !ok {
		t.Fatalf("field %q = %v (%T), want integer", key, ev[key], ev[key])
	}
	return n
}

func boolField(t *testing.T, ev map[string]any, key string) bool {
	t.Helper()
	b, ok := ev[key].(bool)
	if !ok {
		t.Fatalf("field %q = %v (%T), want bool", key, ev[key], ev[key])
	}
	return b
}

func mapField(t *testing.T, ev map[string]any, key string) map[string]any {
	t.Helper()
	m, ok := ev[key].(map[string]any)
	if !ok {
		t.Fatalf("field %q = %v (%T), want object", key, ev[key], ev[key])
	}
	return m
}

func listRelFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	sort.Strings(files)
	return files
}

// snapshotDir records every entry below root (including symlink targets) so
// tests can assert Normalize did not modify Source.
func snapshotDir(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if d.Type()&os.ModeSymlink != 0 {
			target, _ := os.Readlink(path)
			snap[rel] = "link:" + target
			return nil
		}
		if !d.Type().IsRegular() {
			snap[rel] = "type:" + d.Type().String()
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(raw)
		snap[rel] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", root, err)
	}
	return snap
}

func reldiff(a, b []string) string {
	return "a=" + strings.Join(a, ",") + " b=" + strings.Join(b, ",")
}

// ---------------------------------------------------------------------------
// ProductFormat

func TestProductFormat(t *testing.T) {
	cases := map[string]string{
		"claude-code":   "claude-code",
		"Claude-Code":   "claude-code",
		" claude-code ": "claude-code",
		"codex":         "codex",
		"CODEX":         "codex",
		"dsh":           "dsh",
		"DSH":           "dsh",
		"portable":      "portable",
		"":              "raw-only",
		"qwen":          "raw-only",
		"codex-cli":     "raw-only",
	}
	for product, want := range cases {
		if got := ProductFormat(product); got != want {
			t.Errorf("ProductFormat(%q) = %q, want %q", product, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// Missing and empty sources

func TestMissingAndEmptySource(t *testing.T) {
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "missing-source")
	out := filepath.Join(tmp, "out-missing")

	res, events := mustNormalize(t, Options{Product: "claude-code", Source: missing, OutDir: out})
	if res.Format != "raw-only" || !res.RawOnly || res.Events != 1 || res.RawFiles != 0 {
		t.Fatalf("missing source result = %+v", res)
	}
	if len(events) != 1 {
		t.Fatalf("missing source trace lines = %d, want 1", len(events))
	}
	meta := events[0]
	if v, _ := asInt64(meta["schema_version"]); v != 1 {
		t.Fatalf("trace_meta schema_version = %v", meta["schema_version"])
	}
	if meta["event"] != "trace_meta" || meta["format"] != "raw-only" || meta["source"] != missing {
		t.Fatalf("trace_meta = %v", meta)
	}
	if info, err := os.Stat(filepath.Join(out, "raw")); err != nil || !info.IsDir() {
		t.Fatalf("raw directory missing for missing source: %v", err)
	}

	// Empty Source string.
	out2 := filepath.Join(tmp, "out-empty")
	res2, events2 := mustNormalize(t, Options{Product: "codex", Source: "", OutDir: out2})
	if res2.Format != "raw-only" || !res2.RawOnly || res2.RawFiles != 0 || len(events2) != 1 {
		t.Fatalf("empty source result = %+v, lines=%d", res2, len(events2))
	}
	if events2[0]["event"] != "trace_meta" || events2[0]["format"] != "raw-only" || events2[0]["source"] != "" {
		t.Fatalf("empty source trace_meta = %v", events2[0])
	}

	// Existing but empty directory.
	emptyDir := filepath.Join(tmp, "empty")
	if err := os.MkdirAll(emptyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	out3 := filepath.Join(tmp, "out-emptydir")
	res3, events3 := mustNormalize(t, Options{Product: "dsh", Source: emptyDir, OutDir: out3})
	if res3.Format != "raw-only" || !res3.RawOnly || res3.RawFiles != 0 || len(events3) != 1 {
		t.Fatalf("empty dir result = %+v, lines=%d", res3, len(events3))
	}
	if events3[0]["source"] != emptyDir {
		t.Fatalf("empty dir trace_meta source = %v, want %s", events3[0]["source"], emptyDir)
	}
	if got := listRelFiles(t, filepath.Join(out3, "raw")); len(got) != 0 {
		t.Fatalf("empty dir raw files = %v", got)
	}

	// OutDir is required.
	if _, err := Normalize(Options{Product: "claude-code", Source: missing}); err == nil {
		t.Fatalf("Normalize without OutDir succeeded, want error")
	}
	if _, err := Normalize(Options{Product: "claude-code", Source: missing, OutDir: "   "}); err == nil {
		t.Fatalf("Normalize with blank OutDir succeeded, want error")
	}
}

// ---------------------------------------------------------------------------
// Header / tail merge and schema

func TestHeaderTailMergeAndSchema(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeJSONL(t, filepath.Join(src, "session.jsonl"),
		map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": "hello"}, "timestamp": "2026-12-25T09:00:01Z"},
		map[string]any{"type": "assistant", "message": map[string]any{
			"role":    "assistant",
			"content": []any{map[string]any{"type": "text", "text": "world"}},
			"usage":   map[string]any{"input_tokens": 5, "output_tokens": 7},
		}, "timestamp": "2026-12-25T09:00:05Z"},
	)
	header := map[string]any{
		"task": "amp_07", "version": "v2", "harness_hash": "sha256:abc", "model": "claude",
		"time": "2026-12-25T09:00:00Z", "schema_version": 99, "event": "bogus", "step": 77,
		"api_key": "another-secret-value", "note": "api_key=supersecretvalue",
	}
	tail := map[string]any{
		"status": "finished", "seconds": 12.3, "event": "bogus", "step": 999,
		"time": "2026-12-25T09:00:10Z", "api_key": "tail-secret-value",
	}
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{
		Product: "claude-code", Source: src, OutDir: out, Header: header, Tail: tail,
	})
	if res.Format != "claude-code" || res.RawOnly {
		t.Fatalf("result = %+v", res)
	}
	if got, want := kinds(events), []string{"run_start", "message", "message", "usage", "run_end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
	start := events[0]
	if start["event"] != "run_start" || intField(t, start, "step") != 0 || intField(t, start, "schema_version") != 1 {
		t.Fatalf("run_start = %v", start)
	}
	if got := strField(t, start, "time"); got != "2026-12-25T09:00:00Z" {
		t.Fatalf("run_start time = %q, want header time", got)
	}
	if start["task"] != "amp_07" || start["version"] != "v2" || start["harness_hash"] != "sha256:abc" || start["model"] != "claude" {
		t.Fatalf("run_start header fields missing: %v", start)
	}
	if start["api_key"] != "[REDACTED]" {
		t.Fatalf("run_start api_key = %v, want [REDACTED]", start["api_key"])
	}
	if start["note"] != "api_key=[REDACTED]" {
		t.Fatalf("run_start note = %v, want scrubbed assignment", start["note"])
	}

	end := events[len(events)-1]
	if end["event"] != "run_end" || intField(t, end, "step") != int64(len(events)-1) {
		t.Fatalf("run_end = %v", end)
	}
	if end["status"] != "finished" || end["api_key"] != "[REDACTED]" {
		t.Fatalf("run_end fields = %v", end)
	}
	if got := intField(t, end, "step"); got != 4 {
		t.Fatalf("run_end step = %d, want 4", got)
	}
	if got := strField(t, end, "time"); got != "2026-12-25T09:00:10Z" {
		t.Fatalf("run_end time = %q, want tail time", got)
	}
	usage := eventsOf(events, "usage")[0]
	if intField(t, usage, "tokens_in") != 5 || intField(t, usage, "tokens_out") != 7 {
		t.Fatalf("usage = %v", usage)
	}
	// Header maps must not be mutated by Normalize.
	if header["api_key"] != "another-secret-value" || tail["api_key"] != "tail-secret-value" {
		t.Fatalf("Normalize mutated caller Header/Tail maps")
	}
}

// ---------------------------------------------------------------------------
// Raw copy policy

func TestRawCopyPolicyExcludesSecretsAndSymlinks(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "source")
	outside := filepath.Join(tmp, "outside")
	writeFile(t, filepath.Join(outside, "outside-session.jsonl"), `{"type":"assistant","message":{"content":"OUTSIDE"}}`+"\n")

	allowed := map[string]string{
		".claude/projects/-workspace/session-1.jsonl": `{"type":"user","message":{"role":"user","content":"hi"}}` + "\n",
		"logs/run.log":              "log line\n",
		"nested dir/transcript.txt": "transcript text\n",
		"sessions/agent.log":        "agent log\n",
		"stdout":                    "stdout bytes\n",
		"stderr":                    "stderr bytes\n",
		"product.stdout":            "product stdout\n",
		"transcript":                "plain transcript\n",
	}
	for rel, content := range allowed {
		writeFile(t, filepath.Join(src, filepath.FromSlash(rel)), content)
	}

	excluded := map[string]string{
		"auth.jsonl":                 `{"token":"AUTH_SECRET_SUFFIX"}`,
		"auth-credentials.jsonl":     `{"token":"AUTH_CREDS_SECRET"}`,
		"credentials.jsonl":          `{"token":"CRED_SECRET"}`,
		"api_token.jsonl":            `{"token":"API_TOKEN_SECRET"}`,
		"oauth_token.log":            "OAUTH_TOKEN_SECRET\n",
		"session-token.log":          "SESSION_TOKEN_SECRET\n",
		"token.log":                  "TOKEN_ONLY_SECRET\n",
		"settings.jsonl":             `{"env":{"ANTHROPIC_API_KEY":"SETTINGS_SECRET"}}`,
		".settings.jsonl":            `{"env":{"KEY":"DOT_SETTINGS_SECRET"}}`,
		"config.jsonl":               `{"api_key":"CONFIG_SECRET"}`,
		".config.jsonl":              `{"api_key":"DOT_CONFIG_SECRET"}`,
		"credentials.txt":            "CREDENTIAL_TXT_SECRET\n",
		"secret.txt":                 "SECRET_TXT\n",
		"api_key.pem":                "PEM_SECRET\n",
		".env":                       "ANTHROPIC_API_KEY=ENV_SECRET\n",
		".env.local":                 "ANTHROPIC_API_KEY=ENV_LOCAL_SECRET\n",
		"prod.env":                   "ANTHROPIC_API_KEY=PROD_ENV_SECRET\n",
		"private_key.pem":            "PRIVATE_KEY_SECRET\n",
		"settings.json":              `{"api_key":"SETTINGS_JSON_SECRET"}`,
		".hidden-session.jsonl":      `{"token":"HIDDEN_SECRET"}`,
		"plugins/session.jsonl":      `{"token":"PLUGIN_SECRET"}`,
		"skills/session.jsonl":       `{"token":"SKILL_SECRET"}`,
		"cache/session.jsonl":        `{"token":"CACHE_SECRET"}`,
		"node_modules/session.jsonl": `{"token":"NODE_MODULE_SECRET"}`,
		".git/session.jsonl":         `{"token":"GIT_SECRET"}`,
		"logs/.tmp-123.jsonl":        `{"token":"TMP_SECRET"}`,
	}
	for rel, content := range excluded {
		writeFile(t, filepath.Join(src, filepath.FromSlash(rel)), content)
	}

	// Symlink to an allowed file, and a symlinked directory containing a
	// transcript, must both be skipped and never followed.
	if err := os.Symlink(filepath.Join(src, "logs", "run.log"), filepath.Join(src, "link-session.log")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(src, "linked-dir")); err != nil {
		t.Fatalf("symlink dir: %v", err)
	}
	// FIFO (special file) must be skipped without blocking.
	fifoCreated := false
	if err := syscall.Mkfifo(filepath.Join(src, "pipe.log"), 0o600); err == nil {
		fifoCreated = true
	}

	before := snapshotDir(t, src)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "mystery", Source: src, OutDir: out})
	if res.Format != "raw-only" || !res.RawOnly || res.Events != 1 {
		t.Fatalf("result = %+v", res)
	}
	if events[0]["event"] != "trace_meta" || events[0]["format"] != "raw-only" || events[0]["source"] != src {
		t.Fatalf("trace_meta = %v", events[0])
	}

	wantRaw := []string{
		".claude/projects/-workspace/session-1.jsonl",
		"logs/run.log",
		"nested_dir/transcript.txt",
		"product.stdout",
		"sessions/agent.log",
		"stderr",
		"stdout",
		"transcript",
	}
	gotRaw := listRelFiles(t, filepath.Join(out, "raw"))
	if !reflect.DeepEqual(gotRaw, wantRaw) {
		t.Fatalf("raw files mismatch: %s", reldiff(gotRaw, wantRaw))
	}
	if res.RawFiles != len(wantRaw) {
		t.Fatalf("RawFiles = %d, want %d", res.RawFiles, len(wantRaw))
	}
	if fifoCreated {
		if _, err := os.Lstat(filepath.Join(out, "raw", "pipe.log")); !os.IsNotExist(err) {
			t.Fatalf("FIFO was copied into raw/: %v", err)
		}
	}
	for rel, content := range allowed {
		raw, err := os.ReadFile(filepath.Join(out, "raw", filepath.FromSlash(sanitizeRel(rel))))
		if err != nil {
			t.Fatalf("read copied raw %s: %v", rel, err)
		}
		if string(raw) != content {
			t.Fatalf("raw %s content changed: %q", rel, raw)
		}
	}
	// No compiled copy of any credential/config path may exist anywhere below
	// raw, regardless of sanitization.
	for _, got := range gotRaw {
		lower := strings.ToLower(got)
		for _, bad := range []string{"auth", "credential", "token", "secret", "setting", "config", ".env", "private", "oauth", "linked-dir", "link-session", "pipe"} {
			if strings.Contains(lower, bad) {
				t.Errorf("excluded/forbidden path copied to raw: %s (matched %q)", got, bad)
			}
		}
	}
	traceRaw, _ := os.ReadFile(filepath.Join(out, "trace.jsonl"))
	for _, secret := range []string{"AUTH_SECRET_SUFFIX", "API_TOKEN_SECRET", "SETTINGS_SECRET", "ENV_SECRET", "OUTSIDE", "OAUTH_FILE_SECRET", "AUTH_DIR_SECRET", "SSH_DIR_SECRET", "CONFIG_DIR_SECRET"} {
		if bytes.Contains(traceRaw, []byte(secret)) {
			t.Errorf("trace.jsonl leaked excluded secret %q", secret)
		}
	}
	after := snapshotDir(t, src)
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("Normalize modified Source:\nbefore=%v\nafter=%v", before, after)
	}
}

func TestRawOnlyForKnownProductWithNoParseableRecords(t *testing.T) {
	tmp := t.TempDir()

	// Known product, only unparseable log lines.
	src1 := filepath.Join(tmp, "garbage")
	writeFile(t, filepath.Join(src1, "notes.log"), "hello\nnot json\n{\"type\":\"assistant\"\n")
	out1 := filepath.Join(tmp, "out1")
	res1, events1 := mustNormalize(t, Options{Product: "claude-code", Source: src1, OutDir: out1})
	if res1.Format != "raw-only" || !res1.RawOnly || res1.Events != 1 || res1.RawFiles != 1 {
		t.Fatalf("garbage result = %+v", res1)
	}
	if events1[0]["event"] != "trace_meta" || events1[0]["format"] != "raw-only" {
		t.Fatalf("garbage trace_meta = %v", events1[0])
	}
	if got := listRelFiles(t, filepath.Join(out1, "raw")); !reflect.DeepEqual(got, []string{"notes.log"}) {
		t.Fatalf("garbage raw files = %v", got)
	}

	// Known product, only metadata summary line (no conversational records).
	src2 := filepath.Join(tmp, "summary")
	writeJSONL(t, filepath.Join(src2, "session.jsonl"),
		map[string]any{"type": "summary", "summary": "just a summary", "timestamp": "2026-12-25T10:00:00Z"},
	)
	out2 := filepath.Join(tmp, "out2")
	res2, _ := mustNormalize(t, Options{Product: "claude-code", Source: src2, OutDir: out2})
	if res2.Format != "raw-only" || !res2.RawOnly || res2.RawFiles != 1 {
		t.Fatalf("summary result = %+v", res2)
	}

	// Unknown product with a perfectly valid transcript is still raw-only.
	src3 := filepath.Join(tmp, "unknown")
	writeJSONL(t, filepath.Join(src3, "session.jsonl"),
		map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": "hi"}},
	)
	out3 := filepath.Join(tmp, "out3")
	res3, events3 := mustNormalize(t, Options{Product: "acme-agent", Source: src3, OutDir: out3})
	if res3.Format != "raw-only" || !res3.RawOnly || res3.RawFiles != 1 || len(events3) != 1 {
		t.Fatalf("unknown product result = %+v", res3)
	}
	if got := listRelFiles(t, filepath.Join(out3, "raw")); !reflect.DeepEqual(got, []string{"session.jsonl"}) {
		t.Fatalf("unknown product raw files = %v", got)
	}
}

// ---------------------------------------------------------------------------
// Truncation and refs

func TestTruncationAndRef(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	long := strings.Repeat("A", 250)
	long2 := strings.Repeat("B", 150)
	long3 := strings.Repeat("C", 150)
	long4 := strings.Repeat("D", 150)
	writeJSONL(t, filepath.Join(src, "stdout.jsonl"),
		map[string]any{"type": "system", "subtype": "init", "timestamp": "2026-12-25T10:00:00Z"},
		map[string]any{"type": "assistant", "timestamp": "2026-12-25T10:00:01Z", "message": map[string]any{
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "tool_use", "id": "toolu_long", "name": "Bash", "input": map[string]any{"command": "gen"}},
				map[string]any{"type": "tool_use", "id": "a/b", "name": "Read", "input": map[string]any{"file_path": "x"}},
				map[string]any{"type": "tool_use", "id": "a:b", "name": "Read", "input": map[string]any{"file_path": "y"}},
				map[string]any{"type": "tool_use", "id": "../../escape", "name": "Read", "input": map[string]any{"file_path": "z"}},
			},
			"usage": map[string]any{"input_tokens": 1, "output_tokens": 1},
		}},
		map[string]any{"type": "user", "timestamp": "2026-12-25T10:00:02Z", "message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": "toolu_long", "content": long},
				map[string]any{"type": "tool_result", "tool_use_id": "a/b", "content": long2},
				map[string]any{"type": "tool_result", "tool_use_id": "a:b", "content": long3},
				map[string]any{"type": "tool_result", "tool_use_id": "../../escape", "content": long4},
			},
		}},
	)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "claude-code", Source: src, OutDir: out, MaxOutput: 100})
	if res.RawOnly || res.Format != "claude-code" {
		t.Fatalf("result = %+v", res)
	}
	results := eventsOf(events, "tool_result")
	if len(results) != 4 {
		t.Fatalf("tool_result count = %d, want 4", len(results))
	}
	if res.RawFiles != 5 { // 1 raw transcript + 4 tool output refs
		t.Fatalf("RawFiles = %d, want 5 (1 transcript + 4 refs)", res.RawFiles)
	}

	wantRefs := map[string]string{
		"toolu_long":   long,
		"a/b":          long2,
		"a:b":          long3,
		"../../escape": long4,
	}
	for _, ev := range results {
		id := strField(t, ev, "id")
		if !boolField(t, ev, "truncated") {
			t.Fatalf("tool_result %s not marked truncated: %v", id, ev)
		}
		inline := strField(t, ev, "output")
		if len(inline) != 100 {
			t.Fatalf("tool_result %s inline length = %d, want 100", id, len(inline))
		}
		full, ok := wantRefs[id]
		if !ok {
			t.Fatalf("unexpected tool_result id %q", id)
		}
		if inline != truncateUTF8(full, 100) {
			t.Fatalf("tool_result %s inline output mismatch", id)
		}
		ref := strField(t, ev, "ref")
		if !strings.HasPrefix(ref, "raw/tool/") || !strings.HasSuffix(ref, ".txt") {
			t.Fatalf("tool_result %s ref = %q", id, ref)
		}
		if strings.Contains(ref, "..") {
			t.Fatalf("tool_result %s ref contains path traversal: %q", id, ref)
		}
		target := filepath.Join(out, filepath.FromSlash(ref))
		if !strings.HasPrefix(filepath.Clean(target), filepath.Join(out, "raw", "tool")+string(os.PathSeparator)) {
			t.Fatalf("tool_result %s ref escapes raw/tool: %q", id, ref)
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read ref %s: %v", ref, err)
		}
		if string(got) != full {
			t.Fatalf("ref %s content mismatch: len=%d want=%d", ref, len(got), len(full))
		}
	}
	// Sanitized collision: a/b and a:b both sanitize to a_b, so the second
	// gets a unique suffix.
	refs := map[string]string{}
	for _, ev := range results {
		refs[strField(t, ev, "id")] = strField(t, ev, "ref")
	}
	if refs["a/b"] != "raw/tool/a_b.txt" {
		t.Fatalf("ref for a/b = %q, want raw/tool/a_b.txt", refs["a/b"])
	}
	if refs["a:b"] != "raw/tool/a_b-2.txt" {
		t.Fatalf("ref for a:b = %q, want raw/tool/a_b-2.txt", refs["a:b"])
	}
	// The traversal-looking id must still be a single sanitized file name.
	escapeRef := refs["../../escape"]
	base := strings.TrimPrefix(escapeRef, "raw/tool/")
	if strings.ContainsAny(base, "/:") || strings.Contains(base, "..") || base == "" {
		t.Fatalf("escape ref base not sanitized: %q", base)
	}

	// Default limit (MaxOutput=0 -> 4096) and UTF-8-safe truncation.
	src2 := filepath.Join(tmp, "src2")
	big := strings.Repeat("Z", 5000)
	writeJSONL(t, filepath.Join(src2, "stdout.jsonl"),
		map[string]any{"type": "assistant", "timestamp": "2026-12-25T10:00:00Z", "message": map[string]any{
			"role":    "assistant",
			"content": []any{map[string]any{"type": "tool_use", "id": "toolu_big", "name": "Bash", "input": map[string]any{"command": "gen"}}},
		}},
		map[string]any{"type": "user", "timestamp": "2026-12-25T10:00:01Z", "message": map[string]any{
			"role":    "user",
			"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_big", "content": big}},
		}},
	)
	out2 := filepath.Join(tmp, "out2")
	_, events2 := mustNormalize(t, Options{Product: "claude-code", Source: src2, OutDir: out2})
	res2 := eventsOf(events2, "tool_result")
	if len(res2) != 1 {
		t.Fatalf("default truncation tool_result count = %d", len(res2))
	}
	if len(strField(t, res2[0], "output")) != defaultMaxOutput || !boolField(t, res2[0], "truncated") {
		t.Fatalf("default truncation output len=%d truncated=%v", len(strField(t, res2[0], "output")), res2[0]["truncated"])
	}
	refData, err := os.ReadFile(filepath.Join(out2, "raw", "tool", "toolu_big.txt"))
	if err != nil {
		t.Fatalf("read default ref: %v", err)
	}
	if string(refData) != big {
		t.Fatalf("default ref length = %d, want %d", len(refData), len(big))
	}

	if got := truncateUTF8("ééééé", 5); !utf8.ValidString(got) || len(got) > 5 || got != "éé" {
		t.Fatalf("truncateUTF8 UTF-8 boundary = %q (valid=%v, len=%d)", got, utf8.ValidString(got), len(got))
	}
	if got := truncateUTF8("abc", 0); got != "" {
		t.Fatalf("truncateUTF8(_,0) = %q", got)
	}
}

func TestSanitizationHelpers(t *testing.T) {
	for _, id := range []string{"../x", "..", "../../escape", "/abs/path", "a:b", "", ".hidden", "a..b"} {
		got := sanitizeToolID(id)
		if got == "" || strings.Contains(got, "..") || strings.ContainsAny(got, "/\\:") || strings.HasPrefix(got, ".") {
			t.Errorf("sanitizeToolID(%q) = %q, unsafe", id, got)
		}
	}
	longID := strings.Repeat("x", 200)
	a, b := sanitizeToolID(longID), sanitizeToolID(longID+"y")
	if len(a) > 80 || len(b) > 80 || a == b {
		t.Errorf("long tool ids: %q (%d), %q (%d)", a, len(a), b, len(b))
	}

	for _, rel := range []string{"../../etc/passwd", "/abs/path", "a/../b/c", "..", "."} {
		got := sanitizeRel(rel)
		if got == "" || strings.HasPrefix(got, "/") || strings.Contains(got, "..") {
			t.Errorf("sanitizeRel(%q) = %q, unsafe", rel, got)
		}
	}
	longSeg := strings.Repeat("a", 200) + ".jsonl"
	seg := sanitizeSegment(longSeg)
	if len(seg) > 120 || !strings.HasSuffix(seg, ".jsonl") {
		t.Errorf("sanitizeSegment long = %q (len=%d)", seg, len(seg))
	}
	if seg2 := sanitizeSegment(strings.Repeat("a", 200) + "b.jsonl"); seg2 == seg {
		t.Errorf("sanitizeSegment hash collision for distinct long names: %q", seg2)
	}
}

// ---------------------------------------------------------------------------
// Scrubbing

func TestScrubbing(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	secrets := []string{
		"abcdefghijklmnopqrstuvwxyz",    // Bearer value
		"plain-secret-value",            // api_key field
		"supersecrettokenvalue123",      // token assignment
		"sk-ant-api03-abcdefghijklmnop", // provider prefix
		"ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"AKIAABCDEFGHIJKLMNOP",
		"MIIEowIBAAKCAQEAsecretkeydata",
		"hunter2hunter2",     // password assignment
		"header-token-value", // authorization header
		"tail-secret-value",  // tail secret key
	}
	toolOutput := strings.Join([]string{
		"token: supersecrettokenvalue123",
		"key sk-ant-api03-abcdefghijklmnop",
		"gh ghp_abcdefghijklmnopqrstuvwxyz0123456789",
		"aws AKIAABCDEFGHIJKLMNOP",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEAsecretkeydata\n-----END RSA PRIVATE KEY-----",
		"password=hunter2hunter2",
		"normal output line",
	}, "\n")
	writeJSONL(t, filepath.Join(src, "stdout.jsonl"),
		map[string]any{"type": "system", "subtype": "init", "timestamp": "2026-12-25T10:00:00Z"},
		map[string]any{"type": "assistant", "timestamp": "2026-12-25T10:00:01Z", "message": map[string]any{
			"role": "assistant",
			"content": []any{map[string]any{
				"type": "tool_use", "id": "toolu_sec", "name": "Bash",
				"input": map[string]any{
					"command": "curl -H 'Authorization: Bearer abcdefghijklmnopqrstuvwxyz' https://example.invalid",
					"api_key": "plain-secret-value",
				},
			}},
			"usage": map[string]any{"input_tokens": 10, "output_tokens": 5},
		}},
		map[string]any{"type": "user", "timestamp": "2026-12-25T10:00:02Z", "message": map[string]any{
			"role":    "user",
			"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_sec", "content": toolOutput}},
		}},
	)
	header := map[string]any{"task": "t", "api_key": "plain-secret-value", "authorization": "Bearer header-token-value"}
	tail := map[string]any{"status": "finished", "client_secret": "tail-secret-value"}
	out := filepath.Join(tmp, "out")
	_, events := mustNormalize(t, Options{Product: "claude-code", Source: src, OutDir: out, Header: header, Tail: tail})

	traceRaw, err := os.ReadFile(filepath.Join(out, "trace.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range secrets {
		if bytes.Contains(traceRaw, []byte(secret)) {
			t.Errorf("trace.jsonl leaked secret %q", secret)
		}
	}
	if !bytes.Contains(traceRaw, []byte("[REDACTED")) {
		t.Errorf("trace.jsonl contains no redaction marker")
	}

	call := eventsOf(events, "tool_call")[0]
	args := mapField(t, call, "args")
	cmd := strField(t, args, "command")
	if !strings.Contains(cmd, "Bearer [REDACTED]") || strings.Contains(cmd, "abcdefghijklmnopqrstuvwxyz") {
		t.Fatalf("scrubbed command = %q", cmd)
	}
	if args["api_key"] != "[REDACTED]" {
		t.Fatalf("scrubbed api_key = %v", args["api_key"])
	}
	result := eventsOf(events, "tool_result")[0]
	output := strField(t, result, "output")
	for _, want := range []string{"[REDACTED PRIVATE KEY]", "token=[REDACTED]", "password=[REDACTED]", "normal output line"} {
		if !strings.Contains(output, want) {
			t.Errorf("scrubbed result output missing %q:\n%s", want, output)
		}
	}
	if events[0]["authorization"] != "[REDACTED]" || events[0]["api_key"] != "[REDACTED]" {
		t.Fatalf("header secrets not redacted: %v", events[0])
	}
	if events[len(events)-1]["client_secret"] != "[REDACTED]" {
		t.Fatalf("tail secret not redacted: %v", events[len(events)-1])
	}

	// Raw transcript is the fact source and is copied verbatim.
	rawTranscript, err := os.ReadFile(filepath.Join(out, "raw", "stdout.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rawTranscript, []byte("hunter2hunter2")) {
		t.Fatalf("raw transcript should preserve original bytes verbatim")
	}

	// Truncated tool output refs are scrubbed before being written.
	src2 := filepath.Join(tmp, "src2")
	padded := "sk-ant-api03-refsecretrefsecretref + " + strings.Repeat("x", 300)
	writeJSONL(t, filepath.Join(src2, "stdout.jsonl"),
		map[string]any{"type": "assistant", "timestamp": "2026-12-25T10:00:00Z", "message": map[string]any{
			"role":    "assistant",
			"content": []any{map[string]any{"type": "tool_use", "id": "toolu_ref", "name": "Bash", "input": map[string]any{"command": "x"}}},
		}},
		map[string]any{"type": "user", "timestamp": "2026-12-25T10:00:01Z", "message": map[string]any{
			"role":    "user",
			"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_ref", "content": padded}},
		}},
	)
	out2 := filepath.Join(tmp, "out2")
	_, events2 := mustNormalize(t, Options{Product: "claude-code", Source: src2, OutDir: out2, MaxOutput: 40})
	refEv := eventsOf(events2, "tool_result")[0]
	if !boolField(t, refEv, "truncated") {
		t.Fatalf("expected truncated result: %v", refEv)
	}
	refData, err := os.ReadFile(filepath.Join(out2, filepath.FromSlash(strField(t, refEv, "ref"))))
	if err != nil {
		t.Fatalf("read ref: %v", err)
	}
	if bytes.Contains(refData, []byte("refsecretrefsecret")) {
		t.Fatalf("tool output ref leaked secret: %s", refData)
	}
	if !bytes.Contains(refData, []byte("[REDACTED]")) {
		t.Fatalf("tool output ref missing redaction marker")
	}

	// Direct pattern checks.
	direct := []struct{ in, want string }{
		{"api_key=abcdefgh12345678", "api_key=[REDACTED]"},
		{"Authorization: Bearer abcdefgh12345678", "Authorization: Bearer [REDACTED]"},
		{"key sk-proj-abcdefghijklmnop", "key [REDACTED]"},
		{"normal text stays", "normal text stays"},
	}
	for _, c := range direct {
		if got := scrubString(c.in); got != c.want {
			t.Errorf("scrubString(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// ---------------------------------------------------------------------------
// Determinism, read-only source, path sanitization

func TestDeterministicAndReadOnly(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	long := strings.Repeat("Q", 300)
	writeJSONL(t, filepath.Join(src, "stdout.jsonl"),
		map[string]any{"type": "system", "subtype": "init", "timestamp": "2026-12-25T10:00:00Z"},
		map[string]any{"type": "assistant", "timestamp": "2026-12-25T10:00:01Z", "message": map[string]any{
			"role":    "assistant",
			"content": []any{map[string]any{"type": "tool_use", "id": "call/1", "name": "Bash", "input": map[string]any{"command": "ls"}}},
			"usage":   map[string]any{"input_tokens": 10, "output_tokens": 2},
		}},
		map[string]any{"type": "user", "timestamp": "2026-12-25T10:00:02Z", "message": map[string]any{
			"role":    "user",
			"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "call/1", "content": long}},
		}},
	)
	writeJSONL(t, filepath.Join(src, ".claude/projects/-workspace/session.jsonl"),
		map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": "secondary"}},
	)
	writeFile(t, filepath.Join(src, "logs/extra.log"), "extra\n")
	writeFile(t, filepath.Join(src, "auth.jsonl"), `{"token":"should-not-copy"}`)

	before := snapshotDir(t, src)
	out1 := filepath.Join(tmp, "out1")
	out2 := filepath.Join(tmp, "out2")
	res1, _ := mustNormalize(t, Options{Product: "claude-code", Source: src, OutDir: out1, MaxOutput: 50})
	res2, _ := mustNormalize(t, Options{Product: "claude-code", Source: src, OutDir: out2, MaxOutput: 50})
	if res1 != res2 {
		t.Fatalf("results differ: %+v vs %+v", res1, res2)
	}
	trace1, _ := os.ReadFile(filepath.Join(out1, "trace.jsonl"))
	trace2, _ := os.ReadFile(filepath.Join(out2, "trace.jsonl"))
	if !bytes.Equal(trace1, trace2) {
		t.Fatalf("trace.jsonl is not deterministic:\n%s\n---\n%s", trace1, trace2)
	}
	if got1, got2 := listRelFiles(t, filepath.Join(out1, "raw")), listRelFiles(t, filepath.Join(out2, "raw")); !reflect.DeepEqual(got1, got2) {
		t.Fatalf("raw listing differs: %s", reldiff(got1, got2))
	}
	if !reflect.DeepEqual(snapshotDir(t, src), before) {
		t.Fatalf("Normalize modified Source")
	}
}

func TestRawPathSanitizationAndCollisions(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeJSONL(t, filepath.Join(src, "weird dir", "sess:1.jsonl"), map[string]any{"type": "user", "message": map[string]any{"content": "a"}})
	writeJSONL(t, filepath.Join(src, "tool", "foo.jsonl"), map[string]any{"type": "user", "message": map[string]any{"content": "b"}})
	writeJSONL(t, filepath.Join(src, "a b", "session.jsonl"), map[string]any{"type": "user", "message": map[string]any{"content": "space"}})
	writeJSONL(t, filepath.Join(src, "a_b", "session.jsonl"), map[string]any{"type": "user", "message": map[string]any{"content": "underscore"}})

	out := filepath.Join(tmp, "out")
	res, _ := mustNormalize(t, Options{Product: "mystery", Source: src, OutDir: out})
	want := []string{
		"a_b/session-2.jsonl",
		"a_b/session.jsonl",
		"transcript-tool/foo.jsonl",
		"weird_dir/sess_1.jsonl",
	}
	if got := listRelFiles(t, filepath.Join(out, "raw")); !reflect.DeepEqual(got, want) {
		t.Fatalf("raw files mismatch: %s", reldiff(got, want))
	}
	if res.RawFiles != len(want) {
		t.Fatalf("RawFiles = %d, want %d", res.RawFiles, len(want))
	}
	spaceRaw, _ := os.ReadFile(filepath.Join(out, "raw", "a_b", "session.jsonl"))
	if !strings.Contains(string(spaceRaw), `"space"`) {
		t.Fatalf("first collision file lost content: %s", spaceRaw)
	}
	underRaw, _ := os.ReadFile(filepath.Join(out, "raw", "a_b", "session-2.jsonl"))
	if !strings.Contains(string(underRaw), `"underscore"`) {
		t.Fatalf("second collision file lost content: %s", underRaw)
	}

	// Single-file Source preserves its sanitized base name.
	single := filepath.Join(tmp, "my session.jsonl")
	writeJSONL(t, single, map[string]any{"type": "user", "message": map[string]any{"content": "single"}})
	out2 := filepath.Join(tmp, "out2")
	res2, _ := mustNormalize(t, Options{Product: "mystery", Source: single, OutDir: out2})
	if res2.RawFiles != 1 {
		t.Fatalf("single file RawFiles = %d, want 1", res2.RawFiles)
	}
	if got := listRelFiles(t, filepath.Join(out2, "raw")); !reflect.DeepEqual(got, []string{"my_session.jsonl"}) {
		t.Fatalf("single file raw = %v", got)
	}
}

func TestSingleFileSourceParsed(t *testing.T) {
	tmp := t.TempDir()
	srcFile := filepath.Join(tmp, "stdout.jsonl")
	writeJSONL(t, srcFile,
		map[string]any{"type": "assistant", "timestamp": "2026-12-25T10:00:00Z", "message": map[string]any{
			"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "hello"}},
		}},
		map[string]any{"type": "result", "timestamp": "2026-12-25T10:00:01Z", "usage": map[string]any{"input_tokens": 3, "output_tokens": 2}},
	)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "claude-code", Source: srcFile, OutDir: out})
	if res.Format != "claude-code" || res.RawOnly || res.RawFiles != 1 {
		t.Fatalf("result = %+v", res)
	}
	if got, want := kinds(events), []string{"run_start", "message", "usage", "run_end"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("kinds = %v, want %v", got, want)
	}
	if got := listRelFiles(t, filepath.Join(out, "raw")); !reflect.DeepEqual(got, []string{"stdout.jsonl"}) {
		t.Fatalf("raw files = %v", got)
	}
}

func TestOnlyExcludedFilesIsRawOnly(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeFile(t, filepath.Join(src, "auth.jsonl"), `{"token":"x"}`)
	writeFile(t, filepath.Join(src, "credentials.json"), `{"key":"x"}`)
	writeFile(t, filepath.Join(src, "settings.json"), `{"env":{"KEY":"x"}}`)
	writeFile(t, filepath.Join(src, ".env"), "KEY=x\n")
	writeFile(t, filepath.Join(src, "auth", "session.jsonl"), `{"token":"x"}`)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "claude-code", Source: src, OutDir: out})
	if res.Format != "raw-only" || !res.RawOnly || res.RawFiles != 0 || len(events) != 1 {
		t.Fatalf("result = %+v, lines=%d", res, len(events))
	}
	if got := listRelFiles(t, filepath.Join(out, "raw")); len(got) != 0 {
		t.Fatalf("excluded-only source copied raw files: %v", got)
	}
}

func TestWrongFieldTypesDoNotPanic(t *testing.T) {
	tmp := t.TempDir()
	cases := []struct {
		product string
		rel     string
		lines   []any
	}{
		{
			product: "claude-code", rel: "stdout.jsonl",
			lines: []any{
				map[string]any{"type": "system", "subtype": "init", "timestamp": 123},
				map[string]any{"type": "assistant", "message": "string-not-object"},
				map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": 42, "usage": "oops"}},
				map[string]any{"type": "assistant", "message": map[string]any{
					"role":    "assistant",
					"content": []any{nil, "str", map[string]any{"type": "tool_use", "id": 123, "name": nil, "input": "notjson"}},
					"usage":   map[string]any{"input_tokens": "bad", "output_tokens": map[string]any{}},
				}},
				map[string]any{"type": "user", "message": map[string]any{"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": nil, "content": map[string]any{"weird": true}},
				}}},
				map[string]any{"type": "result", "usage": "bad", "score": "bad"},
			},
		},
		{
			product: "codex", rel: "codex.ndjson",
			lines: []any{
				map[string]any{"type": "item.completed", "item": map[string]any{"id": 1, "type": nil, "command": 123, "aggregated_output": map[string]any{}}},
				map[string]any{"type": "item.completed", "item": map[string]any{"id": "x", "type": "command_execution", "command": []any{1, 2}, "exit_code": "zero", "status": 5}},
				map[string]any{"type": "turn.completed", "usage": "bad"},
			},
		},
		{
			product: "dsh", rel: "dsh.ndjson",
			lines: []any{
				map[string]any{"type": "tool_call", "callId": 7, "tool": nil, "input": "raw-string"},
				map[string]any{"type": "tool_result", "callId": 7, "status": 5, "result": 42},
				map[string]any{"type": "status", "phase": "step_end", "usage": "bad"},
				map[string]any{"type": "final", "text": 99},
			},
		},
		{
			product: "portable", rel: "ledger.jsonl",
			lines: []any{
				map[string]any{"kind": "op_request", "seq": 1, "time": "2026-12-25T10:00:00Z", "data": map[string]any{"op": nil, "args": "raw"}},
				map[string]any{"kind": "op_done", "seq": 2, "time": "2026-12-25T10:00:01Z", "data": map[string]any{"ok": "maybe"}},
				map[string]any{"kind": "op_refused", "seq": 3, "data": map[string]any{"error": 5}},
				map[string]any{"kind": 42, "seq": 4, "data": "not-object"},
			},
		},
	}
	for _, c := range cases {
		src := filepath.Join(tmp, c.product)
		writeJSONL(t, filepath.Join(src, c.rel), c.lines...)
		out := filepath.Join(tmp, "out-"+c.product)
		res, events := mustNormalize(t, Options{Product: c.product, Source: src, OutDir: out})
		if len(events) == 0 {
			t.Fatalf("%s: no trace lines", c.product)
		}
		if res.RawOnly && (events[0]["event"] != "trace_meta" || len(events) != 1) {
			t.Fatalf("%s: bad raw-only trace: %v", c.product, events)
		}
	}
}

func TestNegativeMaxOutputUsesDefault(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	big := strings.Repeat("W", 5000)
	writeJSONL(t, filepath.Join(src, "stdout.jsonl"),
		map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": "t1", "name": "Bash", "input": map[string]any{"command": "x"}},
		}}},
		map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": "t1", "content": big},
		}}},
	)
	out := filepath.Join(tmp, "out")
	_, events := mustNormalize(t, Options{Product: "claude-code", Source: src, OutDir: out, MaxOutput: -5})
	result := eventsOf(events, "tool_result")[0]
	if got := len(strField(t, result, "output")); got != defaultMaxOutput || !boolField(t, result, "truncated") {
		t.Fatalf("negative MaxOutput inline len=%d truncated=%v", got, result["truncated"])
	}
	refData, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(strField(t, result, "ref"))))
	if err != nil || string(refData) != big {
		t.Fatalf("negative MaxOutput ref read err=%v len=%d", err, len(refData))
	}
}
