package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/gateway"
	"harness-builder/internal/identity"
	"harness-builder/internal/products"
)

type activeRunInfo struct {
	run        string
	task       string
	version    string
	runSeconds float64
	shortened  bool
	startedAt  time.Time
	runDir     string
}

func (r *Runtime) registerActiveRun(info *activeRunInfo) {
	r.runsMu.Lock()
	r.activeRuns = append(r.activeRuns, info)
	r.runsMu.Unlock()
}

func (r *Runtime) unregisterActiveRun(runID string) {
	r.runsMu.Lock()
	for i, info := range r.activeRuns {
		if info.run == runID {
			r.activeRuns = append(r.activeRuns[:i], r.activeRuns[i+1:]...)
			break
		}
	}
	r.runsMu.Unlock()
}

func (r *Runtime) snapshotActiveRuns(now time.Time) []any {
	r.runsMu.Lock()
	defer r.runsMu.Unlock()
	out := make([]any, 0, len(r.activeRuns))
	for _, info := range r.activeRuns {
		elapsed := max(0, now.Sub(info.startedAt).Seconds())
		out = append(out, Object{
			"run":             info.run,
			"task":            info.task,
			"version":         info.version,
			"run_seconds":     info.runSeconds,
			"shortened":       info.shortened,
			"started_at":      info.startedAt.UTC().Format(time.RFC3339),
			"elapsed_seconds": math.RoundToEven(elapsed*1000) / 1000,
			"run_dir":         info.runDir,
		})
	}
	return out
}

type attempt struct {
	area, pool, task, version, harness, hash string
	seconds                                  float64
	noModel                                  bool
	expect                                   Object
	completion                               func(Object) event
	runUID                                   string
	solver                                   *benchmarkSolverSpec
	hooks                                    *runLifecycleHooks
}

var errRunBudget = errors.New("development pool exhausted")

func (r *Runtime) initial(area, pool, task string) attempt {
	return attempt{area: area, pool: pool, task: task, version: "v0", hash: r.Plan.Inputs["harness"].(string), harness: filepath.Join(r.State, "harness/versions/v0")}
}

func (r *Runtime) score(ctx context.Context, dir, task, product string) (Object, error) {
	rel, err := filepath.Rel(r.State, dir)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, errors.New("invalid score directory")
	}
	private, err := ensure(r.State, filepath.Join("private-scoring", rel))
	if err != nil {
		return nil, err
	}
	output := filepath.Join(dir, "score")
	if err = os.Mkdir(output, 0700); err != nil {
		return nil, err
	}
	return r.worker(ctx, dir, "score", task, r.Plan.Project.Limits.ScoreSeconds, []string{"HB_PRIVATE_SCORE=" + private, "HB_PRODUCT=" + product, "HB_OUT=" + output})
}

func scoreValue(dir string) any {
	raw, err := os.ReadFile(filepath.Join(dir, "score/score.json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return gradeScoreValue(dir)
		}
		return nil
	}
	v, err := identity.Decode(raw)
	if err != nil {
		return nil
	}
	obj, _ := v.(Object)
	n, ok := obj["score"].(json.Number)
	if !ok {
		return nil
	}
	if _, err = n.Float64(); err != nil {
		return nil
	}
	return n
}

func (r *Runtime) invalid(ctx context.Context, dir string, a attempt) (Object, error) {
	env := []string{"HB_RUN=" + dir}
	if a.noModel {
		env = append(env, "HB_NO_MODEL=1")
	}
	check, err := r.worker(ctx, dir, "invalid", a.task, r.Plan.Project.Limits.ScoreSeconds, env)
	if err != nil {
		return nil, err
	}
	if check["no_condition"] == true {
		return Object{"verdict": "no_condition"}, nil
	}
	result := Object{"check_result": check, "verdict": "check_error"}
	if succeeded(check) {
		result["verdict"] = "valid"
	} else if check["exit_code"] == 10 && check["timed_out"] == false {
		msg, err := os.ReadFile(filepath.Join(dir, "invalid.stdout"))
		if err != nil {
			return nil, err
		}
		result["verdict"], result["reason"] = "invalid", strings.TrimSpace(string(msg))
	}
	return result, nil
}

func (r *Runtime) solverRules(model string) ([]gateway.Rule, error) {
	if sp := r.Plan.Project.SolverProduct(); sp != "" {
		desc, err := products.Lookup(sp)
		if err != nil {
			return nil, err
		}
		settings, _ := r.Plan.Inputs["settings"].(Object)
		paths, expected, names, err := products.ExpectedRules(model, settings, desc.Settings)
		if err != nil {
			return nil, err
		}
		rules := make([]gateway.Rule, 0, len(paths))
		for _, path := range paths {
			rules = append(rules, gateway.Rule{Name: names[path], Path: path, Value: expected[path]})
		}
		return rules, nil
	}
	if model == "" {
		return nil, nil
	}
	return []gateway.Rule{{Name: "model", Path: "model", Value: model}}, nil
}

func (r *Runtime) solve(ctx context.Context, dir string, a attempt) (Object, Object, error) {
	out := filepath.Join(dir, "out")
	if err := os.Mkdir(out, 0700); err != nil {
		return nil, nil, err
	}
	caps := gateway.Caps(r.Plan.Project.Limits.RunBudget)
	if a.noModel {
		caps = gateway.Caps{"requests": 0}
	}
	model := r.Plan.Project.Agent.Model
	var rules []gateway.Rule
	var err error
	solveCtx := ctx
	if r.Plan != nil && r.Plan.IsBenchmark() {
		spec := a.solver
		if spec == nil {
			spec, err = r.defaultBenchmarkSolverSpec()
			if err != nil {
				return nil, nil, err
			}
		}
		if spec.Model != "" {
			model = spec.Model
		}
		rules, err = r.solverRulesForSpec(spec)
		solveCtx = context.WithValue(ctx, benchAttemptKey{}, benchAttemptCtx{
			runUID: a.runUID,
			solver: spec,
			hooks:  a.hooks,
		})
	} else {
		rules, err = r.solverRules(model)
	}
	if err != nil {
		return nil, nil, err
	}
	key, err := r.proxy.IssueWithRules(filepath.Join(a.area, "runs", filepath.Base(dir)), a.pool, model, caps, "solver", rules)
	if err != nil {
		return nil, nil, err
	}
	env := []string{"HB_OUT=" + out, "HB_HARNESS=" + a.harness, "HB_MODEL=" + model, "HB_MODEL_URL=" + r.url, "HB_MODEL_KEY=" + key}
	if a.noModel {
		env = append(env, "HB_NO_MODEL=1")
	}
	result, runErr := r.workerWindow(solveCtx, dir, "run", a.task, a.seconds, env, func(start, end time.Time) {
		r.proxy.SealKey(key, start, end)
	})
	wait := 5 * time.Second
	if !r.Deadline.IsZero() {
		wait = min(wait, max(0, time.Until(r.Deadline)))
	}
	receipt, err := r.proxy.CloseKey(key, wait)
	if err != nil {
		return nil, nil, err
	}
	usage, err := wire(receipt)
	if err != nil {
		return nil, nil, err
	}
	var runMetaErr error
	if r.Plan.Scenario == nil && result != nil {
		runMeta := Object{
			"timed_out":                        result["timed_out"],
			"elapsed_seconds":                  result["seconds"],
			"exit_code":                        result["exit_code"],
			"started":                          result["started"],
			"error":                            result["error"],
			"container_start_overhead_seconds": result["container_start_overhead_seconds"],
		}
		runMetaErr = store(filepath.Join(dir, "run_result.json"), runMeta)
	}
	return result, usage, errors.Join(runErr, runMetaErr, store(filepath.Join(dir, "usage.json"), usage))
}

// Judge every completed attempt, including a failed solver process. Only the
// receipt checker determines whether the retry allowance can be used.
func (r *Runtime) run(ctx context.Context, a attempt) (Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Holdout tasks run only inside the independent exam domain, never in a
	// development runtime, and only for exam attempts. A derived replay pack
	// (scope="replay", previously_used=true, blind=false, with provenance) has
	// its own explicit compare-only scope check that never opens raw reserved tasks.
	if side := r.Plan.Session.Sides[a.task]; side != "practice" && !(side == "exam" && r.examDomain && a.pool == "exam") && !r.allowDerivedReplayTask(a.task, a.pool) {
		return nil, errors.New("expected a public practice task")
	}
	if r.examDomain && a.pool != "exam" {
		return nil, errors.New("the exam domain runs exam attempts only")
	}
	limit := r.Plan.Inputs["limits"].(Object)["run_seconds"].(float64)
	if a.seconds == 0 {
		a.seconds = limit
	}
	if !(a.seconds > 0 && a.seconds <= limit) {
		return nil, errors.New("invalid solver time limit")
	}
	if hash, err := identity.Tree(a.harness); err != nil || hash != a.hash {
		return nil, errors.New("harness differs from saved version")
	}
	if over := r.proxy.Exceeded(a.pool); len(over) > 0 {
		reason := "budget of pool '" + a.pool + "' reached: " + strings.Join(over, "; ")
		if err := r.append(event{"run_refused", Object{"area": a.area, "task": a.task, "version": a.version, "reason": reason}}); err != nil {
			return nil, err
		}
		return nil, errors.Join(errors.New(reason), errRunBudget)
	}
	dir, err := allocate(r.State, filepath.Join(a.area, "runs"), "r")
	if err != nil {
		return nil, err
	}
	base := Object{"area": a.area, "pool": a.pool, "run": filepath.Base(dir), "task": a.task, "version": a.version, "harness_hash": a.hash,
		"run_seconds": a.seconds, "solver_settings": r.Plan.Inputs["settings"], "model_allowed": !a.noModel}
	if a.area == "dev" && (a.pool == "dev" || a.pool == "baseline") {
		inputs := r.Plan.Inputs
		condition, err := conditionID(inputs, a.seconds)
		if err != nil {
			return nil, err
		}
		base["condition_id"], base["shortened"], base["failure_score"] = condition, a.seconds != limit, inputs["exam"].(Object)["failure_score"]
	}
	if a.expect != nil {
		base["prediction"] = Object{"expect": a.expect}
	}
	if err = r.begin(event{"run_started", base}); err != nil {
		return nil, err
	}
	runID := filepath.Base(dir)
	if a.area == "dev" {
		shortened, _ := base["shortened"].(bool)
		r.registerActiveRun(&activeRunInfo{
			run:        runID,
			task:       a.task,
			version:    a.version,
			runSeconds: a.seconds,
			shortened:  shortened,
			startedAt:  time.Now().UTC(),
			runDir:     dir,
		})
		defer r.unregisterActiveRun(runID)
	}
	statusPath := filepath.Join(dir, "status.json")
	if err = storeReplace(statusPath, Object{
		"run":          runID,
		"task":         a.task,
		"version":      a.version,
		"status":       "running",
		"record_ready": false,
	}); err != nil {
		base["error"] = err.Error()
		return nil, errors.Join(err, seal(dir), r.append(event{"run_aborted", base}))
	}
	run, usage, err := r.solve(ctx, dir, a)
	var score, invalid Object
	if err == nil {
		score, err = r.score(ctx, dir, a.task, filepath.Join(dir, "out"))
	}
	if err == nil {
		invalid, err = r.invalid(ctx, dir, a)
	}
	if err != nil {
		base["error"], base["usage"] = err.Error(), usage
		statusErr := storeReplace(statusPath, Object{
			"run":          runID,
			"task":         a.task,
			"version":      a.version,
			"status":       "aborted",
			"record_ready": false,
			"error":        err.Error(),
		})
		return nil, errors.Join(err, statusErr, seal(dir), r.append(event{"run_aborted", base}))
	}
	record := maps.Clone(base)
	record["run_result"], record["score_result"], record["invalid"], record["usage"] = run, score, invalid, usage
	if base["condition_id"] != nil {
		record["score"] = nil
		if succeeded(score) {
			record["score"] = r.scored(dir)
		}
		if imported, ok := r.Plan.Inputs["baseline_import"].(Object); ok && !sameStudy(usage["response_models"], imported["response_models"]) {
			record["condition_id"], record["comparison_excluded"] = nil, "solver_response_model_changed"
		}
	}
	if a.expect != nil {
		record["prediction"] = observePrediction(r.scorePath(dir), record, a.expect)
	}
	if err = store(filepath.Join(dir, "record.json"), record); err != nil {
		return nil, err
	}
	if err = storeReplace(statusPath, Object{
		"run":          runID,
		"task":         a.task,
		"version":      a.version,
		"status":       "finished",
		"record_ready": true,
	}); err != nil {
		return nil, err
	}
	if err = seal(dir); err != nil {
		return nil, err
	}
	batch := []event{{"run_finished", record}}
	if a.completion != nil {
		batch = append(batch, a.completion(record))
	}
	return record, r.append(batch...)
}

func allowDerivedReplayPack(pk *benchmark.Pack, pool string) bool {
	if pk == nil || pool != "compare" {
		return false
	}
	return pk.Lock.Scope == benchmark.ScopeReplay &&
		pk.Lock.PreviouslyUsed &&
		!pk.Lock.Blind &&
		len(pk.Lock.Provenance) > 0
}

func (r *Runtime) allowDerivedReplayTask(task, pool string) bool {
	if r == nil || r.examDomain || pool != "compare" || r.Plan == nil || !r.Plan.IsBenchmark() || r.Plan.Project == nil {
		return false
	}
	pk, err := r.benchmarkPack()
	if err != nil || !allowDerivedReplayPack(pk, pool) {
		return false
	}
	if !allowDerivedReplayPack(r.Plan.Project.Pack, pool) {
		return false
	}
	_, ok := pk.Task(task)
	return ok
}
