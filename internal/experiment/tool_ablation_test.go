package experiment

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/plan"
	"harness-builder/internal/project"
)

func TestStudyToolAblationProposal(t *testing.T) {
	p := &project.Project{Root: t.TempDir()}
	p.Developer.Product = "portable"
	pl := &plan.Plan{
		Project: p,
		Inputs: Object{
			"target":         "deliver",
			"materials":      []any{},
			"material_files": []any{},
		},
	}
	opts := StudyOptions{
		Root:        filepath.Join(t.TempDir(), "study"),
		Pairs:       2,
		CompareTool: "score",
		Method: func(name string) (Object, error) {
			return Object{"name": name, "method_id": "id-" + name}, nil
		},
	}
	rounds, transfer, tool, err := planStudyRounds(pl, opts, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tool != "score" || transfer["compare_tool"] != "score" {
		t.Fatalf("expected compare_tool=score, got tool=%q transfer=%#v", tool, transfer)
	}
	if len(rounds) != 4 {
		t.Fatalf("expected 4 rounds, got %d", len(rounds))
	}
	wantArms := []string{"without", "with", "with", "without"}
	for i, raw := range rounds {
		r := raw.(Object)
		if r["method"] != "research-v2" || r["tool"] != "score" || r["arm"] != wantArms[i] {
			t.Fatalf("round %d mismatch: %#v", i, r)
		}
	}

	// Reject unknown tool name.
	bad := opts
	bad.CompareTool = "nonexistent_tool"
	if _, _, _, err := planStudyRounds(pl, bad, nil); err == nil || !strings.Contains(err.Error(), "study tool") {
		t.Fatalf("expected unknown tool refusal, got %v", err)
	}
	// Reject combining with prior experience.
	if _, _, _, err := planStudyRounds(pl, opts, Object{"experience": Object{"hash": "abc"}}); err == nil {
		t.Fatal("expected refusal combining compare_tool with prior experience")
	}
}

func TestStudyToolAblationCheckRound(t *testing.T) {
	dir := t.TempDir()
	ledgerDir := filepath.Join(dir, "ledger")
	if err := os.MkdirAll(ledgerDir, 0700); err != nil {
		t.Fatal(err)
	}
	s := &Session{State: dir, Log: ledgerDir}
	if err := s.append(event{"dev_session_started", Object{"session": "s00001", "disabled_tool": ""}}); err != nil {
		t.Fatal(err)
	}
	h, err := s.studyLog()
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyToolCondition(h, Object{"arm": "without", "tool": "score"}); err == nil || !strings.Contains(err.Error(), "tool condition") {
		t.Fatalf("expected tool condition error, got %v", err)
	}
	if err := verifyToolCondition(h, Object{"arm": "with", "tool": "score"}); err != nil {
		t.Fatalf("expected matching with arm to pass, got %v", err)
	}

	// Missing disabled_tool key must fail both arms.
	dir2 := t.TempDir()
	ledger2 := filepath.Join(dir2, "ledger")
	if err := os.MkdirAll(ledger2, 0700); err != nil {
		t.Fatal(err)
	}
	s2 := &Session{State: dir2, Log: ledger2}
	if err := s2.append(event{"dev_session_started", Object{"session": "s00001"}}); err != nil {
		t.Fatal(err)
	}
	h2, err := s2.studyLog()
	if err != nil {
		t.Fatal(err)
	}
	for _, arm := range []string{"without", "with"} {
		if err := verifyToolCondition(h2, Object{"arm": arm, "tool": "score"}); err == nil {
			t.Fatalf("expected missing disabled_tool key to fail for arm %s", arm)
		}
	}
}
