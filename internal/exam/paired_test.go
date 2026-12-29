package exam

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func f64(v float64) *float64 { return &v }

func taskNames(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("task-%03d", i)
	}
	return out
}

func testProtocol(repeats, parallel int) Protocol {
	return Protocol{
		Schedule: "paired", Seed: 41, Repeats: repeats, ParallelRuns: parallel,
		MaxStartSkewMS: 5000, StopSkewMS: 30000, MaxSkewBreachesPerPool: 10,
		RoundBarrier: true, Metric: "first_attempt_success", Direction: "higher", PassAt: f64(1),
	}
}

func testSpec(nTasks, repeats, parallel int, comps ...ComparisonSpec) Spec {
	return Spec{EvaluationID: "eval-1", Protocol: testProtocol(repeats, parallel), Comparisons: comps, Tasks: taskNames(nTasks)}
}

func mustBuild(t *testing.T, spec Spec) []Block {
	t.Helper()
	blocks, err := BuildSchedule(spec)
	if err != nil {
		t.Fatalf("BuildSchedule: %v", err)
	}
	return blocks
}

func cloneBlocks(blocks []Block) []Block {
	out := make([]Block, len(blocks))
	for i, b := range blocks {
		b.OrderedArms = slices.Clone(b.OrderedArms)
		out[i] = b
	}
	return out
}

func slotCount(blocks []Block) int {
	n := 0
	for _, b := range blocks {
		n += len(b.OrderedArms)
	}
	return n
}

// firstStarts counts, per (comparison, repeat), how often each arm launches first.
func firstStarts(blocks []Block) map[string]map[string]int {
	out := map[string]map[string]int{}
	for _, b := range blocks {
		key := fmt.Sprintf("%s/%d", b.Comparison, b.Repeat)
		if out[key] == nil {
			out[key] = map[string]int{}
		}
		out[key][b.OrderedArms[0]]++
	}
	return out
}

func wantInvalid(t *testing.T, err error, what string) {
	t.Helper()
	if !errors.Is(err, ErrScheduleInvalid) {
		t.Fatalf("%s: want ErrScheduleInvalid, got %v", what, err)
	}
}

func TestPairedSchedule(t *testing.T) {
	two := []ComparisonSpec{
		{ID: "effect-a", Pool: "a", Arms: []string{"stock", "improved"}},
		{ID: "effect-b", Pool: "b", Arms: []string{"stock-b", "improved-b"}},
	}
	t.Run("full", func(t *testing.T) {
		spec := testSpec(68, 3, 4, two...)
		blocks := mustBuild(t, spec)
		if len(blocks) != 408 || slotCount(blocks) != 816 {
			t.Fatalf("got %d blocks / %d slots", len(blocks), slotCount(blocks))
		}
		if err := ValidateSchedule(spec, blocks); err != nil {
			t.Fatal(err)
		}
		fs := firstStarts(blocks)
		if len(fs) != 6 {
			t.Fatalf("rounds: %v", fs)
		}
		for key, counts := range fs {
			for arm, n := range counts {
				if n != 34 {
					t.Fatalf("%s arm %s first-starts %d, want 34", key, arm, n)
				}
			}
		}
		pos := map[string][]int{}
		for _, b := range blocks {
			pos[b.Pool] = append(pos[b.Pool], b.Position)
		}
		for pool, ps := range pos {
			slices.Sort(ps)
			for i, p := range ps {
				if p != i {
					t.Fatalf("pool %s positions not contiguous", pool)
				}
			}
		}
		again := mustBuild(t, spec)
		d1, err := ScheduleDigest(blocks)
		if err != nil {
			t.Fatal(err)
		}
		d2, _ := ScheduleDigest(again)
		if d1 != d2 || len(d1) != 64 {
			t.Fatalf("non-deterministic digest %s %s", d1, d2)
		}
		spec.Protocol.Seed = 42
		d3, _ := ScheduleDigest(mustBuild(t, spec))
		if d3 == d1 {
			t.Fatal("seed does not affect schedule")
		}
	})
	t.Run("odd", func(t *testing.T) {
		spec := testSpec(67, 3, 2, two[0])
		blocks := mustBuild(t, spec)
		if len(blocks) != 201 {
			t.Fatalf("blocks %d", len(blocks))
		}
		for key, counts := range firstStarts(blocks) {
			a, b := counts["stock"], counts["improved"]
			if a+b != 67 || a-b > 1 || b-a > 1 {
				t.Fatalf("%s unbalanced %v", key, counts)
			}
		}
	})
	t.Run("three-arm", func(t *testing.T) {
		spec := testSpec(10, 2, 3, ComparisonSpec{ID: "c3", Pool: "p", Arms: []string{"x", "y", "z"}})
		blocks := mustBuild(t, spec)
		if len(blocks) != 20 || slotCount(blocks) != 60 {
			t.Fatalf("got %d/%d", len(blocks), slotCount(blocks))
		}
		for r := 1; r <= 2; r++ {
			for p := 0; p < 3; p++ {
				counts := map[string]int{}
				for _, b := range blocks {
					if b.Repeat == r {
						counts[b.OrderedArms[p]]++
					}
				}
				for _, arm := range []string{"x", "y", "z"} {
					if counts[arm] < 3 || counts[arm] > 4 {
						t.Fatalf("repeat %d launch %d unbalanced %v", r, p, counts)
					}
				}
			}
		}
		for _, b := range blocks {
			got := slices.Sorted(slices.Values(b.OrderedArms))
			if !slices.Equal(got, []string{"x", "y", "z"}) {
				t.Fatalf("block %s arms %v", b.ID, b.OrderedArms)
			}
		}
	})
	t.Run("shared-baseline", func(t *testing.T) {
		spec := testSpec(5, 2, 2,
			ComparisonSpec{ID: "c1", Pool: "p", Arms: []string{"base", "a1"}},
			ComparisonSpec{ID: "c2", Pool: "p", Arms: []string{"base", "a2"}})
		blocks := mustBuild(t, spec)
		if len(blocks) != 20 || slotCount(blocks) != 40 {
			t.Fatalf("got %d/%d", len(blocks), slotCount(blocks))
		}
		ids := map[string]bool{}
		base := 0
		for _, b := range blocks {
			if ids[b.ID] {
				t.Fatalf("duplicate block id %s", b.ID)
			}
			ids[b.ID] = true
			if slices.Contains(b.OrderedArms, "base") {
				base++
			}
		}
		if base != 20 {
			t.Fatalf("baseline slots %d, want one per block", base)
		}
	})
	t.Run("capacity", func(t *testing.T) {
		spec := testSpec(4, 1, 2, ComparisonSpec{ID: "c3", Pool: "p", Arms: []string{"x", "y", "z"}})
		_, err := BuildSchedule(spec)
		if !errors.Is(err, ErrInsufficientCapacity) || !strings.Contains(err.Error(), "3") {
			t.Fatalf("want capacity error naming 3, got %v", err)
		}
		spec.Protocol.Schedule = "independent"
		spec.Protocol.ParallelRuns = 1
		blocks := mustBuild(t, spec)
		if len(blocks) != 12 || slotCount(blocks) != 12 {
			t.Fatalf("independent got %d/%d", len(blocks), slotCount(blocks))
		}
		if err := ValidateSchedule(spec, blocks); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("spec-errors", func(t *testing.T) {
		bad := []func(*Spec){
			func(s *Spec) { s.Tasks = nil },
			func(s *Spec) { s.Tasks = append(s.Tasks, s.Tasks[0]) },
			func(s *Spec) { s.Comparisons[0].Arms = []string{"only"} },
			func(s *Spec) { s.Comparisons[0].Arms = []string{"x", "x"} },
			func(s *Spec) { s.Protocol.Repeats = 0 },
			func(s *Spec) { s.Protocol.Schedule = "serial" },
			func(s *Spec) { s.Protocol.Metric = "best_of_n" },
			func(s *Spec) { s.Protocol.PassAt = nil },
			func(s *Spec) { s.Protocol.StopSkewMS = 10 },
			func(s *Spec) { s.Comparisons = append(s.Comparisons, s.Comparisons[0]) },
			func(s *Spec) { s.TaskGroups = map[string]string{"task-000": "g"} },
		}
		for i, mutate := range bad {
			spec := testSpec(4, 1, 2, ComparisonSpec{ID: "c", Pool: "p", Arms: []string{"x", "y"}})
			mutate(&spec)
			if _, err := BuildSchedule(spec); err == nil {
				t.Fatalf("case %d accepted", i)
			}
		}
	})
	t.Run("tamper", func(t *testing.T) {
		spec := testSpec(68, 2, 2, two[0])
		blocks := mustBuild(t, spec)
		digest, _ := ScheduleDigest(blocks)
		mutations := map[string]func([]Block) []Block{
			"drop":       func(b []Block) []Block { return b[1:] },
			"duplicate":  func(b []Block) []Block { return append(b, b[0]) },
			"id":         func(b []Block) []Block { b[3].ID = "other"; return b },
			"foreign":    func(b []Block) []Block { b[3].OrderedArms[1] = "intruder"; return b },
			"width":      func(b []Block) []Block { b[3].OrderedArms = b[3].OrderedArms[:1]; return b },
			"pool":       func(b []Block) []Block { b[3].Pool = "b"; return b },
			"position":   func(b []Block) []Block { b[4].Position = b[3].Position; return b },
			"task":       func(b []Block) []Block { b[3].Task = "task-999"; return b },
			"empty-task": func(b []Block) []Block { b[3].Task = ""; return b },
			"rounds": func(b []Block) []Block {
				first, last := 0, len(b)-1
				b[first].Position, b[last].Position = b[last].Position, b[first].Position
				return b
			},
			"imbalance": func(b []Block) []Block {
				a := b[5].OrderedArms
				a[0], a[1] = a[1], a[0]
				return b
			},
		}
		for name, mutate := range mutations {
			tampered := mutate(cloneBlocks(blocks))
			wantInvalid(t, ValidateSchedule(spec, tampered), name)
			if d, err := ScheduleDigest(tampered); err == nil && d == digest {
				t.Fatalf("%s: digest unchanged", name)
			}
		}
		small := spec
		small.Protocol.ParallelRuns = 1
		if err := ValidateSchedule(small, blocks); !errors.Is(err, ErrInsufficientCapacity) {
			t.Fatalf("capacity not rechecked: %v", err)
		}
	})
	t.Run("import", func(t *testing.T) {
		spec := testSpec(9, 2, 3,
			ComparisonSpec{ID: "c3", Pool: "p", Arms: []string{"x", "y", "z"}},
			ComparisonSpec{ID: "c2", Pool: "q", Arms: []string{"x", "w"}})
		blocks := mustBuild(t, spec)
		for _, format := range []string{"json", "csv"} {
			raw, err := FormatSchedule(blocks, format)
			if err != nil {
				t.Fatal(err)
			}
			got, err := ImportSchedule(spec, raw, format)
			if err != nil {
				t.Fatalf("%s import: %v", format, err)
			}
			d1, _ := ScheduleDigest(blocks)
			d2, _ := ScheduleDigest(got)
			if d1 != d2 {
				t.Fatalf("%s round trip changed digest", format)
			}
		}
		raw, _ := FormatSchedule(blocks, "csv")
		lines := strings.Split(string(raw), "\n")
		lines[1] = strings.Replace(lines[1], ",x", ",intruder", 1)
		if !strings.Contains(lines[1], "intruder") {
			lines[1] = strings.Replace(lines[1], ",y", ",intruder", 1)
			lines[1] = strings.Replace(lines[1], ",z", ",intruder", 1)
		}
		_, err := ImportSchedule(spec, []byte(strings.Join(lines, "\n")), "csv")
		wantInvalid(t, err, "csv tamper")
		_, err = ImportSchedule(spec, []byte(strings.Join(append(lines[:2], lines[3:]...), "\n")), "csv")
		wantInvalid(t, err, "csv missing slot")
		jraw, _ := FormatSchedule(blocks, "json")
		_, err = ImportSchedule(spec, bytes.Replace(jraw, []byte(`"x"`), []byte(`"intruder"`), 1), "json")
		wantInvalid(t, err, "json tamper")
		_, err = ImportSchedule(spec, []byte(`[{"id":"a","bogus":1}]`), "json")
		wantInvalid(t, err, "json unknown field")
		_, err = ImportSchedule(spec, jraw, "yaml")
		wantInvalid(t, err, "unknown format")
	})
	t.Run("cancel-recovery", func(t *testing.T) {
		spec := testSpec(6, 2, 2, two[0])
		blocks := mustBuild(t, spec)
		clk := newFakeClock()
		d, err := NewDispatcher(spec, blocks, clk.Now)
		if err != nil {
			t.Fatal(err)
		}
		first, _ := d.NextBlock("a")
		if first.Position != 0 {
			t.Fatalf("next block position %d", first.Position)
		}
		if _, err := d.Acquire(context.Background(), first.ID); err != nil {
			t.Fatal(err)
		}
		second := blocks[1]
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, err := d.Acquire(ctx, second.ID); done <- err }()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("want canceled, got %v", err)
		}
		if st := d.Status(); st.Available != 0 || st.InFlight != 1 {
			t.Fatalf("cancel leaked capacity: %+v", st)
		}
		if err := d.CompleteBlock(first.ID); err != nil {
			t.Fatal(err)
		}
		if st := d.Status(); st.Available != 2 {
			t.Fatalf("release failed: %+v", st)
		}
		// Recovery: rebuild from the same spec, no resampling, resume at the next block.
		again := mustBuild(t, spec)
		d1, _ := ScheduleDigest(blocks)
		d2, _ := ScheduleDigest(again)
		if d1 != d2 {
			t.Fatal("recovery resampled the schedule")
		}
		r, err := NewDispatcher(spec, again, clk.Now)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Restore([]string{again[0].ID, again[1].ID}); err != nil {
			t.Fatal(err)
		}
		if err := r.Restore([]string{"missing"}); err == nil {
			t.Fatal("restored unknown block")
		}
		if _, err := r.TryAcquire(again[0].ID); err == nil {
			t.Fatal("re-dispatched a completed block")
		}
		if _, err := r.TryAcquire(again[3].ID); !errors.Is(err, ErrScheduleInvalid) {
			t.Fatalf("out-of-order dispatch: %v", err)
		}
		next, ok := r.NextBlock("a")
		if !ok || next.ID != again[2].ID {
			t.Fatalf("resume at %v", next)
		}
		if _, err := r.TryAcquire(next.ID); err != nil {
			t.Fatal(err)
		}
	})
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}
func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newTestDispatcher(t *testing.T, spec Spec) (*Dispatcher, []Block, *fakeClock) {
	t.Helper()
	blocks := mustBuild(t, spec)
	clk := newFakeClock()
	d, err := NewDispatcher(spec, blocks, clk.Now)
	if err != nil {
		t.Fatal(err)
	}
	return d, blocks, clk
}

func nextIn(t *testing.T, d *Dispatcher, pool string) Block {
	t.Helper()
	b, ok := d.NextBlock(pool)
	if !ok {
		t.Fatalf("no pending block in pool %s", pool)
	}
	return b
}

func startAll(t *testing.T, d *Dispatcher, clk *fakeClock, b Block, gap time.Duration) {
	t.Helper()
	for i, arm := range b.OrderedArms {
		if i > 0 {
			clk.Advance(gap)
		}
		if err := d.MarkStarted(b.ID, arm); err != nil {
			t.Fatalf("start %s/%s: %v", b.ID, arm, err)
		}
	}
}

func twoPools() []ComparisonSpec {
	return []ComparisonSpec{
		{ID: "ca", Pool: "a", Arms: []string{"a0", "a1"}},
		{ID: "cb", Pool: "b", Arms: []string{"b0", "b1"}},
	}
}

func TestPairedDispatcherAtomicReservation(t *testing.T) {
	spec := testSpec(4, 1, 3, twoPools()...)
	spec.Protocol.RoundBarrier = false
	d, _, clk := newTestDispatcher(t, spec)
	a := nextIn(t, d, "a")
	if _, err := d.TryAcquire(a.ID); err != nil {
		t.Fatal(err)
	}
	b := nextIn(t, d, "b")
	if _, err := d.TryAcquire(b.ID); !errors.Is(err, ErrDispatchBusy) {
		t.Fatalf("want busy, got %v", err)
	}
	if st := d.Status(); st.Available != 1 {
		t.Fatalf("partial reservation held: %+v", st)
	}
	got := make(chan error, 1)
	go func() { _, err := d.Acquire(context.Background(), b.ID); got <- err }()
	startAll(t, d, clk, a, 0)
	if err := d.CompleteBlock(a.ID); err != nil {
		t.Fatal(err)
	}
	if err := <-got; err != nil {
		t.Fatalf("waiting acquire: %v", err)
	}
	if st := d.Status(); st.Available != 1 || st.InFlight != 1 {
		t.Fatalf("after handoff: %+v", st)
	}
	if err := d.CompleteBlock(a.ID); err == nil {
		t.Fatal("double completion accepted")
	}
}

func TestPairedDispatcherConcurrentCapacity(t *testing.T) {
	comps := []ComparisonSpec{}
	for i := 0; i < 6; i++ {
		comps = append(comps, ComparisonSpec{ID: fmt.Sprintf("c%d", i), Pool: fmt.Sprintf("p%d", i), Arms: []string{"x", "y", "z"}})
	}
	spec := testSpec(5, 2, 7, comps...)
	spec.Protocol.RoundBarrier = false
	d, _, _ := newTestDispatcher(t, spec)
	var inUse, peak atomic.Int64
	var wg sync.WaitGroup
	for _, c := range comps {
		wg.Add(1)
		go func(pool string) {
			defer wg.Done()
			for {
				b, ok := d.NextBlock(pool)
				if !ok {
					return
				}
				if _, err := d.Acquire(context.Background(), b.ID); err != nil {
					t.Error(err)
					return
				}
				n := inUse.Add(int64(len(b.OrderedArms)))
				for {
					p := peak.Load()
					if n <= p || peak.CompareAndSwap(p, n) {
						break
					}
				}
				for _, arm := range b.OrderedArms {
					if err := d.MarkStarted(b.ID, arm); err != nil {
						t.Error(err)
					}
				}
				inUse.Add(-int64(len(b.OrderedArms)))
				if err := d.CompleteBlock(b.ID); err != nil {
					t.Error(err)
				}
			}
		}(c.Pool)
	}
	wg.Wait()
	if peak.Load() > 7 {
		t.Fatalf("capacity exceeded: %d", peak.Load())
	}
	if st := d.Status(); st.Completed != 60 || st.Available != 7 {
		t.Fatalf("final status %+v", st)
	}
}

func TestPairedDispatcherSkewThresholds(t *testing.T) {
	t.Run("equal-no-breach", func(t *testing.T) {
		d, _, clk := newTestDispatcher(t, testSpec(4, 1, 2, twoPools()[0]))
		b := nextIn(t, d, "a")
		d.TryAcquire(b.ID)
		startAll(t, d, clk, b, 5000*time.Millisecond)
		st := d.Status()
		if st.Paused || st.ProtocolFailed || st.PoolBreaches["a"] != 0 {
			t.Fatalf("threshold-equal skew breached: %+v", st)
		}
		if rec := st.Starts[b.ID]; rec.SkewMS != 5000 || rec.Reversed {
			t.Fatalf("start record %+v", rec)
		}
	})
	t.Run("soft-pause-ack", func(t *testing.T) {
		d, _, clk := newTestDispatcher(t, testSpec(4, 1, 4, twoPools()...))
		a := nextIn(t, d, "a")
		d.TryAcquire(a.ID)
		startAll(t, d, clk, a, 5001*time.Millisecond)
		st := d.Status()
		if !st.Paused || st.ProtocolFailed || st.PoolBreaches["a"] != 1 {
			t.Fatalf("soft breach not paused: %+v", st)
		}
		if _, err := d.TryAcquire(nextIn(t, d, "b").ID); !errors.Is(err, ErrInfraPaused) {
			t.Fatalf("want paused, got %v", err)
		}
		if err := d.CompleteBlock(a.ID); err != nil {
			t.Fatalf("in-flight block must finish while paused: %v", err)
		}
		if err := d.AckSkew(a.ID, ""); err == nil {
			t.Fatal("ack without operator accepted")
		}
		if err := d.AckSkew("nope", "alice"); err == nil {
			t.Fatal("ack of unknown breach accepted")
		}
		if err := d.AckSkew(a.ID, "alice"); err != nil {
			t.Fatal(err)
		}
		st = d.Status()
		if st.Paused || len(st.Acks) != 1 || st.Acks[0].Operator != "alice" {
			t.Fatalf("ack not recorded: %+v", st)
		}
		if _, err := d.TryAcquire(nextIn(t, d, "b").ID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("hard-stop", func(t *testing.T) {
		d, _, clk := newTestDispatcher(t, testSpec(4, 1, 2, twoPools()[0]))
		a := nextIn(t, d, "a")
		d.TryAcquire(a.ID)
		startAll(t, d, clk, a, 30001*time.Millisecond)
		if st := d.Status(); !st.ProtocolFailed || len(st.FailReasons) == 0 {
			t.Fatalf("hard skew not failed: %+v", st)
		}
		if err := d.AckSkew(a.ID, "alice"); !errors.Is(err, ErrProtocolFailed) {
			t.Fatalf("hard stop ackable: %v", err)
		}
		d.CompleteBlock(a.ID)
		if _, err := d.TryAcquire(nextIn(t, d, "a").ID); !errors.Is(err, ErrProtocolFailed) {
			t.Fatalf("want protocol failed, got %v", err)
		}
		if _, err := d.Acquire(context.Background(), nextIn(t, d, "a").ID); !errors.Is(err, ErrProtocolFailed) {
			t.Fatalf("blocking acquire must fail fast: %v", err)
		}
	})
	t.Run("breach-budget", func(t *testing.T) {
		spec := testSpec(4, 1, 2, twoPools()[0])
		spec.Protocol.MaxSkewBreachesPerPool = 1
		d, _, clk := newTestDispatcher(t, spec)
		for i := 0; i < 2; i++ {
			b := nextIn(t, d, "a")
			if _, err := d.TryAcquire(b.ID); err != nil {
				t.Fatal(err)
			}
			startAll(t, d, clk, b, 6*time.Second)
			d.CompleteBlock(b.ID)
			if i == 0 {
				if err := d.AckSkew(b.ID, "bob"); err != nil {
					t.Fatal(err)
				}
			}
		}
		if st := d.Status(); !st.ProtocolFailed || st.PoolBreaches["a"] != 2 {
			t.Fatalf("breach budget not enforced: %+v", st)
		}
	})
	t.Run("reversal", func(t *testing.T) {
		d, _, clk := newTestDispatcher(t, testSpec(4, 1, 2, twoPools()[0]))
		b := nextIn(t, d, "a")
		d.TryAcquire(b.ID)
		d.MarkStarted(b.ID, b.OrderedArms[1])
		clk.Advance(time.Millisecond) // a real reversal: the planned-second arm started earlier
		d.MarkStarted(b.ID, b.OrderedArms[0])
		if err := d.MarkStarted(b.ID, b.OrderedArms[0]); err == nil {
			t.Fatal("double start accepted")
		}
		rec := d.Status().Starts[b.ID]
		if !rec.Reversed || !slices.Equal(rec.ActualOrder, []string{b.OrderedArms[1], b.OrderedArms[0]}) {
			t.Fatalf("reversal not tracked: %+v", rec)
		}
	})
}

func TestPairedIncompleteBudget(t *testing.T) {
	spec := testSpec(4, 1, 2, twoPools()[0])
	spec.Protocol.MaxSkewBreachesPerPool = 1
	d, _, clk := newTestDispatcher(t, spec)
	for i := 0; i < 2; i++ {
		b := nextIn(t, d, "a")
		if _, err := d.TryAcquire(b.ID); err != nil {
			t.Fatal(err)
		}
		if err := d.MarkStarted(b.ID, b.OrderedArms[0]); err != nil {
			t.Fatal(err)
		}
		clk.Advance(6 * time.Second)
		d.CheckWatchdog()
		if err := d.CompleteBlock(b.ID); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := d.AckSkew(b.ID, "test"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if s := d.Status(); !s.ProtocolFailed || s.PoolBreaches["a"] != 2 {
		t.Fatalf("incomplete siblings must exhaust the budget: %+v", s)
	}
}

func TestPairedLateHardConfirmation(t *testing.T) {
	for _, tc := range []struct {
		gap            time.Duration
		paused, failed bool
	}{
		{50 * time.Millisecond, false, false}, {6 * time.Second, true, false}, {31 * time.Second, true, true},
	} {
		t.Run(tc.gap.String(), func(t *testing.T) {
			d, _, clk := newTestDispatcher(t, testSpec(4, 1, 2, twoPools()[0]))
			b := nextIn(t, d, "a")
			if _, err := d.TryAcquire(b.ID); err != nil {
				t.Fatal(err)
			}
			ts := clk.Now()
			if err := d.MarkStarted(b.ID, b.OrderedArms[0]); err != nil {
				t.Fatal(err)
			}
			clk.Advance(31 * time.Second)
			d.CheckWatchdog()
			if err := d.AckSkew(b.ID, "test"); !errors.Is(err, ErrProtocolFailed) {
				t.Fatalf("timeout must block acknowledgement: %v", err)
			}
			if err := d.MarkStartedAt(b.ID, b.OrderedArms[1], ts.Add(tc.gap)); err != nil {
				t.Fatal(err)
			}
			s := d.Status()
			if s.ProtocolFailed != tc.failed || s.Paused != tc.paused || (len(s.FailReasons) > 0) != tc.failed {
				t.Fatalf("incorrect state after confirmation: %+v", s)
			}
		})
	}
}

func TestPairedDispatcherWatchdog(t *testing.T) {
	d, _, clk := newTestDispatcher(t, testSpec(4, 1, 2, twoPools()[0]))
	b := nextIn(t, d, "a")
	d.TryAcquire(b.ID)
	d.MarkStarted(b.ID, b.OrderedArms[0])
	clk.Advance(5000 * time.Millisecond)
	d.CheckWatchdog()
	if st := d.Status(); st.Paused {
		t.Fatalf("watchdog fired at threshold: %+v", st)
	}
	ticks := make(chan time.Time)
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { d.RunWatchdog(ctx, ticks); close(stopped) }()
	clk.Advance(time.Millisecond)
	ticks <- clk.Now()
	ticks <- clk.Now() // second tick guarantees the first was processed
	st := d.Status()
	if !st.Paused || st.ProtocolFailed || st.PoolBreaches["a"] != 1 || len(st.Alerts) == 0 {
		t.Fatalf("unstarted sibling not detected: %+v", st)
	}
	clk.Advance(25 * time.Second)
	ticks <- clk.Now()
	ticks <- clk.Now()
	cancel()
	<-stopped
	st = d.Status()
	if !st.ProtocolFailed {
		t.Fatalf("stalled sibling past stop threshold not failed: %+v", st)
	}
	if st.PoolBreaches["a"] != 1 {
		t.Fatalf("watchdog double counted breach: %+v", st.PoolBreaches)
	}
}

func TestPairedDispatcherWatchdogThenStart(t *testing.T) {
	d, _, clk := newTestDispatcher(t, testSpec(4, 1, 2, twoPools()[0]))
	b := nextIn(t, d, "a")
	d.TryAcquire(b.ID)
	d.MarkStarted(b.ID, b.OrderedArms[0])
	clk.Advance(6 * time.Second)
	d.CheckWatchdog()
	d.MarkStarted(b.ID, b.OrderedArms[1])
	if st := d.Status(); st.PoolBreaches["a"] != 1 || st.ProtocolFailed || !st.Paused {
		t.Fatalf("breach should be counted once: %+v", st)
	}
}

func TestPairedDispatcherMultiPool(t *testing.T) {
	spec := testSpec(3, 1, 4, twoPools()...)
	d, _, _ := newTestDispatcher(t, spec)
	a := nextIn(t, d, "a")
	b := nextIn(t, d, "b")
	if _, err := d.TryAcquire(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := d.TryAcquire(b.ID); err != nil {
		t.Fatalf("independent pool blocked: %v", err)
	}
	if st := d.Status(); st.Available != 0 || st.InFlight != 2 {
		t.Fatalf("status %+v", st)
	}
	if n, ok := d.NextBlock("a"); !ok || n.ID == a.ID {
		t.Fatalf("next block should skip in-flight block: %v", n)
	}
	d.CompleteBlock(b.ID)
	if _, err := d.TryAcquire(nextIn(t, d, "a").ID); !errors.Is(err, ErrDispatchBusy) {
		t.Fatalf("pool a must advance one block at a time: %v", err)
	}
	if _, err := d.TryAcquire(nextIn(t, d, "b").ID); err != nil {
		t.Fatal(err)
	}
}

func TestPairedDispatcherRoundBarrier(t *testing.T) {
	for _, barrier := range []bool{true, false} {
		spec := testSpec(1, 2, 4, twoPools()...)
		spec.Protocol.RoundBarrier = barrier
		d, _, clk := newTestDispatcher(t, spec)
		a1 := nextIn(t, d, "a")
		d.TryAcquire(a1.ID)
		startAll(t, d, clk, a1, 0)
		d.CompleteBlock(a1.ID)
		a2 := nextIn(t, d, "a")
		if a2.Repeat != 2 {
			t.Fatalf("expected repeat 2, got %+v", a2)
		}
		_, err := d.TryAcquire(a2.ID)
		if barrier && !errors.Is(err, ErrDispatchBusy) {
			t.Fatalf("barrier ignored: %v", err)
		}
		if !barrier && err != nil {
			t.Fatalf("no barrier but blocked: %v", err)
		}
		if barrier {
			b1 := nextIn(t, d, "b")
			d.TryAcquire(b1.ID)
			startAll(t, d, clk, b1, 0)
			d.CompleteBlock(b1.ID)
			if _, err := d.TryAcquire(a2.ID); err != nil {
				t.Fatalf("barrier not lifted: %v", err)
			}
		}
	}
}

func blockFor(t *testing.T, blocks []Block, comparison, task string, repeat int) Block {
	t.Helper()
	for _, b := range blocks {
		if b.Comparison == comparison && b.Task == task && b.Repeat == repeat {
			return b
		}
	}
	t.Fatalf("no block %s/%s/%d", comparison, task, repeat)
	return Block{}
}

func scoredRow(t *testing.T, blocks []Block, comparison, task string, repeat int, arm string, score float64) Observation {
	t.Helper()
	b := blockFor(t, blocks, comparison, task, repeat)
	return Observation{
		BlockID: b.ID, Comparison: comparison, Task: task, Repeat: repeat, Arm: arm,
		RunUID: b.ID + "/" + arm, Attempt: 1, StartOrder: slices.Index(b.OrderedArms, arm) + 1,
		ExecutionStatus: "completed", Validity: "valid", GradeStatus: "scored", RawScore: f64(score),
		InfraOK: true, Requests: 2, TokensIn: 100, TokensOut: 10, Seconds: 1.5, StartSkewMS: 7,
	}
}

func findContrast(t *testing.T, r Report, comparison, arm string) ContrastReport {
	t.Helper()
	for _, c := range r.Comparisons {
		if c.ID != comparison {
			continue
		}
		for _, k := range c.Contrasts {
			if k.Arm == arm {
				return k
			}
		}
	}
	t.Fatalf("no contrast %s/%s in %+v", comparison, arm, r)
	return ContrastReport{}
}

func findArm(t *testing.T, r Report, comparison, arm string) ArmReport {
	t.Helper()
	for _, c := range r.Comparisons {
		for _, a := range c.Arms {
			if c.ID == comparison && a.Arm == arm {
				return a
			}
		}
	}
	t.Fatalf("no arm %s/%s", comparison, arm)
	return ArmReport{}
}

func near(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }

// statsFixture: A=[1,0,0,1], B=[1,1,1,invalid].
func statsFixture(t *testing.T) (Spec, []Block, []Observation) {
	spec := testSpec(4, 1, 2, ComparisonSpec{ID: "c", Pool: "p", Arms: []string{"A", "B"}})
	blocks := mustBuild(t, spec)
	var rows []Observation
	for i, v := range []float64{1, 0, 0, 1} {
		rows = append(rows, scoredRow(t, blocks, "c", spec.Tasks[i], 1, "A", v))
	}
	for i := 0; i < 3; i++ {
		rows = append(rows, scoredRow(t, blocks, "c", spec.Tasks[i], 1, "B", 1))
	}
	inv := scoredRow(t, blocks, "c", spec.Tasks[3], 1, "B", 1)
	inv.Validity, inv.Reason = "invalid", "forbidden_tool"
	rows = append(rows, inv)
	return spec, blocks, rows
}

func TestPairedStats(t *testing.T) {
	t.Run("binary", func(t *testing.T) {
		spec, blocks, rows := statsFixture(t)
		r, err := Summarize(spec, blocks, rows)
		if err != nil {
			t.Fatal(err)
		}
		k := findContrast(t, r, "c", "B")
		if k.Baseline != "A" || k.Wins != 2 || k.Losses != 1 || k.Ties != 1 || k.PlannedPairs != 4 {
			t.Fatalf("contrast %+v", k)
		}
		if k.NetImprovement == nil || !near(*k.NetImprovement, 0.25) {
			t.Fatalf("net improvement %v", k.NetImprovement)
		}
		if !k.ConfirmatoryAllowed || !r.ConfirmatoryAllowed {
			t.Fatalf("complete valid run blocked: %+v", k.ConfirmatoryBlockedReasons)
		}
		b := findArm(t, r, "c", "B")
		if b.Planned != 4 || b.Started != 4 || b.Scorable != 4 || b.Invalid != 1 || b.InvalidReasons["forbidden_tool"] != 1 {
			t.Fatalf("arm B %+v", b)
		}
		if b.FirstAttemptRate == nil || !near(*b.FirstAttemptRate, 0.75) || b.Requests != 8 || b.TokensIn != 400 {
			t.Fatalf("arm B rate/usage %+v", b)
		}
		if a := findArm(t, r, "c", "A"); a.FirstAttemptRate == nil || !near(*a.FirstAttemptRate, 0.5) {
			t.Fatalf("arm A %+v", a)
		}
		if k.MeanDelta == nil || !near(*k.MeanDelta, 0.25) {
			t.Fatalf("mean delta %v", k.MeanDelta)
		}
		if c := r.Comparisons[0]; c.StartSkewMS.Count != 4 || c.StartSkewMS.Max != 7 || c.StartOrderReversals != 0 {
			t.Fatalf("skew/reversal stats %+v", c)
		}
		if _, err := json.Marshal(r); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("infra-error-blocks-confirmatory", func(t *testing.T) {
		spec, blocks, rows := statsFixture(t)
		rows[7].Validity, rows[7].InfraOK, rows[7].Reason = "", false, "gateway_down"
		r, err := Summarize(spec, blocks, rows)
		if err != nil {
			t.Fatal(err)
		}
		k := findContrast(t, r, "c", "B")
		if k.ConfirmatoryAllowed || r.ConfirmatoryAllowed || len(k.ConfirmatoryBlockedReasons) == 0 {
			t.Fatalf("infra error allowed confirmatory: %+v", k)
		}
		if k.Wins != 2 || k.Losses != 0 || k.ScorablePairs != 3 || k.NetImprovement == nil || !near(*k.NetImprovement, 0.5) {
			t.Fatalf("diagnostic contrast %+v", k)
		}
		if b := findArm(t, r, "c", "B"); b.InfraErrors != 1 || b.Scorable != 3 || b.Planned != 4 {
			t.Fatalf("arm %+v", b)
		}
	})
	t.Run("protocol-failed", func(t *testing.T) {
		spec, blocks, rows := statsFixture(t)
		r, err := SummarizeRun(spec, blocks, rows, RunStatus{ProtocolFailed: true, Reasons: []string{"hard skew"}})
		if err != nil {
			t.Fatal(err)
		}
		if r.ConfirmatoryAllowed || findContrast(t, r, "c", "B").ConfirmatoryAllowed {
			t.Fatal("protocol failure allowed confirmatory")
		}
	})
	t.Run("missing-not-zero", func(t *testing.T) {
		spec, blocks, rows := statsFixture(t)
		r, err := Summarize(spec, blocks, rows[:7])
		if err != nil {
			t.Fatal(err)
		}
		k := findContrast(t, r, "c", "B")
		if k.Losses != 0 || k.ScorablePairs != 3 || k.ConfirmatoryAllowed {
			t.Fatalf("unstarted slot scored: %+v", k)
		}
		if b := findArm(t, r, "c", "B"); b.Missing != 1 || b.Started != 3 {
			t.Fatalf("arm %+v", b)
		}
	})
	t.Run("first-attempt-only", func(t *testing.T) {
		spec, blocks, rows := statsFixture(t)
		retry := rows[1] // A task-001 failed attempt 1
		retry.Attempt, retry.RawScore, retry.Requests = 2, f64(1), 5
		r, err := Summarize(spec, blocks, append(rows, retry))
		if err != nil {
			t.Fatal(err)
		}
		if k := findContrast(t, r, "c", "B"); k.Wins != 2 {
			t.Fatalf("later attempt substituted: %+v", k)
		}
		if a := findArm(t, r, "c", "A"); a.Requests != 13 {
			t.Fatalf("retry usage not billed: %d", a.Requests)
		}
		if _, err := Summarize(spec, blocks, append(rows, rows[0])); err == nil {
			t.Fatal("duplicate observation accepted")
		}
	})
	t.Run("lower-is-better", func(t *testing.T) {
		spec := testSpec(4, 1, 2, ComparisonSpec{ID: "c", Pool: "p", Arms: []string{"A", "B"}})
		spec.Protocol.Metric, spec.Protocol.Direction, spec.Protocol.PassAt, spec.Protocol.Failure = "first_attempt_score", "lower", nil, 100
		blocks := mustBuild(t, spec)
		var rows []Observation
		for i := range 4 {
			rows = append(rows, scoredRow(t, blocks, "c", spec.Tasks[i], 1, "A", 10))
		}
		for i, v := range []float64{7, 12, 10} {
			rows = append(rows, scoredRow(t, blocks, "c", spec.Tasks[i], 1, "B", v))
		}
		ns := scoredRow(t, blocks, "c", spec.Tasks[3], 1, "B", 0)
		ns.GradeStatus, ns.RawScore = "no_score", nil
		rows = append(rows, ns)
		r, err := Summarize(spec, blocks, rows)
		if err != nil {
			t.Fatal(err)
		}
		k := findContrast(t, r, "c", "B")
		if k.Wins != 1 || k.Losses != 2 || k.Ties != 1 {
			t.Fatalf("lower contrast %+v", k)
		}
		// improvement deltas: +3, -2, 0, -90; original units B-A: -3, +2, 0, +90
		if k.MeanDelta == nil || !near(*k.MeanDelta, -89.0/4) {
			t.Fatalf("improvement delta %v", *k.MeanDelta)
		}
		if k.MeanDeltaOriginal == nil || !near(*k.MeanDeltaOriginal, 89.0/4) {
			t.Fatalf("original-unit delta %v", *k.MeanDeltaOriginal)
		}
		if b := findArm(t, r, "c", "B"); b.MeanScore == nil || !near(*b.MeanScore, 129.0/4) || b.FirstAttemptRate != nil {
			t.Fatalf("arm B %+v", b)
		}
		if !k.ConfirmatoryAllowed {
			t.Fatalf("blocked: %v", k.ConfirmatoryBlockedReasons)
		}
	})
	t.Run("pass-at-threshold-lower", func(t *testing.T) {
		spec := testSpec(2, 1, 2, ComparisonSpec{ID: "c", Pool: "p", Arms: []string{"A", "B"}})
		spec.Protocol.Direction, spec.Protocol.PassAt = "lower", f64(5)
		blocks := mustBuild(t, spec)
		rows := []Observation{
			scoredRow(t, blocks, "c", spec.Tasks[0], 1, "A", 6), scoredRow(t, blocks, "c", spec.Tasks[0], 1, "B", 5),
			scoredRow(t, blocks, "c", spec.Tasks[1], 1, "A", 4), scoredRow(t, blocks, "c", spec.Tasks[1], 1, "B", 4.5),
		}
		r, err := Summarize(spec, blocks, rows)
		if err != nil {
			t.Fatal(err)
		}
		if k := findContrast(t, r, "c", "B"); k.Wins != 1 || k.Ties != 1 || !near(*k.NetImprovement, 0.5) {
			t.Fatalf("contrast %+v", k)
		}
	})
	t.Run("zero-denominator", func(t *testing.T) {
		spec, blocks, _ := statsFixture(t)
		r, err := Summarize(spec, blocks, nil)
		if err != nil {
			t.Fatal(err)
		}
		k := findContrast(t, r, "c", "B")
		if k.MeanDelta != nil || k.ScorablePairs != 0 || k.ConfirmatoryAllowed || *k.NetImprovement != 0 {
			t.Fatalf("empty contrast %+v", k)
		}
		if a := findArm(t, r, "c", "A"); a.FirstAttemptRate != nil || a.Missing != 4 || a.Started != 0 {
			t.Fatalf("empty arm %+v", a)
		}
		if _, err := json.Marshal(r); err != nil {
			t.Fatalf("report not serializable: %v", err)
		}
	})
	t.Run("multi-arm", func(t *testing.T) {
		spec := testSpec(2, 2, 3, ComparisonSpec{ID: "m", Pool: "p", Arms: []string{"A", "B", "C"}})
		blocks := mustBuild(t, spec)
		var rows []Observation
		for _, task := range spec.Tasks {
			for r := 1; r <= 2; r++ {
				rows = append(rows, scoredRow(t, blocks, "m", task, r, "A", 0),
					scoredRow(t, blocks, "m", task, r, "B", 1),
					scoredRow(t, blocks, "m", task, r, "C", 0))
			}
		}
		r, err := Summarize(spec, blocks, rows)
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Comparisons[0].Contrasts) != 2 {
			t.Fatalf("contrasts %+v", r.Comparisons[0].Contrasts)
		}
		if k := findContrast(t, r, "m", "B"); k.Wins != 4 || k.PlannedPairs != 4 || !near(*k.NetImprovement, 1) {
			t.Fatalf("B vs A %+v", k)
		}
		if k := findContrast(t, r, "m", "C"); k.Ties != 4 || !near(*k.NetImprovement, 0) {
			t.Fatalf("C vs A %+v", k)
		}
		if r.PlannedSlots != 12 {
			t.Fatalf("planned slots %d", r.PlannedSlots)
		}
	})
	t.Run("rejects", func(t *testing.T) {
		spec, blocks, rows := statsFixture(t)
		noPass := spec
		noPass.Protocol.PassAt = nil
		if _, err := Summarize(noPass, blocks, rows); err == nil {
			t.Fatal("first_attempt_success without pass_at accepted")
		}
		bad := []func(*Observation){
			func(o *Observation) { o.BlockID = "nope" },
			func(o *Observation) { o.Arm = "Z" },
			func(o *Observation) { o.Task = "task-003" },
			func(o *Observation) { o.Attempt = 0 },
			func(o *Observation) { o.Validity = "maybe" },
			func(o *Observation) { o.GradeStatus = "scored"; o.RawScore = nil },
		}
		for i, mutate := range bad {
			rs := slices.Clone(rows)
			mutate(&rs[0])
			if _, err := Summarize(spec, blocks, rs); err == nil {
				t.Fatalf("bad row %d accepted", i)
			}
		}
	})
	t.Run("jsonl", func(t *testing.T) {
		spec, blocks, rows := statsFixture(t)
		raw, err := FormatObservationsJSONL(rows)
		if err != nil {
			t.Fatal(err)
		}
		rev := slices.Clone(rows)
		slices.Reverse(rev)
		raw2, _ := FormatObservationsJSONL(rev)
		if !bytes.Equal(raw, raw2) {
			t.Fatal("JSONL export not deterministic")
		}
		lines := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
		if len(lines) != 8 {
			t.Fatalf("lines %d", len(lines))
		}
		for _, line := range lines {
			var o Observation
			if err := json.Unmarshal([]byte(line), &o); err != nil || o.BlockID == "" {
				t.Fatalf("bad line %q: %v", line, err)
			}
		}
		scored, err := ScoredObservationsJSONL(spec, blocks, rows)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(scored), `"primary":0`) || !strings.Contains(string(scored), `"outcome":"invalid"`) {
			t.Fatalf("scored export missing primary metric: %s", scored)
		}
	})
	t.Run("independent", func(t *testing.T) {
		spec, _, _ := statsFixture(t)
		spec.Protocol.Schedule, spec.Protocol.ParallelRuns = "independent", 1
		blocks := mustBuild(t, spec)
		var rows []Observation
		for i, v := range []float64{1, 0, 0, 1} {
			rows = append(rows, scoredRow(t, blocks, "c", spec.Tasks[i], 1, "A", v))
		}
		for i := range 4 {
			for _, b := range blocks {
				if b.Task == spec.Tasks[i] && b.OrderedArms[0] == "B" {
					o := scoredRow(t, blocks, "c", spec.Tasks[i], 1, "B", 1)
					o.BlockID, o.StartOrder = b.ID, 1
					rows = append(rows, o)
				}
			}
		}
		for i := range rows[:4] {
			for _, b := range blocks {
				if b.Task == rows[i].Task && b.OrderedArms[0] == "A" {
					rows[i].BlockID, rows[i].StartOrder = b.ID, 1
				}
			}
		}
		r, err := Summarize(spec, blocks, rows)
		if err != nil {
			t.Fatal(err)
		}
		if r.Comparisons[0].Paired || findContrast(t, r, "c", "B").Wins != 2 {
			t.Fatalf("independent report %+v", r.Comparisons[0])
		}
	})
}

// Start facts arrive at the dispatcher in observation order, which can invert
// the real start order (arm A's confirmation waits 150ms on a lock while arm
// B, which started 3ms after A, records first). Order and skew must come from
// the recorded start instants, with the planned index breaking ties.
func TestPairedDispatcherMarkStartedAtUsesActualStartTime(t *testing.T) {
	spec := testSpec(2, 1, 2, ComparisonSpec{ID: "c", Pool: "p", Arms: []string{"x", "y"}})
	spec.Protocol.RoundBarrier = false
	spec.Protocol.MaxStartSkewMS = 100
	spec.Protocol.StopSkewMS = 1000
	d, _, clk := newTestDispatcher(t, spec)

	b := nextIn(t, d, "p")
	if _, err := d.TryAcquire(b.ID); err != nil {
		t.Fatal(err)
	}
	first, second := b.OrderedArms[0], b.OrderedArms[1]
	t0 := clk.Now()
	clk.Advance(3 * time.Millisecond)
	if err := d.MarkStartedAt(b.ID, second, t0.Add(3*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	clk.Advance(150 * time.Millisecond) // first's confirmation is observed 150ms late
	if err := d.MarkStartedAt(b.ID, first, t0); err != nil {
		t.Fatal(err)
	}
	st := d.Status()
	rec := st.Starts[b.ID]
	if rec.SkewMS != 3 || st.Paused || len(st.Alerts) != 0 || len(st.PendingAcks) != 0 {
		t.Fatalf("skew must be the 3ms start gap, not the 150ms observation lag: skew=%d paused=%v alerts=%v", rec.SkewMS, st.Paused, st.Alerts)
	}
	if !slices.Equal(rec.ActualOrder, []string{first, second}) || rec.Reversed {
		t.Fatalf("actual order = %v reversed=%v, want [%s %s]", rec.ActualOrder, rec.Reversed, first, second)
	}
	if !rec.StartedAt[first].Equal(t0) || !rec.StartedAt[second].Equal(t0.Add(3*time.Millisecond)) {
		t.Fatalf("recorded start instants changed: %v", rec.StartedAt)
	}
	if err := d.MarkStartedAt(b.ID, first, t0); !errors.Is(err, ErrScheduleInvalid) {
		t.Fatalf("duplicate start accepted: %v", err)
	}
	if err := d.CompleteBlock(b.ID); err != nil {
		t.Fatal(err)
	}

	// Identical instants: the planned launch index breaks the tie no matter
	// which confirmation arrived first.
	b2 := nextIn(t, d, "p")
	if _, err := d.TryAcquire(b2.ID); err != nil {
		t.Fatal(err)
	}
	same := clk.Now()
	for _, arm := range []string{b2.OrderedArms[1], b2.OrderedArms[0]} {
		if err := d.MarkStartedAt(b2.ID, arm, same); err != nil {
			t.Fatal(err)
		}
	}
	if rec := d.Status().Starts[b2.ID]; !slices.Equal(rec.ActualOrder, b2.OrderedArms) || rec.SkewMS != 0 || rec.Reversed {
		t.Fatalf("tie order = %v (planned %v) skew=%d", rec.ActualOrder, b2.OrderedArms, rec.SkewMS)
	}
}

// The legacy MarkStarted stays a thin wrapper sampling the dispatcher clock.
func TestPairedDispatcherMarkStartedLegacyWrapper(t *testing.T) {
	spec := testSpec(1, 1, 2, ComparisonSpec{ID: "c", Pool: "p", Arms: []string{"x", "y"}})
	d, _, clk := newTestDispatcher(t, spec)
	b := nextIn(t, d, "p")
	if _, err := d.TryAcquire(b.ID); err != nil {
		t.Fatal(err)
	}
	startAll(t, d, clk, b, 7*time.Millisecond)
	rec := d.Status().Starts[b.ID]
	if rec.SkewMS != 7 || !slices.Equal(rec.ActualOrder, b.OrderedArms) {
		t.Fatalf("legacy MarkStarted: %+v", rec)
	}
}
