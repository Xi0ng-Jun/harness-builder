package opsserver

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writeAtomicTestReq(t *testing.T, reqDir, name, body string) {
	t.Helper()
	tmp := filepath.Join(reqDir, ".tmp-"+name)
	if err := os.WriteFile(tmp, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(reqDir, name)); err != nil {
		t.Fatal(err)
	}
}

func TestDirCancelFileCancelsQueuedSyncRequest(t *testing.T) {
	dir := t.TempDir()
	started := make(chan struct{})
	canceled := make(chan struct{})
	h := HandlerFunc(func(ctx context.Context, op string, _ map[string]any) (map[string]any, error) {
		if op == "run" {
			close(started)
			<-ctx.Done()
			close(canceled)
			return nil, context.Canceled
		}
		return map[string]any{"ok": true}, nil
	})
	srv := NewDirServer(dir, h, WithPollInterval(10*time.Millisecond))
	if err := os.MkdirAll(srv.Requests(), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(srv.Responses(), 0o755); err != nil {
		t.Fatal(err)
	}
	writeAtomicTestReq(t, srv.Requests(), "sync-1.json", `{"op":"run","args":{},"no_wait":false}`)
	if n := srv.PollOnce(); n != 1 {
		t.Fatalf("expected 1 dispatched request, got %d", n)
	}
	<-started

	writeAtomicTestReq(t, srv.Requests(), "sync-1.cancel", "")
	srv.PollOnce()

	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("sync request context was not canceled by .cancel file")
	}
	srv.Wait()

	if _, err := os.Stat(filepath.Join(srv.Requests(), "sync-1.cancel")); !os.IsNotExist(err) {
		t.Fatalf("expected .cancel file to be removed, err=%v", err)
	}
	m := readJSONMap(t, filepath.Join(srv.Responses(), "sync-1.json"))
	if m["ok"] != false {
		t.Fatalf("expected ok=false reply for canceled request, got %#v", m)
	}
}

func TestDirSameTickRequestAndCancelShortCircuits(t *testing.T) {
	dir := t.TempDir()
	var called atomic.Int32
	var mu sync.Mutex
	var events []Event
	h := HandlerFunc(func(_ context.Context, _ string, _ map[string]any) (map[string]any, error) {
		called.Add(1)
		return map[string]any{"ok": true}, nil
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
	writeAtomicTestReq(t, srv.Requests(), "race-1.json", `{"op":"run","args":{"task":"p1"},"no_wait":false}`)
	writeAtomicTestReq(t, srv.Requests(), "race-1.cancel", "")

	srv.PollOnce()
	srv.Wait()

	if called.Load() != 0 {
		t.Fatalf("expected handler not to be invoked on same-tick cancel, called=%d", called.Load())
	}
	for _, name := range []string{"race-1.json", "race-1.cancel"} {
		if _, err := os.Stat(filepath.Join(srv.Requests(), name)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed, err=%v", name, err)
		}
	}
	m := readJSONMap(t, filepath.Join(srv.Responses(), "race-1.json"))
	if m["ok"] != false || m["error"] != "request canceled" {
		t.Fatalf("unexpected same-tick cancel reply: %#v", m)
	}
	mu.Lock()
	defer mu.Unlock()
	var sawReq, sawDone bool
	for _, ev := range events {
		if ev.Kind == "op_request" && ev.ID == "race-1" && ev.Op == "run" {
			sawReq = true
		}
		if ev.Kind == "op_done" && ev.ID == "race-1" && !ev.OK && ev.Error == "request canceled" {
			sawDone = true
		}
	}
	if !sawReq || !sawDone {
		t.Fatalf("expected op_request and canceled op_done events, got %#v", events)
	}
}

func TestDirStopCancelsSyncButDrainsNoWait(t *testing.T) {
	dir := t.TempDir()
	syncStarted := make(chan struct{})
	asyncStarted := make(chan struct{})
	syncCanceled := make(chan struct{})
	asyncRelease := make(chan struct{})
	var asyncSawCancel atomic.Bool

	h := HandlerFunc(func(ctx context.Context, op string, _ map[string]any) (map[string]any, error) {
		switch op {
		case "sync-run":
			close(syncStarted)
			<-ctx.Done()
			close(syncCanceled)
			return nil, ctx.Err()
		case "async-batch":
			close(asyncStarted)
			select {
			case <-asyncRelease:
				return map[string]any{"done": true}, nil
			case <-ctx.Done():
				asyncSawCancel.Store(true)
				return nil, ctx.Err()
			}
		}
		return map[string]any{}, nil
	})
	srv := NewDirServer(dir, h, WithPollInterval(10*time.Millisecond))
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	writeAtomicTestReq(t, srv.Requests(), "s-1.json", `{"op":"sync-run","args":{},"no_wait":false}`)
	writeAtomicTestReq(t, srv.Requests(), "a-1.json", `{"op":"async-batch","args":{},"no_wait":true}`)
	<-syncStarted
	<-asyncStarted

	stopDone := make(chan struct{})
	go func() {
		srv.Stop()
		close(stopDone)
	}()

	select {
	case <-syncCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() did not cancel synchronous request")
	}
	// Give Stop a brief moment to verify async request is NOT canceled.
	time.Sleep(30 * time.Millisecond)
	close(asyncRelease)
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() hung waiting for async request")
	}

	if asyncSawCancel.Load() {
		t.Fatal("Stop() canceled a no_wait=true async request")
	}
	if m := readJSONMap(t, filepath.Join(srv.Responses(), "s-1.json")); m["ok"] != false {
		t.Fatalf("expected sync request ok=false, got %#v", m)
	}
	if m := readJSONMap(t, filepath.Join(srv.Responses(), "a-1.json")); m["ok"] != true {
		t.Fatalf("expected async request ok=true, got %#v", m)
	}
}

func TestUnixDisconnectCancelsSyncButKeepsNoWait(t *testing.T) {
	dir := shortTempDir(t)
	sock := filepath.Join(dir, "ops.sock")
	ln, err := ListenUnix(sock)
	if err != nil {
		t.Fatal(err)
	}
	syncStarted := make(chan struct{})
	syncCanceled := make(chan struct{})
	asyncStarted := make(chan struct{})
	asyncRelease := make(chan struct{})
	var asyncSawCancel atomic.Bool

	h := HandlerFunc(func(ctx context.Context, op string, _ map[string]any) (map[string]any, error) {
		switch op {
		case "sync-run":
			close(syncStarted)
			<-ctx.Done()
			close(syncCanceled)
			return nil, ctx.Err()
		case "async-run":
			close(asyncStarted)
			select {
			case <-asyncRelease:
				return map[string]any{"done": true}, nil
			case <-ctx.Done():
				asyncSawCancel.Store(true)
				return nil, ctx.Err()
			}
		}
		return map[string]any{}, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ServeUnix(ctx, ln, h)
	}()

	// Submit async no_wait job and close conn1 immediately.
	c1, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c1.Write([]byte(`{"id":"a-1","op":"async-run","args":{},"no_wait":true}` + "\n")); err != nil {
		t.Fatal(err)
	}
	r1 := bufio.NewReader(c1)
	if _, err := r1.ReadBytes('\n'); err != nil {
		t.Fatal(err)
	}
	_ = c1.Close()
	<-asyncStarted

	// Submit sync job and disconnect conn2 before reply.
	c2, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.Write([]byte(`{"id":"s-1","op":"sync-run","args":{},"no_wait":false}` + "\n")); err != nil {
		t.Fatal(err)
	}
	<-syncStarted
	_ = c2.Close()

	select {
	case <-syncCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("closing Unix socket did not cancel sync request context")
	}

	close(asyncRelease)
	// Confirm async job completed normally via a third conn.
	c3, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c3.Close()
	if _, err := c3.Write([]byte(`{"id":"w-1","op":"wait","args":{"id":"a-1","timeout":2}}` + "\n")); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(c3).ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var reply map[string]any
	if err := json.Unmarshal(line, &reply); err != nil {
		t.Fatal(err)
	}
	if asyncSawCancel.Load() || reply["ok"] != true {
		t.Fatalf("async job was disrupted: canceled=%v reply=%#v", asyncSawCancel.Load(), reply)
	}
	cancel()
	<-done
}
