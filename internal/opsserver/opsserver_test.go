package opsserver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func shortTempDir(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "hb-ops-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

func readJSONMap(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode %s: %v (raw=%q)", path, err, raw)
	}
	return out
}

func TestValidRequestID(t *testing.T) {
	valid := []string{"a", "r-1", "20261221T151513-deadbeef", "A_b-9", strings.Repeat("x", 81)}
	for _, id := range valid {
		if !ValidRequestID(id) {
			t.Errorf("expected valid id %q", id)
		}
	}
	invalid := []string{"", "-lead", "_lead", "bad name!", "a.b", "../escape", strings.Repeat("x", 82)}
	for _, id := range invalid {
		if ValidRequestID(id) {
			t.Errorf("expected invalid id %q", id)
		}
	}
}

func TestDirProtocolMalformedAndEvents(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	var events []Event
	h := HandlerFunc(func(_ context.Context, op string, args map[string]any) (map[string]any, error) {
		switch op {
		case "empty":
			return map[string]any{}, nil
		case "echo":
			return map[string]any{"args": args}, nil
		case "fail":
			return nil, errors.New("refused: nope")
		case "boom":
			panic("unexpected crash")
		default:
			return nil, errors.New("unknown operation '" + op + "'")
		}
	})
	srv := NewDirServer(dir, h, WithEventSink(func(e Event) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}))
	if err := os.MkdirAll(srv.Requests(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srv.Responses(), 0o755); err != nil {
		t.Fatal(err)
	}

	req := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(srv.Requests(), name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Ignored entries
	req(".tmp-abc.json", `{"op":"echo","args":{}}`)
	req("notes.txt", `{"op":"echo","args":{}}`)
	// Invalid ID
	req("bad name!.json", `{}`)
	// Malformed JSON / envelope cases
	req("m-1.json", `not json`)
	req("m-2.json", `{"op":"echo"}{"op":"echo"}`)
	req("m-3.json", `["list"]`)
	req("m-4.json", `{"op":123,"args":{}}`)
	req("m-5.json", `{"op":"echo","args":[1,2]}`)
	req("m-6.json", `{"args":{}}`)
	// Valid cases
	req("v-empty.json", `{"op":"empty","args":{}}`)
	req("v-echo.json", `{"op":"echo","args":{"n":9007199254740993}}`)
	req("v-nullargs.json", `{"op":"echo","args":null}`)
	req("v-fail.json", `{"op":"fail","args":{}}`)
	req("v-boom.json", `{"op":"boom","args":{}}`)

	n := srv.PollOnce()
	if n != 12 {
		t.Fatalf("expected 12 dispatched requests, got %d", n)
	}
	srv.Wait()

	// Dotfile and non-json remain untouched.
	for _, kept := range []string{".tmp-abc.json", "notes.txt"} {
		if _, err := os.Stat(filepath.Join(srv.Requests(), kept)); err != nil {
			t.Errorf("expected %s to be ignored, got err=%v", kept, err)
		}
	}
	// Bad ID produces no response file.
	if _, err := os.Stat(filepath.Join(srv.Responses(), "bad name!.json")); !os.IsNotExist(err) {
		t.Errorf("expected no response file for bad request id")
	}
	for _, id := range []string{"m-1", "m-2", "m-3", "m-4", "m-5", "m-6"} {
		m := readJSONMap(t, filepath.Join(srv.Responses(), id+".json"))
		if m["ok"] != false || !strings.Contains(m["error"].(string), "not JSON") {
			t.Errorf("%s: unexpected reply %#v", id, m)
		}
		if m["op"] != nil {
			t.Errorf("%s: expected op=null, got %#v", id, m["op"])
		}
		if _, has := m["result"]; has {
			t.Errorf("%s: error reply must omit result", id)
		}
	}

	rawEmpty, err := os.ReadFile(filepath.Join(srv.Responses(), "v-empty.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawEmpty), "\n \"id\":") || !strings.Contains(string(rawEmpty), `"result": {}`) {
		t.Errorf("expected 1-space indent and empty result object, got:\n%s", rawEmpty)
	}
	rawEcho, err := os.ReadFile(filepath.Join(srv.Responses(), "v-echo.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawEcho), "9007199254740993") {
		t.Errorf("expected exact integer preservation, got:\n%s", rawEcho)
	}
	if m := readJSONMap(t, filepath.Join(srv.Responses(), "v-fail.json")); m["ok"] != false || m["error"] != "refused: nope" {
		t.Errorf("v-fail: unexpected %#v", m)
	}
	if m := readJSONMap(t, filepath.Join(srv.Responses(), "v-boom.json")); m["ok"] != false || m["error"] != "internal error; consult the host log" {
		t.Errorf("v-boom: unexpected %#v", m)
	}
	// Verify no .tmp-* files leaked.
	entries, _ := os.ReadDir(srv.Responses())
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			t.Errorf("leftover temp file %s", e.Name())
		}
	}
	// Verify op_refused event recorded.
	mu.Lock()
	defer mu.Unlock()
	sawRefused := false
	for _, ev := range events {
		if ev.Kind == "op_refused" && ev.ID == "bad name!" && ev.Error == "bad request id" {
			sawRefused = true
		}
	}
	if !sawRefused {
		t.Errorf("expected op_refused event for bad request id; events=%#v", events)
	}
}

func TestDirConcurrencyAndStopDrain(t *testing.T) {
	dir := t.TempDir()
	runStarted := make(chan struct{})
	releaseRun := make(chan struct{})
	h := HandlerFunc(func(_ context.Context, op string, args map[string]any) (map[string]any, error) {
		if op == "run" {
			close(runStarted)
			<-releaseRun
			return map[string]any{"done": true}, nil
		}
		return map[string]any{"ok": op}, nil
	})
	srv := NewDirServer(dir, h, WithPollInterval(10*time.Millisecond))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	writeReq := func(id, body string) {
		tmp := filepath.Join(srv.Requests(), ".tmp-"+id)
		if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(srv.Requests(), id+".json")); err != nil {
			t.Fatal(err)
		}
	}
	writeReq("long-1", `{"op":"run","args":{}}`)
	<-runStarted
	writeReq("stat-1", `{"op":"status","args":{}}`)

	deadline := time.Now().Add(2 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(srv.Responses(), "stat-1.json")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("status blocked behind long-running run")
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(releaseRun)
	writeReq("final-1", `{"op":"status","args":{}}`)
	srv.Stop()

	for _, id := range []string{"long-1", "stat-1", "final-1"} {
		m := readJSONMap(t, filepath.Join(srv.Responses(), id+".json"))
		if m["ok"] != true {
			t.Errorf("%s failed: %#v", id, m)
		}
	}
}
