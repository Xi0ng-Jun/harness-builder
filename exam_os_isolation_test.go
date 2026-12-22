package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"harness-builder/internal/experiment"
	"harness-builder/internal/site"
)

// Cross-account exam isolation.
//
// HB_EXAM_TEST_USER   second (grader) account. Unset: the test SKIPS and the
//
//	OS isolation is reported as not exercised; a skip never
//	counts as a pass.
//
// HB_EXAM_TEST_BIN    absolute path of an hb-host binary the grader account
//
//	can execute (required once HB_EXAM_TEST_USER is set).
//
// HB_EXAM_TEST_RUNAS  non-interactive command prefix that runs a command as
//
//	the grader (default "sudo -n -u USER --").
//
// The developer account (the one running go test) must be able to connect
// to the grader's unix socket (mode 0660), e.g. by being a member of the
// grader's primary group. Any configured-but-unusable setting FAILS.
type isolationConfig struct {
	user  string
	uid   int
	bin   string
	runas []string
}

func examIsolationConfig() (isolationConfig, string, error) {
	var cfg isolationConfig
	cfg.user = os.Getenv("HB_EXAM_TEST_USER")
	if cfg.user == "" {
		return cfg, "OS isolation NOT exercised (not a pass): set HB_EXAM_TEST_USER to a second account, HB_EXAM_TEST_BIN to an hb-host it can run, and optionally HB_EXAM_TEST_RUNAS; see tools/cross_account_exam.sh", nil
	}
	u, err := user.Lookup(cfg.user)
	if err != nil {
		return cfg, "", fmt.Errorf("HB_EXAM_TEST_USER=%q: grader account lookup failed: %w", cfg.user, err)
	}
	if cfg.uid, err = strconv.Atoi(u.Uid); err != nil {
		return cfg, "", fmt.Errorf("HB_EXAM_TEST_USER=%q: invalid uid %q", cfg.user, u.Uid)
	}
	if cfg.uid == os.Geteuid() {
		return cfg, "", fmt.Errorf("HB_EXAM_TEST_USER=%q has the developer's own uid %d: not a separate identity", cfg.user, cfg.uid)
	}
	cfg.bin = os.Getenv("HB_EXAM_TEST_BIN")
	if !filepath.IsAbs(cfg.bin) {
		return cfg, "", fmt.Errorf("HB_EXAM_TEST_BIN must be the absolute path of an hb-host binary the grader can execute (got %q)", cfg.bin)
	}
	if info, err := os.Stat(cfg.bin); err != nil || !info.Mode().IsRegular() {
		return cfg, "", fmt.Errorf("HB_EXAM_TEST_BIN=%q: %v", cfg.bin, err)
	}
	cfg.runas = strings.Fields(os.Getenv("HB_EXAM_TEST_RUNAS"))
	if len(cfg.runas) == 0 {
		cfg.runas = []string{"sudo", "-n", "-u", cfg.user, "--"}
	}
	out, err := exec.Command(cfg.runas[0], append(cfg.runas[1:], "id", "-u")...).Output()
	if err != nil {
		return cfg, "", fmt.Errorf("cannot run commands as %s via %q: %v", cfg.user, strings.Join(cfg.runas, " "), err)
	}
	if got := strings.TrimSpace(string(out)); got != strconv.Itoa(cfg.uid) {
		return cfg, "", fmt.Errorf("%q runs as uid %s, expected %s's uid %d", strings.Join(cfg.runas, " "), got, cfg.user, cfg.uid)
	}
	return cfg, "", nil
}

// TestExamOSIsolationGateBehavior runs the gated test in a child process and
// checks the gate itself: unconfigured skips, an invalid or same-uid account
// fails. This guards against the gated test passing vacuously.
func TestExamOSIsolationGateBehavior(t *testing.T) {
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	child := func(env ...string) (int, string) {
		cmd := exec.Command(os.Args[0], "-test.run", "^TestExamOSIsolationGated$", "-test.v", "-test.count=1")
		for _, kv := range os.Environ() {
			if !strings.HasPrefix(kv, "HB_EXAM_TEST_") {
				cmd.Env = append(cmd.Env, kv)
			}
		}
		cmd.Env = append(cmd.Env, env...)
		out, err := cmd.CombinedOutput()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode(), string(out)
		} else if err != nil {
			t.Fatal(err)
		}
		return 0, string(out)
	}
	if code, out := child(); code != 0 || !strings.Contains(out, "--- SKIP: TestExamOSIsolationGated") || !strings.Contains(out, "NOT exercised") {
		t.Fatalf("unconfigured gate must skip with a not-exercised notice: exit %d\n%s", code, out)
	}
	for _, c := range []struct{ name, user, want string }{
		{"nonexistent account", "hb-no-such-account-4f2a9c", "account lookup failed"},
		{"developer's own account", me.Username, "not a separate identity"},
	} {
		code, out := child("HB_EXAM_TEST_USER="+c.user, "HB_EXAM_TEST_BIN=/bin/true")
		if code == 0 || !strings.Contains(out, "--- FAIL: TestExamOSIsolationGated") || !strings.Contains(out, c.want) {
			t.Fatalf("%s must FAIL the gated test with %q: exit %d\n%s", c.name, c.want, code, out)
		}
	}
}

func (cfg isolationConfig) cmd(env []string, args ...string) *exec.Cmd {
	full := append(append(append([]string{}, cfg.runas[1:]...), "env"), env...)
	full = append(full, args...)
	return exec.Command(cfg.runas[0], full...)
}

func (cfg isolationConfig) run(t *testing.T, env []string, dir string, args ...string) []byte {
	t.Helper()
	if dir != "" {
		args = append([]string{"sh", "-c", `cd "$0" && exec "$@"`, dir}, args...)
	}
	out, err := cfg.cmd(env, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("as %s: %v: %v\n%s", cfg.user, args, err, out)
	}
	return out
}

func (cfg isolationConfig) hb(t *testing.T, env []string, dir string, args ...string) map[string]any {
	t.Helper()
	out := cfg.run(t, env, dir, append([]string{cfg.bin, "--json"}, args...)...)
	var v map[string]any
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	if err := json.Unmarshal(lines[len(lines)-1], &v); err != nil {
		t.Fatalf("hb %v: %v\n%s", args, err, out)
	}
	return v
}

// mustBeDenied asserts the developer's own read attempt is refused by the OS.
func mustBeDenied(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("developer account could read the grader's %s: no OS isolation", what)
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("reading the grader's %s failed with %v, not EACCES: isolation unproven", what, err)
	}
	t.Logf("EVIDENCE developer read of grader %s: %v", what, err)
}

func TestExamOSIsolationGated(t *testing.T) {
	cfg, skip, err := examIsolationConfig()
	if skip != "" {
		t.Skip(skip)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("EVIDENCE developer uid=%d grader %s uid=%d via %q", os.Geteuid(), cfg.user, cfg.uid, strings.Join(cfg.runas, " "))
	m := newRigModel(t)
	owner := staticFixture(t).Project.Root
	writeFile(t, filepath.Join(owner, "tickets/holdout/H01.txt"), "Secret ticket "+rigTicketCanary+"\n")
	writeFile(t, filepath.Join(owner, "answers/holdout/H01.json"), `{"queue":"`+rigAnswerCanary+`","priority":"P1"}`)
	env := []string{"ANTHROPIC_BASE_URL=" + m.srv.URL, "ANTHROPIC_AUTH_TOKEN=private-canary", "HB_TRUSTED_NATIVE=1", "HOME=/nonexistent-hb-home"}

	// A handoff directory both accounts can reach; it never holds the
	// grader's store. The owner copy staged here is removed once copied.
	shared, err := os.MkdirTemp("/tmp", "hbx-iso-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(shared) })
	if err := os.Chmod(shared, 0o777); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(shared, "owner-staged")
	if out, err := exec.Command("cp", "-a", owner, staged).CombinedOutput(); err != nil {
		t.Fatalf("stage owner project: %v %s", err, out)
	}
	exec.Command("chmod", "-R", "a+rX", staged).Run()

	private := strings.TrimSpace(string(cfg.run(t, nil, "", "mktemp", "-d", "/tmp/hbx-grader-XXXXXX")))
	t.Cleanup(func() { cfg.cmd(nil, "rm", "-rf", private).Run() })
	cfg.run(t, nil, "", "chmod", "0700", private)
	ownerCopy, store := filepath.Join(private, "owner"), filepath.Join(private, "store")
	cfg.run(t, nil, "", "cp", "-r", staged, ownerCopy)
	os.RemoveAll(staged)
	genv := append(env, "HOME="+private)
	cfg.hb(t, genv, ownerCopy, "prepare", "--local", "--apply", "--model", "offline")
	cfg.hb(t, genv, ownerCopy, "plan", "--test")
	cfg.hb(t, genv, ownerCopy, "exam-server", "init", "--store", store)
	pack := cfg.hb(t, genv, ownerCopy, "exam-server", "pack", "--store", store, "--project", ownerCopy)["pack"].(string)
	grant := cfg.hb(t, genv, ownerCopy, "exam-server", "grant", "--store", store, "--pack", pack, "--uid", strconv.Itoa(os.Geteuid()), "--uses", "1")
	tokFile := filepath.Join(t.TempDir(), "exam.token")
	writeFile(t, tokFile, grant["token"].(string)+"\n")
	sock, export := filepath.Join(shared, "e.sock"), filepath.Join(shared, "export")
	cfg.hb(t, genv, ownerCopy, "exam-server", "export-public", "--store", store, "--pack", pack, "--out", export,
		"--backend", "unix:"+sock, "--grant", grant["grant"].(string), "--token-file", tokFile)
	cfg.run(t, nil, "", "chmod", "-R", "a+rX", export)
	srv := cfg.cmd(genv, "sh", "-c", `cd "$0" && exec "$@"`, ownerCopy, cfg.bin, "exam-server", "serve", "--store", store, "--socket", sock)
	var srvLog bytes.Buffer
	srv.Stdout, srv.Stderr = &srvLog, &srvLog
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		srv.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { srv.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			srv.Process.Kill()
		}
		t.Logf("grader server log:\n%s", srvLog.String())
	})
	for i := 0; ; i++ {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if i > 100 {
			t.Fatalf("grader server did not start: %s", srvLog.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Identity and directory-permission evidence on both sides.
	t.Logf("EVIDENCE grader side:\n%s", cfg.run(t, nil, "", "sh", "-c", `id; stat -c '%A %U %n' "$0" "$0/store" "$0/store/packs"; ls "$0/store/packs"`, private))
	if !bytes.Contains(cfg.run(t, nil, "", "cat", filepath.Join(ownerCopy, "answers/holdout/H01.json")), []byte(rigAnswerCanary)) {
		t.Fatal("grader cannot read its own private holdout answers")
	}
	_, err = os.ReadDir(store)
	mustBeDenied(t, "store", err)
	_, err = os.ReadFile(filepath.Join(ownerCopy, "answers/holdout/H01.json"))
	mustBeDenied(t, "holdout answers", err)
	_, err = os.ReadFile(filepath.Join(store, "packs", pack, "meta.json"))
	mustBeDenied(t, "pack metadata", err)

	// Development side: the exported public project, optimized and examined
	// through the supported interface, with the same-user switch unset.
	devDir := filepath.Join(t.TempDir(), "dev")
	t.Cleanup(func() { writableTree(devDir) })
	if out, err := exec.Command("cp", "-r", export, devDir).CombinedOutput(); err != nil {
		t.Fatalf("copy export: %v %s", err, out)
	}
	t.Setenv("ANTHROPIC_BASE_URL", m.srv.URL)
	t.Setenv("HB_EXAM_SAME_USER_TEST", "")
	t.Chdir(devDir)
	if _, err := site.Prepare(devDir, site.Options{Local: true, Apply: true, Model: "offline"}); err != nil {
		t.Fatal(err)
	}
	r := &examRig{t: t, model: m, devDir: devDir}
	p := r.develop()
	final, state, err := r.runExam(p, p.Experiment["id"].(string), false)
	if err != nil {
		t.Fatalf("cross-account exam through the supported interface: %v", err)
	}
	countedAll(t, final, "baseline", "delivered")
	started := ledgerKinds(t, state, "exam_started")
	be, _ := started[0]["backend"].(map[string]any)
	if len(started) != 1 || be["isolation"] != "separate-uid" {
		t.Fatalf("exam not recorded as separate-uid: %v", be)
	}
	t.Logf("EVIDENCE exam isolation=%v results=%v", be["isolation"], final["results"])
	paths, err := experiment.WriteReport(state)
	if err != nil {
		t.Fatal(err)
	}
	if md, _ := os.ReadFile(paths["text"].(string)); bytes.Contains(md, []byte(notBlind)) {
		t.Fatal("isolated exam labeled as a same-user test")
	}
	for _, c := range rigCanaries {
		if treeHas(t, devDir, c) {
			t.Fatalf("holdout marker %s on the development side", c)
		}
	}
}
