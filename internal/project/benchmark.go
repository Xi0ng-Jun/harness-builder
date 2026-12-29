package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/pelletier/go-toml/v2"
	"harness-builder/internal/benchmark"
	"harness-builder/internal/identity"
	"harness-builder/internal/knowledge"
	"harness-builder/internal/products"
	"harness-builder/internal/site"
)

// IsBenchmark reports whether p is a mode = "benchmark" project.
func (p *Project) IsBenchmark() bool {
	return p != nil && (p.Mode == benchmark.ProjectMode || p.Benchmark != nil)
}

// RoleConfig returns the configured runtime role spec, if any.
func (p *Project) RoleConfig(role string) *benchmark.RuntimeRoleConfig {
	if p == nil || p.Runtime == nil {
		return nil
	}
	switch role {
	case "solver":
		return p.Runtime.Solver
	case "developer":
		return p.Runtime.Developer
	case "verifier":
		return p.Runtime.Verifier
	default:
		return nil
	}
}

// RoleBackend returns the effective backend for role ("trusted-native",
// "docker", or "official-runner"). Omitted roles default to "trusted-native".
func (p *Project) RoleBackend(role string) string {
	if !p.IsBenchmark() {
		return benchmark.BackendTrustedNative
	}
	if cfg := p.RoleConfig(role); cfg != nil && cfg.Backend != "" {
		return cfg.Backend
	}
	return benchmark.BackendTrustedNative
}

// RequiresTrustedNative enforces the unified HB_TRUSTED_NATIVE policy:
// pure docker roles do not require HB_TRUSTED_NATIVE=1; any role using
// trusted-native, official-runner, or omitted (defaulting to trusted-native)
// requires HB_TRUSTED_NATIVE=1 (failing closed).
func (p *Project) RequiresTrustedNative(roles ...string) bool {
	if !p.IsBenchmark() {
		return true
	}
	if len(roles) == 0 {
		roles = []string{"solver", "developer", "verifier"}
	}
	for _, role := range roles {
		if p.RoleBackend(role) != benchmark.BackendDocker {
			return true
		}
	}
	return false
}

// BenchmarkAdapterDir resolves [benchmark].adapter (which may name either the
// adapter directory or adapter.toml inside it) strictly within root.
func BenchmarkAdapterDir(root, rel string) (string, error) {
	return resolveBenchTarget(root, rel, benchmark.ManifestFile)
}

// BenchmarkPackDir resolves [benchmark].pack (which may name either the pack
// directory or pack.lock.json inside it) strictly within root.
func BenchmarkPackDir(root, rel string) (string, error) {
	return resolveBenchTarget(root, rel, benchmark.LockFile)
}

func resolveBenchTarget(root, rel, markerFile string) (string, error) {
	clean := filepath.Clean(rel)
	if !filepath.IsLocal(clean) || clean == "." || slices.Contains(strings.Split(clean, "/"), "..") {
		return "", fmt.Errorf("BENCHMARK_CONFIG: %q must be a project-relative path", rel)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	candidate := filepath.Join(realRoot, clean)
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", fmt.Errorf("BENCHMARK_CONFIG: %s: %w", rel, err)
	}
	if !assessInside(realRoot, resolved) {
		return "", fmt.Errorf("BENCHMARK_CONFIG: %s escapes project root", rel)
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		if filepath.Base(clean) != markerFile || !info.Mode().IsRegular() {
			return "", fmt.Errorf("BENCHMARK_CONFIG: %s must be a directory or %s", rel, markerFile)
		}
		return filepath.Dir(resolved), nil
	}
	return resolved, nil
}

func resolveBenchEntry(root, rel string) (string, os.FileInfo, error) {
	clean := filepath.Clean(rel)
	if !filepath.IsLocal(clean) || clean == "." || slices.Contains(strings.Split(clean, "/"), "..") {
		return "", nil, fmt.Errorf("BENCHMARK_CONFIG: %q must be a project-relative path", rel)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", nil, err
	}
	candidate := filepath.Join(realRoot, clean)
	resolved, err := filepath.EvalSymlinks(candidate)
	if err != nil || !assessInside(realRoot, resolved) || resolved != candidate {
		return "", nil, fmt.Errorf("BENCHMARK_CONFIG: %s missing or linked outside project", rel)
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", nil, err
	}
	return resolved, info, nil
}

func validateBenchmarkSchema(data Object) error {
	if data["mode"] != benchmark.ProjectMode {
		return errors.New(`BENCHMARK_CONFIG: [benchmark] and [runtime] require mode = "benchmark"`)
	}
	if data["tasks"] != nil || data["evaluation"] != nil {
		return errors.New(`BENCHMARK_CONFIG: mode = "benchmark" gets tasks and evaluation from [benchmark] pack; remove [tasks] and [evaluation]`)
	}
	if _, ok := data["deadline"]; ok {
		return errors.New("Do not set deadline in the draft. Use --time-limit on connect --apply.")
	}
	if err := fields(data, "", "mode benchmark agent developer", "format name runtime materials limits exam"); err != nil {
		return fmt.Errorf("BENCHMARK_CONFIG: %w", err)
	}
	if err := fields(data, "benchmark", "adapter pack", "protocol products require_conformance samples conformance_samples environments matrix"); err != nil {
		return fmt.Errorf("BENCHMARK_CONFIG: %w", err)
	}
	benchSec := data["benchmark"].(Object)
	if rc, ok := benchSec["require_conformance"]; ok {
		if _, isBool := rc.(bool); !isBool {
			return errors.New("BENCHMARK_CONFIG: benchmark.require_conformance must be a boolean")
		}
	}
	for _, sKey := range []string{"samples", "conformance_samples"} {
		if rawList, ok := benchSec[sKey]; ok {
			arr, isArr := rawList.([]any)
			if !isArr {
				return fmt.Errorf("BENCHMARK_CONFIG: benchmark.%s must be an array of paths", sKey)
			}
			for _, item := range arr {
				if _, isStr := item.(string); !isStr {
					return fmt.Errorf("BENCHMARK_CONFIG: benchmark.%s entries must be strings", sKey)
				}
			}
		}
	}
	if prodsRaw, ok := benchSec["products"]; ok {
		prods, isObj := prodsRaw.(Object)
		if !isObj {
			return errors.New("BENCHMARK_CONFIG: [benchmark.products] must be a table")
		}
		for id := range prods {
			if err := fields(prods, id, "product", "entrypoint config image image_ref image_id platform workdir user env settings"); err != nil {
				return fmt.Errorf("BENCHMARK_CONFIG: benchmark.products.%s: %w", id, err)
			}
			prodObj := prods[id].(Object)
			if err := validateStringMapField(prodObj, "settings", "benchmark.products."+id+".settings"); err != nil {
				return err
			}
			if err := validateStringMapField(prodObj, "env", "benchmark.products."+id+".env"); err != nil {
				return err
			}
		}
	}
	if envsRaw, ok := benchSec["environments"]; ok {
		envs, isObj := envsRaw.(Object)
		if !isObj {
			return errors.New("BENCHMARK_CONFIG: [benchmark.environments] must be a table")
		}
		for id := range envs {
			if err := validateEnvProfileObject(envs, id, "benchmark.environments."+id, false); err != nil {
				return err
			}
		}
	}
	if matRaw, ok := benchSec["matrix"]; ok {
		mat, isObj := matRaw.(Object)
		if !isObj {
			return errors.New("BENCHMARK_CONFIG: [benchmark.matrix] must be a table")
		}
		for envID, rawProds := range mat {
			prods, ok := rawProds.(Object)
			if !ok {
				return fmt.Errorf("BENCHMARK_CONFIG: [benchmark.matrix.%s] must be a table", envID)
			}
			for prodID := range prods {
				if err := validateEnvProfileObject(prods, prodID, fmt.Sprintf("benchmark.matrix.%s.%s", envID, prodID), true); err != nil {
					return err
				}
			}
		}
	}
	if _, ok := data["runtime"]; ok {
		if err := fields(data, "runtime", "", "solver developer verifier"); err != nil {
			return fmt.Errorf("RUNTIME_CONFIG: %w", err)
		}
		rtSec := data["runtime"].(Object)
		for _, role := range []string{"solver", "developer", "verifier"} {
			if _, has := rtSec[role]; has {
				if err := fields(rtSec, role, "backend", "image image_ref image_id platform workdir user entrypoint env cpus memory_mib pids network"); err != nil {
					return fmt.Errorf("RUNTIME_CONFIG: runtime.%s: %w", role, err)
				}
				if err := validateStringMapField(rtSec[role].(Object), "env", "runtime."+role+".env"); err != nil {
					return err
				}
			}
		}
	}
	agent, ok := data["agent"].(Object)
	if !ok {
		return errors.New("expected a table for agent")
	}
	_, hasProd := agent["product"]
	_, hasRuntime := agent["runtime"]
	switch {
	case hasProd && hasRuntime:
		return errors.New("BENCHMARK_CONFIG: specify either agent.product or agent.runtime, not both")
	case hasProd:
		if err := fields(data, "agent", "product model", "hours_per_task settings editable"); err != nil {
			return err
		}
	case hasRuntime:
		if agent["command"] != nil {
			if err := fields(data, "agent", "runtime model editable command", "hours_per_task"); err != nil {
				return err
			}
		} else {
			if err := fields(data, "agent", "runtime model editable", "hours_per_task settings env files args"); err != nil {
				return err
			}
		}
	default:
		return errors.New("BENCHMARK_CONFIG: agent requires product or runtime")
	}
	for _, s := range []struct{ name, required, optional string }{
		{"developer", "product model hours", "method requests"},
		{"materials", "paths", ""},
		{"limits", "", "score_seconds enter_seconds parallel_runs run_budget"},
		{"exam", "", "repeats uses without_model backend server_key descriptor grant token_file"},
	} {
		if _, ok := data[s.name]; !ok && s.name != "developer" {
			continue
		}
		if err := fields(data, s.name, s.required, s.optional); err != nil {
			return err
		}
	}
	return nil
}

func parseBenchmarkProject(root, given string, raw []byte, data Object, deadline int64, standalone bool) (*Project, []byte, error) {
	if !standalone {
		return nil, nil, nil
	}
	if err := validateBenchmarkSchema(data); err != nil {
		return nil, nil, err
	}
	if _, err := tomlValue(data); err != nil {
		return nil, nil, err
	}
	p := &Project{Root: root, Deadline: deadline, Format: 2}
	p.Agent.HoursPerTask = 2
	p.Limits.ScoreSeconds, p.Limits.EnterSeconds, p.Limits.Parallel = 1800, 600, 1
	p.Developer.Method = "default"
	p.Exam.Repeats, p.Exam.Uses = 1, 1
	if err := json.Unmarshal(raw, p); err != nil {
		return nil, nil, fmt.Errorf("invalid benchmark project field: %w", err)
	}
	if p.Format != 2 {
		return nil, nil, errors.New("BENCHMARK_CONFIG: format must be 2")
	}
	if _, hasName := data["name"]; hasName && !identifier.MatchString(p.Name) {
		return nil, nil, errors.New("BENCHMARK_CONFIG: invalid project name")
	}
	if err := p.Benchmark.Validate(); err != nil {
		return nil, nil, err
	}
	if p.Runtime != nil {
		if err := p.Runtime.Validate(); err != nil {
			return nil, nil, err
		}
	}
	agentObj := data["agent"].(Object)
	if s, ok := agentObj["settings"].(Object); ok {
		p.Agent.Settings = s
	}
	if e, ok := agentObj["env"].(Object); ok {
		p.Agent.Env = e
	}
	switch p.Developer.Method {
	case "default", "research-v1", "research-v2":
	default:
		return nil, nil, fmt.Errorf("unknown developer method %q", p.Developer.Method)
	}
	devObj := data["developer"].(Object)
	if _, supplied := devObj["requests"]; !supplied && p.Developer.Method != "research-v2" {
		return nil, nil, errors.New("missing developer requests")
	} else if supplied && p.Developer.Requests <= 0 {
		return nil, nil, errors.New("LIMIT_INVALID: expected positive developer requests")
	}

	adapterDir, err := BenchmarkAdapterDir(root, p.Benchmark.Adapter)
	if err != nil {
		return nil, nil, err
	}
	packDir, err := BenchmarkPackDir(root, p.Benchmark.Pack)
	if err != nil {
		return nil, nil, err
	}
	manifest, err := benchmark.LoadManifest(adapterDir)
	if err != nil {
		return nil, nil, err
	}
	pack, err := benchmark.LoadPack(packDir)
	if err != nil {
		return nil, nil, err
	}
	if manifest.Root != pack.AdapterDir() {
		adapterDigest, err := identity.Tree(manifest.Root)
		if err != nil {
			return nil, nil, err
		}
		if adapterDigest != pack.Lock.AdapterDigest {
			return nil, nil, errors.New("PLAN_CHANGED: benchmark.adapter differs from sealed pack adapter; re-run hb-host bench prepare")
		}
	}
	p.Pack = pack
	if p.Name == "" {
		p.Name = pack.Lock.DatasetID
	}
	p.Tasks.Practice = slices.Clone(pack.Lock.Split[benchmark.SplitPractice])
	if p.Tasks.Practice == nil {
		p.Tasks.Practice = []string{}
	}
	p.Tasks.Exam = slices.Clone(pack.Lock.Split[benchmark.SplitReserved])
	if p.Tasks.Exam == nil {
		p.Tasks.Exam = []string{}
	}
	p.Tasks.Groups = map[string]string{}
	for _, lt := range pack.Lock.Tasks {
		p.Tasks.Groups[lt.ID] = lt.Group
		side := "practice"
		if lt.Split == benchmark.SplitReserved {
			side = "exam"
		}
		p.Cases = append(p.Cases, Case{
			ID:     lt.ID,
			Side:   side,
			Group:  lt.Group,
			Source: filepath.Clean(p.Benchmark.Pack) + "#" + lt.ID,
			Digest: lt.Instruction + ":" + lt.Workspace,
		})
	}
	var protoPath string
	if p.Benchmark.Protocol != "" {
		var info os.FileInfo
		protoPath, info, err = resolveBenchEntry(root, p.Benchmark.Protocol)
		if err != nil || !info.Mode().IsRegular() {
			return nil, nil, fmt.Errorf("PROTOCOL_INVALID: %s must be a regular file inside project", p.Benchmark.Protocol)
		}
		proto, err := benchmark.LoadComparisonProtocol(protoPath)
		if err != nil {
			return nil, nil, err
		}
		if err := proto.ValidateFor(pack.Manifest); err != nil {
			return nil, nil, err
		}
		limitsSec, _ := data["limits"].(Object)
		if limitsSec != nil && limitsSec["parallel_runs"] != nil {
			if p.Limits.Parallel != int64(proto.ParallelRuns) {
				return nil, nil, fmt.Errorf("PROTOCOL_CONFLICT: limits.parallel_runs (%d) conflicts with protocol parallel_runs (%d)", p.Limits.Parallel, proto.ParallelRuns)
			}
		} else {
			p.Limits.Parallel = int64(proto.ParallelRuns)
		}
		examSec, _ := data["exam"].(Object)
		if examSec != nil && examSec["repeats"] != nil {
			if p.Exam.Repeats != proto.Repeats {
				return nil, nil, fmt.Errorf("PROTOCOL_CONFLICT: exam.repeats (%d) conflicts with protocol repeats (%d)", p.Exam.Repeats, proto.Repeats)
			}
		} else {
			p.Exam.Repeats = proto.Repeats
		}
		p.Protocol = proto
	}

	if err := p.finishBenchmarkLoad(given, adapterDir, packDir, protoPath); err != nil {
		return nil, nil, err
	}
	if deadline != 0 {
		data["deadline"] = deadline
	}
	text, err := toml.Marshal(data)
	if err != nil {
		return nil, nil, err
	}
	var roundtrip Object
	if err = toml.Unmarshal(text, &roundtrip); err != nil || !reflect.DeepEqual(data, roundtrip) {
		return nil, nil, errors.New("draft cannot be represented faithfully in project.toml")
	}
	return p, text, nil
}

func (p *Project) finishBenchmarkLoad(given, adapterDir, packDir, protoPath string) error {
	if p.Limits.RunBudget == nil {
		p.Limits.RunBudget = map[string]int64{"requests": 1000}
	}
	for _, name := range p.Materials.Paths {
		if strings.TrimSpace(name) == "" {
			return errors.New("expected a nonempty material path")
		}
		_, _, snapshot := knowledge.Source(filepath.Clean(name))
		if !filepath.IsLocal(name) && !(snapshot && filepath.IsAbs(name)) || strings.HasPrefix(name, "~") || slices.Contains(strings.Split(name, "/"), "..") {
			return errors.New("BENCHMARK_CONFIG: invalid material path")
		}
	}
	if p.trial() {
		p.capTrial()
	}
	sitePath, found, err := site.Find(p.Root, given, false)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("SITE_REQUIRED: Run hb-host prepare --local --apply.")
	}
	p.Station, err = site.Load(sitePath)
	if err != nil {
		return err
	}
	if _, reserved := p.Station.Products["hb-file-program"]; reserved {
		return errors.New("hb-file-program is reserved for generated adapters")
	}
	if _, err := p.BenchmarkSamples(); err != nil {
		return err
	}
	if err := p.validateBenchmarkProducts(adapterDir, packDir, protoPath); err != nil {
		return err
	}
	if err := p.validateLimits(); err != nil {
		return err
	}
	if err := p.validateExam(); err != nil {
		return err
	}
	return p.validateBenchmarkFiles(adapterDir, packDir, protoPath)
}

func (p *Project) validateBenchmarkProducts(adapterDir, packDir, protoPath string) error {
	// Validate developer product.
	devBackend := p.RoleBackend("developer")
	if p.Developer.Product == "portable" {
		if devBackend != benchmark.BackendDocker && !p.Station.Products["portable"].Builtin {
			return errors.New("portable developer product is not enabled in site.toml")
		}
	} else if prod, ok := p.Station.Products[p.Developer.Product]; ok {
		if err := prod.Check(); err != nil {
			return fmt.Errorf("developer product %q is not ready: %w", p.Developer.Product, err)
		}
	} else if devBackend != benchmark.BackendDocker || !slices.Contains(products.DeveloperProducts(), p.Developer.Product) {
		return fmt.Errorf("developer product %q is not configured in site.toml", p.Developer.Product)
	}

	// Validate [benchmark.products.<id>] mappings.
	protected := []string{adapterDir, packDir}
	if protoPath != "" {
		protected = append(protected, protoPath)
	}
	for id, bp := range p.Benchmark.Products {
		known := bp.Product == "portable" || bp.Product == "hb-file-program" || products.Builtin(bp.Product)
		if prod, inSite := p.Station.Products[bp.Product]; inSite {
			known = true
			if p.RoleBackend("solver") != benchmark.BackendDocker && bp.Image == "" && bp.ImageRef == "" && bp.ImageID == "" {
				if err := prod.Check(); err != nil {
					return fmt.Errorf("BENCHMARK_CONFIG: benchmark.products.%s (%s): %w", id, bp.Product, err)
				}
			}
		}
		if !known {
			return fmt.Errorf("BENCHMARK_CONFIG: benchmark.products.%s references unknown product %q", id, bp.Product)
		}
		if products.Builtin(bp.Product) && len(bp.Settings) > 0 {
			converted, err := coerceProductSettings(bp.Product, bp.Settings)
			if err != nil {
				return fmt.Errorf("BENCHMARK_CONFIG: benchmark.products.%s: %w", id, err)
			}
			if err := validateProductSettings(bp.Product, converted); err != nil {
				return fmt.Errorf("BENCHMARK_CONFIG: benchmark.products.%s: %w", id, err)
			}
		}
		if bp.Config != "" {
			cfgPath, info, err := resolveBenchEntry(p.Root, bp.Config)
			if err != nil || (!info.IsDir() && !info.Mode().IsRegular()) {
				return fmt.Errorf("BENCHMARK_CONFIG: benchmark.products.%s.config %q missing or invalid", id, bp.Config)
			}
			if err := separate(cfgPath, protected); err != nil {
				return fmt.Errorf("BENCHMARK_CONFIG: benchmark.products.%s.config: %w", id, err)
			}
		}
	}

	// Validate [agent] solver product / runtime.
	baseProduct := p.BenchmarkSolverBaseProduct()
	solverBackend := p.RoleBackend("solver")
	switch {
	case p.FileProgram():
		if len(p.Agent.Command) == 0 || slices.ContainsFunc(p.Agent.Command, func(s string) bool { return strings.TrimSpace(s) == "" }) {
			return errors.New("agent.command must be a nonempty array of arguments")
		}
		if !slices.ContainsFunc(p.Agent.Command[1:], func(arg string) bool { return strings.Contains(arg, "{harness}") }) {
			return errors.New("Include {harness} in agent.command where the program reads its configuration.")
		}
		if len(p.Agent.Editable) == 0 {
			return errors.New("BENCHMARK_CONFIG: editable harness path required for file program")
		}
	case baseProduct == "hb-file-program":
		// Script products supply their own command; the reserved base name
		// cannot be registered in site.toml.
		bp, ok := p.Benchmark.Products[p.Agent.Product]
		if !ok || len(bp.Entrypoint) == 0 || strings.TrimSpace(bp.Entrypoint[0]) == "" {
			return errors.New("BENCHMARK_CONFIG: hb-file-program requires an explicit benchmark product entrypoint")
		}
		if len(p.Agent.Editable) == 0 {
			return errors.New("BENCHMARK_CONFIG: editable harness path required for file program")
		}
	case baseProduct == "portable":
		if solverBackend != benchmark.BackendDocker && !p.Station.Products["portable"].Builtin {
			return errors.New("portable solver product is not enabled in site.toml")
		}
		if len(p.Agent.Editable) == 0 {
			return errors.New("BENCHMARK_CONFIG: editable harness path required for portable solver")
		}
	case baseProduct != "":
		if len(p.Agent.Editable) == 0 {
			p.Agent.Editable = []string{"start"}
		}
		if prod, ok := p.Station.Products[baseProduct]; ok {
			if solverBackend != benchmark.BackendDocker {
				if err := prod.Check(); err != nil {
					return fmt.Errorf("solver product %q is not ready: %w", baseProduct, err)
				}
			}
		} else if solverBackend != benchmark.BackendDocker || !products.Builtin(baseProduct) {
			return fmt.Errorf("solver product %q is not configured in site.toml", baseProduct)
		}
		if products.Builtin(baseProduct) {
			if err := validateProductSettings(baseProduct, p.Agent.Settings); err != nil {
				return err
			}
		}
	default:
		if len(p.Agent.Editable) == 0 {
			return errors.New("BENCHMARK_CONFIG: editable harness path required")
		}
		if err := p.programOptions(); err != nil {
			return err
		}
	}
	return nil
}

// BenchmarkSolverBaseProduct resolves the underlying product name for [agent],
// following [benchmark.products.<id>] when [agent].product names an entry there.
func (p *Project) BenchmarkSolverBaseProduct() string {
	if p.Agent.Product != "" {
		if p.Benchmark != nil {
			if bp, ok := p.Benchmark.Products[p.Agent.Product]; ok {
				return bp.Product
			}
		}
		return p.Agent.Product
	}
	if p.Agent.Runtime == "@portable" {
		return "portable"
	}
	if name, ok := strings.CutPrefix(p.Agent.Runtime, "@"); ok && products.Builtin(name) {
		return name
	}
	return ""
}

func coerceProductSettings(prod string, raw map[string]string) (Object, error) {
	desc, err := products.Lookup(prod)
	if err != nil {
		return nil, err
	}
	out := Object{}
	for k, v := range raw {
		rule, ok := desc.Settings[k]
		if !ok {
			return nil, fmt.Errorf("unknown setting %q for product %s", k, prod)
		}
		if rule.Type == "positive_integer" {
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("setting %q for product %s must be a positive integer", k, prod)
			}
			out[k] = n
		} else {
			out[k] = v
		}
	}
	return out, nil
}

func (p *Project) validateBenchmarkFiles(adapterDir, packDir, protoPath string) error {
	realRoot, err := filepath.EvalSymlinks(p.Root)
	if err != nil {
		return err
	}
	fixed := []string{p.Station.Path, packDir}
	if adapterDir != packDir && !assessInside(packDir, adapterDir) {
		fixed = append(fixed, adapterDir)
	}
	if protoPath != "" {
		fixed = append(fixed, protoPath)
	}
	for _, sRel := range p.Benchmark.AllSampleFiles() {
		if sPath, _, sErr := resolveBenchEntry(p.Root, sRel); sErr == nil {
			fixed = append(fixed, sPath)
		}
	}
	for _, name := range []string{".hb", "private", "state", "scenario", "output", "project.toml", "task-check", "site.toml"} {
		fixed = append(fixed, filepath.Join(realRoot, name))
	}
	add := func(name string, requireDir *bool, public bool) (string, error) {
		clean := filepath.Clean(name)
		if !filepath.IsLocal(clean) || clean == "." || slices.Contains(strings.Split(clean, "/"), "..") {
			return "", errors.New("expected a project-relative file or folder")
		}
		info, err := os.Lstat(filepath.Join(realRoot, clean))
		if err != nil {
			return "", fmt.Errorf("%s: missing or unsafe path", name)
		}
		isDir := info.IsDir()
		if requireDir != nil && *requireDir != isDir {
			return "", fmt.Errorf("wrong file type: %s", name)
		}
		path, err := safePath(realRoot, clean, isDir, public)
		if err != nil {
			return "", err
		}
		if err := separate(path, fixed); err != nil {
			return "", err
		}
		fixed = append(fixed, path)
		return path, nil
	}
	if p.FileProgram() {
		wantDir := true
		if _, err := add(p.Agent.Runtime, &wantDir, true); err != nil {
			return err
		}
		entry, err := safePath(filepath.Join(realRoot, filepath.Clean(p.Agent.Runtime)), p.Agent.Command[0], false, true)
		if err != nil || syscall.Access(entry, 1) != nil {
			return errors.New("The agent program must be executable inside its runtime.")
		}
	} else if p.BenchmarkSolverBaseProduct() == "" {
		wantDir := false
		if _, err := add(p.Agent.Runtime, &wantDir, true); err != nil {
			return err
		}
		for _, name := range p.Agent.Files {
			d := strings.HasSuffix(name, "/")
			if _, err := add(name, &d, true); err != nil {
				return err
			}
		}
		if err := p.checkProgram(); err != nil {
			return err
		}
	}
	baseProd := p.BenchmarkSolverBaseProduct()
	for _, name := range p.Agent.Editable {
		if name == "@task" && baseProd != "" && !p.FileProgram() {
			continue
		}
		if baseProd != "" && baseProd != "portable" && len(p.Agent.Editable) == 1 && name == "start" {
			continue
		}
		if first := strings.Split(filepath.Clean(name), "/")[0]; first == "start" || first == "MANIFEST.md" {
			return errors.New("Reserved harness path")
		}
		var reqDir *bool
		if strings.HasSuffix(name, "/") {
			t := true
			reqDir = &t
		}
		if _, err := add(name, reqDir, true); err != nil {
			return err
		}
	}
	for _, name := range p.Materials.Paths {
		path := p.MaterialPath(name)
		if state, version, snapshot := knowledge.Source(path); snapshot {
			if _, err := knowledge.Inspect(state, version); err != nil {
				return err
			}
			if _, err := safePath(filepath.Dir(path), version, true, true); err != nil {
				return err
			}
			for _, restricted := range fixed {
				if restricted != filepath.Join(realRoot, ".hb") {
					if err := separate(path, []string{restricted}); err != nil {
						return err
					}
				}
			}
			continue
		}
		if _, err := add(name, nil, true); err != nil {
			return err
		}
	}
	return nil
}

const envProfileFields = "id backend image docker_image image_ref image_id platform workdir user entrypoint env mounts read_only_rootfs network fixed_image"

func validateStringMapField(parent Object, key, prefix string) error {
	raw, has := parent[key]
	if !has {
		return nil
	}
	m, ok := raw.(Object)
	if !ok {
		return fmt.Errorf("BENCHMARK_CONFIG: %s must be a table", prefix)
	}
	for k, v := range m {
		if _, isStr := v.(string); !isStr {
			return fmt.Errorf("BENCHMARK_CONFIG: %s.%s must be a string", prefix, k)
		}
	}
	return nil
}

func validateEnvProfileObject(parent Object, key, prefix string, allowRoles bool) error {
	allowed := envProfileFields
	if allowRoles {
		allowed += " solver developer verifier"
	}
	if err := fields(parent, key, "", allowed); err != nil {
		return fmt.Errorf("BENCHMARK_CONFIG: %s: %w", prefix, err)
	}
	obj := parent[key].(Object)
	if err := validateStringMapField(obj, "env", prefix+".env"); err != nil {
		return err
	}
	if mountsRaw, has := obj["mounts"]; has {
		list, ok := mountsRaw.([]any)
		if !ok {
			return fmt.Errorf("BENCHMARK_CONFIG: %s.mounts must be an array of tables", prefix)
		}
		for i, item := range list {
			mObj, ok := item.(Object)
			if !ok {
				return fmt.Errorf("BENCHMARK_CONFIG: %s.mounts[%d] must be a table", prefix, i)
			}
			wrapper := Object{"m": mObj}
			if err := fields(wrapper, "m", "target", "source read_only"); err != nil {
				return fmt.Errorf("BENCHMARK_CONFIG: %s.mounts[%d]: %w", prefix, i, err)
			}
		}
	}
	if allowRoles {
		for _, role := range []string{"solver", "developer", "verifier"} {
			if _, has := obj[role]; has {
				if err := validateEnvProfileObject(obj, role, prefix+"."+role, false); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// BenchmarkSamples resolves and loads all extra conformance sample files
// declared under [benchmark] samples / conformance_samples.
func (p *Project) BenchmarkSamples() ([]benchmark.Sample, error) {
	if p == nil || p.Benchmark == nil {
		return nil, nil
	}
	return loadProjectBenchmarkSamples(p.Root, p.Benchmark)
}

func loadProjectBenchmarkSamples(root string, cfg *benchmark.ProjectBenchmarkConfig) ([]benchmark.Sample, error) {
	if cfg == nil {
		return nil, nil
	}
	rels := cfg.AllSampleFiles()
	if len(rels) == 0 {
		return nil, nil
	}
	paths := make([]string, 0, len(rels))
	for _, rel := range rels {
		full, info, err := resolveBenchEntry(root, rel)
		if err != nil || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("SAMPLE_INVALID: %s must be a regular file inside project", rel)
		}
		paths = append(paths, full)
	}
	return benchmark.LoadSampleFiles(paths)
}

// LoadBenchmarkConfigOnly parses and validates the [benchmark] and [runtime]
// sections of a benchmark project.toml without requiring site.toml to exist yet
// (used by preparation-time `bench check` and `bench lock-images`).
func LoadBenchmarkConfigOnly(rootOrFile string) (string, *benchmark.ProjectBenchmarkConfig, *benchmark.RuntimeConfig, []benchmark.Sample, string, error) {
	projRoot := rootOrFile
	tomlPath := filepath.Join(projRoot, "project.toml")
	if info, err := os.Lstat(rootOrFile); err == nil && !info.IsDir() {
		tomlPath = rootOrFile
		projRoot = filepath.Dir(rootOrFile)
	}
	absRoot, err := filepath.Abs(projRoot)
	if err != nil {
		return "", nil, nil, nil, "", err
	}
	tomlPath = filepath.Join(absRoot, filepath.Base(tomlPath))
	info, err := os.Lstat(tomlPath)
	if err != nil {
		return "", nil, nil, nil, "", err
	}
	if !info.Mode().IsRegular() {
		return "", nil, nil, nil, "", errors.New("BENCHMARK_CONFIG: expected an unlinked project.toml")
	}
	raw, err := os.ReadFile(tomlPath)
	if err != nil {
		return "", nil, nil, nil, "", err
	}
	var data Object
	if err := toml.Unmarshal(raw, &data); err != nil {
		return "", nil, nil, nil, "", errors.New("BENCHMARK_CONFIG: invalid project.toml")
	}
	delete(data, "deadline")
	encoded, err := identity.Canonical(data)
	if err != nil {
		return "", nil, nil, nil, "", err
	}
	val, err := identity.Decode(encoded)
	if err != nil {
		return "", nil, nil, nil, "", err
	}
	decodedData, _ := val.(Object)
	if decodedData["mode"] != benchmark.ProjectMode && decodedData["benchmark"] == nil {
		return "", nil, nil, nil, "", errors.New("BENCHMARK_CONFIG: project.toml is not a mode = \"benchmark\" project")
	}
	if err := validateBenchmarkSchema(decodedData); err != nil {
		return "", nil, nil, nil, "", err
	}
	if _, err := tomlValue(decodedData); err != nil {
		return "", nil, nil, nil, "", err
	}
	var holder struct {
		Format    int                               `json:"format"`
		Benchmark *benchmark.ProjectBenchmarkConfig `json:"benchmark"`
		Runtime   *benchmark.RuntimeConfig          `json:"runtime"`
	}
	holder.Format = 2
	if err := json.Unmarshal(encoded, &holder); err != nil {
		return "", nil, nil, nil, "", fmt.Errorf("BENCHMARK_CONFIG: %w", err)
	}
	if holder.Format != 2 || holder.Benchmark == nil {
		return "", nil, nil, nil, "", errors.New("BENCHMARK_CONFIG: format must be 2 with [benchmark]")
	}
	if err := holder.Benchmark.Validate(); err != nil {
		return "", nil, nil, nil, "", err
	}
	if holder.Runtime != nil {
		if err := holder.Runtime.Validate(); err != nil {
			return "", nil, nil, nil, "", err
		}
	}
	packDir, err := BenchmarkPackDir(absRoot, holder.Benchmark.Pack)
	if err != nil {
		return "", nil, nil, nil, "", err
	}
	samples, err := loadProjectBenchmarkSamples(absRoot, holder.Benchmark)
	if err != nil {
		return "", nil, nil, nil, "", err
	}
	return absRoot, holder.Benchmark, holder.Runtime, samples, packDir, nil
}
