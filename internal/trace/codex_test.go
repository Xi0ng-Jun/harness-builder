package trace

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestCodexExecAdapter(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeJSONL(t, filepath.Join(src, "codex.ndjson"),
		"garbage line",
		`{"type":"item.completed"}`,
		`{"type":"item.completed","item":"not-an-object"}`,
		map[string]any{"type": "thread.started", "thread_id": "th-1"},
		map[string]any{"type": "turn.started"},
		map[string]any{"type": "item.started", "item": map[string]any{
			"id": "item_0", "type": "command_execution", "command": "ls -la",
			"aggregated_output": "", "exit_code": nil, "status": "in_progress",
		}},
		map[string]any{"type": "item.updated", "item": map[string]any{
			"id": "item_0", "type": "command_execution", "command": "ls -la", "aggregated_output": "file", "status": "in_progress",
		}},
		map[string]any{"type": "item.completed", "item": map[string]any{
			"id": "item_0", "type": "command_execution", "command": "ls -la",
			"aggregated_output": "file.txt\n", "exit_code": 0, "status": "completed",
		}},
		map[string]any{"type": "item.completed", "item": map[string]any{
			"id": "item_1", "type": "agent_message", "text": "Listed files.",
		}},
		map[string]any{"type": "item.completed", "item": map[string]any{
			"id": "item_2", "type": "mcp_tool_call", "server": "mcp", "tool": "search",
			"arguments": map[string]any{"q": "foo"},
			"result":    map[string]any{"content": []any{map[string]any{"type": "text", "text": "found"}}},
			"error":     nil, "status": "completed",
		}},
		map[string]any{"type": "item.completed", "item": map[string]any{
			"id": "item_3", "type": "reasoning", "text": "internal reasoning",
		}},
		map[string]any{"type": "item.started", "item": map[string]any{
			"id": "item_4", "type": "command_execution", "command": "false",
			"aggregated_output": "", "exit_code": nil, "status": "in_progress",
		}},
		map[string]any{"type": "item.completed", "item": map[string]any{
			"id": "item_4", "type": "command_execution", "command": "false",
			"aggregated_output": "boom\n", "exit_code": 1, "status": "failed",
		}},
		map[string]any{"type": "item.completed", "item": map[string]any{
			"id": "item_5", "type": "file_change", "status": "completed",
			"changes": []any{map[string]any{"path": "a.txt", "kind": "update"}},
		}},
		map[string]any{"type": "turn.completed", "usage": map[string]any{
			"input_tokens": 500, "cached_input_tokens": 100, "output_tokens": 60,
		}},
	)
	// A rollout file in the same source must be ignored when exec stdout is
	// present, while still being copied raw.
	writeJSONL(t, filepath.Join(src, "sessions", "2026", "12", "25", "rollout-1.jsonl"),
		map[string]any{"timestamp": "2026-12-25T12:00:00Z", "type": "session_meta", "payload": map[string]any{"id": "th-1"}},
		map[string]any{"timestamp": "2026-12-25T12:00:01Z", "type": "event_msg", "payload": map[string]any{
			"type": "item_completed", "item": map[string]any{"id": "x", "type": "AgentMessage", "content": []any{map[string]any{"type": "Text", "text": "ROLLOUT SHOULD NOT BE USED"}}},
		}},
	)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "codex", Source: src, OutDir: out})
	if res.Format != "codex" || res.RawOnly {
		t.Fatalf("result = %+v", res)
	}
	wantKinds := []string{
		"run_start",
		"tool_call", "tool_result", "message", "tool_call", "tool_result",
		"tool_call", "tool_result", "tool_call", "tool_result", "usage",
		"run_end",
	}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	for _, ev := range events {
		if s, _ := ev["content"].(string); strings.Contains(s, "ROLLOUT SHOULD NOT BE USED") {
			t.Fatalf("rollout file content leaked into exec trace: %v", ev)
		}
	}
	calls := eventsOf(events, "tool_call")
	if len(calls) != 4 {
		t.Fatalf("tool_call count = %d, want 4", len(calls))
	}
	if calls[0]["id"] != "item_0" || calls[0]["name"] != "command_execution" || mapField(t, calls[0], "args")["command"] != "ls -la" {
		t.Fatalf("call[0] = %v", calls[0])
	}
	if calls[1]["id"] != "item_2" || calls[1]["name"] != "mcp.search" {
		t.Fatalf("call[1] = %v", calls[1])
	}
	mcpArgs := mapField(t, calls[1], "args")
	if mcpArgs["q"] != "foo" || mcpArgs["server"] != "mcp" {
		t.Fatalf("mcp args = %v", mcpArgs)
	}
	if calls[2]["id"] != "item_4" || mapField(t, calls[2], "args")["command"] != "false" {
		t.Fatalf("call[2] = %v", calls[2])
	}
	if calls[3]["id"] != "item_5" || calls[3]["name"] != "file_change" {
		t.Fatalf("call[3] = %v", calls[3])
	}
	if _, ok := mapField(t, calls[3], "args")["changes"]; !ok {
		t.Fatalf("file_change args missing changes: %v", calls[3])
	}

	results := eventsOf(events, "tool_result")
	if len(results) != 4 {
		t.Fatalf("tool_result count = %d, want 4", len(results))
	}
	if results[0]["id"] != "item_0" || !boolField(t, results[0], "ok") || results[0]["output"] != "file.txt\n" {
		t.Fatalf("result[0] = %v", results[0])
	}
	if results[1]["id"] != "item_2" || !boolField(t, results[1], "ok") || results[1]["output"] != "found" {
		t.Fatalf("result[1] = %v", results[1])
	}
	if results[2]["id"] != "item_4" || boolField(t, results[2], "ok") || results[2]["output"] != "boom\n" {
		t.Fatalf("result[2] = %v", results[2])
	}
	if results[3]["id"] != "item_5" || !boolField(t, results[3], "ok") {
		t.Fatalf("result[3] = %v", results[3])
	}
	var changes []map[string]any
	if err := json.Unmarshal([]byte(strField(t, results[3], "output")), &changes); err != nil {
		t.Fatalf("file_change output not JSON: %v", err)
	}
	if len(changes) != 1 || changes[0]["path"] != "a.txt" || changes[0]["kind"] != "update" {
		t.Fatalf("file_change output = %v", changes)
	}

	msgs := eventsOf(events, "message")
	if len(msgs) != 1 || msgs[0]["role"] != "assistant" || msgs[0]["content"] != "Listed files." {
		t.Fatalf("messages = %v", msgs)
	}
	usage := eventsOf(events, "usage")[0]
	if intField(t, usage, "tokens_in") != 500 || intField(t, usage, "tokens_out") != 60 {
		t.Fatalf("usage = %v", usage)
	}
	if res.RawFiles != 2 {
		t.Fatalf("RawFiles = %d, want 2", res.RawFiles)
	}
}

func TestCodexRolloutAdapter(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeJSONL(t, filepath.Join(src, "sessions", "2026", "12", "25", "rollout-abc.jsonl"),
		map[string]any{"timestamp": "2026-12-25T12:00:00.000Z", "type": "session_meta", "payload": map[string]any{"id": "th-1", "cwd": "/workspace"}},
		map[string]any{"timestamp": "2026-12-25T12:00:00.500Z", "type": "event_msg", "payload": map[string]any{"type": "task_started", "turn_id": "turn-1"}},
		map[string]any{"timestamp": "2026-12-25T12:00:01.000Z", "type": "event_msg", "payload": map[string]any{
			"type": "item_completed",
			"item": map[string]any{"id": "item_u", "type": "UserMessage", "content": []any{map[string]any{"type": "text", "text": "Inspect the repo"}}},
		}},
		map[string]any{"timestamp": "2026-12-25T12:00:02.000Z", "type": "event_msg", "payload": map[string]any{
			"type": "item_completed",
			"item": map[string]any{
				"id": "item_c1", "type": "CommandExecution",
				"command": []any{"/bin/bash", "-lc", "ls -la"}, "cwd": "/workspace",
				"status": "completed", "exit_code": 0, "aggregated_output": "file.txt\n",
				"stdout": "", "stderr": "", "duration": 0.02,
			},
		}},
		map[string]any{"timestamp": "2026-12-25T12:00:03.000Z", "type": "event_msg", "payload": map[string]any{
			"type": "item_completed",
			"item": map[string]any{"id": "item_a", "type": "AgentMessage", "content": []any{map[string]any{"type": "Text", "text": "Looks good."}}, "phase": "final_answer"},
		}},
		// Response-item mirrors of the same items must not be emitted twice.
		map[string]any{"timestamp": "2026-12-25T12:00:03.500Z", "type": "response_item", "payload": map[string]any{
			"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "DUPLICATE MESSAGE"}},
		}},
		map[string]any{"timestamp": "2026-12-25T12:00:03.600Z", "type": "response_item", "payload": map[string]any{
			"type": "function_call", "call_id": "item_c1", "name": "shell", "arguments": `{"command":"ls -la"}`,
		}},
		map[string]any{"timestamp": "2026-12-25T12:00:03.700Z", "type": "response_item", "payload": map[string]any{
			"type": "function_call_output", "call_id": "item_c1", "output": "duplicate output",
		}},
		map[string]any{"timestamp": "2026-12-25T12:00:04.000Z", "type": "event_msg", "payload": map[string]any{
			"type": "token_count",
			"info": map[string]any{
				"total_token_usage": map[string]any{"input_tokens": 900, "cached_input_tokens": 0, "output_tokens": 100, "total_tokens": 1000},
				"last_token_usage":  map[string]any{"input_tokens": 300, "cached_input_tokens": 0, "output_tokens": 40, "total_tokens": 340},
			},
		}},
		// Audit usage record duplicates token_count; it must not be counted.
		map[string]any{"timestamp": "2026-12-25T12:00:04.500Z", "type": "token_usage_record", "payload": map[string]any{
			"usage": map[string]any{"input_tokens": 300, "output_tokens": 40, "total_tokens": 340},
		}},
		map[string]any{"timestamp": "2026-12-25T12:00:05.000Z", "type": "event_msg", "payload": map[string]any{"type": "task_complete", "last_agent_message": "Looks good."}},
	)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "codex", Source: src, OutDir: out})
	if res.Format != "codex" || res.RawOnly || res.RawFiles != 1 {
		t.Fatalf("result = %+v", res)
	}
	wantKinds := []string{"run_start", "message", "tool_call", "tool_result", "message", "usage", "run_end"}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	if got := strField(t, events[0], "time"); got != "2026-12-25T12:00:00.000Z" {
		t.Fatalf("run_start time = %q", got)
	}
	if got := strField(t, events[len(events)-1], "time"); got != "2026-12-25T12:00:05.000Z" {
		t.Fatalf("run_end time = %q", got)
	}
	for _, ev := range events {
		if s, _ := ev["content"].(string); strings.Contains(s, "DUPLICATE") {
			t.Fatalf("response_item duplicate leaked: %v", ev)
		}
	}
	msgs := eventsOf(events, "message")
	if len(msgs) != 2 {
		t.Fatalf("message count = %d, want 2", len(msgs))
	}
	if msgs[0]["role"] != "user" || msgs[0]["content"] != "Inspect the repo" {
		t.Fatalf("user message = %v", msgs[0])
	}
	if msgs[1]["role"] != "assistant" || msgs[1]["content"] != "Looks good." {
		t.Fatalf("assistant message = %v", msgs[1])
	}
	call := eventsOf(events, "tool_call")[0]
	if call["id"] != "item_c1" || call["name"] != "command_execution" {
		t.Fatalf("tool_call = %v", call)
	}
	args := mapField(t, call, "args")
	if args["command"] != "/bin/bash -lc ls -la" || args["cwd"] != "/workspace" {
		t.Fatalf("tool_call args = %v", args)
	}
	result := eventsOf(events, "tool_result")[0]
	if result["id"] != "item_c1" || !boolField(t, result, "ok") || result["output"] != "file.txt\n" {
		t.Fatalf("tool_result = %v", result)
	}
	usages := eventsOf(events, "usage")
	if len(usages) != 1 {
		t.Fatalf("usage count = %d, want 1 (token_count preferred over token_usage_record)", len(usages))
	}
	if intField(t, usages[0], "tokens_in") != 300 || intField(t, usages[0], "tokens_out") != 40 {
		t.Fatalf("usage = %v", usages[0])
	}
}

func TestCodexRolloutResponseItemFallback(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeJSONL(t, filepath.Join(src, "rollout-fallback.jsonl"),
		map[string]any{"timestamp": "2026-12-25T13:00:00Z", "type": "session_meta", "payload": map[string]any{"id": "th-2"}},
		map[string]any{"timestamp": "2026-12-25T13:00:01Z", "type": "response_item", "payload": map[string]any{
			"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": "Do it"}},
		}},
		map[string]any{"timestamp": "2026-12-25T13:00:02Z", "type": "response_item", "payload": map[string]any{
			"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Sure"}},
		}},
		map[string]any{"timestamp": "2026-12-25T13:00:03Z", "type": "response_item", "payload": map[string]any{
			"type": "function_call", "call_id": "call_1", "name": "shell", "arguments": `{"command":"ls"}`,
		}},
		map[string]any{"timestamp": "2026-12-25T13:00:04Z", "type": "response_item", "payload": map[string]any{
			"type": "function_call_output", "call_id": "call_1", "output": "ok\n",
		}},
		map[string]any{"timestamp": "2026-12-25T13:00:05Z", "type": "response_item", "payload": map[string]any{
			"type": "custom_tool_call", "call_id": "call_2", "name": "apply_patch", "input": "*** Begin Patch\n*** End Patch",
		}},
		map[string]any{"timestamp": "2026-12-25T13:00:06Z", "type": "response_item", "payload": map[string]any{
			"type": "custom_tool_call_output", "call_id": "call_2", "output": []any{map[string]any{"type": "input_text", "text": "Applied"}},
		}},
		map[string]any{"timestamp": "2026-12-25T13:00:07Z", "type": "response_item", "payload": map[string]any{
			"type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "reasoning"}},
		}},
		map[string]any{"timestamp": "2026-12-25T13:00:08Z", "type": "event_msg", "payload": map[string]any{
			"type": "token_count", "info": map[string]any{
				"last_token_usage": map[string]any{"input_tokens": 10, "output_tokens": 5, "total_tokens": 15},
			},
		}},
	)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "codex", Source: src, OutDir: out})
	if res.Format != "codex" || res.RawOnly || res.RawFiles != 1 {
		t.Fatalf("result = %+v", res)
	}
	wantKinds := []string{
		"run_start",
		"message", "message",
		"tool_call", "tool_result",
		"tool_call", "tool_result",
		"usage",
		"run_end",
	}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	msgs := eventsOf(events, "message")
	if msgs[0]["role"] != "user" || msgs[0]["content"] != "Do it" {
		t.Fatalf("user message = %v", msgs[0])
	}
	if msgs[1]["role"] != "assistant" || msgs[1]["content"] != "Sure" {
		t.Fatalf("assistant message = %v", msgs[1])
	}
	calls := eventsOf(events, "tool_call")
	if len(calls) != 2 {
		t.Fatalf("tool_call count = %d, want 2", len(calls))
	}
	if calls[0]["id"] != "call_1" || calls[0]["name"] != "shell" || mapField(t, calls[0], "args")["command"] != "ls" {
		t.Fatalf("call[0] = %v", calls[0])
	}
	if calls[1]["id"] != "call_2" || calls[1]["name"] != "apply_patch" || mapField(t, calls[1], "args")["input"] != "*** Begin Patch\n*** End Patch" {
		t.Fatalf("call[1] = %v", calls[1])
	}
	results := eventsOf(events, "tool_result")
	if results[0]["id"] != "call_1" || !boolField(t, results[0], "ok") || results[0]["output"] != "ok\n" {
		t.Fatalf("result[0] = %v", results[0])
	}
	if results[1]["id"] != "call_2" || !boolField(t, results[1], "ok") || results[1]["output"] != "Applied" {
		t.Fatalf("result[1] = %v", results[1])
	}
	usage := eventsOf(events, "usage")[0]
	if intField(t, usage, "tokens_in") != 10 || intField(t, usage, "tokens_out") != 5 {
		t.Fatalf("usage = %v", usage)
	}
}

func TestCodexRolloutCumulativeTokenDelta(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	tc := func(ts string, in, out int) map[string]any {
		return map[string]any{"timestamp": ts, "type": "event_msg", "payload": map[string]any{
			"type": "token_count",
			"info": map[string]any{"total_token_usage": map[string]any{"input_tokens": in, "output_tokens": out}},
		}}
	}
	writeJSONL(t, filepath.Join(src, "rollout-total.jsonl"),
		map[string]any{"timestamp": "2026-12-25T14:00:00Z", "type": "session_meta", "payload": map[string]any{"id": "th-3"}},
		map[string]any{"timestamp": "2026-12-25T14:00:01Z", "type": "event_msg", "payload": map[string]any{
			"type": "item_completed",
			"item": map[string]any{"id": "item_0", "type": "AgentMessage", "content": []any{map[string]any{"type": "Text", "text": "hello"}}},
		}},
		tc("2026-12-25T14:00:02Z", 100, 10),
		// token_usage_record and token_count both present: only token_count wins.
		map[string]any{"timestamp": "2026-12-25T14:00:02.500Z", "type": "token_usage_record", "payload": map[string]any{
			"usage": map[string]any{"input_tokens": 100, "output_tokens": 10},
		}},
		tc("2026-12-25T14:00:03Z", 150, 20),
	)
	out := filepath.Join(tmp, "out")
	_, events := mustNormalize(t, Options{Product: "codex", Source: src, OutDir: out})
	wantKinds := []string{"run_start", "message", "usage", "usage", "run_end"}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	usages := eventsOf(events, "usage")
	if intField(t, usages[0], "tokens_in") != 100 || intField(t, usages[0], "tokens_out") != 10 {
		t.Fatalf("usage[0] = %v", usages[0])
	}
	if intField(t, usages[1], "tokens_in") != 50 || intField(t, usages[1], "tokens_out") != 10 {
		t.Fatalf("usage[1] = %v", usages[1])
	}
}

func TestCodexFileKind(t *testing.T) {
	tmp := t.TempDir()
	exec := filepath.Join(tmp, "exec.ndjson")
	writeJSONL(t, exec, map[string]any{"type": "thread.started"}, map[string]any{"type": "item.completed", "item": map[string]any{"type": "agent_message", "text": "x"}})
	if got := codexFileKind(exec); got != "exec" {
		t.Fatalf("codexFileKind(exec) = %q", got)
	}
	rollout := filepath.Join(tmp, "rollout.jsonl")
	writeJSONL(t, rollout, map[string]any{"type": "session_meta"}, map[string]any{"type": "event_msg", "payload": map[string]any{"type": "task_started"}})
	if got := codexFileKind(rollout); got != "rollout" {
		t.Fatalf("codexFileKind(rollout) = %q", got)
	}
	none := filepath.Join(tmp, "other.jsonl")
	writeJSONL(t, none, map[string]any{"hello": "world"})
	if got := codexFileKind(none); got != "" {
		t.Fatalf("codexFileKind(other) = %q", got)
	}
	if got := codexFileKind(filepath.Join(tmp, "x.jsonl.zst")); got != "" {
		t.Fatalf("codexFileKind(compressed) = %q", got)
	}
}
