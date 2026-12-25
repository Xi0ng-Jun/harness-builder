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
meta_live = json.loads((cfg_path.parent.parent / "meta.json").read_text())
if meta_live.get("status") != "running":
    sys.stderr.write(f"expected live meta.json status='running', got {meta_live!r}\n")
    sys.exit(3)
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
			outMetaRaw, err := os.ReadFile(filepath.Join(expState, "dev/runs/r0001/out/meta.json"))
			if err != nil {
				t.Fatalf("read out/meta.json for %s: %v", solver, err)
			}
			var outMeta map[string]any
			if err := json.Unmarshal(outMetaRaw, &outMeta); err != nil {
				t.Fatal(err)
			}
			if outMeta["status"] != "finished" {
				t.Fatalf("expected finished out/meta.json status for %s, got %#v", solver, outMeta["status"])
			}
			runStatusRaw, err := os.ReadFile(filepath.Join(expState, "dev/runs/r0001/status.json"))
			if err != nil {
				t.Fatalf("read status.json for %s: %v", solver, err)
			}
			var runStatus map[string]any
			if err := json.Unmarshal(runStatusRaw, &runStatus); err != nil {
				t.Fatal(err)
			}
			if runStatus["status"] != "finished" || runStatus["record_ready"] != true {
				t.Fatalf("unexpected finished status.json for %s: %#v", solver, runStatus)
			}
		})
	}
}

func TestALWMatrixDevContainerWithRealFreezeScenario(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"msg_dev","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":20,"output_tokens":5}}`)
	}))
	defer upstream.Close()

	t.Setenv("HB_TRUSTED_NATIVE", "1")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "test-secret")

	tmp := t.TempDir()
	scDir := filepath.Join(tmp, "dev-scenario")
	stDir := filepath.Join(tmp, "dev-state")
	binDir := filepath.Join(tmp, "bin")
	for _, d := range []string{
		filepath.Join(scDir, "container"),
		filepath.Join(scDir, "harness"),
		filepath.Join(scDir, "tasks/ota"),
		filepath.Join(scDir, "private/ref"),
		binDir,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	renderPy := fmt.Sprintf(`import sys
sys.path.insert(0, "tools")
from pathlib import Path
from alw_matrix import templates_common, templates_developers

sc = Path(%q)
(sc / "common.py").write_text(templates_common.COMMON_PY)
(sc / "container/forward.py").write_text(templates_common.FORWARD_PY)
(sc / "dev_container.py").write_text(templates_developers.DEV_CONTAINER_PY)
(sc / "dev_container.py").chmod(0o755)
`, scDir)
	runPythonInline(t, renderPy)

	// Build an "hb" symlink to the test binary (or check hbclient via hb symlink if binary supports hb,
	// here os.Executable() is harness-builder.test, so build a tiny hb-host binary once in tmp/bin/hb-host!).
	hbHostBin := filepath.Join(binDir, "hb-host")
	buildOut, err := exec.Command("/home/wabiwabi/.cache/hb-go-toolchain/go/bin/go", "build", "-o", hbHostBin, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go build hb-host failed: %v\n%s", err, buildOut)
	}
	fakeClaude := filepath.Join(binDir, "fake-claude")
	writeExec := func(p, body string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeExec(fakeClaude, fmt.Sprintf(`#!/usr/bin/env python3
import json, os, subprocess, sys, urllib.request
from pathlib import Path

# 1. Verify BRIEF.md and research-v2 {bin}/engineering.md are readable, and HB_MATERIALS exists!
brief = Path(os.environ["HB_BRIEF"])
assert brief.is_file(), f"missing brief {brief}"
assert (brief.parent / "engineering.md").is_file(), "missing {bin}/engineering.md"
assert Path(os.environ["HB_MATERIALS"]).is_dir(), f"HB_MATERIALS {os.environ['HB_MATERIALS']} not mounted as dir"

# 2. Verifystock Claude default: CLAUDE_CODE_MAX_OUTPUT_TOKENS must NOT be set, effort must be max!
assert "CLAUDE_CODE_MAX_OUTPUT_TOKENS" not in os.environ, "unexpected CLAUDE_CODE_MAX_OUTPUT_TOKENS override"
assert os.environ.get("CLAUDE_CODE_EFFORT_LEVEL") == "max", "missing CLAUDE_CODE_EFFORT_LEVEL=max"
assert "--effort" in sys.argv and sys.argv[sys.argv.index("--effort") + 1] == "max", f"missing --effort max in {sys.argv}"

# 3. Call real Go hb client (invoked via argv[0] == 'hb') against live opsserver!
hb_link = Path(os.environ["HB_WORKSPACE"]) / ".test-hb-bin/hb"
hb_link.parent.mkdir(parents=True, exist_ok=True)
if not hb_link.exists():
    os.symlink(%q, hb_link)
st = subprocess.check_output([str(hb_link), "status"], text=True)
parsed_st = json.loads(st)
assert parsed_st.get("ok") is True, f"hb status failed: {st}"

# 4. Make a real model request through INNER_BOOT TCP proxy -> Unix socket bridge -> Go gateway!
req = urllib.request.Request(
    os.environ["ANTHROPIC_BASE_URL"] + "/v1/messages?beta=true",
    data=json.dumps({
        "model": os.environ["ANTHROPIC_MODEL"],
        "max_tokens": 32000,
        "output_config": {"effort": "max"},
        "messages": [{"role": "user", "content": "probe"}],
    }).encode(),
    headers={"content-type": "application/json", "x-api-key": os.environ["ANTHROPIC_API_KEY"]},
)
resp = json.loads(urllib.request.urlopen(req, timeout=5).read())
assert resp["id"] == "msg_dev"
print(json.dumps({"type": "result", "ok": True}))
`, hbHostBin))

	// Stub docker verifies --entrypoint, all --mount source paths exist on disk, mount order of brief.parent vs ops/requests,
	// and executes INNER_BOOT substituting container paths /opt/hb-container, /opt/hb-bridge, and /opt/claude-code/bin/claude.
	writeExec(filepath.Join(binDir, "docker"), fmt.Sprintf(`#!/usr/bin/env python3
import os, subprocess, sys
from pathlib import Path

args = sys.argv[1:]
if args[:1] == ["rm"]:
    sys.exit(0)
assert args[:1] == ["run"], f"unexpected docker subcommand: {args}"
assert "--entrypoint" in args, f"missing --entrypoint in docker run: {args}"
ep = args[args.index("--entrypoint") + 1]
assert ep == "/usr/bin/python3", f"unexpected entrypoint: {ep}"

mounts = []
envs = dict(os.environ)
i = 0
while i < len(args):
    if args[i] == "--mount":
        spec = dict(kv.split("=", 1) if "=" in kv else (kv, "true") for kv in args[i + 1].split(","))
        src, dst, ro = Path(spec["src"]), spec["dst"], "readonly" in spec
        assert src.exists(), f"docker bind mount source does not exist on host: {src} -> {dst}"
        mounts.append((src, dst, ro))
        i += 2
    elif args[i] == "-e":
        k, v = args[i + 1].split("=", 1)
        envs[k] = v
        i += 2
    else:
        i += 1

# Verify brief.parent (ro) comes BEFORE ops/requests (rw)!
brief_parent = Path(envs["HB_BRIEF"]).parent
ops_req = Path(envs["HB_OPS"]) / "requests"
idx_bp = next(idx for idx, (s, _, ro) in enumerate(mounts) if s == brief_parent and ro is True)
idx_rq = next(idx for idx, (s, _, ro) in enumerate(mounts) if s == ops_req and ro is False)
assert idx_bp < idx_rq, f"brief.parent ro mount ({idx_bp}) must precede ops/requests rw mount ({idx_rq})"

bridge_src = next(str(s) for s, d, _ in mounts if d == "/opt/hb-bridge")
cont_src = next(str(s) for s, d, _ in mounts if d == "/opt/hb-container")
c_idx = args.index("-c")
code = args[c_idx + 1]
code = code.replace('"/opt/hb-container"', repr(cont_src))
code = code.replace('"/opt/hb-bridge"', repr(bridge_src))
code = code.replace('"/opt/claude-code/bin/claude"', repr(%q))
sys.exit(subprocess.call([ep, "-B", "-c", code], env=envs))
`, fakeClaude))

	if err := os.WriteFile(filepath.Join(scDir, "tasks/ota/task.json"), []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scDir, "private/ref/ok"), []byte("1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scDir, "harness/MANIFEST.md"), []byte("# v0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeExec(filepath.Join(scDir, "harness/start"), "#!/bin/sh\nexit 0\n")
	writeExec(filepath.Join(scDir, "run.py"), "#!/usr/bin/env python3\nimport os; open(os.path.join(os.environ['HB_OUT'],'ok'),'w').write('1')\n")
	writeExec(filepath.Join(scDir, "score.py"), `#!/usr/bin/env python3
import json, os
from pathlib import Path
s = 0.3 if (Path(os.environ["HB_PRODUCT"]) / "ok").is_file() else 0.0
out = Path(os.environ["HB_OUT"]) / "verify/verifier/evaluation"
out.mkdir(parents=True, exist_ok=True)
(out / "metrics.json").write_text(json.dumps({"score": s}) + "\n")
`)
	writeExec(filepath.Join(scDir, "enter.sh"), "#!/bin/sh\nexit 0\n")

	siteJSON := fmt.Sprintf(`{
  "hb_host": %q,
  "developer_container": {
    "product": "claude-code",
    "image": "hb-alw-dev-claude:test",
    "python": "/usr/bin/python3",
    "cpus": 4,
    "memory": "16g",
    "effort": "max",
    "dsh_stock": %q
  }
}`+"\n", hbHostBin, filepath.Join(scDir, "harness"))
	if err := os.WriteFile(filepath.Join(scDir, "site.json"), []byte(siteJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scDir, "evaluation.toml"), []byte(
		"solver_product = \"dsh\"\nrule = \"test\"\n[checks.ota]\nreference = \"private/ref\"\nscore = 0.3\nempty_score = 0.0\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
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
  "limits": {"run_seconds": 300, "score_seconds": 30, "enter_seconds": 30, "run_budget": null, "dev_budget": null, "dev_seconds": 120, "parallel_runs": 1},
  "models": {"solver": "m", "developer": "m", "upstream_url": %q, "upstream_key_env": "ANTHROPIC_AUTH_TOKEN"},
  "developer": {"command": ["python3", "-B", %q], "product": "claude-code", "method": "research-v2", "delivery_check": "static"},
  "solver_settings": {"reasoning_effort": "max"},
  "exam": {"compare": {}, "repeats": 1, "aggregate": "mean", "failure_score": 0, "invalid_reruns": 0, "uses": 1}
}`+"\n", filepath.Join(scDir, "enter.sh"), upstream.URL, filepath.Join(scDir, "dev_container.py"))
	if err := os.WriteFile(filepath.Join(scDir, "scenario.json"), []byte(scenJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	method, err := packagedMethod("research-v2")
	if err != nil {
		t.Fatal(err)
	}
	scope := plan.ScenarioScope{Target: "deliver", Repeats: 1}
	pl, err := plan.ResolveScenario(scDir, stDir, hbHostBin, method, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err := pl.TestScenario(t.Context()); err != nil {
		t.Fatal(err)
	}
	pl, err = plan.ResolveScenario(scDir, stDir, hbHostBin, method, scope)
	if err != nil {
		t.Fatal(err)
	}
	app, err := pl.ScenarioApproval("deliver")
	if err != nil {
		t.Fatal(err)
	}
	sess, err := experiment.OpenUntil(t.Context(), pl, app, "test", nil, "deliver")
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
	rec, err := rt.DevelopSession()
	if err != nil {
		stderr, _ := os.ReadFile(filepath.Join(stDir, "sessions/s0001/developer.stderr"))
		t.Fatalf("rt.DevelopSession() failed: %v\nstderr: %s", err, stderr)
	}
	ag, _ := rec["agent_result"].(map[string]any)
	if ag["exit_code"] != 0 && fmt.Sprint(ag["exit_code"]) != "0" {
		stderr, _ := os.ReadFile(filepath.Join(stDir, "sessions/s0001/developer.stderr"))
		t.Fatalf("developer container exited non-zero: %v\nstderr: %s", ag, stderr)
	}
}

