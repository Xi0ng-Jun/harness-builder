package experiment

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

func deWriteFiles(t *testing.T, root string, files map[string]string, executable map[string]bool) {
	t.Helper()
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		mode := os.FileMode(0600)
		if executable[name] {
			mode = 0700
		}
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
}

func deEntry(t *testing.T, kind string, data Object) ledger.Entry {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return ledger.Entry{Kind: kind, Data: raw}
}

type deliveryFixture struct {
	state       string
	v0Hash      string
	v1Hash      string
	candidate   string
	report      Object
	facts       reportFacts
	designation int
	checked     int
	manifest    string
}

func deFixture(t *testing.T, candidate string, v0Files, v1Files map[string]string, practice bool) deliveryFixture {
	t.Helper()
	state := t.TempDir()
	if err := os.MkdirAll(filepath.Join(state, "ledger"), 0700); err != nil {
		t.Fatal(err)
	}
	versions := filepath.Join(state, "harness/versions")
	if err := os.MkdirAll(versions, 0700); err != nil {
		t.Fatal(err)
	}
	v0Dir, v1Dir := filepath.Join(versions, "v0"), filepath.Join(versions, "v1")
	for _, dir := range []string{v0Dir, v1Dir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	exec := map[string]bool{"start": true}
	deWriteFiles(t, v0Dir, v0Files, exec)
	deWriteFiles(t, v1Dir, v1Files, exec)
	v0Hash, err := identity.Tree(v0Dir)
	if err != nil {
		t.Fatal(err)
	}
	v1Hash, err := identity.Tree(v1Dir)
	if err != nil {
		t.Fatal(err)
	}
	for version, hash := range map[string]string{"v0": v0Hash, "v1": v1Hash} {
		meta := Object{"version": version, "hash": hash, "note": "test " + version, "created": "2026-01-01T00:00:00+00:00"}
		raw, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(versions, version+".json"), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	manifestHash, err := identity.File(filepath.Join(v1Dir, "MANIFEST.md"))
	if err != nil {
		t.Fatal(err)
	}
	candidateHash := v1Hash
	if candidate == "v0" {
		candidateHash = v0Hash
	}

	entries := []ledger.Entry{}
	add := func(kind string, data Object) int {
		seq := len(entries)
		entries = append(entries, deEntry(t, kind, data))
		return seq
	}
	add("experiment_started", Object{"deadline": time.Now().Add(time.Hour).Unix(), "experiment": Object{"id": "scenario", "seconds": 3600, "development_seconds": 3600}})
	add("split_locked", Object{"split": Object{"practice": []any{"p1", "p2"}, "exam": []any{}, "groups": Object{}}, "hash": strings.Repeat("1", 64)})
	add("scenario", Object{"hash": strings.Repeat("2", 64), "path": filepath.Join(state, "frozen/scenario"),
		"config": Object{"models": Object{"solver": "solver-model", "developer": "dev-model"}, "solver_settings": Object{}, "limits": Object{}, "exam": Object{},
			"split": Object{"practice": []any{"p1", "p2"}, "exam": []any{}}}})
	add("harness_saved", Object{"version": "v0", "hash": v0Hash, "note": "initial harness", "created": "2026-01-01T00:00:00+00:00"})
	add("evaluation_frozen", Object{"program": nil, "snapshot_hash": strings.Repeat("3", 64), "evaluation_id": "eid", "hb_version": "test", "method_id": "method", "protocol": 1, "developer_command": []any{}, "source": state})
	add("plan_accepted", Object{"plan_id": strings.Repeat("4", 64), "target": "deliver", "budget_change": Object{},
		"inputs": Object{"limits": Object{"dev_budget": Object{}, "dev_seconds": 3600, "run_seconds": 60, "run_budget": Object{}},
			"materials": []any{}, "material_files": []any{}, "skills": []any{"analog-failure-diagnosis"}}})
	if practice {
		add("run_finished", Object{"area": "dev", "pool": "baseline", "task": "p1", "run": "b1", "version": "v0", "condition_id": "c", "harness_hash": v0Hash,
			"model_allowed": true, "shortened": false, "invalid": Object{"verdict": "valid"}, "score": 1.0})
		add("run_finished", Object{"area": "dev", "pool": "baseline", "task": "p2", "run": "b2", "version": "v0", "condition_id": "c", "harness_hash": v0Hash,
			"model_allowed": true, "shortened": false, "invalid": Object{"verdict": "valid"}, "score": 1.0})
		add("run_finished", Object{"area": "dev", "pool": "dev", "task": "p1", "run": "d1", "version": candidate, "condition_id": "c", "harness_hash": candidateHash,
			"model_allowed": true, "shortened": false, "invalid": Object{"verdict": "valid"}, "score": 1.0})
		add("run_finished", Object{"area": "dev", "pool": "dev", "task": "p2", "run": "d2", "version": candidate, "condition_id": "c", "harness_hash": candidateHash,
			"model_allowed": true, "shortened": false, "invalid": Object{"verdict": "valid"}, "score": 0.5})
	}
	add("harness_saved", Object{"version": "v1", "hash": v1Hash, "note": "from workspace harness", "created": "2026-01-01T00:10:00+00:00"})
	add("researcher_saved", Object{"version": "r0", "hash": strings.Repeat("5", 64), "note": "original developer", "created": "2026-01-01T00:00:00+00:00"})
	add("researcher_saved", Object{"version": "r1", "hash": strings.Repeat("7", 64), "note": "improved", "created": "2026-01-01T00:05:00+00:00"})
	add("researcher_selected", Object{"version": "r1", "hash": strings.Repeat("7", 64), "previous": "r0"})
	add("experience_saved", Object{"version": "e0", "hash": strings.Repeat("6", 64), "note": "", "created": "2026-01-01T00:05:00+00:00"})
	add("experience_saved", Object{"version": "e1", "hash": strings.Repeat("8", 64), "note": "", "created": "2026-01-01T00:06:00+00:00"})
	add("dev_session_finished", Object{"seconds": 12.5, "agent_result": Object{"timed_out": false, "exit_code": 0}, "usage": Object{"requests": 3, "total_tokens": 100}})
	designation := add("delivery_designated", Object{"version": candidate, "hash": candidateHash})
	checked := add("delivery_checked", Object{"version": candidate, "hash": candidateHash, "designation": designation, "outcome": "passed", "mode": "static",
		"manifest_sha256": manifestHash, "problems": []any{}, "area": nil, "task": nil, "run": nil})
	if _, err := ledger.Append(filepath.Join(state, "ledger"), entries); err != nil {
		t.Fatal(err)
	}
	var facts reportFacts
	report, err := readResults(state, false, &facts)
	if err != nil {
		t.Fatal(err)
	}
	if report["stage"] != "delivered" {
		t.Fatalf("fixture stage = %v, want delivered: %#v", report["stage"], report["delivery"])
	}
	return deliveryFixture{state: state, v0Hash: v0Hash, v1Hash: v1Hash, candidate: candidate, report: report, facts: facts,
		designation: designation, checked: checked, manifest: manifestHash}
}

func deReadJSON(t *testing.T, path string) Object {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	obj, ok := value.(Object)
	if !ok {
		t.Fatalf("%s: expected JSON object, got %T", path, value)
	}
	return obj
}

func deObject(t *testing.T, value any, what string) Object {
	t.Helper()
	obj, ok := value.(Object)
	if !ok {
		t.Fatalf("%s: expected object, got %T (%v)", what, value, value)
	}
	return obj
}

func deNumber(t *testing.T, value any, what string) float64 {
	t.Helper()
	switch v := value.(type) {
	case float64:
		return v
	case int:
		return float64(v)
	case int64:
		return float64(v)
	case json.Number:
		f, err := v.Float64()
		if err == nil {
			return f
		}
	}
	t.Fatalf("%s: expected number, got %T (%v)", what, value, value)
	return 0
}

func deText(t *testing.T, obj Object, key string) string {
	t.Helper()
	value, ok := obj[key].(string)
	if !ok {
		t.Fatalf("%s: expected string, got %T (%v)", key, obj[key], obj[key])
	}
	return value
}

func deStrings(t *testing.T, value any, what string) []string {
	t.Helper()
	if list, ok := value.([]string); ok {
		return append([]string(nil), list...)
	}
	list, ok := value.([]any)
	if !ok {
		t.Fatalf("%s: expected array, got %T (%v)", what, value, value)
	}
	out := make([]string, len(list))
	for i, item := range list {
		text, ok := item.(string)
		if !ok {
			t.Fatalf("%s[%d]: expected string, got %T", what, i, item)
		}
		out[i] = text
	}
	return out
}

func deExpectStrings(t *testing.T, value any, what string, want []string) {
	t.Helper()
	got := deStrings(t, value, what)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
}

func deDirEntries(t *testing.T, dir string) map[string]os.DirEntry {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]os.DirEntry{}
	for _, entry := range entries {
		out[entry.Name()] = entry
		if entry.Type()&os.ModeSymlink != 0 {
			t.Fatalf("%s is a symlink", entry.Name())
		}
		if !entry.IsDir() {
			info, err := entry.Info()
			if err != nil {
				t.Fatal(err)
			}
			if !info.Mode().IsRegular() {
				t.Fatalf("%s is not a regular file", entry.Name())
			}
		}
	}
	return out
}

func deV0Files() map[string]string {
	return map[string]string{
		"MANIFEST.md": "# Manifest\n",
		"start":       "#!/bin/sh\necho v0\n",
		"prompt.txt":  "old prompt\n",
		"remove.txt":  "gone\n",
	}
}

func deV1Files() map[string]string {
	return map[string]string{
		"MANIFEST.md": "# Manifest\n",
		"start":       "#!/bin/sh\necho v1\n",
		"prompt.txt":  "new prompt\n",
		"add.txt":     "added\n",
	}
}

func TestExportDeliveryPackage(t *testing.T) {
	fx := deFixture(t, "v1", deV0Files(), deV1Files(), true)
	before, err := identity.Tree(fx.state)
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(t.TempDir(), "delivery")
	row, err := Export(fx.state, dest)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"schema_version", "stage", "ready", "issues", "next_action", "export", "harness", "readme", "version", "hash", "seq", "files"} {
		if _, ok := row[key]; !ok {
			t.Fatalf("export row lost key %q: %v", key, row)
		}
	}
	if row["version"] != "v1" || row["hash"] != fx.v1Hash || row["seq"] != fx.checked {
		t.Fatalf("export row mismatch: %v", row)
	}
	if _, ok := row["changes"]; !ok {
		t.Fatalf("export row missing changes path: %v", row)
	}
	entries := deDirEntries(t, dest)
	for _, name := range []string{"harness", "README.md", "delivery.json", "evaluation.json", "provenance.json", "changes.patch"} {
		if _, ok := entries[name]; !ok {
			t.Fatalf("missing exported %s in %v", name, entries)
		}
	}
	if len(entries) != 6 {
		t.Fatalf("unexpected exported entries: %v", entries)
	}

	delivery := deReadJSON(t, filepath.Join(dest, "delivery.json"))
	if deNumber(t, delivery["schema_version"], "delivery.schema_version") != 1 || deText(t, delivery, "kind") != "harness_delivery" {
		t.Fatalf("delivery.json header: %v", delivery)
	}
	if deText(t, delivery, "experiment") != fx.report["experiment"] || deText(t, delivery, "version") != "v1" || deText(t, delivery, "hash") != fx.v1Hash {
		t.Fatalf("delivery.json identity: %v", delivery)
	}
	if deText(t, delivery, "entry") != "start" || deText(t, delivery, "rollback") != "restore_original_arguments" {
		t.Fatalf("delivery.json entry/rollback: %v", delivery)
	}
	if !strings.Contains(deText(t, delivery, "usage"), "Pass harness/") {
		t.Fatalf("delivery.json usage: %v", delivery)
	}
	check := deObject(t, delivery["delivery_check"], "delivery_check")
	if check["passed"] != true {
		t.Fatalf("delivery_check not passed: %v", check)
	}
	deExpectStrings(t, check["checks"], "delivery_check.checks", []string{"folder_matches_hash", "manifest_matches_hash"})

	evaluation := deReadJSON(t, filepath.Join(dest, "evaluation.json"))
	if deNumber(t, evaluation["schema_version"], "evaluation.schema_version") != 1 || deText(t, evaluation, "kind") != "evaluation" {
		t.Fatalf("evaluation.json header: %v", evaluation)
	}
	baseline := deObject(t, evaluation["baseline"], "evaluation.baseline")
	candidate := deObject(t, evaluation["candidate"], "evaluation.candidate")
	if deText(t, baseline, "version") != "v0" || deText(t, baseline, "hash") != fx.v0Hash {
		t.Fatalf("evaluation baseline: %v", baseline)
	}
	if deText(t, candidate, "version") != "v1" || deText(t, candidate, "hash") != fx.v1Hash {
		t.Fatalf("evaluation candidate: %v", candidate)
	}
	results := deObject(t, evaluation["results"], "evaluation.results")
	if _, ok := results["reserved"]; ok {
		t.Fatalf("evaluation fabricated reserved results: %v", results)
	}
	if _, ok := results["exam"]; ok {
		t.Fatalf("evaluation fabricated exam results: %v", results)
	}
	practice := deObject(t, results["practice"], "evaluation.results.practice")
	if deNumber(t, practice["n"], "practice.n") != 2 || deNumber(t, practice["mean"], "practice.mean") != 0.75 || deNumber(t, practice["delta"], "practice.delta") != -0.25 {
		t.Fatalf("evaluation practice: %v", practice)
	}
	regressions := evaluation["regressions"].([]any)
	if len(regressions) != 1 {
		t.Fatalf("evaluation regressions: %v", regressions)
	}
	regression := deObject(t, regressions[0], "regressions[0]")
	if deText(t, regression, "task") != "p2" || deNumber(t, regression["baseline"], "regression.baseline") != 1.0 || deNumber(t, regression["candidate"], "regression.candidate") != 0.5 {
		t.Fatalf("evaluation regression row: %v", regression)
	}
	cost := deObject(t, evaluation["cost"], "evaluation.cost")
	if deNumber(t, cost["developer_seconds"], "cost.developer_seconds") != 12.5 || deNumber(t, cost["solver_runs"], "cost.solver_runs") != 4 || deNumber(t, cost["tokens"], "cost.tokens") != 100 {
		t.Fatalf("evaluation cost: %v", cost)
	}
	verification := deObject(t, evaluation["verification"], "evaluation.verification")
	if verification["status"] != "delivery_checked" {
		t.Fatalf("verification status = %v, want delivery_checked", verification["status"])
	}
	deExpectStrings(t, verification["conditions"], "verification.conditions", []string{"delivery check passed"})

	provenance := deReadJSON(t, filepath.Join(dest, "provenance.json"))
	if deNumber(t, provenance["schema_version"], "provenance.schema_version") != 1 {
		t.Fatalf("provenance schema: %v", provenance)
	}
	if deText(t, provenance, "experiment") != fx.report["experiment"] || deText(t, provenance, "version") != "v1" || deText(t, provenance, "harness_hash") != fx.v1Hash {
		t.Fatalf("provenance identity: %v", provenance)
	}
	if deNumber(t, provenance["record"], "provenance.record") != float64(fx.checked) {
		t.Fatalf("provenance record = %v, want %d", provenance["record"], fx.checked)
	}
	deExpectStrings(t, provenance["parents"], "provenance.parents", []string{"v0"})
	researcher := deObject(t, provenance["researcher"], "provenance.researcher")
	if deText(t, researcher, "version") != "r1" || deText(t, researcher, "hash") != strings.Repeat("7", 64) {
		t.Fatalf("provenance researcher: %v", researcher)
	}
	inputs := deObject(t, provenance["inputs"], "provenance.inputs")
	deExpectStrings(t, inputs["experience"], "inputs.experience", []string{"e0", "e1"})
	deExpectStrings(t, inputs["skills"], "inputs.skills", []string{"analog-failure-diagnosis"})
	diff := deObject(t, provenance["diff"], "provenance.diff")
	deExpectStrings(t, diff["added"], "diff.added", []string{"add.txt"})
	deExpectStrings(t, diff["changed"], "diff.changed", []string{"prompt.txt", "start"})
	deExpectStrings(t, diff["removed"], "diff.removed", []string{"remove.txt"})

	patchRaw, err := os.ReadFile(filepath.Join(dest, "changes.patch"))
	if err != nil {
		t.Fatal(err)
	}
	patch := string(patchRaw)
	for _, want := range []string{"--- add.txt", "+++ add.txt", "+added", "--- prompt.txt", "-old prompt", "+new prompt", "--- remove.txt", "-gone", "--- start", "+echo v1"} {
		if !strings.Contains(patch, want) {
			t.Fatalf("changes.patch missing %q:\n%s", want, patch)
		}
	}
	if strings.Index(patch, "--- add.txt") > strings.Index(patch, "--- prompt.txt") || strings.Index(patch, "--- prompt.txt") > strings.Index(patch, "--- remove.txt") || strings.Index(patch, "--- remove.txt") > strings.Index(patch, "--- start") {
		t.Fatalf("changes.patch is not in sorted path order:\n%s", patch)
	}

	// A second export of the same read-only state is byte-for-byte deterministic.
	dest2 := filepath.Join(t.TempDir(), "delivery")
	if _, err := Export(fx.state, dest2); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"delivery.json", "evaluation.json", "provenance.json", "changes.patch"} {
		a, err := os.ReadFile(filepath.Join(dest, name))
		if err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(filepath.Join(dest2, name))
		if err != nil {
			t.Fatal(err)
		}
		if string(a) != string(b) {
			t.Fatalf("%s differs between exports:\n%s\n---\n%s", name, a, b)
		}
	}

	// Non-empty and overlapping destinations are still refused.
	if _, err := Export(fx.state, dest); err == nil {
		t.Fatal("non-empty export directory was accepted")
	}
	if _, err := Export(fx.state, filepath.Join(fx.state, "nested")); err == nil {
		t.Fatal("overlapping export directory was accepted")
	}
	after, err := identity.Tree(fx.state)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatal("Export modified experiment state")
	}
}

func TestExportWithoutParentOmitsChangesPatch(t *testing.T) {
	fx := deFixture(t, "v0", deV0Files(), deV1Files(), false)
	dest := filepath.Join(t.TempDir(), "delivery")
	row, err := Export(fx.state, dest)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := row["changes"]; ok {
		t.Fatalf("v0 export should not have a changes path: %v", row)
	}
	entries := deDirEntries(t, dest)
	if _, ok := entries["changes.patch"]; ok {
		t.Fatal("v0 export wrote changes.patch without a parent")
	}
	provenance := deReadJSON(t, filepath.Join(dest, "provenance.json"))
	deExpectStrings(t, provenance["parents"], "parents", []string{})
	diff := deObject(t, provenance["diff"], "diff")
	deExpectStrings(t, diff["added"], "diff.added", []string{})
	deExpectStrings(t, diff["changed"], "diff.changed", []string{})
	deExpectStrings(t, diff["removed"], "diff.removed", []string{})
	evaluation := deReadJSON(t, filepath.Join(dest, "evaluation.json"))
	results := deObject(t, evaluation["results"], "results")
	if len(results) != 0 {
		t.Fatalf("v0 export fabricated results: %v", results)
	}
	verification := deObject(t, evaluation["verification"], "verification")
	if verification["status"] != "delivery_checked" {
		t.Fatalf("unexpected v0 verification: %v", verification)
	}
}

func TestExportEmptyDiffOmitsChangesPatch(t *testing.T) {
	// v1 repeats v0's content; the parent exists but the diff is empty.
	fx := deFixture(t, "v1", deV0Files(), deV0Files(), false)
	dest := filepath.Join(t.TempDir(), "delivery")
	row, err := Export(fx.state, dest)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := row["changes"]; ok {
		t.Fatalf("empty diff should not have a changes path: %v", row)
	}
	entries := deDirEntries(t, dest)
	if _, ok := entries["changes.patch"]; ok {
		t.Fatal("empty diff wrote changes.patch")
	}
	provenance := deReadJSON(t, filepath.Join(dest, "provenance.json"))
	deExpectStrings(t, provenance["parents"], "parents", []string{"v0"})
	diff := deObject(t, provenance["diff"], "diff")
	deExpectStrings(t, diff["added"], "diff.added", []string{})
	deExpectStrings(t, diff["changed"], "diff.changed", []string{})
	deExpectStrings(t, diff["removed"], "diff.removed", []string{})
	evaluation := deReadJSON(t, filepath.Join(dest, "evaluation.json"))
	verification := deObject(t, evaluation["verification"], "verification")
	if verification["status"] == "improvement_verified" {
		t.Fatalf("unchanged candidate was reported as verified improvement: %v", verification)
	}
}

func deSyntheticReport(candidateHash string, practice Object, exams []any) Object {
	return Object{
		"experiment": "exp",
		"delivery":   Object{"delivered": Object{"version": "v1", "hash": candidateHash, "record": 10}},
		"practice":   practice,
		"costs":      Object{},
		"exams":      exams,
	}
}

func deExamRow(blind any, baseModel, deliveredModel any, baselineAgg, deliveredAgg, delta any, counted int) Object {
	baseline := Object{"object": "baseline", "version": "v0", "aggregate": baselineAgg}
	delivered := Object{"object": "delivered", "version": "v1", "aggregate": deliveredAgg, "delta": delta}
	if baseModel != nil {
		baseline["model"] = baseModel
	}
	if deliveredModel != nil {
		delivered["model"] = deliveredModel
	}
	row := Object{
		"exam":       "exam-1",
		"status":     "finished",
		"comparison": Object{"baseline": "baseline", "rows": []any{baseline, delivered}},
		"results":    Object{"delivered": Object{"aggregate": deliveredAgg, "counted": counted}},
	}
	if blind != nil {
		row["blind"] = blind
	}
	return row
}

func TestDeliveryVerificationNeverFalselyImprovementVerified(t *testing.T) {
	practice := Object{"common": 4, "right_mean": 0.9, "delta": 0.2,
		"tasks": Object{"p1": Object{"left": Object{"mean": 0.7}, "right": Object{"mean": 0.9}, "delta": 0.2}}}
	baseHash, candHash := strings.Repeat("a", 64), strings.Repeat("b", 64)
	closedExam := deExamRow(true, "m", "m", 0.6, 0.8, 0.2, 20)
	closedExam["status"] = "closed"
	changedExam := deExamRow(true, "m", "m", 0.6, 0.8, 0.2, 20)
	changedExam["changed_since_start"] = true
	approxExam := deExamRow(true, "m", "m", 0.6, 0.8, 0.2, 20)
	approxExam["comparison"].(Object)["rows"].([]any)[1].(Object)["delta_approx"] = true
	for _, tc := range []struct {
		name     string
		report   Object
		status   string
		wantExam bool
		examMean float64
		examN    float64
		blind    bool
		nonBlind bool
	}{
		{name: "practice_only", report: deSyntheticReport(candHash, practice, nil), status: "delivery_checked"},
		{name: "no_results", report: deSyntheticReport(candHash, practice, []any{Object{"exam": "e", "status": "unfinished", "comparison": Object{"rows": []any{}}}}), status: "inconclusive"},
		{name: "closed_exam_positive_delta", report: deSyntheticReport(candHash, practice, []any{closedExam}), status: "inconclusive", wantExam: true, examMean: 0.8, examN: 20, blind: true},
		{name: "changed_since_start_exam", report: deSyntheticReport(candHash, practice, []any{changedExam}), status: "inconclusive", wantExam: true, examMean: 0.8, examN: 20, blind: true},
		{name: "approx_delta_exam", report: deSyntheticReport(candHash, practice, []any{approxExam}), status: "inconclusive", wantExam: true, examMean: 0.8, examN: 20, blind: true},
		{name: "same_user_not_blind", report: deSyntheticReport(candHash, practice, []any{deExamRow(false, "m", "m", 0.6, 0.8, 0.2, 20)}), status: "inconclusive", wantExam: true, examMean: 0.8, examN: 20, nonBlind: true},
		{name: "negative_delta", report: deSyntheticReport(candHash, practice, []any{deExamRow(true, "m", "m", 0.8, 0.6, -0.2, 20)}), status: "inconclusive", wantExam: true, examMean: 0.6, examN: 20, blind: true},
		{name: "zero_delta", report: deSyntheticReport(candHash, practice, []any{deExamRow(true, "m", "m", 0.8, 0.8, 0.0, 20)}), status: "inconclusive", wantExam: true, examMean: 0.8, examN: 20, blind: true},
		{name: "unchanged_hash", report: deSyntheticReport(baseHash, practice, []any{deExamRow(true, "m", "m", 0.6, 0.8, 0.2, 20)}), status: "inconclusive", wantExam: true, examMean: 0.8, examN: 20, blind: true},
		{name: "blind_positive_exam", report: deSyntheticReport(candHash, practice, []any{deExamRow(true, "m", "m", 0.6, 0.8, 0.2, 30)}), status: "improvement_verified", wantExam: true, examMean: 0.8, examN: 30, blind: true},
		{name: "unspecified_blind_positive_exam", report: deSyntheticReport(candHash, practice, []any{deExamRow(nil, "m", "m", 0.6, 0.8, 0.2, 12)}), status: "improvement_verified", wantExam: true, examMean: 0.8, examN: 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			evaluation := deliveryEvaluation(tc.report, nil, nil, baseHash)
			verification := deObject(t, evaluation["verification"], "verification")
			if verification["status"] != tc.status {
				t.Fatalf("status = %v, want %v (conditions %v)", verification["status"], tc.status, verification["conditions"])
			}
			results := deObject(t, evaluation["results"], "results")
			if !tc.wantExam {
				if _, ok := results["exam"]; ok {
					t.Fatalf("exam results exported without usable comparison: %v", results["exam"])
				}
				return
			}
			if _, ok := results["practice"]; !ok {
				t.Fatalf("missing practice results: %v", results)
			}
			exam := deObject(t, results["exam"], "results.exam")
			if deNumber(t, exam["mean"], "exam.mean") != tc.examMean || deNumber(t, exam["n"], "exam.n") != tc.examN {
				t.Fatalf("exam result: %v", exam)
			}
			if tc.blind {
				if exam["blind"] != true {
					t.Fatalf("exam.blind = %v, want true", exam["blind"])
				}
			} else if tc.nonBlind {
				if exam["blind"] != false {
					t.Fatalf("exam.blind = %v, want false", exam["blind"])
				}
			} else if _, ok := exam["blind"]; ok {
				t.Fatalf("exam.blind present without fact: %v", exam)
			}
			if tc.status == "improvement_verified" {
				conditions := deStrings(t, verification["conditions"], "conditions")
				sorted := append([]string(nil), conditions...)
				sort.Strings(sorted)
				want := []string{"exam comparison", "same model"}
				if tc.blind {
					want = []string{"blind exam", "exam comparison", "same model"}
				}
				sort.Strings(want)
				if !reflect.DeepEqual(sorted, want) {
					t.Fatalf("conditions = %v, want %v", conditions, want)
				}
			}
		})
	}
}
