package opsserver

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestListenUnixRefusesForeignAndActive(t *testing.T) {
	dir := shortTempDir(t)
	reg := filepath.Join(dir, "regular")
	if err := os.WriteFile(reg, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ListenUnix(reg); err == nil {
		t.Fatal("expected error replacing regular file")
	}
	if _, err := ListenUnix("relative.sock"); err == nil {
		t.Fatal("expected error for relative socket path")
	}
	sock := filepath.Join(dir, "active.sock")
	ln, err := ListenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	if _, err := ListenUnix(sock); err == nil {
		t.Fatal("expected error when socket is already active")
	}
	_ = ln.Close()
	// Stale socket file created by closing listener or pre-existing socket should be replaceable.
	ln2, err := ListenUnix(sock)
	if err != nil {
		t.Fatalf("expected stale socket to be replaced: %v", err)
	}
	_ = ln2.Close()
}

func TestUnixProtocolConcurrencyNoWaitAndShutdown(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "ops.sock")
	ln, err := ListenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	runStarted := make(chan struct{})
	releaseRun := make(chan struct{})
	h := HandlerFunc(func(_ context.Context, op string, args map[string]any) (map[string]any, error) {
		switch op {
		case "run":
			select {
			case <-runStarted:
			default:
				close(runStarted)
			}
			<-releaseRun
			return map[string]any{"task": args["task"], "done": true}, nil
		case "wait":
			return map[string]any{"delegated": args["id"]}, nil
		default:
			return map[string]any{"op": op}, nil
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- ServeUnix(ctx, ln, h)
	}()

	conn, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	reader := bufio.NewReader(conn)
	send := func(line string) {
		t.Helper()
		if _, err := conn.Write([]byte(line + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	recv := func() map[string]any {
		t.Helper()
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read reply: %v", err)
		}
		var out map[string]any
		if err := json.Unmarshal(line, &out); err != nil {
			t.Fatalf("decode %q: %v", line, err)
		}
		return out
	}

	// Bad id and malformed line.
	send(`{"id":"bad!","op":"status","args":{}}`)
	if r := recv(); r["ok"] != false || r["error"] != "bad request id" {
		t.Fatalf("unexpected bad-id reply: %#v", r)
	}
	send(`not json`)
	if r := recv(); r["ok"] != false || !strings.Contains(r["error"].(string), "not JSON") {
		t.Fatalf("unexpected malformed reply: %#v", r)
	}

	// Pipelined run + status on the SAME connection: status must arrive first.
	send(`{"id":"run-1","op":"run","args":{"task":"p1"}}`)
	<-runStarted
	send(`{"id":"stat-1","op":"status","args":{}}`)
	first := recv()
	if first["id"] != "stat-1" || first["ok"] != true {
		t.Fatalf("expected status before blocked run, got %#v", first)
	}
	close(releaseRun)
	second := recv()
	if second["id"] != "run-1" || second["ok"] != true {
		t.Fatalf("expected run-1 reply, got %#v", second)
	}

	// Async no_wait + wait timeout + wait completion + fallback to handler.
	releaseRun = make(chan struct{})
	send(`{"id":"async-1","op":"run","args":{"task":"p2"},"no_wait":true}`)
	ack := recv()
	if ack["id"] != "async-1" || ack["ok"] != true || ack["submitted"] != true {
		t.Fatalf("unexpected no_wait ack: %#v", ack)
	}
	send(`{"id":"w-1","op":"wait","args":{"id":"async-1","timeout":0.05}}`)
	if r := recv(); r["ok"] != false || r["error"] != "no reply yet" {
		t.Fatalf("expected timeout reply, got %#v", r)
	}
	close(releaseRun)
	send(`{"id":"w-2","op":"wait","args":{"id":"async-1","timeout":2}}`)
	if r := recv(); r["id"] != "async-1" || r["ok"] != true {
		t.Fatalf("expected completed async result, got %#v", r)
	}
	send(`{"id":"w-3","op":"wait","args":{"id":"external-batch"}}`)
	if r := recv(); r["ok"] != true || r["result"].(map[string]any)["delegated"] != "external-batch" {
		t.Fatalf("expected unknown wait id to delegate, got %#v", r)
	}

	// Auto-generated ID when omitted.
	send(`{"op":"status"}`)
	if r := recv(); r["ok"] != true || !ValidRequestID(r["id"].(string)) {
		t.Fatalf("expected generated valid id, got %#v", r)
	}

	// Idle open connection must not hang graceful shutdown.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ServeUnix returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeUnix hung on cancel with idle open connection")
	}
}
