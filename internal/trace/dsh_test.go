package trace

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestDSHStreamAdapter(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeJSONL(t, filepath.Join(src, "dsh.ndjson"),
		"not json at all",
		`{"type":"status"`,
		`[]`,
		map[string]any{"type": "session", "sessionId": "session-d0125f8a", "cwd": "/workspace"},
		map[string]any{"type": "status", "phase": "turn_start", "turn": 1},
		map[string]any{"type": "status", "phase": "step_start", "turn": 1, "step": 1},
		map[string]any{"type": "thinking", "text": "**Checking path escape cases**"},
		map[string]any{"type": "tool_call", "callId": "call_1", "tool": "grep", "input": map[string]any{"path": "docs.md", "pattern": "x"}},
		map[string]any{"type": "tool_result", "callId": "call_1", "status": "completed", "result": "Found 1 match"},
		map[string]any{"type": "status", "phase": "step_end", "turn": 1, "step": 1, "usage": map[string]any{"inputTokens": 100, "outputTokens": 20, "totalTokens": 120}},
		map[string]any{"type": "tool_call", "callId": "call_2", "tool": "bash", "input": map[string]any{"command": "rg foo"}},
		map[string]any{"type": "tool_result", "callId": "call_2", "status": "error", "result": "Error: bad pattern", "error": map[string]any{"name": "SearchError", "code": "SEARCH_INVALID_PATTERN"}},
		map[string]any{"type": "status", "phase": "step_end", "turn": 1, "step": 2, "usage": map[string]any{"inputTokens": 200, "outputTokens": 30}},
		map[string]any{"type": "status", "phase": "turn_end", "turn": 1, "reason": map[string]any{"kind": "error"}},
		map[string]any{"type": "final", "sessionId": "session-d0125f8a", "reason": map[string]any{"kind": "completed"}, "text": "All done."},
	)
	// A session log in the same tree must not be merged with stdout; the
	// stream file is the canonical run transcript. Compressed logs are copied
	// raw but cannot be decoded without an external dependency.
	writeJSONL(t, filepath.Join(src, "sessions", "ws", "sess-1", "session.v4.jsonl"),
		map[string]any{"type": "session", "version": 4, "id": "sess-1"},
		map[string]any{"type": "assistant/message", "seq": 1, "data": map[string]any{"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": "SESSION SHOULD NOT BE USED"}}}}},
	)
	writeFile(t, filepath.Join(src, "sessions", "ws", "sess-2", "session.v4.jsonl.zstd"), "compressed-bytes")

	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "dsh", Source: src, OutDir: out})
	if res.Format != "dsh" || res.RawOnly {
		t.Fatalf("result = %+v", res)
	}
	wantKinds := []string{
		"run_start",
		"message", "tool_call", "tool_result", "usage",
		"tool_call", "tool_result", "usage",
		"message",
		"run_end",
	}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	msgs := eventsOf(events, "message")
	if len(msgs) != 2 || msgs[0]["content"] != "**Checking path escape cases**" || msgs[1]["content"] != "All done." {
		t.Fatalf("messages = %v", msgs)
	}
	for _, ev := range events {
		if s, _ := ev["content"].(string); strings.Contains(s, "SESSION SHOULD NOT BE USED") {
			t.Fatalf("session file content leaked into stream trace: %v", ev)
		}
	}
	calls := eventsOf(events, "tool_call")
	if len(calls) != 2 {
		t.Fatalf("tool_call count = %d, want 2", len(calls))
	}
	if calls[0]["id"] != "call_1" || calls[0]["name"] != "grep" || mapField(t, calls[0], "args")["path"] != "docs.md" {
		t.Fatalf("call[0] = %v", calls[0])
	}
	if calls[1]["id"] != "call_2" || calls[1]["name"] != "bash" || mapField(t, calls[1], "args")["command"] != "rg foo" {
		t.Fatalf("call[1] = %v", calls[1])
	}
	results := eventsOf(events, "tool_result")
	if len(results) != 2 {
		t.Fatalf("tool_result count = %d, want 2", len(results))
	}
	if results[0]["id"] != "call_1" || !boolField(t, results[0], "ok") || results[0]["output"] != "Found 1 match" {
		t.Fatalf("result[0] = %v", results[0])
	}
	if results[1]["id"] != "call_2" || boolField(t, results[1], "ok") || results[1]["output"] != "Error: bad pattern" {
		t.Fatalf("result[1] = %v", results[1])
	}
	usages := eventsOf(events, "usage")
	if len(usages) != 2 {
		t.Fatalf("usage count = %d, want 2", len(usages))
	}
	if intField(t, usages[0], "tokens_in") != 100 || intField(t, usages[0], "tokens_out") != 20 {
		t.Fatalf("usage[0] = %v", usages[0])
	}
	if intField(t, usages[1], "tokens_in") != 200 || intField(t, usages[1], "tokens_out") != 30 {
		t.Fatalf("usage[1] = %v", usages[1])
	}
	if res.RawFiles != 3 {
		t.Fatalf("RawFiles = %d, want 3 (ndjson + session jsonl + zstd)", res.RawFiles)
	}
	gotRaw := listRelFiles(t, filepath.Join(out, "raw"))
	wantRaw := []string{
		"dsh.ndjson",
		"sessions/ws/sess-1/session.v4.jsonl",
		"sessions/ws/sess-2/session.v4.jsonl.zstd",
	}
	if !reflect.DeepEqual(gotRaw, wantRaw) {
		t.Fatalf("raw files = %v, want %v", gotRaw, wantRaw)
	}
	zst, err := os.ReadFile(filepath.Join(out, "raw", "sessions", "ws", "sess-2", "session.v4.jsonl.zstd"))
	if err != nil || string(zst) != "compressed-bytes" {
		t.Fatalf("compressed raw copy = %q, %v", zst, err)
	}
}

func TestDSHSessionAdapter(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	ms := func(delta int64) int64 { return 1798158000000 + delta }
	writeJSONL(t, filepath.Join(src, "sessions", "ws", "sess-1", "session.v4.jsonl"),
		map[string]any{"type": "session", "version": 4, "id": "sess-1", "createdAt": "2026-12-25T11:00:00Z", "cwd": "/workspace", "time": ms(0)},
		map[string]any{"type": "turn/start", "seq": 1, "time": ms(10), "data": map[string]any{"turn": 1}},
		map[string]any{"type": "user/message", "seq": 2, "time": ms(20), "data": map[string]any{
			"message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "Please inspect"}}},
		}},
		map[string]any{"type": "step/start", "seq": 3, "time": ms(30), "data": map[string]any{"turn": 1, "step": 1}},
		map[string]any{"type": "assistant/message", "seq": 4, "time": ms(40), "data": map[string]any{
			"message": map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "text": "internal reasoning"},
					map[string]any{"type": "text", "text": "Running command."},
					map[string]any{"type": "tool-call", "id": "call_9", "name": "bash", "arguments": `{"command":"ls"}`},
				},
			},
			"usage": map[string]any{"inputTokens": 300, "outputTokens": 40, "totalTokens": 340},
		}},
		map[string]any{"type": "tool/call", "seq": 5, "time": ms(41), "data": map[string]any{
			"callId": "call_9", "name": "bash", "arguments": `{"command":"ls"}`,
		}},
		map[string]any{"type": "tool/result", "seq": 6, "time": ms(50), "data": map[string]any{
			"toolCallId": "call_9",
			"message": map[string]any{
				"role":       "tool",
				"toolCallId": "call_9",
				"content":    []any{map[string]any{"type": "text", "text": "a.txt"}},
			},
			"isError": false,
		}},
		map[string]any{"type": "assistant/message", "seq": 7, "time": ms(60), "data": map[string]any{
			"message": map[string]any{
				"role":    "assistant",
				"content": []any{map[string]any{"type": "thinking", "text": "Done thinking"}},
			},
		}},
		map[string]any{"type": "step/end", "seq": 8, "time": ms(70), "data": map[string]any{"turn": 1, "step": 1}},
		map[string]any{"type": "turn/end", "seq": 9, "time": ms(80), "data": map[string]any{"reason": map[string]any{"kind": "completed"}}},
	)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "dsh", Source: src, OutDir: out})
	if res.Format != "dsh" || res.RawOnly || res.RawFiles != 1 {
		t.Fatalf("result = %+v", res)
	}
	wantKinds := []string{
		"run_start",
		"message", "message", "tool_call", "usage", "tool_result", "message",
		"run_end",
	}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	msgs := eventsOf(events, "message")
	if msgs[0]["role"] != "user" || msgs[0]["content"] != "Please inspect" {
		t.Fatalf("user message = %v", msgs[0])
	}
	if msgs[1]["role"] != "assistant" || msgs[1]["content"] != "Running command." {
		t.Fatalf("assistant message = %v", msgs[1])
	}
	if msgs[2]["role"] != "assistant" || msgs[2]["content"] != "Done thinking" {
		t.Fatalf("thinking-only message = %v", msgs[2])
	}
	calls := eventsOf(events, "tool_call")
	if len(calls) != 1 {
		t.Fatalf("tool_call count = %d, want 1 (assistant block and tool/call duplicated)", len(calls))
	}
	if calls[0]["id"] != "call_9" || calls[0]["name"] != "bash" || mapField(t, calls[0], "args")["command"] != "ls" {
		t.Fatalf("tool_call = %v", calls[0])
	}
	result := eventsOf(events, "tool_result")[0]
	if result["id"] != "call_9" || !boolField(t, result, "ok") || result["output"] != "a.txt" {
		t.Fatalf("tool_result = %v", result)
	}
	usage := eventsOf(events, "usage")[0]
	if intField(t, usage, "tokens_in") != 300 || intField(t, usage, "tokens_out") != 40 {
		t.Fatalf("usage = %v", usage)
	}
	if _, ok := usage["time"].(string); !ok {
		t.Fatalf("usage missing converted time: %v", usage)
	}
	if s := strField(t, events[0], "time"); !strings.Contains(s, "T") || !strings.Contains(s, "Z") {
		t.Fatalf("run_start time = %q, want converted millisecond timestamp", s)
	}
}

func TestDSHCompressedOnlyIsRawOnly(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeFile(t, filepath.Join(src, "sessions", "ws", "sess-1", "session.v4.jsonl.zstd"), "\x28\xb5\x2f\xfdnot-really-zstd")
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "dsh", Source: src, OutDir: out})
	if res.Format != "raw-only" || !res.RawOnly || res.RawFiles != 1 || len(events) != 1 {
		t.Fatalf("result = %+v, lines=%d", res, len(events))
	}
	if events[0]["event"] != "trace_meta" || events[0]["format"] != "raw-only" {
		t.Fatalf("trace_meta = %v", events[0])
	}
	if got := listRelFiles(t, filepath.Join(out, "raw")); !reflect.DeepEqual(got, []string{"sessions/ws/sess-1/session.v4.jsonl.zstd"}) {
		t.Fatalf("raw files = %v", got)
	}
}

func TestDSHFileKindAndToolResultErrorWithoutResult(t *testing.T) {
	tmp := t.TempDir()
	stream := filepath.Join(tmp, "stream.ndjson")
	writeJSONL(t, stream, map[string]any{"type": "session", "sessionId": "s", "cwd": "/w"}, map[string]any{"type": "status", "phase": "step_start"})
	if got := dshFileKind(stream); got != "stream" {
		t.Fatalf("dshFileKind(stream) = %q", got)
	}
	session := filepath.Join(tmp, "session.jsonl")
	writeJSONL(t, session, map[string]any{"type": "session", "version": 4, "id": "s"}, map[string]any{"type": "step/end", "seq": 1, "data": map[string]any{}})
	if got := dshFileKind(session); got != "session" {
		t.Fatalf("dshFileKind(session) = %q", got)
	}
	if got := dshFileKind(filepath.Join(tmp, "missing.zstd")); got != "" {
		t.Fatalf("dshFileKind(compressed) = %q", got)
	}

	src := filepath.Join(tmp, "src")
	writeJSONL(t, filepath.Join(src, "dsh.ndjson"),
		map[string]any{"type": "tool_call", "callId": "c1", "tool": "read", "input": map[string]any{"path": "x"}},
		map[string]any{"type": "tool_result", "callId": "c1", "status": "error", "error": map[string]any{"code": "ENOENT", "message": "missing"}},
		map[string]any{"type": "tool_call", "callId": "c2", "tool": "read", "input": map[string]any{"path": "y"}},
		map[string]any{"type": "tool_result", "callId": "c2", "status": "completed", "result": ""},
	)
	out := filepath.Join(tmp, "out")
	_, events := mustNormalize(t, Options{Product: "dsh", Source: src, OutDir: out})
	results := eventsOf(events, "tool_result")
	if len(results) != 2 {
		t.Fatalf("tool_result count = %d, want 2", len(results))
	}
	if boolField(t, results[0], "ok") || results[0]["output"] != "missing" {
		t.Fatalf("error-only tool_result = %v", results[0])
	}
	if !boolField(t, results[1], "ok") || results[1]["output"] != "" {
		t.Fatalf("empty completed tool_result = %v", results[1])
	}
}
