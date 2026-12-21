package experiment

import (
	"encoding/json"
	"testing"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

const examTestTime = "2026-01-01T00:00:00+00:00"

func examObserve(t *testing.T, h *examHistory, seq int, kind string, data Object) error {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	value, err := identity.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := value.(Object)
	if !ok {
		t.Fatalf("decoded %T", value)
	}
	rec := ledger.Record{Event: ledger.Event{Seq: seq, Time: examTestTime, Kind: kind}}
	return h.observe(rec, d)
}

func examMustObserve(t *testing.T, h *examHistory, seq int, kind string, data Object) {
	t.Helper()
	if err := examObserve(t, h, seq, kind, data); err != nil {
		t.Fatal(err)
	}
}

func examTestStart(exam string, objects []any, tasks []any, repeats any, failure any, invalid any) Object {
	return Object{
		"exam": exam, "objects": objects, "tasks": tasks,
		"settings": Object{"repeats": repeats, "aggregate": "mean",
			"failure_score": failure, "invalid_reruns": invalid},
		"limits": Object{"run_seconds": 60}, "solver_model": "m",
		"solver_settings": Object{"thinking": "high"},
	}
}

func examTestRunFinished(area, run string, seconds any, usage any) Object {
	return Object{"area": area, "run": run,
		"run_result": Object{"seconds": seconds}, "usage": usage}
}

func examTestRun(exam string, repeat, attempt int, task, object, run, outcome string, score any, area string) Object {
	return Object{"exam": exam, "repeat": repeat, "attempt": attempt, "task": task,
		"object": object, "area": area, "run": run, "outcome": outcome, "score": score}
}

func examTestBaseObjects() []any {
	return []any{
		Object{"name": "baseline", "version": "v0", "hash": "h0"},
		Object{"name": "delivered", "version": "v1", "hash": "h1"},
		Object{"name": "delivered-without-model", "version": "v1", "hash": "h1", "model": false},
		Object{"name": "extra", "version": "v2", "hash": "h2"},
	}
}

func TestExamHistoryEmptyUnrelatedAndErrors(t *testing.T) {
	var h examHistory
	for seq, event := range []struct {
		kind string
		data Object
	}{
		{"scenario", Object{"path": "/p"}},
		{"exam_refused", Object{"reason": "no delivery"}},
		{"dev_session_finished", Object{"seconds": 1}},
		{"exam_continued", Object{"exam": "x0001"}},
	} {
		examMustObserve(t, &h, seq, event.kind, event.data)
	}
	got, err := h.build()
	if err != nil {
		t.Fatal(err)
	}
	if got == nil || len(got) != 0 {
		t.Fatalf("empty exams: %#v", got)
	}

	var bad examHistory
	err = examObserve(t, &bad, 0, "exam_run", Object{"exam": "x0001", "repeat": 1,
		"task": "t1", "object": "delivered", "area": "exam/x0001", "run": "r1",
		"attempt": 1, "outcome": "scored", "score": 1.0})
	if err == nil {
		t.Fatal("exam_run without start should fail")
	}
	examMustObserve(t, &bad, 1, "exam_started", Object{"exam": "x0001"})
	if _, err = bad.build(); err == nil {
		t.Fatal("malformed exam_started should fail build")
	}
}

func TestExamHistoryUnfinished(t *testing.T) {
	var h examHistory
	objects := []any{
		Object{"name": "baseline", "version": "v0", "hash": "h0"},
		Object{"name": "delivered", "version": "v1", "hash": "h1"},
	}
	start := examTestStart("x0001", objects, []any{"t1", "t2"}, 2,
		json.Number("0.0"), 1)
	examMustObserve(t, &h, 0, "exam_started", start)
	got, err := h.build()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("exams: %#v", got)
	}
	x := got[0].(Object)
	if x["exam"] != "x0001" || x["status"] != "unfinished" || x["record"] != 0 {
		t.Fatalf("exam summary: %#v", x)
	}
	sameJSON(t, x["progress"], Object{"finished": 0, "total": 8, "attempts": 0})
	if x["results"] != nil || x["results_record"] != nil || x["changed_since_start"] != nil {
		t.Fatalf("unfinished end fields: %#v", x)
	}
	scores := x["scores"].(Object)
	for _, name := range []string{"baseline", "delivered"} {
		byTask, ok := scores[name].(Object)
		if !ok || len(byTask) != 2 {
			t.Fatalf("scores for %s: %#v", name, scores[name])
		}
		for _, task := range []string{"t1", "t2"} {
			repeats := byTask[task].([]any)
			if len(repeats) != 2 {
				t.Fatalf("%s/%s repeats: %#v", name, task, repeats)
			}
			for i, raw := range repeats {
				rep := raw.(Object)
				if rep["repeat"] != i+1 || rep["counts"] != nil {
					t.Fatalf("%s/%s repeat: %#v", name, task, rep)
				}
				if attempts, ok := rep["attempts"].([]any); !ok || len(attempts) != 0 {
					t.Fatalf("%s/%s attempts: %#v", name, task, rep)
				}
			}
		}
	}
	costs := x["costs"].(Object)
	for _, name := range []string{"baseline", "delivered"} {
		cost := costs[name].(Object)
		if cost["runs"] != 0 || cost["seconds"] != float64(0) {
			t.Fatalf("cost for %s: %#v", name, cost)
		}
		for _, k := range counters {
			if cost[k] != 0 {
				t.Fatalf("cost %s/%s: %#v", name, k, cost)
			}
		}
	}
	sameJSON(t, x["upstream_errors"], Object{"baseline": 0, "delivered": 0})
	rp := x["request_params"].(Object)
	if list, ok := rp["delivered"].([]any); !ok || len(list) != 0 {
		t.Fatalf("request_params: %#v", rp)
	}
	comp := x["comparison"].(Object)
	if comp["baseline"] != "baseline" {
		t.Fatalf("baseline: %#v", comp)
	}
	rows := comp["rows"].([]any)
	if len(rows) != 2 || rows[0].(Object)["object"] != "delivered" || rows[1].(Object)["object"] != "baseline" {
		t.Fatalf("rows order: %#v", rows)
	}
	delivered := rows[0].(Object)
	sameJSON(t, delivered["tasks"], Object{"t1": nil, "t2": nil})
	if delivered["aggregate"] != nil || delivered["delta"] != nil || delivered["delta_text"] != "—" ||
		delivered["seconds"] != nil || delivered["requests"] != nil || delivered["total_tokens"] != nil ||
		delivered["finished_runs"] != 0 || delivered["usage_runs"] != 0 {
		t.Fatalf("unfinished row: %#v", delivered)
	}
}

func TestExamHistoryFinishedCostsComparisonAndRequestParams(t *testing.T) {
	var h examHistory
	objects := examTestBaseObjects()
	start := examTestStart("x0001", objects, []any{"t1", "t2"}, 1,
		json.Number("0.0"), 1)
	examMustObserve(t, &h, 0, "exam_started", start)
	area := "exam/x0001"
	examMustObserve(t, &h, 1, "run_finished", examTestRunFinished(area, "r1", json.Number("10.0"), nil))
	examMustObserve(t, &h, 2, "run_finished", examTestRunFinished(area, "r2", json.Number("5.0"), nil))
	examMustObserve(t, &h, 3, "run_finished", examTestRunFinished(area, "r3", json.Number("4.0"), Object{
		"requests": json.Number("2"), "total_tokens": json.Number("100"),
		"upstream_errors": json.Number("1"),
		"request_params":  []any{Object{"params": Object{"model": "m", "max_tokens": 16}, "requests": json.Number("2")}}}))
	examMustObserve(t, &h, 4, "run_finished", examTestRunFinished(area, "r4", json.Number("1.0"), Object{
		"requests": json.Number("0"), "total_tokens": json.Number("0"), "input_tokens": json.Number("2"),
		"upstream_errors": json.Number("0"),
		"request_params": []any{
			Object{"params": Object{"b": 3}, "requests": json.Number("3")},
			Object{"params": Object{"a": 2}, "requests": json.Number("3")}}}))
	examMustObserve(t, &h, 5, "run_finished", examTestRunFinished(area, "r5", json.Number("2.0"), Object{
		"requests": json.Number("0"), "total_tokens": json.Number("0")}))
	examMustObserve(t, &h, 6, "exam_run", examTestRun("x0001", 1, 1, "t1", "baseline", "r1", "scored", json.Number("0.5"), area))
	examMustObserve(t, &h, 7, "exam_run", examTestRun("x0001", 1, 1, "t2", "baseline", "r2", "scored", json.Number("0.5"), area))
	examMustObserve(t, &h, 8, "exam_run", examTestRun("x0001", 1, 1, "t1", "delivered", "r3", "scored", json.Number("1.0"), area))
	examMustObserve(t, &h, 9, "exam_run", examTestRun("x0001", 1, 1, "t2", "delivered", "r4", "no_score", nil, area))
	examMustObserve(t, &h, 10, "exam_run", examTestRun("x0001", 1, 1, "t1", "delivered-without-model", "r5", "scored", json.Number("0.5"), area))
	examMustObserve(t, &h, 11, "exam_run", examTestRun("x0001", 1, 1, "t2", "delivered-without-model", "r6", "scored", json.Number("0.5"), area))
	examMustObserve(t, &h, 12, "exam_run", examTestRun("x0001", 1, 1, "t1", "extra", "r7", "invalid", nil, area))
	examMustObserve(t, &h, 13, "exam_run", examTestRun("x0001", 1, 2, "t1", "extra", "r8", "scored", json.Number("0.25"), area))
	examMustObserve(t, &h, 14, "exam_run", examTestRun("x0001", 1, 1, "t2", "extra", "r9", "scored", json.Number("0.25"), area))
	results := Object{
		"baseline":                Object{"aggregate": json.Number("0.5"), "counted": 2, "no_score": 0, "without_valid_run": []any{}},
		"delivered":               Object{"aggregate": json.Number("0.5"), "counted": 2, "no_score": 1, "without_valid_run": []any{}},
		"delivered-without-model": Object{"aggregate": json.Number("0.5"), "counted": 2, "no_score": 0, "without_valid_run": []any{}},
		"extra":                   Object{"aggregate": json.Number("0.25"), "counted": 2, "no_score": 0, "without_valid_run": []any{}},
	}
	changed := []any{"delivered"}
	examMustObserve(t, &h, 15, "exam_finished", Object{"exam": "x0001", "results": results, "changed_since_start": changed})
	got, err := h.build()
	if err != nil {
		t.Fatal(err)
	}
	x := got[0].(Object)
	if x["status"] != "finished" || x["results_record"] != 15 || x["time"] != examTestTime {
		t.Fatalf("finished summary: %#v", x)
	}
	sameJSON(t, x["results"], results)
	sameJSON(t, x["changed_since_start"], changed)
	sameJSON(t, x["progress"], Object{"finished": 8, "total": 8, "attempts": 9})
	costs := x["costs"].(Object)
	baselineCost := costs["baseline"].(Object)
	if baselineCost["runs"] != 2 || baselineCost["seconds"] != 15.0 || baselineCost["requests"] != 0 ||
		baselineCost["total_tokens"] != 0 {
		t.Fatalf("baseline cost: %#v", baselineCost)
	}
	deliveredCost := costs["delivered"].(Object)
	if deliveredCost["runs"] != 2 || deliveredCost["seconds"] != 5.0 || deliveredCost["requests"] != 2 ||
		deliveredCost["total_tokens"] != 100 || deliveredCost["input_tokens"] != 2 {
		t.Fatalf("delivered cost: %#v", deliveredCost)
	}
	withoutCost := costs["delivered-without-model"].(Object)
	if withoutCost["runs"] != 2 || withoutCost["seconds"] != 2.0 || withoutCost["requests"] != 0 ||
		withoutCost["usage_runs"] != nil {
		t.Fatalf("without-model cost: %#v", withoutCost)
	}
	extraCost := costs["extra"].(Object)
	if extraCost["runs"] != 3 || extraCost["seconds"] != 0.0 {
		t.Fatalf("extra cost: %#v", extraCost)
	}
	sameJSON(t, x["upstream_errors"], Object{
		"baseline": 0, "delivered": 1, "delivered-without-model": 0, "extra": 0})
	scores := x["scores"].(Object)
	deliveredScores := scores["delivered"].(Object)
	t1 := deliveredScores["t1"].([]any)[0].(Object)
	if t1["counts"] != json.Number("1.0") {
		t.Fatalf("t1 counts: %#v", t1)
	}
	t1Attempt := t1["attempts"].([]any)[0].(Object)
	sameJSON(t, t1Attempt, Object{
		"attempt": json.Number("1"), "outcome": "scored", "score": json.Number("1.0"),
		"run": "exam/x0001/runs/r3", "record": 8, "run_record": 3,
		"run_seconds": json.Number("4.0"), "upstream_errors": json.Number("1"),
		"usage": Object{"requests": json.Number("2"), "total_tokens": json.Number("100")},
	})
	t2 := deliveredScores["t2"].([]any)[0].(Object)
	if t2["counts"] != json.Number("0.0") {
		t.Fatalf("t2 counts: %#v", t2)
	}
	t2Attempt := t2["attempts"].([]any)[0].(Object)
	sameJSON(t, t2Attempt, Object{
		"attempt": json.Number("1"), "outcome": "no_score", "score": nil,
		"run": "exam/x0001/runs/r4", "record": 9, "run_record": 4,
		"run_seconds": json.Number("1.0"), "upstream_errors": json.Number("0"),
		"usage": Object{"requests": json.Number("0"), "input_tokens": json.Number("2"), "total_tokens": json.Number("0")},
	})
	extraScores := scores["extra"].(Object)
	extraT1 := extraScores["t1"].([]any)[0].(Object)
	extraAttempts := extraT1["attempts"].([]any)
	if len(extraAttempts) != 2 || extraAttempts[0].(Object)["outcome"] != "invalid" ||
		extraAttempts[1].(Object)["record"] != 13 {
		t.Fatalf("extra t1 attempts: %#v", extraAttempts)
	}
	withoutScores := scores["delivered-without-model"].(Object)
	withoutT2 := withoutScores["t2"].([]any)[0].(Object)["attempts"].([]any)[0].(Object)
	if withoutT2["run_record"] != nil || withoutT2["run_seconds"] != nil ||
		withoutT2["upstream_errors"] != nil {
		t.Fatalf("missing run_finished row: %#v", withoutT2)
	}
	sameJSON(t, withoutT2["usage"], Object{})

	requestParams := x["request_params"].(Object)
	sameJSON(t, requestParams["delivered"], []any{
		Object{"params": Object{"a": 2}, "requests": 3},
		Object{"params": Object{"b": 3}, "requests": 3},
		Object{"params": Object{"max_tokens": 16, "model": "m"}, "requests": 2},
	})
	sameJSON(t, requestParams["baseline"], []any{})

	comp := x["comparison"].(Object)
	if comp["baseline"] != "baseline" {
		t.Fatalf("baseline: %#v", comp)
	}
	rows := comp["rows"].([]any)
	order := []string{"delivered", "baseline", "delivered-without-model", "extra"}
	if len(rows) != len(order) {
		t.Fatalf("rows: %#v", rows)
	}
	for i, raw := range rows {
		row := raw.(Object)
		if row["object"] != order[i] {
			t.Fatalf("row %d: %#v", i, row)
		}
	}
	byName := map[string]Object{}
	for _, raw := range rows {
		row := raw.(Object)
		byName[row["object"].(string)] = row
	}
	delivered := byName["delivered"]
	if delivered["version"] != "v1" || delivered["model"] != true ||
		delivered["aggregate"] != json.Number("0.5") ||
		delivered["delta"] != 0.0 || delivered["delta_approx"] != true || delivered["delta_text"] != "0*" ||
		delivered["seconds"] != 5.0 || delivered["finished_runs"] != 2 ||
		delivered["requests"] != 2 || delivered["total_tokens"] != 100 || delivered["usage_runs"] != 2 {
		t.Fatalf("delivered row: %#v", delivered)
	}
	sameJSON(t, delivered["tasks"], Object{"t1": 1.0, "t2": 0.0})
	base := byName["baseline"]
	if base["aggregate"] != json.Number("0.5") || base["delta"] != nil || base["delta_text"] != "—" ||
		base["seconds"] != 15.0 || base["finished_runs"] != 2 ||
		base["requests"] != nil || base["total_tokens"] != nil || base["usage_runs"] != 0 {
		t.Fatalf("baseline row: %#v", base)
	}
	sameJSON(t, base["tasks"], Object{"t1": 0.5, "t2": 0.5})
	without := byName["delivered-without-model"]
	if without["model"] != false || without["delta"] != 0.0 || without["delta_approx"] != false ||
		without["delta_text"] != "0" || without["seconds"] != 2.0 || without["finished_runs"] != 1 ||
		without["requests"] != 0 || without["total_tokens"] != 0 || without["usage_runs"] != 1 {
		t.Fatalf("without-model row: %#v", without)
	}
	extra := byName["extra"]
	if extra["version"] != "v2" || extra["delta"] != -0.25 || extra["delta_text"] != "-0.25" ||
		extra["delta_approx"] != false || extra["seconds"] != nil || extra["finished_runs"] != 0 ||
		extra["requests"] != nil || extra["usage_runs"] != 0 {
		t.Fatalf("extra row: %#v", extra)
	}
	sameJSON(t, extra["tasks"], Object{"t1": 0.25, "t2": 0.25})
}

func TestExamHistoryClosedMissingScoresAndOrdering(t *testing.T) {
	var h examHistory
	objects := []any{
		Object{"name": "baseline", "version": "v0", "hash": "h0"},
		Object{"name": "delivered", "version": "v1", "hash": "h1"},
	}
	start := examTestStart("x0001", objects, []any{"t1"}, 1,
		json.Number("-1.0"), 1)
	examMustObserve(t, &h, 0, "exam_started", start)
	area := "exam/x0001"
	examMustObserve(t, &h, 1, "exam_run", examTestRun("x0001", 1, 1, "t1", "delivered", "r1", "invalid", nil, area))
	examMustObserve(t, &h, 2, "exam_run", examTestRun("x0001", 1, 2, "t1", "delivered", "r2", "invalid", nil, area))
	results := Object{
		"delivered": Object{"aggregate": nil, "counted": 0, "no_score": 0,
			"without_valid_run": []any{Object{"task": "t1", "repeat": 1}}},
		"baseline": Object{"aggregate": json.Number("0.5"), "counted": 1, "no_score": 0, "without_valid_run": []any{}},
	}
	changed := []any{"baseline"}
	examMustObserve(t, &h, 3, "exam_closed", Object{"exam": "x0001", "results": results, "changed_since_start": changed})
	got, err := h.build()
	if err != nil {
		t.Fatal(err)
	}
	x := got[0].(Object)
	if x["status"] != "closed" || x["results_record"] != 3 {
		t.Fatalf("closed summary: %#v", x)
	}
	sameJSON(t, x["progress"], Object{"finished": 1, "total": 2, "attempts": 2})
	sameJSON(t, x["changed_since_start"], changed)
	sameJSON(t, x["results"], results)
	scores := x["scores"].(Object)
	slot := scores["delivered"].(Object)["t1"].([]any)[0].(Object)
	if slot["counts"] != nil || len(slot["attempts"].([]any)) != 2 {
		t.Fatalf("invalid slot: %#v", slot)
	}
	costs := x["costs"].(Object)
	if costs["delivered"].(Object)["runs"] != 2 {
		t.Fatalf("closed cost: %#v", costs)
	}
	comp := x["comparison"].(Object)
	rows := comp["rows"].([]any)
	if len(rows) != 2 || rows[0].(Object)["object"] != "delivered" || rows[1].(Object)["object"] != "baseline" {
		t.Fatalf("closed rows: %#v", rows)
	}
	delivered := rows[0].(Object)
	if delivered["aggregate"] != nil || delivered["delta"] != nil || delivered["delta_text"] != "—" {
		t.Fatalf("missing aggregate row: %#v", delivered)
	}
	sameJSON(t, delivered["tasks"], Object{"t1": nil})
	baseline := rows[1].(Object)
	if baseline["aggregate"] != json.Number("0.5") || baseline["delta"] != nil || baseline["delta_text"] != "—" {
		t.Fatalf("baseline closed row: %#v", baseline)
	}
	sameJSON(t, baseline["tasks"], Object{"t1": nil})
}
