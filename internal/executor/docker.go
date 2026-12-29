package executor

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Docker runs a role in a container through the local docker CLI. Every
// create flag comes from the whitelist in createArgs; nothing from the Spec is
// passed through as a raw CLI flag. Images must be referenced by immutable
// local ID and are never pulled.
type Docker struct {
	// Bin is the docker CLI; Spec.DockerBin overrides it, default "docker".
	Bin string
}

var (
	imageIDRe    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	cidRe        = regexp.MustCompile(`^[0-9a-f]{64}$`)
	envKeyRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	userDigitsRe = regexp.MustCompile(`^[0-9]+$`)
	userNameRe   = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]{0,63}$`)
	platformRe   = regexp.MustCompile(`^[a-z0-9]+(/[a-z0-9._-]+)+$`)
	labelRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:@/-]{0,127}$`)
	nameRe       = regexp.MustCompile(`[^a-zA-Z0-9_.-]+`)
)

func checkNonRootToken(tok string) (isRoot, ok bool) {
	if tok == "" {
		return false, false
	}
	if userDigitsRe.MatchString(tok) {
		return strings.TrimLeft(tok, "0") == "", true
	}
	if userNameRe.MatchString(tok) {
		return strings.EqualFold(tok, "root"), true
	}
	return false, false
}

func validateContainerUser(user string) error {
	if user == "" || strings.Count(user, ":") > 1 {
		return fmt.Errorf("container user %q must be an explicit non-root user or uid[:gid]", user)
	}
	u, g, hasGroup := strings.Cut(user, ":")
	uRoot, uOK := checkNonRootToken(u)
	if !uOK {
		return fmt.Errorf("container user %q is invalid", user)
	}
	if uRoot {
		return fmt.Errorf("container user %q maps to root", user)
	}
	if hasGroup {
		gRoot, gOK := checkNonRootToken(g)
		if !gOK {
			return fmt.Errorf("container user %q has invalid group", user)
		}
		if gRoot {
			return fmt.Errorf("container user %q maps to root group", user)
		}
	}
	return nil
}

type inspectMount struct {
	Type        string
	Source      string
	Destination string
	RW          bool
}

// inspectDoc is the subset of `docker inspect` output that Prepare verifies.
type inspectDoc struct {
	ID                      string `json:"Id"`
	Name                    string
	Image                   string
	Platform                string
	ImageManifestDescriptor *struct {
		Platform *struct {
			OS           string `json:"os"`
			Architecture string `json:"architecture"`
			Variant      string `json:"variant"`
		} `json:"platform"`
	} `json:"ImageManifestDescriptor,omitempty"`
	State struct {
		Running               bool
		ExitCode              int
		StartedAt, FinishedAt string
	}
	Config struct {
		User            string
		Labels          map[string]string
		WorkingDir      string
		Entrypoint, Cmd []string
	}
	HostConfig struct {
		NetworkMode                           string
		Privileged                            bool
		NanoCpus, Memory, MemorySwap          int64
		PidsLimit                             *int64
		ReadonlyRootfs                        bool
		CapAdd, CapDrop, SecurityOpt          []string
		PidMode, IpcMode, UsernsMode, UTSMode string
		Devices                               []any
	}
	Mounts []inspectMount
}

// validateDockerSpec checks a Spec before any docker command runs and
// returns the effective user and resolved mounts.
func validateDockerSpec(s Spec) (string, []Mount, error) {
	user := s.User
	userErr := validateContainerUser(user)
	switch {
	case s.Backend != "docker":
		return "", nil, fmt.Errorf("docker backend cannot run %q spec", s.Backend)
	case !labelRe.MatchString(s.ID):
		return "", nil, fmt.Errorf("spec ID %q is not a safe label value", s.ID)
	case !labelRe.MatchString(s.Owner):
		return "", nil, fmt.Errorf("owner %q is not a safe label value", s.Owner)
	case s.StateDir == "" || !filepath.IsAbs(s.StateDir):
		return "", nil, errors.New("docker backend needs an absolute state dir for ownership records")
	case !imageIDRe.MatchString(s.ImageID):
		return "", nil, fmt.Errorf("image %q is not an immutable local image ID (sha256:<64 hex>)", s.ImageID)
	case s.Platform != "" && !platformRe.MatchString(s.Platform):
		return "", nil, fmt.Errorf("platform %q is not a valid os/arch specifier", s.Platform)
	case userErr != nil:
		return "", nil, userErr
	case !(s.CPUs > 0) || math.IsInf(s.CPUs, 0):
		return "", nil, errors.New("docker backend needs a positive CPU limit")
	case s.MemoryMiB <= 0:
		return "", nil, errors.New("docker backend needs a positive memory limit")
	case s.PIDs <= 0:
		return "", nil, errors.New("docker backend needs a positive pids limit")
	case s.Timeout <= 0:
		return "", nil, errors.New("docker backend needs a positive role timeout")
	case len(s.Argv) == 0 || s.Argv[0] == "":
		return "", nil, errors.New("empty argv")
	case s.WorkDir != "" && (!filepath.IsAbs(s.WorkDir) || filepath.Clean(s.WorkDir) != s.WorkDir || s.WorkDir == "/" || badChars(s.WorkDir)):
		return "", nil, fmt.Errorf("work dir %q must be a clean non-root absolute container path", s.WorkDir)
	}
	for _, kv := range s.Env {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || !envKeyRe.MatchString(k) || strings.ContainsAny(v, "\n\r\x00") {
			return "", nil, fmt.Errorf("invalid environment entry for key %q", k)
		}
	}
	// The state dir (and the ownership ledger inside it) is always protected,
	// whatever the caller's policy says.
	if err := refuseRedacted(s.Env); err != nil {
		return "", nil, err
	}
	policy := s.Policy
	policy.Protected = append(slices.Clone(policy.Protected), s.StateDir)
	policy.Hidden = append(slices.Clone(policy.Hidden), filepath.Join(s.StateDir, "executor"))
	mounts, err := ValidateMounts(s.Mounts, policy)
	return user, mounts, err
}

// createArgs is the complete whitelist of docker create flags.
func createArgs(s Spec, name, user string, mounts []Mount) []string {
	args := []string{"create", "--name=" + name, "--pull=never", "--network=none", "--user=" + user,
		"--cpus=" + strconv.FormatFloat(s.CPUs, 'f', -1, 64),
		fmt.Sprintf("--memory=%dm", s.MemoryMiB), fmt.Sprintf("--memory-swap=%dm", s.MemoryMiB),
		fmt.Sprintf("--pids-limit=%d", s.PIDs), "--read-only", fmt.Sprintf("--tmpfs=/tmp:rw,nosuid,nodev,mode=1777,size=%dm", s.MemoryMiB),
		"--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--label=" + LabelOwner + "=" + s.Owner, "--label=" + LabelRun + "=" + s.ID,
		"--label=" + LabelState + "=" + StateLabel(s.StateDir)}
	if s.Platform != "" {
		args = append(args, "--platform="+s.Platform)
	}
	if s.Stdin != nil {
		args = append(args, "--interactive")
	}
	if s.WorkDir != "" {
		args = append(args, "--workdir="+s.WorkDir)
	}
	if len(s.Env) > 0 {
		// Values travel through an inherited pipe, never argv or the CLI's
		// own environment (which must not be able to redirect the daemon).
		args = append(args, "--env-file=/dev/fd/3")
	}
	args = append(args, "--entrypoint="+s.Argv[0])
	for _, m := range mounts {
		a := "--mount=type=bind,source=" + m.Source + ",target=" + m.Target
		if m.ReadOnly {
			a += ",readonly"
		}
		args = append(args, a)
	}
	args = append(args, s.ImageID)
	return append(args, s.Argv[1:]...)
}

// runDocker runs the docker CLI with the host environment. When env is
// non-empty it is offered as an env-file on fd 3.
func runDocker(ctx context.Context, bin string, env []string, args ...string) (string, string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = 5 * time.Second
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if len(env) > 0 {
		r, w, err := os.Pipe()
		if err != nil {
			return "", "", err
		}
		defer r.Close()
		cmd.ExtraFiles = []*os.File{r}
		go func() {
			w.WriteString(strings.Join(env, "\n") + "\n")
			w.Close()
		}()
	}
	err := cmd.Run()
	return out.String(), strings.TrimSpace(errb.String()), err
}

func inspectContainer(ctx context.Context, bin, ref string) (inspectDoc, bool, error) {
	stdout, stderr, err := runDocker(ctx, bin, nil, "inspect", "--type", "container", ref)
	if err != nil {
		if strings.Contains(stderr, "No such") {
			return inspectDoc{}, false, nil
		}
		return inspectDoc{}, false, fmt.Errorf("executor: docker inspect %s: %v: %s", ref, err, stderr)
	}
	var docs []inspectDoc
	if err := json.Unmarshal([]byte(stdout), &docs); err != nil {
		return inspectDoc{}, false, fmt.Errorf("executor: docker inspect %s: %w", ref, err)
	}
	if len(docs) == 0 {
		return inspectDoc{}, false, nil
	}
	if len(docs) != 1 {
		return inspectDoc{}, false, fmt.Errorf("executor: docker inspect %s returned %d objects", ref, len(docs))
	}
	return docs[0], true, nil
}

func randomSuffix() string {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

func notHost(mode string) bool { return mode != "host" }

func verifyInspectPlatform(d inspectDoc, want string) error {
	if want == "" {
		return nil
	}
	if d.Platform == "" {
		return fmt.Errorf("container platform %q differs from approved %q", d.Platform, want)
	}
	if strings.Contains(d.Platform, "/") {
		if d.Platform != want {
			return fmt.Errorf("container platform %q differs from approved %q", d.Platform, want)
		}
		return nil
	}
	wantOS, _, _ := strings.Cut(want, "/")
	if d.Platform != wantOS {
		return fmt.Errorf("container platform %q differs from approved %q", d.Platform, want)
	}
	if d.ImageManifestDescriptor != nil && d.ImageManifestDescriptor.Platform != nil {
		mp := d.ImageManifestDescriptor.Platform
		got := mp.OS + "/" + mp.Architecture
		if mp.Variant != "" {
			got += "/" + mp.Variant
		}
		if got != want {
			return fmt.Errorf("container manifest platform %q differs from approved %q", got, want)
		}
	}
	return nil
}

// verifyInspect compares the created container with what was approved.
func verifyInspect(d inspectDoc, id string, s Spec, user string, mounts []Mount) error {
	if err := verifyInspectPlatform(d, s.Platform); err != nil {
		return err
	}
	h := d.HostConfig
	want := map[string]string{LabelOwner: s.Owner, LabelRun: s.ID, LabelState: StateLabel(s.StateDir)}
	switch {
	case d.ID != id:
		return fmt.Errorf("inspected container id %q differs from created %q", d.ID, id)
	case d.Image != s.ImageID:
		return fmt.Errorf("container image %q differs from approved image %q", d.Image, s.ImageID)
	case h.NetworkMode != "none":
		return fmt.Errorf("container network %q is not none", h.NetworkMode)
	case d.Config.User != user:
		return fmt.Errorf("container user %q differs from approved user %q", d.Config.User, user)
	case h.Privileged:
		return errors.New("container is privileged")
	case h.NanoCpus != int64(math.Round(s.CPUs*1e9)):
		return fmt.Errorf("container cpu limit %d differs from approved %v", h.NanoCpus, s.CPUs)
	case h.Memory != s.MemoryMiB<<20 || h.MemorySwap != h.Memory:
		return fmt.Errorf("container memory limit %d/%d differs from approved %d MiB", h.Memory, h.MemorySwap, s.MemoryMiB)
	case h.PidsLimit == nil || *h.PidsLimit != s.PIDs:
		return fmt.Errorf("container pids limit differs from approved %d", s.PIDs)
	case !h.ReadonlyRootfs:
		return errors.New("container root filesystem is not read-only")
	case len(h.CapAdd) != 0 || !slices.Contains(h.CapDrop, "ALL"):
		return fmt.Errorf("container capabilities add=%v drop=%v are not drop-all", h.CapAdd, h.CapDrop)
	case !slices.ContainsFunc(h.SecurityOpt, func(o string) bool { return o == "no-new-privileges" || o == "no-new-privileges:true" }):
		return errors.New("container lacks no-new-privileges")
	case !notHost(h.PidMode) || !notHost(h.IpcMode) || !notHost(h.UsernsMode) || !notHost(h.UTSMode):
		return errors.New("container shares a host namespace")
	case len(h.Devices) != 0:
		return errors.New("container has host devices")
	case !slices.Equal(d.Config.Entrypoint, s.Argv[:1]) || !slices.Equal(d.Config.Cmd, s.Argv[1:]) && len(d.Config.Cmd)+len(s.Argv[1:]) > 0:
		return fmt.Errorf("container entrypoint %q %q differs from approved argv", d.Config.Entrypoint, d.Config.Cmd)
	case s.WorkDir != "" && d.Config.WorkingDir != s.WorkDir:
		return fmt.Errorf("container working dir %q differs from approved %q", d.Config.WorkingDir, s.WorkDir)
	}
	for k, v := range want {
		if d.Config.Labels[k] != v {
			return fmt.Errorf("container label %s=%q differs from %q", k, d.Config.Labels[k], v)
		}
	}
	if len(d.Mounts) != len(mounts) {
		return fmt.Errorf("container has %d mounts, approved %d", len(d.Mounts), len(mounts))
	}
	for _, m := range mounts {
		if now, err := filepath.EvalSymlinks(m.Source); err != nil || now != m.Source {
			return fmt.Errorf("mount source %s changed after validation", m.Source)
		}
		ok := slices.ContainsFunc(d.Mounts, func(im inspectMount) bool {
			return im.Type == "bind" && im.Source == m.Source && im.Destination == m.Target && im.RW == !m.ReadOnly
		})
		if !ok {
			return fmt.Errorf("container mount %s -> %s (read-only=%v) not found as approved", m.Source, m.Target, m.ReadOnly)
		}
	}
	return nil
}

func (d Docker) Prepare(ctx context.Context, s Spec) (Prepared, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	user, mounts, err := validateDockerSpec(s)
	if err != nil {
		return nil, fmt.Errorf("executor: %w", err)
	}
	bin := s.DockerBin
	if bin == "" {
		bin = d.Bin
	}
	if bin == "" {
		bin = "docker"
	}
	if bin, err = exec.LookPath(bin); err != nil {
		return nil, fmt.Errorf("executor: docker CLI: %w", err)
	}
	name := "hb-" + strings.Trim(nameRe.ReplaceAllString(s.ID, "-"), "-.") + "-" + randomSuffix()
	p := &dockerPrepared{spec: s, bin: bin, name: name, stop: make(chan struct{}), done: make(chan struct{})}
	p.ev.ev = CleanupEvidence{ID: s.ID, Backend: "docker", Target: name}
	rec := containerRecord{Name: name, Owner: s.Owner, Run: s.ID}
	rec.Event = "intent"
	if err := appendRecord(s.StateDir, rec); err != nil {
		return nil, fmt.Errorf("executor: record container intent: %w", err)
	}
	stdout, stderr, err := runDocker(ctx, bin, s.Env, createArgs(s, name, user, mounts)...)
	lines := strings.Fields(stdout)
	if err == nil && (len(lines) == 0 || !cidRe.MatchString(lines[len(lines)-1])) {
		err = fmt.Errorf("unexpected container id %q", stdout)
	}
	if err != nil {
		p.id = name // remove by name in case create got far enough to register it
		return nil, p.fail(ctx, fmt.Errorf("executor: docker create: %v: %s", err, stderr))
	}
	p.id = lines[len(lines)-1]
	p.ev.ev.Target = p.id
	rec.Event, rec.ID = "created", p.id
	if err := appendRecord(s.StateDir, rec); err != nil {
		return nil, p.fail(ctx, fmt.Errorf("executor: record container: %w", err))
	}
	doc, found, err := inspectContainer(ctx, bin, p.id)
	if err == nil && !found {
		err = errors.New("created container is missing")
	}
	if err == nil {
		err = verifyInspect(doc, p.id, s, user, mounts)
	}
	if err != nil {
		return nil, p.fail(ctx, fmt.Errorf("executor: container refused: %w", err))
	}
	return p, nil
}

type dockerPrepared struct {
	spec      Spec
	bin, name string
	id        string // container ID (or name if create did not return one)

	mu      sync.Mutex
	started bool
	closed  bool
	stop    chan struct{}
	done    chan struct{}

	closeOnce sync.Once
	closeErr  error
	ev        evidence
}

func (p *dockerPrepared) Evidence() CleanupEvidence { return p.ev.snapshot() }

func zeroTime(s string) bool { return s == "" || strings.HasPrefix(s, "0001-01-01") }

// kill stops the container (SIGKILL) using a cleanup context.
func (p *dockerPrepared) kill(ctx context.Context, why string) {
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	_, stderr, err := runDocker(cctx, p.bin, nil, "kill", p.id)
	p.ev.action("docker kill %s (%s)", p.id, why)
	if err != nil && !strings.Contains(stderr, "not running") && !strings.Contains(stderr, "No such") {
		p.ev.fail(fmt.Errorf("docker kill %s: %v: %s", p.id, err, stderr))
	}
}

func (p *dockerPrepared) Run(ctx context.Context, onStart func(time.Time) (time.Time, error)) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return Result{}, ErrClosed
	}
	if p.started {
		p.mu.Unlock()
		return Result{}, ErrAlreadyRun
	}
	p.started = true
	p.mu.Unlock()
	defer close(p.done)
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if p.isStopped() { // Close raced with Run before the role started
		return Result{}, ErrClosed
	}
	args := []string{"start", "-a"}
	if p.spec.Stdin != nil {
		args = append(args, "-i")
	}
	cmd := exec.Command(p.bin, append(args, p.id)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = p.spec.Stdin, p.spec.Stdout, p.spec.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
	startCh, cliDone := make(chan error, 1), make(chan struct{})
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if err := cmd.Start(); err != nil {
			startCh <- err
			return
		}
		startCh <- nil
		cmd.Wait()
		close(cliDone)
	}()
	spawned := time.Now()
	if err := <-startCh; err != nil {
		return Result{}, fmt.Errorf("executor: docker start: %w", err)
	}
	var res Result
	cli := cmd.Process.Pid
	stopAll := func(why string) {
		p.kill(ctx, why)
		terminateGroup(cli, killGrace(p.spec), cliDone) // the attached CLI follows the container
	}
	// The role has started only once the daemon reports the entrypoint
	// running; onStart is not fired for a container that never starts.
	started, cause, proven := p.awaitStart(ctx, spawned, cliDone)
	if cause != nil {
		stopAll("start not confirmed: " + cause.Error())
		signalGroup(cli, syscall.SIGKILL)
		res.Ended = time.Now()
		if proven {
			return res, cause
		}
		// The daemon may have started the entry while it was being stopped;
		// a start that is seen is always reported.
		if at, ok := p.startedAt(ctx, spawned); ok {
			res.Started = at
			if onStart != nil {
				_, sErr := onStart(at)
				cause = errors.Join(cause, sErr)
			}
			return res, cause
		}
		return res, errors.Join(ErrStartUnconfirmed, cause)
	}
	res.Started = started
	timeoutStart := started
	var runErr error
	if onStart != nil {
		auth, err := onStart(res.Started)
		if err != nil {
			stopAll("start callback failed")
			res.Ended = time.Now()
			return res, fmt.Errorf("executor: start callback: %w", err)
		}
		timeoutStart = effectiveStart(res.Started, auth)
	}
	t := time.NewTimer(p.spec.Timeout - time.Since(timeoutStart)) // measured from the confirmed StartFact start
	defer t.Stop()
	select {
	case <-cliDone:
	case <-t.C:
		res.TimedOut = true
		stopAll("timeout after " + p.spec.Timeout.String())
	case <-ctx.Done():
		runErr = ctx.Err()
		res.TimedOut = errors.Is(runErr, context.DeadlineExceeded)
		stopAll("context " + runErr.Error())
	case <-p.stop:
		runErr = ErrClosed
		stopAll("closed while running")
	}
	signalGroup(cli, syscall.SIGKILL)
	res.Ended = time.Now()
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	doc, found, err := inspectContainer(cctx, p.bin, p.id)
	if err == nil && !found {
		err = errors.New("container vanished before its exit was observed")
	}
	if err == nil && doc.State.Running {
		p.kill(ctx, "still running after attach ended")
		if doc, found, err = inspectContainer(cctx, p.bin, p.id); err == nil && (!found || doc.State.Running) {
			err = errors.New("container still running after kill")
		}
	}
	if err == nil && zeroTime(doc.State.StartedAt) {
		err = errors.New("container never reported a start")
	}
	if err != nil {
		return res, errors.Join(runErr, fmt.Errorf("executor: %w", err))
	}
	res.ExitCode = doc.State.ExitCode
	return res, runErr
}

func (p *dockerPrepared) Close(ctx context.Context) error {
	p.closeOnce.Do(func() {
		cctx, cancel := cleanupContext(ctx)
		defer cancel()
		p.mu.Lock()
		p.closed = true
		started := p.started
		p.mu.Unlock()
		close(p.stop)
		if started {
			select {
			case <-p.done:
			case <-cctx.Done():
				p.ev.fail(fmt.Errorf("run did not stop: %w", cctx.Err()))
			}
		}
		p.ev.action("docker rm -f %s", p.id)
		if err := removeContainer(cctx, p.bin, p.id); err != nil {
			p.closeErr = err
			p.ev.fail(err)
			p.ev.verified(false)
			return
		}
		rec := containerRecord{Event: "removed", Name: p.name, Owner: p.spec.Owner, Run: p.spec.ID}
		if cidRe.MatchString(p.id) {
			rec.ID = p.id
		}
		if err := appendRecord(p.spec.StateDir, rec); err != nil {
			p.closeErr = fmt.Errorf("executor: record removal: %w", err)
			p.ev.fail(p.closeErr)
		}
		p.ev.action("verified container %s is gone", p.id)
		p.ev.verified(p.closeErr == nil)
	})
	return p.closeErr
}

func (p *dockerPrepared) isStopped() bool {
	select {
	case <-p.stop:
		return true
	default:
		return false
	}
}

// startTime converts the daemon's State.StartedAt into the role start time,
// clamped to [spawned, now] since the entry cannot start before `docker
// start` ran. ok is false when no start has been recorded.
func startTime(doc inspectDoc, spawned time.Time) (time.Time, bool) {
	if zeroTime(doc.State.StartedAt) {
		return time.Time{}, false
	}
	now := time.Now()
	at, err := time.Parse(time.RFC3339Nano, doc.State.StartedAt)
	if err != nil || at.After(now) {
		at = now
	}
	if at.Before(spawned) {
		at = spawned
	}
	return at, true
}

// startedAt inspects once (on a cleanup context) for a recorded start.
func (p *dockerPrepared) startedAt(ctx context.Context, spawned time.Time) (time.Time, bool) {
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	doc, found, err := inspectContainer(cctx, p.bin, p.id)
	if err != nil || !found {
		return time.Time{}, false
	}
	return startTime(doc, spawned)
}

// awaitStart polls the daemon until it reports State.StartedAt. On failure
// it returns the cause and whether "not started" is proven: only when the
// `docker start` CLI has returned (so no start request is in flight) and the
// container still has no start time.
func (p *dockerPrepared) awaitStart(ctx context.Context, spawned time.Time, cliDone <-chan struct{}) (time.Time, error, bool) {
	cctx, cancel := cleanupContext(ctx)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	exited := false
	for {
		doc, found, err := inspectContainer(cctx, p.bin, p.id)
		if err != nil {
			return time.Time{}, err, false
		}
		if !found {
			return time.Time{}, errors.New("executor: container vanished before its start was observed"), false
		}
		if at, ok := startTime(doc, spawned); ok {
			return at, nil, false
		}
		if exited {
			return time.Time{}, fmt.Errorf("%w: docker start returned without starting the container", ErrNotStarted), true
		}
		select {
		case <-cliDone:
			exited = true // inspect once more: a fast entry may already be done
		case <-ctx.Done():
			return time.Time{}, ctx.Err(), false
		case <-p.stop:
			return time.Time{}, ErrClosed, false
		case <-tick.C:
		}
	}
}

// fail releases a partially prepared container and returns a PrepareError
// carrying the cleanup evidence.
func (p *dockerPrepared) fail(ctx context.Context, err error) error {
	cerr := p.Close(ctx)
	return &PrepareError{Err: errors.Join(err, cerr), Evidence: p.Evidence()}
}
