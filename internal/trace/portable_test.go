package trace

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func portableLedgerLine(kind string, seq int, ts string, data map[string]any) map[string]any {
	return map[string]any{
		"data": data,
		"hash": strings.Repeat("0", 64),
		"kind": kind,
		"prev": strings.Repeat("0", 64),
		"seq":  seq,
		"time": ts,
	}
}

func TestPortableLedgerAdapter(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeJSONL(t, filepath.Join(src, "sessions", "s1", "ledger.jsonl"),
		"garbage line",
		`{"data":`,
		portableLedgerLine("experiment_started", 1, "2026-12-25T10:00:00+00:00", map[string]any{"plan_id": "p1"}),
		portableLedgerLine("op_request", 2, "2026-12-25T10:00:01+00:00", map[string]any{"id": "op-1", "op": "status", "args": map[string]any{}}),
		portableLedgerLine("op_done", 3, "2026-12-25T10:00:02+00:00", map[string]any{"id": "op-1", "op": "status", "ok": true, "error": nil}),
		portableLedgerLine("op_request", 4, "2026-12-25T10:00:03+00:00", map[string]any{"id": "op-2", "op": "read", "args": map[string]any{"path": "a.txt"}}),
		portableLedgerLine("op_done", 5, "2026-12-25T10:00:04+00:00", map[string]any{"id": "op-2", "op": "read", "ok": false, "error": "not found"}),
		portableLedgerLine("op_refused", 6, "2026-12-25T10:00:05+00:00", map[string]any{"id": "op-3", "error": "denied"}),
		portableLedgerLine("run_finished", 7, "2026-12-25T10:00:06+00:00", map[string]any{"status": "finished"}),
	)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "portable", Source: src, OutDir: out})
	if res.Format != "portable" || res.RawOnly || res.RawFiles != 1 {
		t.Fatalf("result = %+v", res)
	}
	wantKinds := []string{"run_start", "tool_call", "tool_result", "tool_call", "tool_result", "tool_result", "run_end"}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	if got := strField(t, events[0], "time"); got != "2026-12-25T10:00:00+00:00" {
		t.Fatalf("run_start time = %q, want first ledger record time", got)
	}
	if got := strField(t, events[len(events)-1], "time"); got != "2026-12-25T10:00:06+00:00" {
		t.Fatalf("run_end time = %q, want last ledger record time", got)
	}
	calls := eventsOf(events, "tool_call")
	if len(calls) != 2 {
		t.Fatalf("tool_call count = %d, want 2", len(calls))
	}
	if calls[0]["id"] != "op-1" || calls[0]["name"] != "status" {
		t.Fatalf("call[0] = %v", calls[0])
	}
	if calls[1]["id"] != "op-2" || calls[1]["name"] != "read" || mapField(t, calls[1], "args")["path"] != "a.txt" {
		t.Fatalf("call[1] = %v", calls[1])
	}
	results := eventsOf(events, "tool_result")
	if len(results) != 3 {
		t.Fatalf("tool_result count = %d, want 3", len(results))
	}
	if results[0]["id"] != "op-1" || !boolField(t, results[0], "ok") || results[0]["output"] != "" {
		t.Fatalf("result[0] = %v", results[0])
	}
	if results[1]["id"] != "op-2" || boolField(t, results[1], "ok") || results[1]["output"] != "not found" {
		t.Fatalf("result[1] = %v", results[1])
	}
	if results[2]["id"] != "op-3" || boolField(t, results[2], "ok") || results[2]["output"] != "denied" {
		t.Fatalf("result[2] = %v", results[2])
	}
	if got := listRelFiles(t, filepath.Join(out, "raw")); !reflect.DeepEqual(got, []string{"sessions/s1/ledger.jsonl"}) {
		t.Fatalf("raw files = %v", got)
	}
}

func TestPortableLedgerContentDetection(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	// Ledger-shaped file under a non-standard name is detected by content.
	writeJSONL(t, filepath.Join(src, "events.jsonl"),
		portableLedgerLine("op_request", 1, "2026-12-25T10:00:01+00:00", map[string]any{"id": "e1", "op": "stat", "args": map[string]any{"path": "."}}),
		portableLedgerLine("op_done", 2, "2026-12-25T10:00:02+00:00", map[string]any{"id": "e1", "op": "stat", "ok": true}),
	)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "portable", Source: src, OutDir: out})
	if res.Format != "portable" || res.RawOnly {
		t.Fatalf("result = %+v", res)
	}
	wantKinds := []string{"run_start", "tool_call", "tool_result", "run_end"}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
}

func TestPortableOpsFilesAdapter(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	ops := filepath.Join(src, "dev", "ops")
	writeFile(t, filepath.Join(ops, "requests", "req-1.json"), "{\n \"op\": \"read\",\n \"args\": {\n  \"path\": \"x.txt\"\n }\n}\n")
	writeFile(t, filepath.Join(ops, "requests", "req-2.json"), `{"op":"run","args":{}}`)
	writeFile(t, filepath.Join(ops, "requests", ".tmp-abc.json"), `{"op":"should-not-copy","args":{}}`)
	writeFile(t, filepath.Join(ops, "requests", "notes.txt"), "not a request\n")
	writeFile(t, filepath.Join(ops, "requests", "auth.json"), `{"op":"AUTH_MUST_NOT_COPY","args":{}}`)
	writeFile(t, filepath.Join(ops, "responses", "token.json"), `{"id":"cred-1","op":"CRED_MUST_NOT_COPY","ok":true,"result":{"content":"SECRET"}}`)
	writeFile(t, filepath.Join(ops, "responses", "req-1.json"), "{\n \"id\": \"req-1\",\n \"op\": \"read\",\n \"ok\": true,\n \"result\": {\n  \"content\": \"hello\"\n },\n \"error\": \"\"\n}\n")
	writeFile(t, filepath.Join(ops, "responses", "req-2.json"), `{"id":"req-2","op":"run","ok":false,"error":"bad"}`)
	// The ops server unlinks request files after claiming them; a retained
	// response can therefore exist without a request file.
	writeFile(t, filepath.Join(ops, "responses", "req-3.json"), `{"id":"req-3","op":"stat","ok":true,"result":{"size":3}}`)

	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "portable", Source: src, OutDir: out})
	if res.Format != "portable" || res.RawOnly {
		t.Fatalf("result = %+v", res)
	}
	wantRaw := []string{
		"dev/ops/requests/req-1.json",
		"dev/ops/requests/req-2.json",
		"dev/ops/responses/req-1.json",
		"dev/ops/responses/req-2.json",
		"dev/ops/responses/req-3.json",
	}
	if got := listRelFiles(t, filepath.Join(out, "raw")); !reflect.DeepEqual(got, wantRaw) {
		t.Fatalf("raw files mismatch: %s", reldiff(got, wantRaw))
	}
	if res.RawFiles != len(wantRaw) {
		t.Fatalf("RawFiles = %d, want %d", res.RawFiles, len(wantRaw))
	}
	wantKinds := []string{
		"run_start",
		"tool_call", "tool_result",
		"tool_call", "tool_result",
		"tool_call", "tool_result",
		"run_end",
	}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v", got, wantKinds)
	}
	calls := eventsOf(events, "tool_call")
	if calls[0]["id"] != "req-1" || calls[0]["name"] != "read" || mapField(t, calls[0], "args")["path"] != "x.txt" {
		t.Fatalf("call[0] = %v", calls[0])
	}
	if calls[1]["id"] != "req-2" || calls[1]["name"] != "run" || len(mapField(t, calls[1], "args")) != 0 {
		t.Fatalf("call[1] = %v", calls[1])
	}
	if calls[2]["id"] != "req-3" || calls[2]["name"] != "stat" || len(mapField(t, calls[2], "args")) != 0 {
		t.Fatalf("call[2] = %v", calls[2])
	}
	results := eventsOf(events, "tool_result")
	if results[0]["id"] != "req-1" || !boolField(t, results[0], "ok") || results[0]["output"] != "hello" {
		t.Fatalf("result[0] = %v", results[0])
	}
	if results[1]["id"] != "req-2" || boolField(t, results[1], "ok") || results[1]["output"] != "bad" {
		t.Fatalf("result[1] = %v", results[1])
	}
	if results[2]["id"] != "req-3" || !boolField(t, results[2], "ok") || results[2]["output"] != `{"size":3}` {
		t.Fatalf("result[2] = %v", results[2])
	}
}

func TestPortableLedgerAndOpsDedupeWithResponseEnrichment(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	session := filepath.Join(src, "session")
	writeJSONL(t, filepath.Join(session, "ledger.jsonl"),
		portableLedgerLine("op_request", 1, "2026-12-25T10:00:01+00:00", map[string]any{"id": "same-1", "op": "read", "args": map[string]any{"path": "a.txt"}}),
		portableLedgerLine("op_done", 2, "2026-12-25T10:00:02+00:00", map[string]any{"id": "same-1", "op": "read", "ok": true, "error": nil}),
	)
	writeFile(t, filepath.Join(session, "ops", "requests", "same-1.json"), `{"op":"read","args":{"path":"a.txt"}}`)
	writeFile(t, filepath.Join(session, "ops", "responses", "same-1.json"), `{"id":"same-1","op":"read","ok":true,"result":{"content":"full response text"}}`)

	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "portable", Source: src, OutDir: out})
	if res.Format != "portable" || res.RawOnly || res.RawFiles != 3 {
		t.Fatalf("result = %+v", res)
	}
	wantKinds := []string{"run_start", "tool_call", "tool_result", "run_end"}
	if got := kinds(events); !reflect.DeepEqual(got, wantKinds) {
		t.Fatalf("kinds = %v, want %v (ledger + ops must dedupe by request id)", got, wantKinds)
	}
	result := eventsOf(events, "tool_result")[0]
	if result["id"] != "same-1" || !boolField(t, result, "ok") || result["output"] != "full response text" {
		t.Fatalf("tool_result = %v, want response output merged into ledger step", result)
	}
}

func TestPortableNoOperationsIsRawOnly(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	writeJSONL(t, filepath.Join(src, "sessions", "s1", "ledger.jsonl"),
		"garbage line",
		`{"data":`,
		portableLedgerLine("experiment_started", 1, "2026-12-25T10:00:00+00:00", map[string]any{"plan_id": "p1"}),
		portableLedgerLine("run_started", 2, "2026-12-25T10:00:01+00:00", map[string]any{"run": "r1"}),
		portableLedgerLine("run_finished", 3, "2026-12-25T10:00:05+00:00", map[string]any{"run": "r1", "status": "finished"}),
	)
	out := filepath.Join(tmp, "out")
	res, events := mustNormalize(t, Options{Product: "portable", Source: src, OutDir: out})
	if res.Format != "raw-only" || !res.RawOnly || res.RawFiles != 1 || len(events) != 1 {
		t.Fatalf("result = %+v, lines=%d", res, len(events))
	}
	if events[0]["event"] != "trace_meta" || events[0]["format"] != "raw-only" {
		t.Fatalf("trace_meta = %v", events[0])
	}
	if got := listRelFiles(t, filepath.Join(out, "raw")); !reflect.DeepEqual(got, []string{"sessions/s1/ledger.jsonl"}) {
		t.Fatalf("raw files = %v", got)
	}
}
