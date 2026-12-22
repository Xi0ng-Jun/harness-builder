package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"harness-builder/internal/experiment"
	"harness-builder/internal/plan"
	"harness-builder/internal/scenario"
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

func runPythonInline(t *testing.T, script string) string {
	t.Helper()
	out, err := exec.Command("python3", "-B", "-c", script).CombinedOutput()
	if err != nil {
		t.Fatalf("python3 inline failed: %v\n%s", err, out)
	}
	return string(out)
}

func TestALWMatrixRunTemplatesSupportOfflineAccessCheckNoModel(t *testing.T) {
	for _, solver := range []string{"claude-code", "dsh"} {
		t.Run(solver, func(t *testing.T) {
			tmp := t.TempDir()
			scDir := filepath.Join(tmp, "scenario")
			stDir := filepath.Join(tmp, "state")
			binDir := filepath.Join(tmp, "bin")
			alwRepo := filepath.Join(tmp, "AnalogLayoutWorld")
			for _, d := range []string{
				filepath.Join(scDir, "container"),
				filepath.Join(scDir, "harness"),
				filepath.Join(scDir, "tasks/ota"),
				filepath.Join(alwRepo, "tasks/ota"),
				binDir,
			} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}

			// Render actual templates from tools/alw_matrix and syntax-check every Python template string.
			renderPy := fmt.Sprintf(`import sys
sys.path.insert(0, "tools")
from pathlib import Path
from alw_matrix import templates_common, templates_invalid, templates_claude_solver, templates_dsh_solver, templates_developers

for mod in (templates_common, templates_invalid, templates_claude_solver, templates_dsh_solver, templates_developers):
    for name, val in vars(mod).items():
        if name.endswith("_PY"):
            compile(val, f"{mod.__name__}.{name}", "exec")

sc = Path(%q)
(sc / "common.py").write_text(templates_common.COMMON_PY)
(sc / "container/forward.py").write_text(templates_common.FORWARD_PY)
(sc / "run.py").write_text(templates_claude_solver.CLAUDE_RUN_PY if %q == "claude-code" else templates_dsh_solver.DSH_RUN_PY)
`, scDir, solver)
			renderCmd := runPythonInline(t, renderPy)
			if renderCmd != "" {
				t.Log(renderCmd)
			}

			writeExec := func(p, body string) {
				t.Helper()
				if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// Stub docker (for remove_containers and chown_back) and harbor (connects to bridge/gateway.sock and checks 403).
			writeExec(filepath.Join(binDir, "docker"), "#!/bin/sh\nexit 0\n")
			fakeHarbor := filepath.Join(binDir, "harbor")
			writeExec(fakeHarbor, `#!/usr/bin/env python3
import json, os, socket, sys
from pathlib import Path

cfg_path = Path(sys.argv[sys.argv.index("--config") + 1])
cfg = json.loads(cfg_path.read_text())
job_name = cfg["job_name"]
jobs_dir = Path(cfg["jobs_dir"])
overlay = json.loads((cfg_path.parent / "compose.yaml").read_text())
vols = overlay["services"]["main"]["volumes"]
bridge_dir = next(Path(v.split(":")[0]) for v in vols if ":/opt/hb-bridge:" in v)
cred = (bridge_dir / "credential").read_text()

sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
sock.settimeout(3.0)
sock.connect(str(bridge_dir / "gateway.sock"))
body = json.dumps({"model": "m", "output_config": {"effort": "max"}, "messages": [{"role": "user", "content": "hi"}]}).encode()
req = (
    b"POST /v1/messages HTTP/1.1\r\nHost: localhost\r\nContent-Type: application/json\r\n"
    + f"x-api-key: {cred}\r\nContent-Length: {len(body)}\r\nConnection: close\r\n\r\n".encode()
    + body
)
sock.sendall(req)
resp = b""
while True:
    chunk = sock.recv(4096)
    if not chunk:
        break
    resp += chunk
sock.close()
if cred == "no-model":
    if b"403 Forbidden" not in resp:
        sys.stderr.write(f"expected 403 under HB_NO_MODEL=1, got {resp!r}\n")
        sys.exit(2)
elif b"200 OK" not in resp:
    sys.stderr.write(f"expected 200 OK under real gateway, got {resp!r}\n")
    sys.exit(2)

(cfg_path.parent / "isolation.json").write_text(json.dumps({
    "network_none": True, "not_privileged": True,
    "required_mounts_readonly": True, "only_expected_mounts": True,
}) + "\n")
trial = jobs_dir / job_name / "trial-001" / "agent" / "hb"
ws = trial / "workspace"
ws.mkdir(parents=True, exist_ok=True)
# Simulate symlinks, FIFOs, and hardlinks left inside trial output that previously tripped Go seal()!
(ws / "regular.txt").write_text("ok\n")
os.link(ws / "regular.txt", ws / "hardlink.txt")
os.symlink("/opt/analog-layout/pdks/sky130", ws / "pdk_link")
os.mkfifo(ws / "eda.fifo")
(trial / "run.json").write_text(json.dumps({
    "started": True, "timed_out": False, "seconds": 0.1, "dsh_completed": True,
}) + "\n")
`)
			if err := os.WriteFile(filepath.Join(alwRepo, "tasks/ota/task.toml"),
				[]byte("[agent]\ntimeout_sec = 10800\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(scDir, "harness/MANIFEST.md"), []byte("# v0\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			writeExec(filepath.Join(scDir, "harness/start"), "#!/bin/sh\nexit 0\n")
			writeExec(filepath.Join(scDir, "score.py"), `#!/usr/bin/env python3
import json, os
from pathlib import Path
out = Path(os.environ["HB_OUT"]) / "verify/verifier/evaluation"
out.mkdir(parents=True, exist_ok=True)
(out / "metrics.json").write_text(json.dumps({"score": 0.0}) + "\n")
`)
			writeExec(filepath.Join(scDir, "enter.sh"), "#!/bin/sh\nexit 0\n")

			siteJSON := fmt.Sprintf(`{
  "agent_image": "fake-image:1",
  "harbor": %q,
  "alw_repo": %q,
  "reserve_seconds": 900,
  "stop_grace_seconds": 300
}`+"\n", fakeHarbor, alwRepo)
			if err := os.WriteFile(filepath.Join(scDir, "site.json"), []byte(siteJSON), 0o644); err != nil {
				t.Fatal(err)
			}
			settingsJSON := `{"reasoning_effort": "max"}`
			scenJSON := fmt.Sprintf(`{
  "tasks": [{"id": "ota", "files": "tasks/ota"}, {"id": "e1"}],
  "split": {"practice": ["ota"], "exam": ["e1"]},
  "commands": {
    "run": ["python3", "-B", "run.py"],
    "score": ["python3", "-B", "score.py"],
    "enter": [%q]
  },
  "score": {"file": "verify/verifier/evaluation/metrics.json", "key": "score"},
  "initial_harness": "harness",
  "limits": {"run_seconds": 11700, "score_seconds": 30, "enter_seconds": 30, "run_budget": null, "dev_budget": null, "dev_seconds": 60, "parallel_runs": 1},
  "models": {"solver": "m", "developer": "m", "upstream_url": "http://127.0.0.1:9", "upstream_key_env": "ANTHROPIC_AUTH_TOKEN"},
  "developer": {"command": ["/bin/true"], "delivery_check": "static"},
  "solver_settings": %s,
  "exam": {"compare": {}, "repeats": 1, "aggregate": "mean", "failure_score": 0, "invalid_reruns": 0, "uses": 1}
}`+"\n", filepath.Join(scDir, "enter.sh"), settingsJSON)
			if err := os.WriteFile(filepath.Join(scDir, "scenario.json"), []byte(scenJSON), 0o644); err != nil {
				t.Fatal(err)
			}

			t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
			sc, err := scenario.Load(scDir)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := runAccessCheck(t.Context(), sc, stDir, "ota", legacyOptions{seconds: 1020, failFast: true})
			if err != nil {
				t.Fatal(err)
			}
			if rec["ok"] != true {
				stderr, _ := os.ReadFile(filepath.Join(stDir, "access-checks/c0001/run-logs/run.stderr"))
				metaRaw, _ := os.ReadFile(filepath.Join(stDir, "access-checks/c0001/run-out/meta.json"))
				raw, _ := json.MarshalIndent(rec, "", "  ")
				t.Fatalf("runAccessCheck failed for %s:\n%s\nmeta: %s\nstderr: %s", solver, raw, metaRaw, stderr)
			}

			// Now also run Go's full experiment baseline (including gateway param_checks + seal(dir)!)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":10,"output_tokens":2}}`)
			}))
			defer upstream.Close()
			t.Setenv("HB_TRUSTED_NATIVE", "1")
			t.Setenv("ANTHROPIC_AUTH_TOKEN", "test-secret")
			if err := os.MkdirAll(filepath.Join(scDir, "private/ref"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(scDir, "private/ref/ok"), []byte("1"), 0o644); err != nil {
				t.Fatal(err)
			}
			writeExec(filepath.Join(scDir, "score.py"), `#!/usr/bin/env python3
import json, os
from pathlib import Path
prod = Path(os.environ["HB_PRODUCT"])
s = 0.3 if (prod / "ok").is_file() else 0.0
out = Path(os.environ["HB_OUT"]) / "verify/verifier/evaluation"
out.mkdir(parents=True, exist_ok=True)
(out / "metrics.json").write_text(json.dumps({"score": s}) + "\n")
`)
			evalTOML := fmt.Sprintf("solver_product = %q\nrule = \"test\"\n[checks.ota]\nreference = \"private/ref\"\nscore = 0.3\nempty_score = 0.0\n", solver)
			if err := os.WriteFile(filepath.Join(scDir, "evaluation.toml"), []byte(evalTOML), 0o644); err != nil {
				t.Fatal(err)
			}
			scenWithUpstream := fmt.Sprintf(`{
  "tasks": [{"id": "ota", "files": "tasks/ota"}, {"id": "e1"}],
  "split": {"practice": ["ota"], "exam": ["e1"]},
  "commands": {
    "run": ["python3", "-B", "run.py"],
    "score": ["python3", "-B", "score.py"],
    "enter": [%q]
  },
  "score": {"file": "verify/verifier/evaluation/metrics.json", "key": "score"},
  "initial_harness": "harness",
  "limits": {"run_seconds": 11700, "score_seconds": 30, "enter_seconds": 30, "run_budget": null, "dev_budget": null, "dev_seconds": 60, "parallel_runs": 1},
  "models": {"solver": "m", "developer": "m", "upstream_url": %q, "upstream_key_env": "ANTHROPIC_AUTH_TOKEN"},
  "developer": {"command": ["/bin/true"], "delivery_check": "static"},
  "solver_settings": %s,
  "exam": {"compare": {}, "repeats": 1, "aggregate": "mean", "failure_score": 0, "invalid_reruns": 0, "uses": 1}
}`+"\n", filepath.Join(scDir, "enter.sh"), upstream.URL, settingsJSON)
			if err := os.WriteFile(filepath.Join(scDir, "scenario.json"), []byte(scenWithUpstream), 0o644); err != nil {
				t.Fatal(err)
			}
			method, err := packagedMethod("default")
			if err != nil {
				t.Fatal(err)
			}
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			expState := filepath.Join(tmp, "exp-state")
			scope := plan.ScenarioScope{Target: "baseline", Repeats: 1}
			pl, err := plan.ResolveScenario(scDir, expState, exe, method, scope)
			if err != nil {
				t.Fatal(err)
			}
			if err := pl.TestScenario(t.Context()); err != nil {
				t.Fatal(err)
			}
			pl, err = plan.ResolveScenario(scDir, expState, exe, method, scope)
			if err != nil {
				t.Fatal(err)
			}
			app, err := pl.ScenarioApproval("baseline")
			if err != nil {
				t.Fatal(err)
			}
			sess, err := experiment.OpenUntil(t.Context(), pl, app, "test", nil, "baseline")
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
				t.Fatalf("rt.Baseline() (including seal()) failed for %s: %v", solver, err)
			}
		})
	}
}

