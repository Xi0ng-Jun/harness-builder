package main

// The hidden `_bridge` subcommand runs inside an agent sandbox and gives the
// agent a loopback HTTP endpoint for a per-run gateway lease socket
// (gateway.Lease). It holds no upstream or lease keys: the child presents its
// own x-api-key/Authorization header, which is forwarded verbatim.
//
// Integrator hook (first statement in main):
//
//	if code, handled := bridgeCLI(os.Args[1:]); handled { os.Exit(code) }

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

const bridgeUsage = "usage: _bridge --socket PATH [--marker FILE] [--listen 127.0.0.1:0] [-- command args...]"

// bridgeCLI handles `_bridge` and reports handled=false for anything else.
//
// It serves a loopback reverse proxy to the Unix socket and exports
// HB_MODEL_URL=http://<listen addr> to the child. With a command it returns
// the child's exit code (128+signal when the child is killed by a signal),
// forwarding SIGINT/SIGTERM to it. Without a command it serves until
// SIGINT/SIGTERM and returns 0. Bridge errors are written to stderr and
// return 2.
func bridgeCLI(args []string) (int, bool) {
	if len(args) == 0 || args[0] != "_bridge" {
		return 0, false
	}
	return runBridge(args[1:], os.Stderr), true
}

func runBridge(args []string, stderr io.Writer) int {
	start := time.Now()
	fail := func(format string, a ...any) int {
		fmt.Fprintf(stderr, "_bridge: "+format+"\n", a...)
		return 2
	}
	fs := flag.NewFlagSet("_bridge", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprintln(stderr, bridgeUsage) }
	socket := fs.String("socket", "", "gateway lease Unix socket")
	marker := fs.String("marker", "", "write an agent_started marker here before starting the command")
	listen := fs.String("listen", "127.0.0.1:0", "loopback address to serve on")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	command := fs.Args()
	if *socket == "" {
		return fail("--socket is required\n%s", bridgeUsage)
	}
	if *marker != "" && len(command) == 0 {
		return fail("--marker requires a command")
	}
	if err := bridgeLoopback(*listen); err != nil {
		return fail("%v", err)
	}

	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return fail("listen: %v", err)
	}
	srv := &http.Server{Handler: bridgeProxy(*socket), ReadHeaderTimeout: 30 * time.Second}
	go srv.Serve(ln)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if srv.Shutdown(ctx) != nil {
			srv.Close()
		}
	}()
	modelURL := "http://" + ln.Addr().String()

	if len(command) == 0 {
		<-signals
		return 0
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "HB_MODEL_URL="+modelURL)
	if *marker != "" {
		// Written immediately before cmd.Start, so the child pid is not yet
		// known; pid is the bridge's own pid (the child's parent).
		if err := bridgeMarker(*marker, start); err != nil {
			return fail("marker: %v", err)
		}
	}
	if err := cmd.Start(); err != nil {
		return fail("start command: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case sig := <-signals:
			cmd.Process.Signal(sig)
		case err := <-done:
			return bridgeExitCode(cmd, err, fail)
		}
	}
}

// bridgeLoopback refuses anything but a literal loopback IP, so the proxy is
// never reachable from outside the sandbox.
func bridgeLoopback(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("invalid --listen %q: %v", addr, err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("--listen %q is not a loopback IP address", addr)
	}
	return nil
}

// bridgeProxy forwards method, path+query, headers (including the child's
// x-api-key/Authorization) and body to the Unix socket, flushing every chunk
// so SSE streams pass through verbatim. Hop-by-hop headers are dropped as
// HTTP requires; no X-Forwarded-* headers are added.
func bridgeProxy(socket string) http.Handler {
	var dialer net.Dialer
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "gateway"
			pr.Out.Host = "gateway"
		},
		FlushInterval: -1,
		Transport: &http.Transport{
			DisableCompression: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", socket)
			},
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"model gateway unavailable"}}`+"\n")
		},
	}
}

// bridgeMarker atomically writes the agent_started marker (temp file in the
// same directory, fsync, rename).
func bridgeMarker(path string, start time.Time) error {
	data, err := json.Marshal(map[string]any{
		"event":        "agent_started",
		"utc":          time.Now().UTC().Format(time.RFC3339Nano),
		"monotonic_ns": time.Since(start).Nanoseconds(),
		"pid":          os.Getpid(),
	})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".marker-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(append(data, '\n'))
	err = errors.Join(err, tmp.Sync(), tmp.Close())
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}

func bridgeExitCode(cmd *exec.Cmd, err error, fail func(string, ...any) int) int {
	state := cmd.ProcessState
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		state = exitErr.ProcessState
	} else if err != nil && state == nil {
		return fail("wait for command: %v", err)
	}
	if ws, ok := state.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return state.ExitCode()
}
