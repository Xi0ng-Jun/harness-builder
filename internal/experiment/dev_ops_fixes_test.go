package experiment

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"harness-builder/internal/gateway"
	"harness-builder/internal/hbclient"
	"harness-builder/internal/identity"
	"harness-builder/internal/opsserver"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/qualification"
	"harness-builder/internal/scenario"
)

type devOpsFixture struct {
	t          *testing.T
	d          *developer
	opsDir     string
	srv        *opsserver.DirServer
	runGate    string
	runStarted string
	scoreGate  string
	scoreStart string
	sceneDir   string
}

func newDevOpsFixture(t *testing.T, parallel int) *devOpsFixture {
	t.Helper()
	state := filepath.Join(t.TempDir(), "000001", "state")
	sceneDir := t.TempDir()
	opsDir := filepath.Join(t.TempDir(), "ops")
	syncDir := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(state, func(path string, e os.DirEntry, err error) error {
			if err == nil && e.IsDir() {
				return os.Chmod(path, 0700)
			}
			return err
		})
	})

	ws := filepath.Join(state, "workspace")
	harnessDir := filepath.Join(ws, "harness")
	v0Dir := filepath.Join(state, "harness/versions/v0")
	for _, dir := range []string{
		filepath.Join(state, "ledger"),
		filepath.Join(state, "sessions/s0001"),
		harnessDir,
		v0Dir,
		filepath.Join(state, "frozen/materials"),
	} {
		expOK(t, os.MkdirAll(dir, 0700))
	}
	expOK(t, os.WriteFile(filepath.Join(v0Dir, "MANIFEST.md"), []byte("# v0\n"), 0600))
	expOK(t, os.WriteFile(filepath.Join(v0Dir, "start"), []byte("#!/bin/sh\necho v0\n"), 0755))
	expOK(t, os.WriteFile(filepath.Join(harnessDir, "MANIFEST.md"), []byte("# ws\n"), 0600))
	expOK(t, os.WriteFile(filepath.Join(harnessDir, "start"), []byte("#!/bin/sh\necho initial-ws\n"), 0755))
	v0Hash, err := identity.Tree(v0Dir)
	expOK(t, err)
	expOK(t, store(filepath.Join(state, "harness/versions/v0.json"), Object{"version": "v0", "hash": v0Hash}))

	splitObj := Object{"practice": []any{"D01", "D02", "D03"}, "exam": []any{"H01"}, "groups": Object{}}
	splitHash := strings.Repeat("1", 64)
	expAppend(t, state,
		expEntry(t, "experiment_started", Object{"plan_id": "p1", "experiment": Object{"id": plan.ScenarioExperimentID, "seconds": 600, "development_seconds": 600}, "deadline": time.Now().Add(10 * time.Minute).Unix()}),
		expEntry(t, "split_locked", Object{"split": splitObj, "hash": splitHash}),
		expEntry(t, "scenario", Object{
			"hash":         strings.Repeat("2", 64),
			"path":         filepath.Join(state, "frozen/scenario"),
			"solver_model": "test-model",
			"config": Object{
				"models":          Object{"solver": "test-model", "developer": "test-model"},
				"solver_settings": Object{},
				"limits":          Object{"dev_seconds": 600, "run_seconds": 30, "dev_budget": Object{}},
				"split":           Object{"practice": []any{"D01", "D02", "D03"}, "exam": []any{"H01"}},
			},
		}),
		expEntry(t, "harness_saved", Object{"version": "v0", "hash": v0Hash, "note": "initial"}),
		expEntry(t, "evaluation_frozen", Object{"program": nil, "snapshot_hash": "", "evaluation_id": "eval-test", "hb_version": "test", "method_id": "research-v2", "protocol": 1, "developer_command": []any{}, "source": state}),
		expEntry(t, "plan_accepted", Object{"plan_id": strings.Repeat("4", 64), "target": "deliver", "budget_change": Object{},
			"inputs": Object{"limits": Object{"dev_budget": Object{}, "dev_seconds": 600, "run_seconds": 30, "run_budget": Object{}}, "materials": []any{}, "material_files": []any{}}}),
	)

	runGate := filepath.Join(syncDir, "run.gate")
	runStarted := filepath.Join(syncDir, "run.started")
	scoreGate := filepath.Join(syncDir, "score.gate")
	scoreStart := filepath.Join(syncDir, "score.started")

	runScript := fmt.Sprintf(`#!/bin/sh
set -eu
mkdir -p "$HB_OUT"
echo "$(basename "$(dirname "$HB_OUT")")" >> %q
echo "$HB_TASK" > "$HB_OUT/task.txt"
cat "$HB_HARNESS/start" > "$HB_OUT/harness_start.txt"
while [ ! -f %q ]; do sleep 0.01; done
echo '{"ok":true}' > "$HB_OUT/result.json"
`, runStarted, runGate)
	scoreScript := fmt.Sprintf(`#!/bin/sh
set -eu
mkdir -p "$HB_OUT"
echo "$(basename "$(dirname "$HB_OUT")")" >> %q
if [ -f %q ]; then
  while [ ! -f %q ]; do sleep 0.01; done
fi
if [ -f "$HB_PRODUCT/data" ]; then
  cat "$HB_PRODUCT/data" > "$HB_OUT/seen.txt"
fi
echo '{"score":1.0}' > "$HB_OUT/score.json"
`, scoreStart, filepath.Join(syncDir, "score.block"), scoreGate)

	sc := &scenario.Scenario{
		Root: sceneDir,
		Tasks: map[string]scenario.Task{
			"D01": {},
			"D02": {},
			"D03": {},
		},
		Config: Object{"score": Object{"file": "score.json", "key": "score"}},
		Commands: map[string][]string{
			"run":     {"/bin/sh", "-c", runScript},
			"score":   {"/bin/sh", "-c", scoreScript},
			"invalid": {"/bin/sh", "-c", "exit 0"},
		},
	}
	sceneCache.Store(sceneDir, sc)
	t.Cleanup(func() { sceneCache.Delete(sceneDir) })

	g, err := gateway.New(gateway.Config{
		Listen: "127.0.0.1:0",
		Log:    filepath.Join(state, "model-requests.jsonl"),
		Solver: gateway.Endpoint{URL: "http://127.0.0.1:1", Key: "k"},
	})
	expOK(t, err)
	url, err := g.Start()
	expOK(t, err)
	t.Cleanup(func() { g.Stop() })

	proj := &project.Project{}
	proj.Agent.Model = "test-model"
	proj.Tasks.Practice = []string{"D01", "D02", "D03"}
	proj.Limits.Parallel = int64(parallel)
	proj.Limits.ScoreSeconds = 10
	proj.Limits.EnterSeconds = 10
	proj.Limits.RunBudget = map[string]int64{}
	proj.Evaluation.Artifact = "result.json"

	pl := &plan.Plan{
		Project:  proj,
		Scenario: sc,
		Method:   Object{"name": "research-v2"},
		Session:  qualification.Session{Request: qualification.Request{Sides: map[string]string{"D01": "practice", "D02": "practice", "D03": "practice", "H01": "exam"}}},
		Inputs: Object{
			"evaluation_id": "eval-test",
			"products":      Object{"solver": Object{"model": "test-model"}},
			"harness":       v0Hash,
			"materials":     []any{},
			"settings":      Object{},
			"limits":        Object{"run_seconds": 30.0, "dev_seconds": 600.0, "dev_budget": Object{}, "run_budget": Object{}},
			"exam":          Object{"failure_score": 0.0, "repeat": 1, "model": "test-model"},
		},
		Summary: Object{"budget": Object{"per_run": Object{}}},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	stopping, stopWork := context.WithCancel(context.Background())
	t.Cleanup(stopWork)

	sess := &Session{State: state, Log: filepath.Join(state, "ledger"), Plan: pl, Deadline: time.Now().Add(10 * time.Minute)}
	rt := &Runtime{Session: sess, ctx: ctx, cancel: cancel, proxy: g, url: url, scene: sceneDir, stopping: stopping, stopWork: stopWork}
	d := &developer{
		Runtime:    rt,
		ctx:        ctx,
		id:         "s0001",
		dir:        filepath.Join(state, "sessions/s0001"),
		workspace:  ws,
		materials:  filepath.Join(state, "frozen/materials"),
		start:      time.Now(),
		remaining:  600,
		slots:      make(chan struct{}, parallel),
		scoreSlots: make(chan struct{}, scoreSlotCap(parallel)),
		batches:    map[string]*practiceBatch{},
	}
	srv := opsserver.NewDirServer(opsDir, d, opsserver.WithPollInterval(5*time.Millisecond), opsserver.WithEventSink(d.opEventSink(nil)))
	expOK(t, srv.Start(ctx))
	t.Cleanup(srv.Stop)

	return &devOpsFixture{
		t: t, d: d, opsDir: opsDir, srv: srv,
		runGate: runGate, runStarted: runStarted,
		scoreGate: scoreGate, scoreStart: scoreStart,
		sceneDir: sceneDir,
	}
}

func (f *devOpsFixture) cli(args ...string) (int, Object) {
	f.t.Helper()
	var out, stderr bytes.Buffer
	code := hbclient.Main(args, nil, &out, &stderr, []string{"HB_OPS=" + f.opsDir, "HB_WORKSPACE=" + f.d.workspace})
	var reply Object
	if out.Len() > 0 {
		expOK(f.t, json.Unmarshal(out.Bytes(), &reply))
	}
	return code, reply
}

func waitLines(t *testing.T, path string, want int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if raw, err := os.ReadFile(path); err == nil {
			var lines []string
			for _, ln := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
				if ln != "" {
					lines = append(lines, ln)
				}
			}
			if len(lines) >= want {
				return lines
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d lines in %s", want, path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitStatus(t *testing.T, f *devOpsFixture, cond func(Object) bool) Object {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		code, reply := f.cli("status")
		if code == 0 {
			res := reply["result"].(Object)
			if cond(res) {
				return res
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for expected status condition")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestScoreUsesIndependentSlotsWhenRunSlotsFull(t *testing.T) {
	f := newDevOpsFixture(t, 2)
	oldPoll := hbclient.PollInterval
	hbclient.PollInterval = 5 * time.Millisecond
	t.Cleanup(func() { hbclient.PollInterval = oldPoll })

	// Occupy both solver slots.
	f.cli("run", "D01", "--version", "v0", "--no-wait")
	f.cli("run", "D02", "--version", "v0", "--no-wait")
	waitLines(t, f.runStarted, 2)

	prod := filepath.Join(f.d.workspace, "sub")
	expOK(t, os.MkdirAll(prod, 0700))
	expOK(t, os.WriteFile(filepath.Join(prod, "data"), []byte("hello"), 0600))

	// S1: hb score must finish promptly while both run slots are still blocked.
	start := time.Now()
	code, reply := f.cli("score", "D01", prod)
	if code != 0 || reply["ok"] != true {
		t.Fatalf("score failed while run slots full: code=%d reply=%#v", code, reply)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("score appeared blocked behind run slots (%v)", elapsed)
	}

	_, stReply := f.cli("status")
	st := stReply["result"].(Object)
	slots := st["slots"].(map[string]any)
	scoreSlots := st["score_slots"].(map[string]any)
	if slots["total"] != float64(2) || slots["free"] != float64(0) {
		t.Fatalf("unexpected solver slots: %#v", slots)
	}
	if scoreSlots["total"] != float64(2) || scoreSlots["free"] != float64(2) {
		t.Fatalf("unexpected score_slots: %#v", scoreSlots)
	}

	// Also verify concurrent score calls remain bounded by cap(d.scoreSlots).
	blockFile := filepath.Join(filepath.Dir(f.scoreGate), "score.block")
	expOK(t, os.WriteFile(blockFile, []byte("1"), 0600))
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.cli("score", "D01", prod)
		}()
	}
	waitLines(t, f.scoreStart, 3) // 1 earlier + 2 bounded concurrent
	waitStatus(t, f, func(res Object) bool {
		ss := res["score_slots"].(map[string]any)
		ops := res["queued_ops"].([]any)
		return ss["free"] == float64(0) && len(ops) >= 5
	})
	if len(f.d.scoreSlots) != 2 {
		t.Fatalf("expected scoreSlots saturated at 2, got %d", len(f.d.scoreSlots))
	}
	expOK(t, os.WriteFile(f.scoreGate, []byte("go"), 0600))
	expOK(t, os.WriteFile(f.runGate, []byte("go"), 0600))
	wg.Wait()
}

func TestPreSlotValidationAndSnapshotFreeze(t *testing.T) {
	f := newDevOpsFixture(t, 1)
	oldPoll := hbclient.PollInterval
	hbclient.PollInterval = 5 * time.Millisecond
	t.Cleanup(func() { hbclient.PollInterval = oldPoll })

	// Occupy both solver slot and score slot.
	expOK(t, os.WriteFile(filepath.Join(filepath.Dir(f.scoreGate), "score.block"), []byte("1"), 0600))
	f.cli("run", "D01", "--version", "v0", "--no-wait")
	waitLines(t, f.runStarted, 1)
	sub := filepath.Join(f.d.workspace, "sub")
	expOK(t, os.MkdirAll(sub, 0700))
	expOK(t, os.WriteFile(filepath.Join(sub, "data"), []byte("score-v1"), 0600))
	f.cli("score", "D01", sub, "--no-wait")
	waitLines(t, f.scoreStart, 1)

	// Invalid run/score args must fail immediately without waiting for slots.
	for _, args := range [][]string{
		{"run", "D01", "--seconds", "999"},
		{"run", "UNKNOWN_TASK"},
		{"score", "D01", filepath.Join(f.d.workspace, "missing")},
	} {
		start := time.Now()
		code, reply := f.cli(args...)
		if code == 0 || reply["ok"] != false {
			t.Fatalf("%v should fail immediately: code=%d reply=%#v", args, code, reply)
		}
		if time.Since(start) > 1*time.Second {
			t.Fatalf("%v waited for slot before validating (%v)", args, time.Since(start))
		}
	}

	// Queue run (no --version -> snapshots workspace/harness) and score (snapshots workspace/sub).
	_, runAck := f.cli("run", "D02", "--no-wait")
	runRID := runAck["id"].(string)
	_, scoreAck := f.cli("score", "D02", sub, "--no-wait")
	scoreRID := scoreAck["id"].(string)
	waitStatus(t, f, func(res Object) bool {
		ops := res["queued_ops"].([]any)
		var qRun, qScore bool
		for _, item := range ops {
			m := item.(map[string]any)
			if m["op"] == "run" && m["task"] == "D02" && m["status"] == "queued" {
				qRun = true
			}
			if m["op"] == "score" && m["task"] == "D02" && m["status"] == "queued" {
				qScore = true
			}
		}
		return qRun && qScore
	})

	// Mutate both workspace directories AFTER queuing and BEFORE slot release.
	expOK(t, os.WriteFile(filepath.Join(f.d.workspace, "harness/start"), []byte("#!/bin/sh\necho mutated-ws\n"), 0755))
	expOK(t, os.WriteFile(filepath.Join(sub, "data"), []byte("score-mutated"), 0600))

	expOK(t, os.WriteFile(f.runGate, []byte("go"), 0600))
	expOK(t, os.WriteFile(f.scoreGate, []byte("go"), 0600))

	code, runDone := f.cli("wait", runRID, "--timeout", "5")
	if code != 0 {
		t.Fatalf("queued run failed: %#v", runDone)
	}
	runDir := runDone["result"].(map[string]any)["run_dir"].(string)
	gotHarness, err := os.ReadFile(filepath.Join(runDir, "out/harness_start.txt"))
	expOK(t, err)
	if !strings.Contains(string(gotHarness), "initial-ws") {
		t.Fatalf("run executed mutated harness instead of submission snapshot: %q", string(gotHarness))
	}

	code, scoreDone := f.cli("wait", scoreRID, "--timeout", "5")
	if code != 0 {
		t.Fatalf("queued score failed: %#v", scoreDone)
	}
	scoreDir := scoreDone["result"].(map[string]any)["score_dir"].(string)
	gotScore, err := os.ReadFile(filepath.Join(scoreDir, "score/seen.txt"))
	expOK(t, err)
	if strings.TrimSpace(string(gotScore)) != "score-v1" {
		t.Fatalf("score graded mutated product instead of submission snapshot: %q", string(gotScore))
	}
}

func TestQueuedSyncCancelAndStopLeavesNoGhostRunOrOrphanScore(t *testing.T) {
	f := newDevOpsFixture(t, 1)
	oldPoll := hbclient.PollInterval
	hbclient.PollInterval = 5 * time.Millisecond
	t.Cleanup(func() { hbclient.PollInterval = oldPoll })

	// Occupy both solver slot and score slot.
	expOK(t, os.WriteFile(filepath.Join(filepath.Dir(f.scoreGate), "score.block"), []byte("1"), 0600))
	f.cli("run", "D01", "--version", "v0", "--no-wait")
	waitLines(t, f.runStarted, 1)
	sub := filepath.Join(f.d.workspace, "sub")
	expOK(t, os.MkdirAll(sub, 0700))
	expOK(t, os.WriteFile(filepath.Join(sub, "data"), []byte("s"), 0600))
	f.cli("score", "D01", sub, "--no-wait")
	waitLines(t, f.scoreStart, 1)

	// Queue a sync score (no_wait=false) and cancel it via .cancel file while queued.
	reqDir := filepath.Join(f.opsDir, "requests")
	respDir := filepath.Join(f.opsDir, "responses")
	writeReq := func(name, body string) {
		tmp := filepath.Join(reqDir, ".tmp-"+name)
		expOK(t, os.WriteFile(tmp, []byte(body), 0644))
		expOK(t, os.Rename(tmp, filepath.Join(reqDir, name)))
	}
	writeReq("sc-cancel.json", `{"op":"score","args":{"task":"D02","product":"sub"},"no_wait":false}`)
	waitStatus(t, f, func(res Object) bool {
		for _, item := range res["queued_ops"].([]any) {
			m := item.(map[string]any)
			if m["op"] == "score" && m["task"] == "D02" && m["status"] == "queued" {
				return true
			}
		}
		return false
	})
	writeReq("sc-cancel.cancel", "")

	deadline := time.Now().Add(3 * time.Second)
	for {
		if raw, err := os.ReadFile(filepath.Join(respDir, "sc-cancel.json")); err == nil {
			var reply Object
			expOK(t, json.Unmarshal(raw, &reply))
			if reply["ok"] != false || reply["error"] != "request canceled" {
				t.Fatalf("unexpected canceled score reply: %#v", reply)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("canceled queued score never replied")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Verify no s0002 dir and no leftover .score-stage-* dir.
	if _, err := os.Stat(filepath.Join(f.d.State, "dev/scores/s0002")); !os.IsNotExist(err) {
		t.Fatalf("canceled score allocated s0002: err=%v", err)
	}
	stateEntries, _ := os.ReadDir(f.d.State)
	for _, e := range stateEntries {
		if strings.HasPrefix(e.Name(), ".score-stage-") {
			t.Fatalf("leftover score staging dir: %s", e.Name())
		}
	}

	// Queue 1 sync run (no_wait=false) and 1 explicit async run-many (no_wait=true).
	writeReq("sync-ghost.json", `{"op":"run","args":{"task":"D02","version":"v0"},"no_wait":false}`)
	writeReq("async-batch.json", `{"op":"run-many","args":{"tasks":["D03"],"version":"v0","no_wait":true},"no_wait":true}`)
	waitStatus(t, f, func(res Object) bool {
		var sawRun, sawBatch bool
		for _, item := range res["queued_ops"].([]any) {
			m := item.(map[string]any)
			if m["op"] == "run" && m["task"] == "D02" && m["status"] == "queued" {
				sawRun = true
			}
			if m["op"] == "run-many" && m["status"] == "queued" {
				sawBatch = true
			}
		}
		return sawRun && sawBatch
	})

	// Simulate developer exit: srv.Stop() cancels queued sync run, while keeping async batch.
	stopDone := make(chan struct{})
	go func() {
		f.srv.Stop()
		close(stopDone)
	}()

	deadline = time.Now().Add(3 * time.Second)
	for {
		if raw, err := os.ReadFile(filepath.Join(respDir, "sync-ghost.json")); err == nil {
			var reply Object
			expOK(t, json.Unmarshal(raw, &reply))
			if reply["ok"] != false || reply["error"] != "request canceled" {
				t.Fatalf("unexpected sync-ghost reply: %#v", reply)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Stop() did not cancel queued sync run")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Release running slot and score slot.
	expOK(t, os.WriteFile(f.runGate, []byte("go"), 0600))
	expOK(t, os.WriteFile(f.scoreGate, []byte("go"), 0600))
	<-stopDone
	expOK(t, f.d.waitBatches())

	// Only r0001 (initial) and r0002 (async batch D03) should exist; NO ghost D02 run!
	runEntries, err := os.ReadDir(filepath.Join(f.d.State, "dev/runs"))
	expOK(t, err)
	if len(runEntries) != 2 {
		t.Fatalf("expected exactly 2 runs (initial + async batch), got %d: %v", len(runEntries), runEntries)
	}
	taskBytes, err := os.ReadFile(filepath.Join(f.d.State, "dev/runs/r0002/out/task.txt"))
	expOK(t, err)
	if strings.TrimSpace(string(taskBytes)) != "D03" {
		t.Fatalf("expected r0002 to be async batch task D03, got %q", string(taskBytes))
	}
}

func TestStatusObservabilityAndRunStatusJSONSealArchiveVerify(t *testing.T) {
	f := newDevOpsFixture(t, 1)
	oldPoll := hbclient.PollInterval
	hbclient.PollInterval = 5 * time.Millisecond
	t.Cleanup(func() { hbclient.PollInterval = oldPoll })

	_, ack1 := f.cli("run", "D01", "--version", "v0", "--no-wait")
	waitLines(t, f.runStarted, 1)
	_, ack2 := f.cli("run", "D02", "--version", "v0", "--no-wait")

	st := waitStatus(t, f, func(res Object) bool {
		active := res["active_runs"].([]any)
		ops := res["queued_ops"].([]any)
		return len(active) == 1 && len(ops) == 2
	})
	ar := st["active_runs"].([]any)[0].(map[string]any)
	if ar["run"] != "r0001" || ar["task"] != "D01" || ar["version"] != "v0" || ar["run_seconds"] != float64(30) || ar["shortened"] != false {
		t.Fatalf("unexpected active_runs entry: %#v", ar)
	}
	for _, k := range []string{"started_at", "elapsed_seconds", "run_dir"} {
		if _, ok := ar[k]; !ok {
			t.Fatalf("missing active_runs key %q: %#v", k, ar)
		}
	}
	var sawRunning, sawQueued bool
	for _, item := range st["queued_ops"].([]any) {
		m := item.(map[string]any)
		if m["status"] == "running" && m["task"] == "D01" {
			sawRunning = true
		}
		if m["status"] == "queued" && m["task"] == "D02" {
			sawQueued = true
		}
	}
	if !sawRunning || !sawQueued {
		t.Fatalf("expected 1 running and 1 queued op, got %#v", st["queued_ops"])
	}
	budget := st["budget"].(map[string]any)
	if budget["in_flight_model_requests"] != budget["in_flight"] {
		t.Fatalf("in_flight_model_requests mismatch: %#v", budget)
	}

	// Verify in-flight status.json.
	statusPath := filepath.Join(f.d.State, "dev/runs/r0001/status.json")
	raw, err := os.ReadFile(statusPath)
	expOK(t, err)
	var rs Object
	expOK(t, json.Unmarshal(raw, &rs))
	if rs["status"] != "running" || rs["record_ready"] != false || rs["run"] != "r0001" || rs["task"] != "D01" || rs["version"] != "v0" {
		t.Fatalf("unexpected running status.json: %#v", rs)
	}

	// Release both runs and confirm final status.json + seal + Archive.
	expOK(t, os.WriteFile(f.runGate, []byte("go"), 0600))
	code, r1 := f.cli("wait", ack1["id"].(string), "--timeout", "5")
	if code != 0 {
		t.Fatalf("run1 failed: %#v", r1)
	}
	code, r2 := f.cli("wait", ack2["id"].(string), "--timeout", "5")
	if code != 0 {
		t.Fatalf("run2 failed: %#v", r2)
	}

	waitStatus(t, f, func(res Object) bool {
		return len(res["active_runs"].([]any)) == 0 && len(res["queued_ops"].([]any)) == 0
	})

	info, err := os.Stat(statusPath)
	expOK(t, err)
	if info.Mode().Perm()&0222 != 0 {
		t.Fatalf("expected sealed read-only status.json, mode=%v", info.Mode().Perm())
	}
	raw, err = os.ReadFile(statusPath)
	expOK(t, err)
	rs = nil
	expOK(t, json.Unmarshal(raw, &rs))
	if rs["status"] != "finished" || rs["record_ready"] != true {
		t.Fatalf("unexpected finished status.json: %#v", rs)
	}

	archiveDest := filepath.Join(t.TempDir(), "archive")
	_, err = Archive(f.d.State, archiveDest, false)
	expOK(t, err)

	// Verify static delivery check + Export + Verify compatibility with status.json.
	v0Hash := f.d.Plan.Inputs["harness"].(string)
	v0ManifestHash, err := identity.File(filepath.Join(f.d.versionPath("v0"), "MANIFEST.md"))
	expOK(t, err)
	desSeq := len(batchRecoveryRecords(t, f.d.State))
	expAppend(t, f.d.State,
		expEntry(t, "delivery_designated", Object{"version": "v0", "hash": v0Hash}),
		expEntry(t, "delivery_checked", Object{
			"version": "v0", "hash": v0Hash, "designation": desSeq, "outcome": "passed", "mode": "static",
			"manifest_sha256": v0ManifestHash, "problems": []any{}, "area": nil, "task": nil, "run": nil,
		}),
	)
	exportDest := filepath.Join(t.TempDir(), "export")
	_, err = Export(f.d.State, exportDest)
	expOK(t, err)
	problems, err := Verify(f.d.State)
	expOK(t, err)
	for name, items := range problems {
		if list, ok := items.([]string); ok && len(list) > 0 {
			t.Fatalf("Verify reported %s problems: %v", name, list)
		}
	}
}
