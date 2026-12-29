package executor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDockerMockLifecycle(t *testing.T) {
	f := newDockerFixture(t)
	f.setAfter(4)
	f.write("start.sh", "echo out-line\necho err-line >&2\n")
	p, err := f.prepare()
	if err != nil {
		t.Fatal(err)
	}
	res, err := p.Run(context.Background(), f.onStart)
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 4 || res.TimedOut || f.onStartHit.Load() != 1 || res.Ended.Before(res.Started) {
		t.Fatalf("res=%+v onStart=%d", res, f.onStartHit.Load())
	}
	if !strings.Contains(f.stdout.String(), "out-line") {
		t.Fatalf("stdout not attached: %q", f.stdout.String())
	}
	for i := 0; i < 2; i++ {
		if err := p.Close(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	calls := f.calls()
	var verbs []string
	for _, c := range calls {
		if v := strings.Fields(c)[0]; len(verbs) == 0 || verbs[len(verbs)-1] != v {
			verbs = append(verbs, v) // start-confirmation polling repeats inspect
		}
	}
	want := []string{"create", "inspect", "start", "inspect", "rm", "inspect"}
	if !slices.Equal(verbs, want) {
		t.Fatalf("lifecycle %v, want %v\n%s", verbs, want, strings.Join(calls, "\n"))
	}
	// Assert the required lifecycle partial order and call counts without
	// assuming fixed array indices (start-confirmation polling may interleave
	// extra inspect calls, and cleanup may run in any order relative to them).
	indexOf := func(pred func(string) bool) int {
		for i, c := range calls {
			if pred(c) {
				return i
			}
		}
		return -1
	}
	createIdx := indexOf(func(c string) bool { return c == "create" || strings.HasPrefix(c, "create ") })
	firstInspectIdx := indexOf(func(c string) bool { return strings.HasPrefix(c, "inspect ") })
	startIdx := indexOf(func(c string) bool { return c == "start -a "+f.id })
	rmIdx := indexOf(func(c string) bool { return c == "rm -f "+f.id })
	lastInspectIdx := -1
	for i, c := range calls {
		if strings.HasPrefix(c, "inspect ") {
			lastInspectIdx = i
		}
	}
	if f.countCalls("create ") != 1 || f.countCalls("start -a "+f.id) != 1 || f.countCalls("rm -f "+f.id) != 1 {
		t.Errorf("expected exactly one create, one start and one rm, got calls=%v", calls)
	}
	if createIdx < 0 || firstInspectIdx < 0 || startIdx < 0 || rmIdx < 0 || lastInspectIdx < 0 ||
		!(createIdx < firstInspectIdx && firstInspectIdx < startIdx && startIdx < rmIdx && rmIdx < lastInspectIdx) {
		t.Errorf("lifecycle partial order violated (create < inspect < start < rm < inspect): calls=%v", calls)
	}
	create := calls[createIdx]
	for _, flag := range []string{"--pull=never", "--network=none", "--user=1000:1000", "--cpus=1.5",
		"--memory=512m", "--memory-swap=512m", "--pids-limit=128", "--read-only", "--tmpfs=/tmp:",
		"--cap-drop=ALL", "--security-opt=no-new-privileges", "--label=hb.owner=hb-test-owner",
		"--label=hb.run=run-7", "--label=hb.state=" + StateLabel(f.spec.StateDir), "--env-file=/dev/fd/3 ",
		"--entrypoint=/bin/agent ", "--workdir=/work", "--mount=type=bind,source=" + f.spec.Mounts[0].Source + ",target=/task,readonly ",
		"--mount=type=bind,source=" + f.spec.Mounts[1].Source + ",target=/work ",
		f.spec.ImageID + " --go"} {
		if !strings.Contains(create+" ", flag) {
			t.Errorf("create args missing %q:\n%s", flag, create)
		}
	}
	for _, forbidden := range []string{"hb-secret-value", "--privileged", "-v ", "--volume", "--network=host", "--cap-add"} {
		if strings.Contains(strings.Join(calls, "\n"), forbidden) {
			t.Errorf("docker argv contains %q", forbidden)
		}
	}
	envFile, _ := os.ReadFile(filepath.Join(f.dir, "create.envfile"))
	env, _ := os.ReadFile(filepath.Join(f.dir, "create.env"))
	if string(envFile) != "HB_MODEL_KEY=hb-secret-value\n" || strings.Contains(string(env), "hb-secret-value") {
		t.Errorf("credential must travel only through the env-file pipe: file=%q", envFile)
	}
	ev := p.(Evidencer).Evidence()
	if !ev.Verified || ev.Target != f.id || len(ev.Errors) != 0 {
		t.Fatalf("cleanup evidence %+v", ev)
	}
	recs, err := readLedger(f.spec.StateDir)
	if err != nil || len(pendingContainers(recs)) != 0 {
		t.Fatalf("ledger still pending: %+v %v", recs, err)
	}
}

func TestDockerSpecRefusedBeforeDockerRuns(t *testing.T) {
	mutate := map[string]func(*Spec){
		"mutable tag":      func(s *Spec) { s.ImageID = "ubuntu:22.04" },
		"repo digest":      func(s *Spec) { s.ImageID = "registry.example/x@sha256:" + strings.Repeat("a", 64) },
		"short id":         func(s *Spec) { s.ImageID = "sha256:abc" },
		"root user":        func(s *Spec) { s.User = "0" },
		"root uid gid":     func(s *Spec) { s.User = "0:1000" },
		"root name":        func(s *Spec) { s.User = "root" },
		"root name group":  func(s *Spec) { s.User = "root:1000" },
		"root group":       func(s *Spec) { s.User = "1000:0" },
		"agent root group": func(s *Spec) { s.User = "agent:root" },
		"empty user":       func(s *Spec) { s.User = "" },
		"root workdir":     func(s *Spec) { s.WorkDir = "/" },
		"bad platform":     func(s *Spec) { s.Platform = "--privileged" },
		"os only platform": func(s *Spec) { s.Platform = "linux" },
		"no cpu limit":     func(s *Spec) { s.CPUs = 0 },
		"no memory limit":  func(s *Spec) { s.MemoryMiB = 0 },
		"no pids limit":    func(s *Spec) { s.PIDs = 0 },
		"writable project": func(s *Spec) { s.Mounts = append(s.Mounts, Mount{Source: s.Policy.Protected[0], Target: "/p"}) },
		"docker socket": func(s *Spec) {
			s.Mounts = append(s.Mounts, Mount{Source: "/var/run/docker.sock", Target: "/s", ReadOnly: true})
		},
		"writable base": func(s *Spec) { s.Mounts[0].ReadOnly = false },
		"no state dir":  func(s *Spec) { s.StateDir = "" },
		"no owner":      func(s *Spec) { s.Owner = "" },
		"bad env":       func(s *Spec) { s.Env = []string{"NOEQUALS"} },
		"bad env key":   func(s *Spec) { s.Env = []string{"1BAD=x"} },
		"redacted env":  func(s *Spec) { s.Env = []string{"HB_MODEL_KEY=" + RedactedValue} },
		"env newline":   func(s *Spec) { s.Env = []string{"A=x\nDOCKER_HOST=tcp://evil"} },
		"whole state dir": func(s *Spec) {
			s.Policy.Protected = nil
			s.Mounts = append(s.Mounts, Mount{Source: s.StateDir, Target: "/s", ReadOnly: true})
		},
		"ownership ledger dir": func(s *Spec) {
			s.Policy.Protected = nil
			os.MkdirAll(s.StateDir+"/executor", 0o700)
			s.Mounts = append(s.Mounts, Mount{Source: s.StateDir + "/executor", Target: "/l", ReadOnly: true})
		},
		"relative workdir":     func(s *Spec) { s.WorkDir = "work" },
		"empty argv":           func(s *Spec) { s.Argv = nil },
		"wrong backend":        func(s *Spec) { s.Backend = "native" },
		"no timeout":           func(s *Spec) { s.Timeout = 0 },
		"label injection":      func(s *Spec) { s.ID = "run,hb.owner=x" },
		"flag looking argv[0]": func(s *Spec) { s.ImageID = "--privileged" },
	}
	for name, m := range mutate {
		t.Run(name, func(t *testing.T) {
			f := newDockerFixture(t)
			m(&f.spec)
			if _, err := f.prepare(); err == nil {
				t.Fatal("unsafe spec accepted")
			}
			if c := f.calls(); len(c) != 0 {
				t.Fatalf("docker invoked for refused spec: %v", c)
			}
		})
	}
}

func TestDockerInspectRefusals(t *testing.T) {
	cases := map[string]struct {
		mutate func(*inspectDoc)
		want   string
	}{
		"image drift":        {func(d *inspectDoc) { d.Image = "sha256:" + strings.Repeat("b", 64) }, "image"},
		"image missing":      {func(d *inspectDoc) { d.Image = "" }, "image"},
		"network":            {func(d *inspectDoc) { d.HostConfig.NetworkMode = "bridge" }, "network"},
		"root user":          {func(d *inspectDoc) { d.Config.User = "0" }, "user"},
		"empty user":         {func(d *inspectDoc) { d.Config.User = "" }, "user"},
		"other user":         {func(d *inspectDoc) { d.Config.User = "1001:1001" }, "user"},
		"privileged":         {func(d *inspectDoc) { d.HostConfig.Privileged = true }, "privileged"},
		"cpu limit":          {func(d *inspectDoc) { d.HostConfig.NanoCpus = 0 }, "cpu"},
		"memory limit":       {func(d *inspectDoc) { d.HostConfig.Memory = 0 }, "memory"},
		"swap":               {func(d *inspectDoc) { d.HostConfig.MemorySwap = -1 }, "memory"},
		"pids missing":       {func(d *inspectDoc) { d.HostConfig.PidsLimit = nil }, "pids"},
		"pids wrong":         {func(d *inspectDoc) { n := int64(-1); d.HostConfig.PidsLimit = &n }, "pids"},
		"writable rootfs":    {func(d *inspectDoc) { d.HostConfig.ReadonlyRootfs = false }, "read-only"},
		"cap add":            {func(d *inspectDoc) { d.HostConfig.CapAdd = []string{"SYS_ADMIN"} }, "capabilit"},
		"cap drop missing":   {func(d *inspectDoc) { d.HostConfig.CapDrop = nil }, "capabilit"},
		"new privileges":     {func(d *inspectDoc) { d.HostConfig.SecurityOpt = nil }, "no-new-privileges"},
		"host pid":           {func(d *inspectDoc) { d.HostConfig.PidMode = "host" }, "namespace"},
		"devices":            {func(d *inspectDoc) { d.HostConfig.Devices = []any{map[string]any{"PathOnHost": "/dev/kvm"}} }, "device"},
		"writable base":      {func(d *inspectDoc) { d.Mounts[0].RW = true }, "mount"},
		"mount source drift": {func(d *inspectDoc) { d.Mounts[0].Source = "/etc" }, "mount"},
		"mount missing":      {func(d *inspectDoc) { d.Mounts = d.Mounts[:1] }, "mount"},
		"docker socket": {func(d *inspectDoc) {
			d.Mounts = append(d.Mounts, inspectMount{Type: "bind", Source: "/var/run/docker.sock", Destination: "/var/run/docker.sock", RW: true})
		}, "mount"},
		"image volume": {func(d *inspectDoc) {
			d.Mounts = append(d.Mounts, inspectMount{Type: "volume", Source: "/var/lib/docker/volumes/x/_data", Destination: "/data", RW: true})
		}, "mount"},
		"owner label": {func(d *inspectDoc) { d.Config.Labels[LabelOwner] = "someone-else" }, "label"},
		"wrong id":    {func(d *inspectDoc) { d.ID = strings.Repeat("d", 64) }, "id"},
		"entrypoint":  {func(d *inspectDoc) { d.Config.Entrypoint = []string{"/docker-entrypoint.sh"} }, "entrypoint"},
		"cmd":         {func(d *inspectDoc) { d.Config.Cmd = []string{"--evil"} }, "entrypoint"},
		"workdir":     {func(d *inspectDoc) { d.Config.WorkingDir = "/" }, "working dir"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newDockerFixture(t)
			d := f.goodInspect()
			tc.mutate(&d)
			f.setInspect(d)
			_, err := f.prepare()
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.want) {
				t.Fatalf("err=%v, want mention of %q", err, tc.want)
			}
			if f.countCalls("rm -f "+f.id) != 1 || f.countCalls("start") != 0 {
				t.Fatalf("refused container not removed exactly once / started: %v", f.calls())
			}
			var pe *PrepareError
			if !errors.As(err, &pe) || !pe.Evidence.Verified || pe.Evidence.Target != f.id {
				t.Fatalf("refusal lacks cleanup evidence: %#v", pe)
			}
			recs, _ := readLedger(f.spec.StateDir)
			if len(pendingContainers(recs)) != 0 {
				t.Fatalf("ledger pending after refusal: %+v", recs)
			}
		})
	}
}

func TestDockerTimeoutAndCancellation(t *testing.T) {
	for _, mode := range []string{"timeout", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			f := newDockerFixture(t)
			f.setAfter(137)
			f.write("start.sh", "sleep 30\n")
			f.spec.Timeout = 300 * time.Millisecond
			ctx := context.Background()
			if mode == "cancel" {
				f.spec.Timeout = time.Minute
				c, cancel := context.WithCancel(ctx)
				time.AfterFunc(300*time.Millisecond, cancel)
				ctx = c
			}
			p, err := f.prepare()
			if err != nil {
				t.Fatal(err)
			}
			defer p.Close(context.Background())
			begin := time.Now()
			res, err := p.Run(ctx, f.onStart)
			if time.Since(begin) > 5*time.Second {
				t.Fatalf("Run took %v", time.Since(begin))
			}
			if mode == "timeout" && (err != nil || !res.TimedOut) {
				t.Fatalf("res=%+v err=%v", res, err)
			}
			if f.onStartHit.Load() != 1 || res.Started.IsZero() {
				t.Fatalf("observed start not reported: onStart=%d res=%+v", f.onStartHit.Load(), res)
			}
			if mode == "cancel" && !errors.Is(err, context.Canceled) {
				t.Fatalf("err=%v", err)
			}
			if f.countCalls("kill "+f.id) != 1 {
				t.Fatalf("container not killed: %v", f.calls())
			}
		})
	}
}

func TestDockerTimeoutAnchorsAtStartFact(t *testing.T) {
	f := newDockerFixture(t)
	f.setAfter(137)
	f.write("start.sh", "sleep 30\n")
	f.spec.Timeout = 800 * time.Millisecond
	f.spec.KillGrace = 50 * time.Millisecond
	p, err := f.prepare()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close(context.Background())
	begin := time.Now()
	res, err := p.Run(context.Background(), func(observed time.Time) (time.Time, error) {
		time.Sleep(400 * time.Millisecond)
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
	if res.Started.IsZero() {
		t.Fatalf("observed container start not kept separately: %+v", res)
	}
	if f.countCalls("kill "+f.id) != 1 {
		t.Fatalf("container not killed: %v", f.calls())
	}
}

func TestDockerRunFailures(t *testing.T) {
	f := newDockerFixture(t) // no after-*.json: the container never reports a start
	p, err := f.prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Run(context.Background(), f.onStart); !errors.Is(err, ErrNotStarted) || f.onStartHit.Load() != 0 {
		t.Fatalf("unobservable start accepted or reported as started: %v (onStart=%d)", err, f.onStartHit.Load())
	}
	if err := p.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	g := newDockerFixture(t)
	g.setAfter(0)
	g.write("start.sh", "sleep 30\n")
	q, err := g.prepare()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Run(context.Background(), func(time.Time) (time.Time, error) { return time.Time{}, errors.New("ledger down") }); err == nil {
		t.Fatal("onStart failure ignored")
	}
	if g.countCalls("kill "+g.id) != 1 {
		t.Fatalf("container not killed after onStart failure: %v", g.calls())
	}
	q.Close(context.Background())
}

func TestDockerPlatformAndNamedNonRootUser(t *testing.T) {
	for _, u := range []string{"agent", "agent:agent", "1000"} {
		t.Run("user_"+u, func(t *testing.T) {
			f := newDockerFixture(t)
			f.spec.User = u
			f.spec.Platform = "linux/amd64"
			d := f.goodInspect()
			d.Platform = "linux/amd64"
			f.setInspect(d)
			p, err := f.prepare()
			if err != nil {
				t.Fatalf("expected named non-root user %q with platform accepted, got err=%v", u, err)
			}
			_ = p.Close(context.Background())
			create := f.calls()[0]
			if !strings.Contains(create+" ", "--user="+u+" ") || !strings.Contains(create+" ", "--platform=linux/amd64 ") {
				t.Fatalf("create args missing --user=%s or --platform=linux/amd64:\n%s", u, create)
			}
		})
	}

	t.Run("platform_inspect_drift_refused", func(t *testing.T) {
		for name, gotPlat := range map[string]string{"missing": "", "wrong_arch": "linux/arm64", "wrong_os": "windows"} {
			t.Run(name, func(t *testing.T) {
				f := newDockerFixture(t)
				f.spec.User = "agent"
				f.spec.Platform = "linux/amd64"
				d := f.goodInspect()
				d.Platform = gotPlat
				f.setInspect(d)
				if _, err := f.prepare(); err == nil || !strings.Contains(strings.ToLower(err.Error()), "platform") {
					t.Fatalf("expected platform inspect refusal for %q, got %v", gotPlat, err)
				}
				if f.countCalls("rm -f "+f.id) != 1 {
					t.Fatalf("refused container not removed: %v", f.calls())
				}
			})
		}
	})
}
