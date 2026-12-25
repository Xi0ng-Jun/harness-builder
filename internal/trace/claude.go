package trace

import "strings"

// runAdapter dispatches a product format to its parser. It reports whether
// the product adapter was recognized (not whether it produced events).
func runAdapter(format string, b *builder, files []rawFile) bool {
	switch format {
	case "claude-code":
		parseClaude(b, files)
		return true
	case "codex":
		parseCodex(b, files)
		return true
	case "dsh":
		parseDSH(b, files)
		return true
	case "portable":
		parsePortable(b, files)
		return true
	default:
		return false
	}
}

func isCompressed(path string) bool {
	lower := strings.ToLower(path)
	return strings.HasSuffix(lower, ".zst") || strings.HasSuffix(lower, ".zstd")
}

// claudeFileKind classifies a native Claude Code stream-json file versus a
// project session file. Both use type=assistant/user with a message object;
// stream-json additionally has system/init and result entries.
func claudeFileKind(path string) string {
	if isCompressed(path) {
		return ""
	}
	kind := ""
	readJSONObjects(path, func(obj map[string]any) bool {
		switch getString(obj, "type") {
		case "result":
			kind = "stream"
			return false
		case "system":
			if getString(obj, "subtype") == "init" {
				kind = "stream"
				return false
			}
		case "assistant", "user":
			if _, ok := obj["message"].(map[string]any); ok {
				if kind == "" {
					kind = "session"
				}
			}
		case "summary":
			if kind == "" {
				kind = "session"
			}
		}
		return true
	})
	return kind
}

func parseClaude(b *builder, files []rawFile) {
	var stream, session []rawFile
	for _, f := range files {
		switch claudeFileKind(f.path) {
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
		parseClaudeFile(b, f.path)
	}
}

func parseClaudeFile(b *builder, path string) {
	usageSeen := false
	readJSONObjects(path, func(obj map[string]any) bool {
		t := timeString(firstValue(obj, "timestamp", "time", "t"))
		b.noteTime(t)
		switch getString(obj, "type") {
		case "assistant":
			msg := getMap(obj, "message")
			if msg == nil {
				msg = obj
			}
			if claudeAssistant(b, msg, t) {
				usageSeen = true
			}
		case "user":
			msg := getMap(obj, "message")
			if msg == nil {
				msg = obj
			}
			claudeUser(b, msg, t)
		case "result":
			if !usageSeen {
				if usage := getMap(obj, "usage"); usage != nil {
					in, _ := asInt64(firstValue(usage, "input_tokens", "inputTokens", "prompt_tokens"))
					out, _ := asInt64(firstValue(usage, "output_tokens", "outputTokens", "completion_tokens"))
					if in != 0 || out != 0 {
						b.addUsage(in, out, t)
						usageSeen = true
					}
				}
			}
			if score, ok := asFloat64(obj["score"]); ok {
				b.addScore(score, t)
			}
		}
		return true
	})
}

// claudeAssistant emits message and tool_call events from one assistant
// message. It reports whether a usage event was emitted.
func claudeAssistant(b *builder, msg map[string]any, t string) bool {
	type call struct {
		id, name string
		args     map[string]any
	}
	var texts []string
	var calls []call
	if content, ok := msg["content"]; ok {
		switch c := content.(type) {
		case string:
			texts = append(texts, c)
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
				case "thinking", "redacted_thinking":
					// Reasoning is not part of the minimal event vocabulary.
				case "tool_use", "tool-call", "tool_call":
					id := getString(blk, "id", "tool_use_id", "call_id")
					name := getString(blk, "name", "tool")
					rawArgs := firstValue(blk, "input", "arguments", "args")
					calls = append(calls, call{id: id, name: name, args: parseArgs(rawArgs)})
				}
			}
		}
	}
	if txt := getString(msg, "text"); txt != "" && len(texts) == 0 {
		texts = append(texts, txt)
	}
	if len(texts) > 0 {
		b.addMessage("assistant", strings.Join(texts, "\n"), t)
	}
	for _, c := range calls {
		b.addToolCall(c.id, c.name, c.args, t)
	}

	usageEmitted := false
	if usage := getMap(msg, "usage"); usage != nil {
		in, _ := asInt64(firstValue(usage, "input_tokens", "inputTokens", "prompt_tokens"))
		out, _ := asInt64(firstValue(usage, "output_tokens", "outputTokens", "completion_tokens"))
		if in != 0 || out != 0 {
			b.addUsage(in, out, t)
			usageEmitted = true
		}
	}
	return usageEmitted
}

func claudeUser(b *builder, msg map[string]any, t string) {
	var texts []string
	content, exists := msg["content"]
	if !exists {
		if txt := getString(msg, "text"); txt != "" {
			b.addMessage("user", txt, t)
		}
		return
	}
	switch c := content.(type) {
	case string:
		b.addMessage("user", c, t)
	case []any:
		for _, item := range c {
			blk, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch strings.ToLower(getString(blk, "type")) {
			case "tool_result", "tool-result":
				id := getString(blk, "tool_use_id", "tool_call_id", "call_id", "id")
				success := true
				if isErr, present := getBool(blk, "is_error", "isError"); present {
					success = !isErr
				}
				output := extractToolOutput(blk["content"])
				if output == "" {
					output = extractToolOutput(blk["output"])
				}
				b.addToolResult(id, success, output, t)
			case "text", "input_text", "output_text":
				if txt := extractText(blk); txt != "" {
					texts = append(texts, txt)
				}
			case "image":
				texts = append(texts, "[image]")
			}
		}
	}
	if len(texts) > 0 {
		b.addMessage("user", strings.Join(texts, "\n"), t)
	}
}

func firstValue(obj map[string]any, keys ...string) any {
	for _, k := range keys {
		if v, ok := obj[k]; ok && v != nil {
			return v
		}
	}
	return nil
}
