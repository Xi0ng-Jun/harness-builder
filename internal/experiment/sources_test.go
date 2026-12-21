package experiment

import (
	"path/filepath"
	"testing"
)

func sourcesSession(state string) *Session {
	return &Session{Log: filepath.Join(state, "ledger")}
}

func sourcesSplit(t *testing.T) Object {
	return Object{"split": Object{"practice": []any{"D01", "D02"}, "exam": []any{"E01"}, "groups": Object{}}}
}

func sourcesRun(task, run, version, pool string, extra Object) Object {
	data := Object{
		"area": "dev", "pool": pool, "task": task, "run": run, "version": version,
		"invalid": Object{"verdict": "valid"}, "shortened": false, "score": 0.5,
		"score_result": Object{"exit_code": 0, "timed_out": false, "seconds": 1},
	}
	for key, value := range extra {
		data[key] = value
	}
	return data
}

func sourcesFails(t *testing.T, s *Session, ids any, what string) {
	if got, err := s.experienceSources(ids); err == nil {
		t.Fatalf("%s: got %v", what, got)
	}
}

func TestExperienceSourcesRunScoreEnterAndOrder(t *testing.T) {
	state := expState(t)
	expAppend(t, state,
		expEntry(t, "split_locked", sourcesSplit(t)),
		expEntry(t, "run_finished", sourcesRun("D01", "r1", "v1", "dev", Object{
			"prediction": Object{"outcome": "pass"},
		})),
		expEntry(t, "score_finished", Object{
			"area": "dev", "task": "D02", "score": "s1",
			"score_result": Object{"exit_code": 1, "timed_out": true},
		}),
		expEntry(t, "enter_finished", Object{
			"area": "dev", "task": "D01", "enter": "e1",
			"enter_result": Object{"exit_code": 0, "timed_out": false},
			"prediction":   Object{"outcome": "blocked"},
		}),
		expEntry(t, "run_finished", sourcesRun("D02", "r2", "v0", "baseline", Object{
			"score": nil, "invalid": Object{"verdict": "no_condition"},
		})),
	)
	s := sourcesSession(state)
	got, err := s.experienceSources([]any{"e1", "r2", "r1", "s1"})
	expOK(t, err)
	sameJSON(t, got, []any{
		Object{"id": "e1", "record": 3, "task": "D01", "kind": "enter", "exit_code": 0, "timed_out": false, "outcome": "blocked"},
		Object{"id": "r2", "record": 4, "task": "D02", "kind": "run", "version": "v0", "verdict": "no_condition", "shortened": false, "score": nil, "exit_code": 0, "timed_out": false},
		Object{"id": "r1", "record": 1, "task": "D01", "kind": "run", "version": "v1", "verdict": "valid", "shortened": false, "score": 0.5, "exit_code": 0, "timed_out": false, "outcome": "pass"},
		Object{"id": "s1", "record": 2, "task": "D02", "kind": "score", "exit_code": 1, "timed_out": true},
	})

	// Missing optional run fields remain explicit nulls, and no result omits exit fields.
	expAppend(t, state, expEntry(t, "run_finished", Object{
		"area": "dev", "pool": "dev", "task": "D01", "run": "r3", "version": "v2",
		"invalid": Object{"verdict": "valid"},
	}))
	got, err = s.experienceSources([]any{"r3"})
	expOK(t, err)
	sameJSON(t, got, []any{
		Object{"id": "r3", "record": 5, "task": "D01", "kind": "run", "version": "v2", "verdict": "valid", "shortened": nil, "score": nil},
	})

	// A later record for the same ID replaces the earlier reference.
	expAppend(t, state, expEntry(t, "score_finished", Object{
		"area": "dev", "task": "D02", "score": "s1",
		"score_result": Object{"exit_code": 2, "timed_out": false},
	}))
	got, err = s.experienceSources([]any{"s1"})
	expOK(t, err)
	sameJSON(t, got, []any{
		Object{"id": "s1", "record": 6, "task": "D02", "kind": "score", "exit_code": 2, "timed_out": false},
	})
}

func TestExperienceSourcesFiltersOutsidePractice(t *testing.T) {
	state := expState(t)
	expAppend(t, state,
		expEntry(t, "split_locked", sourcesSplit(t)),
		expEntry(t, "run_finished", sourcesRun("D01", "exam-area", "v1", "dev", Object{"area": "exam"})),
		expEntry(t, "run_finished", sourcesRun("E01", "exam-task", "v1", "dev", nil)),
		expEntry(t, "run_finished", sourcesRun("D01", "delivery-pool", "v1", "delivery", nil)),
		expEntry(t, "score_finished", Object{"area": "delivery", "task": "D01", "score": "wrong-area", "score_result": Object{"exit_code": 0, "timed_out": false}}),
		expEntry(t, "enter_finished", Object{"area": "dev", "task": "E01", "enter": "wrong-task"}),
		// Malformed outside-practice records are not consulted.
		expEntry(t, "run_finished", Object{"area": "delivery", "task": "D01"}),
		expEntry(t, "run_finished", sourcesRun("D01", "r1", "v1", "dev", nil)),
	)
	s := sourcesSession(state)
	got, err := s.experienceSources([]any{"r1"})
	expOK(t, err)
	sameJSON(t, got, []any{
		Object{"id": "r1", "record": 7, "task": "D01", "kind": "run", "version": "v1", "verdict": "valid", "shortened": false, "score": 0.5, "exit_code": 0, "timed_out": false},
	})
	for _, id := range []string{"exam-area", "exam-task", "delivery-pool", "wrong-area", "wrong-task"} {
		sourcesFails(t, s, []any{id}, "outside-practice "+id)
	}
}

func TestExperienceSourcesRejectsMalformed(t *testing.T) {
	state := expState(t)
	s := sourcesSession(state)
	for _, ids := range []any{nil, "r1", []any{}, []any{1}, []any{"r1", "r1"}, make([]any, 17)} {
		sourcesFails(t, s, ids, "invalid ids")
	}
	expAppend(t, state, expEntry(t, "run_finished", sourcesRun("D01", "r1", "v1", "dev", nil)))
	sourcesFails(t, s, []any{"r1"}, "missing split")

	type sourceCase struct {
		kind string
		data Object
	}
	cases := []struct {
		name    string
		entries []sourceCase
		ids     []any
	}{
		{"split not object", []sourceCase{{"split_locked", Object{"split": "bad"}}}, []any{"r1"}},
		{"practice not list", []sourceCase{{"split_locked", Object{"split": Object{"practice": "D01"}}}}, []any{"r1"}},
		{"practice not strings", []sourceCase{{"split_locked", Object{"split": Object{"practice": []any{1}}}}}, []any{"r1"}},
		{"missing split with matching id", []sourceCase{{"run_finished", sourcesRun("D01", "r1", "v1", "dev", nil)}}, []any{"r1"}},
		{"missing run id", []sourceCase{{"split_locked", sourcesSplit(t)}, {"run_finished", Object{"area": "dev", "pool": "dev", "task": "D01", "version": "v1", "invalid": Object{"verdict": "valid"}}}}, []any{"r1"}},
		{"missing run version", []sourceCase{{"split_locked", sourcesSplit(t)}, {"run_finished", Object{"area": "dev", "pool": "dev", "task": "D01", "run": "r1", "invalid": Object{"verdict": "valid"}}}}, []any{"r1"}},
		{"missing run invalid", []sourceCase{{"split_locked", sourcesSplit(t)}, {"run_finished", Object{"area": "dev", "pool": "dev", "task": "D01", "run": "r1", "version": "v1"}}}, []any{"r1"}},
		{"missing run verdict", []sourceCase{{"split_locked", sourcesSplit(t)}, {"run_finished", Object{"area": "dev", "pool": "dev", "task": "D01", "run": "r1", "version": "v1", "invalid": Object{}}}}, []any{"r1"}},
		{"bad result", []sourceCase{{"split_locked", sourcesSplit(t)}, {"score_finished", Object{"area": "dev", "task": "D01", "score": "s1", "score_result": "bad"}}}, []any{"s1"}},
		{"result missing fields", []sourceCase{{"split_locked", sourcesSplit(t)}, {"enter_finished", Object{"area": "dev", "task": "D01", "enter": "e1", "enter_result": Object{"exit_code": 0}}}}, []any{"e1"}},
		{"bad prediction", []sourceCase{{"split_locked", sourcesSplit(t)}, {"run_finished", sourcesRun("D01", "r1", "v1", "dev", Object{"prediction": Object{}})}}, []any{"r1"}},
		{"missing requested", []sourceCase{{"split_locked", sourcesSplit(t)}, {"run_finished", sourcesRun("D01", "r1", "v1", "dev", nil)}}, []any{"missing"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := expState(t)
			for _, entry := range tc.entries {
				expAppend(t, state, expEntry(t, entry.kind, entry.data))
			}
			sourcesFails(t, sourcesSession(state), tc.ids, tc.name)
		})
	}
}
