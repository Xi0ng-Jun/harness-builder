package experiment

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"harness-builder/internal/plan"
	"harness-builder/internal/project"
	"harness-builder/internal/scenario"
	"harness-builder/internal/site"
)

func TestDeveloperCommandUsesResearcherStartEverywhere(t *testing.T) {
	t.Setenv("HB_TRUSTED_NATIVE", "1")
	state := t.TempDir()
	rDir := filepath.Join(state, "researcher/versions", "r1")
	expOK(t, os.MkdirAll(rDir, 0o700))
	start := filepath.Join(rDir, "start")
	expOK(t, os.WriteFile(start, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	base := &project.Project{}
	base.Developer.Product = "portable"
	external := &project.Project{}
	external.Developer.Product = "claude-code"
	external.Station = &site.Site{Raw: map[string]any{"developer": map[string]any{"args": []any{"--effort", "max"}}}}

	for name, tc := range map[string]struct {
		project *project.Project
		plan    *plan.Plan
		base    []string
	}{
		"portable": {project: base, plan: &plan.Plan{Executable: "/bin/hb-host", Project: base},
			base: []string{"/bin/hb-host", "_developer"}},
		"external": {project: external, plan: &plan.Plan{Executable: "/bin/hb-host", Project: external},
			base: []string{"/bin/hb-host", "_develop-product", "claude-code", "--effort", "max"}},
		"scenario": {project: base, plan: &plan.Plan{Executable: "/bin/hb-host", Project: base,
			Scenario: &scenario.Scenario{Developer: map[string]any{"command": []any{"/bin/true", "arg"}}}},
			base: []string{"/bin/true", "arg"}},
	} {
		t.Run(name, func(t *testing.T) {
			tc.plan.Method = Object{"name": "research-v2"}
			tc.plan.Project = tc.project
			d := &developer{Runtime: &Runtime{Session: &Session{Plan: tc.plan, State: state}}, researcher: "r1"}
			if got := d.baseDeveloperCommand(); !slices.Equal(got, tc.base) {
				t.Fatalf("baseDeveloperCommand = %v, want %v", got, tc.base)
			}
			if got := d.developerCommand(); !slices.Equal(got, []string{start}) {
				t.Fatalf("developerCommand = %v, want [%s]", got, start)
			}
			if err := d.writeBaseConfig(filepath.Join(t.TempDir(), "missing")); err == nil {
				t.Fatal("expected writeBaseConfig on missing dir to fail")
			}
			bin := filepath.Join(t.TempDir(), "bin")
			expOK(t, os.MkdirAll(bin, 0o755))
			expOK(t, d.writeBaseConfig(bin))
			raw, err := os.ReadFile(filepath.Join(bin, "base.json"))
			expOK(t, err)
			if len(raw) == 0 {
				t.Fatal("empty base.json")
			}
		})
	}
}

func TestDeveloperCommandStartRequiresTrustedNative(t *testing.T) {
	state := t.TempDir()
	rDir := filepath.Join(state, "researcher/versions", "r1")
	expOK(t, os.MkdirAll(rDir, 0o700))
	expOK(t, os.WriteFile(filepath.Join(rDir, "start"), []byte("#!/bin/sh\n"), 0o755))
	p := &project.Project{}
	p.Developer.Product = "portable"
	pl := &plan.Plan{Executable: "/bin/hb-host", Project: p, Method: Object{"name": "research-v2"}}
	d := &developer{Runtime: &Runtime{Session: &Session{Plan: pl, State: state}}, researcher: "r1"}
	t.Setenv("HB_TRUSTED_NATIVE", "")
	if got := d.developerCommand(); !slices.Equal(got, []string{"/bin/hb-host", "_developer"}) {
		t.Fatalf("developerCommand without trust = %v", got)
	}
}
