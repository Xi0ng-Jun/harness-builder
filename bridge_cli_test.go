package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"harness-builder/internal/gateway"
)

func TestBridgeIgnoresOtherCommands(t *testing.T) {
	for _, args := range [][]string{nil, {}, {"run"}, {"bridge"}, {"--_bridge"}} {
		if code, handled := bridgeCLI(args); handled || code != 0 {
			t.Errorf("bridgeCLI(%q) = %d, %v", args, code, handled)
		}
	}
}

func TestBridgeRejectsBadUsage(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s.sock")
	for _, args := range [][]string{
		{"_bridge"},
		{"_bridge", "--socket", sock, "--listen", "0.0.0.0:0"},
		{"_bridge", "--socket", sock, "--listen", "example.com:80"},
		{"_bridge", "--socket", sock, "--bogus"},
	} {
		if code, handled := bridgeCLI(args); !handled || code != 2 {
			t.Errorf("bridgeCLI(%q) = %d, %v; want 2, true", args, code, handled)
		}
	}
}

func TestBridgeMarkerAndExitCode(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker.json")
	before := time.Now()
	code, handled := bridgeCLI([]string{"_bridge", "--socket", filepath.Join(dir, "none.sock"), "--marker", marker, "--", "sh", "-c", "test -n \"$HB_MODEL_URL\" || exit 9; exit 7"})
	if !handled || code != 7 {
		t.Fatalf("bridgeCLI = %d, %v; want 7, true", code, handled)
	}
	raw, err := os.ReadFile(marker)
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Event       string `json:"event"`
		UTC         string `json:"utc"`
		MonotonicNS *int64 `json:"monotonic_ns"`
		PID         int    `json:"pid"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("marker %q: %v", raw, err)
	}
	at, err := time.Parse(time.RFC3339Nano, m.UTC)
	if m.Event != "agent_started" || err != nil || at.Before(before.Add(-time.Second)) || m.MonotonicNS == nil || *m.MonotonicNS < 0 || m.PID <= 0 {
		t.Fatalf("marker = %s", raw)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(dir, ".marker*")); len(leftovers) != 0 {
		t.Fatalf("temporary marker files left: %v", leftovers)
	}
}

// compiledBridge exposes the test binary as "hb-host", whose TestMain path
// runs main() and therefore the real `_bridge` entrypoint in a separate
// process (its own pid, its own exit code).
func compiledBridge(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "hb-host")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}
	return link
}

func readBridgeMarker(t *testing.T, path string) (map[string]any, string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("marker: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("marker %q: %v", raw, err)
	}
	return m, string(raw)
}

func markerInt(m map[string]any, key string) int {
	f, _ := m[key].(float64)
	return int(f)
}

// A solver binary that cannot be started must never be reported as
// agent_started: the bridge exits non-zero and leaves agent_start_failed.
func TestBridgeStartFailedMarkerNeverClaimsAgentStarted(t *testing.T) {
	for _, mode := range []string{"in_process", "compiled"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "agent_started.json")
			missing := filepath.Join(dir, "no-such-solver")
			args := []string{"_bridge", "--socket", filepath.Join(dir, "none.sock"), "--marker", marker, "--", missing}
			code, bridgePID := 0, os.Getpid()
			if mode == "in_process" {
				code, _ = bridgeCLI(args)
			} else {
				cmd := exec.Command(compiledBridge(t), args...)
				err := cmd.Run()
				code = cmd.ProcessState.ExitCode()
				bridgePID = cmd.Process.Pid
				if err == nil {
					code = 0
				}
			}
			if code == 0 {
				t.Fatalf("bridge exit code = 0 for a nonexistent solver")
			}
			m, raw := readBridgeMarker(t, marker)
			if m["event"] != "agent_start_failed" || strings.Contains(raw, `"agent_started"`) {
				t.Fatalf("marker must record agent_start_failed, never agent_started; got %s", raw)
			}
			if e, _ := m["error"].(string); e == "" || markerInt(m, "bridge_pid") != bridgePID || markerInt(m, "pid") != 0 {
				t.Fatalf("agent_start_failed marker lacks error/bridge_pid or claims a child pid: %s", raw)
			}
			if _, ok := m["mono_ns"].(float64); !ok {
				t.Fatalf("agent_start_failed marker lacks mono_ns: %s", raw)
			}
		})
	}
}

// The agent_started marker carries the real child pid (the pid the child
// itself observes as $$), distinct from the bridge's own pid.
func TestBridgeMarkerRecordsRealChildPID(t *testing.T) {
	for _, mode := range []string{"in_process", "compiled"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			marker := filepath.Join(dir, "agent_started.json")
			pidFile := filepath.Join(dir, "child.pid")
			args := []string{"_bridge", "--socket", filepath.Join(dir, "none.sock"), "--marker", marker, "--", "sh", "-c", `echo $$ > "$0"`, pidFile}
			before := time.Now()
			code, bridgePID := 0, os.Getpid()
			if mode == "in_process" {
				code, _ = bridgeCLI(args)
			} else {
				cmd := exec.Command(compiledBridge(t), args...)
				if err := cmd.Run(); err != nil {
					code = cmd.ProcessState.ExitCode()
				}
				bridgePID = cmd.Process.Pid
			}
			if code != 0 {
				t.Fatalf("bridge exit = %d", code)
			}
			rawPID, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			childPID, _ := strconv.Atoi(strings.TrimSpace(string(rawPID)))
			m, raw := readBridgeMarker(t, marker)
			if m["event"] != "agent_started" || childPID <= 0 || markerInt(m, "pid") != childPID {
				t.Fatalf("marker pid must be the child's own pid %d; got %s", childPID, raw)
			}
			if markerInt(m, "bridge_pid") != bridgePID || markerInt(m, "pid") == markerInt(m, "bridge_pid") {
				t.Fatalf("marker must distinguish bridge_pid %d from child pid %d: %s", bridgePID, childPID, raw)
			}
			startedAt, _ := m["started_at"].(string)
			at, err := time.Parse(time.RFC3339Nano, startedAt)
			if err != nil || at.Before(before.Add(-time.Second)) || at.After(time.Now().Add(time.Second)) {
				t.Fatalf("marker started_at %q invalid: %v (%s)", startedAt, err, raw)
			}
			if mono, _ := m["mono_ns"].(float64); mono <= 0 {
				t.Fatalf("marker lacks positive mono_ns: %s", raw)
			}
		})
	}
}

// startBridgeChild runs bridgeCLI with a child that reports HB_MODEL_URL and
// its pid, then sleeps until the test signals it.
func startBridgeChild(t *testing.T, sock string) (string, int, chan int) {
	t.Helper()
	info := filepath.Join(t.TempDir(), "child.info")
	script := `printf '%s %s\n' "$HB_MODEL_URL" "$$" > "$0.tmp" && mv "$0.tmp" "$0" && exec sleep 30`
	exit := make(chan int, 1)
	go func() {
		code, _ := bridgeCLI([]string{"_bridge", "--socket", sock, "--listen", "127.0.0.1:0", "--", "sh", "-c", script, info})
		exit <- code
	}()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if raw, err := os.ReadFile(info); err == nil {
			if fields := strings.Fields(string(raw)); len(fields) == 2 {
				pid, _ := strconv.Atoi(fields[1])
				if !strings.HasPrefix(fields[0], "http://127.0.0.1:") || pid <= 0 {
					t.Fatalf("child reported %q", raw)
				}
				t.Cleanup(func() { syscall.Kill(pid, syscall.SIGKILL) })
				return fields[0], pid, exit
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("child never reported HB_MODEL_URL")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestBridgeThroughLease(t *testing.T) {
	const sse = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":3}}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sse)
	}))
	defer up.Close()
	g, err := gateway.New(gateway.Config{Solver: gateway.Endpoint{URL: up.URL, Key: "upstream-secret"}})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Stop()
	key, _ := g.Issue("owner", "p", "m", nil, "solver")
	other, _ := g.Issue("other", "p", "m", nil, "solver")
	lease, err := g.LeaseUnix(context.Background(), filepath.Join(t.TempDir(), "lease"), key)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	modelURL, pid, exit := startBridgeChild(t, lease.Path())
	post := func(k string) (int, string) {
		req, _ := http.NewRequest("POST", modelURL+"/v1/messages", strings.NewReader(`{"model":"m","stream":true}`))
		req.Header.Set("x-api-key", k)
		resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}
	if status, body := post(key); status != 200 || body != sse {
		t.Fatalf("lease key: %d %q", status, body)
	}
	if status, _ := post(other); status != 401 {
		t.Fatalf("other key through lease: %d", status)
	}
	syscall.Kill(pid, syscall.SIGTERM)
	if code := <-exit; code != 128+int(syscall.SIGTERM) {
		t.Fatalf("exit = %d", code)
	}
	rep, err := g.CloseKey(key, time.Second)
	if err != nil || rep["requests"] != int64(1) || rep["input_tokens"] != int64(3) {
		t.Fatalf("receipt %v %v", rep, err)
	}
	if rep, _ := g.CloseKey(other, time.Second); rep["requests"] != int64(0) || len(rep["refused"].(gateway.Caps)) != 0 {
		t.Fatalf("other key was billed: %v", rep)
	}
}

func TestBridgeProxyStreaming(t *testing.T) {
	dir := t.TempDir()
	sock := filepath.Join(dir, "up.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	chunks := []string{"event: message_start\ndata: {\"a\":1}\n\n", "event: message_delta\ndata: {\"b\":2}\n\n", "event: message_stop\ndata: {}\n\n"}
	upstreamDone := make(chan time.Time, 1)
	type seen struct{ method, uri, key, auth, body string }
	got := make(chan seen, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- seen{r.Method, r.URL.RequestURI(), r.Header.Get("x-api-key"), r.Header.Get("Authorization"), string(body)}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		for i, c := range chunks {
			if i > 0 {
				time.Sleep(150 * time.Millisecond)
			}
			io.WriteString(w, c)
			w.(http.Flusher).Flush()
		}
		upstreamDone <- time.Now()
	})}
	go srv.Serve(ln)
	defer srv.Close()

	modelURL, childPID, exit := startBridgeChild(t, sock)

	req, _ := http.NewRequest("POST", modelURL+"/v1/messages?beta=true", strings.NewReader(`{"model":"m","stream":true}`))
	req.Header.Set("x-api-key", "hb-lease-key")
	req.Header.Set("Authorization", "Bearer hb-lease-key")
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); resp.StatusCode != 200 || !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("status=%d content-type=%q", resp.StatusCode, ct)
	}
	reader := bufio.NewReader(resp.Body)
	first := make([]byte, len(chunks[0]))
	if _, err := io.ReadFull(reader, first); err != nil {
		t.Fatal(err)
	}
	select {
	case <-upstreamDone:
		t.Fatal("first chunk arrived only after the upstream finished (response was buffered)")
	default:
	}
	rest, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(first)+string(rest) != strings.Join(chunks, "") {
		t.Fatalf("body = %q", string(first)+string(rest))
	}
	s := <-got
	if s.method != "POST" || s.uri != "/v1/messages?beta=true" || s.key != "hb-lease-key" || s.auth != "Bearer hb-lease-key" || s.body != `{"model":"m","stream":true}` {
		t.Fatalf("upstream saw %+v", s)
	}

	if err := syscall.Kill(childPID, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-exit:
		if code != 128+int(syscall.SIGTERM) {
			t.Fatalf("exit code = %d, want %d", code, 128+int(syscall.SIGTERM))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("bridge did not exit after the child was killed")
	}
}
