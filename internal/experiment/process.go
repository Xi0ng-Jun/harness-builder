package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
)

const stamp = "2006-01-02T15:04:05-07:00"

// Each component must be a real directory even when continuing old state.
func ensure(root, relative string) (string, error) {
	if !filepath.IsLocal(relative) {
		return "", errors.New("invalid relative path")
	}
	clean := filepath.Clean(relative)
	if clean == "." {
		if st, err := os.Lstat(root); err != nil || !st.IsDir() {
			return "", errors.New("expected a real directory")
		}
		return root, nil
	}
	for _, part := range strings.Split(clean, "/") {
		root = filepath.Join(root, part)
		if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		if st, err := os.Lstat(root); err != nil || !st.IsDir() {
			return "", errors.New("expected a real directory")
		}
	}
	return root, nil
}

func allocate(root, relative, prefix string) (string, error) {
	dir, err := ensure(root, relative)
	if err != nil {
		return "", err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for i := len(entries) + 1; ; i++ {
		path := filepath.Join(dir, fmt.Sprintf("%s%04d", prefix, i))
		if err = os.Mkdir(path, 0700); !errors.Is(err, os.ErrExist) {
			return path, err
		}
	}
}

func store(path string, data Object) error {
	raw, err := identity.Canonical(data)
	if err != nil {
		return err
	}
	return configfile.Create(path, append(raw, '\n'))
}

func storeReplace(path string, data Object) error {
	raw, err := identity.Canonical(data)
	if err != nil {
		return err
	}
	return configfile.Replace(path, append(raw, '\n'))
}

// Gateway responses contain named maps and embedded parameter JSON. Decode
// their wire form before including them in a canonical ledger entry.
func wire(data Object) (Object, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	v, err := identity.Decode(raw)
	if err != nil {
		return nil, err
	}
	return v.(Object), nil
}

func seal(root string) error {
	return filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		if !e.IsDir() && (!info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1) {
			return errors.New("unexpected link or special file in run output")
		}
		return os.Chmod(path, info.Mode().Perm()&0500)
	})
}

func succeeded(result Object) bool { return result["exit_code"] == 0 && result["timed_out"] == false }

func (r *Runtime) worker(ctx context.Context, dir, op, task string, seconds float64, env []string, args ...string) (Object, error) {
	return r.workerWindow(ctx, dir, op, task, seconds, env, nil, args...)
}

func (r *Runtime) workerWindow(ctx context.Context, dir, op, task string, seconds float64, env []string, onFinish func(start, end time.Time), args ...string) (Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !(seconds > 0) || seconds >= float64((1<<63-1)/int64(time.Second)) {
		return nil, errors.New("invalid worker timeout")
	}
	if r.Plan != nil && r.Plan.IsBenchmark() {
		return r.benchmarkWorker(ctx, dir, op, task, seconds, env, onFinish, args...)
	}
	if r.Plan.Scenario != nil {
		return r.scenarioWorker(ctx, dir, op, task, seconds, env, args...)
	}
	log := func(suffix string) (*os.File, error) {
		return os.OpenFile(filepath.Join(dir, op+"."+suffix), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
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
	tmp, err := os.MkdirTemp(dir, ".work-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	limit, cancel := context.WithTimeout(ctx, time.Duration(seconds*float64(time.Second)))
	defer cancel()
	cmd := exec.CommandContext(limit, r.Plan.Executable, append([]string{"_worker", op}, args...)...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = r.scene, out, stderr
	cmd.Env = append([]string{"PATH=/no-tools", "TMPDIR=" + tmp, "HB_TASK=" + task}, stripExamEnv(env)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	start := time.Now()
	end := start
	result := Object{"started": start.UTC().Format(stamp), "timed_out": false, "error": nil, "exit_code": nil}
	if err = cmd.Start(); err != nil {
		end = time.Now()
		result["error"] = err.Error()
	} else {
		err = cmd.Wait()
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		end = time.Now()
		if onFinish != nil {
			onFinish(start, end)
		}
		if cmd.ProcessState == nil {
			return nil, err
		}
		exit := cmd.ProcessState.ExitCode()
		if exit < 0 {
			exit = -int(cmd.ProcessState.Sys().(syscall.WaitStatus).Signal())
		}
		result["exit_code"] = exit
		result["timed_out"] = errors.Is(limit.Err(), context.DeadlineExceeded)
	}
	result["seconds"] = math.RoundToEven(end.Sub(start).Seconds()*1000) / 1000
	// Collection is a separate trusted step controlled by this parent. It runs
	// after the solver process group has stopped and after the wait window is
	// frozen, so it never extends solver time or model wait.
	if op == "run" && r.Plan.Scenario == nil && cmd.ProcessState != nil && ctx.Err() == nil {
		if ferr := r.finalizeRun(ctx, dir, task, env, tmp, result["exit_code"]); ferr != nil {
			return result, errors.Join(ctx.Err(), ferr)
		}
	}
	// A per-run timeout is scored. Cancellation of the entire experiment is not.
	return result, ctx.Err()
}

func tailText(path string, limit int) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(raw) > limit {
		raw = raw[len(raw)-limit:]
	}
	return strings.TrimSpace(string(raw))
}

func (r *Runtime) finalizeRun(ctx context.Context, dir, task string, env []string, tmp string, exit any) error {
	seconds := r.Plan.Project.Limits.ScoreSeconds
	if !(seconds > 0) {
		seconds = 60
	}
	fctx, cancel := context.WithTimeout(ctx, time.Duration(seconds*float64(time.Second)))
	defer cancel()
	stdout, err := os.OpenFile(filepath.Join(dir, "finalize.stdout"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("submission finalize: %w", err)
	}
	defer stdout.Close()
	stderrPath := filepath.Join(dir, "finalize.stderr")
	stderr, err := os.OpenFile(stderrPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("submission finalize: %w", err)
	}
	defer stderr.Close()
	code := 0
	switch v := exit.(type) {
	case int:
		code = v
	case int64:
		code = int(v)
	case json.Number:
		if n, perr := v.Int64(); perr == nil {
			code = int(n)
		}
	}
	cmd := exec.CommandContext(fctx, r.Plan.Executable, "_worker", "finalize")
	cmd.Dir = r.scene
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Env = append([]string{"PATH=/no-tools", "TMPDIR=" + tmp, "HB_TASK=" + task, "HB_EXIT_CODE=" + strconv.Itoa(code)}, stripExamEnv(env)...)
	if err = cmd.Run(); err != nil {
		if fctx.Err() != nil {
			return fmt.Errorf("submission finalize: %w", fctx.Err())
		}
		if msg := tailText(stderrPath, 4096); msg != "" {
			return fmt.Errorf("submission finalize failed: %w: %s", err, msg)
		}
		return fmt.Errorf("submission finalize failed: %w", err)
	}
	return nil
}
