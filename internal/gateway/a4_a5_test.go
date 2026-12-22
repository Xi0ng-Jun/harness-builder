package gateway

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestA42WaitWallUnionControllableClock(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var cur atomic.Int64
	clock := func() time.Time { return base.Add(time.Duration(cur.Load())) }
	setSec := func(s int64) { cur.Store(s * int64(time.Second)) }

	g, err := New(Config{Solver: Endpoint{URL: "http://127.0.0.1:1", Key: "k"}, Now: clock})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Stop()

	setSec(0)
	k1, _ := g.Issue("r1", "dev", "m", nil, "solver")
	k2, _ := g.Issue("r2", "dev", "m", nil, "solver")
	c1 := g.creds[k1]
	c2 := g.creds[k2]

	// Overlapping intervals [0,4] and [1,5] => union 5s.
	setSec(0)
	g.beginWait(c1, clock())
	setSec(1)
	g.beginWait(c1, clock())
	setSec(4)
	g.endWait(c1, clock())
	setSec(5)
	g.endWait(c1, clock())
	// Containment [6,10] and [7,8] => union +4s (total 9s).
	setSec(6)
	g.beginWait(c1, clock())
	setSec(7)
	g.beginWait(c1, clock())
	setSec(8)
	g.endWait(c1, clock())
	setSec(10)
	g.endWait(c1, clock())
	// Serial [12,13] => union +1s (total 10s).
	setSec(12)
	g.beginWait(c1, clock())
	setSec(13)
	g.endWait(c1, clock())

	// Independent credential k2 waiting [2,5] => 3s, unaffected by k1.
	setSec(2)
	g.beginWait(c2, clock())
	setSec(5)
	g.endWait(c2, clock())

	// Still waiting at cutoff: started at 14, sealed at 16, CloseKey at 21 (5s grace excluded).
	setSec(14)
	g.beginWait(c1, clock())
	g.SealKey(k1, base, base.Add(16*time.Second))
	setSec(21)
	g.endWait(c1, clock()) // must be ignored after seal

	r1, err := g.CloseKey(k1, 0)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := g.CloseKey(k2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r1["wait_wall_seconds"] != float64(12) {
		t.Fatalf("k1 wait_wall_seconds=%v, want 12", r1["wait_wall_seconds"])
	}
	if r2["wait_wall_seconds"] != float64(3) {
		t.Fatalf("k2 wait_wall_seconds=%v, want 3", r2["wait_wall_seconds"])
	}
}

func TestA51IsAuxiliary(t *testing.T) {
	cases := []struct {
		up, method, uri string
		want            bool
	}{
		{"http://host", "GET", "/v1/models", true},
		{"http://host", "GET", "/models", true},
		{"http://host", "GET", "/v1/models?limit=10", true},
		{"http://host", "GET", "/v1/models/claude-3", true},
		{"http://host", "POST", "/v1/messages/count_tokens?beta=true", true},
		{"http://host", "POST", "/v1/responses/input_tokens", true},
		{"http://host/api/v1", "GET", "/v1/models", true},
		{"http://host/api/v1", "POST", "/api/v1/messages/count_tokens?beta=true", true},
		{"http://host/prefix", "GET", "/v1/models", true},
		{"http://host/api/v1", "GET", "/other/v1/models", false},
		{"http://host", "GET", "/api/v1/models", false},
		{"http://host", "GET", "/v1/models/", false},
		{"http://host", "GET", "/v1/unknown", false},
		{"http://host", "POST", "/v1/messages", false},
		{"http://host", "POST", "/v1/responses", false},
		{"http://host", "POST", "/v1/messages/batches", false},
		{"http://host", "POST", "/v1/messages/../messages/count_tokens", false},
		{"http://host", "GET", "/v1//models", false},
		{"http://host", "GET", "/v1/models%2fextra", false},
		{"http://host", "POST", "/v1/models", false},
		{"http://host", "GET", "/v1/messages/count_tokens", false},
	}
	for _, tc := range cases {
		got := isAuxiliary(Endpoint{URL: tc.up}, tc.method, tc.uri)
		if got != tc.want {
			t.Errorf("isAuxiliary(%q, %q, %q) = %v, want %v", tc.up, tc.method, tc.uri, got, tc.want)
		}
	}
}

func TestA52RequestCapsMatrix(t *testing.T) {
	t.Run("cap_N_under_high_concurrency", func(t *testing.T) {
		var hits atomic.Int64
		entered := make(chan struct{}, 20)
		release := make(chan struct{})
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			entered <- struct{}{}
			<-release
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"model":"m","usage":{"input_tokens":1,"output_tokens":1}}`)
		}))
		defer up.Close()
		logPath := filepath.Join(t.TempDir(), "requests.jsonl")
		g, err := New(Config{Solver: Endpoint{URL: up.URL, Key: "k"}, Log: logPath})
		if err != nil {
			t.Fatal(err)
		}
		defer g.Stop()

		const limit = 3
		const callers = 12
		key, _ := g.Issue("r", "dev", "m", Caps{"requests": limit}, "solver")
		codes := make([]int, callers)
		var wg sync.WaitGroup
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m","messages":[]}`))
				req.Header.Set("x-api-key", key)
				w := httptest.NewRecorder()
				g.ServeHTTP(w, req)
				codes[idx] = w.Code
			}(i)
		}
		for i := 0; i < limit; i++ {
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				close(release)
				t.Fatal("timed out waiting for admitted requests")
			}
		}
		time.Sleep(50 * time.Millisecond)
		if hits.Load() != limit {
			close(release)
			wg.Wait()
			t.Fatalf("upstream received %d concurrent requests, want %d", hits.Load(), limit)
		}
		close(release)
		wg.Wait()
		receipt, err := g.CloseKey(key, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		okCount, refuseCount := 0, 0
		for _, c := range codes {
			switch c {
			case 200:
				okCount++
			case 403:
				refuseCount++
			default:
				t.Fatalf("unexpected status %d", c)
			}
		}
		if okCount != limit || refuseCount != callers-limit || receipt["requests"] != int64(limit) {
			t.Fatalf("ok=%d refused=%d receipt=%+v", okCount, refuseCount, receipt)
		}
		pool := g.PoolUsage("dev")
		if pool["requests"] != int64(limit) {
			t.Fatalf("pool=%+v", pool)
		}
		rows := readJSONLLines(t, logPath)
		if len(rows) != callers {
			t.Fatalf("log rows=%d, want %d", len(rows), callers)
		}
	})

	t.Run("cap_zero_and_uncapped_and_failure", func(t *testing.T) {
		var hits atomic.Int64
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(500)
		}))
		defer up.Close()
		g, _ := New(Config{Solver: Endpoint{URL: up.URL, Key: "k"}})
		defer g.Stop()

		do := func(key string) int {
			req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"m","messages":[]}`))
			req.Header.Set("x-api-key", key)
			w := httptest.NewRecorder()
			g.ServeHTTP(w, req)
			return w.Code
		}
		kZero, _ := g.Issue("z", "p", "m", Caps{"requests": 0}, "solver")
		if do(kZero) != 403 || hits.Load() != 0 {
			t.Fatal("requests=0 must refuse immediately")
		}
		// Credential cap=2, pool cap=1 shared across two keys: pool wins at 1.
		g.SetCaps("shared", Caps{"requests": 1})
		ka, _ := g.Issue("a", "shared", "m", Caps{"requests": 2}, "solver")
		kb, _ := g.Issue("b", "shared", "m", Caps{"requests": 2}, "solver")
		if do(ka) != 500 || do(ka) != 403 || do(kb) != 403 || hits.Load() != 1 {
			t.Fatalf("shared pool / upstream 500 accounting mismatch: hits=%d", hits.Load())
		}
		ra, _ := g.CloseKey(ka, time.Second)
		if ra["requests"] != int64(1) || ra["upstream_errors"] != int64(1) {
			t.Fatalf("ra=%+v", ra)
		}
	})
}
