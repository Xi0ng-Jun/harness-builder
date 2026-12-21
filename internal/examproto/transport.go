package examproto

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Peer is the kernel-reported identity of a unix socket peer.
type Peer struct {
	UID, GID, PID int
}

// PeerCred reads SO_PEERCRED from a connected unix socket.
func PeerCred(c *net.UnixConn) (Peer, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return Peer{}, err
	}
	var cred *syscall.Ucred
	var credErr error
	err = raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if err == nil {
		err = credErr
	}
	if err != nil || cred == nil {
		return Peer{}, errors.New("cannot read unix socket peer credentials")
	}
	return Peer{UID: int(cred.Uid), GID: int(cred.Gid), PID: int(cred.Pid)}, nil
}

// Listener accepts unix socket connections with their peer credentials.
// Access is governed by the socket file's directory and mode, which the
// operator sets so that only the intended client account can connect.
type Listener struct{ l *net.UnixListener }

// Listen creates a unix socket at an absolute path. The file is removed on
// Close.
func Listen(path string) (*Listener, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("exam socket path must be absolute")
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Net: "unix", Name: path})
	if err != nil {
		return nil, err
	}
	return &Listener{l: l}, nil
}

// Accept waits for a connection whose credentials can be read; connections
// without readable credentials are dropped.
func (l *Listener) Accept() (*net.UnixConn, Peer, error) {
	for {
		c, err := l.l.AcceptUnix()
		if err != nil {
			return nil, Peer{}, err
		}
		peer, err := PeerCred(c)
		if err == nil {
			return c, peer, nil
		}
		c.Close()
	}
}

func (l *Listener) Close() error   { return l.l.Close() }
func (l *Listener) Addr() net.Addr { return l.l.Addr() }

// DialUnix connects to an exam server socket.
func DialUnix(ctx context.Context, path string) (*net.UnixConn, error) {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", path)
	if err != nil {
		return nil, err
	}
	return c.(*net.UnixConn), nil
}

// StreamConn joins a reader and a writer into one ReadWriteCloser.
type StreamConn struct {
	r    io.ReadCloser
	w    io.WriteCloser
	once sync.Once
}

func NewStreamConn(r io.ReadCloser, w io.WriteCloser) *StreamConn {
	return &StreamConn{r: r, w: w}
}

func (s *StreamConn) Read(p []byte) (int, error)  { return s.r.Read(p) }
func (s *StreamConn) Write(p []byte) (int, error) { return s.w.Write(p) }

// Close closes both directions; it is safe to call concurrently.
func (s *StreamConn) Close() error {
	var err error
	s.once.Do(func() {
		err = errors.Join(s.w.Close(), s.r.Close())
	})
	return err
}

// Stdio returns the server side of an ssh forced-command session. It
// duplicates fds 0 and 1 (close-on-exec, so exam runs do not inherit them)
// and makes them non-blocking so that idle timeouts and Close interrupt
// reads. Nothing else may write to stdout while the connection is used.
func Stdio() (*StreamConn, error) {
	in, err := dupNonblock(0, "exam-stdin")
	if err != nil {
		return nil, err
	}
	out, err := dupNonblock(1, "exam-stdout")
	if err != nil {
		in.Close()
		return nil, err
	}
	return NewStreamConn(in, out), nil
}

func dupNonblock(fd int, name string) (*os.File, error) {
	nfd, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_DUPFD_CLOEXEC, 0)
	if errno != 0 {
		return nil, os.NewSyscallError("fcntl", errno)
	}
	if err := syscall.SetNonblock(int(nfd), true); err != nil {
		syscall.Close(int(nfd))
		return nil, os.NewSyscallError("fcntl", err)
	}
	return os.NewFile(nfd, name), nil
}

var sshTargetPattern = regexp.MustCompile(`^(?:[A-Za-z0-9._-]+@)?[A-Za-z0-9.-]+$`)

// ValidSSHTarget accepts "user@host" or "host" without option-like parts.
func ValidSSHTarget(target string) bool {
	if len(target) > 255 || !sshTargetPattern.MatchString(target) {
		return false
	}
	for part := range strings.SplitSeq(target, "@") {
		if strings.HasPrefix(part, "-") {
			return false
		}
	}
	return true
}

// SSHArgs is the exact ssh argument vector for a target; no shell is used.
// "--" additionally ends option parsing before the target.
func SSHArgs(target string) []string {
	return []string{"-T", "-o", "BatchMode=yes", "-o", "ServerAliveInterval=15", "--", target}
}

// SSHConn is a client connection through the system ssh binary.
type SSHConn struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.ReadCloser
	once   sync.Once
}

// DialSSH starts ssh to target; stderr receives ssh diagnostics (nil
// discards them). The server side is an ssh forced command.
func DialSSH(target string, stderr io.Writer) (*SSHConn, error) {
	if !ValidSSHTarget(target) {
		return nil, errors.New("invalid ssh target; expected user@host or host")
	}
	cmd := exec.Command("ssh", SSHArgs(target)...)
	cmd.Stderr = stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		stdin.Close()
		stdout.Close()
		return nil, err
	}
	return &SSHConn{cmd: cmd, stdin: stdin, stdout: stdout}, nil
}

func (s *SSHConn) Read(p []byte) (int, error)  { return s.stdout.Read(p) }
func (s *SSHConn) Write(p []byte) (int, error) { return s.stdin.Write(p) }

// Close ends the session and reaps ssh, killing it if it lingers.
func (s *SSHConn) Close() error {
	s.once.Do(func() {
		s.stdout.Close()
		s.stdin.Close()
		done := make(chan struct{})
		go func() { s.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			s.cmd.Process.Kill()
			<-done
		}
	})
	return nil
}
