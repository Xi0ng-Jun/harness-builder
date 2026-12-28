// Package opsserver serves developer operations over a request/response
// directory protocol (matching harness_builder.ops) or a Unix domain socket.
package opsserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sync"
	"time"
)

// DefaultPollInterval matches ops.POLL_SECONDS in the Python implementation.
const DefaultPollInterval = 200 * time.Millisecond

var requestIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,80}$`)

// Handler executes a single developer operation.
type Handler interface {
	Handle(ctx context.Context, op string, args map[string]any) (map[string]any, error)
}

// HandlerFunc adapts a plain function to Handler.
type HandlerFunc func(ctx context.Context, op string, args map[string]any) (map[string]any, error)

// Handle calls f.
func (f HandlerFunc) Handle(ctx context.Context, op string, args map[string]any) (map[string]any, error) {
	return f(ctx, op, args)
}

// Event records lifecycle milestones equivalent to op_refused, op_request, and op_done.
type Event struct {
	Kind  string
	ID    string
	Op    string
	Args  map[string]any
	OK    bool
	Error string
}

// Option configures a directory or Unix socket server.
type Option func(*options)

type options struct {
	pollInterval time.Duration
	onEvent      func(Event)
	pathMappings []PathMapping
}

// WithPollInterval overrides the directory polling interval.
func WithPollInterval(d time.Duration) Option {
	return func(o *options) {
		if d > 0 {
			o.pollInterval = d
		}
	}
}

// WithEventSink registers a callback invoked for op_refused, op_request, and op_done.
func WithEventSink(fn func(Event)) Option {
	return func(o *options) {
		o.onEvent = fn
	}
}

func applyOptions(opts []Option) options {
	o := options{pollInterval: DefaultPollInterval}
	for _, fn := range opts {
		if fn != nil {
			fn(&o)
		}
	}
	return o
}

// ValidRequestID reports whether id matches the ops.py request ID grammar.
func ValidRequestID(id string) bool {
	return requestIDPattern.MatchString(id)
}

// NewRequestID returns a fresh valid request ID in ops.py/client.py format.
func NewRequestID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return time.Now().Format("20060102T150405") + "-" + hex.EncodeToString(b[:])
}

// Reply is the JSON envelope returned by both transports.
type Reply struct {
	ID        string         `json:"id"`
	Op        *string        `json:"op"`
	OK        bool           `json:"ok"`
	Submitted bool           `json:"submitted,omitempty"`
	Result    map[string]any `json:"result,omitempty"`
	Error     string         `json:"error,omitempty"`
}

// MarshalJSON ensures successful replies always include "result" (even when {})
// while error and submitted replies omit it, matching ops.py.
func (r Reply) MarshalJSON() ([]byte, error) {
	if r.Submitted {
		return json.Marshal(struct {
			ID        string  `json:"id"`
			Op        *string `json:"op"`
			OK        bool    `json:"ok"`
			Submitted bool    `json:"submitted"`
		}{r.ID, r.Op, r.OK, true})
	}
	if r.OK {
		return json.Marshal(struct {
			ID     string         `json:"id"`
			Op     *string        `json:"op"`
			OK     bool           `json:"ok"`
			Result map[string]any `json:"result"`
		}{r.ID, r.Op, true, r.Result})
	}
	return json.Marshal(struct {
		ID    string  `json:"id"`
		Op    *string `json:"op"`
		OK    bool    `json:"ok"`
		Error string  `json:"error"`
	}{r.ID, r.Op, false, r.Error})
}

type asyncJob struct {
	done  chan struct{}
	reply Reply
}

type core struct {
	handler Handler
	opts    options
	mu      sync.Mutex
	jobs    map[string]*asyncJob
}

func newCore(h Handler, opts []Option) *core {
	return &core{
		handler: h,
		opts:    applyOptions(opts),
		jobs:    map[string]*asyncJob{},
	}
}

func (c *core) emit(ev Event) {
	if c.opts.onEvent != nil {
		c.opts.onEvent(ev)
	}
}

func (c *core) refuse(rid, msg string) {
	if len(rid) > 100 {
		rid = rid[:100]
	}
	c.emit(Event{Kind: "op_refused", ID: rid, Error: msg})
}

func decodeRequest(raw []byte) (string, map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var top map[string]any
	if err := dec.Decode(&top); err != nil || top == nil {
		return "", nil, errors.New("request is not JSON of the form {op, args}")
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return "", nil, errors.New("request is not JSON of the form {op, args}")
	}
	opVal, hasOp := top["op"]
	op, ok := opVal.(string)
	if !hasOp || !ok {
		return "", nil, errors.New("request is not JSON of the form {op, args}")
	}
	rawArgs, hasArgs := top["args"]
	if !hasArgs || rawArgs == nil {
		return op, map[string]any{}, nil
	}
	args, ok := rawArgs.(map[string]any)
	if !ok {
		return "", nil, errors.New("request is not JSON of the form {op, args}")
	}
	return op, args, nil
}

func (c *core) execute(ctx context.Context, rid, op string, args map[string]any) Reply {
	if op == "wait" {
		if target, ok := args["id"].(string); ok {
			if reply, found := c.waitJob(ctx, target, args["timeout"]); found {
				return reply
			}
		}
	}
	c.emit(Event{Kind: "op_request", ID: rid, Op: op, Args: args})
	opCopy := op
	reply := Reply{ID: rid, Op: &opCopy}
	func() {
		defer func() {
			if r := recover(); r != nil {
				reply.OK = false
				reply.Result = nil
				reply.Error = "internal error; consult the host log"
			}
		}()
		mappedArgs := args
		if len(c.opts.pathMappings) > 0 {
			var mapErr error
			mappedArgs, mapErr = mapArgsToHost(op, args, c.opts.pathMappings)
			if mapErr != nil {
				reply.OK = false
				reply.Error = mapErr.Error()
				return
			}
		}
		res, err := c.handler.Handle(ctx, op, mappedArgs)
		if err != nil {
			reply.OK = false
			reply.Error = err.Error()
			return
		}
		if len(c.opts.pathMappings) > 0 && res != nil {
			res = mapResultToContainer(op, res, c.opts.pathMappings)
		}
		reply.OK = true
		reply.Result = res
	}()
	c.emit(Event{Kind: "op_done", ID: rid, Op: op, OK: reply.OK, Error: reply.Error})
	return reply
}

func (c *core) handleRaw(ctx context.Context, rid string, raw []byte) (Reply, bool) {
	if !ValidRequestID(rid) {
		c.refuse(rid, "bad request id")
		return Reply{}, false
	}
	op, args, err := decodeRequest(raw)
	if err != nil {
		c.emit(Event{Kind: "op_request", ID: rid, Args: map[string]any{}})
		c.emit(Event{Kind: "op_done", ID: rid, OK: false, Error: err.Error()})
		return Reply{ID: rid, Op: nil, OK: false, Error: err.Error()}, true
	}
	return c.execute(ctx, rid, op, args), true
}

func (c *core) handleRawCanceled(rid string, raw []byte) (Reply, bool) {
	if !ValidRequestID(rid) {
		c.refuse(rid, "bad request id")
		return Reply{}, false
	}
	op, args, err := decodeRequest(raw)
	if err != nil {
		c.emit(Event{Kind: "op_request", ID: rid, Args: map[string]any{}})
		c.emit(Event{Kind: "op_done", ID: rid, OK: false, Error: err.Error()})
		return Reply{ID: rid, Op: nil, OK: false, Error: err.Error()}, true
	}
	c.emit(Event{Kind: "op_request", ID: rid, Op: op, Args: args})
	opCopy := op
	reply := Reply{ID: rid, Op: &opCopy, OK: false, Error: "request canceled"}
	c.emit(Event{Kind: "op_done", ID: rid, Op: op, OK: false, Error: reply.Error})
	return reply, true
}

func (c *core) waitJob(ctx context.Context, target string, rawTimeout any) (Reply, bool) {
	c.mu.Lock()
	job, ok := c.jobs[target]
	c.mu.Unlock()
	if !ok {
		return Reply{}, false
	}
	var timer <-chan time.Time
	if secs, has := parseSeconds(rawTimeout); has {
		if secs <= 0 {
			secs = 0
		}
		t := time.NewTimer(time.Duration(secs * float64(time.Second)))
		defer t.Stop()
		timer = t.C
	}
	select {
	case <-job.done:
		return job.reply, true
	case <-timer:
		return Reply{ID: target, OK: false, Error: "no reply yet"}, true
	case <-ctx.Done():
		return Reply{ID: target, OK: false, Error: ctx.Err().Error()}, true
	}
}

func parseSeconds(v any) (float64, bool) {
	switch n := v.(type) {
	case nil:
		return 0, false
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	default:
		return 0, false
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (c *core) startAsync(ctx context.Context, wg *sync.WaitGroup, rid, op string, args map[string]any) error {
	c.mu.Lock()
	if _, exists := c.jobs[rid]; exists {
		c.mu.Unlock()
		return fmt.Errorf("duplicate request id %q", rid)
	}
	job := &asyncJob{done: make(chan struct{})}
	c.jobs[rid] = job
	c.mu.Unlock()

	wg.Add(1)
	go func() {
		defer wg.Done()
		job.reply = c.execute(ctx, rid, op, args)
		close(job.done)
	}()
	return nil
}
