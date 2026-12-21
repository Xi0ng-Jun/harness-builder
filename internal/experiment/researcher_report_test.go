package experiment

import (
	"strings"
	"testing"

	"harness-builder/internal/identity"
)

func TestResearcherReportAbsentWithoutSaved(t *testing.T) {
	var r researcherLog
	r.observe("dev_session_started", 1, Object{"session": "s1", "researcher": "r1"})
	r.observe("researcher_selected", 2, Object{"version": "r1", "reason": "private"})
	r.observe("delivery_fallback", 3, Object{"version": "v2"})
	dev := Object{}
	r.report(dev)
	if _, ok := dev["researcher"]; ok {
		t.Fatal(dev)
	}
}

func TestResearcherReportSessionsAndSelections(t *testing.T) {
	var r researcherLog
	r.observe("researcher_saved", 1, Object{"version": "r1", "hash": "h1", "note": "private note"})
	r.observe("researcher_saved", 2, Object{"version": "r2", "hash": "h2"})
	r.observe("dev_session_started", 3, Object{"session": "s1", "researcher": "r1", "brief_sha256": "private"})
	r.observe("dev_session_started", 4, Object{"session": "s2", "researcher": "r2"})
	r.observe("dev_session_started", 5, Object{"session": "s3"})
	r.observe("dev_session_started", 6, Object{"session": "s4", "researcher": "r0"})
	r.observe("dev_session_finished", 7, Object{"session": "s1", "rolled_back": true, "seconds": 12.5,
		"agent_result": Object{"exit_code": 2, "private": "secret"}, "usage": Object{"requests": 7, "private": 1}})
	r.observe("dev_session_finished", 8, Object{"session": "s2", "seconds": 3.0,
		"agent_result": Object{}, "usage": Object{}})
	r.observe("researcher_selected", 9, Object{"version": "r1", "reason": "private rationale"})
	r.observe("researcher_selected", 10, Object{"version": "r2", "reason": "private rationale"})
	r.observe("delivery_fallback", 11, Object{"version": "v1", "hash": "h"})
	r.observe("delivery_fallback", 12, Object{"version": "v2", "hash": "h"})
	dev := Object{}
	r.report(dev)
	want := Object{
		"sessions": []any{
			Object{"session": "s1", "researcher": "r1", "records": []any{3, 7}, "rolled_back": true, "seconds": 12.5, "exit_code": 2, "requests": 7},
			Object{"session": "s2", "researcher": "r2", "records": []any{4, 8}, "rolled_back": false, "seconds": 3.0, "exit_code": nil, "requests": nil},
			Object{"session": "s4", "researcher": "r0", "records": []any{6}},
		},
		"selected":   "r2",
		"versions":   Object{"count": 2, "records": []any{1, 2}},
		"selections": Object{"count": 2, "records": []any{9, 10}},
		"fallback":   "v2",
	}
	sameJSON(t, dev["researcher"], want)
	raw, err := identity.Canonical(dev)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private", "secret", "rationale", "brief_sha256", "hash"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("private detail %q leaked: %s", secret, raw)
		}
	}
}

func TestResearcherReportDefaultsAndLastFinish(t *testing.T) {
	var r researcherLog
	r.observe("researcher_saved", 1, Object{"version": "r1"})
	r.observe("dev_session_started", 2, Object{"session": "s1", "researcher": "r1"})
	r.observe("dev_session_finished", 3, Object{"session": "s1", "rolled_back": true, "seconds": 1, "usage": Object{"requests": 1}})
	r.observe("dev_session_finished", 4, Object{"session": "s1", "seconds": 2, "agent_result": Object{"exit_code": 0}})
	dev := Object{}
	r.report(dev)
	want := Object{
		"sessions": []any{
			Object{"session": "s1", "researcher": "r1", "records": []any{2, 4}, "rolled_back": false, "seconds": 2, "exit_code": 0, "requests": nil},
		},
		"selected":   "r0",
		"versions":   Object{"count": 1, "records": []any{1}},
		"selections": Object{"count": 0, "records": []any{}},
		"fallback":   nil,
	}
	sameJSON(t, dev["researcher"], want)
	if _, err := identity.Canonical(dev); err != nil {
		t.Fatal(err)
	}
}
