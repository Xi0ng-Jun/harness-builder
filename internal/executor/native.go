package executor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Native runs a role as a host process in its own session and process group,
// with the same termination semantics as internal/scenario.CallContext
// (Setsid, Pdeathsig, SIGTERM then SIGKILL to -pgid). It is the
// trusted-native backend: it cannot isolate files, so it refuses mounts and
// images instead of silently ignoring them. Resource limits are not enforced.
type Native struct{}

func (Native) Prepare(ctx context.Context, s Spec) (Prepared, error) {
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	switch {
	case s.ID == "":
		return nil, errors.New("executor: spec ID is required")
	case s.Backend != "" && s.Backend != "native" && s.Backend != "trusted-native":
		return nil, fmt.Errorf("executor: native backend cannot run %q spec", s.Backend)
	case len(s.Argv) == 0 || s.Argv[0] == "":
		return nil, errors.New("executor: empty argv")
	case len(s.Mounts) > 0:
		return nil, errors.New("executor: native backend cannot enforce mounts")
	case s.ImageID != "":
		return nil, errors.New("executor: native backend cannot run an image")
	case s.Timeout < 0:
		return nil, errors.New("executor: negative timeout")
	}
	if err := refuseRedacted(s.Env); err != nil {
		return nil, err
	}
	path, err := exec.LookPath(s.Argv[0])
	if err != nil {
		return nil, fmt.Errorf("executor: %w", err)
	}
	if s.WorkDir != "" {
		if st, err := os.Stat(s.WorkDir); err != nil || !st.IsDir() {
			return nil, fmt.Errorf("executor: work dir %q is not a directory", s.WorkDir)
		}
	}
	p := &nativePrepared{spec: s, path: path, stop: make(chan struct{}), done: make(chan struct{})}
	p.ev.ev = CleanupEvidence{ID: s.ID, Backend: "native"}
	return p, nil
}

type nativePrepared struct {
	spec Spec
	path string

	mu      sync.Mutex
	started bool // Run was entered
	closed  bool
	pgid    int
	reaped  bool          // Run verified the process group is gone
	stop    chan struct{} // closed by Close to stop a running role
	done    chan struct{} // closed when Run has reaped the role

	closeOnce sync.Once
	closeErr  error
	ev        evidence
}

func (p *nativePrepared) Evidence() CleanupEvidence { return p.ev.snapshot() }

func (p *nativePrepared) isStopped() bool {
	select {
	case <-p.stop:
		return true
	default:
		return false
	}
}

func (p *nativePrepared) Run(ctx context.Context, onStart func(time.Time) (time.Time, error)) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return Result{}, ErrClosed
	}
	if p.started {
		p.mu.Unlock()
		return Result{}, ErrAlreadyRun
	}
	p.started = true
	p.mu.Unlock()
	defer close(p.done)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	s := p.spec
	cmd := exec.Command(p.path, s.Argv[1:]...)
	cmd.Args[0] = s.Argv[0]
	cmd.Dir = s.WorkDir
	cmd.Env = append([]string{}, s.Env...) // never inherit the host environment
	cmd.Stdin, cmd.Stdout, cmd.Stderr = s.Stdin, s.Stdout, s.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}

	if p.isStopped() { // Close raced with Run before the role started
		return Result{}, ErrClosed
	}
	// Lock the OS thread across Start and Wait so Linux Pdeathsig tracks it.
	startCh, waitCh := make(chan error, 1), make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := cmd.Start(); err != nil {
			startCh <- err
			return
		}
		startCh <- nil
		cmd.Wait()
		close(waitCh)
	}()
	if err := <-startCh; err != nil {
		return Result{}, fmt.Errorf("executor: start %s: %w", s.Argv[0], err)
	}
	res := Result{Started: time.Now()}
	pgid := cmd.Process.Pid
	p.mu.Lock()
	p.pgid = pgid
	p.mu.Unlock()
	finish := func() {
		signalGroup(pgid, syscall.SIGKILL) // reap stragglers that left the leader
		p.ev.action("SIGKILL process group %d after role exit", pgid)
		res.Ended = time.Now()
		res.ExitCode = exitCode(cmd.ProcessState)
		// Verify now, while the group ID cannot yet have been reused.
		for i := 0; i < 100 && groupAlive(pgid); i++ {
			time.Sleep(10 * time.Millisecond)
		}
		gone := !groupAlive(pgid)
		p.mu.Lock()
		p.reaped = gone
		p.mu.Unlock()
	}
	timeoutStart := res.Started
	if onStart != nil {
		if p.isStopped() {
			signalGroup(pgid, syscall.SIGKILL)
			<-waitCh
			p.ev.action("SIGKILL process group %d: closed before start callback", pgid)
			finish()
			return res, ErrClosed
		}
		auth, err := onStart(res.Started)
		if err != nil {
			signalGroup(pgid, syscall.SIGKILL)
			<-waitCh
			p.ev.action("SIGKILL process group %d: start callback failed", pgid)
			finish()
			return res, fmt.Errorf("executor: start callback: %w", err)
		}
		timeoutStart = effectiveStart(res.Started, auth)
	}
	var timeout <-chan time.Time
	if s.Timeout > 0 {
		t := time.NewTimer(s.Timeout - time.Since(timeoutStart)) // measured from the confirmed StartFact start
		defer t.Stop()
		timeout = t.C
	}
	grace := killGrace(s)
	var runErr error
	select {
	case <-waitCh:
	case <-timeout:
		res.TimedOut = true
		p.ev.action("timeout after %s: terminate process group %d", s.Timeout, pgid)
		terminateGroup(pgid, grace, waitCh)
	case <-ctx.Done():
		runErr = ctx.Err()
		res.TimedOut = errors.Is(runErr, context.DeadlineExceeded)
		p.ev.action("context %v: terminate process group %d", runErr, pgid)
		terminateGroup(pgid, grace, waitCh)
	case <-p.stop:
		runErr = ErrClosed
		p.ev.action("closed while running: SIGKILL process group %d", pgid)
		terminateGroup(pgid, 0, waitCh)
	}
	finish()
	return res, runErr
}

func (p *nativePrepared) Close(ctx context.Context) error {
	p.closeOnce.Do(func() {
		cctx, cancel := cleanupContext(ctx)
		defer cancel()
		p.mu.Lock()
		p.closed = true
		started := p.started
		p.mu.Unlock()
		close(p.stop)
		if !started {
			p.ev.action("close before start: no process")
			p.ev.verified(true)
			return
		}
		select {
		case <-p.done:
		case <-cctx.Done():
			p.closeErr = fmt.Errorf("executor: role did not stop: %w", cctx.Err())
			p.ev.fail(p.closeErr)
		}
		p.mu.Lock()
		pgid, reaped := p.pgid, p.reaped
		p.mu.Unlock()
		if pgid <= 0 {
			p.ev.action("role never started")
			p.ev.verified(p.closeErr == nil)
			return
		}
		if reaped {
			// Run verified the group gone right after reaping; touching the
			// ID again could hit a reused process group.
			p.ev.action("verified process group %d is gone", pgid)
			p.ev.verified(p.closeErr == nil)
			return
		}
		for groupAlive(pgid) {
			// A live member still holds the group ID, so it cannot be reused.
			signalGroup(pgid, syscall.SIGKILL)
			select {
			case <-cctx.Done():
				err := fmt.Errorf("executor: process group %d still alive", pgid)
				p.closeErr = errors.Join(p.closeErr, err)
				p.ev.fail(err)
				p.ev.verified(false)
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
		p.ev.action("verified process group %d is gone", pgid)
		p.ev.verified(p.closeErr == nil)
	})
	return p.closeErr
}

func terminateGroup(pgid int, grace time.Duration, waitCh <-chan struct{}) {
	if grace > 0 {
		signalGroup(pgid, syscall.SIGTERM)
		t := time.NewTimer(grace)
		defer t.Stop()
		select {
		case <-waitCh:
			return
		case <-t.C:
		}
	}
	signalGroup(pgid, syscall.SIGKILL)
	<-waitCh
}

func signalGroup(pgid int, sig syscall.Signal) {
	if pgid > 0 {
		_ = syscall.Kill(-pgid, sig)
	}
}

func exitCode(ps *os.ProcessState) int {
	if ps == nil {
		return -1
	}
	code := ps.ExitCode()
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && code < 0 && ws.Signaled() {
		code = -int(ws.Signal())
	}
	return code
}

// groupAlive reports whether any non-zombie process is still in pgid.
func groupAlive(pgid int) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return syscall.Kill(-pgid, 0) == nil
	}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		data, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// Fields after the parenthesised comm: state ppid pgrp ...
		i := strings.LastIndexByte(string(data), ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(string(data[i+1:]))
		if len(f) >= 3 && f[0] != "Z" && f[0] != "X" && f[2] == strconv.Itoa(pgid) {
			return true
		}
	}
	return false
}
