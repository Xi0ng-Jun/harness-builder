package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
	"harness-builder/internal/products"
	"harness-builder/internal/window"
)

type verifier struct {
	*Plan
	scene  string
	notify func(int, string)
}

func (p *Plan) Qualify(ctx context.Context, only string, notify func(int, string)) (Object, error) {
	end, err := window.Intake()
	if err != nil {
		return nil, err
	}
	if p.Experiment == nil {
		end = window.Earlier(end, p.Project.Deadline)
	}
	ctx, cancel := window.Bound(ctx, end)
	defer cancel()
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if p.Project != nil && p.Project.IsBenchmark() {
		return p.qualifyBenchmark(ctx, only, notify)
	}
	if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return nil, errors.New("Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.")
	}
	if only == "" && len(p.Project.ExamTasks()) == 0 {
		return nil, errors.New("Use plan --test-one for a single public trial.")
	}
	run := &verifier{Plan: p, notify: notify}
	defer func() {
		if run.scene != "" {
			os.RemoveAll(run.scene)
		}
	}()
	session := p.Session
	session.Only = only
	return session.Run(ctx, run)
}

func (v *verifier) Prepare(ctx context.Context, dest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	v.scene, err = v.Layout.Stage(dest)
	if err != nil {
		return err
	}
	artifacts := Object{}
	for _, id := range v.Session.Tasks {
		artifacts[id] = v.Project.Evaluation.Artifact
	}
	settings := Object{"backend": "trusted-native", "tasks_dir": "tasks", "native_artifacts": artifacts, "product_runtime": filepath.Dir(v.Executable)}
	if share, ok := v.Project.Station.Raw["gateway_wait_share_max"]; ok {
		settings["gateway_wait_share_max"] = share
	}
	entry := filepath.Base(v.Executable)
	product := Object{"version_command": []string{"/opt/hb/product/" + entry, "--version"}}
	if sp := v.Project.SolverProduct(); sp != "" {
		prod := v.Project.Station.Products[sp]
		desc, err := products.Lookup(sp)
		if err != nil {
			return err
		}
		fixed := Object{"model": v.Project.Agent.Model, "settings": v.Inputs["settings"]}
		rawFixed, err := json.Marshal(fixed)
		if err != nil {
			return err
		}
		if err = configfile.Create(filepath.Join(v.scene, "fixed.json"), rawFixed); err != nil {
			return err
		}
		settings["product_runtime"] = prod.Path
		settings["product_name"] = sp
		settings["host_executable"] = v.Executable
		settings["product_settings"] = "fixed.json"
		verCmd := append([]string{"/opt/hb/product/" + desc.Program}, desc.Version[1:]...)
		product = Object{"version_command": verCmd}
	} else if v.runtime != nil {
		if err = v.runtime.stage(filepath.Join(v.scene, "runtime")); err != nil {
			return err
		}
		if v.Project.FileProgram() {
			entry = filepath.Clean(v.Project.Agent.Command[0])
			settings["file_command"], settings["product_runtime"] = v.Project.Agent.Command, "runtime"
		} else {
			settings["paired_program"] = v.pairedProgram()
		}
		product = Object{"version_command": []string{"/opt/hb/product/" + entry, "--version"}}
	} else {
		settings["native_solver"] = []string{v.Executable, "_solver", filepath.Clean(v.Project.Program()["editable"].([]string)[0])}
	}
	for name, data := range map[string]Object{"site.json": settings, "product.json": product} {
		raw, err := json.Marshal(data)
		if err != nil {
			return err
		}
		if err = configfile.Create(filepath.Join(v.scene, name), raw); err != nil {
			return err
		}
	}
	return nil
}

func (v *verifier) Execute(ctx context.Context, dest string, index int, id string) error {
	if v.notify != nil {
		v.notify(index, id)
	}
	folder := filepath.Join(dest, id)
	if err := os.Mkdir(folder, 0700); err != nil {
		return err
	}
	log := func(suffix string) (*os.File, error) {
		return os.OpenFile(filepath.Join(folder, "qualify."+suffix), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	}
	stdout, err := log("stdout")
	if err != nil {
		return err
	}
	defer stdout.Close()
	stderr, err := log("stderr")
	if err != nil {
		return err
	}
	defer stderr.Close()
	seconds := 4*v.Project.Limits.ScoreSeconds + 65
	if seconds >= float64((1<<63-1)/int64(time.Second)) {
		return errors.New("score timeout too large")
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(seconds*float64(time.Second)))
	defer cancel()
	cmd := exec.CommandContext(ctx, v.Executable, "_worker", "qualify")
	private := filepath.Join(v.scene, "private", id)
	cmd.Dir, cmd.Stdout, cmd.Stderr = v.scene, stdout, stderr
	cmd.Env = []string{"PATH=/no-tools", "TMPDIR=" + v.scene, "HB_TASK=" + id, "HB_OUT=" + folder, "HB_REFERENCE_PRODUCT=" + filepath.Join(private, "reference"), "HB_WRONG_PRODUCT=" + filepath.Join(private, "wrong")}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	if err = cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s: qualification worker failed: %w", id, err)
	}
	return ctx.Err()
}

func (v *verifier) Recheck(ctx context.Context) error {
	if err := v.checkStaged(ctx); err != nil {
		return err
	}
	return v.Plan.Recheck(ctx)
}

func (v *verifier) checkStaged(ctx context.Context) error {
	if v.runtime != nil {
		if err := matchTree(filepath.Join(v.scene, "runtime"), v.runtime.hash); err != nil {
			return err
		}
	}
	for _, id := range v.Session.Tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		task := v.Layout.Tasks[id].(Object)
		paths := Object{filepath.Join("tasks", id): task["tree"]}
		if sample, ok := v.Layout.Checks[id].(Object); ok {
			for _, key := range []string{"reference", "wrong"} {
				paths[filepath.Join("private", id, key)] = sample[key]
			}
		}
		for path, want := range paths {
			got, err := identity.Tree(filepath.Join(v.scene, path))
			if err != nil || got != want {
				return errors.New("staged inputs changed during qualification")
			}
		}
	}
	return ctx.Err()
}

// Recheck binds the original experiment number, even after its reservation.
func (v *Plan) Recheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if v.Scenario != nil {
		return v.scenarioRecheck(ctx)
	}
	if v.studyBase != nil {
		if err := v.studyBase.Recheck(ctx); err != nil {
			return err
		}
		if digest, err := identity.Digest(v.Inputs); err != nil || digest != v.ID {
			return errors.New("PLAN_CHANGED: study round inputs changed")
		}
		return nil
	}
	current, err := Resolve(v.Project.Root, v.Project.Station.Path, v.Method)
	if err != nil {
		return err
	}
	if v.assetOpts != nil {
		if err = current.BindAssets(*v.assetOpts); err != nil {
			return err
		}
	} else if v.restoredAssets != nil {
		if err = current.RestoreFrozenAssets(v.restoredAssets); err != nil {
			return err
		}
	}
	if v.Experiment != nil {
		if err = current.BindExperiment(v.Experiment); err != nil {
			return err
		}
	}
	if current.ID != v.ID || current.Project.SourceDigest != v.Project.SourceDigest || current.Project.Station.Digest != v.Project.Station.Digest {
		return errors.New("PLAN_CHANGED: inputs changed; preview and test again.")
	}
	return ctx.Err()
}
