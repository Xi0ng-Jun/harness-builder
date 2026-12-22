package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"harness-builder/internal/experiment"
	"harness-builder/internal/site"
)

const finalizeGrader = `#!/bin/sh
if [ -f "$HB_SUBMISSION_DIR/answer.txt" ] && [ "$(cat "$HB_SUBMISSION_DIR/answer.txt")" = "ok" ]; then echo '{"score":1}'; else echo '{"score":0}'; fi
`

func finalizeScript(version, action string) string {
	return fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo %q; exit 0; fi
python3 - <<'PY'
import json, os, urllib.request
url = os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages"
body = {"model": os.environ["HB_MODEL"], "output_config": {"effort": "max"}, "messages": []}
req = urllib.request.Request(url, data=json.dumps(body).encode(), headers={"content-type": "application/json", "x-api-key": os.environ["HB_MODEL_KEY"]})
urllib.request.urlopen(req, timeout=10).read()
PY
%s
`, version, action)
}

const (
	actionWriteOK   = "printf ok > answer.txt"
	actionWriteWait = "printf ok > answer.txt\nsleep 30"
	actionWaitOnly  = "sleep 30"
	actionDirectory = "mkdir answer.txt"
	actionIOFail    = ": > \"$HB_LOGS/artifacts\"\nprintf ok > answer.txt"
	actionNonZero   = "printf ok > answer.txt\nexit 3"
	actionMissing   = ":"
)

func writeFinalizeProject(t *testing.T, product, script, developer string, hours float64, share bool) (string, *experiment.Session, *experiment.Runtime, context.CancelFunc) {
	return writeFinalizeProjectWithUpstream(t, product, script, developer, hours, share, "")
}

func writeFinalizeProjectWithUpstream(t *testing.T, product, script, developer string, hours float64, share bool, upstreamURL string) (string, *experiment.Session, *experiment.Runtime, context.CancelFunc) {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	if upstreamURL == "" {
		var calls atomic.Int64
		srv := startAnthropicStub(t, &calls, nil)
		upstreamURL = srv.URL
	}
	t.Setenv("ANTHROPIC_BASE_URL", upstreamURL)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "test-secret")

	put := func(rel, body string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range []string{"cases/p1/input", "cases/e1/input", "grading", "private/p1/ref", "private/p1/wrong", "private/e1/ref", "private/e1/wrong"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0700); err != nil {
			t.Fatal(err)
		}
	}
	put("cases/p1/instruction.md", "practice instruction\n", 0600)
	put("cases/e1/instruction.md", "exam instruction\n", 0600)
	put("grading/rule.md", "ok\n", 0600)
	put("grading/grade", finalizeGrader, 0755)
	put("private/p1/ref/answer.txt", "ok", 0600)
	put("private/p1/wrong/answer.txt", "no", 0600)
	put("private/e1/ref/answer.txt", "ok", 0600)
	put("private/e1/wrong/answer.txt", "no", 0600)

	var options site.Options
	if product == "dsh" {
		rtDir := filepath.Join(t.TempDir(), "dsh-rt")
		if err := os.MkdirAll(filepath.Join(rtDir, "bin"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rtDir, "bin/dsh"), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		options = site.Options{Local: true, Apply: true, Model: "offline", ExtraProducts: map[string]string{"dsh": rtDir}}
	} else {
		put("config.json", "{}\n", 0600)
		put("runtime/bin/agent", script, 0755)
		options = site.Options{Local: true, Apply: true, Model: "offline"}
	}
	if _, err := site.Prepare(root, options); err != nil {
		t.Fatal(err)
	}
	sitePath := filepath.Join(root, "site.toml")
	raw, err := os.ReadFile(sitePath)
	if err != nil {
		t.Fatal(err)
	}
	if share {
		raw = append([]byte("gateway_wait_share_max = 0.5\n"), raw...)
	}
	raw = regexp.MustCompile(`reserve_seconds\s*=\s*[0-9.]+`).ReplaceAll(raw, []byte("reserve_seconds = 0.1"))
	if err := os.WriteFile(sitePath, raw, 0600); err != nil {
		t.Fatal(err)
	}

	hoursText := strconv.FormatFloat(hours, 'f', -1, 64)
	agent := fmt.Sprintf(`[agent]
product = "dsh"
model = "offline"
hours_per_task = %s
settings = { reasoning_effort = "max" }
`, hoursText)
	if product != "dsh" {
		agent = fmt.Sprintf(`[agent]
runtime = "runtime"
model = "offline"
editable = ["config.json"]
command = ["bin/agent", "{harness}"]
hours_per_task = %s
`, hoursText)
	}
	devProduct := "portable"
	if developer != "" {
		devProduct = developer
	}
	project := fmt.Sprintf(`format = 2
name = "finalize-e2e"
[tasks]
path = "cases"
practice = ["p1"]
exam = ["e1"]
%s
[evaluation]
rule = "grading/rule.md"
command = ["./grade"]
artifact = "answer.txt"
[evaluation.checks.p1]
reference = "private/p1/ref"
wrong = "private/p1/wrong"
score = 1
wrong_score = 0
empty_score = 0
[evaluation.checks.e1]
reference = "private/e1/ref"
wrong = "private/e1/wrong"
score = 1
wrong_score = 0
empty_score = 0
[developer]
product = %q
model = "offline"
hours = 0.05
requests = 5
`, agent, devProduct)
	put("project.toml", project, 0600)

	pl, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pl.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	pl, err = resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if err := pl.Configure("30s", "15s"); err != nil {
		t.Fatal(err)
	}
	s, err := experiment.Open(t.Context(), pl, pl.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writableTree(s.State) })
	ctx, cancel := context.WithCancel(t.Context())
	rt, err := s.Start(ctx)
	if err != nil {
		cancel()
		s.Close()
		t.Fatal(err)
	}
	return root, s, rt, cancel
}

func readObject(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func firstRunDir(t *testing.T, state string) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(state, "dev/runs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected one run, got %d", len(entries))
	}
	return filepath.Join(state, "dev/runs", entries[0].Name())
}

func TestR1R2NativeFinalizeCollection(t *testing.T) {
	for _, product := range []string{"dsh", "agent"} {
		product := product
		version := "agent 1.0"
		if product == "dsh" {
			version = "0.2.2-rc.3"
		}
		t.Run(product+"/immediate_answer", func(t *testing.T) {
			_, s, rt, cancel := writeFinalizeProject(t, product, finalizeScript(version, actionWriteOK), "", 0.00025, true)
			defer cancel()
			err := rt.Baseline()
			rt.Stop()
			s.Close()
			if err != nil {
				t.Fatal(err)
			}
			run := firstRunDir(t, s.State)
			meta := readObject(t, filepath.Join(run, "out/meta.json"))
			if meta["collection_status"] != "collected" || meta["submitted"] != true {
				t.Fatalf("unexpected meta: %v", meta)
			}
			record := readObject(t, filepath.Join(run, "record.json"))
			if fmt.Sprint(record["score"]) != "1" || record["invalid"].(map[string]any)["verdict"] != "valid" {
				t.Fatalf("unexpected record: %v", record)
			}
		})

		t.Run(product+"/timeout_keeps_written_answer", func(t *testing.T) {
			_, s, rt, cancel := writeFinalizeProject(t, product, finalizeScript(version, actionWriteWait), "", 0.00025, true)
			defer cancel()
			err := rt.Baseline()
			rt.Stop()
			s.Close()
			if err != nil {
				t.Fatal(err)
			}
			run := firstRunDir(t, s.State)
			record := readObject(t, filepath.Join(run, "record.json"))
			runResult := record["run_result"].(map[string]any)
			if runResult["timed_out"] != true {
				t.Fatalf("expected timed_out true: %v", runResult)
			}
			artifact, aerr := os.ReadFile(filepath.Join(run, "out/artifacts/work/answer.txt"))
			if aerr != nil || string(artifact) != "ok" || record["invalid"].(map[string]any)["verdict"] != "valid" || fmt.Sprint(record["score"]) != "1" {
				t.Fatalf("timeout lost answer: artifact=%q (%v) verdict=%v score=%v", artifact, aerr, record["invalid"], record["score"])
			}
			meta := readObject(t, filepath.Join(run, "out/meta.json"))
			if meta["collection_status"] != "collected" || meta["submitted"] != true {
				t.Fatalf("unexpected collection metadata: %v", meta)
			}
		})
	}

	t.Run("product/timeout_without_answer", func(t *testing.T) {
		_, s, rt, cancel := writeFinalizeProject(t, "dsh", finalizeScript("0.2.2-rc.3", actionWaitOnly), "", 0.00025, true)
		defer cancel()
		if err := rt.Baseline(); err != nil {
			t.Fatal(err)
		}
		rt.Stop()
		s.Close()
		run := firstRunDir(t, s.State)
		meta := readObject(t, filepath.Join(run, "out/meta.json"))
		if meta["collection_status"] != "missing" || meta["submitted"] != false {
			t.Fatalf("unexpected meta: %v", meta)
		}
		record := readObject(t, filepath.Join(run, "record.json"))
		if record["run_result"].(map[string]any)["timed_out"] != true || record["invalid"].(map[string]any)["verdict"] != "valid" || fmt.Sprint(record["score"]) != "0" {
			t.Fatalf("unexpected record: %v", record)
		}
	})

	t.Run("product/timeout_without_wait_threshold", func(t *testing.T) {
		_, s, rt, cancel := writeFinalizeProject(t, "dsh", finalizeScript("0.2.2-rc.3", actionWriteWait), "", 0.00025, false)
		defer cancel()
		if err := rt.Baseline(); err != nil {
			t.Fatal(err)
		}
		rt.Stop()
		s.Close()
		run := firstRunDir(t, s.State)
		record := readObject(t, filepath.Join(run, "record.json"))
		if record["invalid"].(map[string]any)["verdict"] != "valid" || fmt.Sprint(record["score"]) != "1" {
			t.Fatalf("unexpected record: %v", record)
		}
	})

	t.Run("product/collection_directory_fails", func(t *testing.T) {
		_, s, rt, cancel := writeFinalizeProject(t, "dsh", finalizeScript("0.2.2-rc.3", actionDirectory), "", 0.00025, true)
		defer cancel()
		err := rt.Baseline()
		rt.Stop()
		s.Close()
		if err == nil || !strings.Contains(err.Error(), "unsafe file in submission") {
			t.Fatalf("expected collection failure, got %v", err)
		}
		run := firstRunDir(t, s.State)
		meta := readObject(t, filepath.Join(run, "out/meta.json"))
		if meta["collection_status"] != "failed" || meta["submitted"] != false || !strings.Contains(fmt.Sprint(meta["collection_error"]), "unsafe file in submission") {
			t.Fatalf("unexpected meta: %v", meta)
		}
		if _, err := os.Stat(filepath.Join(run, "record.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("collection failure produced a record: %v", err)
		}
	})

	t.Run("product/collection_io_failure", func(t *testing.T) {
		_, s, rt, cancel := writeFinalizeProject(t, "dsh", finalizeScript("0.2.2-rc.3", actionIOFail), "", 0.00025, true)
		defer cancel()
		err := rt.Baseline()
		rt.Stop()
		s.Close()
		if err == nil || !strings.Contains(err.Error(), "submission collection failed") {
			t.Fatalf("expected collection I/O failure, got %v", err)
		}
		run := firstRunDir(t, s.State)
		meta := readObject(t, filepath.Join(run, "out/meta.json"))
		if meta["collection_status"] != "failed" || meta["submitted"] != false || fmt.Sprint(meta["collection_error"]) == "" {
			t.Fatalf("unexpected meta: %v", meta)
		}
		if _, err := os.Stat(filepath.Join(run, "record.json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("collection failure produced a record: %v", err)
		}
	})

	t.Run("product/normal_missing_is_scored", func(t *testing.T) {
		_, s, rt, cancel := writeFinalizeProject(t, "dsh", finalizeScript("0.2.2-rc.3", actionMissing), "", 0.00025, true)
		defer cancel()
		if err := rt.Baseline(); err != nil {
			t.Fatal(err)
		}
		rt.Stop()
		s.Close()
		run := firstRunDir(t, s.State)
		meta := readObject(t, filepath.Join(run, "out/meta.json"))
		if meta["collection_status"] != "missing" || meta["submitted"] != false {
			t.Fatalf("unexpected meta: %v", meta)
		}
		record := readObject(t, filepath.Join(run, "record.json"))
		if record["invalid"].(map[string]any)["verdict"] != "valid" || fmt.Sprint(record["score"]) != "0" {
			t.Fatalf("missing submission should be scored by grader: %v", record)
		}
	})

	t.Run("product/nonzero_exit_with_answer", func(t *testing.T) {
		_, s, rt, cancel := writeFinalizeProject(t, "dsh", finalizeScript("0.2.2-rc.3", actionNonZero), "", 0.00025, true)
		defer cancel()
		if err := rt.Baseline(); err != nil {
			t.Fatal(err)
		}
		rt.Stop()
		s.Close()
		run := firstRunDir(t, s.State)
		meta := readObject(t, filepath.Join(run, "out/meta.json"))
		if meta["collection_status"] != "collected" || meta["submitted"] != true || fmt.Sprint(meta["exit_code"]) != "3" {
			t.Fatalf("unexpected meta: %v", meta)
		}
		record := readObject(t, filepath.Join(run, "record.json"))
		if fmt.Sprint(record["score"]) != "1" || record["invalid"].(map[string]any)["verdict"] != "valid" {
			t.Fatalf("nonzero exit with answer should still score: %v", record)
		}
	})

	t.Run("ordinary/collection_directory_fails", func(t *testing.T) {
		_, s, rt, cancel := writeFinalizeProject(t, "agent", finalizeScript("agent 1.0", actionDirectory), "", 0.00025, true)
		defer cancel()
		err := rt.Baseline()
		rt.Stop()
		s.Close()
		if err == nil || !strings.Contains(err.Error(), "unsafe file in submission") {
			t.Fatalf("expected collection failure, got %v", err)
		}
		run := firstRunDir(t, s.State)
		meta := readObject(t, filepath.Join(run, "out/meta.json"))
		if meta["collection_status"] != "failed" || !strings.Contains(fmt.Sprint(meta["collection_error"]), "unsafe file in submission") {
			t.Fatalf("unexpected meta: %v", meta)
		}
	})
}

func TestR1WholeExperimentCancelDoesNotScore(t *testing.T) {
	_, s, rt, cancel := writeFinalizeProject(t, "dsh", finalizeScript("0.2.2-rc.3", actionWriteWait), "", 0.00025, true)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- rt.Baseline() }()
	answer := filepath.Join(s.State, "dev/runs/r0001/out/workdir/answer.txt")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(answer); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("solver did not write answer")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	err := <-done
	rt.Stop()
	s.Close()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation, got %v", err)
	}
	run := firstRunDir(t, s.State)
	if _, err := os.Stat(filepath.Join(run, "record.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("whole-experiment cancellation produced a record: %v", err)
	}
	meta := readObject(t, filepath.Join(run, "out/meta.json"))
	if meta["collection_status"] != "pending" {
		t.Fatalf("cancellation should not finalize/score: %v", meta)
	}
}

func TestR1ShortenedPerRunTimeKeepsAnswer(t *testing.T) {
	developer := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.2.2-rc.3"; exit 0; fi
if [ -n "$HB_OPS" ]; then
  hb run p1 --seconds 0.4 > "$HB_WORKSPACE/short-run.json" 2>&1
  exit 0
fi
` + finalizeScriptBody("0.2.2-rc.3", actionWriteWait)
	_, s, rt, cancel := writeFinalizeProject(t, "dsh", developer, "dsh", 0.00025, true)
	defer cancel()
	if err := rt.Baseline(); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.DevelopSession(); err != nil {
		t.Fatal(err)
	}
	rt.Stop()
	s.Close()
	entries, err := os.ReadDir(filepath.Join(s.State, "dev/runs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected baseline and shortened runs, got %d", len(entries))
	}
	var found bool
	for _, e := range entries {
		run := filepath.Join(s.State, "dev/runs", e.Name())
		record := readObject(t, filepath.Join(run, "record.json"))
		if record["shortened"] != true {
			continue
		}
		found = true
		if record["run_result"].(map[string]any)["timed_out"] != true || record["invalid"].(map[string]any)["verdict"] != "valid" || fmt.Sprint(record["score"]) != "1" {
			t.Fatalf("shortened timeout did not score answer: %v", record)
		}
	}
	if !found {
		t.Fatal("no shortened run recorded")
	}
}

func finalizeScriptBody(version, action string) string {
	return fmt.Sprintf(`python3 - <<'PY'
import json, os, urllib.request
url = os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages"
body = {"model": os.environ["HB_MODEL"], "output_config": {"effort": "max"}, "messages": []}
req = urllib.request.Request(url, data=json.dumps(body).encode(), headers={"content-type": "application/json", "x-api-key": os.environ["HB_MODEL_KEY"]})
urllib.request.urlopen(req, timeout=10).read()
PY
%s
`, action)
}

func TestR1TimeoutWithAnswerAndWaitShareExceeded(t *testing.T) {
	stopSrv := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-stopSrv:
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer func() {
		close(stopSrv)
		slow.Close()
	}()

	script := `#!/bin/sh
if [ "$1" = "--version" ]; then echo "0.2.2-rc.3"; exit 0; fi
printf ok > answer.txt
exec python3 - <<'PY'
import json, os, urllib.request
url = os.environ["HB_MODEL_URL"].rstrip("/") + "/v1/messages"
body = {"model": os.environ["HB_MODEL"], "output_config": {"effort": "max"}, "messages": []}
req = urllib.request.Request(url, data=json.dumps(body).encode(), headers={"content-type": "application/json", "x-api-key": os.environ["HB_MODEL_KEY"]})
urllib.request.urlopen(req, timeout=10).read()
PY
`
	root, s, rt, cancel := writeFinalizeProjectWithUpstream(t, "dsh", script, "", 0.00025, true, slow.URL)
	defer cancel()
	if err := rt.Baseline(); err != nil {
		rt.Stop()
		s.Close()
		t.Fatalf("baseline in %s: %v", root, err)
	}
	summary, err := rt.BaselineSummary()
	rt.Stop()
	s.Close()
	if err != nil {
		t.Fatal(err)
	}
	missing, _ := summary["without_valid_run"].([]any)
	if len(missing) != 1 {
		t.Fatalf("expected slot without valid run when wait share exceeded, got %v", summary)
	}
	entries, err := os.ReadDir(filepath.Join(s.State, "dev/runs"))
	if err != nil || len(entries) == 0 {
		t.Fatalf("runs = %d, err = %v", len(entries), err)
	}
	for _, entry := range entries {
		run := filepath.Join(s.State, "dev/runs", entry.Name())
		meta := readObject(t, filepath.Join(run, "out/meta.json"))
		if meta["collection_status"] != "collected" || meta["submitted"] != true {
			t.Fatalf("%s: answer should still be collected on wait-share timeout: %v", entry.Name(), meta)
		}
		record := readObject(t, filepath.Join(run, "record.json"))
		if record["run_result"].(map[string]any)["timed_out"] != true {
			t.Fatalf("%s: expected timed_out=true: %v", entry.Name(), record["run_result"])
		}
		inv := record["invalid"].(map[string]any)
		if inv["verdict"] != "invalid" || !strings.Contains(fmt.Sprint(inv["reason"]), "model wait exceeded configured share of solver time") {
			t.Fatalf("%s: expected wait-share invalid verdict, got %v", entry.Name(), inv)
		}
	}
}

func TestR2CollectionFailureExcludedFromExam(t *testing.T) {
	root, s, rt, cancel := writeFinalizeProject(t, "dsh", finalizeScript("0.2.2-rc.3", actionDirectory), "", 0.00025, true)
	defer cancel()
	v0Dir := filepath.Join(s.State, "harness/versions/v0")
	v0Hash := s.Plan.Inputs["harness"].(string)
	rt.Stop()
	s.Close()

	ownerPlan, err := resolveOwnerPlan(root, "")
	if err != nil {
		t.Fatal(err)
	}
	packDir := filepath.Join(t.TempDir(), "pack")
	t.Cleanup(func() { writableTree(packDir) })
	pk, err := experiment.CreatePack(t.Context(), ownerPlan, packDir, "test")
	if err != nil {
		t.Fatal(err)
	}
	st, err := pk.OpenSitting(t.Context(), "s000001")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	start := experiment.Object{
		"exam": "x0001",
		"objects": []any{
			experiment.Object{"name": "baseline", "version": "v0", "hash": v0Hash, "model": true},
		},
		"tasks":           []any{"e1"},
		"settings":        experiment.Object{"repeats": 1, "aggregate": "mean", "failure_score": 0, "invalid_reruns": 1},
		"limits":          experiment.Object{"run_seconds": 0.9},
		"solver_model":    "offline",
		"solver_settings": experiment.Object{"reasoning_effort": "max"},
	}
	var emitted []experiment.SlotResult
	_, sitErr := st.Sit(start, map[string]string{"baseline": v0Dir}, 0, func(sr experiment.SlotResult) error {
		emitted = append(emitted, sr)
		return nil
	})
	if sitErr == nil || !strings.Contains(sitErr.Error(), "unsafe file in submission") {
		t.Fatalf("expected exam sitting to abort on collection failure, got %v", sitErr)
	}
	if len(emitted) != 0 {
		t.Fatalf("collection failure must not emit scored/settled exam_run: %v", emitted)
	}
	recorded, err := st.Recorded()
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded.Results) != 0 || recorded.Final != nil {
		t.Fatalf("unexpected exam summary after collection failure: %+v", recorded)
	}
	runsDir := filepath.Join(st.State, "exam/x0001/runs")
	runs, err := os.ReadDir(runsDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 {
		t.Fatalf("collection failure must not trigger implicit retries: got %d runs", len(runs))
	}
	runDir := filepath.Join(runsDir, runs[0].Name())
	meta := readObject(t, filepath.Join(runDir, "out/meta.json"))
	if meta["collection_status"] != "failed" {
		t.Fatalf("unexpected exam run meta: %v", meta)
	}
	if _, err := os.Stat(filepath.Join(runDir, "record.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("exam collection failure must not produce record.json: %v", err)
	}
}
