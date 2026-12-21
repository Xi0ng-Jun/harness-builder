package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSharedBudget(t *testing.T) {
	entered, release := make(chan struct{}, 20), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "upstream" || r.URL.RequestURI() != "/api/v1/messages?q=1" {
			t.Error("routing")
		}
		entered <- struct{}{}
		<-release
		fmt.Fprint(w, `{"model":"reply","usage":{"input_tokens":1,"output_tokens":2}}`)
	}))
	defer upstream.Close()
	cfg := Config{Solver: Endpoint{URL: upstream.URL + "/api/v1", Key: "upstream"}, Log: filepath.Join(t.TempDir(), "requests.jsonl")}
	g, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer g.Stop()
	g.SetCaps("dev", Caps{"requests": 1})
	first, err := g.Issue("run", "dev", "m", nil, "solver")
	if err != nil {
		t.Fatal(err)
	}
	second, err := g.Issue("dev", "dev", "m", nil, "developer")
	if err != nil {
		t.Fatal(err)
	}
	request := func(key string) int {
		r := httptest.NewRequest("POST", "/v1/messages?q=1", strings.NewReader(`{"model":"m","messages":["private"]}`))
		r.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if request(first) != 200 {
			t.Error("first request failed")
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("timeout")
	}
	if g.Inflight("dev") != 1 || g.WaitIdle(0) {
		t.Error("missing reservation")
	}
	receipt, err := g.CloseKey(first, 0)
	if err != nil || receipt["in_flight_at_close"] != 1 {
		t.Error(receipt, err)
	}
	var refused sync.WaitGroup
	for i := 0; i < 10; i++ {
		refused.Add(1)
		go func() {
			defer refused.Done()
			if request(second) != 403 {
				t.Error("request escaped shared budget")
			}
		}()
	}
	done := make(chan struct{})
	go func() { refused.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Error("admission stalled")
	}
	close(release)
	wg.Wait()
	refused.Wait()
	if !g.WaitIdle(time.Second) || request(first) != 401 {
		t.Fatal("revocation failed")
	}
	log, err := os.ReadFile(cfg.Log)
	if err != nil || strings.Contains(string(log), "private") || strings.Contains(string(log), first) {
		t.Fatal("unexpected request log", err)
	}
	again, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Stop()
	again.SetCaps("dev", Caps{"total_tokens": 3})
	if len(again.Exceeded("dev")) != 1 {
		t.Fatal(again.PoolUsage("dev"))
	}
}

func TestStreamUsage(t *testing.T) {
	var u meter
	for _, s := range []string{`data: {"type":"message_start","message":{"model":"m","usage":{"input_tokens":9,"cache_creation_input_tokens":2}}}`, `data: {"usage":{"output_tokens":3}}`, `data: {"usage":{"output_tokens":5}}`, `data: [DONE]`} {
		for _, b := range []byte(s + "\r\n") {
			u.feed([]byte{b})
		}
	}
	if u.model != "m" || u.counts["input_tokens"] != 9 || u.counts["output_tokens"] != 5 || u.counts["cache_write_tokens"] != 2 {
		t.Fatal(u)
	}
}

func TestDeadline(t *testing.T) {
	g, err := New(Config{Solver: Endpoint{URL: "http://127.0.0.1:1", Key: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Stop()
	key, err := g.Issue("owner", "p", "m", nil, "solver")
	if err != nil {
		t.Fatal(err)
	}
	g.SetDeadline(time.Now().Add(-time.Minute))
	r := httptest.NewRequest("GET", "/v1/models", nil)
	r.Header.Set("x-api-key", key)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 403 || !strings.Contains(w.Body.String(), "project time expired") {
		t.Fatal(w)
	}
}

func TestNoRedirectOrAutomaticRetry(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" {
			t.Error("followed redirect")
		}
		http.Redirect(w, r, "/other", 302)
	}))
	defer srv.Close()
	g, err := New(Config{Solver: Endpoint{URL: srv.URL, Key: "test"}})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Stop()
	key, _ := g.Issue("owner", "p", "m", nil, "solver")
	r := httptest.NewRequest("GET", "/v1/models", nil)
	r.Header.Set("x-api-key", key)
	w := httptest.NewRecorder()
	g.ServeHTTP(w, r)
	if w.Code != 302 {
		t.Fatal(w)
	}
}

func TestControlEOF(t *testing.T) {
	input, writer := io.Pipe()
	output, sender := io.Pipe()
	ended := make(chan error, 1)
	go func() { ended <- Control(input, sender); sender.Close() }()
	fmt.Fprintln(writer, `{"solver":{"url":"http://localhost","key":"test"}}`)
	var msg struct{ Result string }
	if err := json.NewDecoder(output).Decode(&msg); err != nil || msg.Result == "" {
		t.Fatal(msg, err)
	}
	writer.Close()
	select {
	case err := <-ended:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("gateway orphaned")
	}
}
