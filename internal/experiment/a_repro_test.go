package experiment

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/gateway"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/scenario"
)

func TestReproA32BriefFacts(t *testing.T) {
	src := filepath.Join("..", "scenario", "testdata", "stub_scenario")
	sc, err := scenario.Load(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, dc string
		settings Object
		wantSet  string
	}{
		{"default_empty", "trial", Object{}, "change: none."},
		{"default_nonempty", "static", Object{"thinking": "high", "max_output_tokens": "4096"}, "max_output_tokens=4096, thinking=high"},
		{"research-v1_empty", "trial", Object{}, "Fixed solver settings: none."},
		{"research-v1_nonempty", "static", Object{"thinking": "high", "max_output_tokens": "4096"}, "max_output_tokens=4096, thinking=high"},
		{"research-v2_empty", "trial", Object{}, "Solver settings: none."},
		{"research-v2_nonempty", "static", Object{"thinking": "high", "max_output_tokens": "4096"}, "max_output_tokens=4096, thinking=high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			methodName := strings.Split(tc.name, "_")[0]
			sc.Developer["delivery_check"] = tc.dc
			root := filepath.Join("..", "..", "src", "harness_builder", "methods", methodName)
			m, err := plan.LoadMethod(os.DirFS(root), methodName)
			if err != nil {
				t.Fatal(err)
			}
			state := t.TempDir()
			v0 := filepath.Join(state, "harness/versions/v0")
			if err := os.MkdirAll(v0, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(v0, "MANIFEST.md"), []byte("init\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			logDir := filepath.Join(state, "ledger")
			if err := os.MkdirAll(logDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if _, err := ledger.Append(logDir, []ledger.Entry{{Kind: "harness_saved", Data: []byte(`{"version":"v0","hash":"h0"}`)}}); err != nil {
				t.Fatal(err)
			}
			g, err := gateway.New(gateway.Config{Solver: gateway.Endpoint{URL: "http://127.0.0.1:1", Key: "k"}})
			if err != nil {
				t.Fatal(err)
			}
			defer g.Stop()
			p := &project.Project{}
			p.Tasks.Practice = []string{"p1"}
			pl := &plan.Plan{
				Project:  p,
				Scenario: sc,
				Method:   m,
				Inputs: Object{
					"limits":    Object{"run_seconds": 60.0, "dev_seconds": 600.0, "run_budget": Object{"requests": 5}, "dev_budget": Object{}},
					"settings":  tc.settings,
					"materials": []any{},
				},
			}
			rt := &Runtime{Session: &Session{Plan: pl, State: state, Log: logDir}, proxy: g, scene: src}
			d := &developer{Runtime: rt}
			if err := d.prepare(); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(d.brief)
			if err != nil {
				t.Fatal(err)
			}
			text := string(raw)
			if !strings.Contains(text, tc.wantSet) {
				t.Fatalf("%s brief missing %q:\n%s", tc.name, tc.wantSet, text)
			}
			wantDC := "Delivery check: " + tc.dc
			if methodName == "research-v1" {
				wantDC = "Delivery check: " + tc.dc + "."
			}
			if !strings.Contains(text, wantDC) {
				t.Fatalf("%s brief missing %q:\n%s", tc.name, wantDC, text)
			}
			if methodName == "research-v2" {
				rulesRaw, err := os.ReadFile(filepath.Join(d.dir, "rules.md"))
				if err != nil {
					t.Fatal(err)
				}
				rulesText := string(rulesRaw)
				if !strings.Contains(rulesText, tc.wantSet) || !strings.Contains(rulesText, wantDC) {
					t.Fatalf("%s rules.md mismatch:\n%s", tc.name, rulesText)
				}
			}
		})
	}
}
