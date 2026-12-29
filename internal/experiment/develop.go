package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/configfile"
	"harness-builder/internal/hbclient"
	"harness-builder/internal/identity"
	"harness-builder/internal/opsserver"
	"harness-builder/internal/scenario"
	"harness-builder/internal/workflow"
)

func finiteOrNil(v float64) any {
	if math.IsInf(v, 0) || math.IsNaN(v) {
		return nil
	}
	return v
}

// scenarioDeveloperEnv mirrors the original local sandbox: the host
// environment without HB_* variables or model secrets, plus hb on PATH.
func scenarioDeveloperEnv(env []string, binDir string, models map[string]any) []string {
	secret := map[string]bool{}
	for _, k := range scenario.SecretEnvs(models) {
		secret[k] = true
	}
	hostPath := "/usr/bin:/bin"
	out := []string{}
	for _, kv := range os.Environ() {
		k, v, _ := strings.Cut(kv, "=")
		if k == "PATH" {
			if v != "" {
				hostPath = v
			}
			continue
		}
		if strings.HasPrefix(k, "HB_") || secret[k] || k == "HOME" {
			continue
		}
		out = append(out, kv)
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "PATH="+binDir+":"+hostPath)
}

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

func solverSettingsText(raw any) string {
	values, _ := raw.(Object)
	if len(values) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(values))
	for _, key := range slices.Sorted(maps.Keys(values)) {
		var text string
		switch v := values[key].(type) {
		case json.Number:
			text = v.String()
		case int, int64:
			text = fmt.Sprint(v)
		case float64:
			text = strconv.FormatFloat(v, 'f', -1, 64)
		case string:
			if v != "" && !strings.ContainsAny(v, " \t\r\n,=\"") {
				text = v
			} else {
				text = strconv.Quote(v)
			}
		default:
			text = fmt.Sprint(v)
		}
		parts = append(parts, key+"="+text)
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
		if err = filepath.WalkDir(harness, func(path string, e os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := e.Info()
			if err != nil {
				return err
			}
			if e.IsDir() {
				return os.Chmod(path, info.Mode().Perm()|0o700)
			}
			return os.Chmod(path, info.Mode().Perm()|0o200)
		}); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	current, err := d.candidate(harness)
	if err != nil {
		return err
	}
	if err := stageInheritedWorkspaceAssets(d.State, d.workspace); err != nil {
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
	devSecondsText := "unlimited"
	if limits["dev_seconds"] != nil {
		devSecondsText = fmt.Sprint(limits["dev_seconds"])
	}
	rendered := strings.NewReplacer("{{", "{", "}}", "}", "{bin}", d.dir, "{snapshot}", snapshot,
		"{researcher}", d.researcher, "{delivery_check}", d.deliveryCheckMode(),
		"{tasks}", d.practiceDir(), "{materials}", d.materials,
		"{practice}", strings.Join(d.Plan.Project.Tasks.Practice, ", "), "{records}", filepath.Join(d.State, "dev"),
		"{versions}", d.versionPath(""), "{workspace}", d.workspace, "{solver_settings}", solverSettingsText(d.Plan.Inputs["settings"]),
		"{run_seconds}", fmt.Sprint(limits["run_seconds"]), "{dev_seconds}", devSecondsText,
		"{run_budget}", caps(limits["run_budget"].(Object)), "{dev_budget}", caps(devBudget)).Replace(templates["brief.md"].(string))
	if d.researcher != "" {
		if err := configfile.Create(filepath.Join(d.dir, "rules.md"), []byte(strings.ReplaceAll(rendered, "{guide}", ""))); err != nil {
			return err
		}
		rendered = strings.ReplaceAll(rendered, "{guide}", d.guide)
	}
	return configfile.Create(d.brief, []byte(rendered))
}

// baseDeveloperCommand is the developer adapter without a researcher start
// override. hb-base runs it from base.json.
func (d *developer) baseDeveloperCommand() []string {
	if d.Plan.Scenario != nil {
		return d.Plan.DeveloperCommand()
	}
	product := d.Plan.Project.Developer.Product
	if product != "portable" {
		argv := []string{d.Plan.Executable, "_develop-product", product}
		if dev, ok := d.Plan.Project.Station.Raw["developer"].(Object); ok {
			if raw, ok := dev["args"].([]any); ok {
				for _, item := range raw {
					if s, ok := item.(string); ok {
						argv = append(argv, s)
					}
				}
			}
		}
		return argv
	}
	return []string{d.Plan.Executable, "_developer"}
}

// customStart returns the executable researcher start for version ("draft"
// uses the workspace draft), or "" when there is none. Custom researcher start
// scripts execute on the host, so they strictly require HB_TRUSTED_NATIVE=1 and
// a non-Docker developer backend.
func (d *developer) customStart(version string) string {
	if d.Plan.Method["name"] != "research-v2" || os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return ""
	}
	if d.Plan.IsBenchmark() && d.Plan.Project.RoleBackend("developer") == "docker" {
		return ""
	}
	folder := ""
	switch version {
	case "":
		return ""
	case "draft":
		folder = filepath.Join(d.workspace, "researcher")
	default:
		folder = d.researcherPath(version)
	}
	info, err := os.Lstat(filepath.Join(folder, "start"))
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
		return ""
	}
	return filepath.Join(folder, "start")
}

func (d *developer) hasCustomResearcherStart() bool {
	return d.researcher != "" && d.customStart(d.researcher) != ""
}

func (d *developer) developerCommand() []string {
	if start := d.customStart(d.researcher); start != "" {
		return []string{start}
	}
	return d.baseDeveloperCommand()
}

// writeBaseConfig records the original adapter in binDir/base.json so
// hb-base can restart it from a custom researcher start or worker.
func (d *developer) writeBaseConfig(binDir string) error {
	raw, err := json.Marshal(d.baseDeveloperCommand())
	if err != nil {
		return err
	}
	return configfile.Create(filepath.Join(binDir, "base.json"), append(raw, '\n'))
}

// prepareTools installs hb and hb-base and records base.json once per session.
func (d *developer) prepareTools() error {
	binDir := filepath.Join(d.dir, "bin")
	if err := hbclient.Install(binDir, d.Plan.Executable); err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(binDir, "base.json")); errors.Is(err, os.ErrNotExist) {
		return d.writeBaseConfig(binDir)
	} else if err != nil {
		return err
	}
	return nil
}

// workerEnvironment derives one delegated worker's environment from the main
// session: same gateway, ops, workspace and product settings, with a private
// HOME, brief and researcher revision.
func (d *developer) workerEnvironment(home, brief, folder, name, ops string) []string {
	skip := map[string]bool{"PATH": true, "HOME": true, "HB_BRIEF": true, "HB_WORKER": true,
		"HB_RESEARCHER": true, "HB_OPS": true, "HB_MODEL_KEY": true, "HB_ROOT_BRIEF": true, "HB_BIN": true}
	binDir := filepath.Join(d.dir, "bin")
	path := ""
	out := make([]string, 0, len(d.workerBaseEnv)+9)
	for _, kv := range d.workerBaseEnv {
		k, v, _ := strings.Cut(kv, "=")
		if skip[k] {
			if k == "PATH" {
				path = v
			}
			continue
		}
		out = append(out, kv)
	}
	if path == "" || path == "/no-tools" {
		path = binDir + ":/usr/bin:/bin"
	} else if !strings.HasPrefix(path+":", binDir+":") {
		path = binDir + ":" + path
	}
	out = append(out, "PATH="+path, "HOME="+home, "HB_BRIEF="+brief,
		"HB_WORKER="+name, "HB_RESEARCHER="+folder, "HB_OPS="+ops, "HB_MODEL_KEY="+d.workerKey,
		"HB_BIN="+binDir)
	if d.Plan.Method["name"] == "research-v2" {
		out = append(out, "HB_ROOT_BRIEF="+filepath.Join(d.dir, "rules.md"))
	}
	return out
}

// opEventSink records operations-server traffic into the session ledger.
func (d *developer) opEventSink(errCh chan<- error) func(opsserver.Event) {
	return func(ev opsserver.Event) {
		var rec event
		switch ev.Kind {
		case "op_refused":
			rec = event{"op_refused", Object{"id": ev.ID, "error": ev.Error}}
		case "op_request":
			args := ev.Args
			if args == nil {
				args = Object{}
			}
			rec = event{"op_request", Object{"id": ev.ID, "op": ev.Op, "args": args}}
		case "op_done":
			var problem any
			if !ev.OK && ev.Error != "" {
				problem = ev.Error
			}
			rec = event{"op_done", Object{"id": ev.ID, "op": ev.Op, "ok": ev.OK, "error": problem}}
		default:
			return
		}
		if err := d.append(rec); err != nil && errCh != nil {
			select {
			case errCh <- err:
			default:
			}
		}
	}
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
	if d.Plan != nil && d.Plan.IsBenchmark() {
		return d.launchBenchmarkDeveloper(child, key, stderr)
	}
	if d.Plan.Project.Developer.Product != "portable" || d.hasCustomResearcherStart() {
		return d.launchExternal(child, key, stderr)
	}
	binDir := filepath.Join(d.dir, "bin")
	cmd := exec.CommandContext(child, d.Plan.Executable, "_developer")
	cmd.Dir, cmd.Stderr = d.workspace, stderr
	env := []string{"PATH=/no-tools", "HB_MODEL_KEY=" + key, "HB_MODEL_URL=" + d.url, "HB_MODEL=" + d.Plan.Project.Developer.Model,
		"HB_OPS=@stdio", "HB_BRIEF=" + d.brief, "HB_TASKS=" + d.practiceDir(), "HB_WORKSPACE=" + d.workspace, "HB_MATERIALS=" + d.materials,
		"HB_BIN=" + binDir}
	if d.Plan.Method["name"] == "research-v2" {
		env = append(env, "HB_RESEARCHERS="+filepath.Join(d.State, "researcher/versions"),
			"HB_ROOT_BRIEF="+filepath.Join(d.dir, "rules.md"))
	}
	if d.researcher != "" {
		env = append(env, "HB_RESEARCHER="+d.researcherPath(d.researcher))
	}
	if d.disabledTool != "" {
		env = append(env, "HB_DISABLED_TOOL="+d.disabledTool)
	}
	d.workerBaseEnv = slices.Clone(env)
	d.workerOps = ""
	cmd.Env = env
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

func (d *developer) launchExternal(child context.Context, key string, stderr *os.File) (int, error) {
	binDir := filepath.Join(d.dir, "bin")
	if err := hbclient.Install(binDir, d.Plan.Executable); err != nil {
		return -1, err
	}
	if err := d.writeBaseConfig(binDir); err != nil {
		return -1, err
	}
	homeDir := filepath.Join(d.dir, "home")
	if err := os.MkdirAll(homeDir, 0700); err != nil {
		return -1, err
	}
	opsDir := filepath.Join(d.dir, "ops")
	d.slots = make(chan struct{}, d.Plan.Project.Limits.Parallel)
	d.scoreSlots = make(chan struct{}, scoreSlotCap(int(d.Plan.Project.Limits.Parallel)))
	d.batchesMu.Lock()
	d.batches = map[string]*practiceBatch{}
	d.batchesMu.Unlock()
	eventErrMu := make(chan error, 1)
	recordEvent := d.opEventSink(eventErrMu)
	srv := opsserver.NewDirServer(opsDir, d, opsserver.WithPollInterval(25*time.Millisecond), opsserver.WithEventSink(recordEvent))
	if err := srv.Start(child); err != nil {
		return -1, err
	}
	argv := d.developerCommand()
	cmd := exec.CommandContext(child, argv[0], argv[1:]...)
	cmd.Dir, cmd.Stderr = d.workspace, stderr
	env := []string{
		"PATH=" + binDir + ":/usr/bin:/bin",
		"HOME=" + homeDir,
		"HB_OPS=" + opsDir,
		"HB_MODEL_KEY=" + key,
		"HB_MODEL_URL=" + d.url,
		"HB_MODEL=" + d.Plan.Project.Developer.Model,
		"HB_BRIEF=" + d.brief,
		"HB_TASKS=" + d.practiceDir(),
		"HB_WORKSPACE=" + d.workspace,
		"HB_MATERIALS=" + d.materials,
		"HB_BIN=" + binDir,
	}
	product := d.Plan.Project.Developer.Product
	if d.Plan.Scenario != nil {
		env = scenarioDeveloperEnv(env, binDir, d.Plan.Scenario.Models)
		env = append(env, "HB_RECORDS="+filepath.Join(d.State, "dev"), "HB_VERSIONS="+d.versionPath(""), "HB_SANDBOX=local")
	} else if product != "portable" {
		env = append(env, "HB_DEVELOPER_RUNTIME="+d.Plan.Project.Station.Products[product].Path)
	}
	if d.Plan.Method["name"] == "research-v2" {
		env = append(env, "HB_RESEARCHERS="+filepath.Join(d.State, "researcher/versions"),
			"HB_ROOT_BRIEF="+filepath.Join(d.dir, "rules.md"))
	}
	if d.researcher != "" {
		env = append(env, "HB_RESEARCHER="+d.researcherPath(d.researcher))
	}
	if d.disabledTool != "" {
		env = append(env, "HB_DISABLED_TOOL="+d.disabledTool)
	}
	d.workerBaseEnv = slices.Clone(env)
	d.workerOps = opsDir
	cmd.Env = env
	if product == "portable" {
		briefFile, err := os.Open(d.brief)
		if err != nil {
			srv.Stop()
			return -1, err
		}
		defer briefFile.Close()
		cmd.Stdin = briefFile
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	startErr := cmd.Start()
	var waitErr error
	if startErr == nil {
		waitErr = cmd.Wait()
	}
	srv.Stop()
	batchErr := d.waitBatches()
	var evErr error
	select {
	case evErr = <-eventErrMu:
	default:
	}
	err := errors.Join(startErr, batchErr, evErr)
	if startErr != nil || cmd.ProcessState == nil {
		return -1, errors.Join(err, waitErr)
	}
	return cmd.ProcessState.ExitCode(), err
}

func (r *Runtime) develop() (workflow.Response, error) {
	var reply workflow.Response
	if err := r.recheck(); err != nil {
		return reply, err
	}
	if r.Plan != nil && r.Plan.IsBenchmark() {
		if err := verifyLiveBenchmarkConformance(r.Plan); err != nil {
			return reply, err
		}
	}
	d := developer{Runtime: r}
	if sr, ok := r.Plan.Inputs["study_round"].(Object); ok {
		if tool, ok := sr["tool"].(string); ok && sr["arm"] == "without" {
			d.disabledTool = tool
		}
	}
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
	if dev, ok := r.Plan.Inputs["limits"].(Object)["dev_seconds"].(float64); ok {
		d.remaining = dev - d.used
	} else {
		d.remaining = math.Inf(1)
	}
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
	devBackend := "trusted-native"
	devIsolation := false
	devNetwork := "host"
	if r.Plan != nil && r.Plan.IsBenchmark() {
		devBackend = r.Plan.Project.RoleBackend("developer")
		if devBackend == "docker" {
			devIsolation = true
			devNetwork = "none"
		}
	}
	started := Object{"session": d.id, "sandbox": devBackend, "brief_sha256": hash, "command": d.developerCommand(), "model": model, "remaining_seconds": finiteOrNil(d.remaining)}
	if d.researcher != "" {
		started["researcher"] = d.researcher
	}
	if sr, ok := r.Plan.Inputs["study_round"].(Object); ok && sr["tool"] != nil {
		if d.disabledTool != "" {
			started["disabled_tool"] = d.disabledTool
		} else {
			started["disabled_tool"] = nil
		}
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
	record := Object{"session": d.id, "backend": devBackend, "isolation": devIsolation, "network": devNetwork, "agent_result": result, "seconds": elapsed, "usage": usage}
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
	if _, perr := d.IngestProposal(d.workspace, d.id, d.dir); perr != nil {
		return reply, perr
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
