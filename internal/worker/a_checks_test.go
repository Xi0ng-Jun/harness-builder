package worker

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"harness-builder/internal/gateway"
)

func TestA21ParamVerificationFullMatrix(t *testing.T) {
	g, url := startMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"model":"m","usage":{"input_tokens":1,"output_tokens":1}}`)
	})
	metaDSH := `{"backend":"trusted-native","isolation_passed":false,"agent_started":true,"model":"m","settings":{"reasoning_effort":"max"}}`
	metaClaude := `{"backend":"trusted-native","isolation_passed":false,"agent_started":true,"model":"m","settings":{"reasoning_effort":"max","max_output_tokens":100}}`

	for _, n := range []int{32, 33, 40} {
		t.Run(fmt.Sprintf("%d_valid_groups", n), func(t *testing.T) {
			key, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", dshMaxRules(t))
			for i := 0; i < n; i++ {
				sendJSON(t, "POST", url+"/v1/messages", key, fmt.Sprintf(`{"model":"m","output_config":{"effort":"max"},"metadata":{"tag":%d},"messages":[]}`, i))
			}
			receipt, _ := g.CloseKey(key, time.Second)
			scene, runDir := setupDSHRunScene(t, "", metaDSH)
			if code, reason := runInvalidInDir(t, scene, runDir, receipt); code != 0 {
				t.Fatalf("%d valid groups failed: code=%d reason=%q", n, code, reason)
			}
		})
	}

	for _, n := range []int{33, 40} {
		t.Run(fmt.Sprintf("only_%dth_wrong", n), func(t *testing.T) {
			key, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", dshMaxRules(t))
			for i := 0; i < n; i++ {
				eff := "max"
				if i == n-1 {
					eff = "low"
				}
				sendJSON(t, "POST", url+"/v1/messages", key, fmt.Sprintf(`{"model":"m","output_config":{"effort":%q},"metadata":{"tag":%d},"messages":[]}`, eff, i))
			}
			receipt, _ := g.CloseKey(key, time.Second)
			scene, runDir := setupDSHRunScene(t, "", metaDSH)
			if code, reason := runInvalidInDir(t, scene, runDir, receipt); code != 10 || reason != "gateway did not observe the configured output_config.effort" {
				t.Fatalf("only %dth wrong: code=%d reason=%q", n, code, reason)
			}
		})
	}

	t.Run("long_object_valid_and_invalid", func(t *testing.T) {
		extra := strings.Repeat("x", 500)
		for _, tc := range []struct {
			effort string
			want   int
		}{{"max", 0}, {"low", 10}} {
			key, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", dshMaxRules(t))
			sendJSON(t, "POST", url+"/v1/messages", key, fmt.Sprintf(`{"model":"m","output_config":{"effort":%q,"extra":%q},"messages":[]}`, tc.effort, extra))
			receipt, _ := g.CloseKey(key, time.Second)
			scene, runDir := setupDSHRunScene(t, "", metaDSH)
			code, reason := runInvalidInDir(t, scene, runDir, receipt)
			if code != tc.want {
				t.Fatalf("effort=%s got code=%d reason=%q want %d", tc.effort, code, reason, tc.want)
			}
		}
	})

	t.Run("integer_type_and_missing_field", func(t *testing.T) {
		for _, tc := range []struct {
			name, body string
			want       int
			wantSub    string
		}{
			{"int_ok", `{"model":"m","output_config":{"effort":"max"},"max_tokens":100,"messages":[]}`, 0, ""},
			{"str_bad", `{"model":"m","output_config":{"effort":"max"},"max_tokens":"100","messages":[]}`, 10, "max_tokens"},
			{"float_bad", `{"model":"m","output_config":{"effort":"max"},"max_tokens":100.0,"messages":[]}`, 10, "max_tokens"},
			{"bool_bad", `{"model":"m","output_config":{"effort":"max"},"max_tokens":true,"messages":[]}`, 10, "max_tokens"},
			{"missing_bad", `{"model":"m","output_config":{"effort":"max"},"messages":[]}`, 10, "max_tokens"},
		} {
			key, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", claudeRules(t, "max", 100))
			sendJSON(t, "POST", url+"/v1/messages", key, tc.body)
			receipt, _ := g.CloseKey(key, time.Second)
			scene, runDir := setupProductScene(t, "claude-code", `{"reasoning_effort":"max","max_output_tokens":100}`, "", metaClaude)
			code, reason := runInvalidInDir(t, scene, runDir, receipt)
			if code != tc.want || (tc.wantSub != "" && !strings.Contains(reason, tc.wantSub)) {
				t.Fatalf("%s: code=%d reason=%q want (%d, %q)", tc.name, code, reason, tc.want, tc.wantSub)
			}
		}
	})

	t.Run("ordinary_program_model_only", func(t *testing.T) {
		scene := t.TempDir()
		runDir := t.TempDir()
		file(t, scene+"/site.json", `{"backend":"trusted-native","tasks_dir":"tasks"}`)
		file(t, runDir+"/out/meta.json", `{"backend":"trusted-native","agent_started":true,"model":"m"}`)
		key, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", []gateway.Rule{{Name: "model", Path: "model", Value: "m"}})
		for i := 0; i < 33; i++ {
			sendJSON(t, "POST", url+"/v1/messages", key, fmt.Sprintf(`{"model":"m","metadata":{"tag":%d},"messages":[]}`, i))
		}
		receipt, _ := g.CloseKey(key, time.Second)
		if code, reason := runInvalidInDir(t, scene, runDir, receipt); code != 0 {
			t.Fatalf("ordinary 33 valid groups failed: code=%d reason=%q", code, reason)
		}
	})
}

func TestA22InFlightTimings(t *testing.T) {
	metaDSH := `{"backend":"trusted-native","isolation_passed":false,"agent_started":true,"model":"m","settings":{"reasoning_effort":"max"}}`

	t.Run("bad_in_flight_caught_before_and_after_close", func(t *testing.T) {
		for _, releaseBeforeClose := range []bool{false, true} {
			entered := make(chan struct{}, 2)
			release := make(chan struct{})
			var n int
			g, url := startMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
				n++
				if n == 2 {
					entered <- struct{}{}
					<-release
				}
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"model":"m","usage":{"input_tokens":1,"output_tokens":1}}`)
			})
			key, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", dshMaxRules(t))
			sendJSON(t, "POST", url+"/v1/messages", key, `{"model":"m","output_config":{"effort":"max"},"messages":[]}`)
			done := make(chan struct{})
			go func() {
				defer close(done)
				sendJSON(t, "POST", url+"/v1/messages", key, `{"model":"m","output_config":{"effort":"low"},"messages":[]}`)
			}()
			<-entered
			if releaseBeforeClose {
				close(release)
				<-done
			}
			receipt, err := g.CloseKey(key, 20*time.Millisecond)
			if err != nil {
				t.Fatal(err)
			}
			if !releaseBeforeClose {
				close(release)
				<-done
			}
			scene, runDir := setupDSHRunScene(t, "", metaDSH)
			code, reason := runInvalidInDir(t, scene, runDir, receipt)
			if code != 10 || reason != "gateway did not observe the configured output_config.effort" {
				t.Fatalf("releaseBefore=%v: code=%d reason=%q", releaseBeforeClose, code, reason)
			}
		}
	})

	t.Run("good_in_flight_and_all_in_flight", func(t *testing.T) {
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		g, url := startMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
			entered <- struct{}{}
			<-release
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"model":"m","usage":{"input_tokens":1,"output_tokens":1}}`)
		})
		// All in-flight: must fail as incomplete (no settled response).
		kAll, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", dshMaxRules(t))
		done := make(chan struct{})
		go func() {
			defer close(done)
			sendJSON(t, "POST", url+"/v1/messages", kAll, `{"model":"m","output_config":{"effort":"max"},"messages":[]}`)
		}()
		<-entered
		receipt, _ := g.CloseKey(kAll, 20*time.Millisecond)
		close(release)
		<-done
		scene, runDir := setupDSHRunScene(t, "", metaDSH)
		if code, reason := runInvalidInDir(t, scene, runDir, receipt); code != 10 || !strings.Contains(reason, "incomplete request accounting") {
			t.Fatalf("all-in-flight: code=%d reason=%q", code, reason)
		}
	})
}

func TestA51AuxiliaryClassificationAndVerdicts(t *testing.T) {
	metaDSH := `{"backend":"trusted-native","isolation_passed":false,"agent_started":true,"model":"m","settings":{"reasoning_effort":"max"}}`
	var mode string
	g, url := startMockGateway(t, func(w http.ResponseWriter, r *http.Request) {
		switch mode {
		case "inf503":
			if r.Method == "GET" {
				w.WriteHeader(200)
				fmt.Fprint(w, `{"data":[]}`)
				return
			}
			w.WriteHeader(503)
			return
		case "inf400":
			w.WriteHeader(400)
			return
		default:
			if strings.Contains(r.URL.Path, "count_tokens") {
				w.WriteHeader(404)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"model":"m","usage":{"input_tokens":1,"output_tokens":1}}`)
		}
	})

	t.Run("aux_plus_valid_inference_passes", func(t *testing.T) {
		mode = "ok"
		key, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", dshMaxRules(t))
		sendJSON(t, "GET", url+"/v1/models", key, "")
		sendJSON(t, "POST", url+"/v1/messages/count_tokens?beta=true", key, `{"model":"m","messages":[]}`)
		sendJSON(t, "POST", url+"/v1/messages", key, `{"model":"m","output_config":{"effort":"max"},"messages":[]}`)
		receipt, _ := g.CloseKey(key, time.Second)
		scene, runDir := setupDSHRunScene(t, "", metaDSH)
		if code, reason := runInvalidInDir(t, scene, runDir, receipt); code != 0 {
			t.Fatalf("aux + valid inf failed: code=%d reason=%q", code, reason)
		}
	})

	t.Run("aux_only_fails", func(t *testing.T) {
		mode = "ok"
		key, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", dshMaxRules(t))
		sendJSON(t, "GET", url+"/v1/models", key, "")
		receipt, _ := g.CloseKey(key, time.Second)
		scene, runDir := setupDSHRunScene(t, "", metaDSH)
		if code, reason := runInvalidInDir(t, scene, runDir, receipt); code != 10 || reason != "no model requests recorded" {
			t.Fatalf("aux-only: code=%d reason=%q", code, reason)
		}
	})

	t.Run("aux_200_inf_503_fails", func(t *testing.T) {
		mode = "inf503"
		key, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", dshMaxRules(t))
		sendJSON(t, "GET", url+"/v1/models", key, "")
		sendJSON(t, "POST", url+"/v1/messages", key, `{"model":"m","output_config":{"effort":"max"},"messages":[]}`)
		receipt, _ := g.CloseKey(key, time.Second)
		scene, runDir := setupDSHRunScene(t, "", metaDSH)
		if code, reason := runInvalidInDir(t, scene, runDir, receipt); code != 10 || reason != "upstream errors and no successful model response" {
			t.Fatalf("aux200+inf503: code=%d reason=%q", code, reason)
		}
	})

	t.Run("external_400_passes_ordinary_400_fails", func(t *testing.T) {
		mode = "inf400"
		key, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", dshMaxRules(t))
		sendJSON(t, "POST", url+"/v1/messages", key, `{"model":"m","output_config":{"effort":"max"},"messages":[]}`)
		receipt, _ := g.CloseKey(key, time.Second)
		scene, runDir := setupDSHRunScene(t, "", metaDSH)
		if code, reason := runInvalidInDir(t, scene, runDir, receipt); code != 0 {
			t.Fatalf("external non-429 400 should pass: code=%d reason=%q", code, reason)
		}
		sceneOrd := t.TempDir()
		runOrd := t.TempDir()
		file(t, sceneOrd+"/site.json", `{"backend":"trusted-native","tasks_dir":"tasks"}`)
		file(t, runOrd+"/out/meta.json", `{"backend":"trusted-native","agent_started":true,"model":"m"}`)
		if code, _ := runInvalidInDir(t, sceneOrd, runOrd, receipt); code != 10 {
			t.Fatalf("ordinary non-429 400 should fail, got %d", code)
		}
	})

	t.Run("unknown_endpoint_not_exempt", func(t *testing.T) {
		mode = "ok"
		key, _ := g.IssueWithRules("r", "dev", "m", nil, "solver", dshMaxRules(t))
		sendJSON(t, "POST", url+"/v1/unknown", key, `{"model":"m","messages":[]}`)
		sendJSON(t, "POST", url+"/v1/messages", key, `{"model":"m","output_config":{"effort":"max"},"messages":[]}`)
		receipt, _ := g.CloseKey(key, time.Second)
		scene, runDir := setupDSHRunScene(t, "", metaDSH)
		if code, reason := runInvalidInDir(t, scene, runDir, receipt); code != 10 || reason != "gateway did not observe the configured output_config.effort" {
			t.Fatalf("unknown endpoint should fail: code=%d reason=%q", code, reason)
		}
	})
}
