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
)

type researchJob struct {
	version, brief string
	timeout        time.Duration
}

func (d *developer) delegate(args Object) (Object, error) {
	if d.workerKey == "" || d.slots == nil {
		return nil, errors.New("no active research session")
	}
	values := []any{args}
	_, batch := args["jobs"]
	if batch {
		values, _ = args["jobs"].([]any)
		if len(args) != 1 || len(values) == 0 || len(values) > 16 {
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
		row, _ := value.(Object)
		job := researchJob{version: d.researcher, brief: practiceText(row, "brief")}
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

func (d *developer) runResearchJob(job researchJob) (Object, error) {
	if err := d.takeSlot(); err != nil {
		return nil, err
	}
	defer func() { <-d.slots }()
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
	if err := configfile.Create(brief, []byte(job.brief)); err != nil {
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
	cmd := exec.CommandContext(ctx, d.Plan.Executable, "_research-worker")
	cmd.Dir, cmd.Stdout, cmd.Stderr = root, out, stderr
	cmd.Env = []string{"PATH=/no-tools", "HOME=" + home, "HB_WORKER=" + filepath.Base(root), "HB_ROOT_BRIEF=" + filepath.Join(d.dir, "rules.md"), "HB_BRIEF=" + brief,
		"HB_WORKSPACE=" + d.workspace, "HB_TASKS=" + filepath.Join(d.scene, "practice"), "HB_MATERIALS=" + d.materials,
		"HB_MODEL=" + d.Plan.Project.Developer.Model, "HB_MODEL_URL=" + d.url, "HB_MODEL_KEY=" + d.workerKey}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
	start := time.Now()
	info := Object{"directory": root, "researcher": job.version, "started": float64(start.UnixNano()) / 1e9}
	if err := store(filepath.Join(root, "request.json"), info); err != nil {
		return nil, err
	}
	if err := d.begin(event{"research_worker_started", info}); err != nil {
		return nil, err
	}
	err = cmd.Run()
	info["seconds"] = time.Since(start).Seconds()
	info["ok"], info["timed_out"], info["exit_code"] = err == nil, errors.Is(ctx.Err(), context.DeadlineExceeded), cmd.ProcessState.ExitCode()
	if err := store(filepath.Join(root, "receipt.json"), info); err != nil {
		return nil, err
	}
	if err := d.append(event{"research_worker_finished", info}); err != nil {
		return nil, err
	}
	if info["ok"] == true {
		answer, err := os.ReadFile(filepath.Join(root, "result.md"))
		if err != nil {
			return nil, err
		}
		info["result"] = string(answer)
	}
	return info, nil
}
