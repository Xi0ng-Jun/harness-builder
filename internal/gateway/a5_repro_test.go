package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestReproA52CredentialRequestCapConcurrent(t *testing.T) {
	entered := make(chan struct{}, 4)
	release := make(chan struct{})
	var upstreamHits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		entered <- struct{}{}
		<-release
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"m","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer upstream.Close()

	g, err := New(Config{Solver: Endpoint{URL: upstream.URL, Key: "upstream"}})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Stop()

	key, err := g.Issue("run", "dev", "m", Caps{"requests": 1}, "solver")
	if err != nil {
		t.Fatal(err)
	}

	doReq := func() int {
		r := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m","messages":[]}`))
		r.Header.Set("x-api-key", key)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w.Code
	}

	var wg sync.WaitGroup
	firstCode := 0
	wg.Add(1)
	go func() {
		defer wg.Done()
		firstCode = doReq()
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("timeout waiting for first request at upstream")
	}

	secondDone := make(chan int, 1)
	go func() {
		secondDone <- doReq()
	}()

	var secondCode int
	select {
	case secondCode = <-secondDone:
	case <-time.After(500 * time.Millisecond):
		// Second request was admitted and blocked at upstream!
		secondCode = 200
	}
	close(release)
	wg.Wait()
	if secondCode == 200 {
		// Wait for the blocked second request to finish if it entered upstream.
		select {
		case secondCode = <-secondDone:
		case <-time.After(3 * time.Second):
		}
	}

	receipt, err := g.CloseKey(key, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if firstCode != 200 || secondCode != 403 || upstreamHits.Load() != 1 || receipt["requests"] != int64(1) {
		t.Fatalf("first=%d second=%d upstreamHits=%d receiptRequests=%v (want 200, 403, 1, 1)",
			firstCode, secondCode, upstreamHits.Load(), receipt["requests"])
	}
}
