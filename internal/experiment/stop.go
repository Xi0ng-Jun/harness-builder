package experiment

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

var ErrStopped = errors.New("stopped by operator; review results before resuming")
var notRunning = errors.New("no active optimization for this experiment")

// A Linux abstract socket avoids stale socket files, path length limits and
// sending a signal to a PID obtained from an untrusted or stale lock file.
func controlAddress(state string, pid int) string {
	return fmt.Sprintf("@hb-stop-%d-%d-%x", os.Geteuid(), pid, sha256.Sum256([]byte(state)))
}

func sameUser(c *net.UnixConn, pid int) bool {
	raw, err := c.SyscallConn()
	if err != nil {
		return false
	}
	var peer *syscall.Ucred
	err = raw.Control(func(fd uintptr) { peer, _ = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED) })
	return err == nil && peer != nil && int(peer.Uid) == os.Geteuid() && (pid == 0 || int(peer.Pid) == pid)
}

func (r *Runtime) ListenStop() (func(), error) {
	if len(r.locks) != 2 {
		return nil, notRunning
	}
	server, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: controlAddress(r.State, os.Getpid())})
	if err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := server.AcceptUnix()
			if err != nil {
				return
			}
			c.SetDeadline(time.Now().Add(2 * time.Second))
			var command [5]byte
			if sameUser(c, 0) {
				if _, err := io.ReadFull(c, command[:]); err == nil && string(command[:]) == "stop\n" && r.requestStop() == nil {
					io.WriteString(c, "ok\n")
				}
			}
			c.Close()
		}
	}()
	return func() { server.Close(); <-done }, nil
}

// Stop admission of new work but let a running solver settle its receipt.
// The same mutex orders stop_requested and run_started in the ledger.
func (r *Runtime) requestStop() error {
	r.admit.Lock()
	defer r.admit.Unlock()
	if r.finished || r.ctx.Err() != nil {
		return notRunning
	}
	if r.stopping.Err() != nil {
		return nil
	}
	if err := r.append(event{"stop_requested", Object{"pid": os.Getpid(), "what": "go"}}); err != nil {
		return err
	}
	r.stopWork()
	return nil
}

func (r *Runtime) begin(e event) error {
	r.admit.Lock()
	defer r.admit.Unlock()
	if r.stopping.Err() != nil {
		return ErrStopped
	}
	return r.append(e)
}

func RequestStop(state string) (int, error) {
	if _, limited := os.LookupEnv("HB_INTAKE_DEADLINE"); limited {
		return 0, errors.New("INTAKE_ONLY: cannot stop experiments during intake")
	}
	if actual, err := filepath.EvalSymlinks(state); err != nil || actual != state {
		return 0, notRunning
	}
	file, err := os.OpenFile(filepath.Join(state, "go.lock"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return 0, notRunning
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 || !errors.Is(syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK) {
		return 0, notRunning
	}
	var h struct {
		PID  int
		What string
	}
	if json.NewDecoder(io.LimitReader(file, 1024)).Decode(&h) != nil || h.PID <= 0 || h.What != "go" {
		return 0, notRunning
	}
	conn, err := net.DialTimeout("unix", controlAddress(state, h.PID), 2*time.Second)
	if err != nil {
		return 0, notRunning
	}
	defer conn.Close()
	if !sameUser(conn.(*net.UnixConn), h.PID) {
		return 0, notRunning
	}
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err = io.WriteString(conn, "stop\n"); err != nil {
		return 0, err
	}
	var reply [3]byte
	if _, err = io.ReadFull(conn, reply[:]); err != nil || string(reply[:]) != "ok\n" {
		return 0, errors.New("stop not acknowledged; check status")
	}
	return h.PID, nil
}
