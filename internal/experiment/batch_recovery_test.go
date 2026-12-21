package experiment

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
)

type batchRecoveryRecord struct {
	kind string
	data Object
}

func batchRecoveryState(t *testing.T, entries ...ledger.Entry) string {
	t.Helper()
	state := t.TempDir()
	if err := os.Mkdir(filepath.Join(state, "ledger"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Append(filepath.Join(state, "ledger"), entries); err != nil {
		t.Fatal(err)
	}
	return state
}

func batchRecoveryEntry(t *testing.T, kind string, data Object) ledger.Entry {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return ledger.Entry{Kind: kind, Data: raw}
}

func batchRecoveryDeveloper(state string, method Object, practice []string) *developer {
	p := &plan.Plan{Method: method, Project: &project.Project{}}
	p.Project.Tasks.Practice = practice
	return &developer{Runtime: &Runtime{Session: &Session{State: state, Log: filepath.Join(state, "ledger"), Plan: p}}}
}

func batchRecoveryRecords(t *testing.T, state string) []batchRecoveryRecord {
	t.Helper()
	var rows []batchRecoveryRecord
	_, err := ledger.Read(filepath.Join(state, "ledger"), func(r ledger.Record) error {
		decoded, err := identity.Decode(r.Data)
		if err != nil {
			return err
		}
		obj, ok := decoded.(Object)
		if !ok {
			return fmt.Errorf("ledger record %d is not an object", r.Seq)
		}
		rows = append(rows, batchRecoveryRecord{r.Kind, obj})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func TestRecoverBatchesRecoversPendingInOriginalOrder(t *testing.T) {
	children := []any{
		Object{"task": "p1", "id": "b-1"},
		Object{"task": "p2", "id": "b-2"},
		Object{"task": "p3", "id": "b-3"},
	}
	state := batchRecoveryState(t,
		batchRecoveryEntry(t, "op_request", Object{"id": "run-1", "op": "run", "args": Object{"task": "p1"}}),
		batchRecoveryEntry(t, "op_request", Object{"id": "b", "op": "run-many", "args": Object{"version": "v0", "tasks": []any{"p1", "p2", "p3"}}}),
		batchRecoveryEntry(t, "batch_queued", Object{"id": "b", "version": "v0", "hash": "test", "children": children}),
		batchRecoveryEntry(t, "batch_child", Object{"id": "b-1", "task": "p1", "batch": "b", "status": "finished", "run": "r0001", "verdict": "valid", "path": "/tmp/r0001", "score": 0.75}),
		batchRecoveryEntry(t, "batch_child", Object{"id": "b-2", "task": "p2", "batch": "b", "status": "started"}),
	)
	d := batchRecoveryDeveloper(state, Object{"name": "default"}, nil)
	if err := d.recoverBatches(); err != nil {
		t.Fatal(err)
	}
	first := batchRecoveryRecords(t, state)
	if len(first) != 7 {
		t.Fatalf("got %d records: %#v", len(first), first)
	}
	if first[5].kind != "batch_done" || first[6].kind != "op_done" {
		t.Fatalf("unexpected appended records: %#v", first[5:])
	}
	done := first[5].data
	if done["id"] != "b" || done["version"] != "v0" || done["hash"] != "test" {
		t.Fatalf("unexpected batch_done: %#v", done)
	}
	gotChildren, ok := done["children"].([]any)
	if !ok || len(gotChildren) != 3 {
		t.Fatalf("unexpected children: %#v", done["children"])
	}
	wantStatus := []string{"finished", "needs_review", "not_started"}
	for i, want := range wantStatus {
		child, ok := gotChildren[i].(Object)
		if !ok {
			t.Fatalf("child %d is not an object: %#v", i, gotChildren[i])
		}
		if child["id"] != fmt.Sprintf("b-%d", i+1) || child["task"] != fmt.Sprintf("p%d", i+1) ||
			child["batch"] != "b" || child["status"] != want {
			t.Fatalf("child %d: %#v", i, child)
		}
	}
	finished := gotChildren[0].(Object)
	if finished["run"] != "r0001" || finished["verdict"] != "valid" || finished["path"] != "/tmp/r0001" || fmt.Sprint(finished["score"]) != "0.75" {
		t.Fatalf("finished child lost result fields: %#v", finished)
	}
	if _, ok := finished["reason"]; ok {
		t.Fatalf("finished child gained a reason: %#v", finished)
	}
	if got := gotChildren[1].(Object)["reason"]; got != "session interrupted during run" {
		t.Fatalf("started child reason: %#v", got)
	}
	if got := gotChildren[2].(Object)["reason"]; got != "session interrupted before start" {
		t.Fatalf("unstarted child reason: %#v", got)
	}
	opDone := first[6].data
	if opDone["id"] != "b" || opDone["op"] != "run-many" || opDone["ok"] != true || opDone["error"] != nil {
		t.Fatalf("unexpected op_done: %#v", opDone)
	}
	if err := d.recoverBatches(); err != nil {
		t.Fatal(err)
	}
	second := batchRecoveryRecords(t, state)
	if len(second) != len(first) {
		t.Fatalf("recovery is not idempotent: %d != %d", len(second), len(first))
	}
	for _, row := range second {
		if row.kind == "run_started" || row.kind == "run_finished" || row.kind == "run_aborted" {
			t.Fatalf("recovery reran work: %#v", row)
		}
	}
}

func TestRecoverBatchesSkipsCompletedAndAddsFeedback(t *testing.T) {
	state := batchRecoveryState(t,
		batchRecoveryEntry(t, "op_request", Object{"id": "done-batch", "op": "run-many", "args": Object{}}),
		batchRecoveryEntry(t, "batch_queued", Object{"id": "done-batch", "version": "v0", "hash": "h0", "children": []any{Object{"task": "p1", "id": "c0"}}}),
		batchRecoveryEntry(t, "batch_child", Object{"id": "c0", "task": "p1", "batch": "done-batch", "status": "finished", "run": "r0"}),
		batchRecoveryEntry(t, "batch_done", Object{"id": "done-batch", "version": "v0", "hash": "h0", "children": []any{Object{"id": "c0", "task": "p1", "batch": "done-batch", "status": "finished", "run": "r0"}}}),
		batchRecoveryEntry(t, "op_request", Object{"id": "pending", "op": "run-many", "args": Object{}}),
		batchRecoveryEntry(t, "batch_queued", Object{"id": "pending", "version": "v1", "hash": "h1", "children": []any{Object{"task": "p1", "id": "c1"}}}),
		batchRecoveryEntry(t, "batch_child", Object{"id": "c1", "task": "p1", "batch": "pending", "status": "finished", "run": "r1", "verdict": "valid"}),
	)
	d := batchRecoveryDeveloper(state, Object{"name": "research-v2"}, []string{"p1"})
	if err := d.recoverBatches(); err != nil {
		t.Fatal(err)
	}
	rows := batchRecoveryRecords(t, state)
	counts := map[string]int{}
	var pendingDone Object
	closed := map[string]bool{}
	for _, row := range rows {
		counts[row.kind]++
		if row.kind == "batch_done" && row.data["id"] == "pending" {
			pendingDone = row.data
		}
		if row.kind == "op_done" {
			closed[row.data["id"].(string)] = row.data["ok"] == true
		}
	}
	if counts["batch_done"] != 2 {
		t.Fatalf("unexpected batch_done count: %d", counts["batch_done"])
	}
	if counts["op_done"] != 2 || !closed["done-batch"] || !closed["pending"] {
		t.Fatalf("unexpected op_done records: %#v", closed)
	}
	if pendingDone == nil {
		t.Fatal("missing pending batch_done")
	}
	if _, ok := pendingDone["practice_review"].(Object); !ok {
		t.Fatalf("missing feedback on pending batch: %#v", pendingDone)
	}
	if err := d.recoverBatches(); err != nil {
		t.Fatal(err)
	}
	if again := batchRecoveryRecords(t, state); len(again) != len(rows) {
		t.Fatalf("recovery is not idempotent: %d != %d", len(again), len(rows))
	}
}
