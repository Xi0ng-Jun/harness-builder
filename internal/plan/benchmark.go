package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/examproto"
	"harness-builder/internal/identity"
	"harness-builder/internal/products"
	"harness-builder/internal/project"
	"harness-builder/internal/qualification"
	"harness-builder/internal/site"
)

const dockerWarning = "CONTAINER RUNTIME: executed roles run inside isolated local Docker containers with --network=none and read-only base mounts."

// IsBenchmark reports whether p resolves a mode = "benchmark" project.
func (p *Plan) IsBenchmark() bool {
	return p != nil && p.Project != nil && p.Project.IsBenchmark()
}

// CheckBenchmarkConformance enforces the benchmark conformance gate before
// starting optimization or comparison sittings.
func (p *Plan) CheckBenchmarkConformance() error {
	if _, msg, _, _, blocked := p.benchmarkConformanceGate([]string{"hb-host"}); blocked {
		return errors.New(msg)
	}
	return nil
}

// StageAgentRuntime materializes only the declared Agent.Runtime and Agent.Files
// projection into dest without copying unrelated project-root files.
func (p *Plan) StageAgentRuntime(dest string) (bool, error) {
	if p == nil || p.runtime == nil {
		return false, nil
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return false, err
	}
	if err := p.runtime.stage(dest); err != nil {
		return false, err
	}
	return true, nil
}

// VerifierConformanceOptions returns the canonical benchmark.ConformanceOptions
// (including resolved verifier ExecutionProfile, task environment digests,
// project-declared required samples, and score timeout) bound by this plan.
// A resolution failure is returned explicitly so callers fail closed instead
// of approving against zero-value options.
func (p *Plan) VerifierConformanceOptions() (benchmark.ConformanceOptions, error) {
	if p == nil || p.Project == nil || !p.Project.IsBenchmark() {
		return benchmark.ConformanceOptions{}, errors.New("BENCHMARK_CONFIG: not a benchmark plan")
	}
	opts, _, err := resolvePlanVerifierConformance(p.Project)
	if err != nil {
		return benchmark.ConformanceOptions{}, err
	}
	return opts, nil
}

// ResolveTaskExecution resolves the immutable ExecutionProfile for
// (taskID's task_environment, productID, role). When taskID is empty (e.g.
// developer or base verifier), it resolves the project role profile.
func (p *Plan) ResolveTaskExecution(taskID, productID, role string) (benchmark.ExecutionProfile, error) {
	if p == nil || p.Project == nil || !p.Project.IsBenchmark() {
		return benchmark.ExecutionProfile{}, errors.New("BENCHMARK_CONFIG: not a benchmark plan")
	}
	pack, err := ensureProjectPack(p.Project)
	if err != nil {
		return benchmark.ExecutionProfile{}, err
	}
	envID := ""
	if taskID != "" {
		t, ok := pack.Task(taskID)
		if !ok {
			if p.Layout != nil && p.Layout.Tasks != nil {
				if row, has := p.Layout.Tasks[taskID].(Object); has {
					envID, _ = row["environment"].(string)
				}
			}
			if envID == "" {
				return benchmark.ExecutionProfile{}, fmt.Errorf("TASK_UNKNOWN: %s", taskID)
			}
		} else {
			envID = t.Environment
		}
	}
	return resolveProjectExecutionProfile(p.Project, pack, envID, productID, role)
}

// NewVerifierRunner builds the canonical verifier benchmark.Runner (either
// NativeRunner or DockerVerifierRunner) matching the approved plan.
func (p *Plan) NewVerifierRunner(stateDir string) (benchmark.Runner, func(), error) {
	if p == nil || p.Project == nil || !p.Project.IsBenchmark() {
		return nil, nil, errors.New("BENCHMARK_CONFIG: not a benchmark plan")
	}
	_, vp, err := resolvePlanVerifierConformance(p.Project)
	if err != nil {
		return nil, nil, err
	}
	return benchmark.NewVerifierRunner(vp.Backend, benchmark.DockerVerifierOptions{
		Profile:  vp,
		Role:     p.Project.RoleConfig("verifier"),
		StateDir: stateDir,
		Owner:    "hb-verifier",
	})
}

func ensureProjectPack(p *project.Project) (*benchmark.Pack, error) {
	if p.Pack != nil {
		return p.Pack, nil
	}
	packDir, err := project.BenchmarkPackDir(p.Root, p.Benchmark.Pack)
	if err != nil {
		return nil, err
	}
	pack, err := benchmark.LoadPack(packDir)
	if err != nil {
		return nil, err
	}
	p.Pack = pack
	return pack, nil
}

func resolvePlanVerifierConformance(p *project.Project) (benchmark.ConformanceOptions, benchmark.ExecutionProfile, error) {
	pack, err := ensureProjectPack(p)
	if err != nil {
		return benchmark.ConformanceOptions{}, benchmark.ExecutionProfile{}, err
	}
	samples, err := p.BenchmarkSamples()
	if err != nil {
		return benchmark.ConformanceOptions{}, benchmark.ExecutionProfile{}, err
	}
	timeout := time.Duration(p.Limits.ScoreSeconds * float64(time.Second))
	if timeout <= 0 {
		timeout = benchmark.DefaultCallTimeout
	}
	proofDir := filepath.Join(filepath.Dir(pack.Root), "proofs")
	return benchmark.ResolveVerifierConformanceEnv(pack, benchmark.VerifierConformanceInput{
		Benchmark: p.Benchmark,
		Runtime:   p.Runtime,
		Samples:   samples,
		ProofDir:  proofDir,
		Timeout:   timeout,
	})
}

func benchmarkRoleObject(p *project.Project, role string) (Object, string, error) {
	cfg := p.RoleConfig(role)
	backend := p.RoleBackend(role)
	if cfg == nil {
		return Object{"backend": backend, "image": "", "cpus": float64(0), "memory_mib": int64(0), "pids": int64(0), "network": ""}, "", nil
	}
	defaultWD := "/work"
	if role == "verifier" {
		defaultWD = "/hb/adapter"
	}
	roleProf, err := benchmark.ResolveRoleBaseExecutionProfile(role, cfg, defaultWD)
	if err != nil {
		return nil, "", err
	}
	netMode := cfg.Network
	img := cfg.Image
	if backend == benchmark.BackendDocker {
		if netMode == "" {
			netMode = "none"
		}
		img = roleProf.ImageID
	}
	obj := Object{
		"backend":    backend,
		"image":      img,
		"cpus":       cfg.CPUs,
		"memory_mib": cfg.MemoryMiB,
		"pids":       cfg.PIDs,
		"network":    netMode,
	}
	if roleProf.Platform != "" {
		obj["platform"] = roleProf.Platform
	}
	if cfg.WorkDir != "" {
		obj["workdir"] = cfg.WorkDir
	}
	if cfg.User != "" {
		obj["user"] = cfg.User
	}
	if len(cfg.Entrypoint) > 0 {
		entry := make([]string, len(cfg.Entrypoint))
		copy(entry, cfg.Entrypoint)
		obj["entrypoint"] = entry
	}
	if len(cfg.Env) > 0 {
		envObj := Object{}
		for k, v := range cfg.Env {
			envObj[k] = v
		}
		obj["env"] = envObj
	}
	return obj, roleProf.ImageID, nil
}

func benchmarkProductsObject(p *project.Project) (Object, error) {
	out := Object{}
	if p.Benchmark == nil {
		return out, nil
	}
	for id, bp := range p.Benchmark.Products {
		cfgClean := ""
		cfgDigest := ""
		if bp.Config != "" {
			cfgClean = filepath.Clean(bp.Config)
			var err error
			if cfgDigest, err = pathHash(filepath.Join(p.Root, cfgClean)); err != nil {
				return nil, err
			}
		}
		imgVal := ""
		if bp.Image != "" || bp.ImageRef != "" || bp.ImageID != "" {
			ep := benchmark.EnvironmentProfile{
				ID:         id,
				Image:      bp.Image,
				ImageRef:   bp.ImageRef,
				ImageID:    bp.ImageID,
				Platform:   bp.Platform,
				WorkDir:    bp.WorkDir,
				User:       bp.User,
				Entrypoint: bp.Entrypoint,
				Env:        bp.Env,
			}
			norm, err := ep.Normalized("benchmark.products." + id)
			if err != nil {
				return nil, err
			}
			if err := benchmark.ValidateLockedImageID(norm.ImageID, norm.ImageRef, "benchmark.products."+id); err != nil {
				return nil, err
			}
			imgVal = norm.ImageID
		}
		settingsObj := Object{}
		for k, v := range bp.Settings {
			settingsObj[k] = v
		}
		entry := make([]string, len(bp.Entrypoint))
		copy(entry, bp.Entrypoint)
		prodRow := Object{
			"product":       bp.Product,
			"entrypoint":    entry,
			"config":        cfgClean,
			"config_digest": cfgDigest,
			"image":         imgVal,
			"settings":      settingsObj,
		}
		if bp.Platform != "" {
			prodRow["platform"] = bp.Platform
		}
		if bp.WorkDir != "" {
			prodRow["workdir"] = bp.WorkDir
		}
		if bp.User != "" {
			prodRow["user"] = bp.User
		}
		if len(bp.Env) > 0 {
			envObj := Object{}
			for k, v := range bp.Env {
				envObj[k] = v
			}
			prodRow["env"] = envObj
		}
		out[id] = prodRow
	}
	return out, nil
}

func benchmarkProjectFiles(p *project.Project, runtime bool) (*projection, error) {
	x := &projection{sources: map[string]string{}, generated: map[string]string{}, execFiles: map[string]bool{}}
	files := map[string]identity.FileEntry{}
	paths := p.Agent.Editable
	baseProd := p.BenchmarkSolverBaseProduct()
	if runtime {
		paths = append([]string{p.Agent.Runtime}, p.Agent.Files...)
	} else if products.Builtin(baseProd) {
		hfs, err := products.HarnessFS(baseProd)
		if err != nil {
			return nil, err
		}
		if err := fs.WalkDir(hfs, ".", func(rel string, e fs.DirEntry, werr error) error {
			if werr != nil || rel == "." {
				return werr
			}
			dst := filepath.FromSlash(rel)
			if e.IsDir() {
				x.dirs = append(x.dirs, dst)
				return nil
			}
			data, err := fs.ReadFile(hfs, rel)
			if err != nil {
				return err
			}
			x.generated[dst] = string(data)
			if rel == "start" {
				x.execFiles[dst] = true
			}
			return nil
		}); err != nil {
			return nil, err
		}
		if slices.Equal(paths, []string{"start"}) {
			paths = nil
		} else if len(paths) > 0 && paths[0] == "@task" {
			x.generated["task.md"] = TaskPrompt
			paths = nil
		}
	} else {
		editableNames := slices.Clone(paths)
		if len(paths) > 0 && paths[0] == "@task" {
			editableNames = []string{"task.md"}
			x.generated["task.md"] = TaskPrompt
			paths = nil
		}
		x.generated["MANIFEST.md"] = Manifest(strings.Join(editableNames, ", "))
	}
	for name, text := range x.generated {
		files[name] = identity.FileEntry{Digest: textHash(text), Executable: x.execFiles[name]}
	}
	for _, name := range paths {
		target := filepath.Clean(name)
		if runtime {
			if p.FileProgram() {
				target = "."
			} else if name == p.Agent.Runtime {
				target = "program.py"
			} else {
				var err error
				if target, err = filepath.Rel(filepath.Dir(p.Agent.Runtime), name); err != nil {
					return nil, err
				}
			}
		}
		src := filepath.Join(p.Root, filepath.Clean(name))
		err := filepath.WalkDir(src, func(path string, e os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(src, path)
			if err != nil {
				return err
			}
			dst := filepath.Join(target, rel)
			if slices.ContainsFunc(strings.Split(dst, "/"), func(s string) bool {
				return s == "__pycache__" || s == ".git" || strings.HasSuffix(s, ".pyc") || strings.HasSuffix(s, ".pyo")
			}) {
				if path == src {
					return errors.New("reserved program input")
				}
				if e.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if e.IsDir() {
				if dst != "." {
					x.dirs = append(x.dirs, dst)
				}
				return nil
			}
			info, err := e.Info()
			if err != nil || !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
				return errors.New("expected unlinked program input")
			}
			digest, err := identity.File(path)
			if err != nil {
				return err
			}
			files[dst] = identity.FileEntry{Digest: digest, Executable: info.Mode()&0111 != 0}
			x.sources[dst] = path
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	var err error
	x.hash, err = identity.ProjectedLayout(files, x.dirs)
	return x, err
}

func directionalScore(spec benchmark.ScoreSpec, raw float64) float64 {
	if spec.Direction == "lower" {
		return spec.Max - raw
	}
	return raw
}

func findConformanceProof(root string, pack *benchmark.Pack, confOpts benchmark.ConformanceOptions) (string, Object, error) {
	key, err := benchmark.ProofKey(pack, confOpts)
	if err != nil {
		return "", nil, err
	}
	candidates := []string{
		filepath.Join(root, "proofs"),
		filepath.Join(root, ".hb", "proofs"),
		filepath.Join(filepath.Dir(pack.Root), "proofs"),
	}
	seen := map[string]bool{}
	for _, dir := range candidates {
		clean := filepath.Clean(dir)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		proofFile := filepath.Join(clean, key+".json")
		info, err := os.Lstat(proofFile)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		raw, err := os.ReadFile(proofFile)
		if err != nil {
			return "", nil, err
		}
		var rep benchmark.ConformanceReport
		if err := json.Unmarshal(raw, &rep); err != nil {
			return "", nil, fmt.Errorf("PROOF_INVALID: %w", err)
		}
		if rep.ProofKey != key || rep.PackID != pack.Lock.PackID {
			return "", nil, errors.New("PROOF_INVALID: proof record does not match its key")
		}
		digest, err := identity.File(proofFile)
		if err != nil {
			return "", nil, err
		}
		return key, Object{
			"proof_key": key,
			"status":    rep.Status,
			"source":    rep.Source,
			"infra_ok":  rep.InfraOK,
			"digest":    digest,
		}, nil
	}
	return key, nil, nil
}

func resolveBenchmark(p *project.Project, method Object) (*Plan, error) {
	pack := p.Pack
	if pack == nil {
		packDir, err := project.BenchmarkPackDir(p.Root, p.Benchmark.Pack)
		if err != nil {
			return nil, err
		}
		if pack, err = benchmark.LoadPack(packDir); err != nil {
			return nil, err
		}
		p.Pack = pack
	}
	editable, err := benchmarkProjectFiles(p, false)
	if err != nil {
		return nil, err
	}
	initial := editable.hash
	hashes, files, err := materials(p)
	if err != nil {
		return nil, err
	}
	host := site.Host()
	exe := host["executable"].(string)
	binary, err := identity.File(exe)
	if err != nil {
		return nil, err
	}
	engine, err := identity.Digest(Object{"native_sha256": binary, "host": host})
	if err != nil {
		return nil, err
	}
	stationAdapter := Object{}
	for _, key := range []string{"backend", "reserve_seconds", "stop_grace_seconds", "gateway_wait_share_max"} {
		if v, ok := p.Station.Raw[key]; ok {
			stationAdapter[key] = v
		}
	}
	solverRoleObj, solverImageID, err := benchmarkRoleObject(p, "solver")
	if err != nil {
		return nil, err
	}
	devRoleObj, devImageID, err := benchmarkRoleObject(p, "developer")
	if err != nil {
		return nil, err
	}
	verifierRoleObj, _, err := benchmarkRoleObject(p, "verifier")
	if err != nil {
		return nil, err
	}
	runtimeObj := Object{
		"solver":    solverRoleObj,
		"developer": devRoleObj,
		"verifier":  verifierRoleObj,
	}
	benchProducts, err := benchmarkProductsObject(p)
	if err != nil {
		return nil, err
	}
	if err := validateBenchmarkEnvironmentsAndMatrix(p, pack); err != nil {
		return nil, err
	}
	adapterVal, err := jsonValue(pack.Manifest)
	if err != nil {
		return nil, err
	}
	var protocolVal any
	if p.Protocol != nil {
		if protocolVal, err = jsonValue(p.Protocol); err != nil {
			return nil, err
		}
	}

	baseProd := p.BenchmarkSolverBaseProduct()
	solverName := baseProd
	if p.Agent.Product != "" {
		solverName = p.Agent.Product
	} else if solverName == "" {
		solverName = "hb-file-program"
	}
	settings := Object{}
	if len(p.Agent.Settings) > 0 {
		settings = maps.Clone(p.Agent.Settings)
	}
	solverBase := Object{"product": solverName, "base_product": baseProd, "runtime": binary, "model": p.Agent.Model}
	var runtimeProj *projection
	if products.Builtin(baseProd) {
		if prod, ok := p.Station.Products[baseProd]; ok {
			desc, err := products.Lookup(baseProd)
			if err != nil {
				return nil, err
			}
			progPath := filepath.Join(prod.Path, filepath.FromSlash(desc.Program))
			if progHash, err := identity.File(progPath); err == nil {
				solverBase["runtime"] = progHash
			} else if p.RoleBackend("solver") == benchmark.BackendDocker {
				solverBase["runtime"] = "docker:" + solverImageID
			} else {
				return nil, err
			}
		} else {
			solverBase["runtime"] = "docker:" + solverImageID
		}
	} else if baseProd == "" {
		runtimeProj, err = benchmarkProjectFiles(p, true)
		if err != nil {
			return nil, err
		}
		solverBase["runtime"], solverBase["entry"] = runtimeProj.hash, p.Agent.Runtime
		if p.FileProgram() {
			solverBase["command"] = p.Agent.Command
		} else {
			py := p.Interpreter
			solverBase["args"], solverBase["env"], solverBase["files"] = p.ProgramArgs(), p.Agent.Env, p.Agent.Files
			solverBase["python"] = Object{"path": py.Path, "target": py.Target, "sha256": py.SHA256}
		}
	}
	solver := maps.Clone(solverBase)
	solver["adapter"] = initial

	devName := p.Developer.Product
	developer := Object{"product": devName, "runtime": binary, "adapter": binary, "model": p.Developer.Model}
	if devName != "portable" {
		if dprod, ok := p.Station.Products[devName]; ok {
			ddesc, err := products.Lookup(devName)
			if err != nil {
				return nil, err
			}
			if dprogHash, err := identity.File(filepath.Join(dprod.Path, filepath.FromSlash(ddesc.Program))); err == nil {
				developer["runtime"] = dprogHash
			} else if p.RoleBackend("developer") == benchmark.BackendDocker {
				developer["runtime"] = "docker:" + devImageID
			} else {
				return nil, err
			}
		} else {
			developer["runtime"] = "docker:" + devImageID
		}
	}

	budget := Object{}
	for key, n := range p.Limits.RunBudget {
		budget[key] = n
	}
	runLimits := Object{
		"score_seconds": p.Limits.ScoreSeconds,
		"enter_seconds": p.Limits.EnterSeconds,
		"parallel_runs": p.Limits.Parallel,
		"run_seconds":   p.Agent.HoursPerTask * 3600,
		"run_budget":    budget,
	}
	limits := maps.Clone(runLimits)
	limits["dev_seconds"] = p.Developer.Hours * 3600
	limits["dev_budget"] = nil
	if n := p.Developer.Requests; n > 0 {
		limits["dev_budget"] = Object{"requests": n}
	}

	invalidReruns := 1
	if p.Protocol != nil {
		invalidReruns = p.Protocol.InvalidReruns
	}
	var passAtVal, tolVal any
	if pack.Manifest.Score.PassAt != nil {
		passAtVal = *pack.Manifest.Score.PassAt
	}
	if pack.Manifest.Score.Tolerance != nil {
		tolVal = *pack.Manifest.Score.Tolerance
	}
	grading := Object{
		"aggregate":      "mean",
		"failure_score":  pack.Manifest.Score.Failure,
		"invalid_reruns": invalidReruns,
		"min":            pack.Manifest.Score.Min,
		"max":            pack.Manifest.Score.Max,
		"pass_at":        passAtVal,
		"tolerance":      tolVal,
	}
	exam := maps.Clone(grading)
	exam["repeats"] = p.Exam.Repeats
	exam["uses"] = p.Exam.Uses
	exam["without_model"] = p.Exam.WithoutModel
	exam["compare"] = Object{"baseline": "harness"}

	return buildBenchmarkPlan(p, pack, method, editable, runtimeProj, hashes, files, host, exe, engine,
		stationAdapter, runtimeObj, benchProducts, adapterVal, protocolVal,
		solverName, devName, solverBase, solver, developer, settings, runLimits, limits, grading, exam)
}

func buildBenchmarkPlan(
	p *project.Project, pack *benchmark.Pack, method Object,
	editable, runtimeProj *projection, hashes, files []any,
	host Object, exe, engine string,
	stationAdapter, runtimeObj, benchProducts Object, adapterVal, protocolVal any,
	solverName, devName string, solverBase, solver, developer, settings, runLimits, limits, grading, exam Object,
) (*Plan, error) {
	initial := editable.hash
	requireConformance := p.Benchmark.RequireConformance || pack.Manifest.Source == "adapted"
	execProfiles, verifierEnvDigests, err := resolveAllExecutionProfileDigests(p, pack)
	if err != nil {
		return nil, err
	}
	confOpts, _, err := resolvePlanVerifierConformance(p)
	if err != nil {
		return nil, err
	}
	envsObj := Object{}
	for k, v := range pack.Lock.Environments {
		envsObj[k] = v
	}
	condition := Object{
		"schema":              1,
		"mode":                benchmark.ProjectMode,
		"pack_id":             pack.Lock.PackID,
		"public_pack_id":      pack.Lock.PublicPackID,
		"require_conformance": requireConformance,
		"pack_meta": Object{
			"scope":                   pack.Lock.Scope,
			"blind":                   pack.Lock.Blind,
			"previously_used":         pack.Lock.PreviouslyUsed,
			"dataset_id":              pack.Lock.DatasetID,
			"revision":                pack.Lock.Revision,
			"adapter_digest":          pack.Lock.AdapterDigest,
			"catalog_digest":          pack.Lock.CatalogDigest,
			"data_digest":             pack.Lock.DataDigest,
			"require_disjoint_groups": pack.Lock.RequireDisjointGroups,
			"environments":            envsObj,
			"reserved": Object{
				"count":      pack.Lock.Reserved.Count,
				"commitment": pack.Lock.Reserved.Commitment,
			},
		},
		"adapter":            adapterVal,
		"runtime":            runtimeObj,
		"execution_profiles": execProfiles,
		"solver_base":        solverBase,
		"benchmark_products": benchProducts,
		"settings":           settings,
		"protocol":           protocolVal,
		"limits":             runLimits,
		"grading":            grading,
		"exam":               exam,
		"station_adapter":    stationAdapter,
		"engine":             engine,
	}
	conditionID, err := identity.Digest(condition)
	if err != nil {
		return nil, err
	}

	groups := Object{}
	tasksObj := Object{}
	checksObj := Object{}
	samplesObj := Object{}
	all, order, skipped := []string{}, []string{}, []string{}
	sides, verifiers := map[string]string{}, map[string]string{}

	for i, lt := range pack.Lock.Tasks {
		catTask := pack.Catalog.Tasks[i]
		id := lt.ID
		groups[id] = lt.Group
		all = append(all, id)
		side := "practice"
		if lt.Split == benchmark.SplitReserved {
			side = "exam"
		}
		sides[id] = side
		judgeHash, err := benchmark.JudgeHash(pack, id, "score")
		if err != nil {
			return nil, err
		}
		verifierKey, err := identity.Digest(Object{
			"adapter":           pack.Lock.AdapterDigest,
			"score":             adapterVal.(map[string]any)["score"],
			"argv":              pack.Manifest.Commands.Score,
			"environment":       pack.Lock.Environments[lt.Environment],
			"runtime":           runtimeObj["verifier"],
			"execution_profile": verifierEnvDigests[lt.Environment],
		})
		if err != nil {
			return nil, err
		}
		verifiers[id] = verifierKey
		taskRow := Object{
			"split":       lt.Split,
			"group":       lt.Group,
			"environment": lt.Environment,
			"instruction": lt.Instruction,
			"workspace":   lt.Workspace,
			"private":     lt.Private,
			"judge_hash":  judgeHash,
			"verifier":    verifierKey,
		}
		if lt.SourceID != "" {
			taskRow["source_id"] = lt.SourceID
		}
		if len(lt.Checks) > 0 {
			chkMap := Object{}
			for k, v := range lt.Checks {
				chkMap[k] = v
			}
			taskRow["checks"] = chkMap
		}
		tasksObj[id] = taskRow

		if catTask.Checks == nil || catTask.Checks.Reference == "" {
			skipped = append(skipped, id)
			continue
		}
		order = append(order, id)
		chk := Object{"reference": lt.Checks["reference"]}
		if catTask.Checks.Wrong != "" {
			chk["wrong"] = lt.Checks["wrong"]
		}
		expectedSummary := Object{}
		for kind, key := range map[string]string{"reference": "score", "wrong": "wrong_score", "nop": "empty_score"} {
			if want, ok := catTask.Checks.Expected[kind]; ok {
				chk[key] = directionalScore(pack.Manifest.Score, want)
				expectedSummary[kind] = want
			}
		}
		checksObj[id] = chk
		digest, err := identity.Digest(chk)
		if err != nil {
			return nil, err
		}
		samplesObj[id] = Object{"digest": digest, "expected": expectedSummary}
	}

	split := Object{"practice": p.Tasks.Practice, "exam": p.ExamTasks()}
	arms := []any{Object{"id": "initial", "product": solverName, "harness": initial}}
	evaluation := Object{
		"mode":                benchmark.ProjectMode,
		"condition_id":        conditionID,
		"pack_id":             pack.Lock.PackID,
		"public_pack_id":      pack.Lock.PublicPackID,
		"pack_scope":          pack.Lock.Scope,
		"require_conformance": requireConformance,
		"adapter_digest":      pack.Lock.AdapterDigest,
		"adapter":             adapterVal,
		"station_adapter":     stationAdapter,
		"direction":           pack.Manifest.Score.Direction,
		"grading":             grading,
		"tasks":               tasksObj,
		"split":               split,
		"groups":              groups,
		"environments":        envsObj,
		"runtime":             runtimeObj,
		"execution_profiles":  execProfiles,
		"protocol":            protocolVal,
		"model":               p.Agent.Model,
		"settings":            settings,
		"limits":              runLimits,
		"arms":                arms,
		"score_seconds":       p.Limits.ScoreSeconds,
		"engine":              engine,
	}
	eid, err := identity.Digest(evaluation)
	if err != nil {
		return nil, err
	}

	service, err := identity.Digest(p.Station.Models)
	if err != nil {
		return nil, err
	}
	proofKey, proofObj, err := findConformanceProof(p.Root, pack, confOpts)
	if err != nil {
		return nil, err
	}
	target := "deliver"
	if len(p.ExamTasks()) == 0 {
		target = "try"
	}
	sandbox := site.Backend
	if !p.RequiresTrustedNative() {
		sandbox = benchmark.BackendDocker
	}
	scope := Object{"sandbox": sandbox, "tasks": nil, "repeats": 1}
	inputs := Object{
		"mode":                benchmark.ProjectMode,
		"condition_id":        conditionID,
		"evaluation_id":       eid,
		"pack_id":             pack.Lock.PackID,
		"public_pack_id":      pack.Lock.PublicPackID,
		"require_conformance": requireConformance,
		"products":            Object{"solver": solver, "developer": developer, "benchmark": benchProducts},
		"runtime":             runtimeObj,
		"execution_profiles":  execProfiles,
		"protocol":            protocolVal,
		"harness":             initial,
		"method_id":           method["method_id"],
		"materials":           hashes,
		"settings":            settings,
		"developer":           p.Station.Raw["developer"],
		"limits":              limits,
		"exam":                exam,
		"target":              target,
		"checks":              checksObj,
		"conformance_proof":   proofObj,
		"new_verifier":        true,
		"model_service":       service,
		"scope":               scope,
		"material_files":      files,
		"registered":          []any{},
	}
	var examBackendSummary Object
	if p.RemoteExam() {
		eb, err := verifyRemoteExamDescriptor(p, inputs, evaluation)
		if err != nil {
			return nil, err
		}
		if err := verifyBenchmarkRemoteDescriptor(p, pack); err != nil {
			return nil, err
		}
		inputs["exam_backend"] = eb
		examBackendSummary = eb
	}
	id, err := identity.Digest(inputs)
	if err != nil {
		return nil, err
	}

	binding := Object{
		"evaluation":       eid,
		"pack_id":          pack.Lock.PackID,
		"adapter_digest":   pack.Lock.AdapterDigest,
		"checks":           checksObj,
		"verifier_runtime": runtimeObj["verifier"],
		"new_verifier":     true,
		"solver":           solver,
		"harness":          initial,
		"run_seconds":      limits["run_seconds"],
	}
	session := qualification.Session{
		Resume: true,
		Request: qualification.Request{
			Root:      filepath.Join(p.Root, "task-check"),
			Binding:   binding,
			Order:     order,
			Tasks:     all,
			Verifiers: verifiers,
			Sides:     sides,
		},
	}

	ruleLabel := fmt.Sprintf("adapter:%s@%s", pack.Manifest.ID, pack.Manifest.Revision)
	scoring := Object{
		"aggregate":      "mean",
		"failure_score":  pack.Manifest.Score.Failure,
		"invalid_reruns": invalidRerunsOf(grading),
		"direction":      pack.Manifest.Score.Direction,
		"min":            pack.Manifest.Score.Min,
		"max":            pack.Manifest.Score.Max,
		"pass_at":        grading["pass_at"],
		"rule":           ruleLabel,
		"grader":         strings.Join(pack.Manifest.Commands.Score, " "),
		"field":          benchmark.GradeFile + ":raw_score",
	}
	programSummary := benchmarkProgramSummary(p, solverName)
	conformanceSummary := Object{"status": benchmark.ConformanceUnverified, "proof_key": proofKey, "source": pack.Manifest.Source}
	if proofObj != nil {
		conformanceSummary = proofObj
	}
	isolation := !p.RequiresTrustedNative()
	warn := site.Warning
	if isolation {
		warn = dockerWarning
	}
	summary := Object{
		"schema_version":  1,
		"stage":           "evaluation",
		"mode":            benchmark.ProjectMode,
		"name":            p.Name,
		"target":          target,
		"method":          p.Developer.Method,
		"site":            p.Station.Path,
		"launch_issues":   p.Station.LaunchIssues(),
		"method_id":       method["method_id"],
		"tasks":           Object{"practice": len(p.Tasks.Practice), "exam": len(p.ExamTasks())},
		"models":          Object{"solver": p.Agent.Model, "developer": p.Developer.Model},
		"solver":          solverName,
		"developer":       devName,
		"isolation":       isolation,
		"warning":         warn,
		"host":            host,
		"budget":          p.Budget(),
		"plan_id":         id,
		"condition_id":    conditionID,
		"evaluation_id":   eid,
		"pack_id":         pack.Lock.PackID,
		"public_pack_id":  pack.Lock.PublicPackID,
		"conformance":     conformanceSummary,
		"runtime":         runtimeObj,
		"protocol":        protocolVal,
		"scoring":         scoring,
		"initial_harness": initial,
		"checks":          order,
		"scope":           scope,
		"materials":       files,
		"check_samples":   samplesObj,
		"not_selected":    skipped,
		"program":         programSummary,
		"split":           split,
	}
	if examBackendSummary != nil {
		summary["exam_backend"] = examBackendSummary
	}
	layout := &project.TaskLayout{Tasks: tasksObj, Checks: checksObj}
	return &Plan{
		Project:    p,
		Layout:     layout,
		Session:    session,
		Method:     method,
		Evaluation: evaluation,
		Inputs:     inputs,
		Summary:    summary,
		ID:         id,
		Executable: exe,
		editable:   editable,
		runtime:    runtimeProj,
	}, nil
}

func invalidRerunsOf(grading Object) int {
	if n, ok := grading["invalid_reruns"].(int); ok {
		return n
	}
	return 1
}

func benchmarkProgramSummary(p *project.Project, solverName string) Object {
	editable := slices.Clone(p.Agent.Editable)
	if len(editable) == 1 && editable[0] == "@task" && !p.FileProgram() {
		editable = []string{"task.md"}
	}
	entry := solverName
	if p.FileProgram() {
		entry = filepath.Join(p.Agent.Runtime, p.Agent.Command[0])
	} else if p.Agent.Runtime != "" {
		entry = p.Agent.Runtime
	}
	return Object{
		"mode":         benchmark.ProjectMode,
		"product":      solverName,
		"entry":        entry,
		"editable":     editable,
		"submission":   p.Pack.Manifest.Submission.Kind,
		"harness_args": []any{},
	}
}

func (p *Plan) benchmarkExamBinding() (Object, error) {
	ev, in := p.Evaluation, p.Inputs
	if ev == nil || in == nil || p.Project == nil || p.Project.Pack == nil {
		return nil, errors.New("unresolved benchmark plan")
	}
	pack := p.Project.Pack
	tasks, _ := ev["tasks"].(Object)
	checks, _ := in["checks"].(Object)
	groups, _ := ev["groups"].(Object)
	practice := Object{}
	practiceEnvs := Object{}
	for _, id := range p.Project.Tasks.Practice {
		task, ok := tasks[id].(Object)
		if !ok {
			return nil, errors.New("practice task missing from benchmark evaluation")
		}
		practice[id] = Object{"task": task, "check": checks[id], "group": groups[id]}
		envName, _ := task["environment"].(string)
		practiceEnvs[envName] = pack.Lock.Environments[envName]
	}
	limits, _ := in["limits"].(Object)
	exam, _ := in["exam"].(Object)
	rt, _ := in["runtime"].(Object)
	prods, _ := in["products"].(Object)
	if limits == nil || exam == nil || rt == nil || prods == nil {
		return nil, errors.New("unresolved benchmark plan inputs")
	}
	practiceExecProfiles := Object{}
	if allExec, ok := ev["execution_profiles"].(Object); ok {
		if byEnv, ok := allExec["environments"].(Object); ok {
			for envName := range practiceEnvs {
				if row, has := byEnv[envName]; has {
					practiceExecProfiles[envName] = row
				}
			}
		}
	}
	binding := Object{
		"mode":                        benchmark.ProjectMode,
		"public_pack_id":              pack.Lock.PublicPackID,
		"require_conformance":         in["require_conformance"],
		"adapter_digest":              ev["adapter_digest"],
		"adapter":                     ev["adapter"],
		"direction":                   ev["direction"],
		"grading":                     ev["grading"],
		"score_seconds":               ev["score_seconds"],
		"practice":                    practice,
		"practice_environments":       practiceEnvs,
		"practice_execution_profiles": practiceExecProfiles,
		"runtime": Object{
			"solver":   rt["solver"],
			"verifier": rt["verifier"],
		},
		"harness":            in["harness"],
		"solver":             prods["solver"],
		"benchmark_products": prods["benchmark"],
		"settings":           in["settings"],
		"protocol":           in["protocol"],
		"new_verifier":       in["new_verifier"],
		"limits": Object{
			"run_seconds":   limits["run_seconds"],
			"run_budget":    limits["run_budget"],
			"score_seconds": limits["score_seconds"],
			"parallel_runs": limits["parallel_runs"],
		},
		"exam": Object{
			"repeats":        exam["repeats"],
			"uses":           exam["uses"],
			"without_model":  exam["without_model"],
			"aggregate":      exam["aggregate"],
			"failure_score":  exam["failure_score"],
			"invalid_reruns": exam["invalid_reruns"],
		},
	}
	digest, err := identity.Digest(binding)
	if err != nil {
		return nil, err
	}
	return Object{"digest": digest, "fields": binding}, nil
}

func (p *Plan) freezeBenchmarkPack(ctx context.Context, state string) (string, error) {
	if p.Experiment != nil || p.studyBase != nil || len(p.Project.Tasks.Exam) == 0 {
		return "", errors.New("an exam pack needs a complete benchmark project with reserved tasks")
	}
	return p.freezeBenchmark(ctx, state, p.ID, true)
}

func unsealDir(root string) {
	filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if err == nil && e.IsDir() {
			os.Chmod(path, 0700)
		}
		return nil
	})
}

func copyBenchmarkTree(ctx context.Context, src, dst string) error {
	return filepath.WalkDir(src, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if rel != "." && e.Name() == "__pycache__" {
			if e.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if e.IsDir() {
			return os.MkdirAll(target, 0700)
		}
		return copyFile(path, target)
	})
}

func (p *Plan) benchmarkConformanceGate(prefix []string) (code, message, nextAction string, nextCommand []string, blocked bool) {
	if p == nil || p.Project == nil || !p.Project.IsBenchmark() {
		return "", "", "", nil, false
	}
	packRel := filepath.Clean(p.Project.Benchmark.Pack)
	if filepath.Base(packRel) == benchmark.LockFile {
		packRel = filepath.Dir(packRel)
	}
	checkCmd := append(slices.Clone(prefix), "bench", "check", "--pack", packRel, "--conformance", "all")
	proofObj, _ := p.Inputs["conformance_proof"].(Object)
	if proofObj != nil {
		if infraOK, ok := proofObj["infra_ok"].(bool); ok && !infraOK {
			return "CONFORMANCE_INFRA_ERROR",
				"CONFORMANCE_INFRA_ERROR: stored conformance proof recorded an adapter or oracle infrastructure failure; fix the adapter and re-run hb-host bench check --conformance all.",
				"resolve_issues", checkCmd, true
		}
		if proofObj["status"] == benchmark.ConformanceMismatch {
			return "CONFORMANCE_MISMATCH",
				"CONFORMANCE_MISMATCH: stored conformance proof shows scorer and independent oracle diverged; resolve the mismatch and re-run hb-host bench check --conformance all.",
				"resolve_issues", checkCmd, true
		}
	}
	req, _ := p.Inputs["require_conformance"].(bool)
	if !req && p.Project.Benchmark != nil && p.Project.Pack != nil && p.Project.Pack.Manifest != nil {
		req = p.Project.Benchmark.RequireConformance || p.Project.Pack.Manifest.Source == "adapted"
	}
	if req && (proofObj == nil || proofObj["status"] != benchmark.ConformanceVerified || proofObj["infra_ok"] != true) {
		return "CONFORMANCE_REQUIRED",
			fmt.Sprintf("CONFORMANCE_REQUIRED: verified conformance proof is required; run hb-host bench check --pack %s --conformance all.", packRel),
			"bench_check", checkCmd, true
	}
	return "", "", "", nil, false
}

func (p *Plan) freezeBenchmark(ctx context.Context, state, accepted string, examPack bool) (string, error) {
	if p.ID != accepted || p.Inputs["target"] != "deliver" {
		return "", errors.New("PLAN_CHANGED: expected an approved optimization")
	}
	if _, msg, _, _, blocked := p.benchmarkConformanceGate([]string{"hb-host"}); blocked {
		return "", errors.New(msg)
	}
	roles := []string{"solver", "developer", "verifier"}
	if examPack {
		roles = []string{"solver", "verifier"}
	}
	if p.Project.RequiresTrustedNative(roles...) && os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return "", errors.New("Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.")
	}
	if actual, err := filepath.EvalSymlinks(state); err != nil || actual != state || !filepath.IsAbs(state) {
		return "", errors.New("invalid experiment directory")
	}
	dest := filepath.Join(state, "frozen")
	if _, err := os.Lstat(dest); !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("unrecorded frozen inputs; preserve this state and use a new experiment")
	}
	if err := p.Recheck(ctx); err != nil {
		return "", err
	}
	report := p.Session.Read()
	if report.Reason != "" {
		return "", errors.New(report.Reason)
	}
	stage, err := os.MkdirTemp(state, ".freezing-")
	if err != nil {
		return "", err
	}
	defer func() {
		unsealDir(stage)
		os.RemoveAll(stage)
	}()

	// Copy the sealed benchmark pack intact (including all private scoring files
	// required for formal grading!) and verify its lock.
	frozenPackDir := filepath.Join(stage, "pack")
	if err := copyBenchmarkTree(ctx, p.Project.Pack.Root, frozenPackDir); err != nil {
		return "", err
	}
	verifiedPack, err := benchmark.LoadPack(frozenPackDir)
	if err != nil {
		return "", err
	}
	if verifiedPack.Lock.PackID != p.Project.Pack.Lock.PackID || verifiedPack.Lock.PublicPackID != p.Project.Pack.Lock.PublicPackID {
		return "", errors.New("PLAN_CHANGED: benchmark pack changed while freezing")
	}

	if p.Project.Benchmark.Protocol != "" {
		protoSrc := filepath.Join(p.Project.Root, filepath.Clean(p.Project.Benchmark.Protocol))
		protoDst := filepath.Join(stage, "protocol.toml")
		if err := copyFile(protoSrc, protoDst); err != nil {
			return "", err
		}
		proto, err := benchmark.LoadComparisonProtocol(protoDst)
		if err != nil {
			return "", err
		}
		if got, err := jsonValue(proto); err != nil || mustCanonical(got) != mustCanonical(p.Inputs["protocol"]) {
			return "", errors.New("PLAN_CHANGED: comparison protocol changed while freezing")
		}
	}

	if err := p.stageBenchmarkScenario(ctx, stage); err != nil {
		return "", err
	}
	if err := p.copyMaterials(ctx, stage); err != nil {
		return "", err
	}
	for name, data := range map[string]Object{"method": p.Method, "evaluation": p.Evaluation, "validation": report.Report} {
		if err := writeRecord(filepath.Join(stage, name+".json"), data); err != nil {
			return "", err
		}
	}
	if err := p.Recheck(ctx); err != nil {
		return "", err
	}
	if latest := p.Session.Read(); latest.Reason != "" || latest.Report["directory"] != report.Report["directory"] {
		return "", errors.New("qualification changed during approval")
	}
	if err := p.freezeAssets(ctx, stage); err != nil {
		return "", err
	}
	hash, err := identity.Check(stage, p.Inputs, accepted, "")
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.Rename(stage, dest); err != nil {
		return "", err
	}
	if err := readOnly(dest); err != nil {
		return "", err
	}
	if _, err := benchmark.LoadPack(filepath.Join(dest, "pack")); err != nil {
		return "", err
	}
	return identity.Check(dest, p.Inputs, accepted, hash)
}

func mustCanonical(v any) string {
	raw, _ := identity.Canonical(v)
	return string(raw)
}

func (p *Plan) stageBenchmarkScenario(ctx context.Context, stage string) error {
	scene := filepath.Join(stage, "scenario")
	if err := os.MkdirAll(scene, 0700); err != nil {
		return err
	}
	if err := p.initial(filepath.Join(scene, "harness")); err != nil {
		return err
	}
	if p.runtime != nil {
		if err := p.runtime.stage(filepath.Join(scene, "runtime")); err != nil {
			return err
		}
	}
	rows := []any{}
	groups := p.Evaluation["groups"].(Object)
	for _, id := range p.Session.Tasks {
		if err := ctx.Err(); err != nil {
			return err
		}
		row := Object{"id": id, "group": groups[id]}
		if p.Session.Sides[id] == "practice" {
			tp, err := p.Project.Pack.TaskPaths(id)
			if err != nil {
				return err
			}
			row["files"] = "practice/" + id
			if err := copyFile(tp.Instruction, filepath.Join(scene, "practice", id, "instruction.md")); err != nil {
				return err
			}
			if err := copyBenchmarkTree(ctx, tp.Workspace, filepath.Join(scene, "practice", id, "environment")); err != nil {
				return err
			}
		}
		rows = append(rows, row)
	}
	commands := Object{}
	for _, op := range []string{"run", "score", "enter", "invalid"} {
		commands[op] = []string{p.Executable, "_worker", op}
	}
	cfg := Object{
		"mode":               benchmark.ProjectMode,
		"pack":               "../pack",
		"pack_id":            p.Project.Pack.Lock.PackID,
		"public_pack_id":     p.Project.Pack.Lock.PublicPackID,
		"tasks":              rows,
		"split":              p.Evaluation["split"],
		"commands":           commands,
		"score":              Object{"file": benchmark.GradeFile, "key": "raw_score"},
		"initial_harness":    "harness",
		"limits":             p.Inputs["limits"],
		"models":             p.Summary["models"],
		"exam":               p.Inputs["exam"],
		"runtime":            p.Inputs["runtime"],
		"execution_profiles": p.Inputs["execution_profiles"],
		"protocol":           p.Inputs["protocol"],
		"developer": Object{
			"command":   []string{p.Executable, "_developer"},
			"product":   p.Project.Developer.Product,
			"method":    p.Project.Developer.Method,
			"method_id": p.Inputs["method_id"],
			"backend":   p.Project.RoleBackend("developer"),
		},
		"solver_settings": p.Inputs["settings"],
	}
	return writeRecord(filepath.Join(scene, "scenario.json"), cfg)
}

func (p *Plan) qualifyBenchmark(ctx context.Context, only string, notify func(int, string)) (Object, error) {
	if p.Project.RequiresTrustedNative("verifier") && os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return nil, errors.New("Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.")
	}
	if len(p.Session.Order) == 0 {
		return nil, errors.New("SAMPLES_REQUIRED: declare task checks (reference and wrong samples) in catalog.json to run plan --test")
	}
	runner, cleanup, err := p.NewVerifierRunner("")
	if err != nil {
		return nil, err
	}
	defer cleanup()

	bv := &benchmarkVerifier{Plan: p, runner: runner, notify: notify}
	defer bv.close()

	session := p.Session
	session.Only = only
	return session.Run(ctx, bv)
}

type benchmarkVerifier struct {
	*Plan
	runner  benchmark.Runner
	scratch string
	notify  func(int, string)
}

func (bv *benchmarkVerifier) close() {
	if bv.scratch != "" {
		unsealDir(bv.scratch)
		os.RemoveAll(bv.scratch)
	}
}

func (bv *benchmarkVerifier) Prepare(ctx context.Context, _ string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	bv.scratch, err = os.MkdirTemp("", "hb-bench-qualify-")
	if err != nil {
		return err
	}
	return os.Chmod(bv.scratch, 0o700)
}

func (bv *benchmarkVerifier) Execute(ctx context.Context, dest string, index int, id string) error {
	if bv.notify != nil {
		bv.notify(index, id)
	}
	folder := filepath.Join(dest, id)
	if err := os.Mkdir(folder, 0700); err != nil {
		return err
	}
	pack := bv.Project.Pack
	tp, err := pack.TaskPaths(id)
	if err != nil {
		return err
	}
	baseHash, err := pack.BaselineHash(id)
	if err != nil {
		return err
	}
	taskScratch := filepath.Join(bv.scratch, fmt.Sprintf("%d-%s", index, id))
	if err := os.MkdirAll(taskScratch, 0700); err != nil {
		return err
	}

	timeout := time.Duration(bv.Project.Limits.ScoreSeconds * float64(time.Second))
	if timeout <= 0 {
		timeout = benchmark.DefaultCallTimeout
	}

	captureAndGrade := func(name, wsDir string) (string, *benchmark.Grade, error) {
		subDir := filepath.Join(taskScratch, "sub-"+name)
		if _, err := benchmark.Capture(tp.Workspace, wsDir, subDir, pack.Manifest.Submission, baseHash); err != nil {
			return "", nil, fmt.Errorf("%s (%s capture): %w", id, name, err)
		}
		outDir := filepath.Join(folder, "grade-"+name)
		g, err := benchmark.ScoreSubmission(ctx, pack, id, subDir, outDir, benchmark.GradeOptions{
			Runner:  bv.runner,
			Timeout: timeout,
		})
		if err != nil {
			return "", nil, fmt.Errorf("%s (%s score): %w", id, name, err)
		}
		if !g.InfraOK {
			return "", nil, fmt.Errorf("%s (%s verifier infra failure): %s", id, name, g.Reason)
		}
		return subDir, g, nil
	}

	refSub, refGrade, err := captureAndGrade("reference", tp.Reference)
	if err != nil {
		return err
	}
	if refGrade.Validity != benchmark.ValidityValid || refGrade.RawScore == nil {
		return fmt.Errorf("%s: reference sample did not produce a valid score (%s: %s)", id, refGrade.Validity, refGrade.Reason)
	}
	_, nopGrade, err := captureAndGrade("nop", tp.Workspace)
	if err != nil {
		return err
	}
	replayGrade, err := benchmark.ScoreSubmission(ctx, pack, id, refSub, filepath.Join(folder, "grade-replay"), benchmark.GradeOptions{
		Runner:  bv.runner,
		Timeout: timeout,
	})
	if err != nil {
		return fmt.Errorf("%s (replay score): %w", id, err)
	}
	if !replayGrade.InfraOK || replayGrade.Validity != benchmark.ValidityValid || replayGrade.RawScore == nil {
		return fmt.Errorf("%s: replay sample failed (%s: %s)", id, replayGrade.GradeStatus, replayGrade.Reason)
	}

	spec := pack.Manifest.Score
	nopEff, _ := nopGrade.EffectiveScore(spec)
	rawScores := Object{
		"reference": *refGrade.RawScore,
		"nop":       nopEff,
		"replay":    *replayGrade.RawScore,
	}
	result := Object{
		"passed":     true,
		"product":    "ok",
		"reference":  directionalScore(spec, *refGrade.RawScore),
		"nop":        directionalScore(spec, nopEff),
		"replay":     directionalScore(spec, *replayGrade.RawScore),
		"raw_scores": rawScores,
		"direction":  spec.Direction,
		"judge_hash": refGrade.JudgeHash,
	}
	if tp.Wrong != "" {
		_, wrongGrade, err := captureAndGrade("wrong", tp.Wrong)
		if err != nil {
			return err
		}
		wrongEff, _ := wrongGrade.EffectiveScore(spec)
		rawScores["wrong"] = wrongEff
		result["wrong"] = directionalScore(spec, wrongEff)
	}

	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(folder, "result.json"), append(raw, '\n'), 0600)
}

func (bv *benchmarkVerifier) Recheck(ctx context.Context) error {
	return bv.Plan.Recheck(ctx)
}

func verifyBenchmarkRemoteDescriptor(p *project.Project, pack *benchmark.Pack) error {
	raw, err := os.ReadFile(filepath.Join(p.Root, p.Exam.Descriptor))
	if err != nil {
		return errors.New("PLAN_CHANGED: exam descriptor unreadable")
	}
	desc, err := examproto.VerifyDescriptor(raw, p.Exam.ServerKey)
	if err != nil {
		return fmt.Errorf("PLAN_CHANGED: %w", err)
	}
	if desc["mode"] != benchmark.ProjectMode || desc["exam_protocol"] != examproto.ExamProtocolBenchmarkV1 {
		return errors.New("EXAM_PROTOCOL_MISMATCH: remote exam descriptor does not use benchmark paired protocol")
	}
	if desc["public_pack_id"] != pack.Lock.PublicPackID {
		return errors.New("PLAN_CHANGED: public pack identity differs from signed exam descriptor")
	}
	return nil
}

func defaultBenchmarkSolverProductID(p *project.Project) string {
	if p.Agent.Product != "" {
		return p.Agent.Product
	}
	if p.FileProgram() {
		return "hb-file-program"
	}
	if base := p.BenchmarkSolverBaseProduct(); base != "" {
		return base
	}
	return "hb-program"
}

func solverProductIDs(p *project.Project) []string {
	seen := map[string]bool{}
	var out []string
	def := defaultBenchmarkSolverProductID(p)
	if def != "" {
		seen[def] = true
		out = append(out, def)
	}
	if p.Benchmark != nil {
		for _, id := range slices.Sorted(maps.Keys(p.Benchmark.Products)) {
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

func validateBenchmarkEnvironmentsAndMatrix(p *project.Project, pack *benchmark.Pack) error {
	if p.Benchmark == nil {
		return nil
	}
	for id, ep := range p.Benchmark.Environments {
		norm, err := ep.Normalized("benchmark.environments." + id)
		if err != nil {
			return err
		}
		if norm.IsContainer() {
			if err := benchmark.ValidateLockedImageID(norm.ImageID, norm.ImageRef, "benchmark.environments."+id); err != nil {
				return err
			}
			if err := benchmark.ValidateContainerWorkDir(norm.WorkDir); err != nil {
				return err
			}
			if err := benchmark.ValidateContainerUser(norm.User); err != nil {
				return err
			}
		}
	}
	for envID, prods := range p.Benchmark.Matrix {
		_, inPack := pack.Catalog.Environments[envID]
		_, inProj := p.Benchmark.Environments[envID]
		if !inPack && !inProj {
			return fmt.Errorf("BENCHMARK_CONFIG: benchmark.matrix.%s references undeclared environment", envID)
		}
		for prodID, mb := range prods {
			label := fmt.Sprintf("benchmark.matrix.%s.%s", envID, prodID)
			norm, err := mb.EnvironmentProfile.Normalized(label)
			if err != nil {
				return err
			}
			if norm.IsContainer() {
				if err := benchmark.ValidateLockedImageID(norm.ImageID, norm.ImageRef, label); err != nil {
					return err
				}
			}
			for rName, sub := range map[string]*benchmark.EnvironmentProfile{"solver": mb.Solver, "developer": mb.Developer, "verifier": mb.Verifier} {
				if sub == nil {
					continue
				}
				subLabel := label + "." + rName
				sNorm, err := sub.Normalized(subLabel)
				if err != nil {
					return err
				}
				if sNorm.IsContainer() {
					if err := benchmark.ValidateLockedImageID(sNorm.ImageID, sNorm.ImageRef, subLabel); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

func resolveAllExecutionProfileDigests(p *project.Project, pack *benchmark.Pack) (Object, map[string]string, error) {
	prods := solverProductIDs(p)
	byEnv := Object{}
	verifierByEnv := map[string]string{}

	for _, envID := range slices.Sorted(maps.Keys(pack.Catalog.Environments)) {
		solverObj := Object{}
		for _, prodID := range prods {
			ep, err := resolveProjectExecutionProfile(p, pack, envID, prodID, "solver")
			if err != nil {
				return nil, nil, err
			}
			d, err := ep.Digest()
			if err != nil {
				return nil, nil, err
			}
			solverObj[prodID] = d
		}
		vProf, err := resolveProjectExecutionProfile(p, pack, envID, "verifier", "verifier")
		if err != nil {
			return nil, nil, err
		}
		vd, err := vProf.Digest()
		if err != nil {
			return nil, nil, err
		}
		verifierByEnv[envID] = vd
		byEnv[envID] = Object{
			"solver":   solverObj,
			"verifier": vd,
		}
	}

	devProf, err := resolveProjectExecutionProfile(p, pack, "", p.Developer.Product, "developer")
	if err != nil {
		return nil, nil, err
	}
	devDigest, err := devProf.Digest()
	if err != nil {
		return nil, nil, err
	}
	return Object{
		"environments": byEnv,
		"developer":    devDigest,
	}, verifierByEnv, nil
}

func execProfileToEnv(ep benchmark.ExecutionProfile) benchmark.EnvironmentProfile {
	return benchmark.EnvironmentProfile{
		ID:         ep.Role,
		Backend:    ep.Backend,
		ImageRef:   ep.ImageRef,
		ImageID:    ep.ImageID,
		Platform:   ep.Platform,
		WorkDir:    ep.WorkDir,
		User:       ep.User,
		Entrypoint: slices.Clone(ep.Entrypoint),
		Env:        maps.Clone(ep.Env),
		Mounts:     slices.Clone(ep.Mounts),
		Network:    ep.Network,
	}
}

func resolveProjectExecutionProfile(p *project.Project, pack *benchmark.Pack, envID, productID, role string) (benchmark.ExecutionProfile, error) {
	switch role {
	case "developer":
		devProf, err := benchmark.ResolveRoleBaseExecutionProfile("developer", p.RoleConfig("developer"), "/work")
		if err != nil {
			return benchmark.ExecutionProfile{}, err
		}
		if productID == "" {
			productID = p.Developer.Product
		}
		devProf.Product = productID
		devProf.TaskEnvironment = envID
		if envID != "" && p.Benchmark != nil && p.Benchmark.Matrix != nil {
			if byProd, ok := p.Benchmark.Matrix[envID]; ok {
				var ovs []benchmark.EnvironmentProfile
				if mb, has := byProd["developer"]; has {
					if ov, ok, mErr := mb.ForRole("developer"); mErr != nil {
						return benchmark.ExecutionProfile{}, mErr
					} else if ok {
						ovs = append(ovs, ov)
					}
				}
				if productID != "" && productID != "developer" {
					if mb, has := byProd[productID]; has && mb.Developer != nil && !mb.Developer.IsEmpty() {
						ovs = append(ovs, *mb.Developer)
					}
				}
				if len(ovs) > 0 {
					merged, rErr := benchmark.ResolveExecutionProfile(execProfileToEnv(devProf), benchmark.EnvironmentProfile{ID: productID, Backend: devProf.Backend}, "developer", ovs...)
					if rErr != nil {
						return benchmark.ExecutionProfile{}, rErr
					}
					merged.CPUs, merged.MemoryMiB, merged.PIDs = devProf.CPUs, devProf.MemoryMiB, devProf.PIDs
					merged.TaskEnvironment = envID
					return merged, nil
				}
			}
		}
		return devProf, nil

	case "verifier":
		vProf, err := benchmark.ResolveRoleBaseExecutionProfile("verifier", p.RoleConfig("verifier"), "/hb/adapter")
		if err != nil {
			return benchmark.ExecutionProfile{}, err
		}
		vProf.Product = "verifier"
		vProf.TaskEnvironment = envID
		if envID != "" {
			catEnv, err := benchmark.ParseCatalogEnvironment(envID, pack.Catalog.Environments[envID])
			if err != nil {
				return benchmark.ExecutionProfile{}, err
			}
			var projEnv benchmark.EnvironmentProfile
			if p.Benchmark != nil {
				projEnv = p.Benchmark.Environments[envID]
			}
			taskEnv, err := benchmark.MergeTaskEnvironment(catEnv, projEnv)
			if err != nil {
				return benchmark.ExecutionProfile{}, err
			}
			if vProf.Backend == benchmark.BackendDocker && taskEnv.Platform != "" && vProf.Platform != "" && taskEnv.Platform != vProf.Platform {
				return benchmark.ExecutionProfile{}, &benchmark.EnvironmentError{
					Code:   benchmark.ErrCodeEnvironmentIncompatible,
					Detail: fmt.Sprintf("verifier platform %q conflicts with task environment %q platform %q", vProf.Platform, envID, taskEnv.Platform),
				}
			}
			if p.Benchmark != nil && p.Benchmark.Matrix != nil {
				if byProd, ok := p.Benchmark.Matrix[envID]; ok {
					var ovs []benchmark.EnvironmentProfile
					if mb, has := byProd["verifier"]; has {
						if ov, ok, mErr := mb.ForRole("verifier"); mErr != nil {
							return benchmark.ExecutionProfile{}, mErr
						} else if ok {
							ovs = append(ovs, ov)
						}
					}
					if productID != "" && productID != "verifier" {
						if mb, has := byProd[productID]; has && mb.Verifier != nil && !mb.Verifier.IsEmpty() {
							ovs = append(ovs, *mb.Verifier)
						}
					}
					if len(ovs) > 0 {
						merged, rErr := benchmark.ResolveExecutionProfile(execProfileToEnv(vProf), benchmark.EnvironmentProfile{ID: "verifier", Backend: vProf.Backend}, "verifier", ovs...)
						if rErr != nil {
							return benchmark.ExecutionProfile{}, rErr
						}
						merged.CPUs, merged.MemoryMiB, merged.PIDs = vProf.CPUs, vProf.MemoryMiB, vProf.PIDs
						merged.TaskEnvironment = envID
						return merged, nil
					}
				}
			}
		}
		return vProf, nil

	case "solver":
		defID := defaultBenchmarkSolverProductID(p)
		if productID == "" {
			productID = defID
		}
		_, inBenchProds := p.Benchmark.Products[productID]
		approved := inBenchProds ||
			productID == defID ||
			productID == p.Agent.Product ||
			productID == p.BenchmarkSolverBaseProduct() ||
			(p.FileProgram() && productID == "hb-file-program")
		if !approved {
			return benchmark.ExecutionProfile{}, fmt.Errorf("COMPARISON_INVALID: unapproved solver product %q", productID)
		}

		var taskEnv benchmark.EnvironmentProfile
		if envID != "" {
			catEnv, err := benchmark.ParseCatalogEnvironment(envID, pack.Catalog.Environments[envID])
			if err != nil {
				return benchmark.ExecutionProfile{}, err
			}
			var projEnv benchmark.EnvironmentProfile
			if p.Benchmark != nil {
				projEnv = p.Benchmark.Environments[envID]
			}
			taskEnv, err = benchmark.MergeTaskEnvironment(catEnv, projEnv)
			if err != nil {
				return benchmark.ExecutionProfile{}, err
			}
		}

		roleCfg := p.RoleConfig("solver")
		roleBackend := p.RoleBackend("solver")
		productEnv := benchmark.EnvironmentProfile{ID: productID, Backend: roleBackend}
		if roleCfg != nil {
			productEnv.Platform = roleCfg.Platform
			productEnv.WorkDir = roleCfg.WorkDir
			productEnv.User = roleCfg.User
			productEnv.Entrypoint = slices.Clone(roleCfg.Entrypoint)
			productEnv.Env = maps.Clone(roleCfg.Env)
			productEnv.Network = roleCfg.Network
			if roleBackend == benchmark.BackendDocker {
				productEnv.Image = roleCfg.Image
				productEnv.ImageRef = roleCfg.ImageRef
				productEnv.ImageID = roleCfg.ImageID
			}
		}
		var err error
		productEnv, err = productEnv.Normalized("runtime.solver")
		if err != nil {
			return benchmark.ExecutionProfile{}, err
		}
		if inBenchProds {
			bp := p.Benchmark.Products[productID]
			bpEnv := benchmark.EnvironmentProfile{
				ID:         productID,
				Image:      bp.Image,
				ImageRef:   bp.ImageRef,
				ImageID:    bp.ImageID,
				Platform:   bp.Platform,
				WorkDir:    bp.WorkDir,
				User:       bp.User,
				Entrypoint: bp.Entrypoint,
				Env:        bp.Env,
			}
			productEnv, err = benchmark.MergeEnvironmentOverlay(productEnv, bpEnv, "benchmark.products."+productID)
			if err != nil {
				return benchmark.ExecutionProfile{}, err
			}
		}

		var matrixOverrides []benchmark.EnvironmentProfile
		if envID != "" && p.Benchmark != nil && p.Benchmark.Matrix != nil {
			if byProd, ok := p.Benchmark.Matrix[envID]; ok {
				if mb, has := byProd[productID]; has {
					ov, ok, mErr := mb.ForRole("solver")
					if mErr != nil {
						return benchmark.ExecutionProfile{}, mErr
					}
					if ok {
						matrixOverrides = append(matrixOverrides, ov)
					}
				} else if mb, has := byProd["solver"]; has {
					ov, ok, mErr := mb.ForRole("solver")
					if mErr != nil {
						return benchmark.ExecutionProfile{}, mErr
					}
					if ok {
						matrixOverrides = append(matrixOverrides, ov)
					}
				}
			}
		}

		willUseDocker := taskEnv.Backend == benchmark.BackendDocker || productEnv.Backend == benchmark.BackendDocker
		hasMatrixWD, hasMatrixUser := false, false
		for _, ov := range matrixOverrides {
			if ov.Backend == benchmark.BackendDocker || ov.IsContainer() {
				willUseDocker = true
			}
			if ov.WorkDir != "" {
				hasMatrixWD = true
			}
			if ov.User != "" {
				hasMatrixUser = true
			}
		}
		if willUseDocker {
			if taskEnv.WorkDir == "" && productEnv.WorkDir == "" && !hasMatrixWD {
				productEnv.WorkDir = "/work"
			}
			if taskEnv.User == "" && productEnv.User == "" && !hasMatrixUser {
				productEnv.User = "1000:1000"
			}
		}

		ep, err := benchmark.ResolveExecutionProfile(taskEnv, productEnv, "solver", matrixOverrides...)
		if err != nil {
			return benchmark.ExecutionProfile{}, err
		}
		if roleCfg != nil {
			ep.CPUs, ep.MemoryMiB, ep.PIDs = roleCfg.CPUs, roleCfg.MemoryMiB, roleCfg.PIDs
		}
		return ep, nil

	default:
		return benchmark.ExecutionProfile{}, fmt.Errorf("RUNTIME_CONFIG: unknown role %q", role)
	}
}
