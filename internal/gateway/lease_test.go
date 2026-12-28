package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func leaseSSE(in, out int) string {
	return fmt.Sprintf("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":%d}}}\n\n", in) +
		fmt.Sprintf("event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":%d}}\n\n", out) +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
}

func unixClient(path string) *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
	}}
}

func leasePost(client *http.Client, key string) (int, string, error) {
	req, err := http.NewRequest("POST", "http://lease/v1/messages", strings.NewReader(`{"model":"m","stream":true,"messages":[]}`))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("x-api-key", key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), err
}

func newLeaseGateway(t *testing.T, upstream string) *Gateway {
	t.Helper()
	g, err := New(Config{Solver: Endpoint{URL: upstream, Key: "upstream-secret"}, Log: filepath.Join(t.TempDir(), "usage.jsonl"), Timeout: 30})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Stop)
	return g
}

func asInt(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	}
	return -1
}

func TestLeaseIsolation(t *testing.T) {
	const n = 4
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "upstream-secret" {
			http.Error(w, "bad upstream key", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		io.WriteString(w, leaseSSE(5, 3))
	}))
	defer up.Close()
	g := newLeaseGateway(t, up.URL)
	root := t.TempDir()
	keys := make([]string, n)
	leases := make([]*Lease, n)
	cancelCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for i := range keys {
		k, err := g.IssueWithRules(fmt.Sprintf("owner-%d", i), "shared", "m", Caps{"requests": 2}, "solver", nil)
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = k
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4*n)
	for i := range keys {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx := context.Background()
			if i == 0 {
				ctx = cancelCtx
			}
			l, err := g.LeaseUnix(ctx, filepath.Join(root, fmt.Sprintf("lease-%d", i)), keys[i])
			if err != nil {
				errs <- err
				return
			}
			leases[i] = l
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	want := leaseSSE(5, 3)
	results := make(chan error, 4*n)
	for i := range leases {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := unixClient(leases[i].Path())
			for j := 0; j < 2; j++ {
				status, body, err := leasePost(c, keys[i])
				if err != nil || status != 200 || body != want {
					results <- fmt.Errorf("lease %d request %d: status=%d err=%v body=%q", i, j, status, err, body)
				}
			}
			other := keys[(i+1)%n]
			if status, body, err := leasePost(c, other); err != nil || status != 401 || !strings.Contains(body, "authentication_error") {
				results <- fmt.Errorf("lease %d cross-key: status=%d err=%v body=%q", i, status, err, body)
			}
			if status, body, err := leasePost(c, keys[i]); err != nil || status != 403 || !strings.Contains(body, "budget") {
				results <- fmt.Errorf("lease %d over budget: status=%d err=%v body=%q", i, status, err, body)
			}
		}(i)
	}
	wg.Wait()
	close(results)
	for err := range results {
		t.Error(err)
	}
	if t.Failed() {
		t.FailNow()
	}
	for i, k := range keys {
		rep, err := g.CloseKey(k, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		refused, _ := rep["refused"].(Caps)
		if rep["owner"] != fmt.Sprintf("owner-%d", i) || asInt(rep["requests"]) != 2 || asInt(rep["successful_responses"]) != 2 ||
			asInt(rep["input_tokens"]) != 10 || asInt(rep["output_tokens"]) != 6 || asInt(rep["upstream_errors"]) != 0 {
			t.Errorf("key %d receipt: %v", i, rep)
		}
		if len(refused) != 1 || refused["budget"] != 1 {
			t.Errorf("key %d refusals should be exactly one budget refusal (no cross-lease billing): %v", i, refused)
		}
	}
	pool := g.PoolUsage("shared")
	if asInt(pool["requests"]) != 2*n || pool["refused"].(Caps)["budget"] != n || len(pool["refused"].(Caps)) != 1 {
		t.Errorf("pool usage: %v", pool)
	}

	// Cancelling the lease context closes the lease on its own.
	sock0 := leases[0].Path()
	cancel()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Lstat(sock0); errors.Is(err, os.ErrNotExist) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cancelled lease socket still present")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, _, err := leasePost(unixClient(sock0), keys[0]); err == nil {
		t.Error("request on cancelled lease succeeded")
	}
	if _, err := os.Lstat(filepath.Dir(sock0)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("cancelled lease dir remains: %v", err)
	}

	// Explicit Close is idempotent and returns the same result every call.
	sock1 := leases[1].Path()
	first := leases[1].Close()
	if first != nil {
		t.Errorf("close: %v", first)
	}
	if conn, err := net.Dial("unix", sock1); err == nil {
		conn.Close()
		t.Error("dial after close succeeded")
	}
	if again := leases[1].Close(); again != first {
		t.Errorf("second close = %v, first = %v", again, first)
	}
	if err := leases[0].Close(); err != nil {
		t.Errorf("close after cancel: %v", err)
	}
	for _, l := range leases[2:] {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 0 {
		t.Errorf("lease dirs left behind: %v", entries)
	}
}

func TestLeaseCloseWaitsInflight(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":4}}}\n\n")
		w.(http.Flusher).Flush()
		close(started)
		<-release
		io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":2}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
	}))
	defer up.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	g := newLeaseGateway(t, up.URL)
	key, err := g.Issue("owner", "p", "m", nil, "solver")
	if err != nil {
		t.Fatal(err)
	}
	l, err := g.LeaseUnix(context.Background(), filepath.Join(t.TempDir(), "lease"), key)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		status int
		body   string
		err    error
	}
	got := make(chan result, 1)
	go func() {
		s, b, err := leasePost(unixClient(l.Path()), key)
		got <- result{s, b, err}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("upstream never started")
	}
	closed := make(chan error, 1)
	go func() { closed <- l.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned while a stream was in flight: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	r := <-got
	if r.err != nil || r.status != 200 || !strings.Contains(r.body, "message_stop") {
		t.Fatalf("in-flight stream: %+v", r)
	}
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return after the stream completed")
	}
	rep, err := g.CloseKey(key, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	inf := rep["inference"].(object)
	if asInt(rep["requests"]) != 1 || asInt(rep["successful_responses"]) != 1 || asInt(inf["settled"]) != 1 || asInt(inf["in_flight_at_close"]) != 0 || asInt(rep["output_tokens"]) != 2 {
		t.Fatalf("receipt: %v", rep)
	}
}

func TestLeaseRefusesUnsafeDirs(t *testing.T) {
	g := newLeaseGateway(t, "http://127.0.0.1:1")
	key, err := g.Issue("owner", "p", "m", nil, "solver")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	existing := filepath.Join(root, "existing")
	if err := os.Mkdir(existing, 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	closedKey, _ := g.Issue("owner2", "p", "m", nil, "solver")
	g.SealKey(closedKey, time.Time{}, time.Time{})
	long := filepath.Join(root, strings.Repeat("d", 120))
	cases := []struct {
		name, dir, key string
		mustNotExist   bool
	}{
		{"relative", "relative-lease", key, true},
		{"existing dir", existing, key, false},
		{"symlink", link, key, false},
		{"missing parent", filepath.Join(root, "nope", "lease"), key, true},
		{"unknown key", filepath.Join(root, "unknown"), "hb-unknown", true},
		{"closed key", filepath.Join(root, "closed"), closedKey, true},
		{"empty key", filepath.Join(root, "empty"), "", true},
		{"socket path too long", long, key, true},
	}
	for _, tc := range cases {
		l, err := g.LeaseUnix(context.Background(), tc.dir, tc.key)
		if err == nil {
			l.Close()
			t.Errorf("%s: lease accepted", tc.name)
			continue
		}
		if tc.mustNotExist {
			if _, err := os.Lstat(tc.dir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: refused lease left %s behind (%v)", tc.name, tc.dir, err)
			}
		}
	}
	if entries, _ := os.ReadDir(target); len(entries) != 0 {
		t.Errorf("symlink target was written: %v", entries)
	}
	if entries, _ := os.ReadDir(existing); len(entries) != 0 {
		t.Errorf("existing dir was written: %v", entries)
	}
}

func TestLeaseRejectsMissingKeyHeader(t *testing.T) {
	g := newLeaseGateway(t, "http://127.0.0.1:1")
	key, _ := g.Issue("owner", "p", "m", nil, "solver")
	l, err := g.LeaseUnix(context.Background(), filepath.Join(t.TempDir(), "lease"), key)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	status, _, err := leasePost(unixClient(l.Path()), "")
	if err != nil || status != 401 {
		t.Fatalf("missing key: status=%d err=%v", status, err)
	}
	// Bearer form of the lease key is accepted like ServeHTTP accepts it; the
	// upstream is unreachable so the gateway itself answers 502.
	req, _ := http.NewRequest("POST", "http://lease/v1/messages", strings.NewReader(`{"model":"m"}`))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := unixClient(l.Path()).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 502 {
		t.Fatalf("bearer lease key: status=%d", resp.StatusCode)
	}
	rep, _ := g.CloseKey(key, time.Second)
	if asInt(rep["requests"]) != 1 || asInt(rep["upstream_errors"]) != 1 || len(rep["refused"].(Caps)) != 0 {
		t.Fatalf("receipt: %v", rep)
	}
}
