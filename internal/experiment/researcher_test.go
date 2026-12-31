package experiment

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func revisionDeveloper(t *testing.T) *developer {
	t.Helper()
	d := sharingDeveloper(t)
	d.dir = filepath.Join(d.State, "s1")
	expOK(t, os.Mkdir(d.dir, 0700))
	expOK(t, os.Mkdir(d.workspace, 0700))
	expOK(t, d.prepareResearcher())
	return d
}

func TestResearcherSelectionAndRollback(t *testing.T) {
	d := revisionDeveloper(t)
	for _, args := range []Object{
		{"action": "use", "version": "v0"}, {"action": "use", "version": "r1"},
		{"action": "save", "guide": strings.Repeat("x", 32769)}, {"action": "save", "guide": "x", "other": true},
		{"action": "restore", "version": "r0", "to": "harness/notes"},
	} {
		if _, err := d.operate("researcher", args); err == nil {
			t.Fatal(args)
		}
	}
	if _, err := os.Lstat(filepath.Join(d.workspace, "researcher/GUIDE.md")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for i, v := range []string{"r1", "r2"} {
		row, err := d.operate("researcher", Object{"action": "save", "guide": v})
		expOK(t, err)
		if row["version"] != v {
			t.Fatal(i, row)
		}
	}
	use := func(v string) {
		t.Helper()
		_, err := d.operate("researcher", Object{"action": "use", "version": v})
		expOK(t, err)
	}
	use("r1")
	if d.researcher != "r0" {
		t.Fatal("running revision switched in place")
	}
	expOK(t, d.prepareResearcher())
	if d.researcher != "r1" || d.guide != "r1" {
		t.Fatal(d.researcher, d.guide)
	}
	for _, tc := range []struct {
		code     int
		timedOut bool
		calls    int64
		want     bool
	}{
		{0, false, 0, true}, {0, false, 1, false}, {1, false, 2, true}, {1, true, 0, false}, {0, true, 0, false},
	} {
		row, err := d.rollback(tc.code, tc.timedOut, tc.calls)
		expOK(t, err)
		if (row != nil) != tc.want || row != nil && (row["previous"] != "r1" || row["version"] != "r0") {
			t.Fatal(tc, row)
		}
	}
	use("r2")
	row, err := d.rollback(1, false, 0)
	expOK(t, err)
	if row != nil {
		t.Fatal("overwrote explicit choice", row)
	}
	expOK(t, os.Remove(d.researcherPath("r2")+".json"))
	if err := d.prepareResearcher(); err == nil {
		t.Fatal("started with unverified selection")
	}
}

func TestResearchWorkerValidationPrecedesLaunch(t *testing.T) {
	d := revisionDeveloper(t)
	d.workerKey = "unused"
	d.slots = make(chan struct{}, 1)
	for _, args := range []Object{
		{"jobs": []any{}}, {"jobs": "not-an-array"}, {"jobs": []any{"not-an-object"}},
		{"jobs": []any{Object{"brief": "first"}}, "timeout": 0},
		{"jobs": []any{Object{"brief": "first"}}, "unknown": true},
		{"jobs": []any{Object{"brief": "first"}, Object{"brief": "second", "researcher": "r3"}}},
		{"brief": ""}, {"brief": "test", "timeout": 0}, {"brief": "test", "timeout": true},
		{"brief": "test", "researcher": "../r0"}, {"brief": "test", "command": "forbidden"},
	} {
		if _, err := d.operate("worker", args); err == nil {
			t.Fatal(args)
		}
	}
	if _, err := os.Lstat(filepath.Join(d.workspace, "research/workers")); !os.IsNotExist(err) {
		t.Fatal("launched partial batch", err)
	}
}
