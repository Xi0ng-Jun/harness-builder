package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"harness-builder/internal/benchmark"
	"harness-builder/internal/identity"
	"harness-builder/internal/knowledge"
	"harness-builder/internal/products"
	"harness-builder/internal/site"
	"harness-builder/internal/window"
	"harness-builder/internal/worker"
)

type Project struct {
	Interpreter  worker.Python `json:"-"`
	Deadline     int64         `json:"-"`
	prior        int
	SourceDigest string                            `json:"-"`
	Root         string                            `json:"-"`
	Station      *site.Site                        `json:"-"`
	Cases        []Case                            `json:"-"`
	Format       int                               `json:"format"`
	Name         string                            `json:"name"`
	Mode         string                            `json:"mode"`
	Benchmark    *benchmark.ProjectBenchmarkConfig `json:"benchmark,omitempty"`
	Runtime      *benchmark.RuntimeConfig          `json:"runtime,omitempty"`
	Pack         *benchmark.Pack                   `json:"-"`
	Protocol     *benchmark.ComparisonProtocol     `json:"-"`
	Tasks        struct {
		Path        string            `json:"path"`
		Table       *Table            `json:"table"`
		Labels      string            `json:"labels"`
		PracticeDir string            `json:"practice_dir"`
		ExamDir     string            `json:"exam_dir"`
		Practice    []string          `json:"practice"`
		Exam        []string          `json:"exam"`
		Groups      map[string]string `json:"groups"`
	} `json:"tasks"`
	Agent struct {
		Product      string   `json:"product,omitempty"`
		Command      []string `json:"command"`
		Runtime      string   `json:"runtime"`
		Model        string   `json:"model"`
		Editable     []string `json:"editable"`
		Args         []string `json:"args"`
		Files        []string `json:"files"`
		Env          Object   `json:"env"`
		Settings     Object   `json:"settings,omitempty"`
		HoursPerTask float64  `json:"hours_per_task"`
	} `json:"agent"`
	Evaluation struct {
		Baseline string   `json:"baseline_sha256"`
		Command  []string `json:"command"`
		Checks   Object   `json:"checks"`
		Rule     string   `json:"rule"`
		Artifact string   `json:"artifact"`
		Wrong    string   `json:"wrong"`
		Scores   []any    `json:"scores"`
		Args     []string `json:"args"`
		Field    string   `json:"field"`
	} `json:"evaluation"`
	Developer struct {
		Product  string  `json:"product"`
		Model    string  `json:"model"`
		Hours    float64 `json:"hours"`
		Requests int64   `json:"requests"`
		Method   string  `json:"method"`
	} `json:"developer"`
	Materials struct {
		Paths []string `json:"paths"`
	} `json:"materials"`
	// Exam holds exam-only settings and, for a blind exam, the independent
	// exam domain that keeps the reserved tasks. Without a backend the local
	// reserved split is never examined natively.
	Exam struct {
		Repeats      int    `json:"repeats"`
		Uses         int    `json:"uses"`
		WithoutModel bool   `json:"without_model"`
		Backend      string `json:"backend"`
		ServerKey    string `json:"server_key"`
		Descriptor   string `json:"descriptor"`
		Grant        string `json:"grant"`
		TokenFile    string `json:"token_file"`
	} `json:"exam"`
	// RemoteTasks are the reserved task aliases published by the exam domain.
	RemoteTasks []string `json:"-"`
	Limits      struct {
		ScoreSeconds float64          `json:"score_seconds"`
		EnterSeconds float64          `json:"enter_seconds"`
		Parallel     int64            `json:"parallel_runs"`
		RunBudget    map[string]int64 `json:"run_budget"`
	} `json:"limits"`
}

var artifactName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`)
var placeholder = regexp.MustCompile(`<[^<>\n]+>`)

// Check exact key spelling before decoding into structs: encoding/json accepts
// case aliases, and silently treats null as a missing scalar.
func fields(data Object, section, required, optional string) error {
	row := data
	if section != "" {
		var ok bool
		row, ok = data[section].(Object)
		if !ok {
			return fmt.Errorf("expected a table for %s", section)
		}
	}
	for _, k := range strings.Fields(required) {
		if row[k] == nil {
			return fmt.Errorf("missing %s %s", section, k)
		}
	}
	allowed := strings.Fields(required + " " + optional)
	for key := range row {
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("unknown key %s %s", section, key)
		}
	}
	return nil
}

// Preserve the supplied document, including omitted defaults and integer vs
// float distinctions. json.Number itself would become a TOML string.
func tomlValue(v any) (any, error) {
	switch x := v.(type) {
	case json.Number:
		if strings.ContainsAny(string(x), ".eE") {
			return x.Float64()
		}
		return x.Int64()
	case Object:
		for k, item := range x {
			value, err := tomlValue(item)
			if err != nil {
				return nil, err
			}
			x[k] = value
		}
	case []any:
		for i, item := range x {
			value, err := tomlValue(item)
			if err != nil {
				return nil, err
			}
			x[i] = value
		}
	case string:
		if strings.ContainsRune(x, 0) {
			return nil, errors.New("invalid NUL in draft")
		}
	case nil:
		return nil, errors.New("null is not a project value")
	}
	return v, nil
}

func parseDraft(root, given string, raw []byte) (*Project, []byte, error) {
	return parseProject(root, given, raw, 0, false)
}

func parseProject(root, given string, raw []byte, deadline int64, standalone bool) (*Project, []byte, error) {
	value, err := identity.Decode(raw)
	if err != nil {
		return nil, nil, err
	}
	data, _ := value.(Object)
	if data["mode"] == benchmark.ProjectMode || data["benchmark"] != nil || data["runtime"] != nil {
		return parseBenchmarkProject(root, given, raw, data, deadline, standalone)
	}
	tasks, _ := data["tasks"].(Object)
	agent, _ := data["agent"].(Object)
	dev, _ := data["developer"].(Object)
	grade, _ := data["evaluation"].(Object)
	rule, _ := grade["rule"].(string)
	// Leave other project modes, external products and external materials to their
	// existing adapters. Never reinterpret a user-supplied program as built in.
	python := standalone && filepath.Ext(rule) == ".py"
	entry, _ := agent["runtime"].(string)
	prodName, _ := agent["product"].(string)
	_, hasMode := data["mode"]
	fileProgram := standalone && !hasMode && entry != "" && agent["command"] != nil
	productPkg := standalone && !hasMode && prodName != "" && products.Builtin(prodName)
	pairedExternal := standalone && (entry == "@claude-code" || entry == "@codex" || entry == "@dsh")
	paired := data["mode"] == "paired" && (entry == "@portable" || pairedExternal || standalone && filepath.Ext(entry) == ".py") && (strings.HasSuffix(rule, ".score.json") || python) && (standalone || tasks["table"] == nil)
	devProduct, _ := dev["product"].(string)
	supportedDev := devProduct == "portable" || (standalone && products.Builtin(devProduct))
	if (!fileProgram && !productPkg && !paired) || !supportedDev || !standalone && dev["method"] != nil && dev["method"] != "default" {
		return nil, nil, nil
	}
	if _, ok := data["deadline"]; ok {
		return nil, nil, errors.New("Do not set deadline in the draft. Use --time-limit on connect --apply.")
	}
	topFields, taskFields := "format name mode tasks agent evaluation developer", "path labels practice_dir exam_dir practice exam"
	examSec, _ := data["exam"].(Object)
	if be, _ := examSec["backend"].(string); be != "" && tasks["table"] == nil && !fileProgram && !productPkg {
		taskFields = "path labels practice_dir practice exam"
	}
	programFields, programOptions := "runtime model editable env", "hours_per_task files args"
	if pairedExternal {
		programOptions += " settings"
	}
	gradeFields, gradeOptions := "rule artifact wrong scores", "args field"
	if fileProgram {
		topFields, taskFields = "format name tasks agent evaluation developer", "path practice exam"
		programFields, programOptions = "runtime model editable command", "hours_per_task"
		gradeFields, gradeOptions = "rule command artifact checks", ""
	} else if productPkg {
		topFields, taskFields = "format name tasks agent evaluation developer", "path practice exam"
		programFields, programOptions = "product model", "hours_per_task settings editable"
		gradeFields, gradeOptions = "rule command artifact checks", ""
	} else if tasks["table"] != nil {
		taskFields = "path table practice exam"
		if err = fields(tasks, "table", "input label id split practice exam per_case", "reserved"); err != nil {
			return nil, nil, err
		}
		if value, ok := tasks["table"].(Object)["reserved"]; ok && value == "" {
			return nil, nil, errors.New("expected reserved table path")
		}
	}
	if standalone {
		gradeOptions += " baseline_sha256"
		if value, ok := grade["baseline_sha256"]; ok {
			digest, _ := value.(string)
			if matched, _ := regexp.MatchString(`^[0-9a-f]{64}$`, digest); !matched {
				return nil, nil, errors.New("invalid baseline_sha256")
			}
		}
	}
	for _, s := range []struct{ name, required, optional string }{
		{"", topFields, "materials limits exam"},
		{"tasks", taskFields, "groups"},
		{"agent", programFields, programOptions},
		{"evaluation", gradeFields, gradeOptions},
		{"developer", "product model hours", "method requests"},
		{"materials", "paths", ""}, {"limits", "", "score_seconds enter_seconds parallel_runs run_budget"},
		{"exam", "", "repeats uses without_model backend server_key descriptor grant token_file"},
	} {
		if _, ok := data[s.name]; !ok && (s.name == "materials" || s.name == "limits" || s.name == "exam") {
			continue
		}
		if err = fields(data, s.name, s.required, s.optional); err != nil {
			return nil, nil, err
		}
	}
	if _, err = tomlValue(data); err != nil {
		return nil, nil, err
	}
	p := &Project{Root: root, Deadline: deadline}
	p.Agent.HoursPerTask = 2
	p.Limits.ScoreSeconds, p.Limits.EnterSeconds, p.Limits.Parallel = 1800, 600, 1
	p.Developer.Method = "default"
	p.Exam.Repeats, p.Exam.Uses = 1, 1
	if err = json.Unmarshal(raw, p); err != nil {
		return nil, nil, fmt.Errorf("invalid draft field: %w", err)
	}
	switch p.Developer.Method {
	case "default", "research-v1", "research-v2":
	default:
		return nil, nil, fmt.Errorf("unknown developer method %q", p.Developer.Method)
	}
	if _, supplied := dev["requests"]; !supplied && p.Developer.Method != "research-v2" {
		return nil, nil, errors.New("missing developer requests")
	} else if supplied && p.Developer.Requests <= 0 {
		return nil, nil, errors.New("LIMIT_INVALID: expected positive developer requests")
	}
	if fileProgram || productPkg {
		if productPkg && len(p.Agent.Editable) == 0 {
			p.Agent.Editable = []string{"start"}
		}
		if productPkg {
			p.Agent.Settings, _ = agent["settings"].(Object)
		}
		p.Evaluation.Checks, _ = grade["checks"].(Object)
		if err = p.packageOptions(); err != nil {
			return nil, nil, err
		}
	} else {
		if pairedExternal {
			p.Agent.Settings, _ = agent["settings"].(Object)
		}
		if err = p.scorerOptions(); err != nil {
			return nil, nil, err
		}
	}
	if _, ok := grade["field"]; ok && strings.TrimSpace(p.Evaluation.Field) == "" {
		return nil, nil, errors.New("expected a nonempty score field")
	}
	p.Evaluation.Scores, _ = grade["scores"].([]any)
	if p.Limits.RunBudget == nil {
		p.Limits.RunBudget = map[string]int64{"requests": 1000}
	}
	for _, name := range p.Materials.Paths {
		if strings.TrimSpace(name) == "" {
			return nil, nil, errors.New("expected a nonempty material path")
		}
		_, _, snapshot := knowledge.Source(filepath.Clean(name))
		if !filepath.IsLocal(name) && !(standalone && snapshot && filepath.IsAbs(name)) || strings.HasPrefix(name, "~") || slices.Contains(strings.Split(name, "/"), "..") {
			return nil, nil, nil
		}
	}
	// Apply trial caps to the effective budget only. Never rewrite the operator's
	// requested limits when serializing a single public case.
	if p.trial() {
		p.capTrial()
	}
	path, found, err := site.Find(root, given, false)
	if err != nil {
		return nil, nil, err
	}
	if !found {
		return nil, nil, errors.New("SITE_REQUIRED: Run hb-host prepare --local --apply.")
	}
	p.Station, err = site.Load(path)
	if err != nil {
		return nil, nil, err
	}
	if p.Developer.Product == "portable" {
		if !p.Station.Products["portable"].Builtin {
			return nil, nil, nil
		}
	} else {
		prod, ok := p.Station.Products[p.Developer.Product]
		if !ok {
			return nil, nil, fmt.Errorf("developer product %q is not configured in site.toml", p.Developer.Product)
		}
		if err = prod.Check(); err != nil {
			return nil, nil, fmt.Errorf("developer product %q is not ready: %w", p.Developer.Product, err)
		}
	}
	if sp := p.SolverProduct(); sp != "" {
		prod, ok := p.Station.Products[sp]
		if !ok {
			return nil, nil, fmt.Errorf("solver product %q is not configured in site.toml", sp)
		}
		if err = prod.Check(); err != nil {
			return nil, nil, fmt.Errorf("solver product %q is not ready: %w", sp, err)
		}
		if err = validateProductSettings(sp, p.Agent.Settings); err != nil {
			return nil, nil, err
		}
	}
	if _, reserved := p.Station.Products["hb-file-program"]; reserved {
		return nil, nil, errors.New("hb-file-program is reserved for generated adapters")
	}
	if err = p.validate(); err != nil {
		return nil, nil, err
	}
	if err = p.validateExam(); err != nil {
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

func (p *Project) trial() bool {
	return len(p.Tasks.Practice) == 1 && len(p.Tasks.Exam) == 0 && !p.RemoteExam()
}

// RemoteExam reports whether reserved tasks live in an independent exam domain.
func (p *Project) RemoteExam() bool { return p.Exam.Backend != "" }

func (p *Project) FileProgram() bool { return p.Agent.Command != nil }

// SolverProduct returns the built-in external solver product name when configured
// via agent.product or paired agent.runtime ("@claude-code", "@codex", "@dsh").
func (p *Project) SolverProduct() string {
	if p.IsBenchmark() {
		if base := p.BenchmarkSolverBaseProduct(); products.Builtin(base) {
			return base
		}
		return ""
	}
	if p.Agent.Product != "" {
		return p.Agent.Product
	}
	if name, ok := strings.CutPrefix(p.Agent.Runtime, "@"); ok && products.Builtin(name) {
		return name
	}
	return ""
}

// PackageProject reports whether the project uses the task-directory/grading package layout.
func (p *Project) PackageProject() bool { return p.FileProgram() || p.Agent.Product != "" }

func validateProductSettings(name string, settings Object) error {
	if len(settings) == 0 {
		return nil
	}
	desc, err := products.Lookup(name)
	if err != nil {
		return err
	}
	for k, v := range settings {
		rule, ok := desc.Settings[k]
		if !ok {
			return fmt.Errorf("unknown setting %q for product %s", k, name)
		}
		if rule.Type == "positive_integer" {
			valid := false
			switch x := v.(type) {
			case int64:
				valid = x > 0
			case int:
				valid = x > 0
			case json.Number:
				if n, err := x.Int64(); err == nil && n > 0 {
					valid = true
				}
			case float64:
				valid = x > 0 && math.Trunc(x) == x && !math.IsInf(x, 0)
			}
			if !valid {
				return fmt.Errorf("setting %q for product %s must be a positive integer", k, name)
			}
			continue
		}
		s, ok := v.(string)
		if !ok || !slices.Contains(rule.Values, s) {
			return fmt.Errorf("invalid value %v for product %s setting %q", v, name, k)
		}
	}
	return nil
}

func (p *Project) validate() error {
	if p.Format != 2 || !identifier.MatchString(p.Name) || len(p.Agent.Editable) == 0 || !artifactName.MatchString(p.Evaluation.Artifact) || !p.PackageProject() && p.Evaluation.Artifact == "input.txt" {
		return errors.New("Use format 2, editable paths and a single output filename.")
	}
	if !p.PackageProject() {
		if err := p.validatePairedOptions(); err != nil {
			return err
		}
	}
	if err := p.validateLimits(); err != nil {
		return err
	}
	return p.validateFiles()
}

func (p *Project) validatePairedOptions() error {
	if err := p.programOptions(); err != nil {
		return err
	}
	if !p.trial() && !p.RemoteExam() && (len(p.Tasks.Exam) == 0 || p.Tasks.Table == nil && strings.TrimSpace(p.Tasks.ExamDir) == "") {
		return errors.New("SPLIT_REQUIRED: reserve independent cases or select one public trial")
	}
	paths := []string{p.Agent.Editable[0], p.Tasks.Path}
	if p.Tasks.Table == nil {
		paths = append(paths, p.Tasks.Labels, p.Tasks.PracticeDir)
	}
	for _, name := range paths {
		if strings.TrimSpace(name) == "" {
			return errors.New("missing project path")
		}
	}
	if p.Evaluation.Wrong == "" {
		return errors.New("WRONG_SAMPLE_REQUIRED: supply a valid-format but incorrect submission file.")
	}
	scores := p.Evaluation.Scores
	if len(scores) != 3 || !higher(scores[0], scores[1]) || !higher(scores[0], scores[2]) {
		return errors.New("SAMPLE_SCORES_INVALID: require higher-is-better reference, wrong and empty scores. Do not change the metric.")
	}
	return nil
}

func (p *Project) validateLimits() error {
	for _, model := range []string{p.Agent.Model, p.Developer.Model} {
		if strings.TrimSpace(model) == "" || placeholder.MatchString(model) {
			return errors.New("MODEL_REQUIRED: Set the solver and developer model names.")
		}
	}
	limits := p.Limits
	if limits.Parallel <= 0 || limits.ScoreSeconds <= 0 || limits.EnterSeconds <= 0 || p.Developer.Hours <= 0 || math.IsInf(p.Developer.Hours*3600, 0) || math.IsInf(p.Agent.HoursPerTask*3600, 0) {
		return errors.New("LIMIT_INVALID: use positive finite budgets")
	}
	reserve, _ := p.Station.Raw["reserve_seconds"].(float64)
	if n, ok := p.Station.Raw["reserve_seconds"].(int64); ok {
		reserve = float64(n)
	}
	if reserve >= p.Agent.HoursPerTask*3600 {
		return errors.New("LIMIT_INVALID: Reserve leaves no solver time.")
	}
	caps := strings.Fields("requests input_tokens output_tokens cache_read_tokens cache_write_tokens total_tokens")
	for k, n := range limits.RunBudget {
		if !slices.Contains(caps, k) || n <= 0 {
			return errors.New("LIMIT_INVALID: expected positive integer run budget caps")
		}
	}
	return nil
}

func higher(a, b any) bool {
	exact := func(v any) *big.Rat {
		switch n := v.(type) {
		case int64:
			return new(big.Rat).SetInt64(n)
		case float64:
			return new(big.Rat).SetFloat64(n)
		}
		return nil
	}
	x, y := exact(a), exact(b)
	return x != nil && y != nil && x.Cmp(y) > 0
}

// Load reads the same format accepted by Connect. Unsupported project types
// return nil so their existing adapters can handle them without reinterpretation.
func Load(root, given string) (*Project, error) {
	return load(root, given, true)
}

func load(root, given string, standalone bool) (*Project, error) {
	path := filepath.Join(root, "project.toml")
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("expected an unlinked project.toml")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var data Object
	if err = toml.Unmarshal(raw, &data); err != nil {
		return nil, errors.New("invalid project.toml")
	}
	var deadline int64
	if supplied, limited := data["deadline"]; limited {
		var ok bool
		deadline, ok = supplied.(int64)
		if !ok || !window.Valid(deadline) {
			return nil, errors.New("Invalid project deadline; expected Unix seconds.")
		}
		delete(data, "deadline")
	}
	encoded, err := identity.Canonical(data)
	if err != nil {
		return nil, err
	}
	p, _, err := parseProject(root, given, encoded, deadline, standalone)
	if p != nil {
		p.SourceDigest = literal(string(raw)).digest
	}
	return p, err
}
