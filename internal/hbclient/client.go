package hbclient

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// PollInterval matches POLL_SECONDS in client.py.
var PollInterval = 200 * time.Millisecond

// Main runs the native hb developer client and returns its exit status:
// 0 on success (or --help), 1 on refusal/error, 2 on usage error.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer, env []string) int {
	_ = stdin
	envMap := parseEnv(env)
	top := commandLine()
	var ns object
	extras, err := top.parse(args, &ns)
	if err != nil {
		return report(err, stdout, stderr)
	}
	if len(extras) > 0 {
		return report(top.fail("unrecognized arguments: %s", strings.Join(extras, " ")), stdout, stderr)
	}

	cmd, _ := ns.get("cmd")
	cmdName, _ := cmd.(string)
	actionVal, _ := ns.get("action")
	actionName, _ := actionVal.(string)

	if envMap["HB_WORKER"] != "" && (cmdName == "deliver" || cmdName == "fallback" ||
		(cmdName == "researcher" && (actionName == "use" || actionName == "share"))) {
		return report(top.fail("Leave researcher selection, experience sharing and solver nomination to the main developer"), stdout, stderr)
	}
	if cmdName == "worker" && envMap["HB_RESEARCHERS"] == "" {
		return report(top.fail("worker requires research-v2"), stdout, stderr)
	}

	ops, err := requireEnv(envMap, "HB_OPS")
	if err != nil {
		return report(err, stdout, stderr)
	}

	if cmdName == "wait" {
		rid, _ := getString(ns, "request_id")
		timeout, hasTimeout := getFloat(ns, "timeout")
		return runWait(ops, rid, timeout, hasTimeout, stdout, stderr)
	}

	opArgs, noWait, err := buildArgs(top, cmdName, ns, envMap)
	if err != nil {
		return report(err, stdout, stderr)
	}

	rid := newRequestID()
	if sock, ok := unixSocketPath(ops); ok {
		return runUnix(sock, rid, cmdName, opArgs, noWait, stdout, stderr)
	}
	return runDir(ops, rid, cmdName, opArgs, noWait, stdout, stderr)
}

func buildArgs(top *parser, cmd string, ns object, env map[string]string) (object, bool, error) {
	noWait := false
	if v, ok := ns.get("no_wait"); ok {
		noWait, _ = v.(bool)
	}
	var out object
	switch cmd {
	case "run-many":
		tasks, _ := ns.get("tasks")
		version, _ := ns.get("version")
		out.set("tasks", tasks)
		out.set("version", version)
	case "history", "predictions", "compare", "diff", "restore", "fallback", "researcher":
		for _, m := range ns {
			if m.key != "cmd" {
				out.set(m.key, m.value)
			}
		}
	case "worker":
		brief, _ := ns.get("brief")
		out.set("brief", brief)
		if v, ok := ns.get("researcher"); ok && v != nil {
			out.set("researcher", v)
		}
		if v, ok := ns.get("timeout"); ok && v != nil {
			out.set("timeout", v)
		}
	}
	if v, ok := ns.get("expect"); ok {
		out.set("expect", v)
	}
	if cmd == "run" || cmd == "deliver" || cmd == "save" {
		if ver, ok := getString(ns, "version"); ok && ver != "" {
			out.set("version", ver)
		} else {
			ws, err := requireEnv(env, "HB_WORKSPACE")
			if err != nil {
				return nil, false, err
			}
			harness, ok := getString(ns, "harness")
			if !ok || harness == "" {
				harness = filepath.Join(ws, "harness")
			}
			rel, err := workspaceRel(ws, harness)
			if err != nil {
				return nil, false, err
			}
			out.set("harness", rel)
		}
	}
	if cmd == "run" || cmd == "score" || cmd == "enter" {
		task, _ := ns.get("task")
		out.set("task", task)
	}
	if cmd == "run" {
		if secs, ok := ns.get("seconds"); ok && secs != nil {
			out.set("seconds", secs)
		}
	}
	if cmd == "score" {
		ws, err := requireEnv(env, "HB_WORKSPACE")
		if err != nil {
			return nil, false, err
		}
		product, _ := getString(ns, "product")
		rel, err := workspaceRel(ws, product)
		if err != nil {
			return nil, false, err
		}
		out.set("product", rel)
	}
	if cmd == "enter" {
		rawCmd, _ := ns.get("command")
		command, _ := rawCmd.([]string)
		if len(command) > 0 && command[0] == "--" {
			command = command[1:]
		}
		if len(command) == 0 {
			return nil, false, top.fail("enter: give the command after --")
		}
		out.set("command", command)
		if work, ok := getString(ns, "work"); ok && work != "" {
			ws, err := requireEnv(env, "HB_WORKSPACE")
			if err != nil {
				return nil, false, err
			}
			rel, err := workspaceRel(ws, work)
			if err != nil {
				return nil, false, err
			}
			out.set("work", rel)
		}
	}
	return out, noWait, nil
}

func runDir(ops, rid, op string, args object, noWait bool, stdout, stderr io.Writer) int {
	var payload object
	payload.set("op", op)
	payload.set("args", args)
	payload.set("no_wait", noWait)
	reqDir := filepath.Join(ops, "requests")
	var sigCh chan os.Signal
	if !noWait {
		sigCh = make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
		defer signal.Stop(sigCh)
	}
	tmp := filepath.Join(reqDir, ".tmp-"+rid)
	if err := os.WriteFile(tmp, []byte(pyDumps(payload, -1)), 0o644); err != nil {
		return report(err, stdout, stderr)
	}
	if err := os.Rename(tmp, filepath.Join(reqDir, rid+".json")); err != nil {
		_ = os.Remove(tmp)
		return report(err, stdout, stderr)
	}
	if noWait {
		var ack object
		ack.set("id", rid)
		ack.set("submitted", true)
		fmt.Fprintln(stdout, pyDumps(ack, -1))
		return 0
	}
	return waitDir(ops, rid, 0, false, sigCh, stdout, stderr)
}

func runWait(ops, rid string, timeout float64, hasTimeout bool, stdout, stderr io.Writer) int {
	if sock, ok := unixSocketPath(ops); ok {
		var args object
		args.set("id", rid)
		if hasTimeout {
			args.set("timeout", timeout)
		}
		return runUnix(sock, newRequestID(), "wait", args, false, stdout, stderr)
	}
	return waitDir(ops, rid, timeout, hasTimeout, nil, stdout, stderr)
}

func writeCancelFile(ops, rid string) {
	reqDir := filepath.Join(ops, "requests")
	tmp := filepath.Join(reqDir, ".tmp-"+rid+".cancel")
	if err := os.WriteFile(tmp, nil, 0o644); err != nil {
		return
	}
	if err := os.Rename(tmp, filepath.Join(reqDir, rid+".cancel")); err != nil {
		_ = os.Remove(tmp)
	}
}

func waitDir(ops, rid string, timeout float64, hasTimeout bool, sigCh <-chan os.Signal, stdout, stderr io.Writer) int {
	respPath := filepath.Join(ops, "responses", rid+".json")
	var deadline time.Time
	if hasTimeout {
		deadline = time.Now().Add(time.Duration(timeout * float64(time.Second)))
	}
	for {
		raw, err := os.ReadFile(respPath)
		if err == nil {
			return printReply(raw, stdout, stderr)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return report(err, stdout, stderr)
		}
		if hasTimeout && time.Now().After(deadline) {
			var miss object
			miss.set("id", rid)
			miss.set("ok", false)
			miss.set("error", "no reply yet")
			fmt.Fprintln(stdout, pyDumps(miss, -1))
			return 1
		}
		timer := time.NewTimer(PollInterval)
		select {
		case sig := <-sigCh:
			timer.Stop()
			if raw, err := os.ReadFile(respPath); err == nil {
				return printReply(raw, stdout, stderr)
			}
			writeCancelFile(ops, rid)
			if s, ok := sig.(syscall.Signal); ok {
				return 128 + int(s)
			}
			return 130
		case <-timer.C:
		}
	}
}

func runUnix(sock, rid, op string, args object, noWait bool, stdout, stderr io.Writer) int {
	if sock == "" || !filepath.IsAbs(sock) {
		return report(fmt.Errorf("HB_OPS unix socket path must be absolute: %q", sock), stdout, stderr)
	}
	conn, err := net.Dial("unix", sock)
	if err != nil {
		return report(err, stdout, stderr)
	}
	defer conn.Close()
	var payload object
	payload.set("id", rid)
	payload.set("op", op)
	payload.set("args", args)
	if noWait {
		payload.set("no_wait", true)
	}
	if _, err := fmt.Fprintln(conn, pyDumps(payload, -1)); err != nil {
		return report(err, stdout, stderr)
	}
	raw, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil && len(raw) == 0 {
		return report(err, stdout, stderr)
	}
	if noWait {
		if val, decErr := decodeOrdered(raw); decErr == nil {
			if obj, ok := val.(object); ok {
				if okVal, exists := obj.get("ok"); exists {
					if b, isBool := okVal.(bool); isBool && !b {
						return printReply(raw, stdout, stderr)
					}
				}
			}
		}
		var ack object
		ack.set("id", rid)
		ack.set("submitted", true)
		fmt.Fprintln(stdout, pyDumps(ack, -1))
		return 0
	}
	return printReply(raw, stdout, stderr)
}

func printReply(raw []byte, stdout, stderr io.Writer) int {
	val, err := decodeOrdered(raw)
	if err != nil {
		return report(err, stdout, stderr)
	}
	fmt.Fprintln(stdout, pyDumps(val, 1))
	if obj, ok := val.(object); ok {
		if okVal, exists := obj.get("ok"); exists {
			if b, isBool := okVal.(bool); isBool && b {
				return 0
			}
		}
	}
	return 1
}

// Install places hb and hb-base symlinks pointing to exe inside binDir. It is
// idempotent when they already link to exe, and refuses to overwrite foreign
// files or symlinks pointing elsewhere.
func Install(binDir, exe string) error {
	if binDir == "" {
		return errors.New("bin directory is empty")
	}
	if exe == "" {
		return errors.New("executable path is empty")
	}
	absExe, err := filepath.Abs(exe)
	if err != nil {
		return err
	}
	absExe = filepath.Clean(absExe)
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return err
	}
	for _, name := range []string{"hb", "hb-base"} {
		dst := filepath.Join(binDir, name)
		info, err := os.Lstat(dst)
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Symlink(absExe, dst); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("refusing to overwrite existing non-symlink %s", dst)
		}
		target, err := os.Readlink(dst)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(binDir, target)
		}
		if filepath.Clean(target) != absExe {
			return fmt.Errorf("refusing to overwrite symlink %s pointing to %s", dst, target)
		}
	}
	return nil
}

// Base execs the original developer command recorded in $HB_BIN/base.json.
// The path lookup follows Python's os.execvp: a bare program name is resolved
// on PATH before the process is replaced.
func Base(env []string) error {
	binDir := parseEnv(env)["HB_BIN"]
	if binDir == "" {
		return errors.New("HB_BIN is not set")
	}
	raw, err := os.ReadFile(filepath.Join(binDir, "base.json"))
	if err != nil {
		return fmt.Errorf("cannot read base command: %w", err)
	}
	var argv []string
	if err := json.Unmarshal(raw, &argv); err != nil || len(argv) == 0 {
		return errors.New("invalid base command")
	}
	program := argv[0]
	if !strings.ContainsRune(program, '/') {
		resolved, err := exec.LookPath(program)
		if err != nil {
			return err
		}
		program = resolved
	}
	return syscall.Exec(program, argv, env)
}

func unixSocketPath(ops string) (string, bool) {
	return strings.CutPrefix(ops, "unix:")
}

func newRequestID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return time.Now().Format("20060102T150405") + "-" + hex.EncodeToString(b[:])
}

func parseEnv(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			out[k] = v
		}
	}
	return out
}

func requireEnv(env map[string]string, name string) (string, error) {
	v := env[name]
	if v == "" {
		return "", fmt.Errorf("%s is not set", name)
	}
	return v, nil
}

func getString(ns object, key string) (string, bool) {
	v, ok := ns.get(key)
	if !ok || v == nil {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

func getFloat(ns object, key string) (float64, bool) {
	v, ok := ns.get(key)
	if !ok || v == nil {
		return 0, false
	}
	f, ok := v.(float64)
	return f, ok
}

func workspaceRel(workspace, path string) (string, error) {
	ws, err := realPath(workspace)
	if err != nil {
		return "", err
	}
	p, err := realPath(path)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(ws, p)
	if err != nil {
		return "", err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("%s is not inside the workspace %s", path, ws)
	}
	return rel, nil
}

// realPath mirrors Python's os.path.realpath: it resolves symlinks on the
// longest existing prefix and cleans any non-existent trailing components.
func realPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	var tail []string
	cur := filepath.Clean(abs)
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(abs), nil
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}
