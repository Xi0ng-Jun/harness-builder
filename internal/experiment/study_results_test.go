package experiment

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"

	"harness-builder/internal/identity"
)

func studyResultTestPairedRow(name, arm string, pair any, delivery any, score Object, extra Object) Object {
	row := Object{"name": name, "arm": arm, "pair": pair, "delivery": delivery, "score": score}
	for key, value := range extra {
		row[key] = value
	}
	return row
}

func studyResultTestSitting(status string, changed any, results Object) Object {
	return Object{"status": status, "changed_since_start": changed, "results": results}
}

func TestStudyPairedToolOrderingAndReasons(t *testing.T) {
	rows := []any{
		studyResultTestPairedRow("r001", "without", 1, true, Object{"aggregate": 0.5, "without_valid_run": []any{}}, Object{"tool": "replay"}),
		studyResultTestPairedRow("r002", "with", 1, true, Object{"aggregate": 0.0, "without_valid_run": []any{}}, Object{"tool": "replay"}),
		studyResultTestPairedRow("r003", "with", 2, nil, Object{"aggregate": 0.5, "without_valid_run": []any{}}, Object{"tool": "replay"}),
		studyResultTestPairedRow("r004", "without", 2, true, Object{"aggregate": 0.5, "without_valid_run": []any{}}, Object{"tool": "replay"}),
		studyResultTestPairedRow("r005", "without", 3, true, Object{"aggregate": 0.5, "without_valid_run": []any{Object{"task": "e1"}}}, Object{"tool": "replay"}),
		studyResultTestPairedRow("r006", "with", 3, true, Object{"aggregate": 0.5, "without_valid_run": []any{}}, Object{"tool": "replay"}),
		studyResultTestPairedRow("r007", "without", 4, true, Object{"aggregate": 2.0, "without_valid_run": []any{}}, Object{"tool": "replay", "practice_baseline_gaps": []any{"p1"}}),
		studyResultTestPairedRow("r008", "with", 4, true, Object{"aggregate": 3.0, "without_valid_run": []any{}}, Object{"tool": "replay", "practice_baseline_gaps": []any{}}),
	}
	got, err := studyPaired(rows, Object{"status": "finished", "changed_since_start": false})
	if err != nil {
		t.Fatal(err)
	}
	effect, ok := got["tool_effect"].(Object)
	if !ok {
		t.Fatalf("missing tool_effect: %#v", got)
	}
	if effect["tool"] != "replay" || effect["contrast"] != "with - without" ||
		effect["total_pairs"] != 4 || effect["complete_pairs"] != 2 {
		t.Fatalf("bad effect summary: %#v", effect)
	}
	if mean, ok := effect["mean_delta"].(float64); !ok || mean != 0.25 {
		t.Fatalf("mean_delta = %#v, want 0.25", effect["mean_delta"])
	}
	pairs := effect["pairs"].([]any)
	if len(pairs) != 4 {
		t.Fatal(pairs)
	}
	wantReasons := []any{nil, "undelivered", "incomplete_scores", nil}
	wantDeltas := []any{-0.5, nil, nil, 1.0}
	wantWithout := []any{"r001", "r004", "r005", "r007"}
	wantWith := []any{"r002", "r003", "r006", "r008"}
	for i, raw := range pairs {
		pair := raw.(Object)
		if pair["pair"] != i+1 || pair["reason"] != wantReasons[i] || !reflect.DeepEqual(pair["delta"], wantDeltas[i]) {
			t.Fatalf("pair %d: %#v", i, pair)
		}
		if pair["without"] != wantWithout[i] || pair["with"] != wantWith[i] {
			t.Fatalf("pair %d arm names: %#v", i, pair)
		}
	}
	last := pairs[3].(Object)
	gaps, ok := last["practice_baseline_gaps"].(Object)
	if !ok || !reflect.DeepEqual(gaps["without"], []any{"p1"}) || !reflect.DeepEqual(gaps["with"], []any{}) {
		t.Fatalf("gaps: %#v", last)
	}
	if _, ok := pairs[0].(Object)["practice_baseline_gaps"]; ok {
		t.Fatal("empty gaps should be omitted")
	}
}

func TestStudyPairedTransferAndIncompleteStates(t *testing.T) {
	row := func(name, arm string, pair int, delivery any, agg any) Object {
		return studyResultTestPairedRow(name, arm, pair, delivery, Object{"aggregate": agg, "without_valid_run": []any{}}, Object{})
	}
	rows := []any{
		row("r001", "fresh", 1, true, 1.0),
		row("r002", "inherited", 1, Object{"outcome": "passed"}, 2.0),
		row("r003", "inherited", 2, true, 3.0),
		row("r004", "fresh", 2, false, 1.0),
	}
	for _, tc := range []struct {
		name    string
		sitting Object
		reason  any
	}{
		{"no exam", nil, "exam_incomplete"},
		{"empty exam", Object{}, "exam_incomplete"},
		{"closed exam", Object{"status": "closed"}, "exam_incomplete"},
		{"changed", Object{"status": "finished", "changed_since_start": []any{"baseline"}}, "changed_exam_objects"},
		{"finished", Object{"status": "finished", "changed_since_start": []any{}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := studyPaired(rows, tc.sitting)
			if err != nil {
				t.Fatal(err)
			}
			transfer := got["transfer"].(Object)
			if transfer["contrast"] != "inherited - fresh" || transfer["total_pairs"] != 2 {
				t.Fatalf("summary: %#v", transfer)
			}
			pair1 := transfer["pairs"].([]any)[0].(Object)
			if pair1["fresh"] != "r001" || pair1["inherited"] != "r002" || pair1["reason"] != tc.reason {
				t.Fatalf("pair 1: %#v", pair1)
			}
			pair2 := transfer["pairs"].([]any)[1].(Object)
			if pair2["reason"] != "undelivered" {
				t.Fatalf("pair 2: %#v", pair2)
			}
			if tc.reason == nil {
				if pair1["delta"] != 1.0 || transfer["complete_pairs"] != 1 || transfer["mean_delta"] != 1.0 {
					t.Fatalf("complete summary: %#v", transfer)
				}
			} else if pair1["delta"] != nil || transfer["complete_pairs"] != 0 || transfer["mean_delta"] != nil {
				t.Fatalf("incomplete summary: %#v", transfer)
			}
		})
	}
}

func TestStudyPairedNoDeliveriesDecodedAndMean(t *testing.T) {
	raw := `[
		{"name":"a","arm":"fresh","pair":1,"delivery":null,"score":{"aggregate":1,"without_valid_run":[]}},
		{"name":"b","arm":"inherited","pair":1,"delivery":false,"score":{"aggregate":2,"without_valid_run":[]}}
	]`
	decoded, err := identity.Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	rows, ok := decoded.([]any)
	if !ok {
		t.Fatalf("decoded rows: %T", decoded)
	}
	got, err := studyPaired(rows, nil)
	if err != nil {
		t.Fatal(err)
	}
	transfer := got["transfer"].(Object)
	if transfer["complete_pairs"] != 0 || transfer["mean_delta"] != nil {
		t.Fatalf("summary: %#v", transfer)
	}
	if transfer["pairs"].([]any)[0].(Object)["reason"] != "undelivered" {
		t.Fatalf("pairs: %#v", transfer["pairs"])
	}

	rows = []any{
		studyResultTestPairedRow("a", "fresh", json.Number("1"), true, Object{"aggregate": json.Number("0.1"), "without_valid_run": []any{}}, nil),
		studyResultTestPairedRow("b", "inherited", json.Number("1"), true, Object{"aggregate": json.Number("0.3"), "without_valid_run": []any{}}, nil),
		studyResultTestPairedRow("c", "fresh", json.Number("2"), true, Object{"aggregate": json.Number("0.2"), "without_valid_run": []any{}}, nil),
		studyResultTestPairedRow("d", "inherited", json.Number("2"), true, Object{"aggregate": json.Number("0.4"), "without_valid_run": []any{}}, nil),
	}
	got, err = studyPaired(rows, Object{"status": "finished", "changed_since_start": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	transfer = got["transfer"].(Object)
	mean := transfer["mean_delta"].(float64)
	if math.Abs(mean-0.2) > 1e-12 || transfer["complete_pairs"] != 2 {
		t.Fatalf("mean: %#v", transfer)
	}
}

func TestStudyPairedRejectsMalformed(t *testing.T) {
	good := func() []any {
		return []any{
			studyResultTestPairedRow("r1", "fresh", 1, true, Object{"aggregate": 1.0, "without_valid_run": []any{}}, nil),
			studyResultTestPairedRow("r2", "inherited", 1, true, Object{"aggregate": 2.0, "without_valid_run": []any{}}, nil),
		}
	}
	validSitting := Object{"status": "finished", "changed_since_start": []any{}}
	cases := []struct {
		name    string
		rows    []any
		sitting Object
	}{
		{"empty", nil, validSitting},
		{"non-object row", []any{"x"}, validSitting},
		{"missing pair", []any{Object{"name": "r1", "arm": "fresh", "delivery": true}, Object{"name": "r2", "arm": "inherited", "delivery": true, "pair": 1}}, validSitting},
		{"bad pair", []any{Object{"name": "r1", "arm": "fresh", "pair": []any{}, "delivery": true}}, validSitting},
		{"missing arm", []any{Object{"name": "r1", "pair": 1, "delivery": true}}, validSitting},
		{"missing name", []any{Object{"arm": "fresh", "pair": 1, "delivery": true}}, validSitting},
		{"missing delivery", []any{Object{"name": "r1", "arm": "fresh", "pair": 1}}, validSitting},
		{"missing arm side", []any{Object{"name": "r1", "arm": "fresh", "pair": 1, "delivery": true}}, validSitting},
		{"bad status", good(), Object{"status": 1, "changed_since_start": []any{}}},
		{"missing changed", good(), Object{"status": "finished"}},
		{"bad changed", good(), Object{"status": "finished", "changed_since_start": "yes"}},
		{"missing score", func() []any {
			rows := good()
			delete(rows[0].(Object), "score")
			return rows
		}(), validSitting},
		{"bad score", func() []any {
			rows := good()
			rows[0].(Object)["score"] = "score"
			return rows
		}(), validSitting},
		{"missing aggregate", func() []any {
			rows := good()
			rows[0].(Object)["score"] = Object{"without_valid_run": []any{}}
			return rows
		}(), validSitting},
		{"bad aggregate", func() []any {
			rows := good()
			rows[0].(Object)["score"] = Object{"aggregate": "1", "without_valid_run": []any{}}
			return rows
		}(), validSitting},
		{"bad missing", func() []any {
			rows := good()
			rows[0].(Object)["score"] = Object{"aggregate": 1.0, "without_valid_run": "none"}
			return rows
		}(), validSitting},
		{"bad gaps", func() []any {
			rows := good()
			rows[0].(Object)["practice_baseline_gaps"] = "p1"
			return rows
		}(), validSitting},
		{"bad tool", func() []any {
			rows := good()
			rows[0].(Object)["tool"] = 1
			return rows
		}(), validSitting},
		{"nonfinite aggregate", func() []any {
			rows := good()
			rows[0].(Object)["score"] = Object{"aggregate": math.NaN(), "without_valid_run": []any{}}
			return rows
		}(), validSitting},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := studyPaired(tc.rows, tc.sitting); err == nil {
				t.Fatalf("accepted malformed input: %#v", got)
			}
		})
	}
}

func TestStudyResultsNonTransferNoExam(t *testing.T) {
	sealed := Object{"rounds": []any{
		Object{"name": "r001", "method": "default", "method_id": "m1", "delivery": Object{"outcome": "passed"}},
		Object{"name": "r002", "method": "research-v1", "method_id": "m2", "delivery": nil},
	}}
	got, err := studyResults(Object{}, sealed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got["started"] != 2 || got["delivered"] != 1 || got["exam"] != nil ||
		got["next_action"] != "review_results" || got["default_method"] != "default" {
		t.Fatalf("result: %#v", got)
	}
	if _, ok := got["arms"]; ok {
		t.Fatal("unexpected arms")
	}
	if _, ok := got["transfer"]; ok {
		t.Fatal("unexpected transfer")
	}
	methods := got["methods"].(Object)
	want := Object{
		"default":     Object{"started": 1, "delivered": 1, "delivery_rate": 1.0},
		"research-v1": Object{"started": 1, "delivered": 0, "delivery_rate": 0.0},
	}
	if !reflect.DeepEqual(methods, want) {
		t.Fatalf("methods = %#v, want %#v", methods, want)
	}
	rows := got["rounds"].([]any)
	for i, raw := range rows {
		row := raw.(Object)
		if row["score"] != nil || row["delta"] != nil || row["name"] != sealed["rounds"].([]any)[i].(Object)["name"] {
			t.Fatalf("row %d: %#v", i, row)
		}
	}
	emptySitting, err := studyResults(Object{}, sealed, Object{})
	if err != nil {
		t.Fatal(err)
	}
	if emptySitting["exam"] != nil {
		t.Fatalf("empty sitting should be nil exam: %#v", emptySitting)
	}
}

func TestStudyResultsTransferFinishedAndSnapshots(t *testing.T) {
	sealed := Object{"rounds": []any{
		Object{"name": "r001", "method": "research-v2", "pair": 1, "arm": "fresh", "delivery": Object{"outcome": "passed"}},
		Object{"name": "r002", "method": "research-v2", "pair": 1, "arm": "inherited", "delivery": Object{"outcome": "passed"}},
		Object{"name": "r003", "method": "research-v2", "pair": 2, "arm": "inherited", "delivery": true},
		Object{"name": "r004", "method": "research-v2", "pair": 2, "arm": "fresh", "delivery": nil},
	}}
	sitting := studyResultTestSitting("finished", []any{}, Object{
		"baseline": Object{"aggregate": json.Number("1"), "without_valid_run": []any{}},
		"r001":     Object{"aggregate": json.Number("2"), "without_valid_run": []any{}},
		"r002":     Object{"aggregate": json.Number("3"), "without_valid_run": []any{}},
		"r003":     Object{"aggregate": json.Number("4"), "without_valid_run": []any{}},
		"r004":     Object{"aggregate": json.Number("1.5"), "without_valid_run": []any{}},
	})
	registration := Object{
		"plan_id":    "plan",
		"experience": Object{"name": "experience", "hash": "e"},
		"researcher": Object{"version": "r1", "hash": "r"},
	}
	got, err := studyResults(registration, sealed, sitting)
	if err != nil {
		t.Fatal(err)
	}
	if got["started"] != 4 || got["delivered"] != 3 || got["next_action"] != "review_results" {
		t.Fatalf("result: %#v", got)
	}
	if !reflect.DeepEqual(got["exam"], sitting) {
		t.Fatalf("exam: %#v", got["exam"])
	}
	if !reflect.DeepEqual(got["experience"], registration["experience"]) ||
		!reflect.DeepEqual(got["researcher"], registration["researcher"]) {
		t.Fatalf("snapshots missing: %#v", got)
	}
	for _, key := range []string{"methods", "default_method", "tool_effect"} {
		if _, ok := got[key]; ok {
			t.Fatalf("unexpected %s", key)
		}
	}
	arms := got["arms"].(Object)
	if !reflect.DeepEqual(arms["fresh"], Object{"started": 2, "delivered": 1, "delivery_rate": 0.5}) ||
		!reflect.DeepEqual(arms["inherited"], Object{"started": 2, "delivered": 2, "delivery_rate": 1.0}) {
		t.Fatalf("arms: %#v", arms)
	}
	rows := got["rounds"].([]any)
	wantDeltas := []any{1.0, 2.0, 3.0, 0.5}
	for i, raw := range rows {
		row := raw.(Object)
		if !reflect.DeepEqual(row["delta"], wantDeltas[i]) || row["score"] == nil || row["pair"] == nil {
			t.Fatalf("row %d: %#v", i, row)
		}
	}
	transfer := got["transfer"].(Object)
	if transfer["contrast"] != "inherited - fresh" || transfer["total_pairs"] != 2 ||
		transfer["complete_pairs"] != 1 || transfer["mean_delta"] != 1.0 {
		t.Fatalf("transfer: %#v", transfer)
	}
	pair1 := transfer["pairs"].([]any)[0].(Object)
	pair2 := transfer["pairs"].([]any)[1].(Object)
	if pair1["reason"] != nil || pair1["delta"] != 1.0 || pair1["inherited"] != "r002" || pair1["fresh"] != "r001" {
		t.Fatalf("pair1: %#v", pair1)
	}
	if pair2["reason"] != "undelivered" || pair2["delta"] != nil {
		t.Fatalf("pair2: %#v", pair2)
	}
}

func TestStudyResultsToolNoTransferKey(t *testing.T) {
	sealed := Object{"rounds": []any{
		Object{"name": "r001", "method": "research-v2", "pair": 1, "arm": "without", "tool": "replay", "delivery": true},
		Object{"name": "r002", "method": "research-v2", "pair": 1, "arm": "with", "tool": "replay", "delivery": true},
	}}
	sitting := studyResultTestSitting("finished", []any{}, Object{
		"baseline": Object{"aggregate": 1.0, "without_valid_run": []any{}},
		"r001":     Object{"aggregate": 1.0, "without_valid_run": []any{}},
		"r002":     Object{"aggregate": 2.0, "without_valid_run": []any{}},
	})
	got, err := studyResults(Object{}, sealed, sitting)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["transfer"]; ok {
		t.Fatal("tool study should not have transfer")
	}
	effect := got["tool_effect"].(Object)
	if effect["tool"] != "replay" || effect["contrast"] != "with - without" || effect["mean_delta"] != 1.0 {
		t.Fatalf("tool_effect: %#v", effect)
	}
	arms := got["arms"].(Object)
	if arms["without"].(Object)["delivered"] != 1 || arms["with"].(Object)["delivered"] != 1 {
		t.Fatalf("arms: %#v", arms)
	}
	if _, ok := got["experience"]; ok {
		t.Fatal("unexpected experience")
	}
}

func TestStudyResultsNoExamAndIncomplete(t *testing.T) {
	transferRounds := []any{
		Object{"name": "r001", "method": "research-v2", "pair": 1, "arm": "fresh", "delivery": nil},
		Object{"name": "r002", "method": "research-v2", "pair": 1, "arm": "inherited", "delivery": nil},
	}
	sealed := Object{"rounds": transferRounds}
	got, err := studyResults(Object{}, sealed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got["delivered"] != 0 || got["exam"] != nil {
		t.Fatalf("no delivery result: %#v", got)
	}
	if got["transfer"].(Object)["pairs"].([]any)[0].(Object)["reason"] != "undelivered" {
		t.Fatalf("transfer: %#v", got["transfer"])
	}
	if got["arms"].(Object)["fresh"].(Object)["delivery_rate"] != 0.0 {
		t.Fatalf("arms: %#v", got["arms"])
	}

	delivered := Object{"rounds": []any{
		Object{"name": "r001", "method": "research-v2", "pair": 1, "arm": "fresh", "delivery": true},
		Object{"name": "r002", "method": "research-v2", "pair": 1, "arm": "inherited", "delivery": true},
	}}
	results := Object{
		"baseline": Object{"aggregate": 1.0, "without_valid_run": []any{}},
		"r001":     Object{"aggregate": 2.0, "without_valid_run": []any{}},
		"r002":     Object{"aggregate": 3.0, "without_valid_run": []any{}},
	}
	for _, tc := range []struct {
		name    string
		sitting Object
		reason  string
	}{
		{"closed", studyResultTestSitting("closed", []any{}, results), "exam_incomplete"},
		{"changed", studyResultTestSitting("finished", []any{"baseline"}, results), "changed_exam_objects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := studyResults(Object{}, delivered, tc.sitting)
			if err != nil {
				t.Fatal(err)
			}
			row := got["rounds"].([]any)[0].(Object)
			if row["delta"] != nil || row["score"] == nil {
				t.Fatalf("row: %#v", row)
			}
			pair := got["transfer"].(Object)["pairs"].([]any)[0].(Object)
			if pair["reason"] != tc.reason || pair["delta"] != nil {
				t.Fatalf("pair: %#v", pair)
			}
		})
	}

	for _, tc := range []struct {
		name           string
		baseline       Object
		score          Object
		wantReason     any
		wantPairReason any
	}{
		{"score missing", Object{"aggregate": 1.0, "without_valid_run": []any{}}, Object{"aggregate": 2.0, "without_valid_run": []any{Object{"task": "e1"}}}, "incomplete_scores", "incomplete_scores"},
		{"baseline missing", Object{"aggregate": 1.0, "without_valid_run": []any{Object{"task": "e1"}}}, Object{"aggregate": 2.0, "without_valid_run": []any{}}, "incomplete_scores", nil},
		{"score nil aggregate", Object{"aggregate": 1.0, "without_valid_run": []any{}}, Object{"aggregate": nil, "without_valid_run": []any{}}, "incomplete_scores", "incomplete_scores"},
		{"baseline nil aggregate", Object{"aggregate": nil, "without_valid_run": []any{}}, Object{"aggregate": 2.0, "without_valid_run": []any{}}, "incomplete_scores", nil},
		{"complete", Object{"aggregate": 1.0, "without_valid_run": []any{}}, Object{"aggregate": 2.0, "without_valid_run": []any{}}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sitting := studyResultTestSitting("finished", []any{}, Object{
				"baseline": tc.baseline,
				"r001":     tc.score,
				"r002":     Object{"aggregate": 3.0, "without_valid_run": []any{}},
			})
			got, err := studyResults(Object{}, delivered, sitting)
			if err != nil {
				t.Fatal(err)
			}
			row := got["rounds"].([]any)[0].(Object)
			pair := got["transfer"].(Object)["pairs"].([]any)[0].(Object)
			if tc.wantReason == nil {
				if row["delta"] != 1.0 || pair["reason"] != tc.wantPairReason {
					t.Fatalf("complete row/pair: %#v %#v", row, pair)
				}
			} else {
				if row["delta"] != nil || pair["reason"] != tc.wantPairReason {
					t.Fatalf("incomplete row/pair: %#v %#v", row, pair)
				}
			}
		})
	}
}

func TestStudyResultsDecodedJSON(t *testing.T) {
	rawSealed := `{"rounds":[
		{"name":"r001","method":"research-v2","pair":1,"arm":"fresh","delivery":{"outcome":"passed"}},
		{"name":"r002","method":"research-v2","pair":1,"arm":"inherited","delivery":{"outcome":"passed"}}
	]}`
	rawSitting := `{"status":"finished","changed_since_start":[],"results":{
		"baseline":{"aggregate":1,"without_valid_run":[]},
		"r001":{"aggregate":2,"without_valid_run":[]},
		"r002":{"aggregate":2.5,"without_valid_run":[]}
	}}`
	var sealed, sitting Object
	if value, err := identity.Decode([]byte(rawSealed)); err != nil {
		t.Fatal(err)
	} else {
		sealed = value.(map[string]any)
	}
	if value, err := identity.Decode([]byte(rawSitting)); err != nil {
		t.Fatal(err)
	} else {
		sitting = value.(map[string]any)
	}
	got, err := studyResults(Object{"experience": Object{"hash": "e"}}, sealed, sitting)
	if err != nil {
		t.Fatal(err)
	}
	rows := got["rounds"].([]any)
	if rows[0].(Object)["delta"] != 1.0 || rows[1].(Object)["delta"] != 1.5 {
		t.Fatalf("rows: %#v", rows)
	}
	transfer := got["transfer"].(Object)
	if transfer["mean_delta"] != 0.5 || got["experience"].(Object)["hash"] != "e" {
		t.Fatalf("result: %#v", got)
	}
}

func TestStudyResultsRejectsMalformed(t *testing.T) {
	validRounds := []any{
		Object{"name": "r001", "method": "default", "delivery": true},
		Object{"name": "r002", "method": "research-v1", "delivery": nil},
	}
	validSealed := Object{"rounds": validRounds}
	validSitting := studyResultTestSitting("finished", []any{}, Object{})
	cases := []struct {
		name         string
		registration Object
		sealed       Object
		sitting      Object
	}{
		{"nil sealed", nil, nil, validSitting},
		{"missing rounds", nil, Object{}, validSitting},
		{"empty rounds", nil, Object{"rounds": []any{}}, validSitting},
		{"rounds not list", nil, Object{"rounds": "x"}, validSitting},
		{"round not object", nil, Object{"rounds": []any{"x"}}, validSitting},
		{"missing name", nil, Object{"rounds": []any{Object{"method": "default", "delivery": true}}}, validSitting},
		{"bad name", nil, Object{"rounds": []any{Object{"name": 1, "method": "default", "delivery": true}}}, validSitting},
		{"missing method", nil, Object{"rounds": []any{Object{"name": "r", "delivery": true}}}, validSitting},
		{"missing delivery", nil, Object{"rounds": []any{Object{"name": "r", "method": "default"}}}, validSitting},
		{"sitting missing status", nil, validSealed, Object{"changed_since_start": []any{}, "results": Object{}}},
		{"sitting bad status", nil, validSealed, Object{"status": 1, "changed_since_start": []any{}}},
		{"sitting missing changed", nil, validSealed, Object{"status": "finished"}},
		{"sitting bad changed", nil, validSealed, Object{"status": "finished", "changed_since_start": "x"}},
		{"results scalar", nil, validSealed, Object{"status": "finished", "changed_since_start": []any{}, "results": "x"}},
		{"results list", nil, validSealed, Object{"status": "finished", "changed_since_start": []any{}, "results": []any{"x"}}},
		{"baseline scalar", nil, validSealed, studyResultTestSitting("finished", []any{}, Object{"baseline": "x"})},
		{"score scalar", nil, validSealed, studyResultTestSitting("finished", []any{}, Object{"baseline": Object{"aggregate": 1, "without_valid_run": []any{}}, "r001": "x"})},
		{"score missing aggregate", nil, validSealed, studyResultTestSitting("finished", []any{}, Object{"baseline": Object{"aggregate": 1, "without_valid_run": []any{}}, "r001": Object{"without_valid_run": []any{}}})},
		{"score bad aggregate", nil, validSealed, studyResultTestSitting("finished", []any{}, Object{"baseline": Object{"aggregate": 1, "without_valid_run": []any{}}, "r001": Object{"aggregate": "x", "without_valid_run": []any{}}})},
		{"score bad missing", nil, validSealed, studyResultTestSitting("finished", []any{}, Object{"baseline": Object{"aggregate": 1, "without_valid_run": []any{}}, "r001": Object{"aggregate": 1, "without_valid_run": "x"}})},
		{"baseline missing aggregate", nil, validSealed, studyResultTestSitting("finished", []any{}, Object{"baseline": Object{"without_valid_run": []any{}}, "r001": Object{"aggregate": 1, "without_valid_run": []any{}}})},
		{"baseline bad missing", nil, validSealed, studyResultTestSitting("finished", []any{}, Object{"baseline": Object{"aggregate": 1, "without_valid_run": "x"}, "r001": Object{"aggregate": 1, "without_valid_run": []any{}}})},
		{"transfer missing pair", nil, Object{"rounds": []any{
			Object{"name": "r001", "method": "research-v2", "arm": "fresh", "delivery": true},
			Object{"name": "r002", "method": "research-v2", "arm": "inherited", "delivery": true},
		}}, validSitting},
		{"transfer bad arm", nil, Object{"rounds": []any{
			Object{"name": "r001", "method": "research-v2", "pair": 1, "arm": 1, "delivery": true},
		}}, validSitting},
		{"transfer missing side", nil, Object{"rounds": []any{
			Object{"name": "r001", "method": "research-v2", "pair": 1, "arm": "fresh", "delivery": true},
		}}, validSitting},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := studyResults(tc.registration, tc.sealed, tc.sitting); err == nil {
				t.Fatalf("accepted malformed input: %#v", got)
			}
		})
	}
}
