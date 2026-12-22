package worker

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"harness-builder/internal/gateway"
)

func TestA1WorkerVerdictFixedSSE(t *testing.T) {
	const msgStart = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":7}}}\n\n"
	meta := `{"backend":"trusted-native","isolation_passed":false,"agent_started":true,"model":"m","settings":{"reasoning_effort":"max"}}`
	for _, tc := range []struct {
		name      string
		extraLen  int
		wantCode  int
		wantError bool
	}{
		{"truncated", 20, 10, true},
		{"complete", 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				_, _ = http.ReadRequest(bufio.NewReader(conn))
				fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nConnection: close\r\nContent-Length: %d\r\n\r\n%s", len(msgStart)+tc.extraLen, msgStart)
			}()
			g, err := gateway.New(gateway.Config{Solver: gateway.Endpoint{URL: "http://" + ln.Addr().String(), Key: "k"}})
			if err != nil {
				t.Fatal(err)
			}
			gwURL, err := g.Start()
			if err != nil {
				t.Fatal(err)
			}
			defer g.Stop()
			key, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", dshMaxRules(t))
			req, _ := http.NewRequest("POST", gwURL+"/v1/messages", nil)
			req.Body = io.NopCloser(http.NoBody)
			// Send valid body containing model & effort.
			_ = req
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			body := `{"model":"m","output_config":{"effort":"max"},"messages":[]}`
			req2, _ := http.NewRequest("POST", gwURL+"/v1/messages", io.NopCloser(newStringReader(body)))
			req2.Header.Set("x-api-key", key)
			req2.Header.Set("content-type", "application/json")
			resp, err := client.Do(req2)
			if err != nil {
				t.Fatal(err)
			}
			_, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if (readErr != nil) != tc.wantError {
				t.Fatalf("readErr=%v wantError=%v", readErr, tc.wantError)
			}
			receipt, err := g.CloseKey(key, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			scene, runDir := setupDSHRunScene(t, "", meta)
			code, reason := runInvalidInDir(t, scene, runDir, receipt)
			if code != tc.wantCode {
				t.Fatalf("code=%d reason=%q want %d", code, reason, tc.wantCode)
			}
		})
	}
}

func newStringReader(s string) io.Reader {
	return &strReader{s: s}
}

type strReader struct {
	s string
	i int
}

func (r *strReader) Read(p []byte) (int, error) {
	if r.i >= len(r.s) {
		return 0, io.EOF
	}
	n := copy(p, r.s[r.i:])
	r.i += n
	return n, nil
}
