package opsserver

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const maxUnixLineBytes = 16 << 20 // 16 MiB

// ListenUnix creates a Unix domain socket listener at the absolute path.
// It removes a stale socket file if nothing is listening on it, but refuses to
// replace non-socket files or symlinks.
func ListenUnix(path string) (net.Listener, error) {
	if !filepath.IsAbs(path) {
		return nil, fmt.Errorf("unix socket path must be absolute: %q", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("refusing to replace non-socket file %q", path)
		}
		if conn, dialErr := net.DialTimeout("unix", path, 200*time.Millisecond); dialErr == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("unix socket %q is already in use", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(path)
		return nil, err
	}
	return ln, nil
}

// ServeUnix accepts newline-delimited JSON requests on ln until ctx is canceled
// or ln is closed. Connections and requests within a connection run concurrently
// so long-running ops (run, wait) do not block status.
func ServeUnix(ctx context.Context, ln net.Listener, h Handler, opts ...Option) error {
	c := newCore(h, opts)
	var wg sync.WaitGroup
	var closeOnce sync.Once
	closeLn := func() { closeOnce.Do(func() { _ = ln.Close() }) }
	defer closeLn()

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			closeLn()
		case <-done:
		}
	}()

	var acceptErr error
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, net.ErrClosed) {
				acceptErr = err
			}
			break
		}
		wg.Add(1)
		go func(nc net.Conn) {
			defer wg.Done()
			defer nc.Close()
			serveConn(ctx, nc, c, &wg)
		}(conn)
	}
	wg.Wait()
	return acceptErr
}

func serveConn(ctx context.Context, conn net.Conn, c *core, serverWG *sync.WaitGroup) {
	var writeMu sync.Mutex
	writeReply := func(r Reply) {
		data, err := json.Marshal(r)
		if err != nil {
			return
		}
		data = append(data, '\n')
		writeMu.Lock()
		_, _ = conn.Write(data)
		writeMu.Unlock()
	}

	stopRead := make(chan struct{})
	defer close(stopRead)
	go func() {
		select {
		case <-ctx.Done():
			_ = conn.SetReadDeadline(time.Now())
		case <-stopRead:
		}
	}()

	connCtx, cancelConn := context.WithCancel(ctx)
	var connWG sync.WaitGroup
	reader := bufio.NewReader(conn)
	for {
		line, err := readBoundedLine(reader, maxUnixLineBytes)
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			dispatchUnixLine(ctx, connCtx, c, trimmed, &connWG, serverWG, writeReply)
		}
		if err != nil {
			break
		}
	}
	cancelConn()
	connWG.Wait()
}

func dispatchUnixLine(serverCtx, connCtx context.Context, c *core, raw []byte, connWG, serverWG *sync.WaitGroup, writeReply func(Reply)) {
	var meta struct {
		ID     *string `json:"id"`
		NoWait bool    `json:"no_wait"`
	}
	_ = json.Unmarshal(raw, &meta)
	rid := NewRequestID()
	if meta.ID != nil && *meta.ID != "" {
		rid = *meta.ID
	}
	if !ValidRequestID(rid) {
		c.refuse(rid, "bad request id")
		writeReply(Reply{ID: rid, Op: nil, OK: false, Error: "bad request id"})
		return
	}
	if meta.NoWait {
		op, args, err := decodeRequest(raw)
		if err != nil {
			c.emit(Event{Kind: "op_request", ID: rid, Args: map[string]any{}})
			c.emit(Event{Kind: "op_done", ID: rid, OK: false, Error: err.Error()})
			writeReply(Reply{ID: rid, Op: nil, OK: false, Error: err.Error()})
			return
		}
		if err := c.startAsync(serverCtx, serverWG, rid, op, args); err != nil {
			opCopy := op
			writeReply(Reply{ID: rid, Op: &opCopy, OK: false, Error: err.Error()})
			return
		}
		opCopy := op
		writeReply(Reply{ID: rid, Op: &opCopy, OK: true, Submitted: true})
		return
	}
	connWG.Add(1)
	go func() {
		defer connWG.Done()
		reply, shouldReply := c.handleRaw(connCtx, rid, raw)
		if shouldReply {
			writeReply(reply)
		}
	}()
}

func readBoundedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var out []byte
	for {
		frag, err := r.ReadSlice('\n')
		out = append(out, frag...)
		if len(out) > limit {
			return nil, errors.New("request line too large")
		}
		if err != bufio.ErrBufferFull {
			return out, err
		}
	}
}
