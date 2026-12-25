package trace

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func claudeStreamFixture(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	writeJSONL(t, filepath.Join(dir, name),
		// Malformed lines must be skipped, not abort the file.
		"this is not json",
		`{"type":"assistant","message":`,
		`["not","an","object"]`,
		`{"type":"assistant","message":{"content":"x"}} trailing-garbage`,
		map[string]any{"type": "system", "subtype": "init", "cwd": "/workspace", "session_id": "sess-1", "tools": []any{"Bash"}, "timestamp": "2026-12-25T10:00:00.000Z"},
		map[string]any{"type": "assistant", "session_id": "sess-1", "timestamp": "2026-12-25T10:00:01.000Z", "message": map[string]any{
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "thinking", "thinking": "secret reasoning"},
				map[string]any{"type": "text", "text": "I'll list files."},
				map[string]any{"type": "tool_use", "id": "toolu_01", "name": "Bash", "input": map[string]any{"command": "ls -la", "description": "list"}},
			},
			"usage": map[string]any{"input_tokens": 100, "output_tokens": 20},
		}},
		map[string]any{"type": "user", "session_id": "sess-1", "timestamp": "2026-12-25T10:00:02.000Z", "message": map[string]any{
			"role":    "user",
			"content": []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_01", "content": "total 4\nfile.txt", "is_error": false}},
		}},
		map[string]any{"type": "assistant", "session_id": "sess-1", "timestamp": "2026-12-25T10:00:03.000Z", "message": map[string]any{
			"role":    "assistant",
			"content": []any{map[string]any{"type": "text", "text": "Done."}},
			"usage":   map[string]any{"input_tokens": 120, "output_tokens": 10},
		}},
		map[string]any{"type": "result", "subtype": "success", "is_error": false, "duration_ms": 3000, "result": "Done.", "session_id": "sess-1", "timestamp": "2026-12-25T10:00:04.000Z",
			"usage": map[string]any{"input_tokens": 220, "output_tokens": 30}, "total_cost_usd": 0.01},
	)
	return dir
}

func TestClaudeStreamAdapter(t *testing.T) {
	tmp := t.TempDir()
	src := claudeStreamFixture(t, "stdout.jsonl")
	// A native project session file in the same source must be ignored when
	// the stream file is present (otherwise every step would be duplicated).
	writeJSONL(t, filepath.Join(src, ".claude/projects/-workspace/session.jsonl"),
		map[string]any{"type": "assistant", "message": map[string]any{"role": "assistant", "content": "SESSION SHOULD NOT BE USED"}},
	)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "claude-code", Source: src, OutDir: out})
	if res.Format != "claude-code" || res.RawOnly {
		t.Fatalf("result = %+v", res)
	}
	wantKinds := []string{"run_start", "message", "tool_call", "usage", "tool_result", "message", "usage", "run_end"}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	if got := strField(t, events[0], "time"); got != "2026-12-25T10:00:00.000Z" {
		t.Fatalf("run_start time = %q, want earliest stream timestamp", got)
	}
	if got := strField(t, events[len(events)-1], "time"); got != "2026-12-25T10:00:04.000Z" {
		t.Fatalf("run_end time = %q, want last stream timestamp", got)
	}

	msgs := eventsOf(events, "message")
	if len(msgs) != 2 {
		t.Fatalf("message count = %d, want 2", len(msgs))
	}
	if msgs[0]["role"] != "assistant" || msgs[0]["content"] != "I'll list files." {
		t.Fatalf("first message = %v", msgs[0])
	}
	if msgs[1]["role"] != "assistant" || msgs[1]["content"] != "Done." {
		t.Fatalf("second message = %v", msgs[1])
	}
	for _, ev := range events {
		if s, _ := ev["content"].(string); strings.Contains(s, "SESSION SHOULD NOT BE USED") {
			t.Fatalf("session file content leaked into stream trace: %v", ev)
		}
	}

	call := eventsOf(events, "tool_call")[0]
	if call["id"] != "toolu_01" || call["name"] != "Bash" {
		t.Fatalf("tool_call = %v", call)
	}
	args := mapField(t, call, "args")
	if args["command"] != "ls -la" || args["description"] != "list" {
		t.Fatalf("tool_call args = %v", args)
	}
	if got := strField(t, call, "time"); got != "2026-12-25T10:00:01.000Z" {
		t.Fatalf("tool_call time = %q", got)
	}
	result := eventsOf(events, "tool_result")[0]
	if result["id"] != "toolu_01" || !boolField(t, result, "ok") || result["output"] != "total 4\nfile.txt" {
		t.Fatalf("tool_result = %v", result)
	}
	if _, exists := result["truncated"]; exists {
		t.Fatalf("short result unexpectedly marked truncated: %v", result)
	}
	usages := eventsOf(events, "usage")
	if len(usages) != 2 {
		t.Fatalf("usage count = %d, want 2 (assistant usage only, result usage deduped)", len(usages))
	}
	if intField(t, usages[0], "tokens_in") != 100 || intField(t, usages[0], "tokens_out") != 20 {
		t.Fatalf("usage[0] = %v", usages[0])
	}
	if intField(t, usages[1], "tokens_in") != 120 || intField(t, usages[1], "tokens_out") != 10 {
		t.Fatalf("usage[1] = %v", usages[1])
	}
	if res.RawFiles != 2 {
		t.Fatalf("RawFiles = %d, want 2", res.RawFiles)
	}
}

func TestClaudeSessionFileFallback(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeJSONL(t, filepath.Join(src, ".claude/projects/-workspace/db5749f0-session.jsonl"),
		map[string]any{"type": "summary", "summary": "session summary"},
		map[string]any{"type": "user", "timestamp": "2026-12-25T11:00:00Z", "message": map[string]any{"role": "user", "content": "Fix the bug"}},
		map[string]any{"type": "assistant", "timestamp": "2026-12-25T11:00:01Z", "message": map[string]any{
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "text", "text": "Looking."},
				map[string]any{"type": "tool_use", "id": "toolu_9", "name": "Read", "input": map[string]any{"file_path": "a.txt"}},
			},
			"usage": map[string]any{"input_tokens": 50, "output_tokens": 5},
		}},
		map[string]any{"type": "user", "timestamp": "2026-12-25T11:00:02Z", "message": map[string]any{
			"role": "user",
			"content": []any{map[string]any{
				"type": "tool_result", "tool_use_id": "toolu_9",
				"content":  []any{map[string]any{"type": "text", "text": "file contents"}},
				"is_error": true,
			}},
		}},
	)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "claude-code", Source: src, OutDir: out})
	if res.Format != "claude-code" || res.RawOnly || res.RawFiles != 1 {
		t.Fatalf("result = %+v", res)
	}
	wantKinds := []string{"run_start", "message", "message", "tool_call", "usage", "tool_result", "run_end"}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	msgs := eventsOf(events, "message")
	if msgs[0]["role"] != "user" || msgs[0]["content"] != "Fix the bug" {
		t.Fatalf("user message = %v", msgs[0])
	}
	if msgs[1]["role"] != "assistant" || msgs[1]["content"] != "Looking." {
		t.Fatalf("assistant message = %v", msgs[1])
	}
	call := eventsOf(events, "tool_call")[0]
	if call["id"] != "toolu_9" || call["name"] != "Read" || mapField(t, call, "args")["file_path"] != "a.txt" {
		t.Fatalf("tool_call = %v", call)
	}
	result := eventsOf(events, "tool_result")[0]
	if boolField(t, result, "ok") || result["output"] != "file contents" {
		t.Fatalf("tool_result = %v (want ok=false and flattened content)", result)
	}
	if got := listRelFiles(t, filepath.Join(out, "raw")); !reflect.DeepEqual(got, []string{".claude/projects/-workspace/db5749f0-session.jsonl"}) {
		t.Fatalf("raw files = %v", got)
	}
}

func TestClaudeResultUsageAndScore(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeJSONL(t, filepath.Join(src, "stdout.jsonl"),
		map[string]any{"type": "assistant", "timestamp": "2026-12-25T10:00:00Z", "message": map[string]any{
			"role":    "assistant",
			"content": []any{map[string]any{"type": "text", "text": "hi"}},
		}},
		map[string]any{"type": "result", "subtype": "success", "timestamp": "2026-12-25T10:00:02Z",
			"usage": map[string]any{"input_tokens": 10, "output_tokens": 5}, "score": 0.75},
	)
	out := filepath.Join(tmp, "out")
	_, events := mustNormalize(t, Options{Product: "claude-code", Source: src, OutDir: out})
	wantKinds := []string{"run_start", "message", "usage", "score", "run_end"}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	usage := eventsOf(events, "usage")[0]
	if intField(t, usage, "tokens_in") != 10 || intField(t, usage, "tokens_out") != 5 {
		t.Fatalf("usage = %v", usage)
	}
	score := eventsOf(events, "score")[0]
	f, ok := asFloat64(score["value"])
	if !ok || f != 0.75 {
		t.Fatalf("score value = %v, want 0.75", score["value"])
	}
}

func TestClaudeUserContentStringAndArrayText(t *testing.T) {
	// Session files may have plain-string user content or text blocks. Both
	// must produce a user message, and tool_result blocks must not become text.
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeJSONL(t, filepath.Join(src, ".claude/projects/p/uuid.jsonl"),
		map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": "plain"}},
		map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "text", "text": "block text"},
			map[string]any{"type": "tool_result", "tool_use_id": "x", "content": "res"},
		}}},
	)
	out := filepath.Join(tmp, "out")
	_, events := mustNormalize(t, Options{Product: "claude-code", Source: src, OutDir: out})
	msgs := eventsOf(events, "message")
	if len(msgs) != 2 || msgs[0]["content"] != "plain" || msgs[1]["content"] != "block text" {
		t.Fatalf("messages = %v", msgs)
	}
	if len(eventsOf(events, "tool_result")) != 1 {
		t.Fatalf("expected one tool_result")
	}
}

func TestClaudeFileKindDistinguishesStreamAndSession(t *testing.T) {
	tmp := t.TempDir()
	stream := filepath.Join(tmp, "stream.jsonl")
	writeJSONL(t, stream, map[string]any{"type": "system", "subtype": "init"}, map[string]any{"type": "assistant", "message": map[string]any{"content": "x"}})
	if got := claudeFileKind(stream); got != "stream" {
		t.Fatalf("claudeFileKind(stream) = %q", got)
	}
	session := filepath.Join(tmp, "session.jsonl")
	writeJSONL(t, session, map[string]any{"type": "summary", "summary": "s"}, map[string]any{"type": "assistant", "message": map[string]any{"content": "x"}})
	if got := claudeFileKind(session); got != "session" {
		t.Fatalf("claudeFileKind(session) = %q", got)
	}
	// An array line is not a JSON object and must be skipped without panicking.
	arr := filepath.Join(tmp, "array.jsonl")
	writeFile(t, arr, `["type","assistant"]`+"\n")
	if got := claudeFileKind(arr); got != "" {
		t.Fatalf("claudeFileKind(array) = %q", got)
	}
	compressed := filepath.Join(tmp, "x.jsonl.zstd")
	writeFile(t, compressed, "bytes")
	if got := claudeFileKind(compressed); got != "" {
		t.Fatalf("claudeFileKind(compressed) = %q", got)
	}
}
