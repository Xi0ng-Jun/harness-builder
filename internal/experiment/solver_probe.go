package experiment

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/executor"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
)

// ProbeDockerSolver exercises the container wrapper, not the agent or grader.
// Only synthetic inputs and a local, non-forwarding socket are used.
func ProbeDockerSolver(ctx context.Context, p *project.Project, product string) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	r := &Runtime{Session: &Session{Plan: &plan.Plan{Project: p, Executable: exe}}}
	solver, err := r.resolveBenchmarkSolverSpec(product, "")
	if err != nil {
		return 0, err
	}
	solver.startupProbe = true
	solver.RuntimeDir, solver.ConfigPath = "", ""
	seen := map[string]bool{}
	var failures []error
	for _, task := range p.Pack.Tasks() {
		if seen[task.Environment] {
			continue
		}
		seen[task.Environment] = true
		profile, err := r.Plan.ResolveTaskExecution(task.ID, product, "solver")
		if err != nil {
			return 0, err
		}
		if profile.Backend != benchmark.BackendDocker {
			return 0, errors.New("probe requires Docker solver profiles")
		}
		if err := r.probeDockerProfile(ctx, solver, profile); err != nil {
			failures = append(failures, fmt.Errorf("environment=%q image=%s user=%s workdir=%q: %w", task.Environment, profile.ImageID, profile.User, profile.WorkDir, err))
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
	}
	if len(seen) == 0 {
		return 0, errors.New("no solver environments")
	}
	return len(seen), errors.Join(failures...)
}

func (r *Runtime) probeDockerProfile(ctx context.Context, solver *benchmarkSolverSpec, profile benchmark.ExecutionProfile) (err error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "hbp-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	r.State = dir
	path := func(name string) string { return filepath.Join(dir, name) }
	for _, name := range []string{"l", "work", "out/logs", "public", "scratch/home", "scratch/tmp", "harness"} {
		if err := os.MkdirAll(path(name), 0700); err != nil {
			return err
		}
	}
	if err := os.WriteFile(path("public/instruction.md"), []byte("probe\n"), 0600); err != nil {
		return err
	}
	if _, err := stageHostBin(r.Plan.Executable, path(".bin-ro"), true, false); err != nil {
		return err
	}
	sock := path("l/model.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	var reached atomic.Bool
	srv := &http.Server{ReadHeaderTimeout: 3 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet || req.URL.Path != "/probe" {
			w.WriteHeader(404)
			return
		}
		reached.Store(true)
		w.WriteHeader(http.StatusNoContent)
	})}
	go srv.Serve(ln)
	defer srv.Close()
	vars := map[string]string{"HB_HARNESS": path("harness"), "HB_NO_MODEL": "1"}
	var stderr probeStderr
	spec, marker, err := r.buildSolverExecSpec(ctx, r.Plan.Project.Pack, profile, solver, dir, "startup-probe", vars, sock, path("l"), path("work"), path("out/logs"), path("public"), path("scratch"), path(".bin-ro"), strings.NewReader("probe\n"), io.Discard, &stderr, 15*time.Second)
	if err != nil {
		return err
	}
	prep, err := (executor.Docker{}).Prepare(ctx, spec)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, prep.Close(ctx)) }()
	result, err := prep.Run(ctx, nil)
	if err != nil {
		return err
	}
	if result.TimedOut {
		return errors.New("solver entrypoint timed out; check argument forwarding")
	}
	info, err := os.Lstat(marker)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
		if strings.Contains(strings.ToLower(string(stderr)), "permission denied") {
			return errors.New("permission denied before bridge marker; check entrypoint read/execute bits and private bind ownership")
		}
		return fmt.Errorf("no bridge marker (exit %d); check entrypoint argument forwarding and bind ownership", result.ExitCode)
	}
	if _, state := ClassifyStartMarkerFile(marker); state != StartAgentStarted {
		return fmt.Errorf("bridge start: %s", state)
	}
	if result.ExitCode != 0 || !reached.Load() {
		return fmt.Errorf("child probe failed (exit %d); check non-root identity, workdir, scratch, logs and lease socket", result.ExitCode)
	}
	return nil
}

// Only classify bounded stderr; never return the image's free text to the caller.
type probeStderr []byte

func (b *probeStderr) Write(p []byte) (int, error) {
	*b = append(*b, p[:min(len(p), 4096-len(*b))]...)
	return len(p), nil
}

// SolverProbeChild runs inside the same bridge as a real agent. No shell or
// interpreter is required in the image.
func SolverProbeChild(work string) int {
	if os.Geteuid() == 0 || os.Getegid() == 0 {
		return 10
	}
	if cwd, err := os.Getwd(); err != nil || cwd != work {
		return 11
	}
	for i, dir := range []string{work, os.Getenv("HB_LOGS"), os.Getenv("HOME"), os.Getenv("TMPDIR")} {
		if dir == "" {
			return 12 + i
		}
		f, err := os.CreateTemp(dir, ".probe-")
		if err != nil || f.Close() != nil || os.Remove(f.Name()) != nil {
			return 12 + i
		}
	}
	u, err := url.Parse(os.Getenv("HB_MODEL_URL"))
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" {
		return 16
	}
	client := http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Get("http://" + u.Host + "/probe")
	if err != nil {
		return 17
	}
	res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return 18
	}
	return 0
}
