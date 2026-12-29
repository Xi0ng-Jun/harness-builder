package executor

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestDockerLifecycle exercises a real Docker daemon. It is opt-in: without
// HB_TEST_DOCKER=1 it skips; with it, a missing daemon or image is a failure
// (UNVERIFIED), never a skip. HB_TEST_DOCKER_IMAGE must name a local image by
// immutable ID (sha256:...) that provides /bin/sh; nothing is pulled.
func TestDockerLifecycle(t *testing.T) {
	if os.Getenv("HB_TEST_DOCKER") != "1" {
		t.Skip("HB_TEST_DOCKER not set")
	}
	bin, err := exec.LookPath("docker")
	if err != nil {
		t.Fatalf("UNVERIFIED: docker CLI not found: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, bin, "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		t.Fatalf("UNVERIFIED: Docker daemon unavailable: %v: %s", err, bytes.TrimSpace(out))
	}
	image := os.Getenv("HB_TEST_DOCKER_IMAGE")
	if !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(image) {
		t.Fatalf("UNVERIFIED: HB_TEST_DOCKER_IMAGE must be a local image ID (sha256:<64 hex>), got %q", image)
	}
	root := t.TempDir()
	state, task, work := filepath.Join(root, "state"), filepath.Join(root, "task"), filepath.Join(root, "state", "runs", "r1")
	for _, d := range []string{state, task, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(task, "input.txt"), []byte("public"), 0o644)
	user := strconv.Itoa(os.Getuid()) + ":" + strconv.Itoa(os.Getgid())
	if os.Getuid() == 0 {
		user = "65534:65534"
		os.Chmod(work, 0o777)
	}
	owner := "hb-live-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	base := Spec{
		Role: "solver", Backend: "docker", ImageID: image, WorkDir: "/work",
		Mounts: []Mount{{Source: task, Target: "/task", ReadOnly: true}, {Source: work, Target: "/work"}},
		CPUs:   1, MemoryMiB: 256, PIDs: 64, Timeout: time.Minute, StateDir: state, Owner: owner, User: user,
		Policy: MountPolicy{Protected: []string{state}, WritableRoots: []string{filepath.Join(state, "runs")}},
	}
	var out bytes.Buffer
	spec := base
	spec.ID, spec.Stdout, spec.Stderr = "live-isolation", &out, &out
	spec.Argv = []string{"/bin/sh", "-c", `set -u
cat /task/input.txt > /work/copied.txt
if touch /task/x 2>/dev/null; then echo TASK_WRITABLE; fi
if touch /rootfs-probe 2>/dev/null; then echo ROOTFS_WRITABLE; fi
ls /sys/class/net | tr '\n' ' '; echo
id -u`}
	p, err := Docker{}.Prepare(ctx, spec)
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Run(ctx, func(time.Time) (time.Time, error) { return time.Time{}, nil })
	if cerr := p.Close(ctx); cerr != nil {
		t.Error(cerr)
	}
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("res=%+v err=%v out=%s", res, err, out.String())
	}
	text := out.String()
	if strings.Contains(text, "WRITABLE") || strings.TrimSpace(strings.Split(text, "\n")[0]) != "lo" {
		t.Fatalf("isolation violated: %q", text)
	}
	if data, _ := os.ReadFile(filepath.Join(work, "copied.txt")); string(data) != "public" {
		t.Fatalf("workspace not writable through approved mount: %q", data)
	}
	kill := base
	kill.ID, kill.Timeout, kill.Argv = "live-timeout", 2*time.Second, []string{"/bin/sh", "-c", "sleep 300"}
	p, err = Docker{}.Prepare(ctx, kill)
	if err != nil {
		t.Fatal(err)
	}
	res, err = p.Run(ctx, func(time.Time) (time.Time, error) { return time.Time{}, nil })
	if cerr := p.Close(ctx); cerr != nil {
		t.Error(cerr)
	}
	if err != nil || !res.TimedOut {
		t.Fatalf("timeout not enforced: res=%+v err=%v", res, err)
	}
	// A second role with its own workspace copy cannot see the first role's
	// files, and a forced cancellation leaves nothing behind.
	other := filepath.Join(state, "runs", "r2")
	if err := os.MkdirAll(other, 0o777); err != nil {
		t.Fatal(err)
	}
	var isoOut bytes.Buffer
	iso := base
	iso.ID, iso.Stdout, iso.Stderr = "live-cancel", &isoOut, &isoOut
	iso.Mounts = []Mount{{Source: task, Target: "/task", ReadOnly: true}, {Source: other, Target: "/work"}}
	iso.Argv = []string{"/bin/sh", "-c", "if [ -e /work/copied.txt ]; then echo LEAK; fi; echo ready; sleep 300"}
	p, err = Docker{}.Prepare(ctx, iso)
	if err != nil {
		t.Fatal(err)
	}
	cctx, ccancel := context.WithCancel(ctx)
	time.AfterFunc(3*time.Second, ccancel)
	_, err = p.Run(cctx, func(time.Time) (time.Time, error) { return time.Time{}, nil })
	if cerr := p.Close(ctx); cerr != nil {
		t.Error(cerr)
	}
	if !errors.Is(err, context.Canceled) || strings.Contains(isoOut.String(), "LEAK") {
		t.Fatalf("cancel/isolation failed: err=%v out=%q", err, isoOut.String())
	}
	left, err := exec.CommandContext(ctx, bin, "ps", "-aq", "--filter", "label="+LabelOwner+"="+owner).Output()
	if err != nil || len(bytes.TrimSpace(left)) != 0 {
		t.Fatalf("containers left behind: %q err=%v", left, err)
	}
}
