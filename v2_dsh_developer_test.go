package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"harness-builder/internal/experiment"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/site"
)

type v2ObservedCall struct {
	Method         string `json:"method"`
	Path           string `json:"path"`
	Model          string `json:"model,omitempty"`
	Effort         string `json:"output_config_effort,omitempty"`
	Stream         bool   `json:"stream,omitempty"`
	SawBriefMarker bool   `json:"saw_brief_marker,omitempty"`
}

func locateRealDSHAssets(t *testing.T) (repoDir, nodeBin, dshNpmDir, version string) {
	t.Helper()
	var err error
	repoDir, err = os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	nodeBin, err = exec.LookPath("node")
	if err != nil {
		t.Skip("node not installed")
	}
	dshNpmDir = os.Getenv("HB_TEST_DSH_NPM")
	if dshNpmDir == "" {
		if home, herr := os.UserHomeDir(); herr == nil {
			cand := filepath.Join(home, ".npm-global/lib/node_modules/@deepseek-ai/dsh")
			if st, serr := os.Stat(filepath.Join(cand, "lib/bin.js")); serr == nil && st.Mode().IsRegular() {
				dshNpmDir = cand
			}
		}
	}
	if dshNpmDir == "" {
		if bin, lerr := exec.LookPath("dsh"); lerr == nil {
			if real, rerr := filepath.EvalSymlinks(bin); rerr == nil {
				cand := filepath.Dir(filepath.Dir(real))
				if st, serr := os.Stat(filepath.Join(cand, "lib/bin.js")); serr == nil && st.Mode().IsRegular() {
					dshNpmDir = cand
				}
			}
		}
	}
	if dshNpmDir == "" {
		t.Skip("real @deepseek-ai/dsh package not installed")
	}
	out, err := exec.Command(nodeBin, filepath.Join(dshNpmDir, "lib/bin.js"), "--version").Output()
	if err != nil {
		t.Fatalf("probe real dsh --version: %v", err)
	}
	version = strings.TrimSpace(string(out))
	if version == "" {
		t.Fatal("empty dsh --version output")
	}
	return repoDir, nodeBin, dshNpmDir, version
}

func startV2ControlledUpstream(t *testing.T, marker string, toolCmd func(turn int) string) (*httptest.Server, func() []v2ObservedCall) {
	t.Helper()
	var mu sync.Mutex
	var observed []v2ObservedCall
	postTurns := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "test-secret" {
			http.Error(w, `{"error":{"message":"bad upstream key"}}`, http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if r.Method == http.MethodGet {
			mu.Lock()
			observed = append(observed, v2ObservedCall{Method: r.Method, Path: r.URL.Path})
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"data":[{"id":"dsh-dev-v2"}]}`)
			return
		}
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		model, _ := body["model"].(string)
		stream, _ := body["stream"].(bool)
		var effort string
		if oc, ok := body["output_config"].(map[string]any); ok {
			effort, _ = oc["effort"].(string)
		}
		msgsRaw, _ := json.Marshal(body["messages"])
		sawMarker := marker != "" && strings.Contains(string(msgsRaw), marker)

		mu.Lock()
		postTurns++
		turn := postTurns
		observed = append(observed, v2ObservedCall{
			Method:         r.Method,
			Path:           r.URL.Path,
			Model:          model,
			Effort:         effort,
			Stream:         stream,
			SawBriefMarker: sawMarker,
		})
		mu.Unlock()

		cmd := ""
		if toolCmd != nil {
			cmd = toolCmd(turn)
		}
		var block, delta map[string]any
		stopReason := "end_turn"
		if cmd != "" {
			stopReason = "tool_use"
			block = map[string]any{"type": "tool_use", "id": fmt.Sprintf("hb_v2_%d", turn), "name": "bash", "input": map[string]any{}}
			argJSON, _ := json.Marshal(map[string]any{"description": "Prepare researcher snapshot", "command": cmd})
			delta = map[string]any{"type": "input_json_delta", "partial_json": string(argJSON)}
		} else {
			block = map[string]any{"type": "text", "text": ""}
			delta = map[string]any{"type": "text_delta", "text": "done"}
		}
		events := []map[string]any{
			{"type": "message_start", "message": map[string]any{
				"id": fmt.Sprintf("msg_v2_%d", turn), "type": "message", "role": "assistant",
				"content": []any{}, "model": model, "stop_reason": nil,
				"usage": map[string]any{"input_tokens": 100, "output_tokens": 0},
			}},
			{"type": "content_block_start", "index": 0, "content_block": block},
			{"type": "content_block_delta", "index": 0, "delta": delta},
			{"type": "content_block_stop", "index": 0},
			{"type": "message_delta", "delta": map[string]any{"stop_reason": stopReason}, "usage": map[string]any{"output_tokens": 20}},
			{"type": "message_stop"},
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range events {
			line, _ := json.Marshal(ev)
			fmt.Fprintf(w, "data: %s\n\n", line)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, func() []v2ObservedCall {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(observed)
	}
}

func parseDSHRouteOverlay(t *testing.T, path string) (model, modelEffort, providerEffort, apiKeyEnv string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "test-secret") || strings.Contains(string(raw), "hb-") {
		t.Fatalf("route.yml leaked secret material")
	}
	var rows []map[string]any
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("decode route.yml: %v", err)
	}
	for _, r := range rows {
		cfg, _ := r["config"].(map[string]any)
		switch r["id"] {
		case "agent-default-model":
			model, _ = cfg["model"].(string)
			modelEffort, _ = cfg["reasoningEffort"].(string)
		case "llm-deepseek":
			providerEffort, _ = cfg["reasoningEffort"].(string)
			apiKeyEnv, _ = cfg["apiKeyEnv"].(string)
		}
	}
	return model, modelEffort, providerEffort, apiKeyEnv
}

func readDevSessionEvents(t *testing.T, logDir, sessionID string) (started, finished experiment.Object) {
	t.Helper()
	_, err := ledger.Read(logDir, func(r ledger.Record) error {
		v, err := identity.Decode(r.Data)
		if err != nil {
			return err
		}
		d, _ := v.(experiment.Object)
		if d["session"] != sessionID {
			return nil
		}
		switch r.Kind {
		case "dev_session_started":
			started = d
		case "dev_session_finished":
			finished = d
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return started, finished
}

func TestV2RealDSHDeveloperSession(t *testing.T) {
	repoDir, nodeBin, dshNpmDir, dshVersion := locateRealDSHAssets(t)
	runMJS := filepath.Join(repoDir, "src/harness_builder/products/dsh/install/run.mjs")
	prepareMJS := filepath.Join(repoDir, "src/harness_builder/products/dsh/install/prepare.mjs")
	const briefMarker = "p1_v2_brief_marker"

	runCase := func(t *testing.T, effort, method string, useSnapshot bool) {
		t.Helper()
		tempHome := filepath.Join(t.TempDir(), "temp-home")
		if err := os.MkdirAll(tempHome, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", tempHome)
		t.Setenv("HB_TRUSTED_NATIVE", "1")
		t.Setenv("ANTHROPIC_AUTH_TOKEN", "test-secret")

		launchTrace := filepath.Join(t.TempDir(), "launched-programs.txt")
		toolHook := func(turn int) string {
			if useSnapshot && turn == 1 {
				return fmt.Sprintf("%q %q --npm %q \"$HB_WORKSPACE/researcher/product\" && hb researcher save && hb researcher use r1", nodeBin, prepareMJS, dshNpmDir)
			}
			return ""
		}
		srv, getObserved := startV2ControlledUpstream(t, briefMarker, toolHook)
		t.Setenv("ANTHROPIC_BASE_URL", srv.URL)

		rtDir := filepath.Join(t.TempDir(), "dsh-real-rt")
		if err := os.MkdirAll(filepath.Join(rtDir, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}
		dshScript := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" != \"--version\" ]; then echo dsh >> %q; fi\nexec %q %q \"$@\"\n",
			launchTrace, nodeBin, filepath.Join(dshNpmDir, "lib/bin.js"))
		snapScript := fmt.Sprintf("#!/bin/sh\necho dsh-from-snapshot >> %q\nexec %q %q %q \"$@\"\n",
			launchTrace, nodeBin, runMJS, dshNpmDir)
		if err := os.WriteFile(filepath.Join(rtDir, "bin/dsh"), []byte(dshScript), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rtDir, "bin/dsh-from-snapshot"), []byte(snapScript), 0o755); err != nil {
			t.Fatal(err)
		}

		root := t.TempDir()
		t.Chdir(root)
		for _, d := range []string{"cases/" + briefMarker + "/input", "cases/e1/input", "grading", "private/" + briefMarker + "/ref", "private/" + briefMarker + "/wrong", "private/e1/ref", "private/e1/wrong"} {
			if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		put := func(rel, body string, mode os.FileMode) {
			if err := os.WriteFile(filepath.Join(root, rel), []byte(body), mode); err != nil {
				t.Fatal(err)
			}
		}
		put("cases/"+briefMarker+"/instruction.md", "practice instruction\n", 0o600)
		put("cases/e1/instruction.md", "exam instruction\n", 0o600)
		put("grading/rule.md", "ok\n", 0o600)
		put("grading/grade", finalizeGrader, 0o755)
		put("private/"+briefMarker+"/ref/answer.txt", "ok", 0o600)
		put("private/"+briefMarker+"/wrong/answer.txt", "no", 0o600)
		put("private/e1/ref/answer.txt", "ok", 0o600)
		put("private/e1/wrong/answer.txt", "no", 0o600)

		if _, err := site.Prepare(root, site.Options{
			Local: true, Apply: true, Model: "dsh-dev-v2", ExtraProducts: map[string]string{"dsh": rtDir},
		}); err != nil {
			t.Fatal(err)
		}
		sitePath := filepath.Join(root, "site.toml")
		siteRaw, err := os.ReadFile(sitePath)
		if err != nil {
			t.Fatal(err)
		}
		var siteDoc map[string]any
		if err := toml.Unmarshal(siteRaw, &siteDoc); err != nil {
			t.Fatalf("unmarshal site.toml: %v", err)
		}
		siteDoc["developer"] = map[string]any{"args": []string{"--effort", effort}}
		siteDoc["reserve_seconds"] = 0.1
		patchedSite, err := toml.Marshal(siteDoc)
		if err != nil {
			t.Fatalf("marshal site.toml: %v", err)
		}
		put("site.toml", string(patchedSite), 0o600)

		put("project.toml", fmt.Sprintf(`format = 2
name = "v2-real-dsh-dev"
[tasks]
path = "cases"
practice = [%q]
exam = ["e1"]
[agent]
product = "dsh"
model = "dsh-dev-v2"
hours_per_task = 0.005
settings = { reasoning_effort = "max" }
[evaluation]
rule = "grading/rule.md"
command = ["./grade"]
artifact = "answer.txt"
[evaluation.checks.%s]
reference = "private/%s/ref"
wrong = "private/%s/wrong"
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
product = "dsh"
model = "dsh-dev-v2"
method = %q
hours = 0.05
requests = 10
`, briefMarker, briefMarker, briefMarker, briefMarker, method), 0o600)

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
		if err := pl.Configure("120s", "60s"); err != nil {
			t.Fatal(err)
		}
		s, err := experiment.Open(t.Context(), pl, pl.ID, "test", nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { writableTree(s.State) })
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		rt, err := s.Start(ctx)
		if err != nil {
			s.Close()
			t.Fatal(err)
		}

		reply, err := rt.DevelopSession()
		if err != nil {
			rt.Stop()
			s.Close()
			t.Fatalf("DevelopSession 1: %v", err)
		}
		targetSession, _ := reply["session"].(string)
		wantBinary := "dsh"
		if useSnapshot {
			reply2, err := rt.DevelopSession()
			if err != nil {
				rt.Stop()
				s.Close()
				t.Fatalf("DevelopSession 2 (snapshot): %v", err)
			}
			targetSession, _ = reply2["session"].(string)
			wantBinary = "dsh-from-snapshot"
		}
		rt.Stop()
		s.Close()

		traceBytes, err := os.ReadFile(launchTrace)
		if err != nil {
			t.Fatalf("read launch trace: %v", err)
		}
		launched := strings.Fields(string(traceBytes))
		if len(launched) == 0 || launched[len(launched)-1] != wantBinary {
			t.Fatalf("launched programs = %v, want last = %q", launched, wantBinary)
		}

		sessDir := filepath.Join(s.State, "sessions", targetSession)
		briefRaw, err := os.ReadFile(filepath.Join(sessDir, "BRIEF.md"))
		if err != nil || !strings.Contains(string(briefRaw), briefMarker) {
			t.Fatalf("BRIEF.md missing marker %q (err=%v)", briefMarker, err)
		}
		routeModel, routeModelEffort, routeProvEffort, apiKeyEnv := parseDSHRouteOverlay(t, filepath.Join(sessDir, "home/.dsh/route.yml"))
		if routeModel != "dsh-dev-v2" || routeModelEffort != effort || routeProvEffort != effort || apiKeyEnv != "HB_MODEL_KEY" {
			t.Fatalf("route.yml mismatch: model=%q modelEffort=%q providerEffort=%q apiKeyEnv=%q", routeModel, routeModelEffort, routeProvEffort, apiKeyEnv)
		}

		calls := getObserved()
		var lastInference *v2ObservedCall
		for i := range calls {
			if calls[i].Method == http.MethodPost && strings.HasSuffix(calls[i].Path, "/v1/messages") {
				lastInference = &calls[i]
			}
		}
		if lastInference == nil {
			t.Fatalf("no POST /v1/messages observed: %+v", calls)
		}
		if lastInference.Model != "dsh-dev-v2" || lastInference.Effort != effort || !lastInference.SawBriefMarker {
			t.Fatalf("upstream received %+v, want model=dsh-dev-v2 effort=%q saw_brief_marker=true", *lastInference, effort)
		}

		started, finished := readDevSessionEvents(t, s.Log, targetSession)
		agentRes, _ := finished["agent_result"].(experiment.Object)
		if fmt.Sprint(agentRes["exit_code"]) != "0" || agentRes["timed_out"] != false || agentRes["error"] != nil {
			stderrRaw, _ := os.ReadFile(filepath.Join(sessDir, "developer.stderr"))
			t.Fatalf("agent_result = %v (stderr=%s)", agentRes, stderrRaw)
		}
		usage, _ := finished["usage"].(experiment.Object)
		pc, _ := usage["param_checks"].(experiment.Object)
		rawRules, _ := pc["rules"].([]any)
		var rulePaths []string
		for _, item := range rawRules {
			if rm, ok := item.(experiment.Object); ok {
				if p, ok := rm["path"].(string); ok {
					rulePaths = append(rulePaths, p)
				}
			}
		}
		if !slices.Equal(rulePaths, []string{"model"}) {
			t.Fatalf("developer gateway param_checks.rules paths = %v, want [model]", rulePaths)
		}

		sanitizedSummary, _ := json.Marshal(map[string]any{
			"dsh_version":          dshVersion,
			"method":               method,
			"session":              targetSession,
			"researcher":           started["researcher"],
			"selected_launcher":    launched[len(launched)-1],
			"brief_marker_present": true,
			"route_yml": map[string]any{
				"model":                   routeModel,
				"model_reasoning_effort":  routeModelEffort,
				"provider_effort":         routeProvEffort,
				"api_key_env_placeholder": apiKeyEnv,
			},
			"upstream_received": lastInference,
			"receipt_sanitized": map[string]any{
				"requests":             usage["requests"],
				"in_flight_at_close":   usage["in_flight_at_close"],
				"successful_responses": usage["successful_responses"],
				"upstream_errors":      usage["upstream_errors"],
				"inference":            usage["inference"],
				"param_checks_checked": pc["checked"],
				"first_failure_path":   pc["first_failure_path"],
				"actual_checked_rules": rulePaths,
			},
			"agent_exit": map[string]any{
				"exit_code": agentRes["exit_code"],
				"timed_out": agentRes["timed_out"],
				"error":     agentRes["error"],
			},
		})
		t.Logf("V2_SANITIZED_EVIDENCE: %s", sanitizedSummary)
	}

	t.Run("default_effort_max", func(t *testing.T) {
		runCase(t, "max", "default", false)
	})
	t.Run("default_effort_high_control", func(t *testing.T) {
		runCase(t, "high", "default", false)
	})
	t.Run("research_v2_snapshot_effort_max", func(t *testing.T) {
		runCase(t, "max", "research-v2", true)
	})
}
