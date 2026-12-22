package examserver

import (
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"

	"harness-builder/internal/examproto"
	"harness-builder/internal/identity"
)

const (
	hInit = "1111111111111111111111111111111111111111111111111111111111111111"
	hDel  = "2222222222222222222222222222222222222222222222222222222222222222"
	hRnd  = "3333333333333333333333333333333333333333333333333333333333333333"
	hScn  = "4444444444444444444444444444444444444444444444444444444444444444"
	hPack = "5555555555555555555555555555555555555555555555555555555555555555"
	hBind = "6666666666666666666666666666666666666666666666666666666666666666"
)

// roundTrip reproduces what the server sees: canonical JSON decoded with
// json.Number numbers.
func roundTrip(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := identity.Canonical(v)
	if err != nil {
		t.Fatal(err)
	}
	out, err := identity.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	return out.(map[string]any)
}

func testMeta(t *testing.T, withoutModel bool) PackMeta {
	settings := map[string]any{"repeats": 1, "uses": 1, "without_model": withoutModel, "aggregate": "mean", "failure_score": 0, "invalid_reruns": 1, "compare": map[string]any{"baseline": "harness"}}
	return PackMeta{
		ID: hPack, Binding: hBind, ScenarioHash: hScn, Aliases: []string{"E01", "E02"},
		Settings:      roundTrip(t, settings),
		Limits:        roundTrip(t, map[string]any{"run_seconds": 90.0, "run_budget": map[string]any{"requests": 10}, "score_seconds": 30, "parallel_runs": 2}),
		SolverModel:   "offline",
		SolverSetting: roundTrip(t, map[string]any{"temperature": 0}),
		InitialHash:   hInit,
	}
}

func goodExam(t *testing.T, withoutModel bool) examproto.StartRequest {
	objects := []any{
		map[string]any{"name": "delivered", "version": "v3", "hash": hDel},
		map[string]any{"name": "baseline", "version": "v0", "hash": hInit},
	}
	if withoutModel {
		objects = append(objects, map[string]any{"name": "delivered-without-model", "version": "v3", "hash": hDel, "model": false})
	}
	start := map[string]any{
		"exam": "x0001", "objects": objects, "tasks": []any{"E01", "E02"},
		"settings":     map[string]any{"repeats": 1, "uses": 1, "without_model": withoutModel, "aggregate": "mean", "failure_score": 0, "invalid_reruns": 1, "compare": map[string]any{"baseline": "harness"}},
		"limits":       map[string]any{"run_seconds": 90.0, "run_budget": map[string]any{"requests": 10}, "score_seconds": 30, "parallel_runs": 2, "dev_seconds": 60, "enter_seconds": 5},
		"solver_model": "offline", "solver_settings": map[string]any{"temperature": 0}, "scenario_hash": hScn,
	}
	return examproto.StartRequest{Request: "req-1", Plan: roundTrip(t, map[string]any{"plan_id": "p", "purpose": "exam", "binding": hBind, "pack": hPack}), Start: roundTrip(t, start)}
}

func goodStudy(t *testing.T, withoutModel bool) examproto.StartRequest {
	r := goodExam(t, withoutModel)
	r.Plan["purpose"] = "study_exam"
	r.Start["objects"] = roundTrip(t, map[string]any{"o": []any{
		map[string]any{"name": "baseline", "version": "v0", "hash": hInit},
		map[string]any{"name": "r001", "version": "v1", "hash": hDel},
		map[string]any{"name": "r002", "version": "v2", "hash": hRnd},
	}})["o"]
	return r
}

func setObj(t *testing.T, r examproto.StartRequest, objs ...map[string]any) {
	list := make([]any, len(objs))
	for i, o := range objs {
		list[i] = o
	}
	r.Start["objects"] = roundTrip(t, map[string]any{"o": list})["o"]
}

func TestValidateStartAcceptsApprovedShapes(t *testing.T) {
	for _, wm := range []bool{false, true} {
		if p, err := validateStart(testMeta(t, wm), goodExam(t, wm)); err != nil || p != PurposeExam {
			t.Fatalf("without_model=%v: valid regular exam refused: %v", wm, err)
		}
	}
	// Task order is not part of the scope; the set is.
	r := goodExam(t, false)
	r.Start["tasks"] = []any{"E02", "E01"}
	if _, err := validateStart(testMeta(t, false), r); err != nil {
		t.Fatalf("reordered full task set refused: %v", err)
	}
	if p, err := validateStart(testMeta(t, true), goodStudy(t, true)); err != nil || p != PurposeStudyExam {
		t.Fatalf("valid study exam refused: %v", err)
	}
}

func TestValidateStartRefusesAnyDeviationFromFrozenSet(t *testing.T) {
	set := func(k string, v any) func(*testing.T, examproto.StartRequest) {
		return func(t *testing.T, r examproto.StartRequest) { r.Start[k] = roundTrip(t, map[string]any{"v": v})["v"] }
	}
	setting := func(k string, v any) func(*testing.T, examproto.StartRequest) {
		return func(t *testing.T, r examproto.StartRequest) {
			s := maps.Clone(r.Start["settings"].(map[string]any))
			s[k] = roundTrip(t, map[string]any{"v": v})["v"]
			r.Start["settings"] = s
		}
	}
	limit := func(k string, v any) func(*testing.T, examproto.StartRequest) {
		return func(t *testing.T, r examproto.StartRequest) {
			l := maps.Clone(r.Start["limits"].(map[string]any))
			l[k] = roundTrip(t, map[string]any{"v": v})["v"]
			r.Start["limits"] = l
		}
	}
	plan := func(k string, v any) func(*testing.T, examproto.StartRequest) {
		return func(t *testing.T, r examproto.StartRequest) { r.Plan[k] = v }
	}
	del := map[string]any{"name": "delivered", "version": "v3", "hash": hDel}
	base := map[string]any{"name": "baseline", "version": "v0", "hash": hInit}
	cases := []struct {
		name   string
		wm     bool
		mutate func(*testing.T, examproto.StartRequest)
		want   string
	}{
		{"subset of tasks", false, set("tasks", []any{"E01"}), "exactly the 2 frozen"},
		{"duplicated task", false, set("tasks", []any{"E01", "E01"}), "duplicate"},
		{"duplicated task padding", false, set("tasks", []any{"E01", "E02", "E02"}), "duplicate"},
		{"unknown alias", false, set("tasks", []any{"E01", "E03"}), "exactly the 2 frozen"},
		{"real id instead of alias", false, set("tasks", []any{"H01", "H02"}), "exactly the 2 frozen"},
		{"no tasks", false, set("tasks", []any{}), "missing exam tasks"},
		{"more repeats", false, setting("repeats", 5), "exam settings"},
		{"more uses", false, setting("uses", 9), "exam settings"},
		{"other aggregate", false, setting("aggregate", "max"), "exam settings"},
		{"other failure score", false, setting("failure_score", 1), "exam settings"},
		{"more reruns", false, setting("invalid_reruns", 7), "exam settings"},
		{"drop no-model control setting", true, setting("without_model", false), "exam settings"},
		{"longer runs", false, limit("run_seconds", 900.0), "run_seconds"},
		{"fractional limit differs", false, limit("run_seconds", json.Number("90.5")), "run_seconds"},
		{"bigger run budget", false, limit("run_budget", map[string]any{"requests": 1000}), "run_budget"},
		{"more parallel", false, limit("parallel_runs", 8), "parallel_runs"},
		{"other solver model", false, set("solver_model", "bigger"), "solver model"},
		{"other solver settings", false, set("solver_settings", map[string]any{"temperature": 1}), "solver settings"},
		{"other scenario", false, set("scenario_hash", hRnd), "scenario hash"},
		{"bad sitting id", false, set("exam", "../x"), "sitting id"},
		{"extra start field", false, set("note", "x"), "start fields"},
		{"missing purpose", false, plan("purpose", nil), "purpose"},
		{"unknown purpose", false, plan("purpose", "practice"), "purpose"},
		{"wrong binding", false, plan("binding", hRnd), "binding"},
		{"wrong pack", false, plan("pack", hRnd), "different pack"},
		{"baseline not initial version", false, func(t *testing.T, r examproto.StartRequest) {
			setObj(t, r, del, map[string]any{"name": "baseline", "version": "v0", "hash": hRnd})
		}, "initial version"},
		{"baseline not v0", false, func(t *testing.T, r examproto.StartRequest) {
			setObj(t, r, del, map[string]any{"name": "baseline", "version": "v1", "hash": hInit})
		}, "initial version"},
		{"no baseline", false, func(t *testing.T, r examproto.StartRequest) { setObj(t, r, del) }, "initial version"},
		{"no delivered candidate", false, func(t *testing.T, r examproto.StartRequest) { setObj(t, r, base) }, "exactly"},
		{"extra candidate", false, func(t *testing.T, r examproto.StartRequest) {
			setObj(t, r, del, base, map[string]any{"name": "other", "version": "v4", "hash": hRnd})
		}, "exactly"},
		{"duplicate object", false, func(t *testing.T, r examproto.StartRequest) { setObj(t, r, del, base, del) }, "duplicate"},
		{"delivered is v0", false, func(t *testing.T, r examproto.StartRequest) {
			setObj(t, r, map[string]any{"name": "delivered", "version": "v0", "hash": hInit}, base)
		}, "delivered version"},
		{"missing no-model control", true, func(t *testing.T, r examproto.StartRequest) { setObj(t, r, del, base) }, "exactly"},
		{"no-model control not requested", false, func(t *testing.T, r examproto.StartRequest) {
			setObj(t, r, del, base, map[string]any{"name": "delivered-without-model", "version": "v3", "hash": hDel, "model": false})
		}, "exactly"},
		{"no-model control is another version", true, func(t *testing.T, r examproto.StartRequest) {
			setObj(t, r, del, base, map[string]any{"name": "delivered-without-model", "version": "v4", "hash": hRnd, "model": false})
		}, "no-model control"},
		{"no-model control with model", true, func(t *testing.T, r examproto.StartRequest) {
			setObj(t, r, del, base, map[string]any{"name": "delivered-without-model", "version": "v3", "hash": hDel})
		}, "no-model control"},
		{"model true", false, func(t *testing.T, r examproto.StartRequest) {
			setObj(t, r, map[string]any{"name": "delivered", "version": "v3", "hash": hDel, "model": true}, base)
		}, "model may only be false"},
		{"extra object field", false, func(t *testing.T, r examproto.StartRequest) {
			setObj(t, r, map[string]any{"name": "delivered", "version": "v3", "hash": hDel, "path": "/etc"}, base)
		}, "invalid exam object"},
		{"study exam with only baseline", false, func(t *testing.T, r examproto.StartRequest) {
			r.Plan["purpose"] = "study_exam"
			setObj(t, r, base)
		}, "at least one delivered round"},
		{"study exam with no-model control", true, func(t *testing.T, r examproto.StartRequest) {
			r.Plan["purpose"] = "study_exam"
			setObj(t, r, base, map[string]any{"name": "r001", "version": "v1", "hash": hDel}, map[string]any{"name": "delivered-without-model", "version": "v1", "hash": hDel, "model": false})
		}, "baseline and round deliveries only"},
		{"study exam shaped as regular exam", false, func(t *testing.T, r examproto.StartRequest) {
			r.Plan["purpose"] = "study_exam"
		}, "baseline and round deliveries only"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := goodExam(t, c.wm)
			c.mutate(t, r)
			_, err := validateStart(testMeta(t, c.wm), r)
			if err == nil {
				t.Fatalf("accepted a start that deviates from the frozen pack")
			}
			var perr *examproto.Error
			if !errors.As(err, &perr) || (perr.Code != examproto.CodeExamChanged && perr.Code != examproto.CodeObjectMismatch) {
				t.Fatalf("expected EXAM_CHANGED/OBJECT_MISMATCH, got %v", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("expected %q in %v", c.want, err)
			}
		})
	}
}

func TestAllowedUsesNeverExceedsFrozenUses(t *testing.T) {
	meta := testMeta(t, false)
	if n := allowedUses(Grant{Uses: 5}, meta); n != 1 {
		t.Fatalf("grant uses must be capped at the frozen exam uses: %d", n)
	}
	meta.Settings["uses"] = json.Number("3")
	if n := allowedUses(Grant{Uses: 2}, meta); n != 2 {
		t.Fatalf("a stricter grant must win: %d", n)
	}
}

func TestValidateStartIntegerFloatEquivalence(t *testing.T) {
	meta := testMeta(t, false)
	meta.Limits["run_seconds"] = json.Number("90")
	req := goodExam(t, false)
	req.Start["limits"].(map[string]any)["run_seconds"] = json.Number("90.0")
	if _, err := validateStart(meta, req); err != nil {
		t.Fatalf("exact integer 90 and 90.0 must match: %v", err)
	}
	req.Start["limits"].(map[string]any)["run_seconds"] = json.Number("90.5")
	if _, err := validateStart(meta, req); err == nil {
		t.Fatalf("90.5 must not match frozen 90")
	}
}
