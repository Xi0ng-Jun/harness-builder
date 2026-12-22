package experiment

import (
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/exam"
)

func TestExamRowDoesNotScoreCheckError(t *testing.T) {
	state := t.TempDir()
	scoreDir := filepath.Join(state, "exam/x0001/runs/r0001/score")
	if err := os.MkdirAll(scoreDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scoreDir, "score.json"), []byte(`{"score":0}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	start := Object{"exam": "x0001"}
	slot := exam.Slot{Object: "baseline", Task: "e1", Repeat: 1}

	for _, verdict := range []string{"check_error", "unknown", ""} {
		record := Object{
			"run":          "r0001",
			"version":      "v0",
			"invalid":      Object{"verdict": verdict},
			"score_result": Object{"exit_code": 0, "timed_out": false},
		}
		row := examRow(state, "exam/x0001", start, slot, 1, record)
		if row["outcome"] != "no_score" || row["score"] != nil {
			t.Fatalf("verdict %q produced %v, want outcome=no_score score=nil", verdict, row)
		}
	}

	validRecord := Object{
		"run":          "r0001",
		"version":      "v0",
		"invalid":      Object{"verdict": "valid"},
		"score_result": Object{"exit_code": 0, "timed_out": false},
	}
	validRow := examRow(state, "exam/x0001", start, slot, 1, validRecord)
	if validRow["outcome"] != "scored" || validRow["score"] == nil {
		t.Fatalf("valid verdict produced %v, want scored", validRow)
	}
}
