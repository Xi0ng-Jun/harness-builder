package hbclient

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHBClientSignalHelper(t *testing.T) {
	if os.Getenv("HB_CLIENT_HELPER") != "1" {
		return
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv("HB_CLIENT_ARGS")), &args); err != nil {
		os.Exit(99)
	}
	os.Exit(Main(args, nil, os.Stdout, os.Stderr, os.Environ()))
}

func TestRunDirWritesNoWaitField(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		noWait bool
	}{
		{"sync", []string{"run", "p1", "--version", "v0"}, false},
		{"async", []string{"run", "p1", "--version", "v0", "--no-wait"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ops := t.TempDir()
			ws := t.TempDir()
			reqDir := filepath.Join(ops, "requests")
			respDir := filepath.Join(ops, "responses")
			if err := os.MkdirAll(reqDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(respDir, 0o755); err != nil {
				t.Fatal(err)
			}
			oldPoll := PollInterval
			PollInterval = 5 * time.Millisecond
			t.Cleanup(func() { PollInterval = oldPoll })

			done := make(chan int, 1)
			go func() {
				code, _, _ := runCLI(tc.args, []string{"HB_OPS=" + ops, "HB_WORKSPACE=" + ws})
				done <- code
			}()

			var reqPath string
			deadline := time.Now().Add(2 * time.Second)
			for reqPath == "" {
				entries, _ := os.ReadDir(reqDir)
				for _, e := range entries {
					if !strings.HasPrefix(e.Name(), ".") && strings.HasSuffix(e.Name(), ".json") {
						reqPath = filepath.Join(reqDir, e.Name())
						break
					}
				}
				if reqPath == "" {
					if time.Now().After(deadline) {
						t.Fatal("request file never appeared")
					}
					time.Sleep(5 * time.Millisecond)
				}
			}
			raw, err := os.ReadFile(reqPath)
			if err != nil {
				t.Fatal(err)
			}
			var payload map[string]any
			if err := json.Unmarshal(raw, &payload); err != nil {
				t.Fatal(err)
			}
			val, exists := payload["no_wait"]
			if !exists || val != tc.noWait {
				t.Fatalf("expected no_wait=%v, got exists=%v val=%#v (raw=%s)", tc.noWait, exists, val, raw)
			}
			if !tc.noWait {
				rid := strings.TrimSuffix(filepath.Base(reqPath), ".json")
				if err := os.WriteFile(filepath.Join(respDir, rid+".json"), []byte(`{"id":"`+rid+`","op":"run","ok":true,"result":{}}`), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if code := <-done; code != 0 {
				t.Fatalf("expected exit 0, got %d", code)
			}
		})
	}
}

func startClientHelper(t *testing.T, ops, ws string, args []string) *exec.Cmd {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestHBClientSignalHelper$")
	cmd.Env = append(os.Environ(),
		"HB_CLIENT_HELPER=1",
		"HB_CLIENT_ARGS="+string(rawArgs),
		"HB_OPS="+ops,
		"HB_WORKSPACE="+ws,
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd
}

func TestSyncRunWritesCancelFileOnSIGTERM(t *testing.T) {
	ops := t.TempDir()
	ws := t.TempDir()
	reqDir := filepath.Join(ops, "requests")
	respDir := filepath.Join(ops, "responses")
	if err := os.MkdirAll(reqDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(respDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := startClientHelper(t, ops, ws, []string{"run", "p1", "--version", "v0"})

	var rid string
	deadline := time.Now().Add(2 * time.Second)
	for rid == "" {
		entries, _ := os.ReadDir(reqDir)
		for _, e := range entries {
			if !strings.HasPrefix(e.Name(), ".") && strings.HasSuffix(e.Name(), ".json") {
				rid = strings.TrimSuffix(e.Name(), ".json")
				break
			}
		}
		if rid == "" {
			if time.Now().After(deadline) {
				_ = cmd.Process.Kill()
				t.Fatal("sync request file never appeared")
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := cmd.Wait()
	if err == nil {
		t.Fatal("expected non-zero exit after SIGTERM")
	}
	if cmd.ProcessState.ExitCode() != 143 {
		t.Fatalf("expected exit 143 on SIGTERM, got %d (err=%v)", cmd.ProcessState.ExitCode(), err)
	}
	if _, err := os.Stat(filepath.Join(reqDir, rid+".cancel")); err != nil {
		t.Fatalf("expected %s.cancel to be created: %v", rid, err)
	}
}

func TestWaitNeverWritesCancelFileOnTimeoutOrSIGTERM(t *testing.T) {
	ops := t.TempDir()
	ws := t.TempDir()
	reqDir := filepath.Join(ops, "requests")
	respDir := filepath.Join(ops, "responses")
	if err := os.MkdirAll(reqDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(respDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const rid = "async-keep-1"

	// 1. Timeout expiry must not write .cancel.
	code, out, _ := runCLI([]string{"wait", rid, "--timeout", "0.05"}, []string{"HB_OPS=" + ops, "HB_WORKSPACE=" + ws})
	if code != 1 || !strings.Contains(out, "no reply yet") {
		t.Fatalf("expected wait timeout, got code=%d out=%q", code, out)
	}
	entries, _ := os.ReadDir(reqDir)
	if len(entries) != 0 {
		t.Fatalf("wait timeout wrote unexpected files in requests/: %v", entries)
	}

	// 2. SIGTERM during hb wait must not write .cancel.
	cmd := startClientHelper(t, ops, ws, []string{"wait", rid, "--timeout", "5"})
	time.Sleep(100 * time.Millisecond)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	entries, _ = os.ReadDir(reqDir)
	if len(entries) != 0 {
		t.Fatalf("SIGTERM on hb wait wrote unexpected files in requests/: %v", entries)
	}
}
