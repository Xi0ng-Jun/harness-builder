package executor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func nativeSpec(argv ...string) Spec {
	return Spec{ID: "run-1", Role: "solver", Backend: "native", Argv: argv,
		Env: []string{"PATH=/usr/bin:/bin"}, KillGrace: 200 * time.Millisecond}
}

func prepareNative(t *testing.T, spec Spec) Prepared {
	t.Helper()
	p, err := Native{}.Prepare(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close(context.Background()) })
	return p
}

func TestNativeRunExitCodeAndOnStart(t *testing.T) {
	var out bytes.Buffer
	spec := nativeSpec("sh", "-c", `echo "hi $HB_X"; exit 3`)
	spec.Env = append(spec.Env, "HB_X=env")
	spec.Stdout = &out
	spec.WorkDir = t.TempDir()
	p := prepareNative(t, spec)
	var calls atomic.Int32
	var seen time.Time
	res, err := p.Run(context.Background(), func(at time.Time) (time.Time, error) {
		calls.Add(1)
		seen = at
		return time.Time{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || !seen.Equal(res.Started) || res.Ended.Before(res.Started) {
		t.Fatalf("onStart calls=%d seen=%v result=%+v", calls.Load(), seen, res)
	}
	if res.ExitCode != 3 || res.TimedOut || strings.TrimSpace(out.String()) != "hi env" {
		t.Fatalf("result=%+v out=%q", res, out.String())
	}
	if _, err := p.Run(context.Background(), nil); err == nil {
		t.Fatal("second Run accepted")
	}
}

func TestNativeEnvironmentIsExplicit(t *testing.T) {
	t.Setenv("HB_UPSTREAM_SECRET", "leak")
	var out bytes.Buffer
	spec := nativeSpec("sh", "-c", `echo "[$HB_UPSTREAM_SECRET]"`)
	spec.Stdout = &out
	if _, err := prepareNative(t, spec).Run(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out.String()) != "[]" {
		t.Fatalf("host environment leaked: %q", out.String())
	}
}

func TestNativeTimeoutCountsFromActualStart(t *testing.T) {
	spec := nativeSpec("sh", "-c", "sleep 0.3")
	spec.Timeout = 900 * time.Millisecond
	p := prepareNative(t, spec)
	time.Sleep(1200 * time.Millisecond) // preparation time is not role time
	res, err := p.Run(context.Background(), func(time.Time) (time.Time, error) { return time.Time{}, nil })
	if err != nil || res.TimedOut || res.ExitCode != 0 {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func processGone(pid int) bool {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	fields := strings.Fields(string(data))
	return len(fields) > 2 && fields[2] == "Z"
}

func waitGone(t *testing.T, pidFile string) {
	t.Helper()
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	deadline := time.Now().Add(3 * time.Second)
	for !processGone(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d survived process-group termination", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNativeTimeoutAnchorsAtReturnedStartFact(t *testing.T) {
	spec := nativeSpec("sh", "-c", "sleep 30")
	spec.Timeout = 800 * time.Millisecond
	spec.KillGrace = 50 * time.Millisecond
	p := prepareNative(t, spec)
	begin := time.Now()
	res, err := p.Run(context.Background(), func(observed time.Time) (time.Time, error) {
		time.Sleep(400 * time.Millisecond) // delayed confirmation, as the bridge marker is
		return observed.Add(400 * time.Millisecond), nil
	})
	if err != nil || !res.TimedOut {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	// The solver timeout runs from the confirmed StartFact (~400ms in): the
	// 400ms startup confirmation must not eat into the 800ms solver timeout.
	if elapsed := time.Since(begin); elapsed < 1150*time.Millisecond || elapsed > 1600*time.Millisecond {
		t.Fatalf("timeout not anchored at the returned StartFact: %v (want ~1200ms)", elapsed)
	}
	if res.Started.IsZero() || res.Ended.Before(res.Started) {
		t.Fatalf("observed process start not kept separately: %+v", res)
	}
}

func TestNativeTimeoutKillsProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	spec := nativeSpec("sh", "-c", `trap "" TERM; sleep 30 & echo $! > `+pidFile+`; wait`)
	spec.Timeout = 300 * time.Millisecond
	p := prepareNative(t, spec)
	res, err := p.Run(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || res.Ended.Sub(res.Started) < 300*time.Millisecond || res.Ended.Sub(res.Started) > 5*time.Second {
		t.Fatalf("res=%+v", res)
	}
	waitGone(t, pidFile)
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	ev := p.(Evidencer).Evidence()
	if !ev.Verified || len(ev.Actions) == 0 {
		t.Fatalf("missing cleanup evidence %+v", ev)
	}
}

func TestNativeCancellation(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	spec := nativeSpec("sh", "-c", `sleep 30 & echo $! > `+pidFile+`; wait`)
	p := prepareNative(t, spec)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	begin := time.Now()
	_, err := p.Run(ctx, nil)
	if !errors.Is(err, context.Canceled) || time.Since(begin) > 5*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(begin))
	}
	waitGone(t, pidFile)
}

func TestNativeOnStartFailureStopsChild(t *testing.T) {
	spec := nativeSpec("sleep", "30")
	p := prepareNative(t, spec)
	begin := time.Now()
	_, err := p.Run(context.Background(), func(time.Time) (time.Time, error) { return time.Time{}, errors.New("ledger down") })
	if err == nil || !strings.Contains(err.Error(), "ledger down") || time.Since(begin) > 5*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(begin))
	}
}

func TestNativeCloseIsIdempotentAndBlocksRun(t *testing.T) {
	p := prepareNative(t, nativeSpec("true"))
	for i := 0; i < 2; i++ {
		if err := p.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.Run(context.Background(), nil); err == nil {
		t.Fatal("Run after Close accepted")
	}
}

func TestNativeCloseStopsRunningRole(t *testing.T) {
	p := prepareNative(t, nativeSpec("sleep", "30"))
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := p.Run(context.Background(), func(time.Time) (time.Time, error) { close(started); return time.Time{}, nil })
		done <- err
	}()
	<-started
	cctx, cancel := context.WithCancel(context.Background())
	cancel() // cleanup must not depend on the caller's (cancelled) context
	if err := p.Close(cctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after Close")
	}
}

func TestNativeRejectsUnenforceableSpecs(t *testing.T) {
	for name, spec := range map[string]Spec{
		"empty argv": nativeSpec(),
		"mounts":     func() Spec { s := nativeSpec("true"); s.Mounts = []Mount{{Source: "/tmp", Target: "/tmp"}}; return s }(),
		"image":      func() Spec { s := nativeSpec("true"); s.ImageID = "sha256:" + strings.Repeat("a", 64); return s }(),
		"no id":      func() Spec { s := nativeSpec("true"); s.ID = ""; return s }(),
		"redacted":   func() Spec { s := nativeSpec("true"); s.Env = []string{"K=" + RedactedValue}; return s }(),
	} {
		if _, err := (Native{}).Prepare(context.Background(), spec); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
