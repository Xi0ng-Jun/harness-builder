package experiment

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/configfile"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

var counters = []string{"requests", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens", "total_tokens"}

func totals() Object {
	data := Object{"records": []any{}}
	for _, k := range counters {
		data[k] = int64(0)
	}
	return data
}

func addCost(target Object, row Object, seq int) error {
	usage, _ := row["usage"].(Object)
	if len(usage) == 0 {
		return nil
	}
	target["records"] = append(target["records"].([]any), seq)
	for _, k := range counters {
		if _, exists := usage[k]; !exists {
			continue
		}
		n, ok := usage[k].(json.Number)
		count, err := n.Int64()
		if !ok || err != nil || count < 0 || count > math.MaxInt64-target[k].(int64) {
			return errors.New("invalid stored model usage")
		}
		target[k] = target[k].(int64) + count
	}
	return nil
}

func matches(path string, receipt Object) bool {
	if actual, err := filepath.EvalSymlinks(path); err != nil || actual != path {
		return false
	}
	for _, name := range []string{"report.json", "delivery.json", "README.md"} {
		if _, err := identity.File(filepath.Join(path, name)); err != nil {
			return false
		}
	}
	data, err := os.ReadFile(filepath.Join(path, "delivery.json"))
	if err != nil {
		return false
	}
	v, err := identity.Decode(data)
	obj, _ := v.(Object)
	if err != nil || len(obj) != 3 {
		return false
	}
	for k, want := range receipt {
		if obj[k] != want {
			return false
		}
	}
	hash, err := identity.Tree(filepath.Join(path, "harness"))
	return err == nil && hash == receipt["hash"]
}

// Results is read-only, including when a journaled write has not yet been
// repaired. Never derive historical budgets or task sets from today's project.
func Results(state string, running bool) (Object, error) {
	return readResults(state, running, nil)
}

func readResults(state string, running bool, facts *reportFacts) (Object, error) {
	if real, err := filepath.EvalSymlinks(filepath.Join(state, "ledger")); err != nil || real != filepath.Join(state, "ledger") {
		return nil, errors.New("invalid experiment location")
	}
	check, base, dev, agent, trial, cmpPool := totals(), totals(), totals(), totals(), totals(), totals()
	pools := map[string]Object{"check": check, "baseline": base, "dev": dev, "delivery": trial, "compare": cmpPool}
	var tasks []string
	var rows []observation
	var deadline int64
	var seconds float64
	var limit, cap int64
	var limitSet bool
	var devCaps map[string]int64
	var frozen, candidate, number string
	var passed, program, last Object
	var baselineImport, approvedImport Object
	var history examHistory
	checks, names, invalid := []any{}, []any{}, []any{}
	runs, scorings := 0, 0
	var stop, code any
	var stoppedAt, staged string
	var timedOut, interrupted, checkFailed bool
	var (
		isBenchmark      bool
		isCompareState   bool
		benchConditionID string
		benchEvalID      string
		benchPubPackID   string
		benchConformance Object
		compareReg       Object
		compareFin       Object
		gradedCount      int
		notGradedCount   int
		infraErrCount    int
		validGradeCount  int
		invalidGradeCnt  int
		violationCnt     int
		judgeHashes      = []string{}
		seenGrades       = map[string]bool{}
		blocksReserved   int
		blocksSettled    int
		pairedRunsCount  int
		skewBreaches     int
		skewAcks         int
	)
	recordGradeStats := func(uid, gs, val, jh string, infraOK bool) {
		if uid != "" {
			if seenGrades[uid] {
				return
			}
			seenGrades[uid] = true
		}
		switch gs {
		case benchmark.GradeGraded, "scored":
			gradedCount++
		case benchmark.GradeNotGraded, "no_score":
			notGradedCount++
		case benchmark.GradeInfraError, "unavailable":
			infraErrCount++
		}
		if !infraOK && gs != benchmark.GradeInfraError && gs != "unavailable" {
			infraErrCount++
		}
		switch val {
		case benchmark.ValidityValid:
			validGradeCount++
		case benchmark.ValidityInvalid:
			invalidGradeCnt++
		case benchmark.ValidityViolation:
			violationCnt++
		}
		if jh != "" && !slices.Contains(judgeHashes, jh) {
			judgeHashes = append(judgeHashes, jh)
		}
	}
	buildBenchSummary := func() Object {
		if !isBenchmark {
			return nil
		}
		paired := Object{
			"blocks_reserved": blocksReserved,
			"blocks_settled":  blocksSettled,
			"runs":            pairedRunsCount,
			"skew_breaches":   skewBreaches,
			"skew_acks":       skewAcks,
		}
		if compareFin != nil && compareFin["report"] != nil {
			paired["report"] = compareFin["report"]
		}
		return Object{
			"mode":           benchmark.ProjectMode,
			"condition_id":   emptyToNil(benchConditionID),
			"evaluation_id":  emptyToNil(benchEvalID),
			"public_pack_id": emptyToNil(benchPubPackID),
			"conformance":    benchConformance,
			"grades": Object{
				"graded":       gradedCount,
				"not_graded":   notGradedCount,
				"infra_error":  infraErrCount,
				"valid":        validGradeCount,
				"invalid":      invalidGradeCnt,
				"violation":    violationCnt,
				"judge_hashes": judgeHashes,
			},
			"paired": paired,
		}
	}
	head, err := ledger.Read(filepath.Join(state, "ledger"), func(e ledger.Record) error {
		value, err := identity.Decode(e.Data)
		if err != nil {
			return err
		}
		data, ok := value.(Object)
		if !ok {
			return errors.New("invalid ledger payload")
		}
		if facts != nil {
			facts.observe(e, data)
		}
		stop, staged = nil, ""
		last = Object{"seq": e.Seq, "kind": e.Kind, "time": e.Time}
		switch e.Kind {
		case "baseline_imported":
			if baselineImport != nil || !sameStudy(approvedImport, data) {
				return errors.New("unapproved baseline receipt")
			}
			baselineImport = data
		case "exam_started", "exam_run", "exam_finished", "exam_closed":
			if passed == nil {
				return errors.New("exam without accepted delivery")
			}
			return history.observe(e, data)
		case "experiment_started":
			var start struct {
				Deadline   int64
				Experiment struct {
					ID  string
					Dev int64 `json:"development_seconds"`
				}
			}
			if e.Seq != 0 || json.Unmarshal(e.Data, &start) != nil || start.Deadline <= 0 || start.Deadline >= 253402300799 || start.Experiment.Dev <= 0 {
				return errors.New("invalid experiment approval")
			}
			if start.Experiment.ID != plan.ScenarioExperimentID && start.Experiment.ID != filepath.Base(filepath.Dir(state)) && !(filepath.Base(filepath.Dir(state)) == "rounds" && start.Experiment.ID == filepath.Base(state) && studyStatusRoundName.MatchString(start.Experiment.ID)) {
				return errors.New("experiment location differs from approval")
			}
			number, deadline, limit, limitSet = start.Experiment.ID, start.Deadline, start.Experiment.Dev, true
		case "scenario":
			if cfg, ok := data["config"].(Object); ok {
				if cfg["mode"] == benchmark.ProjectMode {
					isBenchmark = true
				}
				if benchPubPackID == "" {
					benchPubPackID, _ = cfg["public_pack_id"].(string)
				}
			}
			if len(tasks) == 0 {
				var sc struct {
					Config struct {
						Split  struct{ Practice []string }
						Limits struct {
							DevSeconds *float64         `json:"dev_seconds"`
							DevBudget  map[string]int64 `json:"dev_budget"`
						}
					}
				}
				if json.Unmarshal(e.Data, &sc) == nil {
					if len(sc.Config.Split.Practice) > 0 {
						tasks = sc.Config.Split.Practice
					}
					if !limitSet && sc.Config.Limits.DevSeconds != nil && *sc.Config.Limits.DevSeconds > 0 {
						limit, limitSet = int64(*sc.Config.Limits.DevSeconds), true
					}
					if devCaps == nil && len(sc.Config.Limits.DevBudget) > 0 {
						devCaps = sc.Config.Limits.DevBudget
						if r, ok := devCaps["requests"]; ok {
							cap = r
						}
					}
				}
			}
		case "split_locked":
			var locked struct{ Split struct{ Practice []string } }
			if err = json.Unmarshal(e.Data, &locked); err != nil {
				return err
			}
			tasks = locked.Split.Practice
		case "evaluation_frozen":
			frozen = e.Hash
			program, _ = data["program"].(Object)
			if program != nil && program["mode"] == benchmark.ProjectMode {
				isBenchmark = true
			}
			if benchEvalID == "" {
				benchEvalID, _ = data["evaluation_id"].(string)
			}
		case "plan_accepted":
			inputs, _ := data["inputs"].(Object)
			if inputs != nil && inputs["mode"] == benchmark.ProjectMode {
				isBenchmark = true
				if cid, _ := inputs["condition_id"].(string); cid != "" {
					benchConditionID = cid
				}
				if eid, _ := inputs["evaluation_id"].(string); eid != "" {
					benchEvalID = eid
				}
				if pid, _ := inputs["public_pack_id"].(string); pid != "" {
					benchPubPackID = pid
				}
				if cp, ok := inputs["conformance_proof"].(Object); ok {
					benchConformance = cp
				}
			}
			approvedImport, _ = inputs["baseline_import"].(Object)
			limits, _ := inputs["limits"].(Object)
			if _, ok := limits["dev_budget"]; !ok {
				return errors.New("invalid development budget")
			}
			if rawDev, ok := limits["dev_budget"].(Object); ok && len(rawDev) > 0 {
				parsed := map[string]int64{}
				for k, v := range rawDev {
					var val int64
					switch x := v.(type) {
					case json.Number:
						n, err := x.Int64()
						if err != nil {
							return errors.New("invalid development budget")
						}
						val = n
					case int64:
						val = x
					case int:
						val = int64(x)
					default:
						return errors.New("invalid development budget")
					}
					if val <= 0 {
						return errors.New("invalid development budget")
					}
					parsed[k] = val
				}
				devCaps = parsed
				cap = parsed["requests"]
			}
			if ds, ok := limits["dev_seconds"].(json.Number); ok {
				if f, err := ds.Float64(); err == nil && f > 0 && number == plan.ScenarioExperimentID {
					limit, limitSet = int64(f), true
				}
			}
		case "dev_session_finished":
			agentResult, _ := data["agent_result"].(Object)
			timedOut = agentResult["timed_out"] == true
			interrupted = data["error"] != nil
			var session struct{ Seconds float64 }
			if err = json.Unmarshal(e.Data, &session); err != nil || session.Seconds < 0 || data["seconds"] == nil {
				return errors.New("invalid development duration")
			}
			seconds += session.Seconds
			return addCost(agent, data, e.Seq)
		case "compare_registered":
			isBenchmark, isCompareState = true, true
			compareReg = data
			if eid, _ := data["evaluation_id"].(string); eid != "" {
				benchEvalID = eid
			}
		case "compare_finished":
			isBenchmark, isCompareState = true, true
			compareFin = data
		case "block_reserved":
			isBenchmark = true
			blocksReserved++
		case "block_settled":
			isBenchmark = true
			blocksSettled++
		case "compare_run":
			isBenchmark = true
			pairedRunsCount++
		case "skew_breach":
			isBenchmark = true
			skewBreaches++
		case "skew_ack":
			isBenchmark = true
			skewAcks++
		case "score_saved":
			isBenchmark = true
			uid, _ := data["run_uid"].(string)
			if uid == "" {
				area, _ := data["area"].(string)
				runName, _ := data["run"].(string)
				if area != "" && runName != "" {
					uid = area + "/" + runName
				}
			}
			gs, _ := data["grade_status"].(string)
			val, _ := data["validity"].(string)
			jh, _ := data["judge_hash"].(string)
			infraOK := data["infra_ok"] != false
			recordGradeStats(uid, gs, val, jh, infraOK)
		case "score_finished":
			if data["area"] == "dev" {
				scorings++
			}
		case "run_finished", "run_aborted":
			if data["pool"] == "exam" {
				if e.Kind == "run_aborted" {
					return nil
				}
				return history.observe(e, data)
			}
			var row observation
			if err = json.Unmarshal(e.Data, &row); err != nil {
				return err
			}
			if origin, ok := data["imported"].(Object); ok {
				ids, _ := approvedImport["runs"].(Object)
				if row.Area != "dev" || row.Pool != "baseline" || e.Kind != "run_finished" || approvedImport == nil || origin["archive"] != approvedImport["sha256"] || origin["run"] != row.Run || ids[row.Task] != row.Run {
					return errors.New("invalid imported run")
				}
			} else if target := pools[row.Pool]; target == nil {
				return errors.New("unsupported model usage pool")
			} else if e.Kind == "run_finished" || row.Pool == "dev" || row.Pool == "baseline" {
				if err = addCost(target, data, e.Seq); err != nil {
					return err
				}
			}
			if e.Kind == "run_finished" {
				uid, _ := data["run_uid"].(string)
				if uid == "" && row.Area != "" && row.Run != "" {
					uid = row.Area + "/" + row.Run
				}
				if !seenGrades[uid] && row.Area != "" && row.Run != "" {
					if g, gErr := benchmark.ReadGrade(filepath.Join(state, row.Area, "runs", row.Run, benchmark.GradeFile)); gErr == nil {
						isBenchmark = true
						recordGradeStats(uid, g.GradeStatus, g.Validity, g.JudgeHash, g.InfraOK)
					}
				}
				if row.Pool != "compare" {
					if row.Pool == "dev" {
						runs++
					}
					rows = append(rows, row)
				}
				if row.Invalid.Verdict == "invalid" {
					invalid = append(invalid, Object{"record": e.Seq, "run": row.Area + "/runs/" + row.Run, "task": row.Task, "reason": row.Invalid.Reason})
				}
			}
		case "delivery_designated":
			candidate, _ = data["version"].(string)
			passed = nil
			data["record"], data["time"] = e.Seq, e.Time
			names = append(names, data)
		case "delivery_checked":
			data["record"], data["time"] = e.Seq, e.Time
			checks = append(checks, data)
			passed = nil
			if data["outcome"] == "passed" && len(names) > 0 && data["version"] == candidate && data["hash"] == names[len(names)-1].(Object)["hash"] && fmt.Sprint(data["designation"]) == fmt.Sprint(names[len(names)-1].(Object)["record"]) {
				passed = data
			}
		case "workflow_finished":
			stop = data["reason"]
			stoppedAt, _ = data["stopped_at"].(string)
			// Reaching an authorized intermediate stage is neither delivery nor
			// a failure; it only says another approval is needed.
			if target, _ := data["target"].(string); data["reached"] == true && (target == "baseline" || target == "develop") {
				staged = target
			}
		case "check_finished":
			checkFailed = data["ok"] == false
		case "stop_requested":
			interrupted = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var left int64
	var until any
	hasDeadline := deadline > 0
	if hasDeadline {
		left = max(int64(0), int64(time.Until(time.Unix(deadline, 0)).Seconds()))
		until = time.Unix(deadline, 0).UTC().Format(stamp)
	}
	if frozen == "" {
		if number == "" {
			costs := Object{"development": Object{"developer_agent": agent, "runs": dev, "total": dev}, "baseline": base, "delivery_trials": trial, "access_checks": check}
			if len(cmpPool["records"].([]any)) > 0 {
				costs["compare"] = cmpPool
			}
			if isCompareState {
				stage := "compare_incomplete"
				nextAct := "compare_run"
				if compareFin != nil {
					stage = "compare_finished"
					nextAct = "compare_results"
				}
				var cmpPlanID any
				if compareReg != nil {
					cmpPlanID = compareReg["plan_id"]
				}
				return Object{
					"schema_version":                1,
					"stage":                         stage,
					"experiment":                    emptyToNil(benchEvalID),
					"plan_id":                       cmpPlanID,
					"candidate":                     nil,
					"baseline_import":               nil,
					"baseline":                      nil,
					"practice":                      nil,
					"output":                        nil,
					"next_action":                   nextAct,
					"delivery":                      Object{"designations": []any{}, "checks": []any{}, "delivered": nil},
					"costs":                         costs,
					"outcome":                       Object{"id": emptyToNil(benchEvalID), "deadline": nil, "remaining_seconds": nil, "reason": nil, "budget_exhausted": false, "code": nil, "activity": nil},
					"exams":                         []any{},
					"invalid":                       invalid,
					"remaining_after_settled_usage": Object{},
					"development_runs":              0,
					"scorings":                      0,
					"last_activity":                 last,
					"ledger":                        Object{"entries": head.Count, "last_hash": head.Hash, "problems": []any{}},
					"benchmark":                     buildBenchSummary(),
				}, nil
			}
			// Historical Python state without experiment_started or evaluation_frozen:
			// return read-only summary instead of refusing.
			budget := Object{}
			if limitSet {
				budget["seconds"] = max(0, float64(limit)-seconds)
			}
			for k, v := range devCaps {
				if u, ok := dev[k].(int64); ok {
					budget[k] = max(int64(0), v-u)
				}
			}
			baseline, pair := comparisons(tasks, rows, candidate)
			stage := "legacy_read_only"
			if passed != nil {
				stage = "delivered"
			}
			outcome := Object{"id": nil, "deadline": nil, "remaining_seconds": nil, "reason": "Historical state without frozen evaluation (read-only).", "budget_exhausted": false, "code": "LEGACY_READ_ONLY", "activity": nil}
			result := Object{"schema_version": 1, "stage": stage, "experiment": nil, "candidate": nil, "baseline_import": baselineImport, "baseline": baseline, "practice": pair, "output": nil,
				"next_action": "plan", "delivery": Object{"designations": names, "checks": checks, "delivered": nil}, "costs": costs, "outcome": outcome, "exams": []any{}, "invalid": invalid,
				"remaining_after_settled_usage": budget, "development_runs": runs, "scorings": scorings, "last_activity": last, "ledger": Object{"entries": head.Count, "last_hash": head.Hash, "problems": []any{}}}
			if candidate != "" {
				result["candidate"] = candidate
			}
			if pair == nil {
				result["practice"] = nil
			}
			return result, nil
		}
		stage, action := "preparation_incomplete", "resume"
		if running {
			stage, action = "preparing", "status"
		} else if hasDeadline && left == 0 {
			action = "review_budget"
		}
		return Object{"schema_version": 1, "stage": stage, "ready": false, "next_action": action, "deadline": until, "experiment": Object{"id": number}}, nil
	}
	total := Object{}
	for _, k := range counters {
		if agent[k].(int64) > math.MaxInt64-dev[k].(int64) {
			return nil, errors.New("invalid total usage")
		}
		total[k] = agent[k].(int64) + dev[k].(int64)
	}
	seconds = math.RoundToEven(seconds*1000) / 1000
	if facts != nil {
		facts.seconds = seconds
	}
	costs := Object{"development": Object{"developer_agent": agent, "runs": dev, "total": total}, "baseline": base, "delivery_trials": trial, "access_checks": check}
	if len(cmpPool["records"].([]any)) > 0 {
		costs["compare"] = cmpPool
	}
	budget := Object{}
	if limitSet {
		budget["seconds"] = max(0, float64(limit)-seconds)
	}
	if cap > 0 {
		budget["requests"] = max(0, cap-total["requests"].(int64))
	}
	for k, v := range devCaps {
		if k == "requests" {
			continue
		}
		if u, ok := total[k].(int64); ok {
			budget[k] = max(int64(0), v-u)
		}
	}
	baseline, pair := comparisons(tasks, rows, candidate)
	stage, action := "not_nominated", "resume"
	var output, done, version any
	if candidate != "" {
		stage, action, version = "nominated", "resume", candidate
		if len(checks) > 0 && checks[len(checks)-1].(Object)["record"].(int) > names[len(names)-1].(Object)["record"].(int) {
			stage, action = "delivery_failed", "resume"
		}
	}
	if running {
		stage, action = "running", "status"
	}
	if passed != nil {
		stage, action = "delivered", "export"
		if !versionName.MatchString(candidate) {
			return nil, errors.New("invalid delivery version")
		}
		folder := filepath.Join(state, "harness/versions", candidate)
		if real, err := filepath.EvalSymlinks(folder); err != nil || real != folder {
			return nil, errors.New("missing or linked delivery version")
		}
		digest, readErr := identity.Tree(folder)
		manifest := filepath.Join(folder, "MANIFEST.md")
		hash, hashErr := identity.File(manifest)
		done = Object{"record": passed["record"], "version": candidate, "hash": passed["hash"], "folder_matches_hash": readErr == nil && digest == passed["hash"],
			"manifest": nil, "manifest_sha256": passed["manifest_sha256"], "manifest_matches_hash": hashErr == nil && hash == passed["manifest_sha256"]}
		if hashErr == nil {
			if raw, err := os.ReadFile(manifest); err == nil {
				done.(Object)["manifest"] = string(raw)
			}
		}
		path := filepath.Join(filepath.Dir(state), "output", frozen[:16])
		if matches(path, Object{"experiment": frozen, "version": candidate, "hash": passed["hash"]}) {
			output, action = path, "review_delivery"
		}
	}
	exams, err := history.verified()
	if err != nil {
		return nil, err
	}
	if len(exams) > 0 {
		stage, action = "exam_incomplete", "review_exam"
		if exams[len(exams)-1].(Object)["status"] == "finished" {
			stage = "examined"
		}
	}
	budgetDepleted := budget["seconds"] == float64(0)
	for k := range devCaps {
		if budget[k] == int64(0) {
			budgetDepleted = true
		}
	}
	exhausted := (hasDeadline && left == 0) || stage != "delivered" && stage != "examined" && stage != "nominated" && budgetDepleted
	if !running && passed == nil && exhausted {
		action = "review_budget"
	}
	if running || passed != nil {
		stop = nil
	} else {
		switch {
		case stop != nil:
			code = "RUN_STOPPED"
			if stoppedAt == "develop" && timedOut {
				code = "DEVELOPMENT_TIMEOUT"
			}
		case staged != "":
			code, stop = "STAGE_REACHED", "Stopped after the authorized "+staged+" stage; not delivered. Preview optimize --resume to continue."
		case timedOut:
			code, stop = "DEVELOPMENT_TIMEOUT", "Development session timed out."
		case hasDeadline && left == 0:
			code, stop = "TIME_LIMIT", "The approved experiment window has ended."
		case interrupted:
			code, stop = "INTERRUPTED", "The run was interrupted."
		case stage == "delivery_failed":
			code, stop = "DELIVERY_FAILED", "The nominated version did not pass the delivery check."
		case checkFailed:
			code, stop = "CHECK_FAILED", "Access check failed before development."
		}
	}
	var remainingSeconds any
	if hasDeadline {
		remainingSeconds = left
	}
	outcome := Object{"id": number, "deadline": until, "remaining_seconds": remainingSeconds, "reason": stop, "budget_exhausted": exhausted, "code": code, "activity": nil}
	if running {
		outcome["activity"] = "optimize"
	}
	result := Object{"schema_version": 1, "stage": stage, "experiment": frozen, "candidate": version, "baseline_import": baselineImport, "baseline": baseline, "practice": pair, "output": output,
		"next_action": action, "delivery": Object{"designations": names, "checks": checks, "delivered": done}, "costs": costs, "outcome": outcome, "exams": exams, "invalid": invalid,
		"remaining_after_settled_usage": budget, "development_runs": runs, "scorings": scorings, "last_activity": last, "ledger": Object{"entries": head.Count, "last_hash": head.Hash, "problems": []any{}}}
	if pair == nil {
		result["practice"] = nil
	}
	if output != nil && program != nil {
		program["harness"], program["rollback"] = filepath.Join(output.(string), "harness"), "restore_original_arguments"
		result["program"] = program
	}
	if isBenchmark {
		result["benchmark"] = buildBenchSummary()
	}
	return result, nil
}

func copyAccepted(state, dir string, report, program Object) (int, error) {
	delivery, _ := report["delivery"].(Object)
	done, _ := delivery["delivered"].(Object)
	if done["folder_matches_hash"] != true || done["manifest_matches_hash"] != true {
		return 0, errors.New("no verified delivery to export")
	}
	version := done["version"].(string)
	src := filepath.Join(state, "harness/versions", version)
	digest, _ := done["hash"].(string)
	if !validMeta(src, version, digest) {
		return 0, errors.New("delivery metadata changed")
	}
	harness := filepath.Join(dir, "harness")
	if err := os.Mkdir(harness, 0700); err != nil {
		return 0, err
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(harness)
		}
	}()
	if err := os.CopyFS(harness, os.DirFS(src)); err != nil {
		return 0, err
	}
	count := 0
	err := filepath.WalkDir(harness, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.Chmod(path, 0700)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return errors.New("unexpected delivery file")
		}
		count++
		return os.Chmod(path, 0600|info.Mode().Perm()&0100)
	})
	if err != nil {
		return 0, err
	}
	if hash, err := identity.Tree(harness); err != nil || hash != digest {
		return 0, errors.New("export differs from accepted version")
	}
	usage, err := deliveryUsage(report, program)
	if err != nil {
		return 0, err
	}
	note := fmt.Sprintf("# Delivery %s\n\n%s\n\nThis export documents delivery only. Refer to the experiment report for evaluation results.\n\nHarness SHA-256: %s\n", version, usage, digest)
	if err = configfile.Create(filepath.Join(dir, "README.md"), []byte(note)); err != nil {
		return 0, err
	}
	ok = true
	return count, nil
}

func Export(state, dest string) (Object, error) {
	var facts reportFacts
	report, err := readResults(state, false, &facts)
	if err != nil {
		return nil, err
	}
	if report["delivery"] == nil || report["delivery"].(Object)["delivered"] == nil {
		return nil, errors.New("no accepted delivery")
	}
	if strings.HasPrefix(dest, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		dest = filepath.Join(home, dest[2:])
	}
	absState, err := filepath.Abs(state)
	if err != nil {
		return nil, err
	}
	absState = filepath.Clean(absState)
	target, err := filepath.Abs(dest)
	if err != nil {
		return nil, err
	}
	target = filepath.Clean(target)
	if target == string(filepath.Separator) || target == absState || strings.HasPrefix(target, absState+string(filepath.Separator)) || strings.HasPrefix(absState, target+string(filepath.Separator)) {
		return nil, errors.New("export overlaps experiment state")
	}
	if _, err = ensure("/", filepath.Clean(strings.TrimPrefix(filepath.Dir(target), "/"))); err != nil {
		return nil, err
	}
	created := false
	if err = os.Mkdir(target, 0700); err == nil {
		created = true
	} else if !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if st, err := os.Lstat(target); err != nil || !st.IsDir() {
		return nil, errors.New("expected a real export directory")
	}
	if contents, err := os.ReadDir(target); err != nil || len(contents) > 0 {
		return nil, errors.New("export requires an empty or new directory")
	}
	cleanup := func() {
		if created {
			os.RemoveAll(target)
			return
		}
		for _, name := range []string{"harness", "README.md", "delivery.json", "evaluation.json", "provenance.json", "changes.patch"} {
			os.RemoveAll(filepath.Join(target, name))
		}
	}
	n, err := copyAccepted(state, target, report, facts.program)
	if err != nil {
		cleanup()
		return nil, err
	}
	paths, err := writeDeliveryPackage(state, target, report, &facts, facts.program)
	if err != nil {
		cleanup()
		return nil, err
	}
	done := report["delivery"].(Object)["delivered"].(Object)
	row := Object{"schema_version": 1, "stage": "export", "ready": true, "issues": []any{}, "next_action": "results", "export": target, "harness": filepath.Join(target, "harness"), "readme": filepath.Join(target, "README.md"), "version": done["version"], "hash": done["hash"], "seq": done["record"], "files": n}
	for _, key := range []string{"delivery", "evaluation", "provenance", "changes"} {
		if path, ok := paths[key]; ok {
			row[key] = path
		}
	}
	return row, nil
}

func (r *Runtime) Publish() (string, error) {
	return PublishState(r.State)
}

// PublishState exports the accepted delivery directory and, once an exam ends,
// writes exam-<seq>.json alongside report.json.
func PublishState(state string) (string, error) {
	var facts reportFacts
	report, err := readResults(state, false, &facts)
	if err != nil {
		return "", err
	}
	return publishAt(state, report, &facts)
}

func publishAt(state string, report Object, facts *reportFacts) (string, error) {
	delivery, _ := report["delivery"].(Object)
	done, _ := delivery["delivered"].(Object)
	if done == nil {
		return "", errors.New("no accepted delivery")
	}
	writeExamReport := func(path string) error {
		exams, _ := report["exams"].([]any)
		if len(exams) == 0 {
			return nil
		}
		last, _ := exams[len(exams)-1].(Object)
		if last == nil || last["results_record"] == nil {
			return nil
		}
		extra := filepath.Join(path, fmt.Sprintf("exam-%v.json", last["results_record"]))
		if _, err := os.Lstat(extra); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return store(extra, facts.build(state, report))
	}
	if path, ok := report["output"].(string); ok {
		return path, writeExamReport(path)
	}
	if done["folder_matches_hash"] != true || done["manifest_matches_hash"] != true {
		return "", errors.New("delivery changed before publication")
	}
	version := done["version"].(string)
	id := report["experiment"].(string)
	parent, err := ensure(filepath.Dir(state), "output")
	if err != nil {
		return "", err
	}
	path := filepath.Join(parent, id[:16])
	if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("preserving existing unverified delivery")
	}
	stage, err := os.MkdirTemp(parent, ".publishing-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	if _, err = copyAccepted(state, stage, report, facts.program); err != nil {
		return "", err
	}
	receipt := Object{"experiment": id, "hash": done["hash"], "version": version}
	if err = store(filepath.Join(stage, "delivery.json"), receipt); err != nil {
		return "", err
	}
	if err = store(filepath.Join(stage, "report.json"), facts.build(state, report)); err != nil {
		return "", err
	}
	if !matches(stage, receipt) {
		return "", errors.New("published copy differs from accepted version")
	}
	if err = os.Rename(stage, path); err != nil {
		return "", err
	}
	return path, writeExamReport(path)
}
