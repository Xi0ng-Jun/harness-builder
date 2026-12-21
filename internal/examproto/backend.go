package examproto

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Domain kinds reported in hello and recorded with every exam.
const (
	DomainSeparateUID  = "separate-uid"
	DomainRemote       = "remote"
	DomainSameUserTest = "same-user-test"
)

// Identity is a uid on a machine (machine-id, empty when unknown).
type Identity struct {
	UID     int
	Machine string
}

// Classify compares the server's identity with the client's. On a unix
// socket the server passes its own identity and the SO_PEERCRED uid on the
// same machine; over stdio the client passes the identity from hello and
// LocalIdentity(). An unknown machine never yields "remote".
func Classify(server, client Identity) string {
	sameMachine := server.Machine == "" || client.Machine == "" || server.Machine == client.Machine
	switch {
	case !sameMachine:
		return DomainRemote
	case server.UID == client.UID:
		return DomainSameUserTest
	default:
		return DomainSeparateUID
	}
}

// LocalIdentity is the effective uid and machine-id of this process.
func LocalIdentity() Identity {
	id, _ := MachineID()
	return Identity{UID: os.Geteuid(), Machine: id}
}

var machineIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// MachineID reads /etc/machine-id, falling back to the older dbus location.
func MachineID() (string, error) {
	for _, path := range []string{"/etc/machine-id", "/var/lib/dbus/machine-id"} {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(f, 256))
		f.Close()
		id := strings.TrimSpace(string(raw))
		if err == nil && machineIDPattern.MatchString(id) {
			return id, nil
		}
	}
	return "", errors.New("no valid machine-id on this host")
}

// Backend is a parsed [exam] backend setting.
type Backend struct {
	Kind   string // "unix" or "ssh"
	Path   string // absolute socket path for unix
	Target string // user@host or host for ssh
}

var socketPathPattern = regexp.MustCompile(`^/[A-Za-z0-9._@+/-]*$`)

// maxSocketPath leaves room for the terminating NUL in sun_path.
const maxSocketPath = 107

// ParseBackend accepts "unix:/abs/path" or "ssh:user@host" / "ssh:host".
func ParseBackend(s string) (Backend, error) {
	kind, rest, ok := strings.Cut(s, ":")
	switch {
	case ok && kind == "unix":
		if !socketPathPattern.MatchString(rest) || filepath.Clean(rest) != rest || len(rest) > maxSocketPath || rest == "/" {
			return Backend{}, errors.New("invalid exam backend: unix socket path must be a clean absolute path of at most 107 safe characters")
		}
		return Backend{Kind: "unix", Path: rest}, nil
	case ok && kind == "ssh":
		if !ValidSSHTarget(rest) {
			return Backend{}, errors.New("invalid exam backend: ssh target must be user@host or host")
		}
		return Backend{Kind: "ssh", Target: rest}, nil
	}
	return Backend{}, errors.New(`invalid exam backend: expected "unix:/absolute/path" or "ssh:user@host"`)
}

func (b Backend) String() string {
	if b.Kind == "unix" {
		return "unix:" + b.Path
	}
	return b.Kind + ":" + b.Target
}

// Dial opens the transport. ssh diagnostics go to stderr (nil discards).
func (b Backend) Dial(ctx context.Context, stderr io.Writer) (io.ReadWriteCloser, error) {
	var (
		c   io.ReadWriteCloser
		err error
	)
	switch b.Kind {
	case "unix":
		c, err = DialUnix(ctx, b.Path)
	case "ssh":
		c, err = DialSSH(b.Target, stderr)
	default:
		return nil, errors.New("invalid exam backend")
	}
	if err != nil {
		return nil, err
	}
	return c, nil
}
