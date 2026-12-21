package experiment

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"harness-builder/internal/baseline"
	"harness-builder/internal/identity"
	"harness-builder/internal/plan"
)

type importTestFixture struct {
	t       *testing.T
	state   string
	archive string
	inputs  Object
	info    Object
	spec    baseline.Spec
	tasks   []string
	runs    map[string]string
	session *Session
}

func newImportTestFixture(t *testing.T) *importTestFixture {
	t.Helper()
	f := &importTestFixture{
		t:     t,
		state: t.TempDir(),
		tasks: []string{"p1", "p2"},
		runs:  map[string]string{"p1": "r0001", "p2": "r0002"},
	}
	f.archive = filepath.Join(f.state, "frozen", "baseline")
	f.inputs = Object{
		"harness":       strings.Repeat("a", 64),
		"evaluation_id": "evaluation-fixture",
		"products":      Object{"solver": Object{"model": "solver-model"}},
		"settings":      Object{"thinking": "high"},
		"limits": Object{
			"run_seconds":   json.Number("60"),
			"score_seconds": json.Number("30"),
			"run_budget":    Object{"requests": json.Number("8")},
			"dev_budget":    nil,
		},
		"exam": Object{"failure_score": json.Number("0")},
	}
	spec, err := plan.BaselineSpec(f.inputs, f.tasks)
	if err != nil {
		t.Fatal(err)
	}
	f.spec = spec
	runs := Object{}
	for task, rid := range f.runs {
		runs[task] = rid
		dir := filepath.Join(f.archive, rid)
		if err = os.MkdirAll(filepath.Join(dir, "score"), 0700); err != nil {
			t.Fatal(err)
		}
		row := Object{
			"area": "dev", "pool": "baseline", "version": "v0", "run": rid, "task": task,
			"harness_hash": spec.Harness, "run_seconds": spec.Seconds,
			"model_allowed": true, "solver_settings": spec.Settings,
			"invalid": Object{"verdict": "valid"},
			"usage": Object{
				"requests":        json.Number("8"),
				"response_models": []any{"model-x"},
			},
			"run_result":   Object{"exit_code": json.Number("0"), "timed_out": false, "seconds": json.Number("1")},
			"score_result": Object{"exit_code": json.Number("0"), "timed_out": false, "seconds": json.Number("1")},
			"score":        json.Number("0.25"),
		}
		if err = store(filepath.Join(dir, "record.json"), row); err != nil {
			t.Fatal(err)
		}
		if err = store(filepath.Join(dir, "score", "score.json"), Object{"score": json.Number("0.25")}); err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, "trace"), []byte("trace-"+rid), 0600); err != nil {
			t.Fatal(err)
		}
	}
	manifest := Object{
		"contract": spec.Contract,
		"runs":     runs,
		"source":   Object{"experiment": "000001", "ledger": "fixture"},
	}
	if err = store(filepath.Join(f.archive, "manifest.json"), manifest); err != nil {
		t.Fatal(err)
	}
	hash, err := identity.ArchiveTree(f.archive)
	if err != nil {
		t.Fatal(err)
	}
	info, err := baseline.Inspect(f.archive, hash, spec)
	if err != nil {
		t.Fatal(err)
	}
	f.info = info
	f.inputs["baseline_import"] = info
	t.Cleanup(func() {
		filepath.WalkDir(f.state, func(path string, entry os.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				return os.Chmod(path, 0700)
			}
			return nil
		})
	})
	f.session = &Session{State: f.state, Log: filepath.Join(f.state, "ledger")}
	if err = os.Mkdir(filepath.Join(f.state, "ledger"), 0700); err != nil {
		t.Fatal(err)
	}
	f.append(event{"experiment_started", Object{"plan_id": "import-fixture"}})
	return f
}

func (f *importTestFixture) append(events ...event) {
	f.t.Helper()
	if err := f.session.append(events...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *importTestFixture) origin(rid string) Object {
	return Object{"archive": f.info["sha256"], "run": rid}
}

func (f *importTestFixture) row(task, rid string) Object {
	f.t.Helper()
	row, err := readBaselineRecord(filepath.Join(f.archive, rid))
	if err != nil {
		f.t.Fatal(err)
	}
	condition, err := conditionID(f.inputs, f.spec.Seconds)
	if err != nil {
		f.t.Fatal(err)
	}
	exam, _ := f.inputs["exam"].(Object)
	row["condition_id"], row["shortened"], row["failure_score"], row["imported"] = condition, false, exam["failure_score"], f.origin(rid)
	return row
}

func (f *importTestFixture) slot(task, rid string) Object {
	return Object{
		"task": task, "repeat": 1, "attempt": 1, "area": "dev", "run": rid,
		"version": "v0", "invalid": "valid", "imported": f.origin(rid),
	}
}

func (f *importTestFixture) entryCount() int {
	f.t.Helper()
	count := 0
	if err := f.session.history(func(string, int, Object) error { count++; return nil }); err != nil {
		f.t.Fatal(err)
	}
	return count
}

func (f *importTestFixture) find(kind string) []Object {
	f.t.Helper()
	rows := []Object{}
	err := f.session.history(func(got string, _ int, data Object) error {
		if got == kind {
			rows = append(rows, data)
		}
		return nil
	})
	if err != nil {
		f.t.Fatal(err)
	}
	return rows
}

func (f *importTestFixture) assertComplete() {
	f.t.Helper()
	receipts := f.find("baseline_imported")
	if len(receipts) != 1 || !sameStudy(receipts[0], f.info) {
		f.t.Fatalf("unexpected baseline_imported records: %#v", receipts)
	}
	if got := len(f.find("run_started")); got != 0 {
		f.t.Fatalf("imported baseline started %d runs", got)
	}
	finishRows, slotRows := f.find("run_finished"), f.find("baseline_run")
	if len(finishRows) != len(f.tasks) || len(slotRows) != len(f.tasks) {
		f.t.Fatalf("run_finished=%d baseline_run=%d, want %d", len(finishRows), len(slotRows), len(f.tasks))
	}
	finishes, slots := map[string]Object{}, map[string]Object{}
	for _, row := range finishRows {
		finishes[practiceText(row, "run")] = row
	}
	for _, row := range slotRows {
		slots[practiceText(row, "run")] = row
	}
	for _, task := range f.tasks {
		rid := f.runs[task]
		if !sameStudy(finishes[rid], f.row(task, rid)) {
			f.t.Fatalf("unexpected run_finished for %s: %#v", rid, finishes[rid])
		}
		if !sameStudy(slots[rid], f.slot(task, rid)) {
			f.t.Fatalf("unexpected baseline_run for %s: %#v", rid, slots[rid])
		}
		want, err := identity.ArchiveTree(filepath.Join(f.archive, rid))
		if err != nil {
			f.t.Fatal(err)
		}
		got, err := identity.ArchiveTree(filepath.Join(f.state, "dev/runs", rid))
		if err != nil || got != want {
			f.t.Fatalf("imported run %s hash %q, want %q: %v", rid, got, want, err)
		}
	}
}

func importTestCopyTree(t *testing.T, src, dest string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(dest, os.DirFS(src)); err != nil {
		t.Fatal(err)
	}
}

func importTestMutateJSON(t *testing.T, path string, change func(Object)) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	value, err := identity.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	row, ok := value.(Object)
	if !ok {
		t.Fatalf("%s: expected object", path)
	}
	change(row)
	raw, err = identity.Canonical(row)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestImportBaselineRecoveryFinishesPartialAndIsIdempotent(t *testing.T) {
	t.Run("after run_finished before slot", func(t *testing.T) {
		f := newImportTestFixture(t)
		importTestCopyTree(t, filepath.Join(f.archive, "r0001"), filepath.Join(f.state, "dev/runs/r0001"))
		f.append(event{"run_finished", f.row("p1", "r0001")})
		if err := f.session.importBaseline(f.inputs, f.tasks, true); err != nil {
			t.Fatal(err)
		}
		f.assertComplete()
		before := f.entryCount()
		if err := f.session.importBaseline(f.inputs, f.tasks, true); err != nil {
			t.Fatal(err)
		}
		if err := f.session.importBaseline(f.inputs, f.tasks, false); err != nil {
			t.Fatal(err)
		}
		if got := f.entryCount(); got != before {
			t.Fatalf("idempotent import appended events: %d -> %d", before, got)
		}
	})
	t.Run("after first task before receipt", func(t *testing.T) {
		f := newImportTestFixture(t)
		importTestCopyTree(t, filepath.Join(f.archive, "r0001"), filepath.Join(f.state, "dev/runs/r0001"))
		f.append(
			event{"run_finished", f.row("p1", "r0001")},
			event{"baseline_run", f.slot("p1", "r0001")},
		)
		if err := f.session.importBaseline(f.inputs, f.tasks, true); err != nil {
			t.Fatal(err)
		}
		f.assertComplete()
	})
	t.Run("copied destination before events", func(t *testing.T) {
		f := newImportTestFixture(t)
		importTestCopyTree(t, filepath.Join(f.archive, "r0001"), filepath.Join(f.state, "dev/runs/r0001"))
		if err := f.session.importBaseline(f.inputs, f.tasks, true); err != nil {
			t.Fatal(err)
		}
		f.assertComplete()
		info, err := os.Lstat(filepath.Join(f.state, "dev/runs/r0001/trace"))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0222 != 0 {
			t.Fatalf("recovered run was not sealed: mode %o", info.Mode().Perm())
		}
	})
}

func TestImportBaselineRejectsArchiveAndReceiptTampering(t *testing.T) {
	cases := []struct {
		name   string
		want   string
		mutate func(t *testing.T, f *importTestFixture)
	}{
		{"archive trace changed", "Baseline archive changed", func(t *testing.T, f *importTestFixture) {
			if err := os.WriteFile(filepath.Join(f.archive, "r0001", "trace"), []byte("changed"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"archive cache added", "Baseline archive changed", func(t *testing.T, f *importTestFixture) {
			if err := os.Mkdir(filepath.Join(f.archive, "__pycache__"), 0700); err != nil {
				t.Fatal(err)
			}
		}},
		{"archive symlink added", "Baseline archive changed", func(t *testing.T, f *importTestFixture) {
			if err := os.Symlink("trace", filepath.Join(f.archive, "r0001", "link")); err != nil {
				t.Fatal(err)
			}
		}},
		{"rehashed record changed", "Incompatible baseline record for p1", func(t *testing.T, f *importTestFixture) {
			importTestMutateJSON(t, filepath.Join(f.archive, "r0001", "record.json"), func(row Object) {
				row["score"] = json.Number("1")
			})
			hash, err := identity.ArchiveTree(f.archive)
			if err != nil {
				t.Fatal(err)
			}
			f.info["sha256"] = hash
		}},
		{"receipt source changed", "baseline differs from approved receipt", func(t *testing.T, f *importTestFixture) {
			f.info["source"] = "changed"
		}},
		{"invalid approval", "invalid baseline approval", func(t *testing.T, f *importTestFixture) {
			f.inputs["baseline_import"] = "approved"
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newImportTestFixture(t)
			tc.mutate(t, f)
			before := f.entryCount()
			err := f.session.importBaseline(f.inputs, f.tasks, true)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if got := f.entryCount(); got != before {
				t.Fatalf("tampered import wrote ledger: %d -> %d", before, got)
			}
			if _, err = os.Lstat(filepath.Join(f.state, "dev/runs")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("tampered import created runs: %v", err)
			}
		})
	}
}

func TestImportBaselineRejectsImportedRunTampering(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(t *testing.T, f *importTestFixture)
	}{
		{"modified trace", func(t *testing.T, f *importTestFixture) {
			path := filepath.Join(f.state, "dev/runs/r0001/trace")
			if err := os.Chmod(path, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
		{"extra file", func(t *testing.T, f *importTestFixture) {
			dir := filepath.Join(f.state, "dev/runs/r0001")
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "extra"), []byte("changed"), 0600); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newImportTestFixture(t)
			if err := f.session.importBaseline(f.inputs, f.tasks, true); err != nil {
				t.Fatal(err)
			}
			tc.mutate(t, f)
			before := f.entryCount()
			for _, write := range []bool{false, true} {
				err := f.session.importBaseline(f.inputs, f.tasks, write)
				if err == nil || !strings.Contains(err.Error(), "imported run changed: r0001") {
					t.Fatalf("write=%t: got %v", write, err)
				}
			}
			if got := f.entryCount(); got != before {
				t.Fatalf("tampered verify wrote ledger: %d -> %d", before, got)
			}
		})
	}
}

func TestImportBaselineRejectsLedgerTampering(t *testing.T) {
	cases := []struct {
		name string
		want string
		seed func(t *testing.T, f *importTestFixture)
	}{
		{"duplicate practice run", "duplicate practice run", func(t *testing.T, f *importTestFixture) {
			f.append(
				event{"run_finished", f.row("p1", "r0001")},
				event{"run_finished", f.row("p1", "r0001")},
			)
		}},
		{"duplicate imported slot", "duplicate imported slot", func(t *testing.T, f *importTestFixture) {
			f.append(
				event{"baseline_run", f.slot("p1", "r0001")},
				event{"baseline_run", f.slot("p1", "r0001")},
			)
		}},
		{"conflicting finished row", "conflicting baseline record r0001", func(t *testing.T, f *importTestFixture) {
			row := f.row("p1", "r0001")
			row["score"] = json.Number("1")
			f.append(event{"run_finished", row})
		}},
		{"conflicting indexed slot", "conflicting baseline record r0001", func(t *testing.T, f *importTestFixture) {
			slot := f.slot("p1", "r0001")
			slot["attempt"] = 2
			f.append(event{"baseline_run", slot})
		}},
		{"indexed slot without finished row", "conflicting baseline record r0001", func(t *testing.T, f *importTestFixture) {
			f.append(event{"baseline_run", f.slot("p1", "r0001")})
		}},
		{"changed receipt", "baseline import receipt changed", func(t *testing.T, f *importTestFixture) {
			receipt := Object{
				"sha256": f.info["sha256"], "source": "changed",
				"runs": f.info["runs"], "response_models": f.info["response_models"],
			}
			f.append(event{"baseline_imported", receipt})
		}},
		{"dev session before import", "development began before import", func(t *testing.T, f *importTestFixture) {
			f.append(event{"dev_session_started", Object{"session": "s1"}})
		}},
		{"check before import", "development began before import", func(t *testing.T, f *importTestFixture) {
			f.append(event{"check_started", Object{"check": "c0001"}})
		}},
		{"unexpected baseline slot", "unexpected baseline slot", func(t *testing.T, f *importTestFixture) {
			f.append(event{"baseline_run", f.slot("p1", "r9999")})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newImportTestFixture(t)
			tc.seed(t, f)
			before := len(f.find("baseline_imported"))
			err := f.session.importBaseline(f.inputs, f.tasks, true)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if after := len(f.find("baseline_imported")); after != before {
				t.Fatalf("tampered ledger appended receipt: %d -> %d", before, after)
			}
		})
	}
}

func TestImportBaselineVerifyRequiresReceiptAndCompleteRuns(t *testing.T) {
	t.Run("missing receipt", func(t *testing.T) {
		f := newImportTestFixture(t)
		before := f.entryCount()
		err := f.session.importBaseline(f.inputs, f.tasks, false)
		if err == nil || !strings.Contains(err.Error(), "missing baseline receipt") {
			t.Fatalf("got %v", err)
		}
		if _, err = os.Lstat(filepath.Join(f.state, "dev/runs")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("verify created runs: %v", err)
		}
		if got := f.entryCount(); got != before {
			t.Fatalf("verify wrote ledger: %d -> %d", before, got)
		}
	})
	t.Run("receipt without runs is not repaired", func(t *testing.T) {
		f := newImportTestFixture(t)
		f.append(event{"baseline_imported", f.info})
		before := f.entryCount()
		for _, write := range []bool{false, true} {
			err := f.session.importBaseline(f.inputs, f.tasks, write)
			if err == nil || !strings.Contains(err.Error(), "incomplete baseline r0001") {
				t.Fatalf("write=%t: got %v", write, err)
			}
		}
		if _, err := os.Lstat(filepath.Join(f.state, "dev/runs")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("receipt-only import repaired runs: %v", err)
		}
		if got := f.entryCount(); got != before {
			t.Fatalf("receipt-only import wrote ledger: %d -> %d", before, got)
		}
	})
	t.Run("no approval is no-op", func(t *testing.T) {
		f := newImportTestFixture(t)
		delete(f.inputs, "baseline_import")
		before := f.entryCount()
		for _, write := range []bool{false, true} {
			if err := f.session.importBaseline(f.inputs, f.tasks, write); err != nil {
				t.Fatalf("write=%t: %v", write, err)
			}
		}
		if got := f.entryCount(); got != before {
			t.Fatalf("unapproved import wrote ledger: %d -> %d", before, got)
		}
	})
}
