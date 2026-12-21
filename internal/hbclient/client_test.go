package hbclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"harness-builder/internal/opsserver"
)

type recordedCall struct {
	op   string
	args map[string]any
}

func startFakeServer(t *testing.T, transport string, fn func(context.Context, string, map[string]any) (map[string]any, error)) (string, string) {
	t.Helper()
	ws := t.TempDir()
	h := opsserver.HandlerFunc(fn)
	if transport == "dir" {
		opsDir := filepath.Join(t.TempDir(), "ops")
		srv := opsserver.NewDirServer(opsDir, h, opsserver.WithPollInterval(5*time.Millisecond))
		ctx, cancel := context.WithCancel(context.Background())
		if err := srv.Start(ctx); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			cancel()
			srv.Stop()
		})
		return opsDir, ws
	}
	sockDir, err := os.MkdirTemp("", "hb-cli-*")
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(sockDir, "ops.sock")
	ln, err := opsserver.ListenUnix(sock)
	if err != nil {
		_ = os.RemoveAll(sockDir)
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = opsserver.ServeUnix(ctx, ln, h)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = os.RemoveAll(sockDir)
	})
	return "unix:" + sock, ws
}

func runCLI(args []string, env []string) (int, string, string) {
	var out, errBuf bytes.Buffer
	code := Main(args, strings.NewReader(""), &out, &errBuf, env)
	return code, out.String(), errBuf.String()
}

func TestClientCommandsBothTransports(t *testing.T) {
	oldPoll := PollInterval
	PollInterval = 5 * time.Millisecond
	t.Cleanup(func() { PollInterval = oldPoll })

	for _, transport := range []string{"dir", "unix"} {
		t.Run(transport, func(t *testing.T) {
			var last recordedCall
			release := make(chan struct{})
			ops, ws := startFakeServer(t, transport, func(_ context.Context, op string, args map[string]any) (map[string]any, error) {
				last = recordedCall{op: op, args: args}
				switch op {
				case "slow":
					<-release
					return map[string]any{"ok": true}, nil
				case "refuse":
					return nil, errors.New("denied")
				case "run":
					if args["task"] == "slow" {
						<-release
					}
					return map[string]any{"echo_op": op, "args": args}, nil
				default:
					return map[string]any{"echo_op": op, "args": args}, nil
				}
			})
			env := []string{"HB_OPS=" + ops, "HB_WORKSPACE=" + ws}
			harnessDir := filepath.Join(ws, "harness")
			prodDir := filepath.Join(ws, "prod")
			if err := os.MkdirAll(harnessDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(prodDir, 0o755); err != nil {
				t.Fatal(err)
			}

			// run with default harness, --seconds, --expect
			code, out, errOut := runCLI([]string{"run", "p1", "--seconds", "15", "--expect", `{"why":"test","min":0.5}`}, env)
			if code != 0 || errOut != "" {
				t.Fatalf("run failed: code=%d out=%s err=%s", code, out, errOut)
			}
			if last.op != "run" || last.args["task"] != "p1" || last.args["harness"] != "harness" {
				t.Fatalf("unexpected run call: %#v", last)
			}
			if _, has := last.args["expect"]; !has {
				t.Fatalf("expected expect arg: %#v", last.args)
			}

			// run with --version
			code, _, _ = runCLI([]string{"run", "p2", "--version", "v1"}, env)
			if code != 0 || last.args["version"] != "v1" || last.args["harness"] != nil {
				t.Fatalf("unexpected version run: code=%d call=%#v", code, last)
			}

			// score
			code, _, _ = runCLI([]string{"score", "p1", prodDir}, env)
			if code != 0 || last.op != "score" || last.args["product"] != "prod" {
				t.Fatalf("unexpected score call: code=%d call=%#v", code, last)
			}

			// enter with --work before TASK (matching client.py argparse.REMAINDER)
			workDir := filepath.Join(ws, "w")
			code, _, _ = runCLI([]string{"enter", "--work", workDir, "p1", "--", "ls", "-la"}, env)
			if code != 0 || last.op != "enter" || last.args["work"] != "w" {
				t.Fatalf("unexpected enter call: code=%d call=%#v", code, last)
			}
			if !reflect.DeepEqual(last.args["command"], []any{"ls", "-la"}) {
				t.Fatalf("unexpected enter command: %#v", last.args["command"])
			}

			// researcher share/review & worker
			code, _, _ = runCLI([]string{"researcher", "share", "--note", "n", "--scope", "s", "--recheck", "r", "--from", "r0001", "r0002"}, env)
			if code != 0 || last.op != "researcher" || last.args["action"] != "share" {
				t.Fatalf("unexpected researcher share: code=%d call=%#v", code, last)
			}
			code, _, _ = runCLI([]string{"researcher", "review", "0001-exp", "--decision", "use", "--why", "helps"}, env)
			if code != 0 || last.args["action"] != "review" || last.args["decision"] != "use" {
				t.Fatalf("unexpected researcher review: code=%d call=%#v", code, last)
			}
			envV2 := append(append([]string{}, env...), "HB_RESEARCHERS=/researchers")
			code, _, _ = runCLI([]string{"worker", "--brief", "analyze"}, envV2)
			if code != 0 || last.op != "worker" || last.args["brief"] != "analyze" {
				t.Fatalf("unexpected worker call: code=%d call=%#v", code, last)
			}
			if _, has := last.args["timeout"]; has {
				t.Fatalf("expected omitted nil timeout in worker args: %#v", last.args)
			}
			if _, has := last.args["researcher"]; has {
				t.Fatalf("expected omitted nil researcher in worker args: %#v", last.args)
			}

			// run --no-wait + wait timeout + wait success
			code, out, _ = runCLI([]string{"run", "slow", "--version", "v0", "--no-wait"}, env)
			if code != 0 {
				t.Fatalf("no-wait failed: %s", out)
			}
			var ack map[string]any
			if err := json.Unmarshal([]byte(out), &ack); err != nil || ack["submitted"] != true {
				t.Fatalf("bad no-wait ack: %q err=%v", out, err)
			}
			rid := ack["id"].(string)
			code, out, _ = runCLI([]string{"wait", rid, "--timeout", "0.03"}, env)
			if code != 1 || !strings.Contains(out, "no reply yet") {
				t.Fatalf("expected wait timeout, got code=%d out=%q", code, out)
			}
			close(release)
			code, out, _ = runCLI([]string{"wait", rid, "--timeout", "2"}, env)
			if code != 0 || !strings.Contains(out, `"ok": true`) {
				t.Fatalf("expected wait success, got code=%d out=%q", code, out)
			}

			// status, deliver, save, fallback, run-many, history, predictions, compare, diff, restore
			for _, tc := range []struct {
				args []string
				op   string
			}{
				{[]string{"status"}, "status"},
				{[]string{"deliver", "--version", "v1"}, "deliver"},
				{[]string{"save"}, "save"},
				{[]string{"fallback", "--version", "v1"}, "fallback"},
				{[]string{"run-many", "--tasks", "p1", "p2", "--version", "v1"}, "run-many"},
				{[]string{"history", "--task", "p1"}, "history"},
				{[]string{"predictions"}, "predictions"},
				{[]string{"compare", "v0", "v1"}, "compare"},
				{[]string{"diff", "v0", "v1"}, "diff"},
				{[]string{"restore", "v0", "--to", "copy"}, "restore"},
			} {
				code, out, errOut = runCLI(tc.args, env)
				if code != 0 || last.op != tc.op {
					t.Fatalf("%v: code=%d op=%s out=%s err=%s", tc.args, code, last.op, out, errOut)
				}
			}
		})
	}
}

func TestClientUsageErrorsGuardsAndRefusal(t *testing.T) {
	ops, ws := startFakeServer(t, "dir", func(_ context.Context, op string, _ map[string]any) (map[string]any, error) {
		return nil, errors.New("not allowed: " + op)
	})
	env := []string{"HB_OPS=" + ops, "HB_WORKSPACE=" + ws}
	workerEnv := append(append([]string{}, env...), "HB_WORKER=1")

	if code, out, _ := runCLI([]string{"--help"}, env); code != 0 || !strings.Contains(out, "usage: hb") {
		t.Fatalf("--help: code=%d out=%q", code, out)
	}
	if code, out, _ := runCLI([]string{"run", "--help"}, env); code != 0 || !strings.Contains(out, "usage: hb run") {
		t.Fatalf("run --help: code=%d out=%q", code, out)
	}
	usageCases := []struct {
		args []string
		env  []string
		want string
	}{
		{[]string{}, env, "required"},
		{[]string{"bogus"}, env, "invalid choice"},
		{[]string{"status", "extra"}, env, "unrecognized arguments"},
		{[]string{"run", "p1", "--version", "v0", "--harness", "h"}, env, "not allowed with"},
		{[]string{"run", "p1", "--seconds", "nope"}, env, "invalid float value"},
		{[]string{"run", "p1", "--expect", "{bad"}, env, "invalid loads value"},
		{[]string{"enter", "p1"}, env, "give the command after --"},
		{[]string{"worker", "--brief", "x"}, env, "research-v2"},
		{[]string{"deliver", "--version", "v1"}, workerEnv, "main developer"},
		{[]string{"fallback", "--version", "v1"}, workerEnv, "main developer"},
		{[]string{"researcher", "use", "r0"}, workerEnv, "main developer"},
		{[]string{"researcher", "share"}, workerEnv, "main developer"},
	}
	for _, tc := range usageCases {
		code, _, errOut := runCLI(tc.args, tc.env)
		if code != 2 || !strings.Contains(errOut, tc.want) {
			t.Errorf("%v: want exit 2 containing %q, got code=%d stderr=%q", tc.args, tc.want, code, errOut)
		}
	}

	// Missing env and outside workspace -> exit 1.
	if code, _, errOut := runCLI([]string{"status"}, nil); code != 1 || !strings.Contains(errOut, "HB_OPS") {
		t.Errorf("missing HB_OPS: code=%d err=%q", code, errOut)
	}
	if code, _, errOut := runCLI([]string{"status"}, []string{"HB_OPS=unix:rel.sock"}); code != 1 || !strings.Contains(errOut, "absolute") {
		t.Errorf("relative unix sock: code=%d err=%q", code, errOut)
	}
	outside := t.TempDir()
	if code, _, errOut := runCLI([]string{"score", "p1", outside}, env); code != 1 || !strings.Contains(errOut, "not inside the workspace") {
		t.Errorf("outside workspace: code=%d err=%q", code, errOut)
	}
	// Server refusal -> exit 1 with JSON reply on stdout.
	if code, out, _ := runCLI([]string{"status"}, env); code != 1 || !strings.Contains(out, `"ok": false`) {
		t.Errorf("refusal: code=%d out=%q", code, out)
	}
}

func TestInstall(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "hb-host")
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(exe, []byte(""), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other, []byte(""), 0o755); err != nil {
		t.Fatal(err)
	}

	binDir := filepath.Join(dir, "bin")
	if err := Install(binDir, exe); err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	target, err := os.Readlink(filepath.Join(binDir, "hb"))
	if err != nil || target != exe {
		t.Fatalf("expected symlink to %s, got %q err=%v", exe, target, err)
	}
	// Idempotent second call.
	if err := Install(binDir, exe); err != nil {
		t.Fatalf("idempotent Install failed: %v", err)
	}

	// Foreign symlink refused.
	foreignBin := filepath.Join(dir, "bin-sym")
	if err := os.MkdirAll(foreignBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, filepath.Join(foreignBin, "hb")); err != nil {
		t.Fatal(err)
	}
	if err := Install(foreignBin, exe); err == nil {
		t.Fatal("expected error overwriting foreign symlink")
	}

	// Regular file refused.
	fileBin := filepath.Join(dir, "bin-file")
	if err := os.MkdirAll(fileBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fileBin, "hb"), []byte("foreign"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Install(fileBin, exe); err == nil {
		t.Fatal("expected error overwriting regular file")
	}

	// Relative symlink pointing to the same exe is accepted idempotently.
	relBin := filepath.Join(dir, "bin-rel")
	if err := os.MkdirAll(relBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../hb-host", filepath.Join(relBin, "hb")); err != nil {
		t.Fatal(err)
	}
	if err := Install(relBin, exe); err != nil {
		t.Fatalf("expected equivalent relative symlink to succeed: %v", err)
	}
}

func TestPyJSONFormatting(t *testing.T) {
	v, err := decodeOrdered([]byte(`{"z":1,"a":9007199254740993,"f":1.0,"u":"é"}`))
	if err != nil {
		t.Fatal(err)
	}
	got := pyDumps(v, -1)
	want := `{"z": 1, "a": 9007199254740993, "f": 1.0, "u": "\u00e9"}`
	if got != want {
		t.Fatalf("pyDumps mismatch:\n got: %s\nwant: %s", got, want)
	}
}
