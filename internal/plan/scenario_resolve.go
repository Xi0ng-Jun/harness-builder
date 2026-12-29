package plan

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"harness-builder/internal/identity"
	"harness-builder/internal/products"
	"harness-builder/internal/project"
	"harness-builder/internal/qualification"
	"harness-builder/internal/scenario"
	"harness-builder/internal/site"
)

func scenarioIncomplete(code, path, message, next string) *Plan {
	issue := Issue(code, path, message)
	issue["requires_user"] = code == "SCORING_RULE_REQUIRED"
	summary := Object{"schema_version": 1, "stage": "evaluation", "ready": false, "plan_id": nil,
		"evaluation_id": nil, "issues": []any{issue}, "next_action": next}
	return &Plan{Summary: summary}
}

func intValue(v any) int {
	switch x := v.(type) {
	case json.Number:
		n, err := x.Int64()
		if err == nil {
			return int(n)
		}
		if f, ferr := x.Float64(); ferr == nil {
			return int(f)
		}
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	}
	return 0
}

// ResolveScenario mirrors the original native_plan.resolve plus
// planning.scoped for an explicit --scenario DIR --state DIR. The returned
// plan drives the same experiment engine as optimize; only the inputs differ.
// A plan without Inputs carries only a blocking summary.
func ResolveScenario(dir, state, exe string, method Object, scope ScenarioScope) (*Plan, error) {
	sc, err := scenario.Load(dir)
	if err != nil {
		return nil, err
	}
	root := sc.Root
	if state, err = filepath.Abs(state); err != nil {
		return nil, err
	}
	if inside(root, state) || inside(state, root) {
		return nil, errors.New("experiment and scenario must be separate directories")
	}
	if generatedScenario(root) {
		return nil, errors.New("Use the source project and site for a generated scenario.")
	}
	rules := filepath.Join(root, "evaluation.toml")
	if info, err := os.Lstat(rules); err != nil || !info.Mode().IsRegular() {
		return scenarioIncomplete("SCORING_RULE_REQUIRED", "evaluation.toml",
			"Declare the user rule and known submissions in evaluation.toml.", "request_scoring_rule"), nil
	}
	if err = noLinks(root); err != nil {
		return nil, err
	}
	private := filepath.Join(root, "private")
	for _, tid := range sc.Practice {
		if folder := sc.Tasks[tid].Files; folder != "" && (inside(private, folder) || inside(folder, private)) {
			return nil, fmt.Errorf("%s: task files overlap private validation samples", tid)
		}
	}
	if inside(private, sc.InitialHarness) || inside(sc.InitialHarness, private) {
		return nil, errors.New("initial harness overlaps private validation samples")
	}
	raw, err := readEvaluation(rules)
	if err != nil {
		return nil, err
	}
	samples, err := scenarioSamples(sc, raw)
	if err != nil {
		return nil, err
	}
	name, _ := sc.Developer["method"].(string)
	if name == "" {
		name = "default"
	}
	if method["name"] != name {
		return nil, errors.New("PLAN_CHANGED: developer method changed")
	}
	if id, ok := sc.Developer["method_id"].(string); ok && id != method["method_id"] {
		return nil, errors.New("Developer method changed; create a new experiment")
	}
	harnessName, err := filepath.Rel(root, sc.InitialHarness)
	if err != nil || !filepath.IsLocal(harnessName) {
		return nil, errors.New("initial harness must be inside the scenario")
	}
	files, scenarioFiles := Object{}, Object{}
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		hash, err := pathHash(filepath.Join(root, e.Name()))
		if err != nil {
			return nil, err
		}
		if e.Name() != "__pycache__" && e.Name() != scenario.ConfigName {
			scenarioFiles[e.Name()] = hash
		}
		if !slices.Contains([]string{"private", "evaluation.toml", scenario.ConfigName, "__pycache__", harnessName}, e.Name()) {
			files[e.Name()] = hash
		}
	}
	cfg, err := jsonValue(sc.Config)
	if err != nil {
		return nil, err
	}
	config := cfg.(Object)
	limits, err := jsonValue(sc.Limits)
	if err != nil {
		return nil, err
	}
	examCfg := config["exam"].(Object)
	groups := Object{}
	all, sides := []string{}, map[string]string{}
	for _, tid := range append(slices.Clone(sc.Practice), sc.Exam...) {
		group := sc.Tasks[tid].Group
		if group == "" {
			group = tid
		}
		groups[tid], sides[tid] = group, "practice"
		if slices.Contains(sc.Exam, tid) {
			sides[tid] = "exam"
		}
		all = append(all, tid)
	}
	grading := Object{"files": files, "rule": raw["rule"], "direction": "higher", "tasks": config["tasks"],
		"commands": config["commands"], "split": config["split"], "score": config["score"], "groups": groups,
		"grading":       Object{"failure_score": examCfg["failure_score"], "invalid_reruns": examCfg["invalid_reruns"], "aggregate": examCfg["aggregate"]},
		"score_seconds": limits.(Object)["score_seconds"]}
	eid, err := identity.Digest(grading)
	if err != nil {
		return nil, err
	}
	harness, err := identity.Tree(sc.InitialHarness)
	if err != nil {
		return nil, err
	}
	models, err := jsonValue(sc.Models)
	if err != nil {
		return nil, err
	}
	modelDigest, err := identity.Digest(models)
	if err != nil {
		return nil, err
	}
	settings, err := jsonValue(sc.SolverSettings)
	if err != nil {
		return nil, err
	}
	solverProduct := ""
	if rawSP, present := raw["solver_product"]; present {
		sp, ok := rawSP.(string)
		if !ok || !products.Builtin(sp) {
			return nil, fmt.Errorf("evaluation.toml: unsupported solver_product %v", rawSP)
		}
		desc, err := products.Lookup(sp)
		if err != nil {
			return nil, err
		}
		settingsObj, _ := settings.(Object)
		solverModel, _ := sc.Models["solver"].(string)
		if _, _, _, err := products.ExpectedRules(solverModel, settingsObj, desc.Settings); err != nil {
			return nil, fmt.Errorf("solver_settings for %s: %w", sp, err)
		}
		for k, v := range sc.SolverSettings {
			rule, ok := desc.Settings[k]
			if !ok {
				return nil, fmt.Errorf("solver_settings: unknown setting %q for product %s", k, sp)
			}
			if rule.Type == "positive_integer" {
				n := intValue(json.Number(v))
				if fmt.Sprint(n) != v || n <= 0 {
					return nil, fmt.Errorf("solver_settings: %q for product %s must be a positive integer", k, sp)
				}
			} else if !slices.Contains(rule.Values, v) {
				return nil, fmt.Errorf("solver_settings: invalid value %q for product %s setting %q", v, sp, k)
			}
		}
		solverProduct = sp
	}
	hashes, materialFiles, folders, err := scenarioMaterials(sc, state, scope.Materials)
	if err != nil {
		return nil, err
	}
	exam := Object{}
	for k, v := range examCfg {
		exam[k] = v
	}
	exam["invalid_reruns"], exam["uses"], exam["repeats"] = intValue(examCfg["invalid_reruns"]), intValue(examCfg["uses"]), intValue(examCfg["repeats"])
	lim := limits.(Object)
	runtimeLimits := Object{}
	for k, v := range lim {
		runtimeLimits[k] = v
	}
	if rs, ok := number(lim["run_seconds"]); ok {
		runtimeLimits["run_seconds"] = rs
	} else {
		runtimeLimits["run_seconds"] = float64(scenarioSeconds)
	}
	if ds, ok := number(lim["dev_seconds"]); ok {
		runtimeLimits["dev_seconds"] = ds
	}
	if db, ok := lim["dev_budget"].(Object); ok && len(db) == 0 {
		runtimeLimits["dev_budget"] = nil
	}
	solverLabel := "scenario"
	if solverProduct != "" {
		solverLabel = solverProduct
	}
	inputs := Object{"evaluation_id": eid, "method_id": method["method_id"], "target": "deliver", "checks": samples,
		"harness": harness, "developer": config["developer"], "settings": settings, "limits": runtimeLimits,
		"exam": exam, "models": modelDigest, "scenario_files": scenarioFiles, "materials": hashes,
		"material_files": materialFiles, "source": root,
		"products": Object{"solver": Object{"product": solverLabel, "model": sc.Models["solver"]}}}
	id, err := identity.Digest(inputs)
	if err != nil {
		return nil, err
	}
	p := &Plan{Scenario: sc, StateDir: state, ScenarioScope: scope, Method: method, Evaluation: grading,
		Inputs: inputs, ID: id, Executable: exe, scenarioFolders: folders}
	p.Session = qualification.Session{Request: qualification.Request{Root: ScenarioQualification(root), Tasks: all, Sides: sides}}
	p.Project = scenarioProject(sc, lim, exam, solverProduct)
	p.Experiment = Object{"id": ScenarioExperimentID, "seconds": scenarioSeconds, "development_seconds": scenarioSeconds}
	if err = p.scenarioSummary(raw, samples, materialFiles); err != nil {
		return nil, err
	}
	return p, nil
}

func scenarioProject(sc *scenario.Scenario, lim Object, exam Object, solverProduct string) *project.Project {
	p := &project.Project{Root: filepath.Dir(sc.Root), Name: filepath.Base(sc.Root), Format: 0}
	p.Tasks.Practice, p.Tasks.Exam = sc.Practice, sc.Exam
	p.Agent.Product = solverProduct
	p.Agent.Model, _ = sc.Models["solver"].(string)
	p.Developer.Model, _ = sc.Models["developer"].(string)
	p.Developer.Product, _ = sc.Developer["product"].(string)
	if p.Developer.Product == "" {
		p.Developer.Product = "scenario"
	}
	p.Developer.Method, _ = sc.Developer["method"].(string)
	p.Exam.Uses, p.Exam.Repeats = intValue(exam["uses"]), intValue(exam["repeats"])
	p.Exam.WithoutModel, _ = exam["without_model"].(bool)
	p.Limits.ScoreSeconds, _ = number(lim["score_seconds"])
	p.Limits.EnterSeconds, _ = number(lim["enter_seconds"])
	if p.Limits.ScoreSeconds == 0 {
		p.Limits.ScoreSeconds = scenarioSeconds
	}
	if p.Limits.EnterSeconds == 0 {
		p.Limits.EnterSeconds = scenarioSeconds
	}
	p.Limits.Parallel = int64(intValue(lim["parallel_runs"]))
	p.Limits.RunBudget = map[string]int64{}
	if budget, ok := lim["run_budget"].(Object); ok {
		for k, v := range budget {
			p.Limits.RunBudget[k] = int64(intValue(v))
		}
	}
	if budget, ok := lim["dev_budget"].(Object); ok {
		p.Developer.Requests = int64(intValue(budget["requests"]))
	}
	models := map[string]any{}
	for k, v := range sc.Models {
		if n, ok := v.(json.Number); ok {
			if i, err := n.Int64(); err == nil {
				v = i
			}
		}
		models[k] = v
	}
	p.Station = &site.Site{Path: sc.Root, Models: models, Raw: map[string]any{}, Products: map[string]site.Product{}}
	return p
}
