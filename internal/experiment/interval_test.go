package experiment

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"
)

func TestIntervalValidateExpectations(t *testing.T) {
	valid := []Object{
		{"why": "min only", "min": 0},
		{"why": "max only", "max": int64(5)},
		{"why": "float bounds", "min": -2.5, "max": float64(0.5)},
		{"why": "json numbers", "min": json.Number("9007199254740993"), "max": json.Number("1e20")},
		{"why": "metric", "min": 0, "metric": "measured.signal-2_x"},
		{"why": "long metric", "min": 0, "metric": strings.Repeat("a", 128)},
		{"why": "revises", "min": 0, "revises": "s0001"},
		{"why": "alternatives", "max": 0, "alternatives": []any{
			Object{"why": "other", "min": 1},
			Object{"why": "third", "max": -1},
		}},
	}
	for _, expect := range valid {
		if err := validateExpectation(expect, map[string]bool{"s0001": true}); err != nil {
			t.Fatalf("valid %v: %v", expect, err)
		}
	}

	shape := "Use why (1..500 characters), min and/or max; metric, revises and alternatives only at top level"
	bounds := "Provide finite numeric min and/or max, with min <= max"
	invalid := []struct {
		expect Object
		why    string
	}{
		{nil, shape},
		{Object{}, shape},
		{Object{"why": "test"}, bounds},
		{Object{"min": .5}, shape},
		{Object{"why": " ", "min": 0}, shape},
		{Object{"why": strings.Repeat("x", 501), "min": 0}, shape},
		{Object{"why": "x", "outcome": "met", "min": 0}, shape},
		{Object{"why": "x"}, bounds},
		{Object{"why": "x", "max": false}, bounds},
		{Object{"why": "x", "min": "1"}, bounds},
		{Object{"why": "x", "min": math.Inf(1)}, bounds},
		{Object{"why": "x", "min": math.NaN()}, bounds},
		{Object{"why": "x", "min": json.Number("1e400")}, bounds},
		{Object{"why": "x", "min": 2, "max": 1}, bounds},
		{Object{"why": "x", "min": 0, "metric": "../private"}, "metric must be a dotted key in the public scoring JSON"},
		{Object{"why": "x", "min": 0, "metric": ""}, "metric must be a dotted key in the public scoring JSON"},
		{Object{"why": "x", "min": 0, "metric": strings.Repeat("a", 129)}, "metric must be a dotted key in the public scoring JSON"},
		{Object{"why": "x", "min": 0, "metric": 1}, "metric must be a dotted key in the public scoring JSON"},
		{Object{"why": "x", "min": 0, "revises": "r0001"}, "revises must name a completed practice prediction from hb predictions"},
		{Object{"why": "x", "min": 0, "revises": "x1"}, "revises must name a completed practice prediction from hb predictions"},
		{Object{"why": "x", "min": 0, "revises": 1}, "revises must name a completed practice prediction from hb predictions"},
		{Object{"why": "x", "min": 0, "alternatives": []any{}}, "Provide 1 to 4 alternative intervals on the same metric"},
		{Object{"why": "x", "min": 0, "alternatives": []any(nil)}, "Provide 1 to 4 alternative intervals on the same metric"},
		{Object{"why": "x", "min": 0, "alternatives": "bad"}, "Provide 1 to 4 alternative intervals on the same metric"},
		{Object{"why": "x", "min": 0, "alternatives": []any{false}}, shape},
		{Object{"why": "x", "min": 0, "alternatives": []any{Object{"min": 1}}}, shape},
		{Object{"why": "x", "min": 0, "alternatives": []any{Object{"why": "y", "max": true}}}, bounds},
		{Object{"why": "x", "min": 0, "alternatives": []any{Object{"why": "y", "min": 1, "metric": "secret"}}}, shape},
		{Object{"why": "x", "min": 0, "alternatives": []any{
			Object{"why": "a", "min": 1}, Object{"why": "b", "min": 2}, Object{"why": "c", "min": 3},
			Object{"why": "d", "min": 4}, Object{"why": "e", "min": 5},
		}}, "Provide 1 to 4 alternative intervals on the same metric"},
	}
	for _, tc := range invalid {
		err := validateExpectation(tc.expect, map[string]bool{"s0001": true})
		if err == nil || err.Error() != tc.why {
			t.Fatalf("invalid %v: got %v, want %q", tc.expect, err, tc.why)
		}
	}
	already := Object{"why": "x", "min": 0, "revises": "r0002"}
	if err := validateExpectation(already, map[string]bool{"r0002": false}); err == nil {
		t.Fatal("accepted incomplete revision")
	}
	if err := validateExpectation(already, map[string]bool{}); err == nil {
		t.Fatal("accepted unknown revision")
	}
}

func TestIntervalUnknownPredictions(t *testing.T) {
	expect := Object{"why": "x", "min": 1}
	got := unknownPrediction(expect, "invalid_run")
	want := Object{"expect": expect, "actual": nil, "outcome": "unknown", "reason": "invalid_run"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	withAlternatives := Object{"why": "x", "min": 1, "alternatives": []any{Object{"why": "y", "max": 0}}}
	got = unknownPrediction(withAlternatives, "scoring_failed")
	want = Object{"expect": withAlternatives, "actual": nil, "outcome": "unknown", "reason": "scoring_failed", "matches": nil}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
	if _, ok := got["matches"]; !ok {
		t.Fatal("missing matches key")
	}
}

func TestIntervalMeasuredPredictions(t *testing.T) {
	for _, actual := range []any{0, int64(0), float64(0), json.Number("0")} {
		expect := Object{"why": "x", "min": 0, "max": 0}
		got := measuredPrediction(expect, actual)
		want := Object{"expect": expect, "actual": actual, "outcome": "met"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("actual %#v: got %#v, want %#v", actual, got, want)
		}
		if _, ok := got["matches"]; ok {
			t.Fatal("unexpected matches without alternatives")
		}
	}
	base := Object{"why": "x", "min": 1}
	if got := measuredPrediction(base, -1); got["outcome"] != "missed" || got["actual"] != -1 {
		t.Fatalf("missed: %#v", got)
	}

	cases := []struct {
		primary, alternative Object
		actual               any
		matches              []any
		outcome              string
	}{
		{Object{"why": "p", "min": 1}, Object{"why": "a", "max": 0}, 0, []any{1}, "missed"},
		{Object{"why": "p", "max": 0}, Object{"why": "a", "min": 0}, 0, []any{0, 1}, "met"},
		{Object{"why": "p", "min": 1}, Object{"why": "a", "min": 2}, 0, []any{}, "missed"},
		{Object{"why": "p", "max": 0}, Object{"why": "a", "min": 2}, 0, []any{0}, "met"},
	}
	for _, tc := range cases {
		expect := tc.primary
		expect["alternatives"] = []any{tc.alternative}
		got := measuredPrediction(expect, tc.actual)
		if got["outcome"] != tc.outcome || !reflect.DeepEqual(got["matches"], tc.matches) {
			t.Fatalf("got %#v, want matches %#v outcome %s", got, tc.matches, tc.outcome)
		}
		if reflect.TypeOf(got["matches"]) != reflect.TypeOf([]any{}) {
			t.Fatalf("matches type %T, want []any", got["matches"])
		}
	}

	big := json.Number("9007199254740993")
	expect := Object{"why": "big", "min": big, "max": big}
	if got := measuredPrediction(expect, big); got["outcome"] != "met" || got["actual"] != big {
		t.Fatalf("big integer: %#v", got)
	}
	if got := measuredPrediction(Object{"why": "big", "max": json.Number("9007199254740992")}, big); got["outcome"] != "missed" {
		t.Fatalf("big integer rounded: %#v", got)
	}
	if got := measuredPrediction(Object{"why": "big", "min": big}, float64(9007199254740992)); got["outcome"] != "missed" {
		t.Fatalf("float boundary: %#v", got)
	}
	if got := measuredPrediction(Object{"why": "big", "max": json.Number("9007199254740993")}, int64(9007199254740993)); got["outcome"] != "met" {
		t.Fatalf("int64 boundary: %#v", got)
	}
	if got := measuredPrediction(Object{"why": "decimal", "min": json.Number("0.1")}, float64(0.1)); got["outcome"] != "met" {
		t.Fatalf("decimal boundary: %#v", got)
	}

	nonNumbers := []any{nil, true, "1", json.Number("NaN"), json.Number("1e400"), math.Inf(1), math.NaN()}
	for _, actual := range nonNumbers {
		expect := Object{"why": "x", "min": 1, "alternatives": []any{Object{"why": "y", "max": 0}}}
		got := measuredPrediction(expect, actual)
		if got["outcome"] != "unknown" || got["reason"] != "no_measurement" || got["actual"] != nil || got["matches"] != nil {
			t.Fatalf("non-number %#v: %#v", actual, got)
		}
	}
}
