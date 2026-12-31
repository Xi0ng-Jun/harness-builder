package experiment

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"harness-builder/internal/configfile"
	"harness-builder/internal/opsserver"
)

type researchJob struct {
	version, brief string
	timeout        time.Duration
}

func (d *developer) delegate(args Object) (Object, error) {
	if d.Plan != nil && d.Plan.IsBenchmark() {
		if d.Plan.Project.RoleBackend("developer") == "docker" {
			return nil, errors.New("TRUSTED_NATIVE_REQUIRED: delegated host worker is unavailable when developer backend is docker")
		}
		if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
			return nil, errors.New("TRUSTED_NATIVE_REQUIRED: Set HB_TRUSTED_NATIVE=1 explicitly to allow host worker delegation.")
		}
	}
	if d.workerKey == "" || d.slots == nil {
		return nil, errors.New("no active research session")
	}
	defaultVersion := d.researcher
	var defaultTimeout time.Duration
	values := []any{args}
	rawJobs, batch := args["jobs"]
	if batch {
		for key, v := range args {
			switch key {
			case "jobs":
			case "researcher":
				defaultVersion, _ = v.(string)
			case "timeout":
				n := pageNumber(v)
				if n <= 0 || n > int((1<<63-1)/time.Second) {
					return nil, errors.New("expected positive worker timeout seconds")
				}
				defaultTimeout = time.Duration(n) * time.Second
			default:
				return nil, errors.New("unknown worker option")
			}
		}
		var ok bool
		switch typed := rawJobs.(type) {
		case []any:
			values, ok = typed, true
		case []Object:
			values = make([]any, len(typed))
			for i := range typed {
				values[i] = typed[i]
			}
			ok = true
		}
		if !ok {
			return nil, errors.New("expected jobs to be a JSON array of 1..16 worker assignment objects")
		}
		if len(values) == 0 || len(values) > 16 {
			return nil, errors.New("expected 1..16 assignments")
		}
	}
	r, err := d.researchers()
	if err != nil {
		return nil, err
	}
	// Validate the whole request before spending any of the shared budget.
	jobs := make([]researchJob, len(values))
	for i, value := range values {
		row, ok := value.(Object)
		if !ok {
			return nil, errors.New("expected each worker assignment to be an object with brief")
		}
		job := researchJob{version: defaultVersion, timeout: defaultTimeout, brief: practiceText(row, "brief")}
		if strings.TrimSpace(job.brief) == "" || len(job.brief) > 1<<20 {
			return nil, errors.New("expected a worker assignment up to 1 MiB")
		}
		for key, v := range row {
			switch key {
			case "brief":
			case "researcher":
				job.version, _ = v.(string)
			case "timeout":
				n := pageNumber(v)
				if n <= 0 || n > int((1<<63-1)/time.Second) {
					return nil, errors.New("expected positive worker timeout seconds")
				}
				job.timeout = time.Duration(n) * time.Second
			default:
				return nil, errors.New("unknown worker option")
			}
		}
		var guide string
		if job.version == "draft" {
			_, guide, err = researcherTree(filepath.Join(d.workspace, "researcher"))
		} else {
			guide, err = verifyResearcher(d.State, r.versions[job.version])
		}
		if err != nil {
			return nil, err
		}
		if guide != "" {
			job.brief += "\nResearch notes (advisory):\n" + guide
		}
		jobs[i] = job
	}
	if err := d.prepareTools(); err != nil {
		return nil, err
	}
	results := make([]any, len(jobs))
	failures := make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, job := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], failures[i] = d.runResearchJob(job)
		}()
	}
	wg.Wait()
	if err := errors.Join(failures...); err != nil {
		return nil, err
	}
	if !batch {
		return results[0].(Object), nil
	}
	return Object{"jobs": results}, nil
}

const delegatedBrief = "You are a delegated developer in a shared sandbox. Follow the fixed rules in $HB_ROOT_BRIEF. Do not nominate, change the active researcher, or overwrite other work. Write your findings to result.md in the current directory.\n"

func (d *developer) researcherFolder(version string) string {
	if version == "draft" {
		return filepath.Join(d.workspace, "researcher")
	}
	return d.researcherPath(version)
}

func (d *developer) runResearchJob(job researchJob) (Object, error) {
	parent, err := ensure(d.workspace, "research/workers")
	if err != nil {
		return nil, err
	}
	root, err := os.MkdirTemp(parent, "worker-")
	if err != nil {
		return nil, err
	}
	home, err := ensure(root, "home")
	if err != nil {
		return nil, err
	}
	brief := filepath.Join(root, "brief.md")
	if err := configfile.Create(brief, []byte(delegatedBrief+job.brief)); err != nil {
		return nil, err
	}
	log := func(name string) (*os.File, error) {
		return os.OpenFile(filepath.Join(root, name), os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	}
	out, err := log("stdout")
	if err != nil {
		return nil, err
	}
	defer out.Close()
	stderr, err := log("stderr")
	if err != nil {
		return nil, err
	}
	defer stderr.Close()
	ctx, cancel := context.WithCancel(d.ctx)
	defer cancel()
	unhook := context.AfterFunc(d.stopping, cancel)
	defer unhook()
	if job.timeout > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeout(ctx, job.timeout)
		defer stop()
	}
	opsDir := d.workerOps
	var opsServer *opsserver.DirServer
	if opsDir == "" {
		opsDir = filepath.Join(root, "ops")
		opsServer = opsserver.NewDirServer(opsDir, d, opsserver.WithPollInterval(25*time.Millisecond),
			opsserver.WithEventSink(d.opEventSink(nil)))
		if err := opsServer.Start(ctx); err != nil {
			return nil, err
		}
		defer opsServer.Stop()
	}
	argv := d.baseDeveloperCommand()
	if d.Plan != nil && d.Plan.Scenario == nil && d.Plan.Project != nil && d.Plan.Project.Developer.Product == "portable" {
		argv = []string{d.Plan.Executable, "_research-worker"}
	}
	if start := d.customStart(job.version); start != "" {
		argv = []string{start}
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = root, out, stderr
	cmd.Env = d.workerEnvironment(home, brief, d.researcherFolder(job.version), filepath.Base(root), opsDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	start := time.Now()
	info := Object{"directory": root, "researcher": job.version, "started": float64(start.UnixNano()) / 1e9}
	if err := store(filepath.Join(root, "request.json"), info); err != nil {
		return nil, err
	}
	if err := d.begin(event{"research_worker_started", info}); err != nil {
		return nil, err
	}
	err = cmd.Run()
	if opsServer != nil {
		opsServer.Stop()
	}
	info["seconds"] = time.Since(start).Seconds()
	exit := -1
	if cmd.ProcessState != nil {
		exit = cmd.ProcessState.ExitCode()
		if exit < 0 {
			exit = -int(cmd.ProcessState.Sys().(syscall.WaitStatus).Signal())
		}
	}
	info["ok"], info["timed_out"], info["exit_code"] = err == nil, errors.Is(ctx.Err(), context.DeadlineExceeded), exit
	if err := store(filepath.Join(root, "receipt.json"), info); err != nil {
		return nil, err
	}
	if err := d.append(event{"research_worker_finished", info}); err != nil {
		return nil, err
	}
	if info["ok"] == true {
		if answer, err := os.ReadFile(filepath.Join(root, "result.md")); err == nil {
			info["result"] = string(answer)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return info, nil
}
