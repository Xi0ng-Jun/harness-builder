package experiment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/executor"
	"harness-builder/internal/gateway"
	"harness-builder/internal/hbclient"
	"harness-builder/internal/identity"
	"harness-builder/internal/opsserver"
	"harness-builder/internal/portable"
	"harness-builder/internal/products"
)

type benchAttemptKey struct{}

type runLifecycleHooks struct {
	onLaunchIntent func() error
	onAgentStart   func(fact *StartFact) error // may refine StartedAt (injected test clock) before it is persisted
	onSubSaved     func(sub *benchmark.SubmissionManifest, execRes executor.Result, subErr error) error
	onScoreSaved   func(g *benchmark.Grade, gradeDigest string, invalid Object) error
}

type benchAttemptCtx struct {
	runUID string
	solver *benchmarkSolverSpec
	hooks  *runLifecycleHooks
}

// benchmarkSolverSpec is an immutable per-run/per-arm solver configuration.
// Concurrent arms in a multi-product comparison each hold their own spec so
// Plan.Project.Agent is never mutated.
type benchmarkSolverSpec struct {
	ProductID      string   `json:"product_id"`
	BaseProduct    string   `json:"base_product"`
	Model          string   `json:"model"`
	Settings       Object   `json:"settings"`
	Entrypoint     []string `json:"entrypoint,omitempty"`
	FileCommand    []string `json:"file_command,omitempty"`
	RuntimeDir     string   `json:"-"`
	ConfigPath     string   `json:"-"`
	Image          string   `json:"image,omitempty"`
	ProgramArgs    []string `json:"program_args,omitempty"`
	ProgramEnv     Object   `json:"program_env,omitempty"`
	PythonPath     string   `json:"python_path,omitempty"`
	EditablePrompt string   `json:"editable_prompt,omitempty"`
}

var benchPackCache sync.Map // clean pack dir -> *benchmark.Pack

func (r *Runtime) benchmarkPack() (*benchmark.Pack, error) {
	candidates := []string{}
	if r.scene != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(r.scene), "pack"))
	}
	if r.State != "" {
		candidates = append(candidates, filepath.Join(r.State, "frozen", "pack"))
	}
	for _, cand := range candidates {
		clean := filepath.Clean(cand)
		if info, err := os.Stat(clean); err == nil && info.IsDir() {
			if cached, ok := benchPackCache.Load(clean); ok {
				return cached.(*benchmark.Pack), nil
			}
			pk, err := benchmark.LoadPack(clean)
			if err != nil {
				return nil, err
			}
			if r.Plan != nil && r.Plan.Project != nil && r.Plan.Project.Pack != nil {
				if pk.Lock.PackID != r.Plan.Project.Pack.Lock.PackID {
					return nil, errors.New("PLAN_CHANGED: frozen pack differs from approved plan")
				}
			}
			benchPackCache.Store(clean, pk)
			return pk, nil
		}
	}
	if r.Plan != nil && r.Plan.Project != nil && r.Plan.Project.Pack != nil {
		return r.Plan.Project.Pack, nil
	}
	return nil, errors.New("PACK_INVALID: benchmark pack is not loaded")
}

func coerceBenchSettings(baseProd string, raw map[string]string) (Object, error) {
	if len(raw) == 0 || !products.Builtin(baseProd) {
		out := Object{}
		for k, v := range raw {
			out[k] = v
		}
		return out, nil
	}
	desc, err := products.Lookup(baseProd)
	if err != nil {
		return nil, err
	}
	out := Object{}
	for k, v := range raw {
		rule, ok := desc.Settings[k]
		if !ok {
			return nil, fmt.Errorf("BENCHMARK_CONFIG: unknown setting %q for product %s", k, baseProd)
		}
		if rule.Type == "positive_integer" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("BENCHMARK_CONFIG: setting %q for product %s must be a positive integer", k, baseProd)
			}
			out[k] = n
		} else {
			out[k] = v
		}
	}
	return out, nil
}

func (r *Runtime) defaultBenchmarkSolverSpec() (*benchmarkSolverSpec, error) {
	p := r.Plan.Project
	prodID := p.Agent.Product
	if prodID == "" {
		if p.FileProgram() {
			prodID = "hb-file-program"
		} else {
			prodID = p.BenchmarkSolverBaseProduct()
		}
	}
	return r.resolveBenchmarkSolverSpec(prodID, "")
}

func (r *Runtime) resolveBenchmarkSolverSpec(productID, frozenRoot string) (*benchmarkSolverSpec, error) {
	p := r.Plan.Project
	spec := &benchmarkSolverSpec{
		ProductID: productID,
		Model:     p.Agent.Model,
		Settings:  Object{},
	}
	if cfg := p.RoleConfig("solver"); cfg != nil {
		spec.Image = cfg.Image
	}

	if p.Benchmark != nil {
		if bp, ok := p.Benchmark.Products[productID]; ok {
			spec.BaseProduct = bp.Product
			spec.Entrypoint = slices.Clone(bp.Entrypoint)
			if bp.Image != "" {
				spec.Image = bp.Image
			}
			coerced, err := coerceBenchSettings(bp.Product, bp.Settings)
			if err != nil {
				return nil, err
			}
			spec.Settings = coerced
			if bp.Config != "" {
				if frozenRoot != "" {
					cand := filepath.Join(frozenRoot, "products", productID, "config")
					if _, err := os.Stat(cand); err == nil {
						spec.ConfigPath = cand
					}
				}
				if spec.ConfigPath == "" {
					spec.ConfigPath = filepath.Join(p.Root, filepath.Clean(bp.Config))
				}
			}
			return r.populateSolverRuntime(spec, frozenRoot)
		}
	}

	defaultBase := p.BenchmarkSolverBaseProduct()
	matchesDefault := productID == "" ||
		productID == p.Agent.Product ||
		productID == defaultBase ||
		(p.FileProgram() && productID == "hb-file-program")
	if !matchesDefault {
		return nil, fmt.Errorf("COMPARISON_INVALID: unapproved solver product %q", productID)
	}
	if len(p.Agent.Settings) > 0 {
		spec.Settings = maps.Clone(p.Agent.Settings)
	}
	spec.BaseProduct = defaultBase
	if p.FileProgram() {
		spec.BaseProduct = "hb-file-program"
		spec.FileCommand = slices.Clone(p.Agent.Command)
	} else if defaultBase == "" {
		spec.ProgramArgs = slices.Clone(p.ProgramArgs())
		spec.ProgramEnv = maps.Clone(p.Agent.Env)
		spec.PythonPath = p.Interpreter.Path
		if len(p.Agent.Editable) > 0 {
			spec.EditablePrompt = filepath.Clean(p.Agent.Editable[0])
		}
	}
	return r.populateSolverRuntime(spec, frozenRoot)
}

func (r *Runtime) populateSolverRuntime(spec *benchmarkSolverSpec, frozenRoot string) (*benchmarkSolverSpec, error) {
	p := r.Plan.Project
	switch {
	case products.Builtin(spec.BaseProduct):
		if prod, ok := p.Station.Products[spec.BaseProduct]; ok && prod.Path != "" {
			spec.RuntimeDir = prod.Path
		}
	case spec.BaseProduct == "hb-file-program" || spec.BaseProduct == "":
		if frozenRoot != "" {
			cand := filepath.Join(frozenRoot, "products", spec.ProductID, "runtime")
			if info, err := os.Stat(cand); err == nil && info.IsDir() {
				spec.RuntimeDir = cand
				return spec, nil
			}
		}
		if r.scene != "" {
			cand := filepath.Join(r.scene, "runtime")
			if info, err := os.Stat(cand); err == nil && info.IsDir() {
				spec.RuntimeDir = cand
				return spec, nil
			}
		}
		// Stage ONLY declared Agent.Runtime + Agent.Files (never expose project root or packs!).
		if r.State != "" && r.Plan != nil && p.Agent.Runtime != "" && p.Agent.Runtime != "@portable" {
			cleanID := spec.ProductID
			if cleanID == "" {
				cleanID = "default"
			}
			stageDir := filepath.Join(r.State, "staged-runtime", cleanID)
			if info, err := os.Stat(stageDir); err == nil && info.IsDir() {
				spec.RuntimeDir = stageDir
				return spec, nil
			}
			ok, err := r.Plan.StageAgentRuntime(stageDir)
			if err != nil {
				return nil, err
			}
			if ok {
				spec.RuntimeDir = stageDir
			}
		}
	}
	return spec, nil
}

func (r *Runtime) solverRulesForSpec(spec *benchmarkSolverSpec) ([]gateway.Rule, error) {
	if spec == nil {
		return r.solverRules(r.Plan.Project.Agent.Model)
	}
	if products.Builtin(spec.BaseProduct) {
		desc, err := products.Lookup(spec.BaseProduct)
		if err != nil {
			return nil, err
		}
		paths, expected, names, err := products.ExpectedRules(spec.Model, spec.Settings, desc.Settings)
		if err != nil {
			return nil, err
		}
		rules := make([]gateway.Rule, 0, len(paths))
		for _, path := range paths {
			rules = append(rules, gateway.Rule{Name: names[path], Path: path, Value: expected[path]})
		}
		return rules, nil
	}
	if spec.Model == "" {
		return nil, nil
	}
	return []gateway.Rule{{Name: "model", Path: "model", Value: spec.Model}}, nil
}

func createShortLease(ctx context.Context, proxy *gateway.Gateway, key string) (*gateway.Lease, string, func(), error) {
	parent, err := os.MkdirTemp("/tmp", "hbl-")
	if err != nil {
		return nil, "", nil, err
	}
	if err := os.Chmod(parent, 0o700); err != nil {
		os.RemoveAll(parent)
		return nil, "", nil, err
	}
	leaseDir := filepath.Join(parent, "l")
	lease, err := proxy.LeaseUnix(ctx, leaseDir, key)
	if err != nil {
		os.RemoveAll(parent)
		return nil, "", nil, err
	}
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_ = lease.Close()
			_ = os.RemoveAll(parent)
		})
	}
	return lease, leaseDir, cleanup, nil
}

func resolveLocalImageID(ctx context.Context, role, image string) (string, string, error) {
	dockerBin, err := exec.LookPath("docker")
	if err != nil {
		return "", "", fmt.Errorf("DOCKER_UNAVAILABLE: %s requires docker backend, but docker CLI was not found on PATH: %w", role, err)
	}
	if strings.TrimSpace(image) == "" {
		return "", "", fmt.Errorf("RUNTIME_CONFIG: runtime.%s.image is required for docker", role)
	}
	cmd := exec.CommandContext(ctx, dockerBin, "image", "inspect", "--format", "{{.Id}}", image)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", "", fmt.Errorf("DOCKER_UNAVAILABLE: %s docker image %s unavailable locally (%v): %s", role, image, err, strings.TrimSpace(string(out)))
	}
	resolved := strings.TrimSpace(string(out))
	if !strings.HasPrefix(resolved, "sha256:") || len(resolved) != 71 {
		return "", "", fmt.Errorf("DOCKER_UNAVAILABLE: %s docker image %s resolved to invalid ID %q", role, image, resolved)
	}
	return dockerBin, resolved, nil
}

func replicateWritableTree(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil || rel == "." {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type().IsRegular():
			return copyRegularWritable(path, target)
		case d.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		default:
			return fmt.Errorf("COPY_REFUSED: unsupported entry %s", path)
		}
	})
}

func copyRegularWritable(src, dst string) error {
	in, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("COPY_REFUSED: %s is not a regular file", src)
	}
	mode := os.FileMode(0o644)
	if info.Mode().Perm()&0o111 != 0 {
		mode = 0o755
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(mode)
	}
	return errors.Join(err, out.Close())
}

// stageHostBin prepares a clean bin directory with hb-host (symlink on native,
// regular file copy for docker bind-mounting) plus optional hb/hb-base links.
func stageHostBin(exe, binDir string, copyBinary, withDevShims bool) (string, error) {
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		return "", err
	}
	hostDst := filepath.Join(binDir, "hb-host")
	absExe, err := filepath.Abs(exe)
	if err != nil {
		return "", err
	}
	if copyBinary {
		if err := copyRegularWritable(absExe, hostDst); err != nil {
			return "", err
		}
		if err := os.Chmod(hostDst, 0o755); err != nil {
			return "", err
		}
	} else {
		if err := os.Symlink(absExe, hostDst); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
	}
	if withDevShims {
		for _, name := range []string{"hb", "hb-base"} {
			linkPath := filepath.Join(binDir, name)
			_ = os.Remove(linkPath)
			if err := os.Symlink("hb-host", linkPath); err != nil {
				return "", err
			}
		}
	}
	return hostDst, nil
}

func parseEnvMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, kv := range stripExamEnv(env) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

func hiddenPackPaths(pack *benchmark.Pack, stateDir string) []string {
	hidden := []string{pack.AdapterDir()}
	if stateDir != "" {
		hidden = append(hidden,
			filepath.Join(stateDir, "ledger"),
			filepath.Join(stateDir, "private-scoring"),
			filepath.Join(stateDir, "sessions"),
		)
	}
	for _, t := range pack.Tasks() {
		if tp, err := pack.TaskPaths(t.ID); err == nil {
			hidden = append(hidden, tp.Private)
			if tp.Reference != "" {
				hidden = append(hidden, tp.Reference)
			}
			if tp.Wrong != "" {
				hidden = append(hidden, tp.Wrong)
			}
		}
	}
	return hidden
}

func (r *Runtime) benchmarkWorker(ctx context.Context, dir, op, task string, seconds float64, env []string, onFinish func(start, end time.Time), args ...string) (Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pack, err := r.benchmarkPack()
	if err != nil {
		return nil, err
	}
	vars := parseEnvMap(env)
	timeout := time.Duration(seconds * float64(time.Second))
	switch op {
	case "run":
		return r.benchmarkRunSolver(ctx, pack, dir, task, timeout, vars, onFinish)
	case "score":
		return r.benchmarkScore(ctx, pack, dir, task, timeout, vars)
	case "enter":
		return r.benchmarkEnter(ctx, pack, dir, task, timeout, vars, args)
	case "invalid":
		return r.benchmarkInvalid(pack, dir, task, vars)
	default:
		return nil, fmt.Errorf("unknown benchmark worker operation %q", op)
	}
}

func (r *Runtime) benchmarkRunSolver(ctx context.Context, pack *benchmark.Pack, dir, task string, timeout time.Duration, vars map[string]string, onFinish func(start, end time.Time)) (Object, error) {
	var actx benchAttemptCtx
	if v, ok := ctx.Value(benchAttemptKey{}).(benchAttemptCtx); ok {
		actx = v
	}
	solverSpec := actx.solver
	var err error
	if solverSpec == nil {
		solverSpec, err = r.defaultBenchmarkSolverSpec()
		if err != nil {
			return nil, err
		}
	}
	backendName := r.Plan.Project.RoleBackend("solver")
	if backendName != benchmark.BackendDocker && os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return nil, errors.New("TRUSTED_NATIVE_REQUIRED: Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.")
	}
	tp, err := pack.TaskPaths(task)
	if err != nil {
		return nil, err
	}
	baseHash, err := pack.BaselineHash(task)
	if err != nil {
		return nil, err
	}

	outFile, err := os.OpenFile(filepath.Join(dir, "run.stdout"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer outFile.Close()
	errFile, err := os.OpenFile(filepath.Join(dir, "run.stderr"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer errFile.Close()

	logsDir := filepath.Join(dir, "out", "logs")
	publicDir := filepath.Join(dir, "public")
	scratchDir := filepath.Join(dir, "scratch")
	workDir := filepath.Join(dir, ".workdir")
	binDir := filepath.Join(dir, ".bin-ro")
	homeDir := filepath.Join(scratchDir, "home")
	tmpDir := filepath.Join(scratchDir, "tmp")
	defer func() {
		for _, p := range []string{scratchDir, workDir, binDir} {
			makeWritableTreeLocal(p)
			_ = os.RemoveAll(p)
		}
	}()
	for _, d := range []string{logsDir, publicDir, homeDir, tmpDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	if err := replicateWritableTree(tp.Workspace, workDir); err != nil {
		return nil, err
	}
	instrHost := filepath.Join(publicDir, "instruction.md")
	if err := copyRegularWritable(tp.Instruction, instrHost); err != nil {
		return nil, err
	}
	instrIn, err := os.Open(instrHost)
	if err != nil {
		return nil, err
	}
	defer instrIn.Close()

	modelKey := vars["HB_MODEL_KEY"]
	lease, leaseDir, closeLease, err := createShortLease(ctx, r.proxy, modelKey)
	if err != nil {
		return nil, err
	}
	defer closeLease()

	startWindow := time.Now()
	finishedOnce := false
	finishWindow := func(s, e time.Time) {
		if !finishedOnce {
			finishedOnce = true
			if onFinish != nil {
				onFinish(s, e)
			}
		}
	}
	defer func() { finishWindow(startWindow, time.Now()) }()

	isDocker := backendName == benchmark.BackendDocker
	if _, err := stageHostBin(r.Plan.Executable, binDir, isDocker, false); err != nil {
		return nil, err
	}

	spec, markerHost, err := r.buildSolverExecSpec(ctx, pack, solverSpec, backendName, dir, actx.runUID, vars, lease, leaseDir, workDir, logsDir, publicDir, scratchDir, binDir, instrIn, outFile, errFile, timeout)
	if err != nil {
		return nil, err
	}
	execBackend, err := executor.ForBackend(backendName)
	if err != nil {
		return nil, err
	}
	prep, err := execBackend.Prepare(ctx, spec)
	if err != nil {
		return nil, err
	}
	defer prep.Close(ctx)

	if actx.hooks != nil && actx.hooks.onLaunchIntent != nil {
		if err := actx.hooks.onLaunchIntent(); err != nil {
			return nil, err
		}
	}
	return r.executePreparedSolver(ctx, pack, tp.Workspace, baseHash, workDir, dir, markerHost, solverSpec, backendName, isDocker, vars["HB_NO_MODEL"] == "1", spec, prep, actx, closeLease, finishWindow)
}

func (r *Runtime) buildSolverExecSpec(
	ctx context.Context, pack *benchmark.Pack, solverSpec *benchmarkSolverSpec, backendName, dir, runUID string,
	vars map[string]string, lease *gateway.Lease, leaseDir, workDir, logsDir, publicDir, scratchDir, binDir string,
	stdin io.Reader, stdout, stderr io.Writer, timeout time.Duration,
) (executor.Spec, string, error) {
	isDocker := backendName == benchmark.BackendDocker
	harnessHost := vars["HB_HARNESS"]
	markerHost := filepath.Join(logsDir, "agent_started.json")

	targetWork := workDir
	targetHarness := harnessHost
	targetPublic := publicDir
	targetLogs := logsDir
	targetHome := filepath.Join(scratchDir, "home")
	targetTmp := filepath.Join(scratchDir, "tmp")
	targetBin := binDir
	targetSock := lease.Path()
	targetMarker := markerHost
	targetRuntime := solverSpec.RuntimeDir
	targetConfig := solverSpec.ConfigPath

	var mounts []executor.Mount
	var dockerBin, imageID string
	var cpus float64
	var memMiB, pids int64

	if isDocker {
		var err error
		dockerBin, imageID, err = resolveLocalImageID(ctx, "solver", solverSpec.Image)
		if err != nil {
			return executor.Spec{}, "", err
		}
		targetWork = "/work"
		targetHarness = "/hb/harness"
		targetPublic = "/hb/public"
		targetLogs = "/hb/logs"
		targetHome = "/hb/scratch/home"
		targetTmp = "/tmp"
		targetBin = "/hb/bin"
		targetSock = "/hb/lease/model.sock"
		targetMarker = "/hb/logs/agent_started.json"
		mounts = []executor.Mount{
			{Source: workDir, Target: "/work", ReadOnly: false},
			{Source: harnessHost, Target: "/hb/harness", ReadOnly: true},
			{Source: publicDir, Target: "/hb/public", ReadOnly: true},
			{Source: logsDir, Target: "/hb/logs", ReadOnly: false},
			{Source: scratchDir, Target: "/hb/scratch", ReadOnly: false},
			{Source: binDir, Target: "/hb/bin", ReadOnly: true},
			{Source: leaseDir, Target: "/hb/lease", ReadOnly: true},
		}
		if solverSpec.RuntimeDir != "" {
			targetRuntime = "/hb/runtime"
			mounts = append(mounts, executor.Mount{Source: solverSpec.RuntimeDir, Target: "/hb/runtime", ReadOnly: true})
		}
		if solverSpec.ConfigPath != "" {
			info, err := os.Stat(solverSpec.ConfigPath)
			if err != nil {
				return executor.Spec{}, "", err
			}
			if info.IsDir() {
				targetConfig = "/hb/config"
				mounts = append(mounts, executor.Mount{Source: solverSpec.ConfigPath, Target: "/hb/config", ReadOnly: true})
			} else {
				cfgStage := filepath.Join(publicDir, "product_config")
				if err := copyRegularWritable(solverSpec.ConfigPath, cfgStage); err != nil {
					return executor.Spec{}, "", err
				}
				targetConfig = "/hb/public/product_config"
			}
		}
		cfg := r.Plan.Project.RoleConfig("solver")
		cpus, memMiB, pids = 1, 1024, 128
		if cfg != nil {
			if cfg.CPUs > 0 {
				cpus = cfg.CPUs
			}
			if cfg.MemoryMiB > 0 {
				memMiB = cfg.MemoryMiB
			}
			if cfg.PIDs > 0 {
				pids = cfg.PIDs
			}
		}
	}

	targetInstr := filepath.Join(targetPublic, "instruction.md")
	targetHostExe := filepath.Join(targetBin, "hb-host")
	hostPath := os.Getenv("PATH")
	if isDocker || hostPath == "" {
		hostPath = "/usr/local/bin:/usr/bin:/bin"
	}
	env := []string{
		"HOME=" + targetHome,
		"TMPDIR=" + targetTmp,
		"PATH=" + targetBin + ":" + hostPath,
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"PYTHONNOUSERSITE=1",
		"PYTHONUTF8=1",
		"PYTHONDONTWRITEBYTECODE=1",
		"HB_HARNESS=" + targetHarness,
		"HB_INSTRUCTION=" + targetInstr,
		"HB_LOGS=" + targetLogs,
		"HB_MODEL=" + solverSpec.Model,
		"HB_MODEL_KEY=" + vars["HB_MODEL_KEY"],
	}
	if vars["HB_NO_MODEL"] == "1" {
		env = append(env, "HB_NO_MODEL=1")
	}
	if targetConfig != "" {
		env = append(env, "HB_PRODUCT_CONFIG="+targetConfig)
	}

	innerArgv, extraEnv, err := buildSolverInnerArgv(solverSpec, pack, harnessHost, publicDir, targetHarness, targetPublic, targetRuntime, targetConfig, targetInstr, targetHostExe, vars["HB_MODEL_KEY"])
	if err != nil {
		return executor.Spec{}, "", err
	}
	env = append(env, extraEnv...)

	argv := append([]string{targetHostExe, "_bridge", "--socket", targetSock, "--marker", targetMarker, "--"}, innerArgv...)
	runID := filepath.Base(dir)
	if runUID != "" {
		runID = strings.ReplaceAll(runUID, "/", "-")
	}
	protected := []string{pack.Root, pack.DataDir()}
	if r.Plan.Project != nil && r.Plan.Project.Root != "" {
		protected = append(protected, r.Plan.Project.Root)
	}
	spec := executor.Spec{
		ID:        runID,
		Role:      "solver",
		Backend:   backendName,
		ImageID:   imageID,
		WorkDir:   targetWork,
		Argv:      argv,
		Env:       env,
		Mounts:    mounts,
		CPUs:      cpus,
		MemoryMiB: memMiB,
		PIDs:      pids,
		Timeout:   timeout,
		Stdin:     stdin,
		Stdout:    stdout,
		Stderr:    stderr,
		StateDir:  r.State,
		Owner:     "hb-solver",
		DockerBin: dockerBin,
		Policy: executor.MountPolicy{
			Protected:     protected,
			Hidden:        hiddenPackPaths(pack, r.State),
			WritableRoots: []string{filepath.Join(dir, "out"), scratchDir, dir},
		},
	}
	return spec, markerHost, nil
}

func buildSolverInnerArgv(
	solverSpec *benchmarkSolverSpec, pack *benchmark.Pack,
	harnessHost, publicDir, targetHarness, targetPublic, targetRuntime, targetConfig, targetInstr, targetHostExe, modelKey string,
) ([]string, []string, error) {
	var extraEnv []string
	replaceTokens := func(in []string) []string {
		out := make([]string, 0, len(in))
		for _, a := range in {
			if a == "{stdin}" || a == "{stdout}" {
				continue
			}
			a = strings.ReplaceAll(a, "{harness}", targetHarness)
			a = strings.ReplaceAll(a, "{config}", targetConfig)
			a = strings.ReplaceAll(a, "{instruction}", targetInstr)
			a = strings.ReplaceAll(a, "{input}", targetInstr)
			if solverSpec.EditablePrompt != "" {
				a = strings.ReplaceAll(a, "{prompt}", filepath.Join(targetHarness, solverSpec.EditablePrompt))
			}
			out = append(out, a)
		}
		return out
	}

	if len(solverSpec.Entrypoint) > 0 {
		argv := replaceTokens(solverSpec.Entrypoint)
		if !filepath.IsAbs(argv[0]) && strings.ContainsRune(argv[0], '/') {
			if targetRuntime != "" {
				argv[0] = filepath.Join(targetRuntime, filepath.Clean(argv[0]))
			} else {
				argv[0] = filepath.Join(targetHarness, filepath.Clean(argv[0]))
			}
		}
		if targetRuntime != "" {
			extraEnv = append(extraEnv, "HB_PRODUCT_RUNTIME="+targetRuntime)
		}
		return argv, extraEnv, nil
	}

	switch {
	case solverSpec.BaseProduct == "portable":
		extraEnv = append(extraEnv, "HB_SUBMISSION_KIND="+pack.Manifest.Submission.Kind)
		if pack.Manifest.Submission.Kind == "file" && len(pack.Manifest.Submission.Paths) == 1 {
			extraEnv = append(extraEnv, "HB_SUBMISSION_SINGLE_FILE="+pack.Manifest.Submission.Paths[0])
		}
		return []string{targetHostExe, "_benchmark-solver"}, extraEnv, nil

	case products.Builtin(solverSpec.BaseProduct):
		settingsDoc := Object{"model": solverSpec.Model, "settings": solverSpec.Settings}
		if settingsDoc["settings"] == nil {
			settingsDoc["settings"] = Object{}
		}
		raw, err := json.Marshal(settingsDoc)
		if err != nil {
			return nil, nil, err
		}
		settingsHost := filepath.Join(publicDir, "product_settings.json")
		if err := os.WriteFile(settingsHost, append(raw, '\n'), 0o644); err != nil {
			return nil, nil, err
		}
		targetSettings := filepath.Join(targetPublic, "product_settings.json")
		extraEnv = append(extraEnv,
			"HB_HOST="+targetHostExe,
			"HB_PRODUCT_SETTINGS="+targetSettings,
		)
		if targetRuntime != "" {
			extraEnv = append(extraEnv, "HB_PRODUCT_RUNTIME="+targetRuntime)
		}
		startHost := filepath.Join(harnessHost, "start")
		if info, err := os.Stat(startHost); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
			return []string{filepath.Join(targetHarness, "start")}, extraEnv, nil
		}
		return []string{targetHostExe, "_launch", solverSpec.BaseProduct}, extraEnv, nil

	case solverSpec.BaseProduct == "hb-file-program" && len(solverSpec.FileCommand) > 0:
		cmd0 := solverSpec.FileCommand[0]
		if !filepath.IsAbs(cmd0) && targetRuntime != "" {
			cmd0 = filepath.Join(targetRuntime, filepath.Clean(cmd0))
		}
		argv := append([]string{cmd0}, replaceTokens(solverSpec.FileCommand[1:])...)
		if targetRuntime != "" {
			extraEnv = append(extraEnv, "HB_PRODUCT_RUNTIME="+targetRuntime)
		}
		return argv, extraEnv, nil

	default:
		py := solverSpec.PythonPath
		if py == "" {
			py = "python3"
		}
		entry := filepath.Join(targetRuntime, "program.py")
		argv := append([]string{py, "-B", entry}, replaceTokens(solverSpec.ProgramArgs)...)
		if alias, ok := solverSpec.ProgramEnv["key"].(string); ok && alias != "" {
			extraEnv = append(extraEnv, alias+"="+modelKey)
		}
		if alias, ok := solverSpec.ProgramEnv["model"].(string); ok && alias != "" {
			extraEnv = append(extraEnv, alias+"="+solverSpec.Model)
		}
		if alias, ok := solverSpec.ProgramEnv["url"].(string); ok && alias != "" && alias != "HB_MODEL_URL" {
			wrapped := append([]string{"/bin/sh", "-c", `export ` + alias + `="$HB_MODEL_URL"; exec "$@"`, "--"}, argv...)
			return wrapped, extraEnv, nil
		}
		return argv, extraEnv, nil
	}
}

func (r *Runtime) executePreparedSolver(
	ctx context.Context, pack *benchmark.Pack, baseWorkspace, baseHash, workDir, dir, markerHost string,
	solverSpec *benchmarkSolverSpec, backendName string, isDocker, noModel bool,
	spec executor.Spec, prep executor.Prepared, actx benchAttemptCtx,
	closeLease func(), finishWindow func(time.Time, time.Time),
) (Object, error) {
	// One StartFact, resolved from the bridge marker on the host monotonic
	// timeline, is the single source for agent_started everywhere below.
	anchor := newStartAnchor()
	var agentStarted bool
	fact := StartFact{State: StartLaunchIntent, ClockSource: "unconfirmed"}

	execRes, runErr := prep.Run(ctx, func(_ time.Time) error {
		waitLimit := min(10*time.Second, max(100*time.Millisecond, spec.Timeout))
		fact = WaitStartFact(ctx, markerHost, waitLimit, anchor)
		switch fact.State {
		case StartAgentStarted:
		case StartNotStarted:
			fact.ClockSource = "not_started_bridge_marker"
			return fmt.Errorf("%w: %s", executor.ErrNotStarted, fact.Error)
		default:
			fact.ClockSource = "unconfirmed_no_bridge_marker"
			return fmt.Errorf("%w: %s", executor.ErrStartUnconfirmed, fact.Error)
		}
		agentStarted = true
		if actx.hooks != nil && actx.hooks.onAgentStart != nil {
			return actx.hooks.onAgentStart(&fact)
		}
		return nil
	})
	var agentStartedAt time.Time
	if agentStarted {
		agentStartedAt = fact.StartedAt
	}
	bridgeUTC, clockSource := fact.BridgeUTC, fact.ClockSource

	_ = prep.Close(ctx)
	closeLease()

	startWin := execRes.Started
	endWin := execRes.Ended
	if startWin.IsZero() {
		startWin = time.Now()
	}
	if endWin.IsZero() {
		endWin = time.Now()
	}
	// The gateway seal window opens at the recorded agent start when it is
	// on the host timeline inside the process window (requests cannot
	// precede the child); otherwise at the process start.
	sealStart := startWin
	if agentStarted && fact.ClockSource == "host_monotonic+bridge_marker" && !fact.StartedAt.Before(startWin) && !fact.StartedAt.After(endWin) {
		sealStart = fact.StartedAt
	}
	finishWindow(sealStart, endWin)

	elapsed := math.RoundToEven(endWin.Sub(startWin).Seconds()*1000) / 1000
	if elapsed < 0 {
		elapsed = 0
	}
	var errVal any
	if runErr != nil && !execRes.TimedOut {
		errVal = runErr.Error()
	}
	result := Object{
		"started":   startWin.UTC().Format(stamp),
		"timed_out": execRes.TimedOut,
		"error":     errVal,
		"exit_code": execRes.ExitCode,
		"seconds":   elapsed,
	}

	var cleanupEv any
	if ev, ok := prep.(executor.Evidencer); ok {
		cleanupEv = ev.Evidence()
	}
	execDoc := Object{
		"schema":             1,
		"run":                filepath.Base(dir),
		"run_uid":            actx.runUID,
		"product":            solverSpec.ProductID,
		"base_product":       solverSpec.BaseProduct,
		"backend":            backendName,
		"isolation_passed":   isDocker,
		"agent_started":      agentStarted,
		"agent_started_at":   formatTimeOrNil(agentStartedAt),
		"agent_started_utc":  emptyToNil(bridgeUTC),
		"clock_source":       clockSource,
		"start_state":        string(fact.State),
		"agent_pid":          zeroToNil(fact.PID),
		"bridge_pid":         zeroToNil(fact.BridgePID),
		"agent_mono_ns":      zeroToNil(fact.MonoNS),
		"start_error":        emptyToNil(fact.Error),
		"process_started_at": startWin.UTC().Format(time.RFC3339Nano),
		"process_ended_at":   endWin.UTC().Format(time.RFC3339Nano),
		"elapsed_seconds":    elapsed,
		"exit_code":          execRes.ExitCode,
		"timed_out":          execRes.TimedOut,
		"error":              errVal,
		"spec":               spec.Redacted(),
		"cleanup":            cleanupEv,
	}
	if wDoc, wErr := wire(execDoc); wErr == nil {
		_ = storeReplace(filepath.Join(dir, "execution.json"), wDoc)
	}

	metaDoc := Object{
		"backend":           backendName,
		"isolation_passed":  isDocker || products.Builtin(solverSpec.BaseProduct),
		"agent_started":     agentStarted,
		"model":             solverSpec.Model,
		"settings":          solverSpec.Settings,
		"timed_out":         execRes.TimedOut,
		"elapsed_seconds":   elapsed,
		"exit_code":         execRes.ExitCode,
		"collection_status": "not_started",
	}
	if runErr != nil && !execRes.TimedOut && ctx.Err() == nil {
		_ = storeReplace(filepath.Join(dir, "out", "meta.json"), metaDoc)
		return result, runErr
	}
	if ctx.Err() != nil {
		_ = storeReplace(filepath.Join(dir, "out", "meta.json"), metaDoc)
		return result, ctx.Err()
	}

	var captured *benchmark.SubmissionManifest
	var capErr error
	if agentStarted {
		captured, capErr = benchmark.Capture(baseWorkspace, workDir, filepath.Join(dir, "submission"), pack.Manifest.Submission, baseHash)
		var subErr *benchmark.SubmissionError
		if errors.As(capErr, &subErr) {
			metaDoc["collection_status"] = "failed"
			metaDoc["collection_error"] = subErr.Error()
			_ = storeReplace(filepath.Join(dir, "submission_error.json"), Object{
				"code":   subErr.Code,
				"path":   subErr.Path,
				"detail": subErr.Detail,
				"error":  subErr.Error(),
			})
		} else if capErr != nil {
			metaDoc["collection_status"] = "failed"
			metaDoc["collection_error"] = capErr.Error()
			_ = storeReplace(filepath.Join(dir, "out", "meta.json"), metaDoc)
			return result, capErr
		} else if captured.Empty {
			metaDoc["collection_status"] = "missing"
		} else {
			metaDoc["collection_status"] = "collected"
		}
		if capErr == nil {
			_ = replicateWritableTree(filepath.Join(dir, "submission"), filepath.Join(dir, "out", "submission"))
		}
	}
	if err := storeReplace(filepath.Join(dir, "out", "meta.json"), metaDoc); err != nil {
		return result, err
	}
	if actx.hooks != nil && actx.hooks.onSubSaved != nil {
		if err := actx.hooks.onSubSaved(captured, execRes, capErr); err != nil {
			return result, err
		}
	}
	return result, ctx.Err()
}

func formatTimeOrNil(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func emptyToNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (r *Runtime) benchmarkVerifierRunner(ctx context.Context) (benchmark.Runner, error) {
	backend := r.Plan.Project.RoleBackend("verifier")
	switch backend {
	case benchmark.BackendTrustedNative, benchmark.BackendOfficialRunner:
		if os.Getenv("HB_TRUSTED_NATIVE") != "1" {
			return nil, errors.New("TRUSTED_NATIVE_REQUIRED: Set HB_TRUSTED_NATIVE=1 explicitly to allow host verifier execution.")
		}
		return benchmark.NativeRunner{}, nil
	case benchmark.BackendDocker:
		cfg := r.Plan.Project.RoleConfig("verifier")
		img := ""
		if cfg != nil {
			img = cfg.Image
		}
		dockerBin, imageID, err := resolveLocalImageID(ctx, "verifier", img)
		if err != nil {
			return nil, err
		}
		return &dockerBenchVerifierRunner{
			dockerBin: dockerBin,
			imageID:   imageID,
			roleCfg:   cfg,
			stateDir:  r.State,
		}, nil
	default:
		return nil, fmt.Errorf("RUNTIME_CONFIG: unsupported verifier backend %q", backend)
	}
}

type dockerBenchVerifierRunner struct {
	dockerBin string
	imageID   string
	roleCfg   *benchmark.RuntimeRoleConfig
	stateDir  string
	seq       int64
	mu        sync.Mutex
}

func (d *dockerBenchVerifierRunner) Call(ctx context.Context, m *benchmark.Manifest, op string, req map[string]any, opts benchmark.CallOptions) (*benchmark.CallResult, error) {
	argv := m.Commands.Score
	if op == "oracle" {
		argv = m.Commands.Oracle
	}
	if len(argv) == 0 {
		return nil, &benchmark.InfraError{Op: op, Code: "MISSING_COMMAND", Detail: "not declared", ExitCode: -1}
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
		return nil, &benchmark.InfraError{Op: op, Code: "INPUT", Detail: "private path missing", ExitCode: -1, Err: err}
	}
	privMountSrc := privHost
	privContainerPath := "/hb/private"
	if !privInfo.IsDir() {
		stagePriv, err := os.MkdirTemp("", "hb-vpriv-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(stagePriv)
		baseName := filepath.Base(privHost)
		if err := copyRegularWritable(privHost, filepath.Join(stagePriv, baseName)); err != nil {
			return nil, err
		}
		privMountSrc = stagePriv
		privContainerPath = "/hb/private/" + baseName
	}

	cReq := map[string]any{
		"schema": 1, "op": op, "task_id": req["task_id"],
		"base": "/hb/base", "submission": "/hb/submission",
		"private": privContainerPath, "output": "/hb/output", "empty": req["empty"],
	}
	reqBytes, err := json.Marshal(cReq)
	if err != nil {
		return nil, err
	}
	cpus, mem, pids := 1.0, int64(1024), int64(128)
	if d.roleCfg != nil {
		if d.roleCfg.CPUs > 0 {
			cpus = d.roleCfg.CPUs
		}
		if d.roleCfg.MemoryMiB > 0 {
			mem = d.roleCfg.MemoryMiB
		}
		if d.roleCfg.PIDs > 0 {
			pids = d.roleCfg.PIDs
		}
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = benchmark.DefaultCallTimeout
	}
	stdoutBuf := &boundedVerifierBuffer{max: 1 << 20}
	stderrBuf := &tailVerifierBuffer{max: 64 << 10}
	spec := executor.Spec{
		ID: runID, Role: "verifier", Backend: benchmark.BackendDocker, ImageID: d.imageID, WorkDir: "/hb/adapter",
		Argv: append([]string{"/hb/adapter/" + filepath.Clean(argv[0])}, argv[1:]...),
		Mounts: []executor.Mount{
			{Source: m.Root, Target: "/hb/adapter", ReadOnly: true},
			{Source: baseHost, Target: "/hb/base", ReadOnly: true},
			{Source: subHost, Target: "/hb/submission", ReadOnly: true},
			{Source: privMountSrc, Target: "/hb/private", ReadOnly: true},
			{Source: outHost, Target: "/hb/output", ReadOnly: false},
		},
		CPUs: cpus, MemoryMiB: mem, PIDs: pids, Timeout: timeout,
		Stdin: bytes.NewReader(reqBytes), Stdout: stdoutBuf, Stderr: stderrBuf,
		StateDir: d.stateDir, Owner: "hb-verifier", DockerBin: d.dockerBin,
		Policy: executor.MountPolicy{WritableRoots: []string{filepath.Dir(outHost)}},
	}
	prep, err := (executor.Docker{Bin: d.dockerBin}).Prepare(ctx, spec)
	if err != nil {
		return nil, &benchmark.InfraError{Op: op, Code: "DOCKER_PREPARE", Detail: "docker prepare failed", ExitCode: -1, Stderr: stderrBuf.String(), Err: err}
	}
	defer prep.Close(ctx)
	res, err := prep.Run(ctx, nil)
	if err != nil {
		return nil, &benchmark.InfraError{Op: op, Code: "DOCKER_RUN", Detail: "docker run failed", ExitCode: -1, Stderr: stderrBuf.String(), Err: err}
	}
	if res.TimedOut {
		return nil, &benchmark.InfraError{Op: op, Code: "TIMEOUT", Detail: "docker verifier timed out", ExitCode: res.ExitCode, TimedOut: true, Stderr: stderrBuf.String()}
	}
	if stdoutBuf.overflow {
		return nil, &benchmark.InfraError{Op: op, Code: "OUTPUT_LIMIT", Detail: "verifier response exceeded 1048576 bytes", ExitCode: res.ExitCode, Stderr: stderrBuf.String()}
	}
	if res.ExitCode != 0 {
		return nil, &benchmark.InfraError{Op: op, Code: "EXIT", Detail: fmt.Sprintf("exited with %d", res.ExitCode), ExitCode: res.ExitCode, Stderr: stderrBuf.String()}
	}
	obj, vErr := decodeAndValidateVerifierResponse(m, op, stdoutBuf.buf.Bytes())
	if vErr != nil {
		return nil, &benchmark.InfraError{Op: op, Code: "PROTOCOL", Detail: "invalid response", ExitCode: res.ExitCode, Stderr: stderrBuf.String(), Err: vErr}
	}
	return &benchmark.CallResult{Op: op, Output: obj, Stdout: stdoutBuf.buf.Bytes(), Stderr: stderrBuf.String(), ExitCode: res.ExitCode, Started: res.Started, Ended: res.Ended}, nil
}

type boundedVerifierBuffer struct {
	buf      bytes.Buffer
	max      int
	overflow bool
}

func (b *boundedVerifierBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	if b.overflow {
		return origLen, nil
	}
	rem := b.max - b.buf.Len()
	if len(p) > rem {
		if rem > 0 {
			_, _ = b.buf.Write(p[:rem])
		}
		b.overflow = true
		return origLen, nil
	}
	_, _ = b.buf.Write(p)
	return origLen, nil
}

type tailVerifierBuffer struct {
	keep []byte
	max  int
}

func (t *tailVerifierBuffer) Write(p []byte) (int, error) {
	t.keep = append(t.keep, p...)
	if over := len(t.keep) - t.max; over > 0 {
		t.keep = append(t.keep[:0], t.keep[over:]...)
	}
	return len(p), nil
}

func (t *tailVerifierBuffer) String() string {
	return strings.ToValidUTF8(string(t.keep), "\uFFFD")
}

func decodeAndValidateVerifierResponse(m *benchmark.Manifest, op string, raw []byte) (map[string]any, error) {
	v, err := identity.Decode(raw)
	if err != nil {
		return nil, err
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("response must be a JSON object")
	}
	if err := checkFiniteJSONNumbers(obj); err != nil {
		return nil, err
	}
	allowed := map[string]bool{
		"schema": true, "status": true, "score": true, "reason": true,
		"failure_class": true, "metrics": true, "evidence": true, "execution": true,
	}
	for k := range obj {
		if !allowed[k] {
			return nil, fmt.Errorf("unexpected response key %q", k)
		}
	}
	if s, ok := obj["schema"].(json.Number); !ok || s.String() != "1" {
		return nil, errors.New("response schema must be 1")
	}
	for _, key := range []string{"reason", "failure_class"} {
		if val, exists := obj[key]; exists {
			if _, isStr := val.(string); !isStr {
				return nil, fmt.Errorf("%s must be a string", key)
			}
		}
	}
	switch obj["status"] {
	case "scored":
		score, ok := practiceNumber(obj["score"])
		if !ok {
			return nil, errors.New("scored response needs a numeric score")
		}
		if score < m.Score.Min || score > m.Score.Max {
			return nil, fmt.Errorf("score %v outside [%v, %v]", score, m.Score.Min, m.Score.Max)
		}
	case "invalid":
		if _, exists := obj["score"]; exists {
			return nil, errors.New("invalid response must not carry a score")
		}
	default:
		return nil, errors.New("status must be scored or invalid")
	}
	if mv, exists := obj["metrics"]; exists {
		metrics, isObj := mv.(map[string]any)
		if !isObj {
			return nil, errors.New("metrics must be an object")
		}
		for k, item := range metrics {
			switch item.(type) {
			case json.Number, string, bool:
			default:
				return nil, fmt.Errorf("metric %q must be a number, string, or boolean", k)
			}
		}
	}
	if ev, exists := obj["evidence"]; exists {
		items, isArr := ev.([]any)
		if !isArr {
			return nil, errors.New("evidence must be an array of relative paths")
		}
		for _, item := range items {
			s, isStr := item.(string)
			if !isStr || s == "" || !filepath.IsLocal(s) {
				return nil, fmt.Errorf("invalid evidence path %v", item)
			}
		}
	}
	if ex, exists := obj["execution"]; exists {
		exMap, isObj := ex.(map[string]any)
		if !isObj {
			return nil, errors.New("execution must be an object")
		}
		for k := range exMap {
			if k != "cwd" && k != "services" {
				return nil, fmt.Errorf("unexpected execution key %q", k)
			}
		}
		if cwd, hasCwd := exMap["cwd"]; hasCwd {
			if _, isStr := cwd.(string); !isStr {
				return nil, errors.New("execution.cwd must be a string")
			}
		}
		if svcs, hasSvcs := exMap["services"]; hasSvcs {
			arr, isArr := svcs.([]any)
			if !isArr {
				return nil, errors.New("execution.services must be an array")
			}
			for _, item := range arr {
				if _, isMap := item.(map[string]any); !isMap {
					return nil, errors.New("execution service entry must be an object")
				}
			}
		}
	}
	return obj, nil
}

func checkFiniteJSONNumbers(v any) error {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return errors.New("non-finite JSON number")
		}
	case []any:
		for _, item := range x {
			if err := checkFiniteJSONNumbers(item); err != nil {
				return err
			}
		}
	case map[string]any:
		for _, item := range x {
			if err := checkFiniteJSONNumbers(item); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Runtime) benchmarkScore(ctx context.Context, pack *benchmark.Pack, dir, task string, timeout time.Duration, vars map[string]string) (Object, error) {
	outFile, err := os.OpenFile(filepath.Join(dir, "score.stdout"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer outFile.Close()
	errFile, err := os.OpenFile(filepath.Join(dir, "score.stderr"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer errFile.Close()

	runner, err := r.benchmarkVerifierRunner(ctx)
	if err != nil {
		return nil, err
	}
	started := time.Now()
	scoreDir := filepath.Join(dir, "score")
	if err := os.MkdirAll(scoreDir, 0o700); err != nil {
		return nil, err
	}

	if subErrBytes, rErr := os.ReadFile(filepath.Join(dir, "submission_error.json")); rErr == nil {
		var se struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(subErrBytes, &se)
		jh, err := benchmark.JudgeHash(pack, task, "score")
		if err != nil {
			return nil, err
		}
		g := &benchmark.Grade{
			Schema: 1, TaskID: task, PackID: pack.Lock.PackID,
			ExecutionStatus: benchmark.ExecutionCompleted,
			Validity:        benchmark.ValidityViolation,
			GradeStatus:     benchmark.GradeNotGraded,
			InfraOK:         true,
			Reason:          se.Error,
			Metrics:         map[string]any{},
			Evidence:        []string{},
			JudgeHash:       jh,
			Started:         started,
			Ended:           time.Now(),
		}
		raw, _ := json.MarshalIndent(g, "", "  ")
		if err := os.WriteFile(filepath.Join(dir, benchmark.GradeFile), append(raw, '\n'), 0o644); err != nil {
			return nil, err
		}
		elapsed := math.RoundToEven(g.Ended.Sub(started).Seconds()*1000) / 1000
		return Object{"started": started.UTC().Format(stamp), "timed_out": false, "error": nil, "exit_code": 0, "seconds": elapsed}, nil
	}

	subDir, violGrade, err := r.resolveOrCaptureSubmission(pack, dir, task, vars["HB_PRODUCT"], started)
	if err != nil {
		return nil, err
	}
	var g *benchmark.Grade
	if violGrade != nil {
		g = violGrade
		raw, _ := json.MarshalIndent(g, "", "  ")
		if err := os.WriteFile(filepath.Join(dir, benchmark.GradeFile), append(raw, '\n'), 0o644); err != nil {
			return nil, err
		}
	} else {
		stageDir := filepath.Join(dir, ".grade-stage")
		_ = os.RemoveAll(stageDir)
		defer func() {
			makeWritableTreeLocal(stageDir)
			_ = os.RemoveAll(stageDir)
		}()
		g, err = benchmark.ScoreSubmission(ctx, pack, task, subDir, stageDir, benchmark.GradeOptions{
			Runner:  runner,
			Timeout: timeout,
		})
		if err != nil {
			return nil, err
		}
		if err := replicateWritableTree(filepath.Join(stageDir, "score"), scoreDir); err != nil {
			return nil, err
		}
	}

	if g.Infra != nil && g.Infra.Stderr != "" {
		_, _ = io.WriteString(errFile, g.Infra.Stderr+"\n")
	}
	exitCode := 0
	timedOut := false
	var errVal any
	if !g.InfraOK {
		exitCode = 1
		if g.Infra != nil {
			if g.Infra.ExitCode != 0 {
				exitCode = g.Infra.ExitCode
			}
			timedOut = g.Infra.TimedOut
		}
		errVal = g.Reason
	}
	ended := time.Now()
	elapsed := math.RoundToEven(ended.Sub(started).Seconds()*1000) / 1000
	return Object{"started": started.UTC().Format(stamp), "timed_out": timedOut, "error": errVal, "exit_code": exitCode, "seconds": elapsed}, ctx.Err()
}

func makeWritableTreeLocal(root string) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(path, 0o700)
		}
		return nil
	})
}

func (r *Runtime) resolveOrCaptureSubmission(pack *benchmark.Pack, dir, task, product string, started time.Time) (string, *benchmark.Grade, error) {
	runSub := filepath.Join(dir, "submission")
	if _, err := os.Stat(filepath.Join(runSub, benchmark.SubmissionManifestFile)); err == nil {
		return runSub, nil, nil
	}
	if product == "" {
		return "", nil, errors.New("missing submission or product directory for benchmark score")
	}
	if _, err := os.Stat(filepath.Join(product, benchmark.SubmissionManifestFile)); err == nil {
		return product, nil, nil
	}
	if _, err := os.Stat(filepath.Join(product, "submission", benchmark.SubmissionManifestFile)); err == nil {
		return filepath.Join(product, "submission"), nil, nil
	}
	parentSub := filepath.Join(filepath.Dir(product), "submission")
	if _, err := os.Stat(filepath.Join(parentSub, benchmark.SubmissionManifestFile)); err == nil {
		return parentSub, nil, nil
	}
	tp, err := pack.TaskPaths(task)
	if err != nil {
		return "", nil, err
	}
	baseHash, err := pack.BaselineHash(task)
	if err != nil {
		return "", nil, err
	}
	candidateWS := product
	if info, err := os.Stat(filepath.Join(product, "workdir")); err == nil && info.IsDir() {
		candidateWS = filepath.Join(product, "workdir")
	} else if pack.Manifest.Submission.Kind == "patch" {
		if entries, err := os.ReadDir(product); err == nil && len(entries) == 0 {
			candidateWS = tp.Workspace
		}
	}
	_, capErr := benchmark.Capture(tp.Workspace, candidateWS, runSub, pack.Manifest.Submission, baseHash)
	var subErr *benchmark.SubmissionError
	if errors.As(capErr, &subErr) {
		jh, err := benchmark.JudgeHash(pack, task, "score")
		if err != nil {
			return "", nil, err
		}
		return "", &benchmark.Grade{
			Schema: 1, TaskID: task, PackID: pack.Lock.PackID,
			ExecutionStatus: benchmark.ExecutionCompleted,
			Validity:        benchmark.ValidityViolation,
			GradeStatus:     benchmark.GradeNotGraded,
			InfraOK:         true,
			Reason:          subErr.Error(),
			Metrics:         map[string]any{},
			Evidence:        []string{},
			JudgeHash:       jh,
			Started:         started,
			Ended:           time.Now(),
		}, nil
	}
	return runSub, nil, capErr
}

// gradeScoreValue reads a unified benchmark.Grade from dir/score/evidence.json
// when legacy dir/score/score.json is not used.
func gradeScoreValue(dir string) any {
	g, err := benchmark.ReadGrade(filepath.Join(dir, benchmark.GradeFile))
	if err != nil || !g.InfraOK || g.GradeStatus != benchmark.GradeGraded || g.Validity != benchmark.ValidityValid || g.RawScore == nil {
		return nil
	}
	if math.IsNaN(*g.RawScore) || math.IsInf(*g.RawScore, 0) {
		return nil
	}
	return json.Number(strconv.FormatFloat(*g.RawScore, 'g', -1, 64))
}

func decodeNumMap(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Runtime) benchmarkInvalid(pack *benchmark.Pack, dir, task string, vars map[string]string) (Object, error) {
	started := time.Now()
	outFile, err := os.OpenFile(filepath.Join(dir, "invalid.stdout"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer outFile.Close()
	errFile, err := os.OpenFile(filepath.Join(dir, "invalid.stderr"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer errFile.Close()

	runFolder := vars["HB_RUN"]
	if runFolder == "" {
		runFolder = dir
	}
	noModel := vars["HB_NO_MODEL"] == "1"

	finish := func(code int, msg string) (Object, error) {
		if msg != "" {
			_, _ = io.WriteString(outFile, msg+"\n")
		}
		elapsed := math.RoundToEven(time.Since(started).Seconds()*1000) / 1000
		return Object{"started": started.UTC().Format(stamp), "timed_out": false, "error": nil, "exit_code": code, "seconds": elapsed}, nil
	}

	metaMap, err := decodeNumMap(filepath.Join(runFolder, "out", "meta.json"))
	if errors.Is(err, os.ErrNotExist) {
		return finish(10, "Missing benchmark execution metadata")
	}
	if err != nil {
		return nil, err
	}
	if metaMap["agent_started"] != true {
		return finish(10, "solver did not start")
	}

	var waitShare any
	if r.Plan != nil && r.Plan.Project != nil && r.Plan.Project.Station != nil {
		waitShare = r.Plan.Project.Station.Raw["gateway_wait_share_max"]
	}

	baseProd := ""
	if execMap, eErr := decodeNumMap(filepath.Join(runFolder, "execution.json")); eErr == nil {
		baseProd, _ = execMap["base_product"].(string)
	} else if r.Plan != nil && r.Plan.Project != nil {
		baseProd = r.Plan.Project.BenchmarkSolverBaseProduct()
	}

	if !noModel {
		usageMap, uErr := decodeNumMap(filepath.Join(runFolder, "usage.json"))
		if errors.Is(uErr, os.ErrNotExist) {
			return finish(10, "Missing gateway receipt")
		}
		if uErr != nil {
			return nil, uErr
		}
		var reason string
		var iErr error
		if products.Builtin(baseProd) {
			desc, lErr := products.Lookup(baseProd)
			if lErr != nil {
				return nil, lErr
			}
			reason, iErr = products.Issue(metaMap, usageMap, desc.Settings, waitShare, false)
		} else {
			reason, iErr = products.OrdinaryIssue(metaMap, usageMap, waitShare)
		}
		if iErr != nil {
			return nil, iErr
		}
		if reason != "" {
			return finish(10, reason)
		}
	}

	if g, gErr := benchmark.ReadGrade(filepath.Join(runFolder, benchmark.GradeFile)); gErr == nil {
		if !g.InfraOK || g.GradeStatus == benchmark.GradeInfraError {
			_, _ = io.WriteString(errFile, g.Reason+"\n")
			return finish(1, "")
		}
		if g.Validity == benchmark.ValidityInvalid || g.Validity == benchmark.ValidityViolation {
			reason := g.Reason
			if reason == "" {
				reason = "submission marked " + g.Validity
			}
			return finish(10, reason)
		}
	}
	return finish(0, "")
}

func (r *Runtime) benchmarkEnter(ctx context.Context, pack *benchmark.Pack, dir, task string, timeout time.Duration, vars map[string]string, args []string) (Object, error) {
	if r.Plan.Session.Sides[task] != "practice" {
		return nil, errors.New("enter is restricted to public practice tasks")
	}
	if len(args) == 0 {
		return nil, errors.New("missing enter command")
	}
	backendName := r.Plan.Project.RoleBackend("solver")
	if backendName != benchmark.BackendDocker && os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return nil, errors.New("TRUSTED_NATIVE_REQUIRED: Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.")
	}
	tp, err := pack.TaskPaths(task)
	if err != nil {
		return nil, err
	}
	outFile, err := os.OpenFile(filepath.Join(dir, "enter.stdout"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer outFile.Close()
	errFile, err := os.OpenFile(filepath.Join(dir, "enter.stderr"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	defer errFile.Close()

	practiceCopy := filepath.Join(dir, "practice-copy")
	publicDir := filepath.Join(dir, "public")
	scratchDir := filepath.Join(dir, "scratch")
	binDir := filepath.Join(dir, ".bin-ro")
	defer func() {
		for _, p := range []string{scratchDir, practiceCopy, binDir} {
			makeWritableTreeLocal(p)
			_ = os.RemoveAll(p)
		}
	}()
	for _, d := range []string{publicDir, filepath.Join(scratchDir, "home"), filepath.Join(scratchDir, "tmp")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, err
		}
	}
	if err := replicateWritableTree(tp.Workspace, practiceCopy); err != nil {
		return nil, err
	}
	if err := copyRegularWritable(tp.Instruction, filepath.Join(publicDir, "instruction.md")); err != nil {
		return nil, err
	}

	isDocker := backendName == benchmark.BackendDocker
	if _, err := stageHostBin(r.Plan.Executable, binDir, isDocker, false); err != nil {
		return nil, err
	}

	workHost := vars["HB_WORK"]
	targetCopy := practiceCopy
	targetWork := workHost
	targetInstr := filepath.Join(publicDir, "instruction.md")
	targetHome := filepath.Join(scratchDir, "home")
	targetTmp := filepath.Join(scratchDir, "tmp")
	targetBin := binDir
	argv := slices.Clone(args)
	if argv[0] == r.Plan.Executable {
		argv[0] = filepath.Join(targetBin, "hb-host")
	}

	var mounts []executor.Mount
	var dockerBin, imageID string
	var cpus float64
	var memMiB, pids int64
	var writableRoots []string
	if isDocker {
		cfg := r.Plan.Project.RoleConfig("solver")
		img := ""
		if cfg != nil {
			img = cfg.Image
		}
		dockerBin, imageID, err = resolveLocalImageID(ctx, "solver", img)
		if err != nil {
			return nil, err
		}
		targetCopy = "/work"
		targetInstr = "/hb/public/instruction.md"
		targetHome = "/hb/scratch/home"
		targetTmp = "/tmp"
		targetBin = "/hb/bin"
		if args[0] == r.Plan.Executable {
			argv[0] = "/hb/bin/hb-host"
		}
		mounts = []executor.Mount{
			{Source: practiceCopy, Target: "/work", ReadOnly: false},
			{Source: publicDir, Target: "/hb/public", ReadOnly: true},
			{Source: scratchDir, Target: "/hb/scratch", ReadOnly: false},
			{Source: binDir, Target: "/hb/bin", ReadOnly: true},
		}
		writableRoots = []string{dir}
		if workHost != "" {
			targetWork = "/hb/work"
			mounts = append(mounts, executor.Mount{Source: workHost, Target: "/hb/work", ReadOnly: false})
			writableRoots = append(writableRoots, filepath.Dir(workHost))
		}
		cpus, memMiB, pids = 1, 1024, 128
		if cfg != nil {
			if cfg.CPUs > 0 {
				cpus = cfg.CPUs
			}
			if cfg.MemoryMiB > 0 {
				memMiB = cfg.MemoryMiB
			}
			if cfg.PIDs > 0 {
				pids = cfg.PIDs
			}
		}
	}

	hostPath := os.Getenv("PATH")
	if isDocker || hostPath == "" {
		hostPath = "/usr/local/bin:/usr/bin:/bin"
	}
	env := []string{
		"HOME=" + targetHome, "TMPDIR=" + targetTmp, "PATH=" + targetBin + ":" + hostPath,
		"HB_WORK=" + targetWork, "HB_INSTRUCTION=" + targetInstr,
		"LANG=C.UTF-8", "LC_ALL=C.UTF-8",
	}
	protected := []string{pack.Root, pack.DataDir()}
	if r.Plan.Project != nil && r.Plan.Project.Root != "" {
		protected = append(protected, r.Plan.Project.Root)
	}
	spec := executor.Spec{
		ID: "enter-" + filepath.Base(dir), Role: "solver", Backend: backendName, ImageID: imageID, WorkDir: targetCopy,
		Argv: argv, Env: env, Mounts: mounts, CPUs: cpus, MemoryMiB: memMiB, PIDs: pids, Timeout: timeout,
		Stdout: outFile, Stderr: errFile, StateDir: r.State, Owner: "hb-enter", DockerBin: dockerBin,
		Policy: executor.MountPolicy{Protected: protected, Hidden: hiddenPackPaths(pack, r.State), WritableRoots: writableRoots},
	}
	execBackend, err := executor.ForBackend(backendName)
	if err != nil {
		return nil, err
	}
	prep, err := execBackend.Prepare(ctx, spec)
	if err != nil {
		return nil, err
	}
	defer prep.Close(ctx)
	res, runErr := prep.Run(ctx, nil)
	_ = prep.Close(ctx)
	if runErr != nil && !res.TimedOut && ctx.Err() == nil {
		return nil, runErr
	}
	elapsed := math.RoundToEven(res.Ended.Sub(res.Started).Seconds()*1000) / 1000
	return Object{"started": res.Started.UTC().Format(stamp), "timed_out": res.TimedOut, "error": nil, "exit_code": res.ExitCode, "seconds": max(0, elapsed)}, ctx.Err()
}

func (d *developer) launchBenchmarkDeveloper(child context.Context, key string, stderr *os.File) (int, error) {
	backendName := d.Plan.Project.RoleBackend("developer")
	if backendName != benchmark.BackendDocker && os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return -1, errors.New("TRUSTED_NATIVE_REQUIRED: Set HB_TRUSTED_NATIVE=1 explicitly to allow host developer execution.")
	}
	pack, err := d.benchmarkPack()
	if err != nil {
		return -1, err
	}
	isDocker := backendName == benchmark.BackendDocker
	binDir := filepath.Join(d.dir, "bin")
	if !isDocker {
		if err := hbclient.Install(binDir, d.Plan.Executable); err != nil {
			return -1, err
		}
		if _, err := stageHostBin(d.Plan.Executable, binDir, false, false); err != nil {
			return -1, err
		}
		if err := d.writeBaseConfig(binDir); err != nil {
			return -1, err
		}
	} else {
		if _, err := stageHostBin(d.Plan.Executable, binDir, true, true); err != nil {
			return -1, err
		}
	}

	homeDir := filepath.Join(d.dir, "home")
	opsDir := filepath.Join(d.dir, "ops")
	devRecordsDir := filepath.Join(d.State, "dev")
	for _, p := range []string{homeDir, opsDir, devRecordsDir} {
		if err := os.MkdirAll(p, 0o700); err != nil {
			return -1, err
		}
	}
	d.slots = make(chan struct{}, d.Plan.Project.Limits.Parallel)
	d.scoreSlots = make(chan struct{}, scoreSlotCap(int(d.Plan.Project.Limits.Parallel)))
	d.batchesMu.Lock()
	d.batches = map[string]*practiceBatch{}
	d.batchesMu.Unlock()

	var opsOpts []opsserver.Option
	eventErrCh := make(chan error, 1)
	opsOpts = append(opsOpts, opsserver.WithPollInterval(25*time.Millisecond), opsserver.WithEventSink(d.opEventSink(eventErrCh)))
	if isDocker {
		opsOpts = append(opsOpts, opsserver.WithPathMappings(
			opsserver.PathMapping{HostPrefix: d.workspace, ContainerPrefix: "/hb/workspace"},
			opsserver.PathMapping{HostPrefix: devRecordsDir, ContainerPrefix: "/hb/records"},
			opsserver.PathMapping{HostPrefix: d.practiceDir(), ContainerPrefix: "/hb/tasks"},
			opsserver.PathMapping{HostPrefix: d.materials, ContainerPrefix: "/hb/materials"},
			opsserver.PathMapping{HostPrefix: d.versionPath(""), ContainerPrefix: "/hb/versions"},
			opsserver.PathMapping{HostPrefix: opsDir, ContainerPrefix: "/hb/ops"},
		))
	}
	srv := opsserver.NewDirServer(opsDir, d, opsOpts...)
	if err := srv.Start(child); err != nil {
		return -1, err
	}

	lease, leaseDir, closeLease, err := createShortLease(child, d.proxy, key)
	if err != nil {
		srv.Stop()
		return -1, err
	}
	defer closeLease()

	code, runErr := d.runPreparedBenchmarkDeveloper(child, pack, backendName, isDocker, key, lease, leaseDir, binDir, homeDir, opsDir, devRecordsDir, stderr)
	srv.Stop()
	batchErr := d.waitBatches()
	var evErr error
	select {
	case evErr = <-eventErrCh:
	default:
	}
	return code, errors.Join(runErr, batchErr, evErr)
}

func (d *developer) runPreparedBenchmarkDeveloper(
	child context.Context, pack *benchmark.Pack, backendName string, isDocker bool, key string,
	lease *gateway.Lease, leaseDir, binDir, homeDir, opsDir, devRecordsDir string, stderr *os.File,
) (int, error) {
	targetWS, targetHome, targetOps, targetTasks := d.workspace, homeDir, opsDir, d.practiceDir()
	targetMaterials, targetRecords, targetVersions := d.materials, devRecordsDir, d.versionPath("")
	targetBrief, targetBin, targetSock := d.brief, binDir, lease.Path()
	var mounts []executor.Mount
	var dockerBin, imageID string
	var cpus float64
	var memMiB, pids int64

	product := d.Plan.Project.Developer.Product
	var devRuntimeHost, targetDevRuntime string
	if product != "portable" {
		if prod, ok := d.Plan.Project.Station.Products[product]; ok && prod.Path != "" {
			devRuntimeHost = prod.Path
			targetDevRuntime = prod.Path
		}
	}

	if isDocker {
		cfg := d.Plan.Project.RoleConfig("developer")
		img := ""
		if cfg != nil {
			img = cfg.Image
		}
		var err error
		dockerBin, imageID, err = resolveLocalImageID(child, "developer", img)
		if err != nil {
			return -1, err
		}
		sessionStage := filepath.Join(d.dir, "session-ro")
		if err := os.MkdirAll(sessionStage, 0o755); err != nil {
			return -1, err
		}
		if err := copyRegularWritable(d.brief, filepath.Join(sessionStage, "BRIEF.md")); err != nil {
			return -1, err
		}
		targetWS, targetHome, targetOps, targetTasks = "/hb/workspace", "/hb/home", "/hb/ops", "/hb/tasks"
		targetMaterials, targetRecords, targetVersions = "/hb/materials", "/hb/records", "/hb/versions"
		targetBrief, targetBin, targetSock = "/hb/session/BRIEF.md", "/hb/bin", "/hb/lease/model.sock"
		mounts = []executor.Mount{
			{Source: d.workspace, Target: "/hb/workspace", ReadOnly: false},
			{Source: homeDir, Target: "/hb/home", ReadOnly: false},
			{Source: opsDir, Target: "/hb/ops", ReadOnly: false},
			{Source: d.practiceDir(), Target: "/hb/tasks", ReadOnly: true},
			{Source: d.materials, Target: "/hb/materials", ReadOnly: true},
			{Source: devRecordsDir, Target: "/hb/records", ReadOnly: true},
			{Source: d.versionPath(""), Target: "/hb/versions", ReadOnly: true},
			{Source: sessionStage, Target: "/hb/session", ReadOnly: true},
			{Source: binDir, Target: "/hb/bin", ReadOnly: true},
			{Source: leaseDir, Target: "/hb/lease", ReadOnly: true},
		}
		if devRuntimeHost != "" {
			targetDevRuntime = "/hb/dev-runtime"
			mounts = append(mounts, executor.Mount{Source: devRuntimeHost, Target: "/hb/dev-runtime", ReadOnly: true})
		}
		baseCmd := []string{"/hb/bin/hb-host", "_developer"}
		if product != "portable" {
			baseCmd = []string{"/hb/bin/hb-host", "_develop-product", product}
		}
		baseRaw, _ := json.Marshal(baseCmd)
		if err := os.WriteFile(filepath.Join(binDir, "base.json"), append(baseRaw, '\n'), 0o644); err != nil {
			return -1, err
		}
		cpus, memMiB, pids = 1, 1024, 128
		if cfg != nil {
			if cfg.CPUs > 0 {
				cpus = cfg.CPUs
			}
			if cfg.MemoryMiB > 0 {
				memMiB = cfg.MemoryMiB
			}
			if cfg.PIDs > 0 {
				pids = cfg.PIDs
			}
		}
	}

	targetHostExe := filepath.Join(targetBin, "hb-host")
	hostPath := os.Getenv("PATH")
	if isDocker || hostPath == "" {
		hostPath = "/usr/local/bin:/usr/bin:/bin"
	}
	env := []string{
		"PATH=" + targetBin + ":" + hostPath, "HOME=" + targetHome, "HB_OPS=" + targetOps,
		"HB_MODEL_KEY=" + key, "HB_MODEL=" + d.Plan.Project.Developer.Model,
		"HB_BRIEF=" + targetBrief, "HB_TASKS=" + targetTasks, "HB_WORKSPACE=" + targetWS,
		"HB_MATERIALS=" + targetMaterials, "HB_RECORDS=" + targetRecords, "HB_VERSIONS=" + targetVersions,
		"HB_BIN=" + targetBin, "LANG=C.UTF-8", "LC_ALL=C.UTF-8",
	}
	if targetDevRuntime != "" {
		env = append(env, "HB_DEVELOPER_RUNTIME="+targetDevRuntime)
	}
	if d.Plan.Method["name"] == "research-v2" && !isDocker {
		env = append(env, "HB_RESEARCHERS="+filepath.Join(d.State, "researcher/versions"), "HB_ROOT_BRIEF="+filepath.Join(d.dir, "rules.md"))
	}
	if d.researcher != "" && !isDocker {
		env = append(env, "HB_RESEARCHER="+d.researcherPath(d.researcher))
	}
	if d.disabledTool != "" {
		env = append(env, "HB_DISABLED_TOOL="+d.disabledTool)
	}
	d.workerBaseEnv = slices.Clone(env)
	d.workerOps = opsDir

	var innerArgv []string
	if !isDocker && d.hasCustomResearcherStart() {
		innerArgv = d.developerCommand()
	} else if product != "portable" {
		innerArgv = []string{targetHostExe, "_develop-product", product}
		if devRaw, ok := d.Plan.Project.Station.Raw["developer"].(Object); ok {
			if rawArgs, ok := devRaw["args"].([]any); ok {
				for _, item := range rawArgs {
					if s, ok := item.(string); ok {
						innerArgv = append(innerArgv, s)
					}
				}
			}
		}
	} else {
		innerArgv = []string{targetHostExe, "_developer"}
	}
	argv := append([]string{targetHostExe, "_bridge", "--socket", targetSock, "--"}, innerArgv...)

	var stdin io.Reader
	if product == "portable" {
		bf, err := os.Open(d.brief)
		if err != nil {
			return -1, err
		}
		defer bf.Close()
		stdin = bf
	}
	timeout := time.Hour
	if !math.IsInf(d.remaining, 0) && d.remaining > 0 {
		timeout = time.Duration(d.remaining * float64(time.Second))
	}
	protected := []string{pack.Root, pack.DataDir()}
	if d.Plan.Project.Root != "" {
		protected = append(protected, d.Plan.Project.Root)
	}
	hidden := hiddenPackPaths(pack, "")
	hidden = append(hidden, filepath.Join(d.State, "ledger"), filepath.Join(d.State, "private-scoring"))
	spec := executor.Spec{
		ID: "dev-" + d.id, Role: "developer", Backend: backendName, ImageID: imageID, WorkDir: targetWS,
		Argv: argv, Env: env, Mounts: mounts, CPUs: cpus, MemoryMiB: memMiB, PIDs: pids, Timeout: timeout,
		Stdin: stdin, Stdout: stderr, Stderr: stderr, StateDir: d.State, Owner: "hb-developer", DockerBin: dockerBin,
		Policy: executor.MountPolicy{Protected: protected, Hidden: hidden, WritableRoots: []string{d.State, d.dir}},
	}
	execBackend, err := executor.ForBackend(backendName)
	if err != nil {
		return -1, err
	}
	prep, err := execBackend.Prepare(child, spec)
	if err != nil {
		return -1, err
	}
	defer prep.Close(child)
	res, runErr := prep.Run(child, nil)
	_ = prep.Close(child)
	if runErr != nil && !res.TimedOut && child.Err() == nil {
		return -1, runErr
	}
	return res.ExitCode, nil
}

func (s *Session) benchmarkCandidate(path string) (string, error) {
	if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
		return "", errors.New("invalid harness directory")
	}
	expected := s.Plan.EditableTree()
	editable := s.Plan.Project.Agent.Editable
	baseProd := s.Plan.Project.BenchmarkSolverBaseProduct()
	if len(editable) == 1 && editable[0] == "@task" && baseProd != "" && !s.Plan.Project.FileProgram() {
		editable = []string{"task.md"}
	}
	editableFiles := map[string]bool{"MANIFEST.md": true}
	editableDirs := map[string]bool{}
	for _, name := range editable {
		clean := filepath.Clean(name)
		if strings.HasSuffix(name, "/") || expected[clean] {
			editableDirs[clean] = true
		} else {
			editableFiles[clean] = true
		}
	}
	isEditable := func(rel string) bool {
		if editableFiles[rel] {
			return true
		}
		for parent := filepath.Dir(rel); parent != "." && parent != "/"; parent = filepath.Dir(parent) {
			if editableDirs[parent] {
				return true
			}
		}
		return editableDirs[rel]
	}

	for name := range expected {
		for parent := filepath.Dir(name); parent != "." && parent != "/"; parent = filepath.Dir(parent) {
			if editableDirs[parent] {
				delete(expected, name)
				break
			}
		}
	}

	v0 := s.versionPath("v0")
	err := filepath.WalkDir(path, func(file string, e os.DirEntry, err error) error {
		if err != nil || file == path {
			return err
		}
		rel, err := filepath.Rel(path, file)
		if err != nil {
			return err
		}
		if e.Name() == "__pycache__" || e.Name() == ".git" {
			return errors.New("untracked metadata in candidate")
		}
		dir, ok := expected[rel]
		inEditDir := false
		for parent := filepath.Dir(rel); parent != "." && parent != "/"; parent = filepath.Dir(parent) {
			if editableDirs[parent] {
				inEditDir = true
				break
			}
		}
		if (!ok && !inEditDir) || (ok && dir != e.IsDir()) {
			return fmt.Errorf("EDITABLE_VIOLATION: path %q is outside Agent.Editable", rel)
		}
		delete(expected, rel)
		if e.IsDir() {
			return nil
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return errors.New("candidate may contain only unlinked regular files and directories")
		}
		if !isEditable(rel) {
			v0File := filepath.Join(v0, rel)
			v0Info, v0Err := os.Lstat(v0File)
			if v0Err != nil || !v0Info.Mode().IsRegular() {
				return fmt.Errorf("EDITABLE_VIOLATION: non-editable file %q missing from baseline", rel)
			}
			d1, e1 := identity.File(file)
			d0, e0 := identity.File(v0File)
			if e1 != nil || e0 != nil || d1 != d0 || (info.Mode()&0o111 != 0) != (v0Info.Mode()&0o111 != 0) {
				return fmt.Errorf("EDITABLE_VIOLATION: non-editable file %q was modified", rel)
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(expected) != 0 {
		return "", errors.New("incomplete editable tree")
	}
	return identity.Tree(path)
}

// DispatchBenchmarkHelperCLI handles internal benchmark subcommands (_bridge,
// _benchmark-solver, _developer, _launch, _develop-product, hb, hb-base) when
// invoked inside subtests where os.Executable() is a package test binary.
func DispatchBenchmarkHelperCLI(arg0 string, args []string) (int, bool) {
	switch filepath.Base(arg0) {
	case "hb":
		return hbclient.Main(args, os.Stdin, os.Stdout, os.Stderr, os.Environ()), true
	case "hb-base":
		if err := hbclient.Base(os.Environ()); err != nil {
			fmt.Fprintln(os.Stderr, "hb-base:", err)
			return 1, true
		}
		return 0, true
	}
	if len(args) == 0 {
		return 0, false
	}
	switch args[0] {
	case "_bridge":
		return RunBenchmarkBridge(args[1:], os.Stderr), true
	case "_benchmark-solver":
		if err := RunBenchmarkPortableSolver(); err != nil {
			fmt.Fprintln(os.Stderr, "_benchmark-solver:", err)
			return 1, true
		}
		return 0, true
	case "_developer":
		if err := portable.Develop(); err != nil {
			fmt.Fprintln(os.Stderr, "_developer:", err)
			return 1, true
		}
		return 0, true
	case "_launch", "_develop-product":
		if len(args) < 2 {
			return 2, true
		}
		compute := products.Launch
		if args[0] == "_develop-product" {
			compute = products.Develop
		}
		pl, err := compute(args[1], args[2:], os.Environ())
		if err == nil {
			err = products.Exec(pl)
		}
		fmt.Fprintln(os.Stderr, err)
		return 1, true
	case "--version":
		fmt.Println("hb-host test")
		return 0, true
	}
	return 0, false
}

// RunBenchmarkBridge mirrors bridge_cli.go for package-level tests where
// os.Executable() is internal/experiment.test.
func RunBenchmarkBridge(args []string, stderr io.Writer) int {
	var socket, marker string
	listen := "127.0.0.1:0"
	i := 0
	for i < len(args) {
		switch args[i] {
		case "--":
			i++
			goto doneFlags
		case "--socket":
			if i+1 >= len(args) {
				return 2
			}
			socket = args[i+1]
			i += 2
		case "--marker":
			if i+1 >= len(args) {
				return 2
			}
			marker = args[i+1]
			i += 2
		case "--listen":
			if i+1 >= len(args) {
				return 2
			}
			listen = args[i+1]
			i += 2
		default:
			if strings.HasPrefix(args[i], "-") {
				return 2
			}
			goto doneFlags
		}
	}
doneFlags:
	command := args[i:]
	if socket == "" || (marker != "" && len(command) == 0) {
		return 2
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		fmt.Fprintln(stderr, "_bridge:", err)
		return 2
	}
	var dialer net.Dialer
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host, pr.Out.Host = "http", "gateway", "gateway"
		},
		FlushInterval: -1,
		Transport: &http.Transport{
			DisableCompression: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialer.DialContext(ctx, "unix", socket)
			},
		},
	}
	srv := &http.Server{Handler: proxy, ReadHeaderTimeout: 30 * time.Second}
	go srv.Serve(ln)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(signals)
	if len(command) == 0 {
		<-signals
		return 0
	}
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "HB_MODEL_URL=http://"+ln.Addr().String())
	// Same start protocol as bridge_cli.go (see start_fact.go).
	if _, err := LaunchWithStartMarker(cmd, marker, LaunchOptions{}); err != nil {
		fmt.Fprintln(stderr, "_bridge:", err)
		return 2
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case sig := <-signals:
			_ = cmd.Process.Signal(sig)
		case err := <-done:
			if cmd.ProcessState == nil && err != nil {
				return 2
			}
			if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				return 128 + int(ws.Signal())
			}
			return cmd.ProcessState.ExitCode()
		}
	}
}

// RunBenchmarkPortableSolver implements the built-in multi-turn portable solver
// for mode = "benchmark" tasks. It supports multi-turn workspace file edits,
// deletions, chmods, and single-file fallback answers inside the run's workdir.
func RunBenchmarkPortableSolver() error {
	if os.Getenv("HB_NO_MODEL") == "1" {
		return nil
	}
	harnessDir := os.Getenv("HB_HARNESS")
	if harnessDir == "" {
		return errors.New("missing HB_HARNESS")
	}
	harnessTexts, err := readBoundedTexts(harnessDir, 48000)
	if err != nil {
		return err
	}
	delete(harnessTexts, "MANIFEST.md")

	var sysBuf strings.Builder
	for _, k := range slices.Sorted(maps.Keys(harnessTexts)) {
		sysBuf.WriteString("=== HARNESS: " + k + " ===\n")
		sysBuf.WriteString(harnessTexts[k])
		if !strings.HasSuffix(harnessTexts[k], "\n") {
			sysBuf.WriteByte('\n')
		}
	}
	instr := ""
	if instrPath := os.Getenv("HB_INSTRUCTION"); instrPath != "" {
		if raw, rErr := os.ReadFile(instrPath); rErr == nil {
			instr = string(raw)
		}
	}
	if instr == "" {
		raw, _ := io.ReadAll(os.Stdin)
		instr = string(raw)
	}

	workDir, err := os.Getwd()
	if err != nil {
		return err
	}
	history := []any{}
	for turn := 1; turn <= 8; turn++ {
		wsTexts, err := readBoundedTexts(workDir, 48000)
		if err != nil {
			return err
		}
		userDoc := Object{
			"instruction": instr,
			"workspace":   wsTexts,
			"turn":        turn,
			"history":     history,
		}
		userRaw, err := json.Marshal(userDoc)
		if err != nil {
			return err
		}
		reply, err := askBenchmarkModel(sysBuf.String(), string(userRaw))
		if err != nil {
			return err
		}
		done, applied, err := applyPortableSolverReply(workDir, reply)
		if err != nil {
			return err
		}
		if !applied {
			if single := os.Getenv("HB_SUBMISSION_SINGLE_FILE"); single != "" && filepath.IsLocal(single) {
				target := filepath.Join(workDir, filepath.Clean(single))
				if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
					return err
				}
				return os.WriteFile(target, []byte(reply), 0o644)
			}
			return nil
		}
		if done {
			return nil
		}
		history = append(history, Object{"turn": turn, "applied": true})
	}
	return nil
}

func readBoundedTexts(root string, budget int64) (map[string]string, error) {
	remaining := budget
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		info, err := d.Info()
		if err != nil || info.Size() > remaining {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !utf8.Valid(raw) || int64(len(raw)) > remaining {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files[rel] = string(raw)
		remaining -= int64(len(raw))
		return nil
	})
	return files, err
}

func askBenchmarkModel(system, content string) (string, error) {
	payload := Object{
		"model":      os.Getenv("HB_MODEL"),
		"max_tokens": 4096,
		"system":     system,
		"messages":   []Object{{"role": "user", "content": content}},
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	base := strings.TrimRight(os.Getenv("HB_MODEL_URL"), "/")
	req, err := http.NewRequest("POST", base+"/v1/messages", bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	req.Header.Set("X-Api-Key", os.Getenv("HB_MODEL_KEY"))
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{
		Timeout:       600 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("model service returned %d", resp.StatusCode)
	}
	var out struct {
		Content []struct {
			Type string
			Text *string
		}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", err
	}
	if json.Unmarshal(body, &out) != nil || out.Content == nil {
		return "", errors.New("invalid model response")
	}
	var text strings.Builder
	for _, b := range out.Content {
		if b.Type == "text" && b.Text != nil {
			text.WriteString(*b.Text)
		}
	}
	return text.String(), nil
}

func applyPortableSolverReply(workDir, reply string) (done bool, applied bool, err error) {
	decoded, decErr := identity.Decode([]byte(strings.TrimSpace(reply)))
	obj, ok := decoded.(Object)
	if decErr != nil || !ok {
		return true, false, nil
	}
	allowed := map[string]bool{"files": true, "delete": true, "chmod": true, "done": true, "note": true}
	hasAction := false
	for k := range obj {
		if !allowed[k] {
			return true, false, nil
		}
		if k == "files" || k == "delete" || k == "chmod" || k == "done" {
			hasAction = true
		}
	}
	if !hasAction {
		return true, false, nil
	}
	checkRel := func(rel string) (string, error) {
		clean := filepath.Clean(rel)
		if clean == "" || clean == "." || !filepath.IsLocal(clean) {
			return "", fmt.Errorf("invalid workspace path %q", rel)
		}
		cur := workDir
		for _, part := range strings.Split(clean, "/") {
			cur = filepath.Join(cur, part)
			if info, lErr := os.Lstat(cur); lErr == nil && info.Mode()&os.ModeSymlink != 0 {
				return "", fmt.Errorf("refusing symlink workspace path %q", rel)
			}
		}
		return filepath.Join(workDir, clean), nil
	}
	if dels, ok := obj["delete"].([]any); ok {
		for _, item := range dels {
			rel, isStr := item.(string)
			if !isStr {
				return false, false, errors.New("delete entries must be strings")
			}
			target, pErr := checkRel(rel)
			if pErr != nil {
				return false, false, pErr
			}
			if err := os.RemoveAll(target); err != nil {
				return false, false, err
			}
		}
	}
	if files, ok := obj["files"].(Object); ok {
		for rel, val := range files {
			content, isStr := val.(string)
			if !isStr {
				return false, false, fmt.Errorf("file %q content must be a string", rel)
			}
			target, pErr := checkRel(rel)
			if pErr != nil {
				return false, false, pErr
			}
			mode := os.FileMode(0o644)
			if st, sErr := os.Lstat(target); sErr == nil && st.Mode().Perm()&0o111 != 0 {
				mode = 0o755
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return false, false, err
			}
			if err := os.WriteFile(target, []byte(content), mode); err != nil {
				return false, false, err
			}
		}
	}
	if chmods, ok := obj["chmod"].(Object); ok {
		for rel, val := range chmods {
			mStr, isStr := val.(string)
			if !isStr {
				return false, false, fmt.Errorf("chmod %q mode must be a string", rel)
			}
			target, pErr := checkRel(rel)
			if pErr != nil {
				return false, false, pErr
			}
			mode := os.FileMode(0o755)
			if mStr != "+x" {
				parsed, pErr := strconv.ParseUint(mStr, 8, 32)
				if pErr != nil {
					return false, false, pErr
				}
				mode = os.FileMode(parsed)
			}
			if err := os.Chmod(target, mode); err != nil {
				return false, false, err
			}
		}
	}
	if d, ok := obj["done"].(bool); ok {
		return d, true, nil
	}
	return true, true, nil
}
