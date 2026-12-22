package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
)

func TestScenarioSolverProductBindsGatewayRulesAndSeparatesAux(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/messages/count_tokens" {
			http.Error(w, `{"error":{"message":"not found"}}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","model":"alw-test-model","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":12,"output_tokens":4}}`)
	}))
	defer upstream.Close()

	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "test-secret")

	tmp := t.TempDir()
	sc := filepath.Join(tmp, "scenario")
	st := filepath.Join(tmp, "state")
	for _, d := range []string{"tasks/p1", "tasks/e1", "harness", "private/ref", "private/wrong"} {
		if err := os.MkdirAll(filepath.Join(sc, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	put := func(rel, body string, mode os.FileMode) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(sc, rel), []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	put("tasks/p1/task.json", `{"id":"p1"}`+"\n", 0o600)
	put("tasks/e1/task.json", `{"id":"e1"}`+"\n", 0o600)
	put("private/ref/ok.txt", "1\n", 0o600)
	put("private/wrong/ok.txt", "0\n", 0o600)
	put("harness/MANIFEST.md", "# v0\n", 0o600)
	put("harness/start", "#!/bin/sh\nexit 0\n", 0o755)

	put("run.py", `import json, os, urllib.request
if os.environ.get("HB_NO_MODEL") != "1":
    base = os.environ["HB_MODEL_URL"].rstrip("/")
    hdr = {"content-type": "application/json", "x-api-key": os.environ["HB_MODEL_KEY"]}
    aux = urllib.request.Request(base + "/v1/messages/count_tokens?beta=true",
        data=json.dumps({"model": os.environ["HB_MODEL"], "messages": [{"role": "user", "content": "hi"}]}).encode(),
        headers=hdr)
    try:
        urllib.request.urlopen(aux, timeout=5).read()
    except urllib.error.HTTPError:
        pass
    inf = urllib.request.Request(base + "/v1/messages?beta=true",
        data=json.dumps({
            "model": os.environ["HB_MODEL"],
            "max_tokens": int(os.environ["HB_SETTING_max_output_tokens"]),
            "output_config": {"effort": os.environ["HB_SETTING_reasoning_effort"]},
            "messages": [{"role": "user", "content": "solve"}],
        }).encode(),
        headers=hdr)
    urllib.request.urlopen(inf, timeout=5).read()
with open(os.path.join(os.environ["HB_OUT"], "ok.txt"), "w") as f:
    f.write("1\n")
`, 0o600)
	put("score.py", `import json, os
p = os.path.join(os.environ["HB_PRODUCT"], "ok.txt")
s = 1.0 if os.path.isfile(p) and open(p).read().strip() == "1" else 0.0
with open(os.path.join(os.environ["HB_OUT"], "score.json"), "w") as f:
    json.dump({"score": s}, f)
`, 0o600)
	put("enter.sh", "#!/bin/sh\nexec \"$@\"\n", 0o755)
	put("invalid.py", `import json, os, sys
if os.environ.get("HB_NO_MODEL") == "1":
    sys.exit(0)
u = json.load(open(os.path.join(os.environ["HB_RUN"], "usage.json")))
inf, pc = u.get("inference") or {}, u.get("param_checks") or {}
paths = sorted(r["path"] for r in (pc.get("rules") or []))
if inf.get("admitted") != 1 or inf.get("auxiliary_requests") != 1:
    print(f"bad inference counts: {inf}"); sys.exit(10)
if pc.get("checked") != 1 or pc.get("first_failure_path") is not None:
    print(f"param check failed: {pc}"); sys.exit(10)
if paths != ["max_tokens", "model", "output_config.effort"]:
    print(f"missing expected rules: {paths}"); sys.exit(10)
sys.exit(0)
`, 0o600)
	put("dev.sh", "#!/bin/sh\nexit 0\n", 0o755)
	put("evaluation.toml", `solver_product = "claude-code"
rule = "test"
[checks.p1]
reference = "private/ref"
score = 1
empty_score = 0
wrong = "private/wrong"
wrong_score = 0
`, 0o600)
	put("scenario.json", fmt.Sprintf(`{
  "tasks": [{"id": "p1", "files": "tasks/p1"}, {"id": "e1", "files": "tasks/e1"}],
  "split": {"practice": ["p1"], "exam": ["e1"]},
  "commands": {
    "run": ["python3", "-B", "run.py"],
    "score": ["python3", "-B", "score.py"],
    "enter": ["%s/enter.sh"],
    "invalid": ["python3", "-B", "invalid.py"]
  },
  "score": {"file": "score.json", "key": "score"},
  "initial_harness": "harness",
  "limits": {"run_seconds": 30, "score_seconds": 15, "enter_seconds": 15, "run_budget": null, "dev_budget": null, "dev_seconds": 30, "parallel_runs": 1},
  "models": {"solver": "alw-test-model", "developer": "alw-test-model", "upstream_url": %q, "upstream_key_env": "ANTHROPIC_AUTH_TOKEN"},
  "developer": {"command": ["%s/dev.sh"], "delivery_check": "static"},
  "solver_settings": {"reasoning_effort": "max", "max_output_tokens": "65536"},
  "exam": {"compare": {}, "repeats": 1, "aggregate": "mean", "failure_score": 0, "invalid_reruns": 0, "uses": 1}
}`, sc, upstream.URL, sc), 0o600)

	method, err := packagedMethod("default")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	scope := plan.ScenarioScope{Target: "baseline", Repeats: 1}
	p, err := plan.ResolveScenario(sc, st, exe, method, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.TestScenario(t.Context()); err != nil {
		t.Fatal(err)
	}
	p, err = plan.ResolveScenario(sc, st, exe, method, scope)
	if err != nil {
		t.Fatal(err)
	}
	approval, err := p.ScenarioApproval("baseline")
	if err != nil {
		t.Fatal(err)
	}
	sess, err := experiment.OpenUntil(t.Context(), p, approval, "test", nil, "baseline")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { writableTree(sess.State) })
	defer sess.Close()
	rt, err := sess.Start(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Stop()
	if err := rt.Baseline(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(st, "dev/runs/r0001/usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	var usage map[string]any
	if err := json.Unmarshal(raw, &usage); err != nil {
		t.Fatal(err)
	}
	pc, _ := usage["param_checks"].(map[string]any)
	var gotPaths []string
	for _, item := range pc["rules"].([]any) {
		gotPaths = append(gotPaths, item.(map[string]any)["path"].(string))
	}
	slices.Sort(gotPaths)
	if !slices.Equal(gotPaths, []string{"max_tokens", "model", "output_config.effort"}) {
		t.Fatalf("got rule paths %v", gotPaths)
	}
}
