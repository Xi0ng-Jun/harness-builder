package experiment

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"harness-builder/internal/hbclient"
	"harness-builder/internal/opsserver"
	"harness-builder/internal/project"
	"harness-builder/internal/scenario"
)

func TestScoreCLI(t *testing.T) {
	d := sharingDeveloper(t)
	d.Plan.Session.Sides = map[string]string{"D01": "practice"}
	d.Plan.Project = &project.Project{}
	d.Plan.Project.Limits.ScoreSeconds = 5
	d.scene = t.TempDir()
	const file = "verify/metrics.json"
	const metrics = `{"total":7,"detail":{"value":2}}`
	d.Plan.Scenario = &scenario.Scenario{
		Root: d.scene, Tasks: map[string]scenario.Task{"D01": {}},
		Config:   Object{"score": Object{"file": file, "key": "total"}},
		Commands: map[string][]string{"score": {"/bin/sh", "-ec", `mkdir "$HB_OUT/verify"; cp "$HB_PRODUCT/nested/data" "$HB_OUT/verify/metrics.json"`}},
	}
	sceneCache.Store(d.scene, d.Plan.Scenario)
	defer sceneCache.Delete(d.scene)
	product := filepath.Join(d.workspace, "candidate")
	expOK(t, os.MkdirAll(filepath.Join(product, "nested"), 0700))
	expOK(t, os.WriteFile(filepath.Join(product, "nested/data"), []byte(metrics), 0600))
	ops := t.TempDir()
	srv := opsserver.NewDirServer(ops, d, opsserver.WithPollInterval(time.Millisecond))
	expOK(t, srv.Start(t.Context()))
	defer srv.Stop()
	cli := func(args ...string) Object {
		t.Helper()
		var out, stderr bytes.Buffer
		if hbclient.Main(args, nil, &out, &stderr, []string{"HB_OPS=" + ops, "HB_WORKSPACE=" + d.workspace}) != 0 {
			t.Fatalf("%v: %s %s", args, out.String(), stderr.String())
		}
		var reply Object
		expOK(t, json.Unmarshal(out.Bytes(), &reply))
		return reply
	}
	first := cli("score", "D01", product)["result"].(Object)
	dir := first["score_dir"].(string)
	snapshot, err := os.Stat(filepath.Join(dir, "product/nested/data"))
	expOK(t, err)
	original, err := os.Stat(filepath.Join(product, "nested/data"))
	expOK(t, err)
	if os.SameFile(snapshot, original) || snapshot.Mode().Perm()&0222 != 0 || original.Mode().Perm()&0200 == 0 {
		t.Fatal("expected a sealed copy and writable original")
	}
	run := Object{"run": "r1", "invalid": Object{"verdict": "valid"}, "score_result": Object{"exit_code": 0, "timed_out": false}}
	expect := Object{"why": "detail", "metric": "detail.value", "min": 2}
	sameJSON(t, observePrediction(d.scorePath(dir), run, expect), measuredPrediction(expect, 2))
	for _, tc := range []struct {
		expect string
		actual float64
	}{
		{`{"why":"main","min":7}`, 7},
		{`{"why":"detail","metric":"detail.value","min":2}`, 2},
	} {
		ack := cli("score", "D01", product, "--expect", tc.expect, "--no-wait")
		result := cli("wait", ack["id"].(string), "--timeout", "5")["result"].(Object)
		record := result["record"].(Object)
		if record["score"] != filepath.Base(result["score_dir"].(string)) || record["score_value"] != float64(7) {
			t.Fatal(record)
		}
		sameJSON(t, result["score_output"], Object{file: metrics})
		pred := record["prediction"].(Object)
		if pred["actual"] != tc.actual || pred["outcome"] != "met" {
			t.Fatal(pred)
		}
	}
}

func TestScoreRejectsInvalidProductBeforeAllocation(t *testing.T) {
	d := sharingDeveloper(t)
	d.Plan.Session.Sides = map[string]string{"D01": "practice", "H01": "exam"}
	ws := d.workspace
	for _, name := range []string{"good", "linked", "hard", "special"} {
		expOK(t, os.MkdirAll(filepath.Join(ws, name), 0700))
	}
	expOK(t, os.WriteFile(filepath.Join(ws, "file"), nil, 0600))
	expOK(t, os.Link(filepath.Join(ws, "file"), filepath.Join(ws, "hard/file")))
	expOK(t, os.Symlink(t.TempDir(), filepath.Join(ws, "escape")))
	expOK(t, os.Symlink("../file", filepath.Join(ws, "linked/file")))
	expOK(t, syscall.Mkfifo(filepath.Join(ws, "special/pipe"), 0600))
	for _, value := range []any{nil, 42, "", ws, "..", "missing", "file", "escape", "linked", "hard", "special"} {
		if _, err := d.operate("score", Object{"task": "D01", "product": value}); err == nil {
			t.Fatalf("accepted %v", value)
		}
	}
	for _, args := range []Object{{"task": "D01"}, {"task": "D01", "submission": "{}", "product": "good"}, {"task": "H01", "product": "good"}} {
		if _, err := d.operate("score", args); err == nil {
			t.Fatal(args)
		}
	}
	if _, err := os.Stat(filepath.Join(d.State, "dev/scores")); !os.IsNotExist(err) {
		t.Fatal("invalid request allocated a score")
	}
}
