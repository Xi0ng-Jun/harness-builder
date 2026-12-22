package main

import (
	"os"
	"path/filepath"
	"testing"

	"harness-builder/internal/experiment"
)

// The exam server, not only the client, refuses: an experiment without a
// passed delivery, a redeveloped delivery after an exam on the same grant, an
// owner project changed after sealing, and sittings beyond the frozen uses
// even when the grant itself would allow more.
func TestExamServerRefusalsAgainstFrozenPack(t *testing.T) {
	r := newExamRig(t, true, 5) // frozen settings: uses = 2; grant: 5
	t.Setenv("HB_EXAM_SAME_USER_TEST", "1")

	// 1. No delivery: an opened experiment that never delivered.
	p0, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if err := p0.Configure("90s", "1m"); err != nil {
		t.Fatal(err)
	}
	if _, err := p0.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	s, err := experiment.Open(t.Context(), p0, p0.ID, "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	_, _, err = r.runExam(p0, p0.Experiment["id"].(string), false)
	wantErr(t, err, "DELIVERY_REQUIRED")

	// 2. A delivered experiment is examined (first use).
	p1 := r.develop()
	id1 := p1.Experiment["id"].(string)
	if _, _, err := r.runExam(p1, id1, false); err != nil {
		t.Fatalf("first exam: %v", err)
	}
	if _, err := experiment.Resume(p1, id1); err == nil {
		t.Fatal("development resumed after an exam started")
	}

	// 3. Developing further in a fresh experiment and examining the new
	// delivery on the same grant is refused by the server.
	r.model.editText.Store("Improved again after the exam")
	p2 := r.develop()
	_, _, err = r.runExam(p2, p2.Experiment["id"].(string), false)
	wantErr(t, err, "EXAM_CHANGED", "development after an exam is not allowed")

	// 4. The same delivered content may sit its second frozen use, but not
	// while the owner project differs from the sealed pack.
	r.model.editText.Store("Improved")
	p3 := r.develop()
	id3 := p3.Experiment["id"].(string)
	prompt := filepath.Join(r.ownerRoot, "prompt.txt")
	original, err := os.ReadFile(prompt)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, prompt, "changed after the pack was sealed")
	_, _, err = r.runExam(p3, id3, false)
	wantErr(t, err, "EXAM_CHANGED", "owner project changed after the pack was sealed")
	writeFile(t, prompt, string(original))
	if _, _, err := r.runExam(p3, id3, false); err != nil {
		t.Fatalf("second frozen use after restoring the owner project: %v", err)
	}

	// 5. Frozen uses (2) are exhausted although the grant allows 5.
	p4 := r.develop()
	_, _, err = r.runExam(p4, p4.Experiment["id"].(string), false)
	wantErr(t, err, "USES_EXHAUSTED")
}
