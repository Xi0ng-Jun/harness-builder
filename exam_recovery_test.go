package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"harness-builder/internal/experiment"
	"harness-builder/internal/identity"
	"harness-builder/internal/plan"
)

// TestExamSittingNumberingStableUnderInterleaving: two slots run in
// parallel and finish out of dispatch order (the first holdout request is
// delayed). Live slot indices must equal the ledger positions a restarted
// server recovers, a resume must stream exactly the remaining indices, and
// the no-model control must make zero model requests.
func TestExamSittingNumberingStableUnderInterleaving(t *testing.T) {
	m := newRigModel(t)
	staticFixture(t)
	t.Setenv("ANTHROPIC_BASE_URL", m.srv.URL)
	writeFile(t, "tickets/holdout/H01.txt", "Secret ticket "+rigTicketCanary+"\n")
	p, err := resolveStatic("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Qualify(t.Context(), "", nil); err != nil {
		t.Fatal(err)
	}
	if p.Project.Limits.Parallel < 2 {
		t.Fatalf("fixture must run slots in parallel, got %v", p.Project.Limits.Parallel)
	}
	store := t.TempDir()
	t.Cleanup(func() { writableTree(store) })
	pack, err := experiment.CreatePack(t.Context(), p, filepath.Join(store, "pack"), "test")
	if err != nil {
		t.Fatal(err)
	}
	candidate := filepath.Join(t.TempDir(), "v1")
	if err := os.MkdirAll(candidate, 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(candidate, "prompt.txt"), "Candidate")
	start, objects := examStart(t, pack, candidate)
	before := m.calls.Load()
	m.delayFirst.Store(int64(600 * time.Millisecond))

	st, err := pack.OpenSitting(t.Context(), "s000001")
	if err != nil {
		t.Fatal(err)
	}
	gone := errors.New("client gone")
	var live []experiment.SlotResult
	_, err = st.Sit(start, objects, 0, func(r experiment.SlotResult) error {
		live = append(live, r)
		if len(live) == 3 {
			return gone
		}
		return nil
	})
	st.Close()
	if !errors.Is(err, gone) {
		t.Fatalf("expected interruption, got %v", err)
	}
	for i, r := range live {
		if r.Index != i {
			t.Fatalf("live index %d at position %d", r.Index, i)
		}
	}
	// Restart the exam end: recovered numbering must equal live numbering.
	st, err = pack.OpenSitting(t.Context(), "s000001")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	rec, err := st.Recorded()
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Results) < len(live) {
		t.Fatalf("settled results lost: %d < %d", len(rec.Results), len(live))
	}
	for i, r := range live {
		if rec.Results[i].Index != i || rec.Results[i].Exam["run"] != r.Exam["run"] || !sameJSON(rec.Results[i].Exam, r.Exam) {
			t.Fatalf("slot %d: live %v/%v but recovered %v/%v", i, r.Exam["run"], r.Exam["task"], rec.Results[i].Exam["run"], rec.Results[i].Exam["task"])
		}
	}
	var resumed []experiment.SlotResult
	final, err := st.Sit(start, objects, len(live), func(r experiment.SlotResult) error { resumed = append(resumed, r); return nil })
	if err != nil {
		t.Fatal(err)
	}
	all := append(slices.Clone(live), resumed...)
	runs := map[any]bool{}
	for i, r := range all {
		if r.Index != i {
			t.Fatalf("streamed index %d at position %d (gap or duplicate)", r.Index, i)
		}
		if runs[r.Exam["run"]] {
			t.Fatalf("run %v streamed twice", r.Exam["run"])
		}
		runs[r.Exam["run"]] = true
	}
	rec, _ = st.Recorded()
	if len(all) != len(rec.Results) || len(all) != 6 {
		t.Fatalf("streamed %d, recorded %d, want 6", len(all), len(rec.Results))
	}
	for i := range rec.Results {
		if rec.Results[i].Exam["run"] != all[i].Exam["run"] {
			t.Fatalf("slot %d differs between stream and ledger", i)
		}
	}
	for _, name := range []string{"baseline", "delivered", "delivered-without-model"} {
		if row := final["results"].(plan.Object)[name].(plan.Object); fmt.Sprint(row["counted"]) != "2" {
			t.Fatalf("%s: %v", name, row)
		}
	}
	// Two objects with model access over two tasks; none for the control.
	if got := m.calls.Load() - before; got != 4 {
		t.Fatalf("expected 4 model requests (0 for the no-model control), got %d", got)
	}
}

// slotIndices returns the mirrored remote slot indices of a client ledger.
func slotIndices(t *testing.T, state string) []int {
	t.Helper()
	var out []int
	for _, d := range ledgerKinds(t, state, "run_finished") {
		if d["pool"] != "exam" {
			continue
		}
		rem, _ := d["remote"].(map[string]any)
		if rem == nil {
			t.Fatalf("mirrored exam run without remote receipt: %v", d["run"])
		}
		out = append(out, int(rem["slot_index"].(float64)))
	}
	return out
}

// serverSitting returns the sitting state directory and record of the only
// exam in the rig's store.
func (r *examRig) serverSitting() (string, map[string]any) {
	r.t.Helper()
	matches, _ := filepath.Glob(filepath.Join(r.storeDir, "exams", "*.json"))
	if len(matches) != 1 {
		r.t.Fatalf("expected one exam record, got %v", matches)
	}
	raw, err := os.ReadFile(matches[0])
	if err != nil {
		r.t.Fatal(err)
	}
	v, err := identity.Decode(raw)
	if err != nil {
		r.t.Fatal(err)
	}
	rec := v.(map[string]any)
	return filepath.Join(r.storeDir, "packs", r.meta.ID, "data", "sittings", rec["sitting_name"].(string)), rec
}

// checkMirror asserts that the client mirrored every server slot exactly
// once, contiguously numbered, and that neither side ran or charged a slot
// twice.
func (r *examRig) checkMirror(state string, want int) {
	r.t.Helper()
	sitting, _ := r.serverSitting()
	serverRows := ledgerKinds(r.t, sitting, "exam_run")
	serverRuns := 0
	for _, d := range ledgerKinds(r.t, sitting, "run_finished") {
		if d["pool"] == "exam" {
			serverRuns++
		}
	}
	clientRows := ledgerKinds(r.t, state, "exam_run")
	idx := slotIndices(r.t, state)
	slices.Sort(idx)
	if len(serverRows) != want || serverRuns != want || len(clientRows) != want || len(idx) != want {
		r.t.Fatalf("want %d slots: server rows %d, server runs %d, client rows %d, client receipts %d", want, len(serverRows), serverRuns, len(clientRows), len(idx))
	}
	runsSeen := map[any]bool{}
	clientReq, serverReq := 0.0, 0.0
	for _, d := range ledgerKinds(r.t, state, "run_finished") {
		if d["pool"] == "exam" {
			if runsSeen[d["run"]] {
				r.t.Fatalf("client charged run %v twice", d["run"])
			}
			runsSeen[d["run"]] = true
			u, _ := d["usage"].(map[string]any)
			n, _ := u["requests"].(float64)
			clientReq += n
		}
	}
	for _, d := range ledgerKinds(r.t, sitting, "run_finished") {
		if d["pool"] == "exam" {
			u, _ := d["usage"].(map[string]any)
			n, _ := u["requests"].(float64)
			serverReq += n
		}
	}
	if clientReq != serverReq {
		r.t.Fatalf("client mirrored %v exam requests, server charged %v", clientReq, serverReq)
	}
	runs := map[any]bool{}
	for i, row := range clientRows {
		if idx[i] != i {
			r.t.Fatalf("mirrored slot indices not 0..%d: %v", want-1, idx)
		}
		if runs[row["run"]] {
			r.t.Fatalf("run %v mirrored twice", row["run"])
		}
		runs[row["run"]] = true
		if !sameJSON(stripKind(row), stripKind(serverRowFor(r, serverRows, row["run"]))) {
			r.t.Fatalf("client row %v differs from the server row", row["run"])
		}
	}
}

func serverRowFor(r *examRig, rows []plan.Object, run any) plan.Object {
	for _, row := range rows {
		if row["run"] == run {
			// The server records real task ids; the client sees aliases.
			out := plan.Object{}
			for k, v := range row {
				out[k] = v
			}
			if alias := r.meta.RealToAlias[fmt.Sprint(row["task"])]; alias != "" {
				out["task"] = alias
			}
			return out
		}
	}
	r.t.Fatalf("server has no row for run %v", run)
	return nil
}

func stripKind(d plan.Object) plan.Object {
	out := plan.Object{}
	for k, v := range d {
		if k != "_kind" {
			out[k] = v
		}
	}
	return out
}

func countedAll(t *testing.T, final plan.Object, names ...string) {
	t.Helper()
	for _, name := range names {
		row, _ := final["results"].(plan.Object)[name].(plan.Object)
		if fmt.Sprint(row["counted"]) != "2" {
			t.Fatalf("%s: %#v", name, final["results"])
		}
	}
}

func wantErr(t *testing.T, err error, parts ...string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %v, got success", parts)
	}
	for _, p := range parts {
		if !strings.Contains(err.Error(), p) {
			t.Fatalf("expected %q in %v", p, err)
		}
	}
}

var examObjects3 = []string{"baseline", "delivered", "delivered-without-model"}

// Partial results reach the client, then the connection drops; both ends
// restart and the exam resumes without gaps, duplicates or double charging.
func TestExamDisconnectRestartBothEndsResume(t *testing.T) {
	r := newExamRig(t, true, 1)
	p := r.develop()
	t.Setenv("HB_EXAM_SAME_USER_TEST", "1")
	before := r.model.calls.Load()
	r.cutAfter.Store(2)
	_, state, err := r.runExam(p, "000001", false)
	if err == nil {
		t.Fatal("exam survived a dropped connection")
	}
	if got := len(ledgerKinds(t, state, "exam_run")); got != 2 {
		t.Fatalf("client mirrored %d slots before the cut, want 2", got)
	}
	if _, rec := r.serverSitting(); rec["finished"] == true {
		t.Fatal("server finished although the client vanished")
	}
	r.restartServer()
	final, state, err := r.runExam(p, "000001", false)
	if err != nil {
		t.Fatalf("resume after restarting both ends: %v", err)
	}
	countedAll(t, final, examObjects3...)
	r.checkMirror(state, 6)
	if len(ledgerKinds(t, state, "exam_continued")) == 0 {
		t.Fatal("resume not recorded as exam_continued")
	}
	// Every real model request is charged exactly once on the server: the
	// settled runs account for one request per model slot, and an attempt
	// cut off by the disconnect is recorded as run_aborted with its usage.
	finished, aborted := r.serverUsage()
	if finished != 4 {
		t.Fatalf("settled exam runs charged %d requests, want 4 (none without model)", finished)
	}
	if got := int(r.model.calls.Load() - before); got != finished+aborted {
		t.Fatalf("upstream saw %d exam requests, server charged %d settled + %d aborted", got, finished, aborted)
	}
}

// serverUsage sums the model requests charged to the exam pool in the
// server's sitting ledger, for settled and aborted attempts.
func (r *examRig) serverUsage() (finished, aborted int) {
	r.t.Helper()
	sitting, _ := r.serverSitting()
	for _, d := range ledgerKinds(r.t, sitting, "run_finished", "run_aborted") {
		if d["pool"] != "exam" {
			continue
		}
		usage, _ := d["usage"].(map[string]any)
		n, _ := usage["requests"].(float64)
		if d["_kind"] == "run_finished" {
			finished += int(n)
		} else {
			aborted += int(n)
		}
	}
	return finished, aborted
}

// The server finishes every slot while the client has only part of them;
// the client then collects the rest and the signed final without any rerun.
func TestExamServerCompleteClientMissing(t *testing.T) {
	r := newExamRig(t, true, 1)
	p := r.develop()
	t.Setenv("HB_EXAM_SAME_USER_TEST", "1")
	before := r.model.calls.Load()
	r.drainServer.Store(true)
	r.cutAfter.Store(2)
	if _, _, err := r.runExam(p, "000001", false); err == nil {
		t.Fatal("exam survived a dropped connection")
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		if _, rec := r.serverSitting(); rec["finished"] == true {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not complete the sitting")
		}
		time.Sleep(50 * time.Millisecond)
	}
	calls := r.model.calls.Load()
	final, state, err := r.runExam(p, "000001", false)
	if err != nil {
		t.Fatalf("collect after server completion: %v", err)
	}
	if r.model.calls.Load() != calls {
		t.Fatal("collecting a completed exam ran slots again")
	}
	countedAll(t, final, examObjects3...)
	r.checkMirror(state, 6)
	if got := r.model.calls.Load() - before; got != 4 {
		t.Fatalf("expected 4 model requests, got %d", got)
	}
}

// --close after a partial, interrupted exam closes over exactly the rows the
// server holds: the client first mirrors the slots it missed, and the closed
// results are recomputed identically on both sides. The used grant then
// refuses another sitting at the server, even though the frozen settings
// would allow two.
func TestExamCloseAfterDisconnectMirrorsServerRows(t *testing.T) {
	r := newExamRig(t, true, 1)
	p := r.develop()
	t.Setenv("HB_EXAM_SAME_USER_TEST", "1")
	r.cutAfter.Store(2)
	if _, _, err := r.runExam(p, "000001", false); err == nil {
		t.Fatal("exam survived a dropped connection")
	}
	r.restartServer()
	sitting, _ := r.serverSitting()
	serverRows := len(ledgerKinds(t, sitting, "exam_run"))
	if serverRows < 2 {
		t.Fatalf("server holds %d rows", serverRows)
	}
	final, state, err := r.runExam(p, "000001", true)
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if len(ledgerKinds(t, state, "exam_closed")) != 1 || final["results"] == nil {
		t.Fatalf("exam not closed: %v", final)
	}
	r.checkMirror(state, serverRows)
	if _, rec := r.serverSitting(); rec["closed"] != true {
		t.Fatal("server did not record the close")
	}
	_, _, err = r.runExam(p, "000001", false)
	wantErr(t, err, "USES_EXHAUSTED")
}
