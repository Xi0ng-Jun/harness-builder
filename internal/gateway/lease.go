package gateway

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// maxUnixSocketPath is the largest sun_path the kernel accepts (108 bytes
// including the terminating NUL on Linux).
const maxUnixSocketPath = 107

// Lease is a per-run Unix socket bound to exactly one issued key.
//
// StartUnix remains the legacy single listener that accepts every issued key.
// Leases are the multi-tenant form: many runs may hold leases on one Gateway
// at the same time, each in its own private directory, and a lease admits
// only requests presenting its own key. Admitted requests are delegated to
// Gateway.ServeHTTP, so locked params, SSE streaming, quotas and receipts are
// shared with the gateway and nothing is billed twice. Requests presenting
// any other key are answered 401 by the lease itself and never reach the
// gateway, so they are not billed or counted against another credential.
//
// Closing a lease does not revoke its key; callers still SealKey/CloseKey.
type Lease struct {
	g        *Gateway
	key      []byte
	dir      string
	path     string
	srv      *http.Server
	timeout  time.Duration
	stop     chan struct{}
	mu       sync.Mutex // orders admission (inflight.Add) against closing
	closing  bool
	inflight sync.WaitGroup
	once     sync.Once
	err      error
}

// LeaseUnix creates dir (absolute, parent must exist, must not exist yet) with
// mode 0700, verifies it is a real directory owned by the current user, and
// serves a lease for key on dir/model.sock. The lease closes itself when ctx
// is done.
func (g *Gateway) LeaseUnix(ctx context.Context, dir, key string) (*Lease, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("lease directory must be absolute")
	}
	dir = filepath.Clean(dir)
	if info, err := os.Stat(filepath.Dir(dir)); err != nil || !info.IsDir() {
		return nil, errors.New("lease directory parent does not exist")
	}
	path := filepath.Join(dir, "model.sock")
	if len(path) > maxUnixSocketPath {
		return nil, fmt.Errorf("lease socket path exceeds %d bytes", maxUnixSocketPath)
	}
	g.mu.Lock()
	c := g.creds[key]
	usable := key != "" && c != nil && !c.closed
	g.mu.Unlock()
	if !usable {
		return nil, errors.New("unknown or revoked key")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.Mkdir(dir, 0700); err != nil {
		return nil, fmt.Errorf("create lease directory: %w", err)
	}
	fail := func(err error) (*Lease, error) {
		os.Remove(path)
		os.Remove(dir)
		return nil, err
	}
	if err := checkPrivateDir(dir); err != nil {
		return fail(err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fail(fmt.Errorf("listen on lease socket: %w", err))
	}
	l := &Lease{
		g:       g,
		key:     []byte(key),
		dir:     dir,
		path:    path,
		timeout: time.Duration(g.cfg.Timeout * float64(time.Second)),
		stop:    make(chan struct{}),
	}
	l.srv = &http.Server{Handler: http.HandlerFunc(l.serve), ReadHeaderTimeout: 30 * time.Second}
	go l.srv.Serve(ln)
	go func() {
		select {
		case <-ctx.Done():
			l.Close()
		case <-l.stop:
		}
	}()
	return l, nil
}

func checkPrivateDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("lease directory is not a real directory")
	}
	if info.Mode().Perm() != 0700 {
		return fmt.Errorf("lease directory mode is %o, want 700", info.Mode().Perm())
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return errors.New("lease directory is not owned by the current user")
	}
	return nil
}

// Path is the lease's Unix socket.
func (l *Lease) Path() string { return l.path }

func (l *Lease) admit() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closing {
		return false
	}
	l.inflight.Add(1)
	return true
}

func (l *Lease) serve(w http.ResponseWriter, r *http.Request) {
	if !l.admit() {
		reply(w, 401, "authentication_error", "lease closed")
		return
	}
	defer l.inflight.Done()
	if subtle.ConstantTimeCompare([]byte(requestKey(r)), l.key) != 1 {
		reply(w, 401, "authentication_error", "key not valid for this lease")
		return
	}
	l.g.ServeHTTP(w, r)
}

// Close stops the lease using the gateway timeout as the drain bound.
func (l *Lease) Close() error { return l.CloseTimeout(l.timeout) }

// CloseTimeout stops accepting connections, waits up to d for admitted
// requests to finish and settle (forcing connections closed after d), then
// removes the socket and directory. Only the first call does work; every call
// returns the first call's result.
func (l *Lease) CloseTimeout(d time.Duration) error {
	l.once.Do(func() { l.err = l.shutdown(d) })
	return l.err
}

func (l *Lease) shutdown(d time.Duration) error {
	close(l.stop)
	l.mu.Lock()
	l.closing = true
	l.mu.Unlock()
	deadline := time.Now().Add(d)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	var errs []error
	if err := l.srv.Shutdown(ctx); err != nil {
		l.srv.Close()
		errs = append(errs, fmt.Errorf("lease drain: %w", err))
	}
	drained := make(chan struct{})
	go func() { l.inflight.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-ctx.Done():
		errs = append(errs, errors.New("lease requests did not settle before timeout"))
	}
	for _, p := range []string{l.path, l.dir} {
		if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
