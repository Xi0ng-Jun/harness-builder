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
	names, byName, tasks := examObjects(start)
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
	attempts := examGroupRuns(s.runs)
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
					if lastOutcome != "invalid" || len(slotRows) > examInt(settings["invalid_reruns"]) {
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
	row := Object{"exam": examReq(start, "exam"), "record": s.seq, "progress": Object{"finished": completed, "total": slotTotal, "attempts": len(s.runs)}, "time": s.time, "status": status, "objects": examReq(start, "objects"), "tasks": examReq(start, "tasks"), "settings": examReq(start, "settings"), "limits": examReq(start, "limits"), "solver_model": examReq(start, "solver_model"), "solver_settings": examReq(start, "solver_settings"), "scores": scores, "results": results, "results_record": resultsRecord, "changed_since_start": changed, "costs": costs, "upstream_errors": upstream, "request_params": requestParams}
	if be, ok := start["backend"].(Object); ok {
		row["backend"] = be
		// A same-user test sitting is never a blind exam; say so wherever the
		// exam row is shown, exported or published.
		row["blind"] = be["isolation"] != examproto.DomainSameUserTest
		if be["isolation"] == examproto.DomainSameUserTest {
			row["notice"] = "未隔离（同用户测试，非盲考） / Not isolated (same-user test, not a blind exam)"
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
