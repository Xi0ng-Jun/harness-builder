package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type timedConn struct {
	net.Conn
	timeout time.Duration
}

func (c timedConn) Read(p []byte) (int, error) {
	c.SetReadDeadline(time.Now().Add(c.timeout))
	return c.Conn.Read(p)
}
func (c timedConn) Write(p []byte) (int, error) {
	c.SetWriteDeadline(time.Now().Add(c.timeout))
	return c.Conn.Write(p)
}

func newTransport(timeout time.Duration) *http.Transport {
	dial := net.Dialer{Timeout: timeout}
	return &http.Transport{DisableKeepAlives: true, DisableCompression: true, TLSHandshakeTimeout: timeout,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dial.DialContext(ctx, network, address)
			if err != nil {
				return nil, err
			}
			return timedConn{conn, timeout}, nil
		}}
}

func (up Endpoint) target(path string) string {
	u, _ := url.Parse(up.URL)
	base := strings.TrimRight(u.EscapedPath(), "/")
	req, query, hasQuery := strings.Cut(path, "?")
	if !strings.HasPrefix(req, "/") {
		req = "/" + req
	}
	joined := base + req
	parts := func(s string) []string { return strings.FieldsFunc(s, func(r rune) bool { return r == '/' }) }
	a, b := parts(base), parts(req)
	for i := min(len(a), len(b)); i > 0; i-- {
		if slices.Equal(a[len(a)-i:], b[:i]) {
			joined = base
			if i < len(b) {
				joined += "/" + strings.Join(b[i:], "/")
				if strings.HasSuffix(req, "/") {
					joined += "/"
				}
			}
			break
		}
	}
	if hasQuery {
		joined += "?" + query
	}
	return u.Scheme + "://" + u.Host + joined
}

func copyHeaders(dst, src http.Header) {
	for k, values := range src {
		switch strings.ToLower(k) {
		case "connection", "keep-alive", "proxy-authenticate", "proxy-authorization", "te", "trailer", "trailers", "transfer-encoding", "upgrade", "host", "content-length", "x-api-key", "authorization", "accept-encoding":
			continue
		}
		for _, v := range values {
			dst.Add(k, v)
		}
	}
	for _, v := range src.Values("Connection") {
		for _, name := range strings.Split(v, ",") {
			dst.Del(strings.TrimSpace(name))
		}
	}
}

func reply(w http.ResponseWriter, status int, kind, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(object{"type": "error", "error": object{"type": kind, "message": message}})
}

type Probe struct {
	Model, Role, API string
	Prompt           *string
}

// Host probes and intake prompts run outside experiment budgets, as before.
// They never start a listener or accept a caller-supplied request path.
func (g *Gateway) Ask(p Probe) (object, error) {
	up := g.cfg.Solver
	if p.Role == "developer" && g.cfg.Developer != nil {
		up = *g.cfg.Developer
	}
	if p.Role != "solver" && p.Role != "developer" {
		return nil, errors.New("unknown upstream role")
	}
	payload := object{"model": p.Model}
	switch p.API {
	case "messages":
		text, limit := "hi", 1
		if p.Prompt != nil {
			text, limit = *p.Prompt, 4096
		}
		payload["max_tokens"] = limit
		payload["messages"] = []object{{"role": "user", "content": text}}
	case "responses":
		payload["input"], payload["max_output_tokens"], payload["store"] = "hi", 16, false
	default:
		return nil, errors.New("unknown API format")
	}
	raw, _ := json.Marshal(payload)
	failure := errors.New("upstream request failed")
	req, err := http.NewRequest("POST", up.target("/v1/"+p.API), bytes.NewReader(raw))
	if err != nil {
		return nil, failure
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	req.Header[up.Header] = []string{up.Prefix + up.Key}
	if p.API == "messages" {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	resp, err := g.transport.RoundTrip(req)
	if err != nil {
		return nil, failure
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, failure
	}
	body := string(data)
	keys := []string{g.cfg.Solver.Key}
	if g.cfg.Developer != nil && g.cfg.Developer.Key != keys[0] {
		keys = append(keys, g.cfg.Developer.Key)
		if len(keys[0]) < len(keys[1]) {
			slices.Reverse(keys)
		}
	}
	for _, key := range keys {
		body = strings.ReplaceAll(body, key, "***")
	}
	return object{"status": resp.StatusCode, "body": body}, nil
}

// requestKey returns the credential a caller presents: x-api-key first,
// otherwise an Authorization Bearer token. Leases use the same extraction.
func requestKey(r *http.Request) string {
	key := strings.TrimSpace(r.Header.Get("x-api-key"))
	if scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " "); key == "" && ok && strings.EqualFold(scheme, "bearer") {
		key = strings.TrimSpace(token)
	}
	return key
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := g.now()
	if r.Method != "GET" && r.Method != "POST" {
		reply(w, 405, "invalid_request_error", "unsupported method")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		reply(w, 400, "invalid_request_error", "incomplete request")
		return
	}
	key := requestKey(r)
	var req object
	if r.Method != "GET" {
		req = parse(body)
	}
	entry := object{"time": g.now().UTC().Format("2006-01-02T15:04:05-07:00"), "owner": nil, "pool": nil, "method": r.Method, "path": r.URL.RequestURI()}
	if params := parameters(req, r.Header.Get("anthropic-beta")); params != nil {
		entry["params"] = params
	}
	c, aux, denied := g.admit(key, r.Method, r.URL.RequestURI(), req)
	u := newUsage()
	settled := false
	settle := func(status int) error {
		if settled {
			return nil
		}
		settled = true
		entry["status"] = status
		u.seconds = max(0, g.now().Sub(start).Seconds())
		return g.settle(c, &u, entry, denied, aux)
	}
	defer settle(0)
	up := g.cfg.Solver
	if c != nil {
		entry["owner"], entry["pool"] = c.owner, c.pool
		if c.role == "developer" {
			entry["upstream"] = c.role
			up = *g.cfg.Developer
		}
	}
	if denied != nil {
		settle(denied.status)
		reply(w, denied.status, denied.kind, denied.message)
		return
	}
	u.counts["requests"] = 1
	fail := func() {
		u.counts["upstream_errors"] = 1
		settle(502)
		reply(w, 502, "api_error", "upstream request failed")
	}
	// Keep metering when the downstream client goes away. RoundTrip does not
	// follow redirects or forward credentials to a second endpoint.
	request, err := http.NewRequest(r.Method, up.target(r.URL.RequestURI()), bytes.NewReader(body))
	if err != nil {
		fail()
		return
	}
	// A downstream disconnect is not a cancellation, but the approving
	// experiment's deadline must also bound an in-flight model call.
	if g.cfg.Lifetime != nil {
		request = request.WithContext(g.cfg.Lifetime)
	}
	copyHeaders(request.Header, r.Header)
	// Preserve the configured spelling used by existing upstream adapters.
	request.Header.Del(up.Header)
	request.Header[up.Header] = []string{up.Prefix + up.Key}
	request.Header.Set("Accept-Encoding", "identity")
	sent := g.now()
	g.beginWait(c, sent)
	waiting := true
	stopWait := func(at time.Time) {
		if waiting {
			waiting = false
			g.endWait(c, at)
		}
	}
	defer func() { stopWait(g.now()) }()
	resp, err := g.transport.RoundTrip(request)
	doneWait := g.now()
	stopWait(doneWait)
	u.wait = max(0, doneWait.Sub(sent).Seconds())
	if err != nil {
		fail()
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == 429 || resp.StatusCode >= 500 {
		u.counts["upstream_errors"] = 1
	}
	var m meter
	finish := func(complete bool) error {
		if !complete {
			u.counts["upstream_errors"] = 1
		} else if resp.StatusCode/100 == 2 {
			u.counts["successful_responses"] = 1
		}
		mapsUsage(&u, &m)
		return settle(resp.StatusCode)
	}
	head := func() {
		copyHeaders(w.Header(), resp.Header)
		w.Header().Del("Content-Encoding")
		w.WriteHeader(resp.StatusCode)
	}
	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			fail()
			return
		}
		m.read(data)
		if finish(true) != nil {
			reply(w, 503, "api_error", "usage log unavailable")
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		head()
		w.Write(data)
		return
	}
	head()
	flusher := http.NewResponseController(w)
	connected := flusher.Flush() == nil
	chunk := make([]byte, 65536)
	for {
		n, err := resp.Body.Read(chunk)
		if n > 0 {
			m.feed(chunk[:n])
			if connected {
				_, e := w.Write(chunk[:n])
				connected = e == nil && flusher.Flush() == nil
			}
		}
		if err != nil {
			m.feed([]byte{'\n'})
			if finish(err == io.EOF) != nil || err != io.EOF {
				panic(http.ErrAbortHandler)
			}
			return
		}
	}
}

func mapsUsage(u *usage, m *meter) {
	for k, n := range m.counts {
		u.counts[k] = n
	}
	if m.model != "" {
		u.models = append(u.models, m.model)
	}
}

func (g *Gateway) serve(network, address string) (*http.Server, net.Addr, error) {
	ln, err := net.Listen(network, address)
	if err != nil {
		return nil, nil, err
	}
	s := &http.Server{Handler: g, ReadHeaderTimeout: 30 * time.Second}
	go s.Serve(ln)
	return s, ln.Addr(), nil
}

func (g *Gateway) Start() (string, error) {
	if g.server != nil {
		return "", errors.New("gateway already started")
	}
	addr := g.cfg.Listen
	if addr == "" {
		addr = "127.0.0.1:0"
	}
	s, a, err := g.serve("tcp", addr)
	if err != nil {
		return "", err
	}
	g.server = s
	host, port, _ := net.SplitHostPort(a.String())
	if g.cfg.Host != "" {
		host = g.cfg.Host
	}
	return "http://" + net.JoinHostPort(host, port), nil
}
func (g *Gateway) StartUnix(path string) error {
	if g.unix != nil {
		return errors.New("Unix socket already running")
	}
	s, _, err := g.serve("unix", path)
	g.unix = s
	return err
}
func (g *Gateway) StopUnix() {
	if g.unix != nil {
		g.unix.Close()
		g.unix = nil
	}
}
func (g *Gateway) Stop() {
	g.StopUnix()
	if g.server != nil {
		g.server.Close()
		g.server = nil
	}
	g.transport.CloseIdleConnections()
}
