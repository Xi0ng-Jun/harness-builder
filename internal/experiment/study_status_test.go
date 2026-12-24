package experiment

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"harness-builder/internal/ledger"
)

func studyStatusTestEntry(t *testing.T, kind string, data Object) ledger.Entry {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return ledger.Entry{Kind: kind, Data: raw}
}

func studyStatusTestAppend(t *testing.T, dir string, entries ...ledger.Entry) {
	t.Helper()
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Append(dir, entries); err != nil {
		t.Fatal(err)
	}
}

func studyStatusTestHead(t *testing.T, dir string) string {
	t.Helper()
	var hash string
	if _, err := ledger.Read(dir, func(record ledger.Record) error {
		hash = record.Hash
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return hash
}

func studyStatusTestJSON(t *testing.T, got, want any) {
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

func studyStatusTestMarker(spec Object) Object {
	marker := Object{}
	for key, value := range spec {
		marker[key] = value
	}
	marker["registration"] = "plan-1"
	return marker
}

func studyStatusTestBaselineEvents(t *testing.T, score any, run string) []ledger.Entry {
	t.Helper()
	return []ledger.Entry{
		studyStatusTestEntry(t, "run_finished", Object{"area": "dev", "pool": "baseline", "task": "p1", "run": run + "1", "invalid": Object{"verdict": "valid"}, "score": score}),
		studyStatusTestEntry(t, "run_finished", Object{"area": "dev", "pool": "baseline", "task": "p2", "run": run + "2", "invalid": Object{"verdict": "valid"}}),
		studyStatusTestEntry(t, "run_finished", Object{"area": "dev", "pool": "baseline", "task": "p3", "run": run + "3", "invalid": Object{"verdict": "valid"}, "score": 0}),
		studyStatusTestEntry(t, "baseline_run", Object{"area": "dev", "task": "p1", "run": run + "1", "repeat": 1, "invalid": "valid"}),
		studyStatusTestEntry(t, "baseline_run", Object{"area": "dev", "task": "p2", "run": run + "2", "repeat": 1, "invalid": "valid"}),
		studyStatusTestEntry(t, "baseline_run", Object{"area": "dev", "task": "p3", "run": run + "3", "repeat": 1, "invalid": "valid"}),
	}
}

func TestStudyStatusCheckDoesNotImplyBaseline(t *testing.T) {
	root := t.TempDir()
	spec := Object{"name": "r001", "method": "research-v2"}
	reg := Object{"plan_id": "plan-1", "rounds": []any{spec}}
	studyStatusTestAppend(t, filepath.Join(root, "ledger"), studyStatusTestEntry(t, "study_registered", reg))
	dir := filepath.Join(root, "rounds/r001/ledger")
	studyStatusTestAppend(t, dir, studyStatusTestEntry(t, "study_round", studyStatusTestMarker(spec)),
		studyStatusTestEntry(t, "check_finished", Object{"ok": true}))
	check := func(want string) {
		t.Helper()
		status, err := StudyStatus(root)
		if err != nil {
			t.Fatal(err)
		}
		if got := status["rounds"].([]any)[0].(Object)["phase"]; got != want {
			t.Fatalf("phase = %v, want %s", got, want)
		}
	}
	check("setup")
	studyStatusTestAppend(t, dir, studyStatusTestEntry(t, "run_started", Object{"area": "dev", "pool": "baseline"}))
	check("baseline")
}

func TestStudyStatusDevelopmentBaselineAndBusy(t *testing.T) {
	root := t.TempDir()
	spec1 := Object{"name": "r001", "method": "research-v2", "arm": "fresh", "pair": 1}
	spec2 := Object{"name": "r002", "method": "research-v2", "arm": "inherited", "pair": 1}
	registration := Object{"plan_id": "plan-1", "rounds": []any{spec1, spec2}}
	studyStatusTestAppend(t, filepath.Join(root, "ledger"), studyStatusTestEntry(t, "study_registered", registration))

	round1 := filepath.Join(root, "rounds/r001/ledger")
	entries := []ledger.Entry{
		studyStatusTestEntry(t, "study_round", studyStatusTestMarker(spec1)),
		studyStatusTestEntry(t, "split_locked", Object{"split": Object{"practice": []any{"p1", "p2", "p3"}}}),
	}
	entries = append(entries, studyStatusTestBaselineEvents(t, 1, "b")...)
	entries = append(entries,
		studyStatusTestEntry(t, "dev_session_started", Object{"session": "s1", "researcher": "r0"}),
		studyStatusTestEntry(t, "run_finished", Object{"area": "dev", "pool": "dev", "task": "p1", "run": "t1", "usage": Object{"requests": 2}}),
		studyStatusTestEntry(t, "dev_session_finished", Object{"session": "s1", "seconds": 3, "usage": Object{"requests": 4, "in_flight_at_close": 1}, "agent_result": Object{"seconds": 2.5, "timed_out": true}}),
		studyStatusTestEntry(t, "dev_session_started", Object{"session": "s2"}),
		studyStatusTestEntry(t, "dev_session_finished", Object{"session": "s2", "seconds": 0, "usage": Object{"requests": 0}, "agent_result": Object{"seconds": 0, "timed_out": false}}),
	)
	studyStatusTestAppend(t, round1, entries...)

	round2 := filepath.Join(root, "rounds/r002/ledger")
	entries = []ledger.Entry{
		studyStatusTestEntry(t, "study_round", studyStatusTestMarker(spec2)),
		studyStatusTestEntry(t, "split_locked", Object{"split": Object{"practice": []any{"p1", "p2", "p3"}}}),
	}
	entries = append(entries, studyStatusTestBaselineEvents(t, 0, "c")...)
	entries = append(entries, studyStatusTestEntry(t, "dev_session_started", Object{"session": "s1"}))
	studyStatusTestAppend(t, round2, entries...)

	status, err := StudyStatus(root)
	if err != nil {
		t.Fatal(err)
	}
	if status["busy"] != false || status["total"] != 2 || status["finished"] != 0 || status["delivered"] != 0 || status["next_action"] != "run" || status["exam"] != nil {
		t.Fatalf("unexpected status: %#v", status)
	}
	rows := status["rounds"].([]any)
	first := rows[0].(Object)
	if first["phase"] != "development" || first["seconds"] != 3.0 || first["requests"] != 6 || first["in_flight_at_close"] != 1 || first["arm"] != "fresh" {
		t.Fatalf("unexpected first row: %#v", first)
	}
	studyStatusTestJSON(t, first["launched"], []string{"r0"})
	studyStatusTestJSON(t, first["timeouts"], []any{Object{"session": "s1", "agent_seconds": 2.5, "seconds": 3}})
	studyStatusTestJSON(t, first["no_request_sessions"], []string{"s2"})
	studyStatusTestJSON(t, first["baseline_scores"], Object{"p1": 1, "p2": nil, "p3": 0})
	studyStatusTestJSON(t, status["baseline_comparison"], []any{Object{"pair": 1, "different": []string{"p1"}, "unavailable": []string{"p2"}}})

	lockPath := filepath.Join(root, "study.lock")
	if err := os.WriteFile(lockPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	unlocked, err := StudyStatus(root)
	if err != nil || unlocked["busy"] != false {
		t.Fatalf("unlocked lock reported busy: %#v, %v", unlocked, err)
	}
	file, err := os.OpenFile(lockPath, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	locked, err := StudyStatus(root)
	if err != nil || locked["busy"] != true || locked["next_action"] != "status" {
		t.Fatalf("locked study not reported busy: %#v, %v", locked, err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(lockPath); err != nil {
		t.Fatal(err)
	}
	after, err := StudyStatus(root)
	if err != nil || after["busy"] != false {
		t.Fatalf("missing lock reported busy: %#v, %v", after, err)
	}
	if _, err := os.Lstat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("status created study.lock: %v", err)
	}
}

func TestStudyStatusRejectsInvalidPathsAndRecords(t *testing.T) {
	t.Run("missing root is not created", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "missing")
		if _, err := StudyStatus(root); err == nil {
			t.Fatal("accepted missing study")
		}
		if _, err := os.Lstat(root); !os.IsNotExist(err) {
			t.Fatalf("status created root: %v", err)
		}
	})
	t.Run("noncanonical round name", func(t *testing.T) {
		root := t.TempDir()
		spec := Object{"name": "../r001", "method": "default"}
		studyStatusTestAppend(t, filepath.Join(root, "ledger"), studyStatusTestEntry(t, "study_registered", Object{"plan_id": "plan-1", "rounds": []any{spec}}))
		if _, err := StudyStatus(root); err == nil {
			t.Fatal("accepted noncanonical round name")
		}
	})
	t.Run("round ledger symlink", func(t *testing.T) {
		root := t.TempDir()
		spec := Object{"name": "r001", "method": "default"}
		studyStatusTestAppend(t, filepath.Join(root, "ledger"), studyStatusTestEntry(t, "study_registered", Object{"plan_id": "plan-1", "rounds": []any{spec}}))
		source := t.TempDir()
		studyStatusTestAppend(t, filepath.Join(source, "ledger"), studyStatusTestEntry(t, "study_round", studyStatusTestMarker(spec)))
		round := filepath.Join(root, "rounds/r001")
		if err := os.MkdirAll(round, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(source, "ledger"), filepath.Join(round, "ledger")); err != nil {
			t.Fatal(err)
		}
		if _, err := StudyStatus(root); err == nil || !strings.Contains(err.Error(), "Missing or invalid round ledger") {
			t.Fatalf("accepted round ledger symlink: %v", err)
		}
	})
	t.Run("ledger symlink", func(t *testing.T) {
		root := t.TempDir()
		target := filepath.Join(t.TempDir(), "ledger")
		studyStatusTestAppend(t, target, studyStatusTestEntry(t, "study_registered", Object{"plan_id": "plan-1", "rounds": []any{Object{"name": "r001", "method": "default"}}}))
		if err := os.Symlink(target, filepath.Join(root, "ledger")); err != nil {
			t.Fatal(err)
		}
		if _, err := StudyStatus(root); err == nil || !strings.Contains(err.Error(), "Study not registered") {
			t.Fatalf("accepted ledger symlink: %v", err)
		}
	})
	t.Run("marker mismatch", func(t *testing.T) {
		root := t.TempDir()
		spec := Object{"name": "r001", "method": "default"}
		studyStatusTestAppend(t, filepath.Join(root, "ledger"), studyStatusTestEntry(t, "study_registered", Object{"plan_id": "plan-1", "rounds": []any{spec}}))
		marker := studyStatusTestMarker(spec)
		marker["registration"] = "other"
		studyStatusTestAppend(t, filepath.Join(root, "rounds/r001/ledger"), studyStatusTestEntry(t, "study_round", marker))
		if _, err := StudyStatus(root); err == nil || !strings.Contains(err.Error(), "Round registration mismatch") {
			t.Fatalf("accepted wrong marker: %v", err)
		}
	})
	t.Run("head mismatch", func(t *testing.T) {
		root := t.TempDir()
		spec := Object{"name": "r001", "method": "default"}
		studyStatusTestAppend(t, filepath.Join(root, "ledger"),
			studyStatusTestEntry(t, "study_registered", Object{"plan_id": "plan-1", "rounds": []any{spec}}),
			studyStatusTestEntry(t, "round_finished", Object{"name": "r001", "head": "wrong"}))
		studyStatusTestAppend(t, filepath.Join(root, "rounds/r001/ledger"),
			studyStatusTestEntry(t, "study_round", studyStatusTestMarker(spec)),
			studyStatusTestEntry(t, "round_outcome", Object{"delivery": nil, "reason": "test"}))
		if _, err := StudyStatus(root); err == nil || !strings.Contains(err.Error(), "Finished round has changed") {
			t.Fatalf("accepted wrong head: %v", err)
		}
	})
	t.Run("malformed payloads do not panic", func(t *testing.T) {
		root := t.TempDir()
		spec := Object{"name": "r001", "method": "default"}
		studyStatusTestAppend(t, filepath.Join(root, "ledger"), studyStatusTestEntry(t, "study_registered", Object{"plan_id": "plan-1", "rounds": []any{spec}}))
		studyStatusTestAppend(t, filepath.Join(root, "rounds/r001/ledger"),
			studyStatusTestEntry(t, "study_round", studyStatusTestMarker(spec)),
			studyStatusTestEntry(t, "dev_session_finished", Object{"session": "s1", "seconds": "bad", "usage": nil}))
		if _, err := StudyStatus(root); err == nil {
			t.Fatal("accepted malformed development duration")
		}
	})
}

func TestStudyStatusSealedExamState(t *testing.T) {
	root := t.TempDir()
	spec := Object{"name": "r001", "method": "default"}
	registration := Object{"plan_id": "plan-1", "rounds": []any{spec}}
	studyStatusTestAppend(t, filepath.Join(root, "ledger"), studyStatusTestEntry(t, "study_registered", registration))
	round := filepath.Join(root, "rounds/r001/ledger")
	studyStatusTestAppend(t, round,
		studyStatusTestEntry(t, "study_round", studyStatusTestMarker(spec)),
		studyStatusTestEntry(t, "round_outcome", Object{"delivery": nil, "reason": "test"}))
	source := Object{
		"name": "r001", "method": "default", "delivery": false, "reason": "test", "head": studyStatusTestHead(t, round),
		"seconds": 1.5, "costs": Object{"development": Object{"total": Object{"requests": 7}}},
	}
	start := Object{
		"exam": "x0001", "objects": []any{Object{"name": "baseline"}}, "tasks": []any{"e1"},
		"settings": Object{"invalid_reruns": 1},
	}
	sealed := Object{"registration": "plan-1", "start": start, "rounds": []any{source}, "runs": 3, "max_runs": 6}
	studyStatusTestAppend(t, filepath.Join(root, "ledger"),
		studyStatusTestEntry(t, "round_finished", Object{"name": "r001", "head": source["head"]}),
		studyStatusTestEntry(t, "study_sealed", sealed),
		studyStatusTestEntry(t, "study_exam_approved", Object{"plan_id": "sealed-1", "start": start}),
		studyStatusTestEntry(t, "exam_started", start),
		studyStatusTestEntry(t, "exam_run", Object{"exam": "x0001", "repeat": 1, "task": "e1", "object": "baseline", "outcome": "invalid", "attempt": 1}),
		studyStatusTestEntry(t, "exam_run", Object{"exam": "x0001", "repeat": 1, "task": "e1", "object": "baseline", "outcome": "invalid", "attempt": 2}))

	status, err := StudyStatus(root)
	if err != nil {
		t.Fatal(err)
	}
	if status["finished"] != 1 || status["delivered"] != 0 || status["next_action"] != "exam" {
		t.Fatalf("unexpected running exam status: %#v", status)
	}
	studyStatusTestJSON(t, status["exam"], Object{"finished": 1, "total": 3, "attempts": 2})
	row := status["rounds"].([]any)[0].(Object)
	if row["phase"] != "undelivered" || row["score"] != nil {
		t.Fatalf("unexpected sealed row: %#v", row)
	}
	studyStatusTestJSON(t, row["seconds"], 1.5)
	studyStatusTestJSON(t, row["requests"], 7)

	end := Object{
		"exam": "x0001", "changed_since_start": false,
		"results": Object{
			"baseline": Object{"without_valid_run": []any{Object{"task": "e1", "repeat": 1}}},
			"r001":     Object{"aggregate": 0.75, "without_valid_run": []any{}},
		},
	}
	studyStatusTestAppend(t, filepath.Join(root, "ledger"), studyStatusTestEntry(t, "exam_closed", end))
	closed, err := StudyStatus(root)
	if err != nil {
		t.Fatal(err)
	}
	if closed["next_action"] != "results" {
		t.Fatalf("unexpected closed status: %#v", closed)
	}
	studyStatusTestJSON(t, closed["exam"], Object{"finished": 1, "total": 3, "attempts": 2, "baseline_missing": []any{Object{"task": "e1", "repeat": 1}}})
	if closed["rounds"].([]any)[0].(Object)["score"] != nil {
		t.Fatalf("closed exam recorded a score: %#v", closed["rounds"])
	}

	studyStatusTestAppend(t, filepath.Join(root, "ledger"), studyStatusTestEntry(t, "exam_finished", end))
	finished, err := StudyStatus(root)
	if err != nil {
		t.Fatal(err)
	}
	studyStatusTestJSON(t, finished["exam"], Object{"finished": 1, "total": 3, "attempts": 2, "baseline_missing": []any{Object{"task": "e1", "repeat": 1}}})
	studyStatusTestJSON(t, finished["rounds"].([]any)[0].(Object)["score"], 0.75)
}
