package benchmark

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// ComparisonProtocol is protocols/comparison.toml. Every field is required
// so no implicit default can change an approved plan.
type ComparisonProtocol struct {
	Schedule               string `json:"schedule" toml:"schedule"`
	Seed                   int64  `json:"seed" toml:"seed"`
	Repeats                int    `json:"repeats" toml:"repeats"`
	ParallelRuns           int    `json:"parallel_runs" toml:"parallel_runs"`
	MaxStartSkewMS         int64  `json:"max_start_skew_ms" toml:"max_start_skew_ms"`
	StopSkewMS             int64  `json:"stop_skew_ms" toml:"stop_skew_ms"`
	MaxSkewBreachesPerPool int    `json:"max_skew_breaches_per_pool" toml:"max_skew_breaches_per_pool"`
	RoundBarrier           bool   `json:"round_barrier" toml:"round_barrier"`
	InvalidReruns          int    `json:"invalid_reruns" toml:"invalid_reruns"`
	Metric                 string `json:"metric" toml:"metric"`
}

// Protocol enumerations.
const (
	SchedulePaired      = "paired"
	ScheduleIndependent = "independent"
	MetricSuccess       = "first_attempt_success"
	MetricScore         = "first_attempt_score"
)

type rawProtocol struct {
	Schedule               *string `toml:"schedule"`
	Seed                   *int64  `toml:"seed"`
	Repeats                *int    `toml:"repeats"`
	ParallelRuns           *int    `toml:"parallel_runs"`
	MaxStartSkewMS         *int64  `toml:"max_start_skew_ms"`
	StopSkewMS             *int64  `toml:"stop_skew_ms"`
	MaxSkewBreachesPerPool *int    `toml:"max_skew_breaches_per_pool"`
	RoundBarrier           *bool   `toml:"round_barrier"`
	InvalidReruns          *int    `toml:"invalid_reruns"`
	Metric                 *string `toml:"metric"`
}

// ParseComparisonProtocol strictly decodes and validates a protocol.
func ParseComparisonProtocol(raw []byte) (*ComparisonProtocol, error) {
	var r rawProtocol
	if err := decodeTOML(raw, &r); err != nil {
		return nil, fmt.Errorf("PROTOCOL_INVALID: %w", err)
	}
	if r.Schedule == nil || r.Seed == nil || r.Repeats == nil || r.ParallelRuns == nil || r.MaxStartSkewMS == nil ||
		r.StopSkewMS == nil || r.MaxSkewBreachesPerPool == nil || r.RoundBarrier == nil || r.InvalidReruns == nil || r.Metric == nil {
		return nil, errors.New("PROTOCOL_INVALID: every protocol field must be set explicitly")
	}
	p := &ComparisonProtocol{Schedule: *r.Schedule, Seed: *r.Seed, Repeats: *r.Repeats, ParallelRuns: *r.ParallelRuns,
		MaxStartSkewMS: *r.MaxStartSkewMS, StopSkewMS: *r.StopSkewMS, MaxSkewBreachesPerPool: *r.MaxSkewBreachesPerPool,
		RoundBarrier: *r.RoundBarrier, InvalidReruns: *r.InvalidReruns, Metric: *r.Metric}
	return p, p.Validate()
}

// LoadComparisonProtocol reads and validates a protocol file.
func LoadComparisonProtocol(path string) (*ComparisonProtocol, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("PROTOCOL_INVALID: %w", err)
	}
	return ParseComparisonProtocol(raw)
}

// Validate checks protocol invariants independent of any adapter.
func (p *ComparisonProtocol) Validate() error {
	switch {
	case p.Schedule != SchedulePaired && p.Schedule != ScheduleIndependent:
		return errors.New("PROTOCOL_INVALID: schedule must be paired or independent")
	case p.Metric != MetricSuccess && p.Metric != MetricScore:
		return errors.New("PROTOCOL_INVALID: metric must be first_attempt_success or first_attempt_score")
	case p.Repeats < 1 || p.ParallelRuns < 1:
		return errors.New("PROTOCOL_INVALID: repeats and parallel_runs must be positive")
	case p.MaxStartSkewMS < 0 || p.StopSkewMS < p.MaxStartSkewMS:
		return errors.New("PROTOCOL_INVALID: need 0 <= max_start_skew_ms <= stop_skew_ms")
	case p.MaxSkewBreachesPerPool < 0 || p.InvalidReruns < 0:
		return errors.New("PROTOCOL_INVALID: breach and rerun limits must be non-negative")
	}
	return nil
}

// ValidateFor checks the protocol against the adapter's score contract.
func (p *ComparisonProtocol) ValidateFor(m *Manifest) error {
	if err := p.Validate(); err != nil {
		return err
	}
	if p.Metric == MetricSuccess && m.Score.PassAt == nil {
		return errors.New("PROTOCOL_INVALID: first_attempt_success requires score.pass_at in the adapter")
	}
	return nil
}

// ComparisonSpec is comparisons.toml: frozen arms and comparison groups.
// Paths are relative to the spec file; no launch arguments are accepted.
type ComparisonSpec struct {
	Split        string       `json:"split" toml:"split"`
	ScheduleFile string       `json:"schedule_file,omitempty" toml:"schedule_file"`
	Arms         []Arm        `json:"arms" toml:"arms"`
	Comparisons  []Comparison `json:"comparisons" toml:"comparisons"`
	// SchedulePath is ScheduleFile resolved against the spec directory.
	SchedulePath string `json:"-" toml:"-"`
}

// Arm is one frozen harness version run by an approved product.
type Arm struct {
	ID      string `json:"id" toml:"id"`
	Product string `json:"product" toml:"product"`
	Harness string `json:"harness" toml:"harness"`
	// HarnessPath is Harness resolved against the spec directory.
	HarnessPath string `json:"-" toml:"-"`
}

// Comparison groups at least two arms that share a resource pool.
type Comparison struct {
	ID   string   `json:"id" toml:"id"`
	Arms []string `json:"arms" toml:"arms"`
	Pool string   `json:"pool" toml:"pool"`
}

// Comparison splits: practice by default, replay only via a derived pack.
const SplitReplay = "replay"

// LoadComparisonSpec reads a spec, resolving paths against its directory.
func LoadComparisonSpec(path string) (*ComparisonSpec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("COMPARISON_INVALID: %w", err)
	}
	abs, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	return ParseComparisonSpec(raw, abs)
}

// ParseComparisonSpec validates a spec; baseDir anchors relative paths.
func ParseComparisonSpec(raw []byte, baseDir string) (*ComparisonSpec, error) {
	var s ComparisonSpec
	if err := decodeTOML(raw, &s); err != nil {
		return nil, fmt.Errorf("COMPARISON_INVALID: %w", err)
	}
	bad := func(format string, a ...any) (*ComparisonSpec, error) {
		return nil, fmt.Errorf("COMPARISON_INVALID: "+format, a...)
	}
	if s.Split != SplitPractice && s.Split != SplitReplay {
		return bad("split must be practice or replay")
	}
	if s.ScheduleFile != "" {
		if !localPath(s.ScheduleFile) {
			return bad("schedule_file must be a local relative path")
		}
		s.SchedulePath = filepath.Join(baseDir, s.ScheduleFile)
	}
	arms := map[string]bool{}
	for i := range s.Arms {
		a := &s.Arms[i]
		if !identPattern.MatchString(a.ID) || arms[a.ID] {
			return bad("invalid or duplicate arm %q", a.ID)
		}
		if !identPattern.MatchString(a.Product) || !localPath(a.Harness) {
			return bad("arm %s needs a product id and a local harness path", a.ID)
		}
		arms[a.ID] = true
		a.HarnessPath = filepath.Join(baseDir, a.Harness)
	}
	if len(s.Comparisons) == 0 {
		return bad("no comparisons")
	}
	ids := map[string]bool{}
	for _, c := range s.Comparisons {
		if !identPattern.MatchString(c.ID) || ids[c.ID] || !identPattern.MatchString(c.Pool) {
			return bad("invalid or duplicate comparison %q", c.ID)
		}
		ids[c.ID] = true
		if len(c.Arms) < 2 {
			return bad("comparison %s needs at least two arms", c.ID)
		}
		for i, a := range c.Arms {
			if !arms[a] || slices.Contains(c.Arms[:i], a) {
				return bad("comparison %s: unknown or repeated arm %q", c.ID, a)
			}
		}
	}
	return &s, nil
}

// ProjectMode is the project.toml mode that selects a benchmark project.
const ProjectMode = "benchmark"

// ProjectBenchmarkConfig is the [benchmark] table of a benchmark project.
// Paths are relative to project.toml. Tasks and scoring come from the pack,
// so [tasks] and [evaluation] must not be configured alongside it.
type ProjectBenchmarkConfig struct {
	Adapter            string                              `json:"adapter" toml:"adapter"`
	Pack               string                              `json:"pack" toml:"pack"`
	Protocol           string                              `json:"protocol,omitempty" toml:"protocol"`
	RequireConformance bool                                `json:"require_conformance,omitempty" toml:"require_conformance"`
	Samples            []string                            `json:"samples,omitempty" toml:"samples"`
	ConformanceSamples []string                            `json:"conformance_samples,omitempty" toml:"conformance_samples"`
	Products           map[string]BenchmarkProductConfig   `json:"products,omitempty" toml:"products"`
	Environments       map[string]EnvironmentProfile       `json:"environments,omitempty" toml:"environments"`
	Matrix             map[string]map[string]MatrixBinding `json:"matrix,omitempty" toml:"matrix"`
}

// AllSampleFiles returns deduplicated relative sample manifest paths declared
// under benchmark.samples and benchmark.conformance_samples.
func (c *ProjectBenchmarkConfig) AllSampleFiles() []string {
	if c == nil {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, list := range [][]string{c.Samples, c.ConformanceSamples} {
		for _, p := range list {
			clean := filepath.Clean(p)
			if !seen[clean] {
				seen[clean] = true
				out = append(out, clean)
			}
		}
	}
	return out
}

// BenchmarkProductConfig is [benchmark.products.<id>]: an approved mapping
// from a comparison product id to an existing product with a fixed entry,
// configuration and runtime image profile.
type BenchmarkProductConfig struct {
	Product    string            `json:"product" toml:"product"`
	Entrypoint []string          `json:"entrypoint,omitempty" toml:"entrypoint"`
	Config     string            `json:"config,omitempty" toml:"config"`
	Image      string            `json:"image,omitempty" toml:"image"`
	ImageRef   string            `json:"image_ref,omitempty" toml:"image_ref"`
	ImageID    string            `json:"image_id,omitempty" toml:"image_id"`
	Platform   string            `json:"platform,omitempty" toml:"platform"`
	WorkDir    string            `json:"workdir,omitempty" toml:"workdir"`
	User       string            `json:"user,omitempty" toml:"user"`
	Env        map[string]string `json:"env,omitempty" toml:"env"`
	Settings   map[string]string `json:"settings,omitempty" toml:"settings"`
}

// RuntimeConfig is the [runtime] table with per-role execution backends.
type RuntimeConfig struct {
	Solver    *RuntimeRoleConfig `json:"solver,omitempty" toml:"solver"`
	Developer *RuntimeRoleConfig `json:"developer,omitempty" toml:"developer"`
	Verifier  *RuntimeRoleConfig `json:"verifier,omitempty" toml:"verifier"`
}

// RuntimeRoleConfig is [runtime.<role>]. Image tags are preparation inputs;
// plan approval and execution require a locked immutable image ID.
type RuntimeRoleConfig struct {
	Backend    string            `json:"backend" toml:"backend"`
	Image      string            `json:"image,omitempty" toml:"image"`
	ImageRef   string            `json:"image_ref,omitempty" toml:"image_ref"`
	ImageID    string            `json:"image_id,omitempty" toml:"image_id"`
	Platform   string            `json:"platform,omitempty" toml:"platform"`
	WorkDir    string            `json:"workdir,omitempty" toml:"workdir"`
	User       string            `json:"user,omitempty" toml:"user"`
	Entrypoint []string          `json:"entrypoint,omitempty" toml:"entrypoint"`
	Env        map[string]string `json:"env,omitempty" toml:"env"`
	CPUs       float64           `json:"cpus,omitempty" toml:"cpus"`
	MemoryMiB  int64             `json:"memory_mib,omitempty" toml:"memory_mib"`
	PIDs       int64             `json:"pids,omitempty" toml:"pids"`
	Network    string            `json:"network,omitempty" toml:"network"`
}

// Runtime backends.
const (
	BackendTrustedNative  = "trusted-native"
	BackendDocker         = "docker"
	BackendOfficialRunner = "official-runner"
)

// Validate checks the [benchmark] table; relative paths must stay local.
func (c *ProjectBenchmarkConfig) Validate() error {
	if !localPath(filepath.Clean(c.Adapter)) || !localPath(filepath.Clean(c.Pack)) {
		return errors.New("BENCHMARK_CONFIG: benchmark.adapter and benchmark.pack must be local relative paths")
	}
	if c.Protocol != "" && !localPath(filepath.Clean(c.Protocol)) {
		return errors.New("BENCHMARK_CONFIG: benchmark.protocol must be a local relative path")
	}
	for _, s := range c.AllSampleFiles() {
		if !localPath(s) {
			return fmt.Errorf("BENCHMARK_CONFIG: benchmark sample path %q must be a local relative path", s)
		}
	}
	for id, p := range c.Products {
		if !identPattern.MatchString(id) || !identPattern.MatchString(p.Product) {
			return fmt.Errorf("BENCHMARK_CONFIG: benchmark.products.%s needs a product identifier", id)
		}
		if len(p.Entrypoint) > 0 && p.Entrypoint[0] == "" {
			return fmt.Errorf("BENCHMARK_CONFIG: benchmark.products.%s.entrypoint is empty", id)
		}
		if p.Config != "" && !localPath(filepath.Clean(p.Config)) {
			return fmt.Errorf("BENCHMARK_CONFIG: benchmark.products.%s.config must be local", id)
		}
		if p.ImageID != "" && !IsLockedImageID(p.ImageID) {
			return ValidateLockedImageID(p.ImageID, p.ImageRef, "benchmark.products."+id)
		}
		if err := ValidatePlatform(p.Platform); err != nil {
			return err
		}
		if p.WorkDir != "" {
			if err := ValidateContainerWorkDir(p.WorkDir); err != nil {
				return err
			}
		}
		if p.User != "" {
			if err := ValidateContainerUser(p.User); err != nil {
				return err
			}
		}
		if err := ValidateEnvironmentVars(p.Env); err != nil {
			return err
		}
	}
	for id, ep := range c.Environments {
		if !identPattern.MatchString(id) {
			return fmt.Errorf("BENCHMARK_CONFIG: benchmark.environments.%s must be an identifier", id)
		}
		if ep.ID != "" && ep.ID != id {
			return fmt.Errorf("BENCHMARK_CONFIG: benchmark.environments.%s.id %q does not match key", id, ep.ID)
		}
		norm, err := ep.Normalized("benchmark.environments." + id)
		if err != nil {
			return err
		}
		if norm.IsContainer() {
			if err := ValidateContainerWorkDir(norm.WorkDir); err != nil {
				return err
			}
			if err := ValidateContainerUser(norm.User); err != nil {
				return err
			}
		}
	}
	for envID, prods := range c.Matrix {
		if !identPattern.MatchString(envID) {
			return fmt.Errorf("BENCHMARK_CONFIG: benchmark.matrix.%s must be an identifier", envID)
		}
		for prodID, mb := range prods {
			if !identPattern.MatchString(prodID) {
				return fmt.Errorf("BENCHMARK_CONFIG: benchmark.matrix.%s.%s must be an identifier", envID, prodID)
			}
			if _, err := mb.EnvironmentProfile.Normalized(fmt.Sprintf("benchmark.matrix.%s.%s", envID, prodID)); err != nil {
				return err
			}
			for rName, sub := range map[string]*EnvironmentProfile{"solver": mb.Solver, "developer": mb.Developer, "verifier": mb.Verifier} {
				if sub != nil {
					if _, err := sub.Normalized(fmt.Sprintf("benchmark.matrix.%s.%s.%s", envID, prodID, rName)); err != nil {
						return err
					}
				}
			}
		}
	}
	return nil
}

// Validate checks each declared role.
func (r *RuntimeConfig) Validate() error {
	for role, cfg := range map[string]*RuntimeRoleConfig{"solver": r.Solver, "developer": r.Developer, "verifier": r.Verifier} {
		if cfg != nil {
			if err := cfg.Validate(role); err != nil {
				return err
			}
		}
	}
	return nil
}

// Validate checks one role. Only the verifier may use official-runner;
// docker roles need an image and run without network.
func (c *RuntimeRoleConfig) Validate(role string) error {
	allowed := []string{BackendTrustedNative, BackendDocker}
	if role == "verifier" {
		allowed = append(allowed, BackendOfficialRunner)
	}
	if !slices.Contains(allowed, c.Backend) {
		return fmt.Errorf("RUNTIME_CONFIG: runtime.%s.backend must be one of %v", role, allowed)
	}
	if c.CPUs < 0 || c.MemoryMiB < 0 || c.PIDs < 0 {
		return fmt.Errorf("RUNTIME_CONFIG: runtime.%s limits must be non-negative", role)
	}
	if c.ImageID != "" && !IsLockedImageID(c.ImageID) {
		return ValidateLockedImageID(c.ImageID, c.ImageRef, "runtime."+role)
	}
	if err := ValidatePlatform(c.Platform); err != nil {
		return err
	}
	if c.WorkDir != "" {
		if err := ValidateContainerWorkDir(c.WorkDir); err != nil {
			return err
		}
	}
	if c.User != "" {
		if err := ValidateContainerUser(c.User); err != nil {
			return err
		}
	}
	if len(c.Entrypoint) > 0 && c.Entrypoint[0] == "" {
		return fmt.Errorf("RUNTIME_CONFIG: runtime.%s.entrypoint is empty", role)
	}
	if err := ValidateEnvironmentVars(c.Env); err != nil {
		return err
	}
	if c.Backend == BackendDocker {
		if c.Image == "" && c.ImageRef == "" && c.ImageID == "" {
			return fmt.Errorf("RUNTIME_CONFIG: runtime.%s.image (or image_id) is required for docker", role)
		}
		if c.Network != "" && c.Network != "none" {
			return fmt.Errorf("RUNTIME_CONFIG: runtime.%s.network must be none", role)
		}
	}
	return nil
}
