package products

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDescriptorsAndRegistry(t *testing.T) {
	if got := Names(); !slices.Equal(got, []string{"claude-code", "codex", "dsh"}) {
		t.Fatalf("Names() = %v", got)
	}
	if got := DeveloperProducts(); !slices.Equal(got, []string{"claude-code", "codex", "dsh"}) {
		t.Fatalf("DeveloperProducts() = %v", got)
	}
	for _, tc := range []struct {
		name, api, prog string
	}{
		{"claude-code", "messages", "bin/claude"},
		{"codex", "responses", "bin/codex"},
		{"dsh", "messages", "bin/dsh"},
	} {
		if !Builtin(tc.name) {
			t.Fatalf("Builtin(%q) = false", tc.name)
		}
		ref, ok := AdapterRef(tc.name)
		if !ok || ref != AdapterPrefix+tc.name {
			t.Fatalf("AdapterRef(%q) = (%q, %v)", tc.name, ref, ok)
		}
		d, err := Lookup(tc.name)
		if err != nil {
			t.Fatalf("Lookup(%q): %v", tc.name, err)
		}
		if d.Name != tc.name || d.API != tc.api || d.Program != tc.prog || !d.Developer {
			t.Fatalf("unexpected descriptor for %s: %+v", tc.name, d)
		}
		fd, ok := FromAdapter(ref)
		if !ok || fd.Name != tc.name {
			t.Fatalf("FromAdapter(%q) = (%+v, %v)", ref, fd, ok)
		}
	}
	if _, err := Lookup("unknown"); err == nil || !strings.Contains(err.Error(), "unknown product") {
		t.Fatalf("want unknown product error, got %v", err)
	}
	if Builtin("unknown") {
		t.Fatal("Builtin(unknown) = true")
	}
	if _, ok := AdapterRef("unknown"); ok {
		t.Fatal("AdapterRef(unknown) should be false")
	}
	if _, ok := FromAdapter("not-builtin/codex"); ok {
		t.Fatal("FromAdapter(non-prefix) should be false")
	}
	if _, ok := FromAdapter(AdapterPrefix + "unknown"); ok {
		t.Fatal("FromAdapter(unknown) should be false")
	}
}

func TestWriteHarness(t *testing.T) {
	for _, name := range Names() {
		dest := filepath.Join(t.TempDir(), name)
		if err := WriteHarness(name, dest); err != nil {
			t.Fatalf("WriteHarness(%s): %v", name, err)
		}
		st, err := os.Stat(filepath.Join(dest, "start"))
		if err != nil || st.Mode().Perm() != 0o755 {
			t.Fatalf("%s start mode = %v, err = %v", name, st, err)
		}
		if data, err := os.ReadFile(filepath.Join(dest, "MANIFEST.md")); err != nil || len(data) == 0 {
			t.Fatalf("%s MANIFEST.md missing or empty: %v", name, err)
		}
		// Never overwrite existing files.
		if err := WriteHarness(name, dest); err == nil {
			t.Fatalf("WriteHarness(%s) should fail on existing file", name)
		}
	}
}

func TestRuntimeProblemAndCheckAdapter(t *testing.T) {
	d, err := Lookup("codex")
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	missing := filepath.Join(tmp, "missing")
	if msg := RuntimeProblem(missing, d); !strings.Contains(msg, "not found") {
		t.Fatalf("missing dir: %q", msg)
	}
	notDir := filepath.Join(tmp, "file")
	write(t, notDir, "x", 0o644)
	if msg := RuntimeProblem(notDir, d); !strings.Contains(msg, "not found") {
		t.Fatalf("file as dir: %q", msg)
	}
	emptyRT := filepath.Join(tmp, "empty")
	if err := os.MkdirAll(emptyRT, 0o755); err != nil {
		t.Fatal(err)
	}
	if msg := RuntimeProblem(emptyRT, d); !strings.Contains(msg, "missing or not executable") {
		t.Fatalf("missing launcher: %q", msg)
	}
	nonExec := filepath.Join(tmp, "nonexec")
	write(t, filepath.Join(nonExec, "bin/codex"), "#!/bin/sh\n", 0o644)
	if msg := RuntimeProblem(nonExec, d); !strings.Contains(msg, "missing or not executable") {
		t.Fatalf("non-exec launcher: %q", msg)
	}
	good := fakeRuntime(t, filepath.Join(tmp, "good"))
	if msg := RuntimeProblem(good, d); msg != "" {
		t.Fatalf("good runtime: %q", msg)
	}
	if err := CheckAdapter(AdapterPrefix+"codex", good); err != nil {
		t.Fatalf("CheckAdapter good: %v", err)
	}
	wantError(t, CheckAdapter("bad/codex", good), "unknown built-in product adapter")
	wantError(t, CheckAdapter(AdapterPrefix+"codex", nonExec), "missing or not executable")
}

func TestProbeVersion(t *testing.T) {
	d, err := Lookup("claude-code")
	if err != nil {
		t.Fatal(err)
	}
	rt := t.TempDir()
	write(t, filepath.Join(rt, "bin/claude"), "#!/bin/sh\necho noise\necho '1.2.3'\n", 0o755)
	got, err := ProbeVersion(d, rt, 5*time.Second)
	if err != nil || got != "1.2.3" {
		t.Fatalf("ProbeVersion pass = (%q, %v)", got, err)
	}
	write(t, filepath.Join(rt, "bin/claude"), "#!/bin/sh\necho boom >&2\nexit 1\n", 0o755)
	_, err = ProbeVersion(d, rt, 5*time.Second)
	wantError(t, err, "version check failed")
	wantError(t, err, "boom")
	write(t, filepath.Join(rt, "bin/claude"), "#!/bin/sh\nexit 0\n", 0o755)
	_, err = ProbeVersion(d, rt, 5*time.Second)
	wantError(t, err, "no output")
	wantError(t, err, "version check failed")
	// Long output is truncated to tail 200 bytes.
	write(t, filepath.Join(rt, "bin/claude"), "#!/bin/sh\nprintf '%250s\\n' TAIL\nexit 1\n", 0o755)
	_, err = ProbeVersion(d, rt, 5*time.Second)
	wantError(t, err, "TAIL")
	if len(err.Error()) > 280 {
		t.Fatalf("error not truncated: len=%d", len(err.Error()))
	}
	_, err = ProbeVersion(d, filepath.Join(rt, "absent"), 5*time.Second)
	wantError(t, err, "not found")
}

func TestParseFixedAndEnviron(t *testing.T) {
	f, err := ParseFixed([]byte(`{"model":"m","settings":{"reasoning_effort":"high"},"extra":123}`))
	if err != nil || f.Model != "m" || len(f.Settings) != 1 {
		t.Fatalf("ParseFixed = (%+v, %v)", f, err)
	}
	for _, raw := range []string{`[]`, `null`, `{"settings":{}}`, `{"model":"","settings":{}}`, `{"model":"m"}`} {
		if _, err := ParseFixed([]byte(raw)); err == nil {
			t.Fatalf("expected error for %s", raw)
		}
	}
	e := newEnviron([]string{"NOEQUALS", "=empty", "B=1", "A=first", "A=second"})
	if got := e.list(); !slices.Equal(got, []string{"A=first", "B=1"}) {
		t.Fatalf("environ list = %v", got)
	}
}

func decodeObj(t *testing.T, s string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(bytes.NewBufferString(s))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestIssueEvidence(t *testing.T) {
	d, err := Lookup("claude-code")
	if err != nil {
		t.Fatal(err)
	}
	meta := decodeObj(t, `{"isolation_passed":true,"agent_started":true,"timed_out":true,"elapsed_seconds":4,"model":"unit","settings":{"reasoning_effort":"high","max_output_tokens":"100"}}`)
	usage := decodeObj(t, `{"requests":2,"wait_seconds":8,"wait_wall_seconds":2,"request_params":[{"requests":2,"params":{"model":"unit","output_config":{"effort":"high"},"max_tokens":100}}]}`)
	if reason, err := Issue(meta, usage, d.Settings, 0.5, false); err != nil || reason != "" {
		t.Fatalf("exact threshold = (%q, %v)", reason, err)
	}
	overWall := decodeObj(t, `{"requests":2,"wait_seconds":2.1,"wait_wall_seconds":2.001,"request_params":[{"requests":2,"params":{"model":"unit","output_config":{"effort":"high"},"max_tokens":100}}]}`)
	if reason, err := Issue(meta, overWall, d.Settings, 0.5, false); err != nil || reason != "model wait exceeded configured share of solver time" {
		t.Fatalf("over threshold = (%q, %v)", reason, err)
	}
	noWall := decodeObj(t, `{"requests":2,"wait_seconds":1,"request_params":[{"requests":2,"params":{"model":"unit","output_config":{"effort":"high"},"max_tokens":100}}]}`)
	if reason, err := Issue(meta, noWall, d.Settings, 0.5, false); err != nil || reason != "missing or malformed gateway timing evidence" {
		t.Fatalf("missing wait_wall_seconds = (%q, %v)", reason, err)
	}
	// Non-timed-out run never triggers threshold even with high wait_wall_seconds.
	notTimedOut := decodeObj(t, `{"isolation_passed":true,"agent_started":true,"timed_out":false,"elapsed_seconds":4,"model":"unit","settings":{"reasoning_effort":"high","max_output_tokens":"100"}}`)
	if reason, err := Issue(notTimedOut, overWall, d.Settings, 0, false); err != nil || reason != "" {
		t.Fatalf("non-timeout share=0 = (%q, %v)", reason, err)
	}
	// Explicit share=0 on timed-out run: wait_wall=0 passes, wait_wall>0 fails.
	zeroWall := decodeObj(t, `{"requests":2,"wait_seconds":0,"wait_wall_seconds":0,"request_params":[{"requests":2,"params":{"model":"unit","output_config":{"effort":"high"},"max_tokens":100}}]}`)
	if reason, err := Issue(meta, zeroWall, d.Settings, 0, false); err != nil || reason != "" {
		t.Fatalf("share=0 wait=0 = (%q, %v)", reason, err)
	}
	if reason, err := Issue(meta, usage, d.Settings, 0, false); err != nil || reason != "model wait exceeded configured share of solver time" {
		t.Fatalf("share=0 wait>0 = (%q, %v)", reason, err)
	}
	// Explicit share=1 on timed-out run: wall==elapsed passes, wall>elapsed fails.
	eqElapsed := decodeObj(t, `{"requests":2,"wait_seconds":8,"wait_wall_seconds":4,"request_params":[{"requests":2,"params":{"model":"unit","output_config":{"effort":"high"},"max_tokens":100}}]}`)
	if reason, err := Issue(meta, eqElapsed, d.Settings, 1, false); err != nil || reason != "" {
		t.Fatalf("share=1 wait==elapsed = (%q, %v)", reason, err)
	}
	gtElapsed := decodeObj(t, `{"requests":2,"wait_seconds":8,"wait_wall_seconds":4.1,"request_params":[{"requests":2,"params":{"model":"unit","output_config":{"effort":"high"},"max_tokens":100}}]}`)
	if reason, err := Issue(meta, gtElapsed, d.Settings, 1, false); err != nil || reason != "model wait exceeded configured share of solver time" {
		t.Fatalf("share=1 wait>elapsed = (%q, %v)", reason, err)
	}
	// Unconfigured share (nil) ignores timing even when timed_out=true.
	if reason, err := Issue(meta, noWall, d.Settings, nil, false); err != nil || reason != "" {
		t.Fatalf("share=nil = (%q, %v)", reason, err)
	}
	// Missing/zero elapsed_seconds on timed-out run with share configured fails.
	badElapsed := decodeObj(t, `{"isolation_passed":true,"agent_started":true,"timed_out":true,"elapsed_seconds":0,"model":"unit","settings":{"reasoning_effort":"high","max_output_tokens":"100"}}`)
	if reason, err := Issue(badElapsed, zeroWall, d.Settings, 0.5, false); err != nil || reason != "missing or malformed gateway timing evidence" {
		t.Fatalf("elapsed=0 = (%q, %v)", reason, err)
	}
	badType := decodeObj(t, `{"requests":2,"wait_seconds":2,"wait_wall_seconds":2,"request_params":[{"requests":2,"params":{"model":"unit","output_config":{"effort":"high"},"max_tokens":"100"}}]}`)
	if reason, err := Issue(meta, badType, d.Settings, 0.5, false); err != nil || !strings.Contains(reason, "max_tokens") {
		t.Fatalf("string max_tokens = (%q, %v)", reason, err)
	}
	// Legacy summarized/truncated receipts report insufficient evidence, not model mismatch.
	summarized := decodeObj(t, `{"requests":33,"wait_seconds":0,"wait_wall_seconds":0,"request_params":[{"requests":1,"params":null},{"requests":32,"params":{"model":"unit","output_config":{"effort":"high"},"max_tokens":100}}]}`)
	if reason, err := Issue(meta, summarized, d.Settings, 0.5, false); err != nil || !strings.Contains(reason, "insufficient parameter evidence") {
		t.Fatalf("legacy summarized = (%q, %v)", reason, err)
	}
	truncated := decodeObj(t, `{"requests":1,"wait_seconds":0,"wait_wall_seconds":0,"request_params":[{"requests":1,"params":{"model":"unit","output_config":{"omitted_chars":512},"max_tokens":100}}]}`)
	if reason, err := Issue(meta, truncated, d.Settings, 0.5, false); err != nil || !strings.Contains(reason, "insufficient parameter evidence") {
		t.Fatalf("legacy truncated = (%q, %v)", reason, err)
	}
	upstream := decodeObj(t, `{"requests":2,"successful_responses":0,"upstream_errors":1,"request_params":[]}`)
	if reason, err := Issue(meta, upstream, d.Settings, 0.5, false); err != nil || reason != "upstream errors and no successful model response" {
		t.Fatalf("upstream = (%q, %v)", reason, err)
	}
	if reason, err := Issue(meta, map[string]any{}, d.Settings, 0.5, true); err != nil || reason != "" {
		t.Fatalf("noModel = (%q, %v)", reason, err)
	}
	if _, err := Issue(meta, usage, d.Settings, true, false); err == nil {
		t.Fatal("bool share should fail")
	}
}
