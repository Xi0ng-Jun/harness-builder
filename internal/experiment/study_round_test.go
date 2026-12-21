package experiment

import (
	"errors"
	"testing"
	"time"
)

func TestStudyRecoverWithoutGateway(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		data   Object
		reason any
	}{
		{"delivery_checked", Object{"outcome": "passed", "version": "v1"}, nil},
		{"workflow_finished", Object{"reached": false, "reason": "access check failed"}, "access check failed"},
		{"study_round", Object{"name": "r001"}, expired.Error()},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			// Deliberately omit the plan: recovery must not start a gateway.
			s := studySession(nil, t.TempDir())
			s.Deadline = time.Unix(1, 0)
			studyStatusTestAppend(t, s.Log, studyStatusTestEntry(t, tc.kind, tc.data))
			for range 2 {
				h, err := s.studyLog()
				if err != nil {
					t.Fatal(err)
				}
				if err = s.finishRound(t.Context(), h); err != nil {
					t.Fatal(err)
				}
			}
			h, err := s.studyLog()
			if err != nil {
				t.Fatal(err)
			}
			outcome := h.last["round_outcome"]
			if len(h.records) != 2 || outcome["reason"] != tc.reason || (outcome["delivery"] != nil) != (tc.reason == nil) {
				t.Fatalf("unexpected recovery: %#v", h.records)
			}
		})
	}
}

func TestStudyWriterLock(t *testing.T) {
	root := t.TempDir()
	first, second := studySession(nil, root), studySession(nil, root)
	defer first.Close()
	defer second.Close()
	if err := first.lockFiles(true, "study.lock"); err != nil {
		t.Fatal(err)
	}
	if err := second.lockFiles(true, "study.lock"); !errors.Is(err, busy) {
		t.Fatalf("second writer: %v", err)
	}
	if locked, err := studyStatusBusy(root); err != nil || !locked {
		t.Fatalf("reader missed active writer: %v", err)
	}
	first.Close()
	if err := second.lockFiles(true, "study.lock"); err != nil {
		t.Fatal(err)
	}
}
