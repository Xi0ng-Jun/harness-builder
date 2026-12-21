// Package scenario loads a scenario directory and executes its host commands.
package scenario

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"harness-builder/internal/identity"
)

const (
	ConfigName       = "scenario.json"
	StartName        = "start"
	Delivered        = "delivered"
	WithoutModel     = "delivered-without-model"
	NoModelEnv       = "HB_NO_MODEL"
	SettingPrefix    = "HB_SETTING_"
	InvalidExit      = 10
	KillGraceSeconds = 10
)

const stampLayout = "2006-01-02T15:04:05-07:00"

var (
	requiredCommands = []string{"run", "score", "enter"}
	optionalCommands = []string{"invalid"}
	topLevelKeys     = map[string]bool{
		"tasks": true, "split": true, "commands": true, "score": true,
		"initial_harness": true, "limits": true, "models": true,
		"developer": true, "exam": true,
	}
	optionalTopLevelKeys = map[string]bool{"solver_settings": true}
	limitKeys            = []string{
		"run_seconds", "score_seconds", "enter_seconds",
		"run_budget", "dev_budget", "dev_seconds", "parallel_runs",
	}
	capKeys = []string{
		"requests", "input_tokens", "output_tokens",
		"cache_read_tokens", "cache_write_tokens", "total_tokens",
	}
	examKeys        = []string{"compare", "repeats", "aggregate", "failure_score", "invalid_reruns", "uses"}
	examOptional    = map[string]bool{"without_model": true}
	validAggregates = map[string]bool{"mean": true, "median": true, "min": true, "max": true, "sum": true}
)

// Task describes a single task entry declared in scenario.json.
type Task struct {
	ID    string
	Group string
	Files string // empty when the task declares no files directory
}

// CommandResult captures the outcome of running a scenario command.
type CommandResult struct {
	Argv     []string
	ExitCode *int // nil if the command could not be started (see Error)
	TimedOut bool
	Started  string // UTC, ISO 8601
	Seconds  float64
	Stdout   string
	Stderr   string
	Error    string
}

// ToDict returns the result in Python's CommandResult.to_dict() shape.
func (r CommandResult) ToDict() map[string]any {
	argv := make([]any, len(r.Argv))
	for i, a := range r.Argv {
		argv[i] = a
	}
	var exitCode any
	if r.ExitCode != nil {
		exitCode = *r.ExitCode
	}
	var errVal any
	if r.Error != "" {
		errVal = r.Error
	}
	return map[string]any{
		"argv":      argv,
		"exit_code": exitCode,
		"timed_out": r.TimedOut,
		"started":   r.Started,
		"seconds":   r.Seconds,
		"stdout":    r.Stdout,
		"stderr":    r.Stderr,
		"error":     errVal,
	}
}

// MarshalJSON encodes CommandResult using null for absent exit_code or error.
func (r CommandResult) MarshalJSON() ([]byte, error) {
	return json.Marshal(r.ToDict())
}

// InvalidReason returns the stripped stdout reason when res reports an invalid run.
func InvalidReason(res *CommandResult) (string, bool) {
	if res == nil || res.TimedOut || res.ExitCode == nil || *res.ExitCode != InvalidExit {
		return "", false
	}
	data, err := os.ReadFile(res.Stdout)
	if err != nil {
		return "", true
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(data), "\uFFFD")), true
}

// Scenario holds a validated scenario directory and its parsed configuration.
type Scenario struct {
	Root           string
	Config         map[string]any
	Tasks          map[string]Task
	Practice       []string
	Exam           []string
	Commands       map[string][]string
	InitialHarness string
	Limits         map[string]any
	Models         map[string]any
	Developer      map[string]any
	ExamSettings   map[string]any
	SolverSettings map[string]string
	KillGrace      time.Duration // zero uses KillGraceSeconds * time.Second
}

// Load reads and strictly validates dir/scenario.json.
func Load(dir string) (*Scenario, error) {
	return loadScenario(dir, false)
}

// LoadTrial loads a scenario permitting a single practice task with an empty exam split.
func LoadTrial(dir string) (*Scenario, error) {
	return loadScenario(dir, true)
}

func loadScenario(dir string, trial bool) (*Scenario, error) {
	root := resolvePath(dir)
	path := filepath.Join(root, ConfigName)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fail("%s: %v", path, err)
	}
	decoded, err := identity.Decode(raw)
	if err != nil {
		return nil, fail("%s: not valid JSON: %v", path, err)
	}
	config, ok := decoded.(map[string]any)
	if !ok {
		return nil, fail("%s: must be a JSON object", path)
	}
	var unknown, missing []string
	for k := range config {
		if !topLevelKeys[k] && !optionalTopLevelKeys[k] {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) > 0 {
		return nil, fail("unknown keys: %s", pyListSorted(unknown))
	}
	for k := range topLevelKeys {
		if _, exists := config[k]; !exists {
			missing = append(missing, k)
		}
	}
	if len(missing) > 0 {
		return nil, fail("missing keys: %s", pyListSorted(missing))
	}

	tasks, taskOrder, err := parseTasks(config["tasks"], root)
	if err != nil {
		return nil, err
	}
	practice, exam, err := resolveSplit(config["split"], tasks, taskOrder, trial)
	if err != nil {
		return nil, err
	}
	if err := checkNoSharedFiles(tasks, practice, exam, root); err != nil {
		return nil, err
	}
	if err := checkScoreSpec(config["score"]); err != nil {
		return nil, err
	}
	commands, err := parseCommands(config["commands"])
	if err != nil {
		return nil, err
	}
	initialHarness, err := checkHarness(config["initial_harness"], root)
	if err != nil {
		return nil, err
	}
	limits, err := parseLimits(config["limits"])
	if err != nil {
		return nil, err
	}
	models, err := parseModels(config["models"])
	if err != nil {
		return nil, err
	}
	developer, err := parseDeveloper(config["developer"], root)
	if err != nil {
		return nil, err
	}
	examSettings, err := parseExam(config["exam"], root)
	if err != nil {
		return nil, err
	}
	solverSettings, err := parseSolverSettings(config["solver_settings"])
	if err != nil {
		return nil, err
	}
	return &Scenario{
		Root:           root,
		Config:         config,
		Tasks:          tasks,
		Practice:       practice,
		Exam:           exam,
		Commands:       commands,
		InitialHarness: initialHarness,
		Limits:         limits,
		Models:         models,
		Developer:      developer,
		ExamSettings:   examSettings,
		SolverSettings: solverSettings,
	}, nil
}

// Hash returns the SHA-256 content digest of the scenario directory tree.
func (s *Scenario) Hash() (string, error) {
	return identity.Tree(s.Root)
}

// CompareFolder returns the validated harness folder for a named exam.compare entry.
func (s *Scenario) CompareFolder(name string) (string, error) {
	compare, _ := s.ExamSettings["compare"].(map[string]string)
	path, ok := compare[name]
	if !ok {
		return "", fail("exam: compare: unknown %s", pyQuote(name))
	}
	return checkHarnessAt(path, "exam: compare: "+name)
}

// ScoreValue extracts the configured finite numeric score from scoreOut, or (0, false).
func (s *Scenario) ScoreValue(scoreOut string) (float64, bool) {
	spec, ok := s.Config["score"].(map[string]any)
	if !ok {
		return 0, false
	}
	rel, ok := spec["file"].(string)
	if !ok {
		return 0, false
	}
	data, err := os.ReadFile(filepath.Join(scoreOut, rel))
	if err != nil {
		return 0, false
	}
	var value float64
	if rawKey, hasKey := spec["key"]; !hasKey {
		text := strings.TrimSpace(string(data))
		if text == "" {
			return 0, false
		}
		v, err := strconv.ParseFloat(text, 64)
		if err != nil {
			return 0, false
		}
		value = v
	} else {
		key, ok := rawKey.(string)
		if !ok {
			return 0, false
		}
		cur, err := identity.Decode(data)
		if err != nil {
			return 0, false
		}
		for _, part := range strings.Split(key, ".") {
			obj, ok := cur.(map[string]any)
			if !ok {
				return 0, false
			}
			next, exists := obj[part]
			if !exists {
				return 0, false
			}
			cur = next
		}
		switch v := cur.(type) {
		case bool:
			if v {
				value = 1
			}
		case json.Number:
			f, err := v.Float64()
			if err != nil {
				return 0, false
			}
			value = f
		default:
			return 0, false
		}
	}
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, false
	}
	return value, true
}

// SecretEnvs returns the upstream API key environment variable names declared in models.
func SecretEnvs(models map[string]any) []string {
	var envs []string
	if k, ok := models["upstream_key_env"].(string); ok && k != "" {
		envs = append(envs, k)
	}
	if dev, ok := models["developer_upstream_key_env"].(string); ok && dev != "" {
		if len(envs) == 0 || envs[0] != dev {
			envs = append(envs, dev)
		}
	}
	return envs
}

// CheckLimits validates a limits configuration map using the same rules as Load.
func CheckLimits(limits map[string]any) (map[string]any, error) {
	if limits == nil {
		return nil, fail("limits: must have exactly the keys %s", pyList(limitKeys))
	}
	return parseLimits(limits)
}

func (s *Scenario) checkTask(task string) (string, error) {
	if _, ok := s.Tasks[task]; !ok {
		return "", fail("unknown task %s", pyQuote(task))
	}
	return task, nil
}

func (s *Scenario) killGrace() time.Duration {
	if s.KillGrace > 0 {
		return s.KillGrace
	}
	return KillGraceSeconds * time.Second
}
