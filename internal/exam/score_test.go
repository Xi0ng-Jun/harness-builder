package exam

import (
	"encoding/json"
	"reflect"
	"testing"

	"harness-builder/internal/identity"
)

func startOf(repeats int, aggregate string, failure any, reruns int, tasks, objects []string) Object {
	names := make([]any, len(objects))
	for i, name := range objects {
		names[i] = Object{"name": name}
	}
	taskItems := make([]any, len(tasks))
	for i, task := range tasks {
		taskItems[i] = task
	}
	return Object{
		"settings": Object{"repeats": repeats, "aggregate": aggregate, "failure_score": failure, "invalid_reruns": reruns},
		"tasks":    taskItems,
		"objects":  names,
	}
}

func TestSlotsOrderAndValidation(t *testing.T) {
	start := startOf(2, "mean", 0, 1, []string{"e1", "e2"}, []string{"delivered", "general"})
	got, err := Slots(start)
	if err != nil {
		t.Fatal(err)
	}
	want := []Slot{
		{1, "e1", "delivered"}, {1, "e1", "general"},
		{1, "e2", "delivered"}, {1, "e2", "general"},
		{2, "e1", "delivered"}, {2, "e1", "general"},
		{2, "e2", "delivered"}, {2, "e2", "general"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("slots = %#v", got)
	}
	start["tasks"] = []any{"e1", json.Number("1")}
	if _, err := Slots(start); err == nil {
		t.Fatal("accepted non-string task")
	}
	start = startOf(1, "median", -1.5, 0, []string{"e1"}, []string{"delivered"})
	if _, err := Slots(start); err != nil {
		t.Fatal(err)
	}
}

func TestBoundedUniqueSlotsAndCancellation(t *testing.T) {
	for _, start := range []Object{
		startOf(1, "mean", 0, 0, []string{"a", "a"}, []string{"b"}),
		startOf(1, "mean", 0, 0, []string{"a"}, []string{"b", "b"}),
		startOf(1<<52, "mean", 0, 0, []string{"a"}, []string{"b"}),
	} {
		if _, err := Slots(start); err == nil {
			t.Fatal("accepted invalid slots")
		}
	}
	if got := Sum([]float64{1e16, 1, -1e16}); got != 1 {
		t.Fatalf("sum = %g", got)
	}
}

func TestDecodedNumbersAndSlotTypes(t *testing.T) {
	raw := `{"settings":{"repeats":2,"aggregate":"max","failure_score":-1.0,"invalid_reruns":1},
		"tasks":["a"],"objects":[{"name":"delivered"}]}`
	value, err := identity.Decode([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	start := value.(Object)
	slots, err := Slots(start)
	if err != nil || len(slots) != 2 || slots[1].Repeat != 2 {
		t.Fatalf("slots = %#v, %v", slots, err)
	}
	runs := []Object{{
		"repeat": json.Number("1"), "task": "a", "object": "delivered",
		"attempt": json.Number("1"), "outcome": "scored", "score": json.Number("1.5"),
	}}
	result, err := Results(start, runs)
	if err != nil {
		t.Fatal(err)
	}
	got := result["delivered"].(Object)
	if got["aggregate"] != 1.5 || got["counted"] != 1 || got["no_score"] != 0 {
		t.Fatalf("result = %#v", got)
	}
}

func TestAggregates(t *testing.T) {
	cases := []struct {
		how    string
		scores []float64
		want   float64
	}{
		{"mean", []float64{1.0, 0.5, 0.0}, 0.5},
		{"median", []float64{1.0, 0.25, 0.0}, 0.25},
		{"median", []float64{1.0, 0.5, 0.25, 0.0}, 0.375},
		{"min", []float64{1.0, 0.5, 0.25}, 0.25},
		{"max", []float64{1.0, 0.5, 0.25}, 1.0},
		{"sum", []float64{1.0, 0.5, 0.25}, 1.75},
	}
	for _, tc := range cases {
		tasks := make([]any, len(tc.scores))
		for i := range tc.scores {
			tasks[i] = string(rune('a' + i))
		}
		start := Object{
			"settings": Object{"repeats": 1, "aggregate": tc.how, "failure_score": 0},
			"tasks":    tasks,
			"objects":  []any{Object{"name": "delivered"}},
		}
		var runs []Object
		for i, score := range tc.scores {
			runs = append(runs, Object{"repeat": 1, "task": tasks[i], "object": "delivered", "outcome": "scored", "score": score})
		}
		result, err := Results(start, runs)
		if err != nil {
			t.Fatal(err)
		}
		if got := result["delivered"].(Object)["aggregate"]; got != tc.want {
			t.Fatalf("%s: aggregate = %v, want %v", tc.how, got, tc.want)
		}
	}
}

func TestResultsFailureScoreAndMissing(t *testing.T) {
	start := startOf(2, "mean", -1, 1, []string{"e1", "e2"}, []string{"delivered", "always_invalid"})
	runs := []Object{
		{"repeat": 1, "task": "e1", "object": "delivered", "outcome": "scored", "score": 1.0},
		{"repeat": 1, "task": "e2", "object": "delivered", "outcome": "no_score"},
		{"repeat": 2, "task": "e1", "object": "delivered", "outcome": "invalid", "score": nil},
	}
	for _, task := range []string{"e1", "e2"} {
		for _, repeat := range []int{1, 2} {
			for attempt := 1; attempt <= 2; attempt++ {
				runs = append(runs, Object{"repeat": repeat, "task": task, "object": "always_invalid", "attempt": attempt, "outcome": "invalid"})
			}
		}
	}
	result, err := Results(start, runs)
	if err != nil {
		t.Fatal(err)
	}
	delivered := result["delivered"].(Object)
	if delivered["aggregate"] != 0.0 || delivered["counted"] != 2 || delivered["no_score"] != 1 {
		t.Fatalf("delivered = %#v", delivered)
	}
	wantMissing := []any{Object{"task": "e1", "repeat": 2}, Object{"task": "e2", "repeat": 2}}
	if !reflect.DeepEqual(delivered["without_valid_run"], wantMissing) {
		t.Fatalf("missing = %#v", delivered["without_valid_run"])
	}
	invalid := result["always_invalid"].(Object)
	if invalid["aggregate"] != nil || invalid["counted"] != 0 || invalid["no_score"] != 0 || len(invalid["without_valid_run"].([]any)) != 4 {
		t.Fatalf("always_invalid = %#v", invalid)
	}
}

func TestPendingAndAttemptValidation(t *testing.T) {
	start := startOf(2, "mean", 0, 1, []string{"e1"}, []string{"delivered"})
	all, err := Pending(start, nil)
	if err != nil || len(all) != 2 {
		t.Fatalf("pending = %#v, %v", all, err)
	}
	runs := []Object{
		{"repeat": 1, "task": "e1", "object": "delivered", "attempt": 1, "outcome": "scored", "score": 1.0},
		{"repeat": 2, "task": "e1", "object": "delivered", "attempt": 1, "outcome": "invalid"},
	}
	pending, err := Pending(start, runs)
	if err != nil || !reflect.DeepEqual(pending, []Slot{{2, "e1", "delivered"}}) {
		t.Fatalf("pending = %#v, %v", pending, err)
	}
	runs = append(runs, Object{"repeat": 2, "task": "e1", "object": "delivered", "attempt": 2, "outcome": "invalid"})
	pending, err = Pending(start, runs)
	if err != nil || len(pending) != 0 {
		t.Fatalf("pending after reruns = %#v, %v", pending, err)
	}
	bad := append([]Object{}, runs...)
	bad = append(bad, Object{"repeat": 2, "task": "e1", "object": "delivered", "attempt": 3, "outcome": "invalid"})
	if _, err := Pending(start, bad); err == nil {
		t.Fatal("accepted attempts past retry limit")
	}
	bad = []Object{
		{"repeat": 1, "task": "e1", "object": "delivered", "attempt": 2, "outcome": "scored", "score": 1.0},
	}
	if _, err := Pending(start, bad); err == nil {
		t.Fatal("accepted attempt out of order")
	}
	bad = []Object{
		{"repeat": 1, "task": "e1", "object": "delivered", "outcome": "scored", "score": 1.0},
		{"repeat": 1, "task": "e1", "object": "delivered", "outcome": "invalid"},
	}
	if _, err := Pending(start, bad); err == nil {
		t.Fatal("accepted attempt after completed slot")
	}
	bad = []Object{{"repeat": 1, "task": "other", "object": "delivered", "outcome": "scored", "score": 1.0}}
	if _, err := Pending(start, bad); err == nil {
		t.Fatal("accepted unknown slot")
	}
	bad = []Object{{"repeat": 1, "task": "e1", "object": "delivered", "outcome": "scored", "score": "1"}}
	if _, err := Results(start, bad); err == nil {
		t.Fatal("accepted non-numeric score")
	}
}
