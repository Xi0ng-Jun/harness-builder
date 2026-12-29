package benchmark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"harness-builder/internal/executor"
)

// DockerVerifierOptions configures a canonical Docker-backed verifier Runner.
type DockerVerifierOptions struct {
	Profile   ExecutionProfile
	Role      *RuntimeRoleConfig
	StateDir  string
	Owner     string
	DockerBin string
}

// DockerVerifierRunner executes adapter score and oracle commands inside an
// isolated --network=none, read-only rootfs Docker container pinned by ImageID.
type DockerVerifierRunner struct {
	dockerBin string
	profile   ExecutionProfile
	stateDir  string
	ownsState bool
	owner     string
	mu        sync.Mutex
	seq       int64
}

// NewVerifierRunner constructs either a NativeRunner (for trusted-native or
// official-runner) or a DockerVerifierRunner (for docker), with an idempotent
// cleanup callback.
func NewVerifierRunner(backend string, opts DockerVerifierOptions) (Runner, func(), error) {
	switch backend {
	case "", "native", BackendTrustedNative, BackendOfficialRunner:
		return NativeRunner{}, func() {}, nil
	case BackendDocker:
		dr, err := NewDockerVerifierRunner(opts)
		if err != nil {
			return nil, nil, err
		}
		return dr, func() { _ = dr.Close() }, nil
	default:
		return nil, nil, fmt.Errorf("RUNTIME_CONFIG: unsupported verifier backend %q", backend)
	}
}

// NewDockerVerifierRunner validates the immutable verifier ExecutionProfile
// (refusing mutable tags with IMAGE_UNLOCKED) and locates the local docker CLI.
func NewDockerVerifierRunner(opts DockerVerifierOptions) (*DockerVerifierRunner, error) {
	prof := opts.Profile
	if prof.Backend == "" && prof.ImageID == "" && prof.ImageRef == "" && opts.Role != nil {
		var err error
		prof, err = ResolveRoleBaseExecutionProfile("verifier", opts.Role, "/hb/adapter")
		if err != nil {
			return nil, err
		}
	}
	if prof.Role == "" {
		prof.Role = "verifier"
	}
	prof.Backend = BackendDocker
	if err := ValidateLockedImageID(prof.ImageID, prof.ImageRef, "verifier"); err != nil {
		return nil, err
	}
	if prof.WorkDir == "" {
		prof.WorkDir = "/hb/adapter"
	}
	if prof.User == "" {
		prof.User = "1000:1000"
	}
	if err := ValidateContainerWorkDir(prof.WorkDir); err != nil {
		return nil, err
	}
	if err := ValidateContainerUser(prof.User); err != nil {
		return nil, err
	}
	if err := ValidatePlatform(prof.Platform); err != nil {
		return nil, err
	}
	if err := ValidateEnvironmentVars(prof.Env); err != nil {
		return nil, err
	}
	if opts.Role != nil {
		if prof.CPUs <= 0 && opts.Role.CPUs > 0 {
			prof.CPUs = opts.Role.CPUs
		}
		if prof.MemoryMiB <= 0 && opts.Role.MemoryMiB > 0 {
			prof.MemoryMiB = opts.Role.MemoryMiB
		}
		if prof.PIDs <= 0 && opts.Role.PIDs > 0 {
			prof.PIDs = opts.Role.PIDs
		}
	}

	binName := opts.DockerBin
	if binName == "" {
		binName = "docker"
	}
	dockerBin, err := exec.LookPath(binName)
	if err != nil {
		return nil, fmt.Errorf("DOCKER_UNAVAILABLE: verifier requires docker backend, but docker CLI was not found on PATH: %w", err)
	}

	stateDir := opts.StateDir
	ownsState := false
	if stateDir == "" {
		stateDir, err = os.MkdirTemp("", "hb-verifier-docker-")
		if err != nil {
			return nil, err
		}
		if err := os.Chmod(stateDir, 0o700); err != nil {
			os.RemoveAll(stateDir)
			return nil, err
		}
		ownsState = true
	}
	owner := opts.Owner
	if owner == "" {
		owner = "hb-verifier"
	}
	return &DockerVerifierRunner{
		dockerBin: dockerBin,
		profile:   prof,
		stateDir:  stateDir,
		ownsState: ownsState,
		owner:     owner,
	}, nil
}

// Profile returns a copy of the resolved verifier ExecutionProfile.
func (d *DockerVerifierRunner) Profile() ExecutionProfile {
	out := d.profile
	out.Entrypoint = slices.Clone(d.profile.Entrypoint)
	if len(d.profile.Env) > 0 {
		out.Env = maps.Clone(d.profile.Env)
	}
	if len(d.profile.Mounts) > 0 {
		out.Mounts = slices.Clone(d.profile.Mounts)
	}
	return out
}

// Close removes any runner-owned temporary state directory.
func (d *DockerVerifierRunner) Close() error {
	if d != nil && d.ownsState && d.stateDir != "" {
		return os.RemoveAll(d.stateDir)
	}
	return nil
}

// Call executes commands.score or commands.oracle inside an isolated Docker container.
func (d *DockerVerifierRunner) Call(ctx context.Context, m *Manifest, op string, req map[string]any, opts CallOptions) (*CallResult, error) {
	var argv []string
	switch op {
	case "score":
		argv = m.Commands.Score
	case "oracle":
		argv = m.Commands.Oracle
	default:
		return nil, fmt.Errorf("docker verifier does not support op %q", op)
	}
	if len(argv) == 0 {
		return nil, &InfraError{Op: op, Code: "MISSING_COMMAND", Detail: "not declared", ExitCode: -1}
	}

	d.mu.Lock()
	d.seq++
	runID := fmt.Sprintf("verifier-%d", d.seq)
	d.mu.Unlock()

	baseHost, _ := req["base"].(string)
	subHost, _ := req["submission"].(string)
	privHost, _ := req["private"].(string)
	outHost, _ := req["output"].(string)

	privInfo, err := os.Stat(privHost)
	if err != nil {
		return nil, &InfraError{Op: op, Code: "INPUT", Detail: "private path missing", ExitCode: -1, Err: err}
	}
	privMountSrc := privHost
	privContainerPath := "/hb/private"
	if !privInfo.IsDir() {
		stagePriv, err := os.MkdirTemp(d.stateDir, "priv-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(stagePriv)
		if err := os.Chmod(stagePriv, 0o700); err != nil {
			return nil, err
		}
		baseName := filepath.Base(privHost)
		if err := copyPrivateFile(privHost, filepath.Join(stagePriv, baseName)); err != nil {
			return nil, err
		}
		privMountSrc = stagePriv
		privContainerPath = "/hb/private/" + baseName
	}

	cReq := map[string]any{
		"schema":     1,
		"op":         op,
		"task_id":    req["task_id"],
		"base":       "/hb/base",
		"submission": "/hb/submission",
		"private":    privContainerPath,
		"output":     "/hb/output",
		"empty":      req["empty"],
	}
	reqBytes, err := json.Marshal(cReq)
	if err != nil {
		return nil, err
	}

	cpus := d.profile.CPUs
	if cpus <= 0 {
		cpus = 1
	}
	mem := d.profile.MemoryMiB
	if mem <= 0 {
		mem = 1024
	}
	pids := d.profile.PIDs
	if pids <= 0 {
		pids = 128
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultCallTimeout
	}
	maxOut := int(opts.MaxStdout)
	if maxOut <= 0 {
		maxOut = 1 << 20
	}
	maxErr := int(opts.MaxStderr)
	if maxErr <= 0 {
		maxErr = 64 << 10
	}

	containerArgv := append([]string{"/hb/adapter/" + filepath.Clean(argv[0])}, argv[1:]...)
	if op == "score" && len(d.profile.Entrypoint) > 0 {
		ep0 := d.profile.Entrypoint[0]
		if !filepath.IsAbs(ep0) && localPath(filepath.Clean(ep0)) {
			ep0 = "/hb/adapter/" + filepath.Clean(ep0)
		}
		containerArgv = append([]string{ep0}, d.profile.Entrypoint[1:]...)
	}

	envMap := map[string]string{
		"PATH":       "/usr/local/bin:/usr/bin:/bin",
		"LANG":       "C.UTF-8",
		"LC_ALL":     "C.UTF-8",
		"HOME":       "/tmp",
		"TMPDIR":     "/tmp",
		"HB_ADAPTER": "/hb/adapter",
		"HB_OP":      op,
	}
	for k, v := range d.profile.Env {
		envMap[k] = v
	}
	for k, v := range opts.Env {
		if credentialPattern.MatchString(k) || !envNamePattern.MatchString(k) || strings.ContainsAny(v, "\n\r\x00") {
			return nil, fmt.Errorf("ADAPTER_ENV: refusing credential-like or malformed variable %q", k)
		}
		envMap[k] = v
	}
	envList := make([]string, 0, len(envMap))
	for _, k := range slices.Sorted(maps.Keys(envMap)) {
		envList = append(envList, k+"="+envMap[k])
	}

	mounts := []executor.Mount{
		{Source: m.Root, Target: "/hb/adapter", ReadOnly: true},
		{Source: baseHost, Target: "/hb/base", ReadOnly: true},
		{Source: subHost, Target: "/hb/submission", ReadOnly: true},
		{Source: privMountSrc, Target: "/hb/private", ReadOnly: true},
		{Source: outHost, Target: "/hb/output", ReadOnly: false},
	}
	for _, em := range d.profile.Mounts {
		if em.Source != "" {
			mounts = append(mounts, executor.Mount{Source: em.Source, Target: em.Target, ReadOnly: em.ReadOnly})
		}
	}

	stdoutBuf := &boundedBuffer{max: maxOut}
	stderrBuf := &tailBuffer{max: maxErr}
	spec := executor.Spec{
		ID:        runID,
		Role:      "verifier",
		Backend:   BackendDocker,
		ImageID:   d.profile.ImageID,
		Platform:  d.profile.Platform,
		WorkDir:   d.profile.WorkDir,
		User:      d.profile.User,
		Argv:      containerArgv,
		Env:       envList,
		Mounts:    mounts,
		CPUs:      cpus,
		MemoryMiB: mem,
		PIDs:      pids,
		Timeout:   timeout,
		Stdin:     bytes.NewReader(reqBytes),
		Stdout:    stdoutBuf,
		Stderr:    stderrBuf,
		StateDir:  d.stateDir,
		Owner:     d.owner,
		DockerBin: d.dockerBin,
		Policy: executor.MountPolicy{
			WritableRoots: []string{filepath.Dir(outHost)},
		},
	}

	prep, err := (executor.Docker{Bin: d.dockerBin}).Prepare(ctx, spec)
	if err != nil {
		return nil, &InfraError{Op: op, Code: "DOCKER_PREPARE", Detail: "docker prepare failed", ExitCode: -1, Stderr: stderrBuf.String(), Err: err}
	}
	defer prep.Close(ctx)

	res, err := prep.Run(ctx, nil)
	if err != nil {
		return nil, &InfraError{Op: op, Code: "DOCKER_RUN", Detail: "docker run failed", ExitCode: -1, Stderr: stderrBuf.String(), Err: err}
	}
	if res.TimedOut {
		return nil, &InfraError{Op: op, Code: "TIMEOUT", Detail: "docker verifier timed out", ExitCode: res.ExitCode, TimedOut: true, Stderr: stderrBuf.String()}
	}
	if stdoutBuf.overflow {
		return nil, &InfraError{Op: op, Code: "STDOUT", Detail: fmt.Sprintf("response exceeds %d bytes", maxOut), ExitCode: res.ExitCode, Stderr: stderrBuf.String()}
	}
	if res.ExitCode != 0 {
		return nil, &InfraError{Op: op, Code: "EXIT", Detail: fmt.Sprintf("exited with %d", res.ExitCode), ExitCode: res.ExitCode, Stderr: stderrBuf.String()}
	}
	outObj, err := decodeResponse(stdoutBuf.buf.Bytes())
	if err == nil {
		err = m.validateResponse(op, outObj)
	}
	if err != nil {
		return nil, &InfraError{Op: op, Code: "PROTOCOL", Detail: "invalid response", ExitCode: res.ExitCode, Stderr: stderrBuf.String(), Err: err}
	}
	return &CallResult{
		Op:       op,
		Output:   outObj,
		Stdout:   stdoutBuf.buf.Bytes(),
		Stderr:   stderrBuf.String(),
		ExitCode: res.ExitCode,
		Started:  res.Started,
		Ended:    res.Ended,
	}, nil
}

type boundedBuffer struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if b.overflow {
		return n, nil
	}
	rem := b.max - b.buf.Len()
	if n > rem {
		if rem > 0 {
			_, _ = b.buf.Write(p[:rem])
		}
		b.overflow = true
		return n, nil
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

type tailBuffer struct {
	keep []byte
	max  int
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.keep = append(t.keep, p...)
	if over := len(t.keep) - t.max; over > 0 {
		t.keep = append(t.keep[:0], t.keep[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	return strings.ToValidUTF8(string(t.keep), "\uFFFD")
}

func copyPrivateFile(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("COPY_REFUSED: %s is not a regular file", src)
	}
	mode := os.FileMode(0o600)
	if info.Mode().Perm()&0o111 != 0 {
		mode = 0o700
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err = io.Copy(out, in); err == nil {
		err = out.Chmod(mode)
	}
	return errors.Join(err, out.Close())
}
