package products

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"harness-builder/internal/gateway"
)

func receiptRules(t *testing.T) []gateway.Rule {
	t.Helper()
	d, err := Lookup("dsh")
	if err != nil {
		t.Fatal(err)
	}
	paths, expected, names, err := ExpectedRules("m", map[string]any{"reasoning_effort": "max"}, d.Settings)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]gateway.Rule, 0, len(paths))
	for _, path := range paths {
		out = append(out, gateway.Rule{Name: names[path], Path: path, Value: expected[path]})
	}
	return out
}

func startReceiptGateway(t *testing.T, handler http.HandlerFunc) (*gateway.Gateway, string) {
	t.Helper()
	up := httptest.NewServer(handler)
	t.Cleanup(up.Close)
	g, err := gateway.New(gateway.Config{Solver: gateway.Endpoint{URL: up.URL, Key: "upstream"}})
	if err != nil {
		t.Fatal(err)
	}
	url, err := g.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(g.Stop)
	return g, url
}

func okUpstream(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{"model":"m","usage":{"input_tokens":1,"output_tokens":1}}`)
}

func receiptRequest(t *testing.T, method, target, key, body string) int {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = bytes.NewBufferString(body)
	}
	req, err := http.NewRequest(method, target, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("x-api-key", key)
	if body != "" {
		req.Header.Set("content-type", "application/json")
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func decodeReceipt(t *testing.T, value any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func baselineReceipt(t *testing.T) map[string]any {
	t.Helper()
	g, url := startReceiptGateway(t, okUpstream)
	key, err := g.IssueWithRules("run", "dev", "m", nil, "solver", receiptRules(t))
	if err != nil {
		t.Fatal(err)
	}
	if code := receiptRequest(t, "POST", url+"/v1/messages", key, `{"model":"m","output_config":{"effort":"max"},"messages":[]}`); code != 200 {
		t.Fatalf("status = %d", code)
	}
	receipt, err := g.CloseKey(key, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return decodeReceipt(t, receipt)
}

func receiptMeta(t *testing.T) map[string]any {
	t.Helper()
	return decodeObj(t, `{"isolation_passed":true,"agent_started":true,"model":"m","settings":{"reasoning_effort":"max"}}`)
}

func TestR3ReceiptBaselineAndMutations(t *testing.T) {
	d, err := Lookup("dsh")
	if err != nil {
		t.Fatal(err)
	}
	meta := receiptMeta(t)
	base := baselineReceipt(t)
	if reason, err := Issue(meta, base, d.Settings, nil, false); err != nil || reason != "" {
		t.Fatalf("baseline receipt rejected: reason=%q err=%v", reason, err)
	}

	mutate := func(fn func(map[string]any)) map[string]any {
		raw, _ := json.Marshal(base)
		var copy map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&copy); err != nil {
			t.Fatal(err)
		}
		fn(copy)
		return copy
	}

	t.Run("contradictory_success_count", func(t *testing.T) {
		bad := mutate(func(u map[string]any) {
			inf := u["inference"].(map[string]any)
			inf["settled"] = json.Number("1")
			inf["successful_responses"] = json.Number("2")
		})
		if reason, err := Issue(meta, bad, d.Settings, nil, false); err != nil || reason == "" {
			t.Fatalf("contradictory inference success count accepted: reason=%q err=%v", reason, err)
		}
	})
	t.Run("top_requests_mismatch", func(t *testing.T) {
		bad := mutate(func(u map[string]any) {
			u["requests"] = json.Number("0")
			u["inference"].(map[string]any)["settled"] = json.Number("1")
		})
		if reason, err := Issue(meta, bad, d.Settings, nil, false); err != nil || reason == "" {
			t.Fatalf("top-level requests mismatch accepted: reason=%q err=%v", reason, err)
		}
	})
	t.Run("missing_effort_rule", func(t *testing.T) {
		bad := mutate(func(u map[string]any) {
			pc := u["param_checks"].(map[string]any)
			rows := pc["rules"].([]any)
			kept := []any{}
			for _, row := range rows {
				if row.(map[string]any)["path"] != "output_config.effort" {
					kept = append(kept, row)
				}
			}
			pc["rules"] = kept
		})
		reason, err := Issue(meta, bad, d.Settings, nil, false)
		if err != nil || reason != "insufficient parameter evidence for output_config.effort" {
			t.Fatalf("missing effort rule = (%q, %v), want insufficient parameter evidence", reason, err)
		}
	})
	t.Run("half_new_evidence", func(t *testing.T) {
		bad := mutate(func(u map[string]any) {
			delete(u, "param_checks")
		})
		if reason, err := Issue(meta, bad, d.Settings, nil, false); err != nil || reason == "" {
			t.Fatalf("half new evidence accepted: reason=%q err=%v", reason, err)
		}
	})
	t.Run("duplicate_rule", func(t *testing.T) {
		bad := mutate(func(u map[string]any) {
			pc := u["param_checks"].(map[string]any)
			rows := pc["rules"].([]any)
			pc["rules"] = append(rows, rows[0])
		})
		if reason, err := Issue(meta, bad, d.Settings, nil, false); err != nil || reason == "" {
			t.Fatalf("duplicate rule accepted: reason=%q err=%v", reason, err)
		}
	})
	t.Run("missing_required_count", func(t *testing.T) {
		for _, field := range []string{"admitted", "settled", "in_flight_at_close", "successful_responses", "upstream_errors", "auxiliary_requests"} {
			bad := mutate(func(u map[string]any) {
				delete(u["inference"].(map[string]any), field)
			})
			if reason, err := Issue(meta, bad, d.Settings, nil, false); err != nil || reason == "" {
				t.Fatalf("missing inference.%s accepted: reason=%q err=%v", field, reason, err)
			}
		}
		bad := mutate(func(u map[string]any) {
			delete(u, "in_flight_at_close")
		})
		if reason, err := Issue(meta, bad, d.Settings, nil, false); err != nil || reason == "" {
			t.Fatalf("missing top in_flight_at_close accepted: reason=%q err=%v", reason, err)
		}
		bad = mutate(func(u map[string]any) {
			delete(u["param_checks"].(map[string]any), "checked")
		})
		if reason, err := Issue(meta, bad, d.Settings, nil, false); err != nil || reason == "" {
			t.Fatalf("missing param_checks.checked accepted: reason=%q err=%v", reason, err)
		}
	})
	t.Run("ordinary_shares_count_validation", func(t *testing.T) {
		ordMeta := decodeObj(t, `{"agent_started":true,"model":"m"}`)
		if reason, err := OrdinaryIssue(ordMeta, base, nil); err != nil || reason != "" {
			t.Fatalf("ordinary baseline = (%q, %v)", reason, err)
		}
		bad := mutate(func(u map[string]any) {
			u["inference"].(map[string]any)["successful_responses"] = json.Number("2")
		})
		if reason, err := OrdinaryIssue(ordMeta, bad, nil); err != nil || reason == "" {
			t.Fatalf("ordinary contradictory count accepted: reason=%q err=%v", reason, err)
		}
	})
	t.Run("aux_outcomes_exceed_aux_settled", func(t *testing.T) {
		bad := mutate(func(u map[string]any) {
			u["inference"].(map[string]any)["successful_responses"] = json.Number("0")
			u["successful_responses"] = json.Number("1")
		})
		if reason, err := Issue(meta, bad, d.Settings, nil, false); err != nil || reason == "" {
			t.Fatalf("aux outcomes without aux settled accepted: reason=%q err=%v", reason, err)
		}
	})
	t.Run("rule_failures_exceed_checked", func(t *testing.T) {
		bad := mutate(func(u map[string]any) {
			rows := u["param_checks"].(map[string]any)["rules"].([]any)
			rows[0].(map[string]any)["mismatched"] = json.Number("2")
		})
		if reason, err := Issue(meta, bad, d.Settings, nil, false); err != nil || reason == "" {
			t.Fatalf("rule failures exceeding checked accepted: reason=%q err=%v", reason, err)
		}
	})
	t.Run("wrong_rule_expected_type_or_value", func(t *testing.T) {
		for _, wrong := range []any{json.Number("1"), "high"} {
			bad := mutate(func(u map[string]any) {
				for _, row := range u["param_checks"].(map[string]any)["rules"].([]any) {
					rm := row.(map[string]any)
					if rm["path"] == "output_config.effort" {
						rm["expected"] = wrong
					}
				}
			})
			reason, err := Issue(meta, bad, d.Settings, nil, false)
			if err != nil || reason != "insufficient parameter evidence for output_config.effort" {
				t.Fatalf("wrong expected (%v) = (%q, %v)", wrong, reason, err)
			}
		}
	})
}

func TestR3ReceiptPositiveInFlightAndAuxiliary(t *testing.T) {
	d, err := Lookup("dsh")
	if err != nil {
		t.Fatal(err)
	}
	meta := receiptMeta(t)

	t.Run("inference_in_flight", func(t *testing.T) {
		var calls atomic.Int64
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		g, url := startReceiptGateway(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/v1/messages") && calls.Add(1) == 2 {
				entered <- struct{}{}
				<-release
			}
			okUpstream(w, r)
		})
		key, _ := g.IssueWithRules("run", "dev", "m", nil, "solver", receiptRules(t))
		receiptRequest(t, "POST", url+"/v1/messages", key, `{"model":"m","output_config":{"effort":"max"},"messages":[]}`)
		done := make(chan struct{})
		go func() {
			defer close(done)
			receiptRequest(t, "POST", url+"/v1/messages", key, `{"model":"m","output_config":{"effort":"max"},"messages":[]}`)
		}()
		<-entered
		receipt, err := g.CloseKey(key, 30*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		close(release)
		<-done
		usage := decodeReceipt(t, receipt)
		if reason, err := Issue(meta, usage, d.Settings, nil, false); err != nil || reason != "" {
			t.Fatalf("valid in-flight receipt = (%q, %v)", reason, err)
		}
	})

	t.Run("auxiliary_in_flight", func(t *testing.T) {
		entered := make(chan struct{}, 2)
		release := make(chan struct{})
		g, url := startReceiptGateway(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" {
				entered <- struct{}{}
				<-release
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"data":[]}`)
				return
			}
			okUpstream(w, r)
		})
		key, _ := g.IssueWithRules("run", "dev", "m", nil, "solver", receiptRules(t))
		receiptRequest(t, "POST", url+"/v1/messages", key, `{"model":"m","output_config":{"effort":"max"},"messages":[]}`)
		done := make(chan struct{})
		go func() {
			defer close(done)
			receiptRequest(t, "GET", url+"/v1/models", key, "")
		}()
		<-entered
		receipt, err := g.CloseKey(key, 30*time.Millisecond)
		if err != nil {
			t.Fatal(err)
		}
		close(release)
		<-done
		usage := decodeReceipt(t, receipt)
		if reason, err := Issue(meta, usage, d.Settings, nil, false); err != nil || reason != "" {
			t.Fatalf("aux in-flight receipt = (%q, %v)", reason, err)
		}
	})

	t.Run("mixed_auxiliary_and_inference", func(t *testing.T) {
		g, url := startReceiptGateway(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == "GET" {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"data":[]}`)
				return
			}
			okUpstream(w, r)
		})
		key, _ := g.IssueWithRules("run", "dev", "m", nil, "solver", receiptRules(t))
		receiptRequest(t, "GET", url+"/v1/models", key, "")
		receiptRequest(t, "POST", url+"/v1/messages", key, `{"model":"m","output_config":{"effort":"max"},"messages":[]}`)
		receipt, err := g.CloseKey(key, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		usage := decodeReceipt(t, receipt)
		if reason, err := Issue(meta, usage, d.Settings, nil, false); err != nil || reason != "" {
			t.Fatalf("mixed aux receipt = (%q, %v)", reason, err)
		}
	})

	t.Run("many_groups_and_long_parameter", func(t *testing.T) {
		g, url := startReceiptGateway(t, okUpstream)
		key, _ := g.IssueWithRules("run", "dev", "m", nil, "solver", receiptRules(t))
		for i := 0; i < 33; i++ {
			body := fmt.Sprintf(`{"model":"m","output_config":{"effort":"max"},"metadata":{"tag":%d},"messages":[]}`, i)
			if code := receiptRequest(t, "POST", url+"/v1/messages", key, body); code != 200 {
				t.Fatalf("group %d status %d", i, code)
			}
		}
		long := strings.Repeat("x", 500)
		receiptRequest(t, "POST", url+"/v1/messages", key, fmt.Sprintf(`{"model":"m","output_config":{"effort":"max","extra":%q},"messages":[]}`, long))
		receipt, err := g.CloseKey(key, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		usage := decodeReceipt(t, receipt)
		if reason, err := Issue(meta, usage, d.Settings, nil, false); err != nil || reason != "" {
			t.Fatalf("many groups/long param receipt = (%q, %v)", reason, err)
		}
	})
}

func TestR3WaitShareRequiresTimedOutForNewNativeRecords(t *testing.T) {
	d, err := Lookup("dsh")
	if err != nil {
		t.Fatal(err)
	}
	usage := baselineReceipt(t)
	newMeta := decodeObj(t, `{"isolation_passed":true,"agent_started":true,"model":"m","settings":{"reasoning_effort":"max"},"collection_status":"collected"}`)
	oldMeta := decodeObj(t, `{"isolation_passed":true,"agent_started":true,"model":"m","settings":{"reasoning_effort":"max"}}`)
	if reason, err := Issue(newMeta, usage, d.Settings, 0.5, false); err != nil || reason != "missing or malformed gateway timing evidence" {
		t.Fatalf("new record missing timed_out = (%q, %v)", reason, err)
	}
	corrupt := decodeObj(t, `{"isolation_passed":true,"agent_started":true,"model":"m","settings":{"reasoning_effort":"max"},"collection_status":"collected","timed_out":"false"}`)
	if reason, err := Issue(corrupt, usage, d.Settings, 0.5, false); err != nil || reason != "missing or malformed gateway timing evidence" {
		t.Fatalf("new record corrupt timed_out = (%q, %v)", reason, err)
	}
	if reason, err := Issue(oldMeta, usage, d.Settings, 0.5, false); err != nil || reason != "" {
		t.Fatalf("legacy record missing timed_out = (%q, %v)", reason, err)
	}
	// Ordinary program uses the same wait-share rule.
	ordNew := decodeObj(t, `{"agent_started":true,"model":"m","collection_status":"collected"}`)
	if reason, err := OrdinaryIssue(ordNew, usage, 0.5); err != nil || reason != "missing or malformed gateway timing evidence" {
		t.Fatalf("ordinary new record missing timed_out = (%q, %v)", reason, err)
	}
	ordOld := decodeObj(t, `{"agent_started":true,"model":"m"}`)
	if reason, err := OrdinaryIssue(ordOld, usage, 0.5); err != nil || reason != "" {
		t.Fatalf("ordinary legacy record missing timed_out = (%q, %v)", reason, err)
	}
}
