package experiment

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
)

func TestRejectCandidateBeforeSave(t *testing.T) {
	d := sharingDeveloper(t)
	d.Plan.Session.Sides = map[string]string{"a": "practice", "b": "exam"}
	d.Plan.Inputs = Object{"limits": Object{"run_seconds": 30.0}}
	for _, seconds := range []any{true, "3", 0, -1, json.Number("30.01"), math.NaN(), math.Inf(1)} {
		_, err := d.operate("run", Object{"task": "a", "seconds": seconds, "harness": "harness"})
		if err == nil || !strings.Contains(err.Error(), "time limit") {
			t.Fatalf("seconds %v: %v", seconds, err)
		}
	}
	for _, args := range []Object{{"version": "v0", "harness": "harness"}, {"version": "../v0"}, {"version": nil}, {"harness": "candidates/../harness"}, {"harness": "/private"}} {
		if _, err := d.operate("save", args); err == nil {
			t.Fatal(args)
		}
	}
	d.batches = map[string]*practiceBatch{}
	for _, tasks := range []any{[]any{}, []any{"a", "a"}, []any{"a", "b"}, []any{true}, "a"} {
		_, err := d.request(d.ctx, "b1", "run-many", Object{"tasks": tasks, "version": "v0"})
		if err == nil || !strings.Contains(err.Error(), "distinct practice") {
			t.Fatal(tasks, err)
		}
	}
	for _, row := range batchRecoveryRecords(t, d.State) {
		if row.kind == "harness_saved" || row.kind == "batch_queued" || row.kind == "delivery_designated" {
			t.Fatal(row)
		}
	}
}

func TestStoppedBatchDoesNotStart(t *testing.T) {
	d := sharingDeveloper(t)
	var cancel context.CancelFunc
	d.stopping, cancel = context.WithCancel(t.Context())
	cancel()
	d.slots = make(chan struct{}, 2)
	children := []any{Object{"task": "a", "id": "c1"}, Object{"task": "b", "id": "c2"}, Object{"task": "c", "id": "c3"}}
	result, err := d.runBatch(Object{"id": "b1", "version": "v0", "children": children})
	expOK(t, err)
	for i, row := range result["children"].([]any) {
		if row.(Object)["status"] != "not_started" || row.(Object)["id"] != children[i].(Object)["id"] {
			t.Fatal(row)
		}
	}
	receipt, err := d.waitBatch(d.ctx, Object{"id": "b1"})
	expOK(t, err)
	sameJSON(t, receipt, result)
	if len(d.slots) != 0 {
		t.Fatal("leaked practice slot")
	}
}

func TestArbitraryPracticePair(t *testing.T) {
	p := practiceLog{hashes: map[string]string{"v0": "v0-hash", "v1": "v1-hash", "v2": "v2-hash"}, rows: []Object{
		practiceTestRow(t, "a", "v1", 0.75, "a1", nil), practiceTestRow(t, "a", "v2", 0.25, "a2", nil),
		practiceTestRow(t, "b", "v0", 1, "b0", nil), practiceTestRow(t, "b", "v2", 1, "b2", Object{"status": "aborted"}),
	}}
	tasks := []string{"a", "b", "c"}
	pair := p.compare(tasks, "v1", "v2", false)
	practiceApprox(t, pair["delta"], -0.5)
	sameJSON(t, pair["unverified"], []string{"b"})
	sameJSON(t, pair["regressions"], []string{"a"})
	review := p.compare(tasks, "v2", "v1", true)
	practiceApprox(t, review["delta"], 0.5)
	sameJSON(t, review["unverified"], []string{"b", "c"})
	sameJSON(t, review["excluded"], Object{"b": Object{"v2": Object{"aborted": []string{"b2"}}}})
	sameJSON(t, review["other_version_runs"], Object{"b": Object{"v0": []string{"b0"}}})
}
