package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"harness-builder/internal/gateway"
	"harness-builder/internal/site"
)

type Runtime struct {
	*Session
	ctx        context.Context
	cancel     context.CancelFunc
	proxy      *gateway.Gateway
	url, scene string
	admit      sync.Mutex
	stopping   context.Context
	stopWork   context.CancelFunc
	finished   bool
	runsMu     sync.Mutex
	activeRuns []*activeRunInfo
	// examDomain is set only by Pack.OpenSitting inside the exam server.
	examDomain bool
}

func endpoints(m Object) (gateway.Config, error) {
	field := func(key string) string { v, _ := m[key].(string); return v }
	host := field("listen_host")
	if host == "" || host == "localhost" {
		host = "127.0.0.1"
	}
	port, _ := m["listen_port"].(int64)
	if !net.ParseIP(host).IsLoopback() || port < 0 || port > 65535 {
		return gateway.Config{}, errors.New("standalone model gateway requires a loopback listener")
	}
	cfg := gateway.Config{Listen: net.JoinHostPort(host, strconv.FormatInt(port, 10))}
	var err error
	cfg.Solver.URL, err = site.ExpandURL(field("upstream_url"))
	if err != nil {
		return cfg, err
	}
	cfg.Solver.Key = os.Getenv(field("upstream_key_env"))
	cfg.Solver.Header, cfg.Solver.Prefix = field("upstream_auth_header"), field("upstream_auth_prefix")
	if cfg.Solver.Header == "" {
		cfg.Solver.Header = "x-api-key"
	}
	dev := cfg.Solver
	if url := field("developer_upstream_url"); url != "" {
		dev.URL, err = site.ExpandURL(url)
		if err != nil {
			return cfg, err
		}
	}
	if key := field("developer_upstream_key_env"); key != "" {
		dev.Key = os.Getenv(key)
	}
	if m["developer_upstream_auth_header"] != nil || m["developer_upstream_auth_prefix"] != nil {
		dev.Header, dev.Prefix = field("developer_upstream_auth_header"), field("developer_upstream_auth_prefix")
		if dev.Header == "" {
			dev.Header = "x-api-key"
		}
	}
	if dev != cfg.Solver {
		cfg.Developer = &dev
	}
	return cfg, nil
}

func (s *Session) Start(ctx context.Context) (*Runtime, error) {
	if len(s.locks) != 2 || s.snapshot == "" {
		return nil, errors.New("open an approved experiment before starting a gateway")
	}
	if err := s.Plan.Recheck(ctx); err != nil {
		return nil, err
	}
	if err := s.verifySnapshot(); err != nil {
		return nil, err
	}
	if err := s.importBaseline(s.Plan.Inputs, s.Plan.Project.Tasks.Practice, true); err != nil {
		return nil, err
	}
	return s.startGateway(ctx, filepath.Join(s.State, "frozen/scenario"))
}

func (s *Session) startGateway(ctx context.Context, scene string) (*Runtime, error) {
	cfg, err := endpoints(s.Plan.Project.Station.Models)
	if err != nil {
		return nil, err
	}
	cfg.Log = filepath.Join(s.State, "model-requests.jsonl")
	if info, err := os.Lstat(cfg.Log); err == nil {
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return nil, errors.New("invalid usage log")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var cancel context.CancelFunc
	// Reuse the caller's timer when it already ends no later than the session:
	// a second timer for the same instant could cut in-flight model calls
	// before the caller observes its own deadline.
	if cur, ok := ctx.Deadline(); s.Deadline.IsZero() || ok && !cur.After(s.Deadline) {
		ctx, cancel = context.WithCancel(ctx)
	} else {
		ctx, cancel = context.WithDeadline(ctx, s.Deadline)
	}
	cfg.Lifetime = ctx
	if err = ctx.Err(); err != nil {
		cancel()
		return nil, err
	}
	g, err := gateway.New(cfg)
	if err != nil {
		cancel()
		return nil, err
	}
	// An interrupted request can be in the gateway log before its receipt is
	// committed. The reverse would silently restore previously spent budget.
	if s.head != "" {
		result, err := Results(s.State, false)
		if err != nil {
			cancel()
			return nil, err
		}
		costs := result["costs"].(Object)
		checks := []struct {
			pool    string
			settled Object
		}{
			{"check", costs["access_checks"].(Object)},
			{"baseline", costs["baseline"].(Object)},
			{"dev", costs["development"].(Object)["total"].(Object)},
			{"delivery", costs["delivery_trials"].(Object)},
		}
		for _, c := range checks {
			actual := g.PoolUsage(c.pool)
			for _, field := range []string{"requests", "input_tokens", "output_tokens"} {
				got, _ := actual[field].(int64)
				want, _ := c.settled[field].(int64)
				if got < want {
					cancel()
					return nil, fmt.Errorf("model request log is missing settled %s usage (%s)", c.pool, field)
				}
			}
		}
	}
	g.SetDeadline(s.Deadline)
	if budget, ok := s.Plan.Inputs["limits"].(Object)["dev_budget"].(Object); ok && len(budget) > 0 {
		caps := gateway.Caps{}
		for key, value := range budget {
			switch n := value.(type) {
			case int64:
				caps[key] = n
			case int:
				caps[key] = int64(n)
			case json.Number:
				v, err := n.Int64()
				if err != nil {
					cancel()
					return nil, errors.New("invalid development budget")
				}
				caps[key] = v
			default:
				cancel()
				return nil, errors.New("invalid development budget")
			}
		}
		g.SetCaps("dev", caps)
	} else if n := s.Plan.Project.Developer.Requests; n > 0 {
		g.SetCaps("dev", gateway.Caps{"requests": n})
	}
	url, err := g.Start()
	if err != nil {
		cancel()
		return nil, err
	}
	stopping, stopWork := context.WithCancel(context.Background())
	return &Runtime{Session: s, ctx: ctx, cancel: cancel, proxy: g, url: url, scene: scene, stopping: stopping, stopWork: stopWork}, nil
}

func (r *Runtime) Stop() {
	r.stopWork()
	r.cancel()
	r.proxy.Stop()
	r.proxy.WaitIdle(5 * time.Second)
}

func (r *Runtime) recheck() error {
	if len(r.locks) != 2 {
		return errors.New("experiment lock released")
	}
	if err := r.Plan.Recheck(r.ctx); err != nil {
		return err
	}
	if err := r.verifySnapshot(); err != nil {
		return fmt.Errorf("frozen inputs: %w", err)
	}
	return r.ctx.Err()
}
