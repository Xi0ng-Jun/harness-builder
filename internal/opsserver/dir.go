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

// DirServer polls a requests directory and writes atomic responses into a
// responses directory, matching the Python harness_builder.ops wire protocol.
type DirServer struct {
	core      *core
	requests  string
	responses string

	mu       sync.Mutex
	started  bool
	stopped  bool
	ctx      context.Context
	cancel   context.CancelFunc
	stopCh   chan struct{}
	loopDone chan struct{}
	wg       sync.WaitGroup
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

// Stop stops accepting new requests, performs one final scan like ops.py, and
// waits for all in-flight request handlers to finish.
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

// PollOnce claims and dispatches all pending *.json requests (ignoring dotfiles).
// Each claimed file is unlinked before its handler goroutine starts.
func (s *DirServer) PollOnce() int {
	entries, err := os.ReadDir(s.requests)
	if err != nil {
		return 0
	}
	var names []string
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		if entry.IsDir() {
			continue
		}
		names = append(names, name)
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
		dispatched++
		s.wg.Add(1)
		go func(id string, data []byte) {
			defer s.wg.Done()
			reply, shouldReply := s.core.handleRaw(s.ctx, id, data)
			if !shouldReply {
				return
			}
			_ = WriteAtomicResponse(s.responses, id, reply)
		}(rid, raw)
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
