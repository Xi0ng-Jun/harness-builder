package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func startRawTCPServer(t *testing.T, respond func(conn net.Conn)) (string, *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var hits atomic.Int64
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			hits.Add(1)
			go func(c net.Conn) {
				defer c.Close()
				_, _ = http.ReadRequest(bufio.NewReader(c))
				respond(c)
			}(conn)
		}
	}()
	return "http://" + ln.Addr().String(), &hits
}

func doTCPRequest(t *testing.T, url, key string) (*http.Response, []byte, error) {
	t.Helper()
	req, err := http.NewRequest("POST", url+"/v1/messages", strings.NewReader(`{"model":"m","messages":[]}`))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("x-api-key", key)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(resp.Body)
	return resp, body, readErr
}

func readJSONLLines(t *testing.T, path string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatal(err)
		}
		out = append(out, obj)
	}
	return out
}

func TestA1FramingAndTruncation(t *testing.T) {
	const msgStart = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":7}}}\n\n"
	cases := []struct {
		name        string
		respond     func(c net.Conn)
		wantErr     bool
		wantStatus  int
		wantSuccess int64
		wantUpErr   int64
		wantInTok   int64
	}{
		{
			name: "fixed_sse_truncated",
			respond: func(c net.Conn) {
				fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(msgStart)+20, msgStart)
			},
			wantErr: true, wantStatus: 200, wantSuccess: 0, wantUpErr: 1, wantInTok: 7,
		},
		{
			name: "fixed_sse_complete_no_message_stop",
			respond: func(c net.Conn) {
				fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(msgStart), msgStart)
			},
			wantErr: false, wantStatus: 200, wantSuccess: 1, wantUpErr: 0, wantInTok: 7,
		},
		{
			name: "chunked_sse_complete",
			respond: func(c net.Conn) {
				fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(msgStart), msgStart)
			},
			wantErr: false, wantStatus: 200, wantSuccess: 1, wantUpErr: 0, wantInTok: 7,
		},
		{
			name: "chunked_sse_truncated",
			respond: func(c net.Conn) {
				fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", len(msgStart), msgStart)
			},
			wantErr: true, wantStatus: 200, wantSuccess: 0, wantUpErr: 1, wantInTok: 7,
		},
		{
			name: "close_delimited_sse_complete",
			respond: func(c net.Conn) {
				fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\n\r\n%s", msgStart)
			},
			wantErr: false, wantStatus: 200, wantSuccess: 1, wantUpErr: 0, wantInTok: 7,
		},
		{
			name: "non_stream_short_read",
			respond: func(c net.Conn) {
				body := `{"model":"m","usage":{"input_tokens":7}}`
				fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(body)+10, body)
			},
			wantErr: false, wantStatus: 502, wantSuccess: 0, wantUpErr: 1, wantInTok: 0,
		},
		{
			name: "status_429_truncated_single_error",
			respond: func(c net.Conn) {
				body := "event: error\ndata: {\"type\":\"error\"}\n\n"
				fmt.Fprintf(c, "HTTP/1.1 429 Too Many Requests\r\nContent-Type: text/event-stream\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(body)+20, body)
			},
			wantErr: true, wantStatus: 429, wantSuccess: 0, wantUpErr: 1, wantInTok: 0,
		},
		{
			name: "status_503_truncated_single_error",
			respond: func(c net.Conn) {
				body := "event: error\ndata: {\"type\":\"error\"}\n\n"
				fmt.Fprintf(c, "HTTP/1.1 503 Service Unavailable\r\nContent-Type: text/event-stream\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(body)+20, body)
			},
			wantErr: true, wantStatus: 503, wantSuccess: 0, wantUpErr: 1, wantInTok: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			upURL, hits := startRawTCPServer(t, tc.respond)
			logPath := filepath.Join(t.TempDir(), "requests.jsonl")
			g, err := New(Config{Solver: Endpoint{URL: upURL, Key: "up"}, Log: logPath})
			if err != nil {
				t.Fatal(err)
			}
			gwURL, err := g.Start()
			if err != nil {
				t.Fatal(err)
			}
			defer g.Stop()

			key, err := g.Issue("r", "dev", "m", nil, "solver")
			if err != nil {
				t.Fatal(err)
			}
			resp, _, readErr := doTCPRequest(t, gwURL, key)
			if tc.wantErr && readErr == nil {
				t.Fatalf("expected downstream read error, got nil (status=%d)", resp.StatusCode)
			}
			if !tc.wantErr && readErr != nil {
				t.Fatalf("unexpected downstream read error: %v", readErr)
			}
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status=%d, want %d", resp.StatusCode, tc.wantStatus)
			}
			receipt, err := g.CloseKey(key, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			pool := g.PoolUsage("dev")
			rows := readJSONLLines(t, logPath)
			if hits.Load() != 1 || len(rows) != 1 {
				t.Fatalf("hits=%d logRows=%d (want 1, 1)", hits.Load(), len(rows))
			}
			for label, obj := range map[string]object{"receipt": receipt, "pool": pool} {
				if obj["requests"] != int64(1) || obj["successful_responses"] != tc.wantSuccess || obj["upstream_errors"] != tc.wantUpErr || obj["input_tokens"] != tc.wantInTok {
					t.Fatalf("%s mismatch: %+v", label, obj)
				}
			}
		})
	}
}

func TestA1DownstreamDisconnectUpstreamCompletes(t *testing.T) {
	chunk1 := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":7}}}\n\n"
	chunk2 := "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":11}}\n\n"
	total := chunk1 + chunk2
	firstSent := make(chan struct{})
	proceed := make(chan struct{})
	upURL, hits := startRawTCPServer(t, func(c net.Conn) {
		fmt.Fprintf(c, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(total), chunk1)
		close(firstSent)
		<-proceed
		_, _ = io.WriteString(c, chunk2)
	})
	logPath := filepath.Join(t.TempDir(), "requests.jsonl")
	g, err := New(Config{Solver: Endpoint{URL: upURL, Key: "up"}, Log: logPath})
	if err != nil {
		t.Fatal(err)
	}
	gwURL, err := g.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer g.Stop()

	key, _ := g.Issue("r", "dev", "m", nil, "solver")
	_, addr, _ := strings.Cut(gwURL, "://")
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"model":"m","messages":[]}`
	fmt.Fprintf(conn, "POST /v1/messages HTTP/1.1\r\nHost: %s\r\nx-api-key: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s", addr, key, len(body), body)
	<-firstSent
	var buf bytes.Buffer
	tmp := make([]byte, 512)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	for !strings.Contains(buf.String(), "message_start") {
		n, err := conn.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
		}
		if err != nil {
			t.Fatalf("failed reading first SSE chunk: %v", err)
		}
	}
	_ = conn.Close()
	close(proceed)

	receipt, err := g.CloseKey(key, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	pool := g.PoolUsage("dev")
	rows := readJSONLLines(t, logPath)
	if hits.Load() != 1 || len(rows) != 1 {
		t.Fatalf("hits=%d logRows=%d (want 1, 1)", hits.Load(), len(rows))
	}
	if receipt["requests"] != int64(1) || receipt["successful_responses"] != int64(1) || receipt["upstream_errors"] != int64(0) || receipt["input_tokens"] != int64(7) || receipt["output_tokens"] != int64(11) {
		t.Fatalf("receipt=%+v", receipt)
	}
	if pool["requests"] != int64(1) || pool["successful_responses"] != int64(1) || pool["output_tokens"] != int64(11) {
		t.Fatalf("pool=%+v", pool)
	}
}
