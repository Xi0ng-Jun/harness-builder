package executor

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestRecoverCleanupRemovesCrashedOwnedContainer(t *testing.T) {
	f := newDockerFixture(t)
	if _, err := f.prepare(); err != nil { // simulated crash: never Closed
		t.Fatal(err)
	}
	report, err := RecoverCleanup(context.Background(), f.bin, f.spec.StateDir, f.spec.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(report.Removed, []string{f.id}) || len(report.Refused) != 0 || f.countCalls("rm -f "+f.id) != 1 {
		t.Fatalf("report=%+v calls=%v", report, f.calls())
	}
	again, err := RecoverCleanup(context.Background(), f.bin, f.spec.StateDir, f.spec.Owner)
	if err != nil || len(again.Removed)+len(again.Refused)+len(again.AlreadyGone) != 0 || f.countCalls("rm -f") != 1 {
		t.Fatalf("second recovery not idempotent: %+v %v", again, err)
	}
}

func TestRecoverCleanupRefusesUnownedContainers(t *testing.T) {
	t.Run("label owner differs", func(t *testing.T) {
		f := newDockerFixture(t)
		if _, err := f.prepare(); err != nil {
			t.Fatal(err)
		}
		d := f.goodInspect()
		d.Config.Labels[LabelOwner] = "intruder"
		f.setInspect(d)
		report, err := RecoverCleanup(context.Background(), f.bin, f.spec.StateDir, f.spec.Owner)
		if err != nil || len(report.Refused) != 1 || len(report.Removed) != 0 || f.countCalls("rm") != 0 {
			t.Fatalf("report=%+v err=%v calls=%v", report, err, f.calls())
		}
	})
	t.Run("other state dir", func(t *testing.T) {
		f := newDockerFixture(t)
		if _, err := f.prepare(); err != nil {
			t.Fatal(err)
		}
		other := filepath.Join(t.TempDir(), "state")
		if err := os.MkdirAll(filepath.Join(other, "executor"), 0o700); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(ledgerPath(f.spec.StateDir))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(ledgerPath(other), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		report, err := RecoverCleanup(context.Background(), f.bin, other, f.spec.Owner)
		if err != nil || len(report.Refused) != 1 || f.countCalls("rm") != 0 {
			t.Fatalf("report=%+v err=%v calls=%v", report, err, f.calls())
		}
	})
	t.Run("caller is another owner", func(t *testing.T) {
		f := newDockerFixture(t)
		if _, err := f.prepare(); err != nil {
			t.Fatal(err)
		}
		before := len(f.calls())
		report, err := RecoverCleanup(context.Background(), f.bin, f.spec.StateDir, "someone-else")
		if err != nil || len(report.Refused) != 1 || len(f.calls()) != before {
			t.Fatalf("report=%+v err=%v calls=%v", report, err, f.calls())
		}
	})
	t.Run("empty owner", func(t *testing.T) {
		f := newDockerFixture(t)
		if _, err := RecoverCleanup(context.Background(), f.bin, f.spec.StateDir, ""); err == nil {
			t.Fatal("empty owner accepted")
		}
	})
}

func TestRecoverCleanupHandlesIntentAndGone(t *testing.T) {
	f := newDockerFixture(t)
	name := "hb-run-9-deadbeef"
	if err := appendRecord(f.spec.StateDir, containerRecord{Event: "intent", Name: name, Owner: f.spec.Owner, Run: "run-9"}); err != nil {
		t.Fatal(err)
	}
	d := f.goodInspect()
	d.ID = f.id
	d.Config.Labels[LabelRun] = "run-9"
	f.write("inspect-"+name+".json", f.docJSON(d))
	f.write("inspect-"+f.id+".json", f.docJSON(d))
	gone := "hb-run-10-feedface"
	if err := appendRecord(f.spec.StateDir, containerRecord{Event: "created", Name: gone, ID: "e" + f.id[1:], Owner: f.spec.Owner, Run: "run-10"}); err != nil {
		t.Fatal(err)
	}
	report, err := RecoverCleanup(context.Background(), f.bin, f.spec.StateDir, f.spec.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(report.Removed, []string{f.id}) || len(report.AlreadyGone) != 1 {
		t.Fatalf("report=%+v calls=%v", report, f.calls())
	}
	recs, _ := readLedger(f.spec.StateDir)
	if p := pendingContainers(recs); len(p) != 0 {
		t.Fatalf("pending after recovery: %+v", p)
	}
}

func TestDockerCloseFailureLeavesRecoverableEvidence(t *testing.T) {
	f := newDockerFixture(t)
	p, err := f.prepare()
	if err != nil {
		t.Fatal(err)
	}
	f.write("rm.fail", "")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := p.Close(ctx); err == nil {
		t.Fatal("failed rm reported as clean")
	}
	ev := p.(Evidencer).Evidence()
	if ev.Verified || len(ev.Errors) == 0 {
		t.Fatalf("evidence hides failure: %+v", ev)
	}
	recs, _ := readLedger(f.spec.StateDir)
	if len(pendingContainers(recs)) != 1 {
		t.Fatal("failed cleanup not left pending for recovery")
	}
	os.Remove(filepath.Join(f.dir, "rm.fail"))
	report, err := RecoverCleanup(context.Background(), f.bin, f.spec.StateDir, f.spec.Owner)
	if err != nil || len(report.Removed) != 1 {
		t.Fatalf("report=%+v err=%v", report, err)
	}
}
