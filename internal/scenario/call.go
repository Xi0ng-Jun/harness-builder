package scenario

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"
)

// CallOptions configures a single host command invocation.
type CallOptions struct {
	Argv      []string
	Dir       string
	Env       map[string]string
	Logs      string
	Name      string
	Timeout   *time.Duration // nil means no per-command timeout
	KillGrace time.Duration  // zero uses KillGraceSeconds * time.Second
	Deadline  time.Time      // optional outer project deadline
}

// RunOptions configures Scenario.Run.
type RunOptions struct {
	ModelURL string
	ModelKey string
	Model    string
	Timeout  *time.Duration
	NoModel  bool
	Context  context.Context
	Deadline time.Time
}

// ScoreOptions configures Scenario.Score.
type ScoreOptions struct {
	Timeout    *time.Duration
	PrivateOut string
	Context    context.Context
	Deadline   time.Time
}

// EnterOptions configures Scenario.Enter.
type EnterOptions struct {
	Timeout  *time.Duration
	Context  context.Context
	Deadline time.Time
}

// InvalidOptions configures Scenario.CheckInvalid.
type InvalidOptions struct {
	Timeout  *time.Duration
	NoModel  bool
	Context  context.Context
	Deadline time.Time
}

// Seconds returns a pointer to a duration representing secs.
func Seconds(secs float64) *time.Duration {
	d := time.Duration(secs * float64(time.Second))
	return &d
}

// Run executes the harness start command on task; product and logs go to out.
func (s *Scenario) Run(task, harness, out, logs string, opts RunOptions) (CommandResult, error) {
	tid, err := s.checkTask(task)
	if err != nil {
		return CommandResult{}, err
	}
	harnessDir, err := existingDir(harness)
	if err != nil {
		return CommandResult{}, err
	}
	env := map[string]string{
		"HB_TASK":      tid,
		"HB_HARNESS":   harnessDir,
		"HB_MODEL_URL": opts.ModelURL,
		"HB_MODEL_KEY": opts.ModelKey,
		"HB_MODEL":     opts.Model,
	}
	for k, v := range s.SolverSettings {
		env[SettingPrefix+k] = v
	}
	if opts.NoModel {
		env[NoModelEnv] = "1"
	}
	if opts.Timeout != nil {
		env["HB_SECONDS"] = pythonFloat(opts.Timeout.Seconds())
	}
	outDir, err := mkdir(out)
	if err != nil {
		return CommandResult{}, err
	}
	env["HB_OUT"] = outDir
	return s.callCommand(opts.Context, "run", nil, logs, opts.Timeout, opts.Deadline, env)
}

// Score invokes the scenario score command on product.
func (s *Scenario) Score(task, product, out, logs string, opts ScoreOptions) (CommandResult, error) {
	tid, err := s.checkTask(task)
	if err != nil {
		return CommandResult{}, err
	}
	productDir, err := existingDir(product)
	if err != nil {
		return CommandResult{}, err
	}
	outDir, err := mkdir(out)
	if err != nil {
		return CommandResult{}, err
	}
	env := map[string]string{
		"HB_TASK":    tid,
		"HB_PRODUCT": productDir,
		"HB_OUT":     outDir,
	}
	if opts.PrivateOut != "" {
		privAbs := absolutePath(opts.PrivateOut)
		if err := os.MkdirAll(filepath.Dir(privAbs), 0777); err != nil {
			return CommandResult{}, err
		}
		if err := os.Mkdir(privAbs, 0700); err != nil {
			return CommandResult{}, err
		}
		env["HB_PRIVATE_SCORE"] = resolvePath(privAbs)
	}
	return s.callCommand(opts.Context, "score", nil, logs, opts.Timeout, opts.Deadline, env)
}

// Enter executes command inside task's environment without starting an agent.
func (s *Scenario) Enter(task string, command []string, work, logs string, opts EnterOptions) (CommandResult, error) {
	if len(command) == 0 {
		return CommandResult{}, fail("enter: command must be a non-empty list of strings")
	}
	tid, err := s.checkTask(task)
	if err != nil {
		return CommandResult{}, err
	}
	workDir, err := mkdir(work)
	if err != nil {
		return CommandResult{}, err
	}
	env := map[string]string{
		"HB_TASK": tid,
		"HB_WORK": workDir,
	}
	return s.callCommand(opts.Context, "enter", command, logs, opts.Timeout, opts.Deadline, env)
}

// CheckInvalid applies the optional invalid-run check to runDir.
// It returns (nil, nil) if the scenario declares no invalid command.
func (s *Scenario) CheckInvalid(task, runDir, logs string, opts InvalidOptions) (*CommandResult, error) {
	if _, ok := s.Commands["invalid"]; !ok {
		return nil, nil
	}
	tid, err := s.checkTask(task)
	if err != nil {
		return nil, err
	}
	dir, err := existingDir(runDir)
	if err != nil {
		return nil, err
	}
	env := map[string]string{
		"HB_TASK": tid,
		"HB_RUN":  dir,
	}
	if opts.NoModel {
		env[NoModelEnv] = "1"
	}
	res, err := s.callCommand(opts.Context, "invalid", nil, logs, opts.Timeout, opts.Deadline, env)
	if err != nil {
		return nil, err
	}
	return &res, nil
}

func (s *Scenario) callCommand(ctx context.Context, name string, extraArgv []string, logs string,
	timeout *time.Duration, deadline time.Time, hbEnv map[string]string) (CommandResult, error) {
	secrets := make(map[string]bool)
	for _, k := range SecretEnvs(s.Models) {
		secrets[k] = true
	}
	env := make(map[string]string)
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.HasPrefix(k, "HB_") || secrets[k] {
			continue
		}
		env[k] = v
	}
	for k, v := range hbEnv {
		env[k] = v
	}
	env["HB_SCENARIO"] = s.Root

	base := s.Commands[name]
	argv := make([]string, 0, len(base)+len(extraArgv))
	argv = append(argv, base...)
	argv = append(argv, extraArgv...)
	return CallContext(ctx, CallOptions{
		Argv:      argv,
		Dir:       s.Root,
		Env:       env,
		Logs:      logs,
		Name:      name,
		Timeout:   timeout,
		KillGrace: s.killGrace(),
		Deadline:  deadline,
	})
}

// Call runs opts.Argv in its own process group, capturing output to logs/<name>.stdout|stderr.
func Call(opts CallOptions) (CommandResult, error) {
	return CallContext(context.Background(), opts)
}

// CallContext runs opts.Argv like Call, stopping the process group if ctx is cancelled.
// On timeout or cancellation the group receives SIGTERM, then SIGKILL after KillGrace.
func CallContext(ctx context.Context, opts CallOptions) (CommandResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	logsDir, err := mkdir(opts.Logs)
	if err != nil {
		return CommandResult{}, err
	}
	outPath := filepath.Join(logsDir, opts.Name+".stdout")
	errPath := filepath.Join(logsDir, opts.Name+".stderr")
	started := time.Now().UTC().Format(stampLayout)
	t0 := time.Now()
	argv := slices.Clone(opts.Argv)

	outFile, err := os.OpenFile(outPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0666)
	if err != nil {
		return CommandResult{}, err
	}
	defer outFile.Close()
	errFile, err := os.OpenFile(errPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0666)
	if err != nil {
		return CommandResult{}, err
	}
	defer errFile.Close()

	effectiveTimeout := opts.Timeout
	if !opts.Deadline.IsZero() {
		left := time.Until(opts.Deadline)
		if left <= 0 {
			return CommandResult{}, fail("TIME_LIMIT: project time expired")
		}
		if effectiveTimeout == nil || left < *effectiveTimeout {
			effectiveTimeout = &left
		}
	}
	if len(argv) == 0 {
		msg := "empty command"
		fmt.Fprintf(errFile, "could not start []: %s\n", msg)
		return CommandResult{
			Argv: argv, Started: started, Seconds: roundSeconds(time.Since(t0).Seconds()),
			Stdout: outPath, Stderr: errPath, Error: msg,
		}, nil
	}

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = opts.Dir
	cmd.Env = flattenEnv(opts.Env)
	cmd.Stdin = nil
	cmd.Stdout = outFile
	cmd.Stderr = errFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}

	// Lock the OS thread across Start and Wait so Linux Pdeathsig tracks this thread.
	startCh := make(chan error, 1)
	waitCh := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		if startErr := cmd.Start(); startErr != nil {
			startCh <- startErr
			return
		}
		startCh <- nil
		waitCh <- cmd.Wait()
	}()

	if startErr := <-startCh; startErr != nil {
		fmt.Fprintf(errFile, "could not start %s: %v\n", pyList(argv), startErr)
		return CommandResult{
			Argv: argv, Started: started, Seconds: roundSeconds(time.Since(t0).Seconds()),
			Stdout: outPath, Stderr: errPath, Error: startErr.Error(),
		}, nil
	}

	pgid := cmd.Process.Pid
	grace := opts.KillGrace
	if grace <= 0 {
		grace = KillGraceSeconds * time.Second
	}
	if !opts.Deadline.IsZero() {
		left := max(time.Duration(0), time.Until(opts.Deadline))
		if left < grace {
			grace = left
		}
	}

	var timer *time.Timer
	var timeoutCh <-chan time.Time
	if effectiveTimeout != nil {
		timer = time.NewTimer(max(time.Duration(0), *effectiveTimeout))
		defer timer.Stop()
		timeoutCh = timer.C
	}

	timedOut := false
	select {
	case <-waitCh:
	case <-timeoutCh:
		timedOut = true
		terminateGroup(pgid, grace, waitCh)
	case <-ctx.Done():
		timedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
		terminateGroup(pgid, grace, waitCh)
	}
	signalGroup(pgid, syscall.SIGKILL)

	exitCode := 0
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
		if exitCode < 0 {
			if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				exitCode = -int(ws.Signal())
			}
		}
	}
	return CommandResult{
		Argv:     argv,
		ExitCode: &exitCode,
		TimedOut: timedOut,
		Started:  started,
		Seconds:  roundSeconds(time.Since(t0).Seconds()),
		Stdout:   outPath,
		Stderr:   errPath,
	}, nil
}

func terminateGroup(pgid int, grace time.Duration, waitCh <-chan error) {
	signalGroup(pgid, syscall.SIGTERM)
	if grace > 0 {
		t := time.NewTimer(grace)
		defer t.Stop()
		select {
		case <-waitCh:
			return
		case <-t.C:
		}
	}
	signalGroup(pgid, syscall.SIGKILL)
	<-waitCh
}

func signalGroup(pgid int, sig syscall.Signal) {
	if pgid <= 0 {
		return
	}
	_ = syscall.Kill(-pgid, sig)
}

func flattenEnv(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = k + "=" + env[k]
	}
	return out
}
