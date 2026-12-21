// Package gateway meters model traffic for solver and developer runs.
package gateway

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

type Endpoint struct{ URL, Key, Header, Prefix string }
type Config struct {
	Lifetime          context.Context `json:"-"`
	Solver            Endpoint
	Developer         *Endpoint
	Listen, Host, Log string
	Timeout           float64
}

type budget struct {
	usage
	caps   Caps
	active int
}

type credential struct {
	budget
	owner, pool, model, role string
	closed                   bool
}

type Gateway struct {
	mu           sync.Mutex
	cfg          Config
	creds        map[string]*credential
	pools        map[string]*budget
	active       int
	changed      chan struct{}
	deadline     time.Time
	failed       error
	server, unix *http.Server
	transport    *http.Transport
}

func New(cfg Config) (*Gateway, error) {
	for _, up := range []*Endpoint{&cfg.Solver, cfg.Developer} {
		if up == nil {
			continue
		}
		u, err := url.Parse(up.URL)
		if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != "http" && u.Scheme != "https") || up.Key == "" {
			return nil, errors.New("invalid model endpoint")
		}
		if up.Header == "" {
			up.Header = "x-api-key"
		}
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 600
	}
	g := &Gateway{cfg: cfg, creds: map[string]*credential{}, pools: map[string]*budget{}, changed: make(chan struct{}), transport: newTransport(time.Duration(cfg.Timeout * float64(time.Second)))}
	if cfg.Log != "" {
		f, err := os.Open(cfg.Log)
		if errors.Is(err, os.ErrNotExist) {
			return g, nil
		}
		if err != nil {
			return nil, err
		}
		defer f.Close()
		reader := bufio.NewReader(f)
		for {
			line, err := reader.ReadBytes('\n')
			if err != nil && err != io.EOF {
				return nil, err
			}
			row := parse(line)
			if pool, _ := row["pool"].(string); pool != "" {
				p := g.pool(pool)
				for _, k := range counters {
					p.counts[k] += number(row[k])
				}
				params, _ := row["params"].(object)
				p.group(params, number(row["requests"]))
			}
			if err == io.EOF {
				break
			}
		}
	}
	return g, nil
}

func (g *Gateway) pool(name string) *budget {
	if g.pools[name] == nil {
		g.pools[name] = &budget{usage: newUsage()}
	}
	return g.pools[name]
}
func (g *Gateway) SetDeadline(t time.Time) { g.mu.Lock(); defer g.mu.Unlock(); g.deadline = t }
func (g *Gateway) SetCaps(pool string, caps Caps) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pool(pool).caps = maps.Clone(caps)
}
func (g *Gateway) Exceeded(pool string) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := g.pool(pool)
	return p.exceeded(p.caps)
}
func (g *Gateway) Inflight(pool string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pool(pool).active
}
func (g *Gateway) PoolUsage(pool string) object {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.pool(pool).report(true)
}

func (g *Gateway) Issue(owner, pool, model string, caps Caps, role string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failed != nil {
		return "", g.failed
	}
	if role != "solver" && role != "developer" {
		return "", errors.New("invalid upstream role")
	}
	if g.cfg.Developer == nil {
		role = "solver"
	}
	if caps == nil {
		caps = Caps{}
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	key := "hb-" + base64.RawURLEncoding.EncodeToString(raw)
	g.creds[key] = &credential{budget: budget{usage: newUsage(), caps: maps.Clone(caps)}, owner: owner, pool: pool, model: model, role: role}
	g.pool(pool)
	return key, nil
}

// Called with mu held. Notifications replace the channel under the same lock
// so a settlement cannot be lost between checking active and starting to wait.
func (g *Gateway) wait(active *int, timeout time.Duration) bool {
	var timer <-chan time.Time
	if timeout >= 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		timer = t.C
	}
	for *active != 0 {
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-timer:
			g.mu.Lock()
			return *active == 0
		case <-changed:
			g.mu.Lock()
		}
	}
	return true
}

func (g *Gateway) WaitIdle(timeout time.Duration) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.wait(&g.active, timeout)
}

func (g *Gateway) CloseKey(key string, timeout time.Duration) (object, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.creds[key]
	if c == nil {
		return nil, errors.New("unknown key")
	}
	c.closed = true
	g.wait(&c.active, timeout)
	if g.failed != nil {
		return nil, g.failed
	}
	out := c.report(true)
	out["owner"], out["pool"], out["model"], out["caps"], out["in_flight_at_close"] = c.owner, c.pool, c.model, c.caps, c.active
	if c.role == "developer" {
		out["upstream"] = c.role
	}
	return out, nil
}

type refusal struct {
	status                int
	kind, message, reason string
}

func (g *Gateway) admit(token, method string, req object) (*credential, *refusal) {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := g.creds[token]
	if c == nil || c.closed {
		return nil, &refusal{401, "authentication_error", "unknown or revoked key", ""}
	}
	c.active++
	g.active++
	if g.failed != nil {
		return c, &refusal{503, "api_error", "usage log unavailable", "budget"}
	}
	if !g.deadline.IsZero() && !time.Now().Before(g.deadline) {
		return c, &refusal{403, "permission_error", "project time expired", "budget"}
	}
	if method != "GET" && req["model"] != c.model {
		return c, &refusal{403, "permission_error", "model not allowed; this key may use " + c.model, "model"}
	}
	p := g.pool(c.pool)
	over := append(c.exceeded(c.caps), p.exceeded(p.caps)...)
	if limit, ok := p.caps["requests"]; ok && p.counts["requests"]+int64(p.active) >= limit {
		over = append(over, "pool request slots exhausted")
	}
	if len(over) > 0 {
		return c, &refusal{403, "permission_error", "budget reached: " + strings.Join(over, "; "), "budget"}
	}
	p.active++
	return c, nil
}

func (g *Gateway) settle(c *credential, u *usage, entry object, denied *refusal) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if denied == nil {
		maps.Copy(entry, u.report(false))
	} else {
		entry["refused"] = denied.message
		u.refused[denied.reason] = 1
	}
	if c != nil {
		p := g.pool(c.pool)
		params, _ := entry["params"].(object)
		c.add(u, params)
		p.add(u, params)
		if denied == nil {
			p.active--
		}
		c.active--
		g.active--
		close(g.changed)
		g.changed = make(chan struct{})
	}
	if g.cfg.Log != "" && g.failed == nil {
		f, err := os.OpenFile(g.cfg.Log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
		if err == nil {
			err = json.NewEncoder(f).Encode(entry)
			err = errors.Join(err, f.Close())
		}
		if err != nil {
			g.failed = errors.New("cannot persist model usage")
		}
	}
	return g.failed
}
