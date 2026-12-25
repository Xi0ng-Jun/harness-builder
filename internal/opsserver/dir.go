package opsserver

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type dirReq struct {
	cancel context.CancelFunc
	noWait bool
}

// DirServer polls a requests directory and writes atomic responses into a
// responses directory, matching the Python harness_builder.ops wire protocol.
type DirServer struct {
	core      *core
	requests  string
	responses string

	mu           sync.Mutex
	started      bool
	stopped      bool
	stoppingSync bool
	inflight     map[string]*dirReq
	ctx          context.Context
	cancel       context.CancelFunc
	stopCh       chan struct{}
	loopDone     chan struct{}
	wg           sync.WaitGroup
}

// NewDirServer serves requests under dir/requests and writes dir/responses.
func NewDirServer(dir string, h Handler, opts ...Option) *DirServer {
	return NewDirServerPaths(filepath.Join(dir, "requests"), filepath.Join(dir, "responses"), h, opts...)
}

// NewDirServerPaths serves explicit requests and responses directories.
func NewDirServerPaths(requests, responses string, h Handler, opts ...Option) *DirServer {
	ctx, cancel := context.WithCancel(context.Background())
	return &DirServer{
		core:      newCore(h, opts),
		requests:  requests,
		responses: responses,
		inflight:  map[string]*dirReq{},
		ctx:       ctx,
		cancel:    cancel,
		stopCh:    make(chan struct{}),
		loopDone:  make(chan struct{}),
	}
}

// Requests returns the watched requests directory path.
func (s *DirServer) Requests() string { return s.requests }

// Responses returns the responses directory path.
func (s *DirServer) Responses() string { return s.responses }

// Start creates the directories if needed and starts the background poll loop.
func (s *DirServer) Start(ctx context.Context) error {
	if err := os.MkdirAll(s.requests, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(s.responses, 0o755); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return nil
	}
	s.ctx, s.cancel = context.WithCancel(ctx)
	s.started = true
	go s.pollLoop()
	return nil
}

// Stop stops accepting new requests, performs one final scan like ops.py,
// cancels queued synchronous (no_wait=false) requests, and waits for all
// in-flight request handlers to finish.
func (s *DirServer) Stop() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	started := s.started
	close(s.stopCh)
	s.mu.Unlock()

	if started {
		<-s.loopDone
	}
	s.mu.Lock()
	s.stoppingSync = true
	var toCancel []context.CancelFunc
	for _, req := range s.inflight {
		if !req.noWait {
			toCancel = append(toCancel, req.cancel)
		}
	}
	s.mu.Unlock()
	for _, fn := range toCancel {
		fn()
	}
	s.wg.Wait()
	s.cancel()
}

// Wait blocks until all currently dispatched request handlers complete.
func (s *DirServer) Wait() {
	s.wg.Wait()
}

func (s *DirServer) pollLoop() {
	defer close(s.loopDone)
	ticker := time.NewTicker(s.core.opts.pollInterval)
	defer ticker.Stop()
	for {
		s.PollOnce()
		select {
		case <-s.stopCh:
			s.PollOnce() // drain requests that arrived just before stop
			return
		case <-s.ctx.Done():
			s.PollOnce()
			return
		case <-ticker.C:
		}
	}
}

// PollOnce claims and dispatches all pending *.json requests (ignoring dotfiles)
// and processes *.cancel signals for queued synchronous requests.
func (s *DirServer) PollOnce() int {
	entries, err := os.ReadDir(s.requests)
	if err != nil {
		return 0
	}
	var names []string
	cancels := map[string]string{}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || entry.IsDir() {
			continue
		}
		if strings.HasSuffix(name, ".json") {
			names = append(names, name)
		} else if strings.HasSuffix(name, ".cancel") {
			rid := strings.TrimSuffix(name, ".cancel")
			cancels[rid] = filepath.Join(s.requests, name)
		}
	}
	sort.Strings(names)
	dispatched := 0
	for _, name := range names {
		path := filepath.Join(s.requests, name)
		raw, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if err := os.Remove(path); err != nil {
			continue
		}
		rid := strings.TrimSuffix(name, ".json")
		cancelPath, preCanceled := cancels[rid]
		if preCanceled {
			_ = os.Remove(cancelPath)
			delete(cancels, rid)
		}
		var meta struct {
			NoWait bool `json:"no_wait"`
		}
		_ = json.Unmarshal(raw, &meta)
		s.mu.Lock()
		rctx, rcancel := context.WithCancel(s.ctx)
		if !preCanceled {
			if s.stoppingSync && !meta.NoWait {
				rcancel()
			} else if ValidRequestID(rid) {
				s.inflight[rid] = &dirReq{cancel: rcancel, noWait: meta.NoWait}
			}
		}
		s.mu.Unlock()
		dispatched++
		s.wg.Add(1)
		go func(id string, data []byte, reqCtx context.Context, reqCancel context.CancelFunc, canceled bool) {
			defer s.wg.Done()
			defer func() {
				reqCancel()
				s.mu.Lock()
				delete(s.inflight, id)
				s.mu.Unlock()
			}()
			var reply Reply
			var shouldReply bool
			if canceled {
				reply, shouldReply = s.core.handleRawCanceled(id, data)
			} else {
				reply, shouldReply = s.core.handleRaw(reqCtx, id, data)
			}
			if !shouldReply {
				return
			}
			_ = WriteAtomicResponse(s.responses, id, reply)
		}(rid, raw, rctx, rcancel, preCanceled)
	}
	for rid, cancelPath := range cancels {
		_ = os.Remove(cancelPath)
		s.mu.Lock()
		req := s.inflight[rid]
		s.mu.Unlock()
		if req != nil {
			req.cancel()
		}
	}
	return dispatched
}

// WriteAtomicResponse writes reply to responses/.tmp-<hex> and renames it to
// responses/<id>.json using 1-space indentation matching ops.py.
func WriteAtomicResponse(responses, rid string, reply Reply) error {
	data, err := json.MarshalIndent(reply, "", " ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(responses, ".tmp-"+randomHex(16))
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	dst := filepath.Join(responses, rid+".json")
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// ServeDir runs a DirServer until ctx is canceled, then stops gracefully.
func ServeDir(ctx context.Context, dir string, h Handler, opts ...Option) error {
	srv := NewDirServer(dir, h, opts...)
	if err := srv.Start(ctx); err != nil {
		return err
	}
	<-ctx.Done()
	srv.Stop()
	return nil
}
