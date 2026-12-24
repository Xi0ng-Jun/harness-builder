package experiment

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPredictionUnknownAndNumericMetric(t *testing.T) {
	if err := validateExpectation(Object{"why": "overflow", "min": json.Number(strings.Repeat("9", 400))}, nil); err == nil {
		t.Fatal("accepted an integer outside the original finite range")
	}
	dir := t.TempDir()
	expOK(t, os.Mkdir(filepath.Join(dir, "score"), 0700))
	path := filepath.Join(dir, "score/score.json")
	expOK(t, os.WriteFile(path, []byte(`{"score":0,"measured":{"signal":-2.5,"flag":true}}`), 0600))
	expect := Object{"why": "diagnostic", "max": -2.5, "metric": "measured.signal"}
	result := Object{"exit_code": 0, "timed_out": false}
	record := Object{"run": "r1", "score": 0, "score_result": result, "invalid": Object{"verdict": "valid"}}
	sameJSON(t, observePrediction(path, record, expect), Object{"expect": expect, "outcome": "met", "actual": -2.5})
	for _, metric := range []string{"measured.flag", "missing", "measured.signal.value"} {
		expect["metric"] = metric
		sameJSON(t, observePrediction(path, record, expect), unknownPrediction(expect, "no_measurement"))
	}
	delete(expect, "metric")
	record["score"] = nil
	sameJSON(t, observePrediction(path, record, expect), unknownPrediction(expect, "no_measurement"))
	result["timed_out"] = true
	sameJSON(t, observePrediction(path, record, expect), unknownPrediction(expect, "scoring_failed"))
	record["invalid"] = Object{"verdict": "invalid"}
	sameJSON(t, observePrediction(path, record, expect), unknownPrediction(expect, "invalid_run"))
}

func TestPredictionHandoffAndRerun(t *testing.T) {
	var log predictionLog
	seq := 0
	add := func(kind string, row Object) {
		seq++
		log.observe(kind, seq, row, map[string]string{"a": "practice", "b": "exam"})
	}
	add("harness_saved", Object{"version": "v1", "hash": "fixed"})
	run := Object{"area": "dev", "pool": "dev", "task": "a", "version": "v1", "run": "r1", "condition_id": "c", "harness_hash": "fixed", "invalid": Object{"verdict": "valid"}, "score": 1}
	add("run_started", run)
	for i := 1; i <= 7; i++ {
		expect := Object{"why": "private text", "min": 1}
		probe := Object{"area": "dev", "task": "a", "score": fmt.Sprintf("s%d", i), "prediction": Object{"expect": expect}}
		add("score_started", probe)
		probe["prediction"] = measuredPrediction(expect, i-2)
		add("score_finished", probe)
	}
	if len(log.recent()) != 5 || log.recent()[0].(Object)["id"] != "s7" {
		t.Fatal(log.recent())
	}
	add("run_finished", run)
	for _, change := range []Object{{"shortened": true}, {"harness_hash": "wrong"}, {"score": nil}, {"invalid": Object{"verdict": "invalid"}}, {"area": "dev/trial"}, {"task": "b"}, {"pool": "baseline"}} {
		row := maps.Clone(run)
		maps.Copy(row, change)
		add("run_started", row)
		add("run_finished", row)
	}
	want := []any{Object{"id": "s2", "task": "a"}}
	sameJSON(t, log.misses("v1"), want)
	add("delivery_designated", Object{"version": "v1"})
	add("run_started", run)
	add("run_finished", run)
	sameJSON(t, log.misses("v1"), []any{})
	sameJSON(t, log.nomination["misses_without_rerun"], want)
	dev := Object{}
	log.report(dev)
	if strings.Contains(fmt.Sprint(dev, log.recent()), "private text") {
		t.Fatal("private rationale escaped")
	}
}

func TestPredictionQueriesAndRevisions(t *testing.T) {
	d := sharingDeveloper(t)
	d.Plan.Session.Sides = map[string]string{"D01": "practice", "H01": "exam"}
	expect := Object{"why": "proposed", "min": 1}
	probe := Object{"area": "dev", "task": "D01", "score": "s1", "prediction": Object{"expect": expect}}
	add := func(kind string, data Object) { expOK(t, d.append(event{kind, data})) }
	add("score_finished", probe)
	private := maps.Clone(probe)
	private["task"] = "H01"
	add("score_started", private)
	add("score_finished", private)
	empty, err := d.operate("predictions", Object{})
	expOK(t, err)
	sameJSON(t, empty, Object{"rows": []any{}, "next_offset": nil})
	for _, arg := range []Object{{"task": "H01"}, {"limit": 0}, {"offset": -1}, {"limit": json.Number("1.0")}, {"limit": 101}} {
		if _, err = d.operate("predictions", arg); err == nil {
			t.Fatal(arg)
		}
	}
	for _, step := range []string{"started", "aborted"} {
		add("score_"+step, probe)
		args := Object{"harness": "harness", "task": "D01", "expect": Object{"why": "revised", "min": 1, "revises": "s1"}}
		if _, err = d.operate("run", args); err == nil || !strings.Contains(err.Error(), "revises") {
			t.Fatal(step, err)
		}
		page, err := d.operate("predictions", Object{})
		expOK(t, err)
		row := page["rows"].([]any)[0].(Object)
		if row["status"] != step || row["prediction"].(Object)["outcome"] != "unknown" {
			t.Fatal(row)
		}
	}
	for _, method := range []string{"default", "research-v1"} {
		d.Plan.Method["name"] = method
		if _, err = d.operate("predictions", Object{}); err == nil {
			t.Fatal(method)
		}
		if _, err = d.operate("score", Object{"task": "D01", "submission": "{}", "expect": expect}); err == nil {
			t.Fatal(method)
		}
	}
	if _, err = os.Lstat(filepath.Join(d.State, "dev")); !os.IsNotExist(err) {
		t.Fatal("invalid prediction created work")
	}
}
