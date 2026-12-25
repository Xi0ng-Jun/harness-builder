package trace

import "strings"

// DSH writes two related shapes:
//
//   - headless --json stdout: {"type":"session"|"status"|"thinking"|"tool_call"|
//     "tool_result"|"final", ...} (dsh.ndjson / *.ndjson)
//   - session event logs: {"type":"turn/start"|"user/message"|"assistant/message"|
//     "tool/call"|"tool/result"|"step/end"|"turn/end", "seq":..., "time":<ms>,
//     "data":{...}} (session.v4.jsonl; often zstd-compressed in DSH_HOME)
//
// Compressed session logs are copied as raw files but not decompressed, since
// this package has no external dependencies. If only compressed files exist,
// Normalize returns a raw-only trace.
func parseDSH(b *builder, files []rawFile) {
	var stream, session []rawFile
	for _, f := range files {
		switch dshFileKind(f.path) {
		case "stream":
			stream = append(stream, f)
		case "session":
			session = append(session, f)
		}
	}
	selected := session
	if len(stream) > 0 {
		selected = stream
	}
	for _, f := range selected {
		if dshFileKind(f.path) == "stream" {
			parseDSHStream(b, f.path)
		} else {
			parseDSHSession(b, f.path)
		}
	}
}

func dshFileKind(path string) string {
	if isCompressed(path) {
		return ""
	}
	kind := ""
	readJSONObjects(path, func(obj map[string]any) bool {
		t := getString(obj, "type")
		switch t {
		case "status", "tool_call", "tool_result", "thinking", "text", "final":
			kind = "stream"
			return false
		case "session":
			if _, hasVersion := obj["version"]; hasVersion {
				kind = "session"
				return false
			}
			if getString(obj, "sessionId") != "" || getString(obj, "cwd") != "" {
				kind = "stream"
				return false
			}
		}
		if strings.Contains(t, "/") {
			kind = "session"
			return false
		}
		return true
	})
	return kind
}

func parseDSHStream(b *builder, path string) {
	readJSONObjects(path, func(obj map[string]any) bool {
		t := timeString(firstValue(obj, "time", "timestamp", "t"))
		b.noteTime(t)
		switch getString(obj, "type") {
		case "status":
			phase := getString(obj, "phase")
			if phase == "turn_end" {
				// Final status is carried by the final event; nothing to emit.
				return true
			}
			if usage := getMap(obj, "usage"); usage != nil {
				in, _ := asInt64(firstValue(usage, "inputTokens", "input_tokens", "prompt_tokens"))
				out, _ := asInt64(firstValue(usage, "outputTokens", "output_tokens", "completion_tokens"))
				b.addUsage(in, out, t)
			}
		case "thinking":
			if text := getString(obj, "text", "content"); text != "" {
				b.addMessage("assistant", text, t)
			}
		case "text", "assistant", "message":
			role := getString(obj, "role")
			if role == "" {
				role = "assistant"
			}
			text := getString(obj, "text", "content")
			if text == "" {
				text = extractText(obj["message"])
			}
			b.addMessage(role, text, t)
		case "tool_call":
			id := getString(obj, "callId", "call_id", "toolCallId", "id")
			name := getString(obj, "tool", "name")
			b.addToolCall(id, name, parseArgs(firstValue(obj, "input", "arguments", "args")), t)
		case "tool_result":
			id := getString(obj, "callId", "call_id", "toolCallId", "id")
			status := strings.ToLower(getString(obj, "status"))
			ok := status == "" || status == "completed" || status == "ok" || status == "success"
			if status == "error" || status == "failed" || status == "cancelled" || status == "canceled" {
				ok = false
			}
			if errVal, exists := obj["error"]; exists && errVal != nil {
				if s, isStr := errVal.(string); !isStr || s != "" {
					ok = false
				}
			}
			output := extractToolOutput(obj["result"])
			if output == "" {
				output = extractToolOutput(firstValue(obj, "error", "output"))
			}
			b.addToolResult(id, ok, output, t)
		case "final":
			if text := getString(obj, "text"); text != "" {
				b.addMessage("assistant", text, t)
			}
		case "result", "score":
			if score, ok := asFloat64(obj["score"]); ok {
				b.addScore(score, t)
			}
		}
		return true
	})
}

func parseDSHSession(b *builder, path string) {
	readJSONObjects(path, func(obj map[string]any) bool {
		data := getMap(obj, "data")
		if data == nil {
			data = map[string]any{}
		}
		t := timeString(firstValue(obj, "time", "timestamp", "t"))
		if t == "" {
			t = timeString(firstValue(data, "time", "timestamp", "t"))
		}
		b.noteTime(t)
		switch getString(obj, "type") {
		case "user/message":
			content := firstValue(data, "content", "message")
			if msg := getMap(data, "message"); msg != nil {
				content = firstValue(msg, "content", "text")
			}
			if text := extractText(content); text != "" {
				b.addMessage("user", text, t)
			}
		case "assistant/message":
			dshAssistantMessage(b, data, t)
		case "tool/call":
			id := getString(data, "callId", "call_id", "toolCallId", "id")
			name := getString(data, "name", "tool")
			b.addToolCall(id, name, parseArgs(firstValue(data, "arguments", "input", "args")), t)
		case "tool/result":
			id := getString(data, "toolCallId", "callId", "call_id", "id")
			msg := getMap(data, "message")
			if id == "" && msg != nil {
				id = getString(msg, "toolCallId", "callId", "call_id")
			}
			ok := true
			if isErr, present := getBool(data, "isError", "is_error"); present {
				ok = !isErr
			}
			if msg != nil {
				if isErr, present := getBool(msg, "isError", "is_error"); present {
					ok = !isErr
				}
			}
			if status := strings.ToLower(getString(data, "status")); status == "error" || status == "failed" {
				ok = false
			}
			if errVal, exists := data["error"]; exists && errVal != nil {
				if s, isStr := errVal.(string); !isStr || s != "" {
					ok = false
				}
			}
			output := extractToolOutput(data["result"])
			if output == "" && msg != nil {
				output = extractToolOutput(firstValue(msg, "content", "output", "result"))
			}
			if output == "" {
				output = extractToolOutput(firstValue(data, "error", "output"))
			}
			b.addToolResult(id, ok, output, t)
		case "result", "score":
			if score, ok := asFloat64(firstValue(obj, "score", "value")); ok {
				b.addScore(score, t)
			}
		}
		return true
	})
}

func dshAssistantMessage(b *builder, data map[string]any, t string) {
	msg := getMap(data, "message")
	if msg == nil {
		msg = map[string]any{"content": firstValue(data, "content", "text")}
	}
	type call struct {
		id, name string
		args     map[string]any
	}
	var texts, thinkings []string
	var calls []call
	content, exists := msg["content"]
	if exists {
		switch c := content.(type) {
		case string:
			if c != "" {
				texts = append(texts, c)
			}
		case []any:
			for _, item := range c {
				blk, ok := item.(map[string]any)
				if !ok {
					continue
				}
				switch strings.ToLower(getString(blk, "type")) {
				case "text", "input_text", "output_text":
					if txt := extractText(blk); txt != "" {
						texts = append(texts, txt)
					}
				case "thinking", "reasoning":
					if txt := extractText(blk); strings.TrimSpace(txt) != "" {
						thinkings = append(thinkings, txt)
					}
				case "tool-call", "tool_call", "tool_use":
					id := getString(blk, "id", "callId", "call_id")
					name := getString(blk, "name", "tool")
					calls = append(calls, call{id: id, name: name, args: parseArgs(firstValue(blk, "arguments", "input", "args"))})
				}
			}
		}
	}
	if txt := getString(msg, "text"); txt != "" && len(texts) == 0 {
		texts = append(texts, txt)
	}
	if len(texts) > 0 {
		b.addMessage("assistant", strings.Join(texts, "\n"), t)
	} else if len(thinkings) > 0 && len(calls) == 0 {
		b.addMessage("assistant", strings.Join(thinkings, "\n"), t)
	}
	for _, c := range calls {
		b.addToolCall(c.id, c.name, c.args, t)
	}
	if usage := getMap(data, "usage"); usage != nil {
		in, _ := asInt64(firstValue(usage, "inputTokens", "input_tokens", "prompt_tokens"))
		out, _ := asInt64(firstValue(usage, "outputTokens", "output_tokens", "completion_tokens"))
		b.addUsage(in, out, t)
	}
}
