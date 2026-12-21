package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
	"harness-builder/internal/workflow"
)

func caps(values Object) string {
	if len(values) == 0 {
		return "no cap"
	}
	parts := []string{}
	for _, key := range slices.Sorted(maps.Keys(values)) {
		parts = append(parts, fmt.Sprint(values[key], " ", key))
	}
	return strings.Join(parts, ", ")
}

func (d *developer) prepare() error {
	var err error
	d.workspace, err = ensure(d.State, "workspace")
	if err != nil {
		return err
	}
	harness := filepath.Join(d.workspace, "harness")
	if _, err = os.Lstat(harness); errors.Is(err, os.ErrNotExist) {
		if err = os.CopyFS(harness, os.DirFS(d.versionPath("v0"))); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	current, err := d.candidate(harness)
	if err != nil {
		return err
	}
	d.dir, err = allocate(d.State, "sessions", "s")
	if err != nil {
		return err
	}
	d.id = filepath.Base(d.dir)
	d.brief = filepath.Join(d.dir, "BRIEF.md")
	d.materials = filepath.Join(d.State, "frozen/materials")
	limits := d.Plan.Inputs["limits"].(Object)
	templates := d.Plan.Method["templates"].(Object)
	var snapshot string
	if d.Plan.Method["name"] != "default" {
		snapshot, err = d.researchWorkspace(templates, current)
		if err != nil {
			return err
		}
	}
	devBudget, _ := limits["dev_budget"].(Object)
	rendered := strings.NewReplacer("{{", "{", "}}", "}", "{bin}", d.dir, "{snapshot}", snapshot,
		"{researcher}", d.researcher, "{delivery_check}", "trial",
		"{tasks}", filepath.Join(d.scene, "practice"), "{materials}", d.materials,
		"{practice}", strings.Join(d.Plan.Project.Tasks.Practice, ", "), "{records}", filepath.Join(d.State, "dev"),
		"{versions}", d.versionPath(""), "{workspace}", d.workspace, "{solver_settings}", "none",
		"{run_seconds}", fmt.Sprint(limits["run_seconds"]), "{dev_seconds}", fmt.Sprint(limits["dev_seconds"]),
		"{run_budget}", caps(limits["run_budget"].(Object)), "{dev_budget}", caps(devBudget)).Replace(templates["brief.md"].(string))
	if d.researcher != "" {
		if err := configfile.Create(filepath.Join(d.dir, "rules.md"), []byte(strings.ReplaceAll(rendered, "{guide}", ""))); err != nil {
			return err
		}
		rendered = strings.ReplaceAll(rendered, "{guide}", d.guide)
	}
	return configfile.Create(d.brief, []byte(rendered))
}

func (d *developer) launch(key string) (int, error) {
	d.workerKey = key
	defer func() { d.workerKey = "" }()
	stderr, err := os.OpenFile(filepath.Join(d.dir, "developer.stderr"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return -1, err
	}
	defer stderr.Close()
	// The developer process stops immediately. Its outstanding practice run
	// uses d.ctx, not this child context, so its result can still be recorded.
	child, cancel := context.WithCancel(d.ctx)
	defer cancel()
	unhook := context.AfterFunc(d.stopping, cancel)
	defer unhook()
	cmd := exec.CommandContext(child, d.Plan.Executable, "_developer")
	cmd.Dir, cmd.Stderr = d.workspace, stderr
	cmd.Env = []string{"PATH=/no-tools", "HB_MODEL_KEY=" + key, "HB_MODEL_URL=" + d.url, "HB_MODEL=" + d.Plan.Project.Developer.Model,
		"HB_OPS=@stdio", "HB_BRIEF=" + d.brief, "HB_TASKS=" + filepath.Join(d.scene, "practice"), "HB_WORKSPACE=" + d.workspace, "HB_MATERIALS=" + d.materials}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	send, err := cmd.StdinPipe()
	if err != nil {
		return -1, err
	}
	defer send.Close()
	recv, err := cmd.StdoutPipe()
	if err != nil {
		return -1, err
	}
	defer recv.Close()
	if err = cmd.Start(); err != nil {
		return -1, err
	}
	err = d.serve(recv, send)
	send.Close()
	if err != nil {
		cmd.Cancel()
	}
	waitErr := cmd.Wait()
	if cmd.ProcessState == nil {
		return -1, errors.Join(err, waitErr)
	}
	return cmd.ProcessState.ExitCode(), err
}

func (r *Runtime) develop() (workflow.Response, error) {
	var reply workflow.Response
	if err := r.recheck(); err != nil {
		return reply, err
	}
	d := developer{Runtime: r}
	if r.Plan.Method["name"] != "default" {
		if err := d.recoverBatches(); err != nil {
			return reply, err
		}
	}
	err := r.history(func(kind string, _ int, data Object) error {
		if kind == "dev_session_finished" {
			n, ok := data["seconds"].(json.Number)
			if !ok {
				return errors.New("missing development duration")
			}
			seconds, err := n.Float64()
			if err != nil || seconds < 0 {
				return errors.New("invalid development duration")
			}
			d.used += seconds
		}
		return nil
	})
	if err != nil {
		return reply, err
	}
	d.remaining = r.Plan.Inputs["limits"].(Object)["dev_seconds"].(float64) - d.used
	if d.remaining <= 0 {
		return workflow.Response{Exhausted: "development time is used up"}, nil
	}
	if over := r.proxy.Exceeded("dev"); len(over) > 0 {
		return workflow.Response{Exhausted: "development budget is used up: " + strings.Join(over, "; ")}, nil
	}
	if err = d.prepare(); err != nil {
		return reply, err
	}
	hash, err := identity.File(d.brief)
	if err != nil {
		return reply, err
	}
	model := r.Plan.Project.Developer.Model
	key, err := r.proxy.Issue("developer/"+d.id, "dev", model, nil, "developer")
	if err != nil {
		return reply, err
	}
	d.start = time.Now()
	var cancel context.CancelFunc
	d.ctx, cancel = context.WithTimeout(r.ctx, time.Duration(min(d.remaining, time.Until(r.Deadline).Seconds())*float64(time.Second)))
	defer cancel()
	started := Object{"session": d.id, "sandbox": "trusted-native", "brief_sha256": hash, "command": []string{r.Plan.Executable, "_developer"}, "model": model, "remaining_seconds": d.remaining}
	if d.researcher != "" {
		started["researcher"] = d.researcher
	}
	if err = r.begin(event{"dev_session_started", started}); err != nil {
		r.proxy.CloseKey(key, 0)
		return reply, err
	}
	code, launchErr := d.launch(key)
	timedOut := errors.Is(d.ctx.Err(), context.DeadlineExceeded)
	elapsed := time.Since(d.start).Seconds()
	receipt, err := r.proxy.CloseKey(key, min(5*time.Second, max(0, time.Until(r.Deadline))))
	if err != nil {
		return reply, err
	}
	usage, err := wire(receipt)
	if err != nil {
		return reply, err
	}
	result := Object{"exit_code": code, "timed_out": timedOut, "started": d.start.UTC().Format(stamp), "seconds": elapsed, "error": nil}
	if launchErr != nil {
		result["error"] = launchErr.Error()
	}
	record := Object{"session": d.id, "backend": "trusted-native", "isolation": false, "network": "host", "agent_result": result, "seconds": elapsed, "usage": usage}
	if d.researcher != "" {
		record["researcher"] = d.researcher
	}
	requests := receipt["requests"].(int64)
	rollback, rollbackErr := d.rollback(code, timedOut, requests)
	var events []event
	if rollback != nil {
		record["rolled_back"] = true
		events = append(events, event{"researcher_selected", rollback})
	}
	if err = store(filepath.Join(d.dir, "record.json"), record); err != nil {
		return reply, err
	}
	if err = r.append(append(events, event{"dev_session_finished", record})...); err != nil {
		return reply, err
	}
	if rollbackErr != nil {
		return reply, rollbackErr
	}
	if err = r.ctx.Err(); err != nil {
		return reply, err
	}
	if r.stopping.Err() != nil {
		return reply, ErrStopped
	}
	if launchErr != nil && !timedOut {
		return reply, launchErr
	}
	return workflow.Response{Session: d.id, TimedOut: timedOut, Requests: int(requests), RolledBack: rollback != nil}, nil
}
