package trace

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The portable product is HB's built-in runtime. It writes no product-native
// chat transcript: it talks to the model directly over HTTP and exposes its
// actions through the operations server. The observable session records are
//
//   - the session ledger (ledger.jsonl): records with {"kind":..., "seq":...,
//     "time":..., "data":{...}} where portable operations appear as kind
//     "op_request" (data: id, op, args) / "op_done" (data: id, op, ok, error)
//     and optionally "op_refused" (data: id, error).
//   - the operations-server directory protocol: ops/requests/<id>.json
//     ({"op":..., "args":{...}}) and ops/responses/<id>.json ({"id":...,
//     "op":..., "ok":..., "result":{...}, "error":...}). The server unlinks
//     request files after claiming them, so a retained directory may contain
//     responses only.
//
// These are projected to tool_call/tool_result events (the operation name is
// the tool name). When a portable source contains neither ledger operations
// nor ops requests/responses, parsePortable emits nothing and Normalize falls
// back to a raw-only trace instead of inventing events.
func parsePortable(b *builder, files []rawFile) {
	var ledger, requests, responses []rawFile
	for _, f := range files {
		rel := "/" + strings.ToLower(filepath.ToSlash(f.rel)) + "/"
		switch {
		case strings.Contains(rel, "/ops/requests/"):
			requests = append(requests, f)
		case strings.Contains(rel, "/ops/responses/"):
			responses = append(responses, f)
		case portableLedgerFile(f):
			ledger = append(ledger, f)
		}
	}
	sort.Slice(ledger, func(i, j int) bool { return ledger[i].rel < ledger[j].rel })
	byID, respList := loadPortableResponses(responses)
	for _, f := range ledger {
		parsePortableLedger(b, f.path, byID)
	}
	parsePortableOps(b, requests, byID, respList)
}

func portableLedgerFile(f rawFile) bool {
	if isCompressed(f.path) {
		return false
	}
	base := strings.ToLower(f.base)
	if base == "ledger.jsonl" || strings.HasSuffix(base, "-ledger.jsonl") || strings.HasSuffix(base, ".ledger.jsonl") {
		return true
	}
	if !strings.HasSuffix(base, ".jsonl") && !strings.HasSuffix(base, ".ndjson") {
		return false
	}
	found := false
	readJSONObjects(f.path, func(obj map[string]any) bool {
		if _, ok := obj["kind"].(string); !ok {
			return false
		}
		if _, ok := obj["data"].(map[string]any); !ok {
			return false
		}
		if _, ok := obj["seq"]; !ok {
			return false
		}
		found = true
		return false
	})
	return found
}

func parsePortableLedger(b *builder, path string, responses map[string]portableOpResponse) {
	readJSONObjects(path, func(obj map[string]any) bool {
		t := timeString(firstValue(obj, "time", "timestamp", "t"))
		data := getMap(obj, "data")
		if data == nil {
			data = obj
		}
		if t == "" {
			t = timeString(firstValue(data, "time", "timestamp", "t"))
		}
		// Track the ledger timeline even for lifecycle records that are not
		// projected to events.
		b.noteTime(t)
		switch getString(obj, "kind") {
		case "op_request":
			id := getString(data, "id", "request_id")
			name := getString(data, "op", "name", "tool")
			b.addToolCall(id, name, parseArgs(firstValue(data, "args", "arguments", "input")), t)
		case "op_done":
			id := getString(data, "id", "request_id")
			ok, hasOK := getBool(data, "ok")
			if !hasOK {
				ok = true
			}
			output := ""
			if result, exists := data["result"]; exists && result != nil {
				output = extractToolOutput(result)
			}
			if errVal, exists := data["error"]; exists && errVal != nil {
				if errText := extractToolOutput(errVal); errText != "" {
					output = errText
					ok = false
				}
			}
			// The ops response file carries the full operation result; the
			// ledger only records ok/error.
			if resp, exists := responses[id]; exists {
				respOK, respOutput := portableReply(resp.data)
				if respOutput != "" || output == "" {
					output = respOutput
				}
				if !ok || !respOK {
					ok = false
				}
			}
			b.addToolResult(id, ok, output, t)
		case "op_refused":
			id := getString(data, "id", "request_id")
			b.addToolResult(id, false, extractToolOutput(firstValue(data, "error", "reason")), t)
		}
		return true
	})
}

type portableOpResponse struct {
	file rawFile
	data map[string]any
	id   string
}

func loadPortableResponses(responses []rawFile) (map[string]portableOpResponse, []portableOpResponse) {
	byID := map[string]portableOpResponse{}
	var respList []portableOpResponse
	for _, f := range responses {
		data := readSingleJSONObject(f.path)
		if data == nil {
			continue
		}
		id := strings.TrimSuffix(f.base, filepath.Ext(f.base))
		if rid := getString(data, "id", "request_id"); rid != "" {
			id = rid
		}
		if id == "" {
			continue
		}
		r := portableOpResponse{file: f, data: data, id: id}
		if _, exists := byID[id]; !exists {
			byID[id] = r
			respList = append(respList, r)
		}
	}
	return byID, respList
}

func parsePortableOps(b *builder, requests []rawFile, byID map[string]portableOpResponse, respList []portableOpResponse) {
	used := map[string]bool{}
	for _, f := range requests {
		data := readSingleJSONObject(f.path)
		if data == nil {
			continue
		}
		id := strings.TrimSuffix(f.base, filepath.Ext(f.base))
		if rid := getString(data, "id", "request_id"); rid != "" {
			id = rid
		}
		if id == "" {
			continue
		}
		used[id] = true
		name := getString(data, "op", "name", "tool")
		b.addToolCall(id, name, parseArgs(firstValue(data, "args", "arguments", "input")), "")
		if resp, ok := byID[id]; ok {
			portableOpResult(b, id, resp.data, "")
		}
	}

	// Responses whose request file was already claimed (ops.py unlinks
	// requests) still describe a completed operation. If the ledger did not
	// already record the call, surface the operation name with empty args.
	for _, resp := range respList {
		if used[resp.id] {
			continue
		}
		if !b.seenCalls[resp.id] {
			b.addToolCall(resp.id, getString(resp.data, "op", "name", "tool"), map[string]any{}, "")
		}
		portableOpResult(b, resp.id, resp.data, "")
	}
}

func portableReply(data map[string]any) (bool, string) {
	ok, hasOK := getBool(data, "ok")
	if !hasOK {
		ok = true
	}
	output := ""
	if result, exists := data["result"]; exists && result != nil {
		output = extractToolOutput(result)
	}
	if errVal, exists := data["error"]; exists && errVal != nil {
		if errText := extractToolOutput(errVal); errText != "" {
			output = errText
			ok = false
		}
	}
	return ok, output
}

func portableOpResult(b *builder, id string, data map[string]any, t string) {
	ok, output := portableReply(data)
	b.addToolResult(id, ok, output, t)
}

func readSingleJSONObject(path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	obj, ok := decodeObject(raw)
	if !ok {
		return nil
	}
	return obj
}
