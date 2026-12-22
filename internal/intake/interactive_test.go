//go:build linux

package intake

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	mfd, err := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open /dev/ptmx: %v", err)
	}
	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(mfd), syscall.TIOCSPTLCK, uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		syscall.Close(mfd)
		t.Fatalf("TIOCSPTLCK: %v", errno)
	}
	var ptn uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(mfd), syscall.TIOCGPTN, uintptr(unsafe.Pointer(&ptn))); errno != 0 {
		syscall.Close(mfd)
		t.Fatalf("TIOCGPTN: %v", errno)
	}
	name := fmt.Sprintf("/dev/pts/%d", ptn)
	sfd, err := syscall.Open(name, syscall.O_RDWR|syscall.O_NOCTTY|syscall.O_CLOEXEC, 0)
	if err != nil {
		syscall.Close(mfd)
		t.Fatalf("open %s: %v", name, err)
	}
	return os.NewFile(uintptr(mfd), "/dev/ptmx"), os.NewFile(uintptr(sfd), name)
}

func writeTestSite(t *testing.T, dir, upstreamURL, keyEnv, claudeDir string) string {
	t.Helper()
	path := filepath.Join(dir, "site.toml")
	content := fmt.Sprintf(`backend = "trusted-native"
reserve_seconds = 60
stop_grace_seconds = 10
default_model = "test-model"

[developer]

[models]
upstream_url = %q
upstream_key_env = %q

[products.claude-code]
path = %q
`, upstreamURL, keyEnv, claudeDir)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write site.toml: %v", err)
	}
	return path
}

func writeStubClaude(t *testing.T, base, script string) string {
	t.Helper()
	binDir := filepath.Join(base, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(binDir, "claude")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func drainPTY(master *os.File) []byte {
	setBlocking(master.Fd(), false)
	var out bytes.Buffer
	buf := make([]byte, 4096)
	for {
		n, err := master.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
		}
		if err != nil {
			break
		}
	}
	return out.Bytes()
}

func TestRunInteractiveRejectsNonTTY(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	code, runErr := RunInteractive(Options{Stdin: r, Stdout: w, Stderr: w})
	if runErr == nil || code == 0 {
		t.Fatalf("expected non-TTY error, got code=%d err=%v", code, runErr)
	}
}

func TestRunInteractiveGatewayScrubAndDeadline(t *testing.T) {
	var hits atomic.Int64
	var sawKey atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		sawKey.Store(r.Header.Get("x-api-key"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m1","model":"test-model","usage":{"input_tokens":5,"output_tokens":3}}`)
	}))
	defer upstream.Close()

	dir := t.TempDir()
	reportPath := filepath.Join(dir, "report.json")
	runtimeDir := filepath.Join(dir, "claude-pkg")
	stub := fmt.Sprintf(`#!/usr/bin/env python3
import json, os, sys, urllib.request, urllib.error
url = os.environ["ANTHROPIC_BASE_URL"] + "/v1/messages"
token = os.environ["ANTHROPIC_AUTH_TOKEN"]
statuses = []
for _ in range(3):
    req = urllib.request.Request(url, data=json.dumps({"model": os.environ["HB_MODEL"], "messages": []}).encode(),
        headers={"Content-Type": "application/json", "Authorization": "Bearer " + token}, method="POST")
    try:
        with urllib.request.urlopen(req, timeout=5) as resp:
            statuses.append(resp.status)
    except urllib.error.HTTPError as e:
        statuses.append(e.code)
with open(%q, "w") as f:
    json.dump({"argv": sys.argv[1:], "env": dict(os.environ), "statuses": statuses}, f)
print("stub-done", flush=True)
`, reportPath)
	writeStubClaude(t, runtimeDir, stub)
	sitePath := writeTestSite(t, dir, upstream.URL, "HB_UPSTREAM_KEY", runtimeDir)

	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	before := time.Now().Unix()
	code, err := RunInteractive(Options{
		Dir:         dir,
		Site:        sitePath,
		Model:       "test-model",
		TimeLimit:   "10m",
		Requests:    2,
		SkipConfirm: true,
		Stdin:       slave,
		Stdout:      slave,
		Stderr:      slave,
		Env: []string{
			"PATH=" + os.Getenv("PATH"),
			"TERM=xterm",
			"HB_UPSTREAM_KEY=upstream-canary-secret",
			"ANTHROPIC_AUTH_TOKEN=do-not-pass-auth",
			"ANTHROPIC_API_KEY=do-not-pass-api",
			"HB_EXAM_TOKEN=do-not-pass-exam",
			"DOCKER_HOST=unix:///var/run/docker.sock",
			"DOCKER_CONFIG=/secret/docker",
			"UNRELATED_SECRET=do-not-pass-other",
		},
	})
	output := string(drainPTY(master))
	if err != nil || code != 0 {
		t.Fatalf("RunInteractive failed: code=%d err=%v out=%s", code, err, output)
	}
	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var report struct {
		Argv     []string          `json:"argv"`
		Env      map[string]string `json:"env"`
		Statuses []int             `json:"statuses"`
	}
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Argv) == 0 || report.Argv[0] != "--bare" {
		t.Fatalf("expected --bare first arg, got %v", report.Argv)
	}
	joined := string(raw)
	for _, canary := range []string{"upstream-canary-secret", "do-not-pass-auth", "do-not-pass-api", "do-not-pass-exam", "docker.sock", "/secret/docker", "do-not-pass-other"} {
		if strings.Contains(joined, canary) || strings.Contains(output, canary) {
			t.Fatalf("secret %q leaked into child or output", canary)
		}
	}
	if !strings.HasPrefix(report.Env["ANTHROPIC_BASE_URL"], "http://127.0.0.1:") {
		t.Fatalf("expected loopback ANTHROPIC_BASE_URL, got %q", report.Env["ANTHROPIC_BASE_URL"])
	}
	if !strings.HasPrefix(report.Env["ANTHROPIC_AUTH_TOKEN"], "hb-") {
		t.Fatalf("expected temporary hb- token, got %q", report.Env["ANTHROPIC_AUTH_TOKEN"])
	}
	if report.Env["HB_MODEL"] != "test-model" {
		t.Fatalf("expected HB_MODEL=test-model, got %q", report.Env["HB_MODEL"])
	}
	deadline, err := strconv.ParseInt(report.Env["HB_INTAKE_DEADLINE"], 10, 64)
	if err != nil || deadline-before <= 0 || deadline-before > 605 {
		t.Fatalf("unexpected HB_INTAKE_DEADLINE: %q (before=%d)", report.Env["HB_INTAKE_DEADLINE"], before)
	}
	if cfgDir := report.Env["CLAUDE_CONFIG_DIR"]; cfgDir == "" {
		t.Fatal("missing CLAUDE_CONFIG_DIR")
	} else if _, err := os.Stat(cfgDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected temp CLAUDE_CONFIG_DIR %q removed, err=%v", cfgDir, err)
	}
	if got := report.Statuses; len(got) != 3 || got[0] != 200 || got[1] != 200 || got[2] != 403 {
		t.Fatalf("expected [200 200 403] from 2-request cap, got %v", got)
	}
	if hits.Load() != 2 || sawKey.Load() != "upstream-canary-secret" {
		t.Fatalf("unexpected upstream calls=%d key=%v", hits.Load(), sawKey.Load())
	}
	if !strings.Contains(output, "Intake requests: 2.") {
		t.Fatalf("expected metered count in output, got: %s", output)
	}
}

func TestRunInteractiveRestoresTermios(t *testing.T) {
	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "claude-pkg")
	writeStubClaude(t, runtimeDir, "#!/bin/sh\nexit 0\n")
	sitePath := writeTestSite(t, dir, "http://127.0.0.1:1", "HB_UPSTREAM_KEY", runtimeDir)

	cases := []struct {
		name string
		stop string
		want int
		exp  bool
	}{
		{name: "normal", stop: "normal", want: 0},
		{name: "error", stop: "error", want: 2},
		{name: "timeout", stop: "timeout", want: 124, exp: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := fmt.Sprintf(`#!/usr/bin/env python3
import os, tty, time
print('session started', flush=True)
if %q == 'normal':
    raise SystemExit(0)
tty.setraw(0)
os.set_blocking(0, False)
os.write(1, b'\x1b[?1049h\x1b[?1003h\x1b[?1006h\x1b[?25l')
if %q == 'timeout':
    time.sleep(30)
raise SystemExit(2)
`, tc.stop, tc.stop)
			cmdPath := filepath.Join(dir, "stub-"+tc.name+".py")
			if err := os.WriteFile(cmdPath, []byte(script), 0o755); err != nil {
				t.Fatal(err)
			}
			master, slave := openPTY(t)
			defer master.Close()
			defer slave.Close()
			before, err := getTermios(slave.Fd())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := master.Write([]byte("y\n")); err != nil {
				t.Fatal(err)
			}
			code, runErr := RunInteractive(Options{
				Dir:       dir,
				Site:      sitePath,
				Model:     "test-model",
				TimeLimit: "2s",
				Command:   []string{cmdPath},
				Stdin:     slave,
				Stdout:    slave,
				Stderr:    slave,
				Env:       []string{"PATH=" + os.Getenv("PATH"), "TERM=xterm", "HB_UPSTREAM_KEY=test-only"},
			})
			out := string(drainPTY(master))
			if tc.exp && !errors.Is(runErr, ErrExpired) {
				t.Fatalf("expected ErrExpired, got code=%d err=%v out=%s", code, runErr, out)
			}
			if !tc.exp && runErr != nil {
				t.Fatalf("unexpected err: %v out=%s", runErr, out)
			}
			if code != tc.want {
				t.Fatalf("got exit code %d, want %d (out=%s)", code, tc.want, out)
			}
			if !strings.Contains(out, "session started") {
				t.Fatalf("missing child output: %q", out)
			}
			after, err := getTermios(slave.Fd())
			if err != nil || after != before {
				t.Fatalf("termios not restored: before=%+v after=%+v err=%v", before, after, err)
			}
			if blk, ok := getBlocking(slave.Fd()); !ok || !blk {
				t.Fatalf("expected blocking slave fd, got blk=%v ok=%v", blk, ok)
			}
			if tc.stop == "normal" {
				if strings.Contains(out, "\x1b[?1049l") {
					t.Fatalf("unexpected reset sequence on normal exit: %q", out)
				}
			} else {
				summaryIdx := strings.Index(out, "Intake requests:")
				if summaryIdx < 0 {
					t.Fatalf("missing summary in output: %q", out)
				}
				for _, mode := range []string{"\x1b[?1003l", "\x1b[?1006l", "\x1b[?1049l", "\x1b[?25h"} {
					idx := strings.Index(out, mode)
					if idx < 0 || idx > summaryIdx {
						t.Fatalf("expected reset %q before summary in %q", mode, out)
					}
				}
			}
		})
	}
}

func TestDefaultRequestCapIs40(t *testing.T) {
	if DefaultRequests != 40 {
		t.Fatalf("DefaultRequests = %d, want 40", DefaultRequests)
	}
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"m","model":"test-model","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer upstream.Close()

	dir := t.TempDir()
	runtimeDir := filepath.Join(dir, "claude-pkg")
	statusFile := filepath.Join(dir, "cap.json")
	stub := fmt.Sprintf(`#!/usr/bin/env python3
import json, os, urllib.request, urllib.error
url = os.environ["ANTHROPIC_BASE_URL"] + "/v1/messages"
token = os.environ["ANTHROPIC_AUTH_TOKEN"]
statuses = []
for _ in range(42):
    req = urllib.request.Request(url, data=json.dumps({"model": os.environ["HB_MODEL"], "messages": []}).encode(),
        headers={"Content-Type": "application/json", "Authorization": "Bearer " + token}, method="POST")
    try:
        with urllib.request.urlopen(req, timeout=5) as resp:
            statuses.append(resp.status)
    except urllib.error.HTTPError as e:
        statuses.append(e.code)
with open(%q, "w") as f:
    json.dump(statuses, f)
`, statusFile)
	writeStubClaude(t, runtimeDir, stub)
	sitePath := writeTestSite(t, dir, upstream.URL, "HB_UPSTREAM_KEY", runtimeDir)

	master, slave := openPTY(t)
	defer master.Close()
	defer slave.Close()

	code, err := RunInteractive(Options{
		Dir:         dir,
		Site:        sitePath,
		Model:       "test-model",
		TimeLimit:   "1m",
		SkipConfirm: true,
		Stdin:       slave,
		Stdout:      slave,
		Stderr:      slave,
		Env:         []string{"PATH=" + os.Getenv("PATH"), "TERM=xterm", "HB_UPSTREAM_KEY=k"},
	})
	_ = drainPTY(master)
	if err != nil || code != 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	raw, err := os.ReadFile(statusFile)
	if err != nil {
		t.Fatal(err)
	}
	var statuses []int
	if err := json.Unmarshal(raw, &statuses); err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 42 || statuses[39] != 200 || statuses[40] != 403 || statuses[41] != 403 {
		t.Fatalf("expected 40 allowed then 403, got last 5=%v hits=%d", statuses[37:], hits.Load())
	}
	if hits.Load() != 40 {
		t.Fatalf("upstream hit %d times, want 40", hits.Load())
	}
}
