package trace

import (
	"encoding/json"
	"strings"
)

// Codex produces two JSONL shapes:
//
//   - codex exec --json stdout: {"type":"thread.started"|"turn.started"|
//     "item.started"|"item.updated"|"item.completed"|"turn.completed"|
//     "turn.failed"|"error", ...}. Items have lowercase types such as
//     agent_message, reasoning, command_execution, file_change, mcp_tool_call.
//   - rollout session logs under CODEX_HOME/sessions/YYYY/MM/DD/rollout-*.jsonl
//     and archived_sessions/: {"timestamp":..., "type":"session_meta"|
//     "response_item"|"event_msg"|"turn_context"|"token_usage_record", ...}.
//     The modern representation records items through event_msg
//     item_completed (payload.item with capitalized types CommandExecution,
//     AgentMessage, UserMessage, FileChange, McpToolCall) and token_count
//     (payload.info.last_token_usage). Older/response_item records mirror the
//     same items as function_call/custom_tool_call/message; when item_completed
//     is present it is preferred so tool calls are not emitted twice.
func parseCodex(b *builder, files []rawFile) {
	var execFiles, rolloutFiles []rawFile
	for _, f := range files {
		switch codexFileKind(f.path) {
		case "exec":
			execFiles = append(execFiles, f)
		case "rollout":
			rolloutFiles = append(rolloutFiles, f)
		}
	}
	selected := rolloutFiles
	if len(execFiles) > 0 {
		selected = execFiles
	}
	for _, f := range selected {
		if codexFileKind(f.path) == "exec" {
			parseCodexExec(b, f.path)
		} else {
			parseCodexRollout(b, f.path)
		}
	}
}

func codexFileKind(path string) string {
	if isCompressed(path) {
		return ""
	}
	kind := ""
	readJSONObjects(path, func(obj map[string]any) bool {
		switch getString(obj, "type") {
		case "session_meta", "event_msg", "response_item", "turn_context", "world_state", "token_usage_record", "compacted":
			kind = "rollout"
			return false
		case "thread.started", "turn.started", "item.started", "item.updated", "item.completed", "turn.completed", "turn.failed":
			kind = "exec"
			return false
		}
		return true
	})
	return kind
}

// ---------------------------------------------------------------------------
// codex exec --json stream

func parseCodexExec(b *builder, path string) {
	readJSONObjects(path, func(obj map[string]any) bool {
		t := timeString(firstValue(obj, "timestamp", "time", "t"))
		b.noteTime(t)
		switch getString(obj, "type") {
		case "item.started", "item.updated", "item.completed":
			item := getMap(obj, "item")
			if item == nil {
				return true
			}
			codexExecItem(b, getString(obj, "type"), item, t)
		case "turn.completed":
			if usage := getMap(obj, "usage"); usage != nil {
				in, _ := asInt64(firstValue(usage, "input_tokens", "inputTokens", "prompt_tokens"))
				out, _ := asInt64(firstValue(usage, "output_tokens", "outputTokens", "completion_tokens"))
				b.addUsage(in, out, t)
			}
		}
		return true
	})
}

func codexExecItem(b *builder, phase string, item map[string]any, t string) {
	typ := strings.ToLower(getString(item, "type"))
	id := getString(item, "id", "item_id", "call_id")
	if phase == "item.updated" {
		return
	}
	if phase == "item.started" {
		// Only begin items that represent a tool call; completed messages and
		// reasoning are emitted once the item is complete.
		if codexToolName(item, typ) != "" {
			if id == "" {
				id = b.nextCallID()
			}
			b.addToolCall(id, codexToolName(item, typ), codexToolArgs(item, typ), t)
		}
		return
	}
	switch typ {
	case "agent_message", "assistant_message":
		if text := codexItemText(item); text != "" {
			b.addMessage("assistant", text, t)
		}
	case "user_message":
		if text := codexItemText(item); text != "" {
			b.addMessage("user", text, t)
		}
	case "reasoning":
		// Reasoning is not part of the minimal event vocabulary.
	case "command_execution", "command", "shell", "local_shell_call":
		if id == "" {
			id = b.nextCallID()
		}
		b.addToolCall(id, "command_execution", codexToolArgs(item, typ), t)
		b.addToolResult(id, codexItemOK(item), codexCommandOutput(item), t)
	default:
		name := codexToolName(item, typ)
		if name == "" {
			return
		}
		if id == "" {
			id = b.nextCallID()
		}
		b.addToolCall(id, name, codexToolArgs(item, typ), t)
		b.addToolResult(id, codexItemOK(item), codexItemOutput(item), t)
	}
}

func codexToolName(item map[string]any, typ string) string {
	switch typ {
	case "agent_message", "assistant_message", "user_message", "reasoning":
		return ""
	case "command_execution", "command", "shell", "local_shell_call":
		return "command_execution"
	case "file_change":
		return "file_change"
	case "mcp_tool_call":
		if name := getString(item, "name", "tool"); name != "" {
			if server := getString(item, "server"); server != "" {
				return server + "." + name
			}
			return name
		}
		return "mcp_tool_call"
	}
	return getString(item, "name", "tool")
}

func codexToolArgs(item map[string]any, typ string) map[string]any {
	switch typ {
	case "command_execution", "command", "shell", "local_shell_call":
		args := map[string]any{}
		if cmd, ok := item["command"]; ok {
			args["command"] = commandValue(cmd)
		} else if action := getMap(item, "action"); action != nil {
			if cmd, ok := action["command"]; ok {
				args["command"] = commandValue(cmd)
			}
		}
		if cwd := getString(item, "cwd", "workdir"); cwd != "" {
			args["cwd"] = cwd
		}
		return args
	case "file_change":
		if changes, ok := item["changes"]; ok {
			return map[string]any{"changes": changes}
		}
		if patch := getString(item, "patch", "input"); patch != "" {
			return map[string]any{"patch": patch}
		}
		return map[string]any{}
	case "mcp_tool_call":
		args := parseArgs(firstValue(item, "arguments", "input", "args"))
		if server := getString(item, "server"); server != "" {
			if _, exists := args["server"]; !exists {
				args["server"] = server
			}
		}
		return args
	}
	return parseArgs(firstValue(item, "arguments", "input", "args", "command"))
}

func commandValue(v any) any {
	switch x := v.(type) {
	case string:
		return x
	case []any:
		parts := make([]string, 0, len(x))
		for _, item := range x {
			if s, ok := asString(item); ok {
				parts = append(parts, s)
			} else if m, ok := item.(map[string]any); ok {
				if s := getString(m, "command", "text"); s != "" {
					parts = append(parts, s)
				}
			}
		}
		return strings.Join(parts, " ")
	default:
		return x
	}
}

func codexItemText(item map[string]any) string {
	if text := getString(item, "text", "message"); text != "" {
		return text
	}
	if content, exists := item["content"]; exists {
		if text := extractText(content); text != "" {
			return text
		}
	}
	return ""
}

func codexCommandOutput(item map[string]any) string {
	if out := extractToolOutput(item["aggregated_output"]); out != "" {
		return out
	}
	var parts []string
	if out := extractToolOutput(item["stdout"]); out != "" {
		parts = append(parts, out)
	}
	if errOut := extractToolOutput(item["stderr"]); errOut != "" {
		parts = append(parts, errOut)
	}
	if len(parts) > 0 {
		return strings.Join(parts, "\n")
	}
	return extractToolOutput(firstValue(item, "output", "result"))
}

func codexItemOutput(item map[string]any) string {
	if out := extractToolOutput(firstValue(item, "result", "output", "aggregated_output", "content")); out != "" {
		return out
	}
	if errVal, exists := item["error"]; exists && errVal != nil {
		if out := extractToolOutput(errVal); out != "" {
			return out
		}
	}
	if changes, exists := item["changes"]; exists {
		return compactJSON(changes)
	}
	return ""
}

func codexItemOK(item map[string]any) bool {
	if isErr, present := getBool(item, "is_error", "isError"); present {
		return !isErr
	}
	if errVal, exists := item["error"]; exists && errVal != nil {
		if s, isStr := errVal.(string); !isStr || strings.TrimSpace(s) != "" {
			return false
		}
	}
	status := strings.ToLower(getString(item, "status"))
	switch status {
	case "failed", "error", "errored", "cancelled", "canceled", "aborted":
		return false
	}
	if exitRaw, exists := item["exit_code"]; exists && exitRaw != nil {
		if code, ok := asInt64(exitRaw); ok && code != 0 {
			return false
		}
	}
	return true
}

func compactJSON(v any) string {
	if v == nil {
		return ""
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}

// ---------------------------------------------------------------------------
// Codex rollout session logs

func parseCodexRollout(b *builder, path string) {
	hasItems := false
	hasTokenCount := false
	readJSONObjects(path, func(obj map[string]any) bool {
		if getString(obj, "type") == "event_msg" {
			payload := getMap(obj, "payload")
			if payload == nil {
				return true
			}
			switch getString(payload, "type") {
			case "item_completed":
				if getMap(payload, "item") != nil {
					hasItems = true
				}
			case "token_count":
				if getMap(payload, "info") != nil {
					hasTokenCount = true
				}
			}
		}
		return true
	})

	var prevTotalIn, prevTotalOut int64
	readJSONObjects(path, func(obj map[string]any) bool {
		t := timeString(firstValue(obj, "timestamp", "time", "t"))
		b.noteTime(t)
		switch getString(obj, "type") {
		case "event_msg":
			payload := getMap(obj, "payload")
			if payload == nil {
				return true
			}
			switch getString(payload, "type") {
			case "item_completed":
				item := getMap(payload, "item")
				if item != nil {
					codexRolloutItem(b, item, t)
				}
			case "token_count":
				info := getMap(payload, "info")
				if info == nil {
					return true
				}
				if usage := getMap(info, "last_token_usage"); usage != nil {
					codexUsage(b, usage, t)
				} else if total := getMap(info, "total_token_usage"); total != nil {
					// Older rollouts record only cumulative totals; emit the
					// delta since the previous token_count.
					in, _ := asInt64(firstValue(total, "input_tokens", "inputTokens", "prompt_tokens"))
					out, _ := asInt64(firstValue(total, "output_tokens", "outputTokens", "completion_tokens"))
					dIn, dOut := in-prevTotalIn, out-prevTotalOut
					if dIn < 0 {
						dIn = 0
					}
					if dOut < 0 {
						dOut = 0
					}
					prevTotalIn, prevTotalOut = in, out
					b.addUsage(dIn, dOut, t)
				}
			}
		case "token_usage_record":
			// Prefer event_msg token_count when both audit forms exist so a
			// response's tokens are not counted twice.
			if hasTokenCount {
				return true
			}
			payload := getMap(obj, "payload")
			if payload != nil {
				codexUsage(b, getMap(payload, "usage"), t)
			}
		case "response_item":
			if hasItems {
				return true
			}
			payload := getMap(obj, "payload")
			if payload != nil {
				codexResponseItem(b, payload, t)
			}
		}
		return true
	})
}

func codexUsage(b *builder, usage map[string]any, t string) {
	if usage == nil {
		return
	}
	in, _ := asInt64(firstValue(usage, "input_tokens", "inputTokens", "prompt_tokens"))
	out, _ := asInt64(firstValue(usage, "output_tokens", "outputTokens", "completion_tokens"))
	b.addUsage(in, out, t)
}

func codexRolloutItem(b *builder, item map[string]any, t string) {
	typ := strings.ToLower(getString(item, "type"))
	id := getString(item, "id", "item_id", "call_id")
	switch typ {
	case "commandexecution", "command_execution":
		if id == "" {
			id = b.nextCallID()
		}
		b.addToolCall(id, "command_execution", codexToolArgs(item, "command_execution"), t)
		b.addToolResult(id, codexItemOK(item), codexCommandOutput(item), t)
	case "agentmessage", "agent_message":
		if text := codexItemText(item); text != "" {
			b.addMessage("assistant", text, t)
		}
	case "usermessage", "user_message":
		if text := codexItemText(item); text != "" {
			b.addMessage("user", text, t)
		}
	case "reasoning":
		// Not part of the event vocabulary.
	case "filechange", "file_change":
		if id == "" {
			id = b.nextCallID()
		}
		b.addToolCall(id, "file_change", codexToolArgs(item, "file_change"), t)
		b.addToolResult(id, codexItemOK(item), codexItemOutput(item), t)
	case "mcptoolcall", "mcp_tool_call":
		if id == "" {
			id = b.nextCallID()
		}
		name := codexToolName(item, "mcp_tool_call")
		b.addToolCall(id, name, codexToolArgs(item, "mcp_tool_call"), t)
		b.addToolResult(id, codexItemOK(item), codexItemOutput(item), t)
	default:
		// Unknown but structured tool items (extension, web search, ...) are
		// projected only when they carry a recognizable tool name.
		name := codexToolName(item, typ)
		if name == "" || (!strings.Contains(typ, "_") && !strings.Contains(typ, "call") && !strings.Contains(typ, "change")) {
			return
		}
		if id == "" {
			id = b.nextCallID()
		}
		b.addToolCall(id, name, codexToolArgs(item, typ), t)
		b.addToolResult(id, codexItemOK(item), codexItemOutput(item), t)
	}
}

func codexResponseItem(b *builder, payload map[string]any, t string) {
	switch getString(payload, "type") {
	case "message":
		role := getString(payload, "role")
		if role != "user" && role != "assistant" {
			return
		}
		if text := extractText(payload["content"]); strings.TrimSpace(text) != "" {
			b.addMessage(role, text, t)
		}
	case "agent_message":
		if text := codexItemText(payload); text != "" {
			b.addMessage("assistant", text, t)
		}
	case "function_call", "custom_tool_call", "local_shell_call":
		id := getString(payload, "call_id", "id")
		if id == "" {
			id = b.nextCallID()
		}
		name := getString(payload, "name", "tool")
		if name == "" {
			if getString(payload, "type") == "local_shell_call" {
				name = "shell"
			} else {
				name = "tool"
			}
		}
		args := parseArgs(firstValue(payload, "arguments", "input", "action"))
		b.addToolCall(id, name, args, t)
	case "function_call_output", "custom_tool_call_output", "local_shell_call_output":
		id := getString(payload, "call_id", "id")
		b.addToolResult(id, true, extractToolOutput(firstValue(payload, "output", "result")), t)
	}
}
