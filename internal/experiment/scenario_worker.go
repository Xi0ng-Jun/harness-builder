package experiment

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/scenario"
)

var sceneCache sync.Map // frozen scenario path -> *scenario.Scenario

func (r *Runtime) frozenScenario() (*scenario.Scenario, error) {
	if v, ok := sceneCache.Load(r.scene); ok {
		return v.(*scenario.Scenario), nil
	}
	sc, err := scenario.Load(r.scene)
	if err != nil {
		return nil, err
	}
	sceneCache.Store(r.scene, sc)
	return sc, nil
}

// practiceDir is the developer's read-only copy of the public practice tasks.
func (r *Runtime) practiceDir() string {
	if r.Plan.Scenario != nil {
		return filepath.Join(filepath.Dir(r.scene), "practice")
	}
	return filepath.Join(r.scene, "practice")
}

func (r *Runtime) scorePath(dir string) string {
	if r.Plan != nil && r.Plan.IsBenchmark() {
		return filepath.Join(dir, benchmark.GradeFile)
	}
	file := "score.json"
	if r.Plan.Scenario != nil {
		sc, err := r.frozenScenario()
		if err != nil {
			return ""
		}
		spec, _ := sc.Config["score"].(Object)
		file, _ = spec["file"].(string)
		if !filepath.IsLocal(file) {
			return ""
		}
	}
	return filepath.Join(dir, "score", file)
}

// scored reads a run's numeric score using the scenario's declared score
// file and key; the built-in worker always writes score/score.json:score.
func (r *Runtime) scored(dir string) any {
	if r.Plan != nil && r.Plan.IsBenchmark() {
		return gradeScoreValue(dir)
	}
	if !regularScoreFile(r.scorePath(dir)) {
		return nil
	}
	if r.Plan.Scenario == nil {
		return scoreValue(dir)
	}
	sc, err := r.frozenScenario()
	if err != nil {
		return nil
	}
	if v, ok := sc.ScoreValue(filepath.Join(dir, "score")); ok {
		return v
	}
	return nil
}

func commandObject(res scenario.CommandResult) Object {
	var exit, problem any
	if res.ExitCode != nil {
		exit = *res.ExitCode
	}
	if res.Error != "" {
		problem = res.Error
	}
	return Object{"started": res.Started, "timed_out": res.TimedOut, "error": problem, "exit_code": exit, "seconds": res.Seconds}
}

// scenarioWorker runs an explicit scenario's own run, score, enter or
// invalid command with the original environment contract, from the frozen
// copy. Logs land in dir/<op>.stdout and dir/<op>.stderr as for the
// built-in worker.
func (r *Runtime) scenarioWorker(ctx context.Context, dir, op, task string, seconds float64, env []string, args ...string) (Object, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sc, err := r.frozenScenario()
	if err != nil {
		return nil, err
	}
	vars := map[string]string{}
	for _, kv := range stripExamEnv(env) {
		if k, v, ok := strings.Cut(kv, "="); ok {
			vars[k] = v
		}
	}
	timeout := scenario.Seconds(seconds)
	noModel := vars["HB_NO_MODEL"] == "1"
	var res scenario.CommandResult
	switch op {
	case "run":
		res, err = sc.Run(task, vars["HB_HARNESS"], vars["HB_OUT"], dir, scenario.RunOptions{ModelURL: vars["HB_MODEL_URL"],
			ModelKey: vars["HB_MODEL_KEY"], Model: vars["HB_MODEL"], Timeout: timeout, NoModel: noModel, Context: ctx})
	case "score":
		private := vars["HB_PRIVATE_SCORE"]
		if private != "" {
			// The runtime reserves an empty private folder; the scenario creates it.
			if err = os.Remove(private); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
		res, err = sc.Score(task, vars["HB_PRODUCT"], vars["HB_OUT"], dir, scenario.ScoreOptions{Timeout: timeout, PrivateOut: private, Context: ctx})
	case "invalid":
		var check *scenario.CommandResult
		check, err = sc.CheckInvalid(task, vars["HB_RUN"], dir, scenario.InvalidOptions{Timeout: timeout, NoModel: noModel, Context: ctx})
		if err == nil && check == nil {
			return Object{"no_condition": true}, ctx.Err()
		}
		if check != nil {
			res = *check
		}
	case "enter":
		res, err = sc.Enter(task, args, vars["HB_WORK"], dir, scenario.EnterOptions{Timeout: timeout, Context: ctx})
	default:
		return nil, errors.New("unknown scenario command")
	}
	if err != nil {
		return nil, err
	}
	return commandObject(res), ctx.Err()
}
