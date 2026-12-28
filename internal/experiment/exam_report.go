package experiment

import (
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"harness-builder/internal/exam"
	"harness-builder/internal/examproto"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

type examRunKey struct{ area, run string }
type examRunRecord struct {
	seq  int
	data Object
}
type examSitting struct {
	seq, endSeq   int
	time, endKind string
	start, end    Object
	runs          []examRunRecord
}
type examHistory struct {
	finished map[examRunKey]examRunRecord
	sittings map[string]*examSitting
	order    []string
}
type examComp struct {
	seconds                           float64
	finished, usage, requests, tokens int
}

func (h *examHistory) observe(e ledger.Record, d Object) (err error) {
	defer examCatch(&err)
	switch e.Kind {
	case "run_finished":
		key := examRunKey{d["area"].(string), d["run"].(string)}
		if h.finished == nil {
			h.finished = map[examRunKey]examRunRecord{}
		}
		if _, exists := h.finished[key]; exists {
			return fmt.Errorf("duplicate exam run %v", key)
		}
		h.finished[key] = examRunRecord{e.Seq, d}
	case "exam_started":
		id := d["exam"].(string)
		if h.sittings == nil {
			h.sittings = map[string]*examSitting{}
		}
		if id == "" || h.sittings[id] != nil || len(h.order) > 0 && h.sittings[h.order[len(h.order)-1]].end == nil {
			return fmt.Errorf("duplicate or overlapping exam %q", id)
		}
		h.order = append(h.order, id)
		h.sittings[id] = &examSitting{seq: e.Seq, time: e.Time, start: d}
	case "exam_run", "exam_finished", "exam_closed":
		s := h.sitting(d)
		if s.end != nil {
			return fmt.Errorf("record after exam end")
		}
		if e.Kind == "exam_run" {
			s.runs = append(s.runs, examRunRecord{e.Seq, d})
		} else {
			s.endKind, s.endSeq, s.end = e.Kind, e.Seq, d
		}
	}
	return nil
}

// Recompute before exposing stored aggregates to either results consumer.
func (h *examHistory) verified() ([]any, error) {
	seen := map[examRunKey]bool{}
	for _, id := range h.order {
		s := h.sittings[id]
		runs := make([]Object, 0, len(s.runs))
		for _, r := range s.runs {
			key := examRunKey{practiceText(r.data, "area"), practiceText(r.data, "run")}
			finished, ok := h.finished[key]
			if !ok || key.area != "exam/"+id || key.run == "" || seen[key] || finished.seq <= s.seq || finished.seq >= r.seq || finished.data["task"] != r.data["task"] || finished.data["version"] != r.data["version"] {
				return nil, fmt.Errorf("invalid exam run receipt for %s", id)
			}
			seen[key] = true
			runs = append(runs, r.data)
		}
		if isBenchmarkExamStart(s.start) {
			if err := verifyBenchmarkSittingEnd(id, s, runs); err != nil {
				return nil, err
			}
			continue
		}
		pending, err := exam.Pending(s.start, runs)
		if err != nil {
			return nil, err
		}
		if s.end == nil {
			continue
		}
		results, err := exam.Results(s.start, runs)
		if err != nil || s.endKind == "exam_finished" && len(pending) > 0 || !sameStudy(results, s.end["results"]) {
			return nil, fmt.Errorf("inconsistent exam results for %s", id)
		}
	}
	if len(seen) != len(h.finished) {
		return nil, fmt.Errorf("unmatched exam run")
	}
	return h.build()
}
func (h *examHistory) sitting(d Object) *examSitting {
	id := d["exam"].(string)
	s := h.sittings[id]
	if s == nil {
		panic(fmt.Errorf("unknown exam %q", id))
	}
	return s
}
func (h *examHistory) build() (out []any, err error) {
	defer examCatch(&err)
	out = []any{}
	if h == nil {
		return out, nil
	}
	for _, id := range h.order {
		out = append(out, h.exam(h.sittings[id]))
	}
	return out, nil
}
func (h *examHistory) exam(s *examSitting) Object {
	start := s.start
	projStart := start
	projRecords := s.runs
	if isBenchmarkExamStart(start) {
		projStart, projRecords = benchmarkProjectedSittingRecords(start, s.runs)
	}
	names, byName, tasks := examObjects(projStart)
	settings := start["settings"].(Object)
	failureScore := examReq(settings, "failure_score")
	repeats := examInt(settings["repeats"])
	aggKind := examAggKind(settings)
	knownAgg := slices.Contains([]string{"mean", "median", "min", "max", "sum"}, aggKind)
	scores, costs, upstream, sent, stats, taskVals := Object{}, Object{}, Object{}, map[string]map[string]int{}, map[string]*examComp{}, map[string][]float64{}
	for _, name := range names {
		costs[name], upstream[name], sent[name] = maps.Clone(examZeroCost), 0, map[string]int{}
		stats[name] = &examComp{}
		if repeats > 0 && len(tasks) > 0 {
			scores[name] = Object{}
		}
	}
	attempts := examGroupRuns(projRecords)
	completed, slotTotal := 0, 0
	for repeat := 1; repeat <= repeats; repeat++ {
		for _, task := range tasks {
			for _, name := range names {
				slotTotal++
				slotRows := []any{}
				for _, item := range attempts[ekey(repeat, task, name)] {
					d := item.data
					area, run := d["area"].(string), d["run"].(string)
					finished, found := h.finished[examRunKey{area, run}]
					usage, seconds, runRecord, usagePresent := Object{}, any(nil), any(nil), false
					if found {
						runRecord = finished.seq
						seconds = finished.data["run_result"].(Object)["seconds"]
						if value := finished.data["usage"]; value != nil {
							usage, usagePresent = value.(Object), true
						}
					}
					errValue := usage["upstream_errors"]
					upstream[name] = upstream[name].(int) + examUpstream(errValue)
					runUsage := Object{}
					for _, k := range counters {
						if value, ok := usage[k]; ok {
							runUsage[k] = value
						}
					}
					slotRows = append(slotRows, Object{"attempt": examReq(d, "attempt"), "outcome": examReq(d, "outcome"), "score": examReq(d, "score"), "run": area + "/runs/" + run, "record": item.seq, "run_record": runRecord, "run_seconds": seconds, "upstream_errors": errValue, "usage": runUsage})
					sec := 0.0
					if seconds != nil {
						sec = examNum(seconds)
					}
					st := stats[name]
					if seconds != nil {
						st.seconds += sec
						st.finished++
					}
					if usagePresent {
						st.usage++
						st.requests += examUsageInt(usage, "requests")
						st.tokens += examUsageInt(usage, "total_tokens")
					}
					cost := costs[name].(Object)
					cost["runs"] = cost["runs"].(int) + 1
					cost["seconds"] = rnd(cost["seconds"].(float64)+sec, 3)
					for _, k := range counters {
						cost[k] = cost[k].(int) + examUsageInt(usage, k)
					}
					if value := usage["request_params"]; value != nil {
						for _, rawGroup := range value.([]any) {
							group := rawGroup.(Object)
							params, requests := examReq(group, "params"), examInt(examReq(group, "requests"))
							key := string(examMust(identity.Canonical(params)))
							sent[name][key] += requests
						}
					}
				}
				var lastOutcome, counts any
				if len(slotRows) > 0 {
					last := slotRows[len(slotRows)-1].(Object)
					lastOutcome = last["outcome"]
					if isBenchmarkExamStart(start) || lastOutcome != "invalid" || len(slotRows) > examInt(settings["invalid_reruns"]) {
						completed++
					}
					if lastOutcome == "scored" {
						counts = last["score"]
					} else if lastOutcome == "no_score" {
						counts = failureScore
					}
					if knownAgg && (lastOutcome == "scored" || lastOutcome == "no_score") {
						key := name + "\x00" + task
						taskVals[key] = append(taskVals[key], examNum(counts))
					}
				}
				byObject := scores[name].(Object)
				list, _ := byObject[task].([]any)
				byObject[task] = append(list, Object{"repeat": repeat, "counts": counts, "attempts": slotRows})
			}
		}
	}
	requestParams := Object{}
	for name, groups := range sent {
		requestParams[name] = examParamList(groups)
	}
	status, results, resultsRecord, changed := "unfinished", any(nil), any(nil), any(nil)
	var resultsObj Object
	if s.end != nil {
		status, resultsRecord = strings.TrimPrefix(s.endKind, "exam_"), s.endSeq
		results, changed = examReq(s.end, "results"), examReq(s.end, "changed_since_start")
		if results != nil {
			resultsObj = results.(Object)
		}
	}
	if isBenchmarkExamStart(start) {
		if spec, _, rErr := ReconstructBenchmarkExamSpec(start); rErr == nil && len(spec.Comparisons) > 0 {
			slotTotal = exam.PlannedSlots(spec)
			settled := map[string]bool{}
			for _, rec := range s.runs {
				bid := fmt.Sprint(rec.data["block_id"])
				arm := fmt.Sprint(rec.data["object"])
				if arm == "<nil>" || arm == "" {
					arm = fmt.Sprint(rec.data["arm"])
				}
				if bid != "<nil>" && bid != "" && arm != "<nil>" && arm != "" {
					settled[bid+"\x00"+arm] = true
				}
			}
			completed = len(settled)
		}
	}
	row := Object{"exam": examReq(start, "exam"), "record": s.seq, "progress": Object{"finished": completed, "total": slotTotal, "attempts": len(s.runs)}, "time": s.time, "status": status, "objects": examReq(start, "objects"), "tasks": examReq(start, "tasks"), "settings": examReq(start, "settings"), "limits": examReq(start, "limits"), "solver_model": examReq(start, "solver_model"), "solver_settings": examReq(start, "solver_settings"), "scores": scores, "results": results, "results_record": resultsRecord, "changed_since_start": changed, "costs": costs, "upstream_errors": upstream, "request_params": requestParams}
	if be, ok := start["backend"].(Object); ok {
		row["backend"] = be
		iso, _ := be["isolation"].(string)
		blind := isVerifiedBlindIsolation(iso) && be["shared_docker"] != true
		row["blind"] = blind
		if !blind {
			if be["shared_docker"] == true {
				row["notice"] = "未隔离（共享高权限 Docker daemon，非盲考） / Not isolated (shared privileged Docker daemon, not a blind exam)"
			} else {
				row["notice"] = "未隔离（同用户测试，非盲考） / Not isolated (same-user test, not a blind exam)"
			}
		}
	}
	if isBenchmarkExamStart(start) {
		row["mode"] = "benchmark"
		row["exam_protocol"] = start["exam_protocol"]
		row["comparisons"] = start["comparisons"]
		row["schedule_digest"] = start["schedule_digest"]
		if s.end != nil && s.end["paired_report"] != nil {
			row["paired_report"] = s.end["paired_report"]
		}
	}
	row["comparison"] = h.comparison(names, byName, tasks, resultsObj, stats, taskVals, aggKind, knownAgg)
	return row
}
func (h *examHistory) comparison(names []string, byName map[string]Object, tasks []string, results Object, stats map[string]*examComp, taskVals map[string][]float64, aggKind string, knownAgg bool) Object {
	preferred := []string{"delivered", "baseline", "delivered-without-model"}
	ordered := slices.DeleteFunc(slices.Clone(preferred), func(name string) bool { _, ok := byName[name]; return !ok })
	ordered = append(ordered, slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(preferred, name) })...)
	baselineName := any(nil)
	if _, ok := byName["baseline"]; ok {
		baselineName = "baseline"
	} else {
		others := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return name == "delivered" || name == "delivered-without-model" })
		if len(others) == 1 {
			baselineName = others[0]
		}
	}
	rows, missing := []any{}, []bool{}
	for _, name := range ordered {
		obj := byName[name]
		taskScores := Object{}
		for _, task := range tasks {
			vals := taskVals[name+"\x00"+task]
			taskScores[task] = nil
			if knownAgg && len(vals) > 0 {
				taskScores[task] = examAggregate(aggKind, vals)
			}
		}
		var agg any
		hasMissing := false
		if res, ok := results[name].(Object); ok {
			agg = res["aggregate"]
			without, _ := studyResultList(res["without_valid_run"])
			hasMissing = studyResultTruthy(res["no_score"]) || len(without) > 0
		}
		st := stats[name]
		secondsValue := map[bool]any{true: rnd(st.seconds, 3), false: nil}[st.finished > 0]
		requestsValue, tokensValue := map[bool]any{true: st.requests, false: nil}[st.usage > 0], map[bool]any{true: st.tokens, false: nil}[st.usage > 0]
		modelValue := examModel(obj)
		rows = append(rows, Object{"object": name, "version": obj["version"], "model": modelValue, "aggregate": agg, "delta": nil, "delta_approx": false, "delta_text": "—", "tasks": taskScores, "seconds": secondsValue, "finished_runs": st.finished, "requests": requestsValue, "total_tokens": tokensValue, "usage_runs": st.usage})
		missing = append(missing, hasMissing)
	}
	baseRow := slices.IndexFunc(rows, func(raw any) bool { return raw.(Object)["object"] == baselineName })
	baseAgg, baseMissing := any(nil), false
	if results != nil && baseRow >= 0 {
		baseAgg, baseMissing = rows[baseRow].(Object)["aggregate"], missing[baseRow]
	}
	for i, raw := range rows {
		row := raw.(Object)
		if results == nil || baselineName == nil || row["object"] == baselineName || row["aggregate"] == nil || baseAgg == nil {
			continue
		}
		delta := rnd(examNum(row["aggregate"])-examNum(baseAgg), 6)
		approx := missing[i] || baseMissing
		row["delta"], row["delta_approx"], row["delta_text"] = delta, approx, examDeltaText(delta, approx)
	}
	return Object{"baseline": baselineName, "rows": rows}
}
func examCatch(err *error) {
	if e := recover(); e != nil {
		*err = fmt.Errorf("%v", e)
	}
}
func examMust[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}
func examReq(m Object, key string) any     { return examMust(studyResultGet(m, key, "field")) }
func examText(m Object, key string) string { return examMust(studyResultStringField(m, key, key)) }
func examNum(value any) float64            { return examMust(studyResultNumber(value)) }
func examInt(value any) int                { return examMust(studyStatusInt(value)) }
func examAggKind(settings Object) string {
	value, _ := settings["aggregate"].(string)
	_, ok := settings["aggregate"]
	return map[bool]string{true: value, false: "mean"}[ok]
}
func examModel(o Object) any { v, ok := o["model"]; return map[bool]any{true: v, false: true}[ok] }
func examObjects(start Object) ([]string, map[string]Object, []string) {
	rawObjects, rawTasks := examReq(start, "objects").([]any), examReq(start, "tasks").([]any)
	names, byName, tasks := make([]string, len(rawObjects)), map[string]Object{}, make([]string, len(rawTasks))
	for i, raw := range rawObjects {
		obj := raw.(Object)
		name := obj["name"].(string)
		names[i], byName[name] = name, obj
	}
	for i, raw := range rawTasks {
		tasks[i] = raw.(string)
	}
	return names, byName, tasks
}
func ekey(r int, t, o string) string { return fmt.Sprintf("%d\x00%s\x00%s", r, t, o) }
func examGroupRuns(runs []examRunRecord) map[string][]examRunRecord {
	out := map[string][]examRunRecord{}
	for _, item := range runs {
		d := item.data
		key := ekey(examInt(examReq(d, "repeat")), examText(d, "task"), examText(d, "object"))
		out[key] = append(out[key], item)
	}
	return out
}

var examZeroCost = Object{"seconds": float64(0), "runs": 0, "requests": 0, "input_tokens": 0, "output_tokens": 0, "cache_read_tokens": 0, "cache_write_tokens": 0, "total_tokens": 0}

func examUsageInt(m Object, key string) int {
	if value := m[key]; value != nil {
		return examInt(value)
	}
	return 0
}
func examParamList(groups map[string]int) []any {
	keys := slices.SortedFunc(maps.Keys(groups), func(a, b string) int { return examCmp(groups[a], groups[b], strings.Compare(a, b)) })
	list := []any{}
	for _, key := range keys {
		list = append(list, Object{"params": examMust(identity.Decode([]byte(key))), "requests": groups[key]})
	}
	return list
}
func examCmp(x, y, tie int) int { return map[bool]int{true: tie, false: y - x}[x == y] }
func examUpstream(value any) int {
	if n, ok := value.(json.Number); ok && strings.ContainsAny(string(n), ".eE") {
		return 0
	}
	switch value.(type) {
	case json.Number, int, int64:
		n, err := studyStatusInt(value)
		if err == nil {
			return n
		}
	}
	return 0
}
func rnd(x float64, p int) float64       { s := math.Pow10(p); return math.RoundToEven(x*s)/s + 0 }
func examFloatText(value float64) string { return string(examMust(identity.Canonical(value))) }
func examStar(a bool, t string) string   { return map[bool]string{true: t + "*", false: t}[a] }
func examDeltaText(delta float64, approx bool) string {
	return examStar(approx, map[bool]string{true: "0", false: map[bool]string{true: "+", false: ""}[delta > 0] + examFloatText(delta)}[delta == 0])
}
func examAggregate(kind string, vals []float64) float64 {
	switch kind {
	case "mean":
		return exam.Sum(vals) / float64(len(vals))
	case "sum":
		return exam.Sum(vals)
	case "min":
		return slices.Min(vals)
	case "max":
		return slices.Max(vals)
	case "median":
		slices.Sort(vals)
		mid := len(vals) / 2
		if len(vals)%2 == 1 {
			return vals[mid]
		}
		return (vals[mid-1] + vals[mid]) / 2
	}
	return 0
}

func isVerifiedBlindIsolation(isolation string) bool {
	return isolation == examproto.DomainSeparateUID || isolation == examproto.DomainRemote
}

func isBenchmarkExamStart(start Object) bool {
	return start != nil && (start["mode"] == "benchmark" || start["exam_protocol"] == examproto.ExamProtocolBenchmarkV1)
}

func benchmarkScheduledArmFilter(start Object) (map[string]int, map[string]string) {
	counts := map[string]int{}
	firstComp := map[string]string{}
	rawComps, _ := start["comparisons"].([]any)
	for _, rc := range rawComps {
		co, _ := rc.(Object)
		cid, _ := co["id"].(string)
		rawArms, _ := co["arms"].([]any)
		for _, ra := range rawArms {
			arm, _ := ra.(string)
			if arm == "" {
				continue
			}
			counts[arm]++
			if firstComp[arm] == "" {
				firstComp[arm] = cid
			}
		}
	}
	return counts, firstComp
}

// benchmarkProjectedStart builds a duplicate-free legacy projection of start
// and runs for exam.Results (omitting unscheduled anchor baseline and limiting
// shared cross-pair baseline to its primary comparison group).
func benchmarkProjectedStart(start Object, runs []Object) (Object, []Object) {
	counts, firstComp := benchmarkScheduledArmFilter(start)
	rawObjs, _ := start["objects"].([]any)
	projObjs := make([]any, 0, len(rawObjs))
	for _, item := range rawObjs {
		obj, _ := item.(Object)
		name, _ := obj["name"].(string)
		if counts[name] > 0 {
			projObjs = append(projObjs, obj)
		}
	}
	projStart := maps.Clone(start)
	projStart["objects"] = projObjs

	projRuns := make([]Object, 0, len(runs))
	for _, r := range runs {
		obj := practiceText(r, "object")
		if counts[obj] == 0 {
			continue
		}
		if counts[obj] > 1 && r["comparison"] != nil && practiceText(r, "comparison") != firstComp[obj] {
			continue
		}
		projRuns = append(projRuns, r)
	}
	return projStart, projRuns
}

func benchmarkProjectedSittingRecords(start Object, records []examRunRecord) (Object, []examRunRecord) {
	counts, firstComp := benchmarkScheduledArmFilter(start)
	rawObjs, _ := start["objects"].([]any)
	projObjs := make([]any, 0, len(rawObjs))
	for _, item := range rawObjs {
		obj, _ := item.(Object)
		name, _ := obj["name"].(string)
		if counts[name] > 0 {
			projObjs = append(projObjs, obj)
		}
	}
	projStart := maps.Clone(start)
	projStart["objects"] = projObjs

	projRecs := make([]examRunRecord, 0, len(records))
	for _, rec := range records {
		obj := practiceText(rec.data, "object")
		if counts[obj] == 0 {
			continue
		}
		if counts[obj] > 1 && rec.data["comparison"] != nil && practiceText(rec.data, "comparison") != firstComp[obj] {
			continue
		}
		projRecs = append(projRecs, rec)
	}
	return projStart, projRecs
}

// ReconstructBenchmarkExamSpec rebuilds the exam.Spec and validated schedule
// blocks strictly from a benchmark start payload.
func ReconstructBenchmarkExamSpec(start Object) (exam.Spec, []exam.Block, error) {
	evalID, _ := start["evaluation_id"].(string)
	protoObj, _ := start["protocol"].(Object)
	settingsObj, _ := start["settings"].(Object)
	if protoObj == nil || settingsObj == nil {
		return exam.Spec{}, nil, fmt.Errorf("missing benchmark exam protocol or settings")
	}
	seed, _ := int64Of(protoObj["seed"])
	maxSkew, _ := int64Of(protoObj["max_start_skew_ms"])
	stopSkew, _ := int64Of(protoObj["stop_skew_ms"])
	dir, _ := start["score_direction"].(string)
	if dir == "" {
		dir = "higher"
	}
	var passAtPtr *float64
	if settingsObj["pass_at"] != nil {
		if pv, err := studyResultNumber(settingsObj["pass_at"]); err == nil {
			passAtPtr = &pv
		}
	}
	failScore, _ := studyResultNumber(settingsObj["failure_score"])
	rb, _ := protoObj["round_barrier"].(bool)
	ep := exam.Protocol{
		Schedule:               practiceText(protoObj, "schedule"),
		Seed:                   seed,
		Repeats:                intOf(protoObj["repeats"]),
		ParallelRuns:           intOf(protoObj["parallel_runs"]),
		MaxStartSkewMS:         maxSkew,
		StopSkewMS:             stopSkew,
		MaxSkewBreachesPerPool: intOf(protoObj["max_skew_breaches_per_pool"]),
		RoundBarrier:           rb,
		InvalidReruns:          intOf(protoObj["invalid_reruns"]),
		Metric:                 practiceText(protoObj, "metric"),
		Direction:              dir,
		PassAt:                 passAtPtr,
		Failure:                failScore,
	}

	rawTasks, _ := start["tasks"].([]any)
	tasks := make([]string, 0, len(rawTasks))
	for _, item := range rawTasks {
		s, ok := item.(string)
		if !ok || s == "" {
			return exam.Spec{}, nil, fmt.Errorf("invalid benchmark exam task")
		}
		tasks = append(tasks, s)
	}
	rawComps, _ := start["comparisons"].([]any)
	comps := make([]exam.ComparisonSpec, 0, len(rawComps))
	for _, rc := range rawComps {
		co, _ := rc.(Object)
		rawArms, _ := co["arms"].([]any)
		arms := make([]string, 0, len(rawArms))
		for _, ra := range rawArms {
			s, _ := ra.(string)
			arms = append(arms, s)
		}
		comps = append(comps, exam.ComparisonSpec{
			ID:   practiceText(co, "id"),
			Pool: practiceText(co, "pool"),
			Arms: arms,
		})
	}
	spec := exam.Spec{
		EvaluationID: evalID,
		Protocol:     ep,
		Comparisons:  comps,
		Tasks:        tasks,
	}
	if len(comps) == 0 {
		return spec, nil, nil
	}
	schedRaw, err := json.Marshal(start["schedule"])
	if err != nil {
		return exam.Spec{}, nil, err
	}
	blocks, err := exam.ImportSchedule(spec, schedRaw, "json")
	if err != nil {
		return exam.Spec{}, nil, err
	}
	gotDigest, err := exam.ScheduleDigest(blocks)
	if err != nil || gotDigest != practiceText(start, "schedule_digest") {
		return exam.Spec{}, nil, fmt.Errorf("benchmark exam schedule digest mismatch")
	}
	return spec, blocks, nil
}

// VerifyAndSummarizeBenchmarkExam independently recomputes both the duplicate-free
// legacy exam.Results projection and the Section E3 paired exam.Report strictly
// from verified exam_run rows.
func VerifyAndSummarizeBenchmarkExam(start Object, runs []Object, protocolFailed bool, failReasons []string) (Object, Object, int, int, error) {
	spec, blocks, err := ReconstructBenchmarkExamSpec(start)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	if len(spec.Comparisons) == 0 {
		return Object{}, Object{}, 0, 0, nil
	}
	seenSlot := map[string]bool{}
	obs := make([]exam.Observation, 0, len(runs))
	settled := 0
	for _, r := range runs {
		o := rowToObservation(r, 0)
		if o.Arm == "" {
			o.Arm = practiceText(r, "object")
		}
		if o.Attempt == 1 {
			seenSlot[o.BlockID+"\x00"+o.Arm] = true
			if o.ExecutionStatus != "not_started" {
				settled++
			}
		}
		obs = append(obs, o)
	}
	for _, b := range blocks {
		for _, arm := range b.OrderedArms {
			if seenSlot[b.ID+"\x00"+arm] {
				continue
			}
			obs = append(obs, exam.Observation{
				BlockID:         b.ID,
				Comparison:      b.Comparison,
				Task:            b.Task,
				Repeat:          b.Repeat,
				Arm:             arm,
				Attempt:         1,
				ExecutionStatus: "not_started",
				InfraOK:         true,
			})
		}
	}
	rep, err := exam.SummarizeRun(spec, blocks, obs, exam.RunStatus{
		ProtocolFailed: protocolFailed,
		Reasons:        failReasons,
	})
	if err != nil {
		return nil, nil, 0, 0, err
	}
	repJSON, err := json.Marshal(rep)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	repDecoded, err := identity.Decode(repJSON)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	repCanon, err := identity.Canonical(repDecoded)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	repNorm, err := identity.Decode(repCanon)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	pairedReport, _ := repNorm.(Object)

	projStart, projRuns := benchmarkProjectedStart(start, runs)
	rawLegacy, err := exam.Results(projStart, projRuns)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	legCanon, err := identity.Canonical(rawLegacy)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	legNorm, err := identity.Decode(legCanon)
	if err != nil {
		return nil, nil, 0, 0, err
	}
	legacyResults, _ := legNorm.(Object)
	return legacyResults, pairedReport, settled, exam.PlannedSlots(spec), nil
}

func verifyBenchmarkSittingEnd(id string, s *examSitting, runs []Object) error {
	spec, _, err := ReconstructBenchmarkExamSpec(s.start)
	if err != nil {
		return err
	}
	if s.end == nil || len(spec.Comparisons) == 0 {
		return nil
	}
	protoFailed, _ := s.end["protocol_failed"].(bool)
	var failReasons []string
	if rawReasons, ok := s.end["protocol_reasons"].([]any); ok {
		for _, item := range rawReasons {
			if str, ok := item.(string); ok {
				failReasons = append(failReasons, str)
			}
		}
	}
	legacyResults, pairedReport, settled, planned, err := VerifyAndSummarizeBenchmarkExam(s.start, runs, protoFailed, failReasons)
	if err != nil {
		return err
	}
	if s.endKind == "exam_finished" && settled != planned {
		return fmt.Errorf("inconsistent exam results for %s: settled %d of %d slots", id, settled, planned)
	}
	if !sameStudy(legacyResults, s.end["results"]) || !sameStudy(pairedReport, s.end["paired_report"]) {
		return fmt.Errorf("inconsistent exam results for %s", id)
	}
	return nil
}
