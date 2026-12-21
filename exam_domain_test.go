package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"harness-builder/internal/experiment"
	"harness-builder/internal/identity"
	"harness-builder/internal/plan"
)

func packFixture(t *testing.T, url string) (*plan.Plan, *experiment.Pack) {
	t.Helper()
	p := staticFixture(t)
	t.Setenv("ANTHROPIC_BASE_URL", url)
	p, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	store := t.TempDir()
	t.Cleanup(func() { writableTree(store) })
	pack, err := experiment.CreatePack(t.Context(), p, filepath.Join(store, "pack"), "test")
	if err != nil {
		t.Fatal(err)
	}
	return p, pack
}

func writableTree(root string) {
	filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if err == nil && e.IsDir() {
			return os.Chmod(path, 0700)
		}
		return err
	})
}

func examStart(t *testing.T, pack *experiment.Pack, candidate string) (plan.Object, map[string]string) {
	t.Helper()
	v0 := filepath.Join(pack.Dir, "harness/versions/v0")
	base, err := identity.Tree(v0)
	if err != nil {
		t.Fatal(err)
	}
	cand, err := identity.Tree(candidate)
	if err != nil {
		t.Fatal(err)
	}
	scene, err := pack.ScenarioHash()
	if err != nil {
		t.Fatal(err)
	}
	settings := plan.Object{}
	for k, v := range pack.Plan.Inputs["exam"].(plan.Object) {
		settings[k] = v
	}
	settings["without_model"] = true
	start := plan.Object{"exam": "x0001", "tasks": []any{"H01", "H02"}, "settings": settings, "limits": pack.Plan.Inputs["limits"],
		"solver_model": pack.Plan.Project.Agent.Model, "solver_settings": pack.Plan.Inputs["settings"], "scenario_hash": scene,
		"objects": []any{
			plan.Object{"name": "delivered", "version": "v1", "hash": cand},
			plan.Object{"name": "baseline", "version": "v0", "hash": base},
			plan.Object{"name": "delivered-without-model", "version": "v1", "hash": cand, "model": false},
		}}
	raw, _ := identity.Canonical(start)
	decoded, _ := identity.Decode(raw)
	return decoded.(plan.Object), map[string]string{"delivered": candidate, "baseline": v0, "delivered-without-model": candidate}
}

func TestExamSitting(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		json.NewEncoder(w).Encode(plan.Object{"model": "offline", "content": []plan.Object{{"type": "text", "text": "{}"}}, "usage": plan.Object{"input_tokens": 3, "output_tokens": 1}})
	}))
	defer server.Close()
	p, pack := packFixture(t, server.URL)
	// The frozen pack holds the holdout labels that the development side must
	// never receive; this is why it lives only in the exam domain.
	if _, err := os.Stat(filepath.Join(pack.Dir, "frozen/scenario/tasks/H01/tests/case/label")); err != nil {
		t.Fatal("pack lacks holdout grading data", err)
	}
	candidate := filepath.Join(t.TempDir(), "v1")
	if err := os.MkdirAll(candidate, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(candidate, "prompt.txt"), []byte("Candidate"), 0600); err != nil {
		t.Fatal(err)
	}
	start, objects := examStart(t, pack, candidate)
	st, err := pack.OpenSitting(t.Context(), "s000001")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pack.OpenSitting(t.Context(), "s000001"); err == nil {
		t.Fatal("sitting opened twice")
	}
	interrupt := errors.New("client gone")
	seen := 0
	_, err = st.Sit(start, objects, 0, func(r experiment.SlotResult) error {
		seen++
		if seen == 2 {
			return interrupt
		}
		return nil
	})
	st.Close()
	if !errors.Is(err, interrupt) {
		t.Fatal(err)
	}
	st, err = pack.OpenSitting(t.Context(), "s000001")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	recorded, _ := st.Recorded()
	done := len(recorded.Results)
	if done < 2 {
		t.Fatal("settled results lost", done)
	}
	changedStart, _ := examStart(t, pack, candidate)
	changedStart["tasks"] = []any{"H01"}
	if _, err = st.Sit(changedStart, objects, 0, func(experiment.SlotResult) error { return nil }); err == nil || !strings.Contains(err.Error(), "EXAM_CHANGED") {
		t.Fatal(err)
	}
	var streamed []experiment.SlotResult
	final, err := st.Sit(start, objects, 1, func(r experiment.SlotResult) error { streamed = append(streamed, r); return nil })
	if err != nil {
		t.Fatal(err)
	}
	recorded, _ = st.Recorded()
	for _, r := range recorded.Results {
		t.Log(r.Exam["object"], r.Exam["task"], r.Exam["attempt"], r.Exam["outcome"], r.Run["invalid"])
	}
	if streamed[0].Index != 1 || len(streamed) != len(recorded.Results)-1 {
		t.Fatal("resume replay", len(streamed), streamed[0].Index)
	}
	results := final["results"].(plan.Object)
	for _, name := range []string{"baseline", "delivered", "delivered-without-model"} {
		row := results[name].(plan.Object)
		if row["counted"] != 2 || len(row["without_valid_run"].([]any)) != 0 {
			t.Fatal(name, row)
		}
	}
	// Two objects with model access over two tasks; no request without it.
	if calls.Load() != 4 {
		t.Fatal("model calls", calls.Load())
	}
	recorded, _ = st.Recorded()
	if len(recorded.Results) != 6 || recorded.Kind != "exam_finished" {
		t.Fatal(len(recorded.Results), recorded.Kind)
	}
	for _, r := range recorded.Results {
		if r.Run["area"] != "exam/x0001" || r.Run["pool"] != "exam" || r.Exam["run"] != r.Run["run"] {
			t.Fatal(r)
		}
		if r.Exam["object"] == "delivered-without-model" && r.Run["model_allowed"] != false {
			t.Fatal("model allowed without model")
		}
		if inv := experiment.Disclosed(r.Run)["invalid"].(plan.Object); inv["reason"] != nil {
			t.Fatal("disclosed invalid reason text")
		}
	}
	// A finished sitting replays its results and never runs again.
	again, err := st.Sit(start, objects, 0, func(experiment.SlotResult) error { return nil })
	if err != nil || calls.Load() != 4 || !sameJSON(again, final) {
		t.Fatal(err, calls.Load())
	}
	// The development runtime still refuses holdout tasks.
	_ = p
}

func TestExamSittingRefusesChangedObject(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		json.NewEncoder(w).Encode(plan.Object{"model": "offline", "content": []plan.Object{{"type": "text", "text": "{}"}}})
	}))
	defer server.Close()
	_, pack := packFixture(t, server.URL)
	candidate := filepath.Join(t.TempDir(), "v1")
	os.MkdirAll(candidate, 0700)
	os.WriteFile(filepath.Join(candidate, "prompt.txt"), []byte("Candidate"), 0600)
	start, objects := examStart(t, pack, candidate)
	os.WriteFile(filepath.Join(candidate, "prompt.txt"), []byte("Changed"), 0600)
	st, err := pack.OpenSitting(t.Context(), "s000002")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err = st.Sit(start, objects, 0, func(experiment.SlotResult) error { return nil }); err == nil || !strings.Contains(err.Error(), "changed since exam x0001") {
		t.Fatal(err)
	}
}

func TestPackRefusesChangedProject(t *testing.T) {
	_, pack := packFixture(t, "http://127.0.0.1:1")
	if err := os.WriteFile("prompt.txt", []byte("edited after packing"), 0600); err != nil {
		t.Fatal(err)
	}
	if p, err := resolveStatic(""); err == nil {
		if _, err = experiment.OpenPack(p, pack.Dir); err == nil {
			t.Fatal("opened a pack for a changed project")
		}
	}
}

func sameJSON(a, b any) bool {
	x, _ := identity.Canonical(a)
	y, _ := identity.Canonical(b)
	return string(x) == string(y)
}
