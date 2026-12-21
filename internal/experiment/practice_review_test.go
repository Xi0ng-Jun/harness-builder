package experiment

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"testing"

	"harness-builder/internal/identity"
)

func practiceTestRow(t *testing.T, task, version string, score any, run string, extra Object) Object {
	t.Helper()
	pool := "dev"
	if version == "v0" {
		pool = "baseline"
	}
	row := Object{
		"area": "dev", "run": run, "pool": pool, "task": task, "version": version,
		"harness_hash": version + "-hash", "condition_id": "conditions",
		"failure_score": -1, "score": score,
		"invalid": Object{"verdict": "valid"}, "status": "finished",
	}
	for key, value := range extra {
		row[key] = value
	}
	raw, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := identity.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	obj, ok := decoded.(Object)
	if !ok {
		t.Fatal("expected decoded row object")
	}
	return obj
}

func practiceSameJSON(t *testing.T, got, want any) {
	t.Helper()
	g, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	w, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if string(g) != string(w) {
		t.Fatalf("got %s, want %s", g, w)
	}
}

func practiceApprox(t *testing.T, got any, want float64) {
	t.Helper()
	value, ok := got.(float64)
	if !ok || math.Abs(value-want) > 1e-9 {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestPracticeReviewCoverage(t *testing.T) {
	rows := []Object{
		practiceTestRow(t, "a", "v0", 0.4, "r1", nil),
		practiceTestRow(t, "a", "v1", 1.0, "r2", nil),
		practiceTestRow(t, "a", "v2", nil, "r3", Object{"status": "aborted", "error": "/host/private"}),
		practiceTestRow(t, "b", "v2", 0.8, "r4", nil),
		practiceTestRow(t, "b", "v0", 0.0, "r5", Object{"invalid": Object{"verdict": "invalid"}}),
		practiceTestRow(t, "exam-task", "v2", 1.0, "hidden", nil),
	}
	hashes := map[string]string{"v0": "v0-hash", "v1": "v1-hash", "v2": "v2-hash"}
	got := practiceReview([]string{"a", "b", "c"}, rows, hashes, "v2")
	want := Object{
		"left": "v0", "right": "v2", "practice_total": 3, "common": 0, "delta": nil,
		"right_tested": 1, "other_versions_only": 1,
		"gaps":          Object{"missing_right": 1, "missing_left": 1, "missing_both": 1},
		"excluded_runs": Object{"aborted": 1, "invalid": 1},
		"single_each":   0, "missing_scores": 0,
		"regressions": []string{}, "ranges_cross": []string{},
	}
	practiceSameJSON(t, got, want)
	if _, ok := got["misses_without_rerun"]; ok {
		t.Fatal("unexpected predictions field")
	}
}

func TestPracticeReviewContrarySamples(t *testing.T) {
	rows := []Object{
		practiceTestRow(t, "a", "v0", 0.4, "r1", nil),
		practiceTestRow(t, "a", "v2", 0.2, "r2", nil),
		practiceTestRow(t, "a", "v2", 1.0, "r3", nil),
		practiceTestRow(t, "b", "v0", 0.9, "r4", nil),
		practiceTestRow(t, "b", "v2", 0.8, "r5", nil),
		practiceTestRow(t, "b", "v2", 1.0, "r6", Object{"shortened": true}),
		practiceTestRow(t, "b", "v2", 1.0, "r7", Object{"status": "started"}),
		practiceTestRow(t, "c", "v0", nil, "r8", nil),
		practiceTestRow(t, "c", "v2", 0.0, "r9", nil),
		practiceTestRow(t, "c", "v2", -1.0, "r10", nil),
	}
	hashes := map[string]string{"v0": "v0-hash", "v2": "v2-hash"}
	got := practiceReview([]string{"a", "b", "c"}, rows, hashes, "v2")
	practiceApprox(t, got["delta"], 0.2)
	if got["common"] != 3 || got["right_tested"] != 3 || got["other_versions_only"] != 0 ||
		got["single_each"] != 1 || got["missing_scores"] != 1 {
		t.Fatal(got)
	}
	if !slices.Equal(got["regressions"].([]string), []string{"b"}) ||
		!slices.Equal(got["ranges_cross"].([]string), []string{"a"}) {
		t.Fatal(got)
	}
	practiceSameJSON(t, got["gaps"], Object{})
	practiceSameJSON(t, got["excluded_runs"], Object{"shortened": 1, "started": 1})
}

func TestPracticeReviewGapsAndVersionMismatch(t *testing.T) {
	rows := []Object{
		practiceTestRow(t, "a", "v0", 0.0, "r1", nil),
		practiceTestRow(t, "a", "v2", 1.0, "r2", Object{"harness_hash": "wrong"}),
		practiceTestRow(t, "b", "v0", 0.0, "r3", nil),
		practiceTestRow(t, "b", "v2", 1.0, "r4", Object{"condition_id": "different"}),
		practiceTestRow(t, "c", "v0", 0.0, "r5", nil),
		practiceTestRow(t, "c", "v2", 1.0, "r6", nil),
		practiceTestRow(t, "c", "v0", 1.0, "r7", Object{"condition_id": "second"}),
		practiceTestRow(t, "c", "v2", 0.0, "r8", Object{"condition_id": "second"}),
	}
	hashes := map[string]string{"v0": "v0-hash", "v2": "v2-hash"}
	got := practiceReview([]string{"a", "b", "c"}, rows, hashes, "v2")
	if got["common"] != 0 || got["delta"] != nil || got["right_tested"] != 2 {
		t.Fatal(got)
	}
	practiceSameJSON(t, got["gaps"], Object{"missing_right": 1, "condition_mismatch": 1, "ambiguous": 1})
	practiceSameJSON(t, got["excluded_runs"], Object{"version_mismatch": 1})
}

func TestPracticeReviewSameSnapshotAndExclusions(t *testing.T) {
	same := []Object{
		practiceTestRow(t, "a", "v0", 0.4, "r1", Object{"harness_hash": "same-hash"}),
		practiceTestRow(t, "a", "v2", 0.8, "r2", Object{"harness_hash": "same-hash"}),
	}
	got := practiceReview([]string{"a"}, same, map[string]string{"v0": "same-hash", "v2": "same-hash"}, "v2")
	practiceSameJSON(t, got["gaps"], Object{"same_snapshot": 1})
	if got["common"] != 0 || got["right_tested"] != 1 || got["delta"] != nil {
		t.Fatal(got)
	}

	rows := []Object{
		practiceTestRow(t, "x", "v0", 0.0, "r1", Object{"model_allowed": false}),
		practiceTestRow(t, "x", "v2", 1.0, "r2", nil),
		practiceTestRow(t, "y", "v0", 0.0, "r3", Object{"status": "queued"}),
		practiceTestRow(t, "y", "v2", 1.0, "r4", Object{"condition_id": ""}),
		practiceTestRow(t, "z", "v0", 0.0, "r5", Object{"status": "aborted"}),
		practiceTestRow(t, "z", "v2", 1.0, "r6", Object{"shortened": true}),
	}
	got = practiceReview([]string{"x", "y", "z"}, rows, map[string]string{"v0": "v0-hash", "v2": "v2-hash"}, "v2")
	practiceSameJSON(t, got["gaps"], Object{"missing_left": 1, "missing_both": 2})
	practiceSameJSON(t, got["excluded_runs"], Object{
		"different_settings": 1, "unfinished": 1, "unverified_identity": 1,
		"aborted": 1, "shortened": 1,
	})
}

func TestPracticeReviewLimitsLists(t *testing.T) {
	tasks := []string{}
	rows := []Object{}
	for i := 1; i <= 6; i++ {
		task := fmt.Sprintf("T%d", i)
		tasks = append(tasks, task)
		rows = append(rows,
			practiceTestRow(t, task, "v0", 0.2, "l1", nil),
			practiceTestRow(t, task, "v0", 0.8, "l2", nil),
			practiceTestRow(t, task, "v2", 0.3, "r1", nil),
			practiceTestRow(t, task, "v2", 0.4, "r2", nil),
		)
	}
	hashes := map[string]string{"v0": "v0-hash", "v2": "v2-hash"}
	got := practiceReview(tasks, rows, hashes, "v2")
	practiceApprox(t, got["delta"], -0.15)
	if got["common"] != 6 || got["right_tested"] != 6 || got["single_each"] != 0 || got["missing_scores"] != 0 {
		t.Fatal(got)
	}
	first := []string{"T1", "T2", "T3", "T4", "T5"}
	if !slices.Equal(got["regressions"].([]string), first) || got["regressions_total"] != 6 ||
		!slices.Equal(got["ranges_cross"].([]string), first) || got["ranges_cross_total"] != 6 {
		t.Fatal(got)
	}
}
