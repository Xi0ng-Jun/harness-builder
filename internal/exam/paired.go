package exam

// Block dispatcher for paired evaluations (E2 items 3-4). One mutex guards
// all capacity, pool, pause and protocol state so a whole block is reserved
// in a single atomic step: no worker ever holds one slot while waiting for
// its sibling's. Time comes from an injected clock so tests never sleep.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

// ErrDispatchBusy is the transient refusal: capacity, the pool, or the round
// barrier is not free yet. Acquire waits it out; TryAcquire reports it.
var ErrDispatchBusy = errors.New("block not dispatchable yet")

type Lease struct {
	Block      Block     `json:"block"`
	AcquiredAt time.Time `json:"acquired_at"`
}

// StartRecord compares planned and actual launch order on one host clock.
type StartRecord struct {
	BlockID      string               `json:"block_id"`
	Pool         string               `json:"pool"`
	PlannedOrder []string             `json:"planned_order"`
	ActualOrder  []string             `json:"actual_order"`
	StartedAt    map[string]time.Time `json:"started_at"`
	AllStarted   bool                 `json:"all_started"`
	SkewMS       int64                `json:"skew_ms"`
	Reversed     bool                 `json:"start_order_reversed"`
}

type SkewAck struct {
	BlockID  string    `json:"block_id"`
	Operator string    `json:"operator"`
	At       time.Time `json:"at"`
}

// Alert kinds: soft_skew, hard_skew, unstarted_sibling, breach_budget,
// confirmation_timeout (missing start evidence) and skew_retracted.
type Alert struct {
	Kind    string    `json:"kind"`
	BlockID string    `json:"block_id"`
	Pool    string    `json:"pool"`
	SkewMS  int64     `json:"skew_ms"`
	At      time.Time `json:"at"`
	Detail  string    `json:"detail"`
}

type DispatchStatus struct {
	Capacity       int                    `json:"capacity"`
	Available      int                    `json:"available"`
	InFlight       int                    `json:"in_flight"`
	Completed      int                    `json:"completed"`
	Paused         bool                   `json:"paused"`
	PendingAcks    []string               `json:"pending_acks"`
	ProtocolFailed bool                   `json:"protocol_failed"`
	FailReasons    []string               `json:"fail_reasons"`
	PoolBreaches   map[string]int         `json:"pool_breaches"`
	Acks           []SkewAck              `json:"acks"`
	Alerts         []Alert                `json:"alerts"`
	Starts         map[string]StartRecord `json:"starts"`
}

type blockState struct {
	block        Block
	acquired     bool
	completed    bool
	starts       map[string]time.Time
	order        []string
	breached     bool
	provisional  bool // breach came from the unstarted_sibling watchdog before all start facts arrived
	hard         bool
	startsClosed bool
}

func (s *blockState) inFlight() bool { return s.acquired && !s.completed }

type Dispatcher struct {
	mu                   sync.Mutex
	proto                Protocol
	now                  func() time.Time
	states               map[string]*blockState
	poolOrder            map[string][]*blockState
	capacity             int
	available            int
	poolBusy             map[string]string
	remaining            map[int]int
	pending              map[string]bool
	confirmationTimeouts map[string]string
	failed               bool
	reasons              []string
	breaches             map[string]int
	acks                 []SkewAck
	alerts               []Alert
	inflight             int
	completed            int
	changed              chan struct{}
}

// BlockDispatcher is an alias kept for callers that name the block policy.
type BlockDispatcher = Dispatcher

// NewDispatcher validates the schedule and prepares dispatch state. A nil
// clock means time.Now.
func NewDispatcher(spec Spec, blocks []Block, clock func() time.Time) (*Dispatcher, error) {
	if err := ValidateSchedule(spec, blocks); err != nil {
		return nil, err
	}
	if clock == nil {
		clock = time.Now
	}
	d := &Dispatcher{
		proto: spec.Protocol, now: clock,
		states: map[string]*blockState{}, poolOrder: map[string][]*blockState{},
		capacity: spec.Protocol.ParallelRuns, available: spec.Protocol.ParallelRuns,
		poolBusy: map[string]string{}, remaining: map[int]int{}, pending: map[string]bool{},
		breaches: map[string]int{}, changed: make(chan struct{}),
		confirmationTimeouts: map[string]string{},
	}
	for _, b := range blocks {
		b.OrderedArms = slices.Clone(b.OrderedArms)
		st := &blockState{block: b, starts: map[string]time.Time{}}
		d.states[b.ID] = st
		d.poolOrder[b.Pool] = append(d.poolOrder[b.Pool], st)
		d.remaining[b.Repeat]++
	}
	for _, order := range d.poolOrder {
		slices.SortFunc(order, func(a, b *blockState) int { return a.block.Position - b.block.Position })
	}
	return d, nil
}

func (d *Dispatcher) broadcastLocked() {
	close(d.changed)
	d.changed = make(chan struct{})
}

// Restore marks blocks whose results were already persisted before a
// restart. The schedule itself is never resampled.
func (d *Dispatcher) Restore(completed []string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, id := range completed {
		st, ok := d.states[id]
		if !ok || st.acquired || st.completed {
			return fmt.Errorf("%w: cannot restore block %q", ErrScheduleInvalid, id)
		}
	}
	for _, id := range completed {
		st := d.states[id]
		st.completed = true
		d.remaining[st.block.Repeat]--
		d.completed++
	}
	d.broadcastLocked()
	return nil
}

func (d *Dispatcher) nextLocked(pool string) *blockState {
	for _, st := range d.poolOrder[pool] {
		if !st.acquired && !st.completed {
			return st
		}
	}
	return nil
}

// NextBlock returns the next undispatched block of a pool in planned order.
func (d *Dispatcher) NextBlock(pool string) (Block, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	st := d.nextLocked(pool)
	if st == nil {
		return Block{}, false
	}
	b := st.block
	b.OrderedArms = slices.Clone(b.OrderedArms)
	return b, true
}

func (d *Dispatcher) width(b Block) int {
	if d.proto.paired() {
		return len(b.OrderedArms)
	}
	return 1
}

func (d *Dispatcher) roundEligibleLocked(repeat int) bool {
	if !d.proto.RoundBarrier {
		return true
	}
	for r, n := range d.remaining {
		if r < repeat && n > 0 {
			return false
		}
	}
	return true
}

func (d *Dispatcher) tryLocked(id string) (Lease, error) {
	st, ok := d.states[id]
	switch {
	case !ok:
		return Lease{}, fmt.Errorf("%w: unknown block %q", ErrScheduleInvalid, id)
	case st.acquired || st.completed:
		return Lease{}, fmt.Errorf("%w: block %q already dispatched", ErrScheduleInvalid, id)
	case d.nextLocked(st.block.Pool) != st:
		return Lease{}, fmt.Errorf("%w: block %q is out of planned order in pool %q", ErrScheduleInvalid, id, st.block.Pool)
	case d.failed:
		return Lease{}, fmt.Errorf("%w: %v", ErrProtocolFailed, d.reasons)
	case len(d.confirmationTimeouts) > 0:
		return Lease{}, fmt.Errorf("%w: awaiting start confirmation for %v", ErrProtocolFailed, sortedKeys(d.confirmationTimeouts))
	case len(d.pending) > 0:
		return Lease{}, fmt.Errorf("%w: awaiting acknowledgement of %v", ErrInfraPaused, sortedKeys(d.pending))
	}
	w := d.width(st.block)
	switch {
	case w > d.capacity:
		return Lease{}, fmt.Errorf("%w: block %q needs %d, capacity %d", ErrInsufficientCapacity, id, w, d.capacity)
	case d.proto.paired() && d.poolBusy[st.block.Pool] != "":
		return Lease{}, fmt.Errorf("%w: pool %q is running %q", ErrDispatchBusy, st.block.Pool, d.poolBusy[st.block.Pool])
	case d.available < w:
		return Lease{}, fmt.Errorf("%w: need %d slots, %d available", ErrDispatchBusy, w, d.available)
	case !d.roundEligibleLocked(st.block.Repeat):
		return Lease{}, fmt.Errorf("%w: round barrier before repeat %d", ErrDispatchBusy, st.block.Repeat)
	}
	d.available -= w
	if d.proto.paired() {
		d.poolBusy[st.block.Pool] = id
	}
	st.acquired = true
	d.inflight++
	b := st.block
	b.OrderedArms = slices.Clone(b.OrderedArms)
	return Lease{Block: b, AcquiredAt: d.now()}, nil
}

// TryAcquire reserves the whole block or nothing, without waiting.
func (d *Dispatcher) TryAcquire(id string) (Lease, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.tryLocked(id)
}

// Acquire waits until the whole block can be reserved at once. It waits
// through transient busy states and soft pauses, fails fast on a protocol
// failure or schedule error, and holds nothing if ctx is cancelled.
func (d *Dispatcher) Acquire(ctx context.Context, id string) (Lease, error) {
	for {
		if err := ctx.Err(); err != nil {
			return Lease{}, err
		}
		d.mu.Lock()
		lease, err := d.tryLocked(id)
		wait := d.changed
		d.mu.Unlock()
		if err == nil || !(errors.Is(err, ErrDispatchBusy) || errors.Is(err, ErrInfraPaused)) {
			return lease, err
		}
		select {
		case <-ctx.Done():
			return Lease{}, ctx.Err()
		case <-wait:
		}
	}
}

// MarkStarted records an arm's launch at the current dispatcher clock. It is
// a thin wrapper over MarkStartedAt for callers without a start fact.
func (d *Dispatcher) MarkStarted(id, arm string) error {
	return d.MarkStartedAt(id, arm, d.now())
}

// MarkStartedAt records an arm's actual launch instant, as measured when the
// child process started rather than when the start was observed. The actual
// order is sorted by (startedAt, planned index), so confirmations that arrive
// out of order cannot invert it. When the last arm starts, the block's start
// skew is assessed from the recorded instants.
func (d *Dispatcher) MarkStartedAt(id, arm string, startedAt time.Time) error {
	if startedAt.IsZero() {
		return fmt.Errorf("%w: arm %q of block %q has no start time", ErrScheduleInvalid, arm, id)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.states[id]
	if !ok || !st.inFlight() || st.startsClosed {
		return fmt.Errorf("%w: block %q is not in flight", ErrScheduleInvalid, id)
	}
	if !slices.Contains(st.block.OrderedArms, arm) {
		return fmt.Errorf("%w: arm %q is not in block %q", ErrScheduleInvalid, arm, id)
	}
	if _, dup := st.starts[arm]; dup {
		return fmt.Errorf("%w: arm %q of block %q already started", ErrScheduleInvalid, arm, id)
	}
	st.starts[arm] = startedAt
	st.order = append(st.order, arm)
	planned := func(a string) int { return slices.Index(st.block.OrderedArms, a) }
	slices.SortStableFunc(st.order, func(a, b string) int {
		if c := st.starts[a].Compare(st.starts[b]); c != 0 {
			return c
		}
		return planned(a) - planned(b)
	})
	if d.proto.paired() && len(st.starts) == len(st.block.OrderedArms) {
		realSkew := spread(st.starts)
		if _, expired := d.confirmationTimeouts[id]; expired {
			delete(d.confirmationTimeouts, id)
			if realSkew > time.Duration(d.proto.MaxStartSkewMS)*time.Millisecond && realSkew <= time.Duration(d.proto.StopSkewMS)*time.Millisecond {
				d.alerts = append(d.alerts, Alert{Kind: "skew_retracted", BlockID: id, Pool: st.block.Pool, SkewMS: realSkew.Milliseconds(), At: d.now(), Detail: "confirmation timeout cleared; confirmed soft breach remains"})
			}
		}
		// An unstarted_sibling breach is provisional: it was judged from the
		// observation clock while a sibling's confirmation was still in
		// flight. Once every real start fact has arrived, a genuine start
		// spread within max_start_skew_ms disproves it and it is retracted.
		if st.provisional && realSkew <= time.Duration(d.proto.MaxStartSkewMS)*time.Millisecond {
			d.retractProvisionalBreachLocked(st, realSkew)
		}
		d.assessLocked(st, realSkew, "soft_skew")
	}
	return nil
}

func (d *Dispatcher) retractProvisionalBreachLocked(st *blockState, realSkew time.Duration) {
	b := st.block
	st.breached = false
	st.provisional = false
	if d.breaches[b.Pool] <= 1 {
		delete(d.breaches, b.Pool)
	} else {
		d.breaches[b.Pool]--
	}
	delete(d.pending, b.ID)
	d.alerts = append(d.alerts, Alert{Kind: "skew_retracted", BlockID: b.ID, Pool: b.Pool, SkewMS: realSkew.Milliseconds(), At: d.now(),
		Detail: fmt.Sprintf("provisional unstarted_sibling breach retracted: real start skew %dms within max_start_skew_ms %d", realSkew.Milliseconds(), d.proto.MaxStartSkewMS)})
}

func spread(starts map[string]time.Time) time.Duration {
	var lo, hi time.Time
	for _, t := range starts {
		if lo.IsZero() || t.Before(lo) {
			lo = t
		}
		if hi.IsZero() || t.After(hi) {
			hi = t
		}
	}
	return hi.Sub(lo)
}

func firstStart(starts map[string]time.Time) time.Time {
	var lo time.Time
	for _, t := range starts {
		if lo.IsZero() || t.Before(lo) {
			lo = t
		}
	}
	return lo
}

// assessLocked applies the soft and hard thresholds; equality is no breach.
// Each block counts at most one soft breach however it is detected.
func (d *Dispatcher) assessLocked(st *blockState, skew time.Duration, kind string) {
	b := st.block
	ms := skew.Milliseconds()
	now := d.now()
	if skew > time.Duration(d.proto.StopSkewMS)*time.Millisecond && kind == "unstarted_sibling" {
		// Stop immediately, but don't turn an observation delay into a
		// permanent failure until all start facts arrive or the block closes.
		if _, seen := d.confirmationTimeouts[b.ID]; !seen {
			reason := fmt.Sprintf("block %s still missing start confirmation after %dms", b.ID, ms)
			d.confirmationTimeouts[b.ID] = reason
			d.alerts = append(d.alerts, Alert{Kind: "confirmation_timeout", BlockID: b.ID, Pool: b.Pool, SkewMS: ms, At: now, Detail: reason})
		}
	} else if skew > time.Duration(d.proto.StopSkewMS)*time.Millisecond && !st.hard {
		st.hard = true
		d.alerts = append(d.alerts, Alert{Kind: "hard_skew", BlockID: b.ID, Pool: b.Pool, SkewMS: ms, At: now,
			Detail: fmt.Sprintf("%s: skew %dms exceeds stop_skew_ms %d", kind, ms, d.proto.StopSkewMS)})
		d.failLocked(fmt.Sprintf("block %s start skew %dms exceeds stop_skew_ms %d", b.ID, ms, d.proto.StopSkewMS))
	}
	if skew > time.Duration(d.proto.MaxStartSkewMS)*time.Millisecond {
		if !st.breached {
			st.breached = true
			st.provisional = kind == "unstarted_sibling"
			d.breaches[b.Pool]++
			d.pending[b.ID] = true
			d.alerts = append(d.alerts, Alert{Kind: kind, BlockID: b.ID, Pool: b.Pool, SkewMS: ms, At: now,
				Detail: fmt.Sprintf("skew %dms exceeds max_start_skew_ms %d; new dispatch paused", ms, d.proto.MaxStartSkewMS)})
			if !st.provisional {
				d.checkBreachBudgetLocked(b, ms, now)
			}
		} else if st.provisional && kind != "unstarted_sibling" {
			// Real start facts confirmed the breach; apply the pool budget now.
			st.provisional = false
			d.checkBreachBudgetLocked(b, ms, now)
		}
	}
	d.broadcastLocked()
}

func (d *Dispatcher) checkBreachBudgetLocked(b Block, ms int64, now time.Time) {
	if d.breaches[b.Pool] > d.proto.MaxSkewBreachesPerPool {
		d.alerts = append(d.alerts, Alert{Kind: "breach_budget", BlockID: b.ID, Pool: b.Pool, SkewMS: ms, At: now,
			Detail: fmt.Sprintf("pool breaches %d exceed %d", d.breaches[b.Pool], d.proto.MaxSkewBreachesPerPool)})
		d.failLocked(fmt.Sprintf("pool %s skew breaches %d exceed max_skew_breaches_per_pool %d",
			b.Pool, d.breaches[b.Pool], d.proto.MaxSkewBreachesPerPool))
	}
}

func (d *Dispatcher) failLocked(reason string) {
	d.failed = true
	d.reasons = append(d.reasons, reason)
}

// CheckWatchdog flags in-flight blocks whose first arm started but a sibling
// has not, as soon as the elapsed time crosses a threshold, without waiting
// for the block or round to finish.
func (d *Dispatcher) CheckWatchdog() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.proto.paired() {
		return
	}
	now := d.now()
	for _, id := range sortedKeys(d.states) {
		st := d.states[id]
		if st.inFlight() && !st.startsClosed && len(st.starts) > 0 && len(st.starts) < len(st.block.OrderedArms) {
			d.assessLocked(st, now.Sub(firstStart(st.starts)), "unstarted_sibling")
		}
	}
}

// RunWatchdog calls CheckWatchdog on every tick until ctx ends or ticks
// closes. Production passes a time.Ticker channel; tests pass their own.
func (d *Dispatcher) RunWatchdog(ctx context.Context, ticks <-chan time.Time) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ticks:
			if !ok {
				return
			}
			d.CheckWatchdog()
		}
	}
}

// AckSkew records an operator's acknowledgement of a soft breach. When no
// unacknowledged breach remains, new dispatch resumes. It never touches
// started slots and can never clear a protocol failure.
func (d *Dispatcher) AckSkew(id, operator string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case operator == "":
		return errors.New("skew acknowledgement requires an operator")
	case d.failed:
		return fmt.Errorf("%w: hard stop cannot be acknowledged: %v", ErrProtocolFailed, d.reasons)
	case len(d.confirmationTimeouts) > 0:
		return fmt.Errorf("%w: unresolved start confirmation for %v", ErrProtocolFailed, sortedKeys(d.confirmationTimeouts))
	case !d.pending[id]:
		return fmt.Errorf("no unacknowledged skew breach for block %q", id)
	}
	delete(d.pending, id)
	d.acks = append(d.acks, SkewAck{BlockID: id, Operator: operator, At: d.now()})
	d.broadcastLocked()
	return nil
}

// CloseStarts finalizes an incomplete launch without releasing its round barrier.
func (d *Dispatcher) CloseStarts(id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if st := d.states[id]; st != nil && st.inFlight() {
		d.closeStartsLocked(st)
	}
}

func (d *Dispatcher) closeStartsLocked(st *blockState) {
	if st.startsClosed {
		return
	}
	st.startsClosed = true
	if !d.proto.paired() || len(st.starts) == 0 || len(st.starts) == len(st.block.OrderedArms) {
		return
	}
	b := st.block
	now := d.now()
	elapsed := now.Sub(firstStart(st.starts))
	d.assessLocked(st, elapsed, "unstarted_sibling")
	if reason, expired := d.confirmationTimeouts[b.ID]; expired {
		delete(d.confirmationTimeouts, b.ID)
		d.failLocked(reason)
	}
	if st.provisional {
		st.provisional = false
		d.checkBreachBudgetLocked(b, elapsed.Milliseconds(), now)
	}
}

// CompleteBlock releases the block's slots and its pool. Call it only after
// submissions, grades, receipts and ids are persisted.
func (d *Dispatcher) CompleteBlock(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.states[id]
	if !ok || !st.inFlight() {
		return fmt.Errorf("%w: block %q is not in flight", ErrScheduleInvalid, id)
	}
	d.closeStartsLocked(st)
	st.completed = true
	d.available += d.width(st.block)
	if d.poolBusy[st.block.Pool] == id {
		delete(d.poolBusy, st.block.Pool)
	}
	d.remaining[st.block.Repeat]--
	d.inflight--
	d.completed++
	d.broadcastLocked()
	return nil
}

// Status returns a snapshot safe to retain and serialize.
func (d *Dispatcher) Status() DispatchStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := DispatchStatus{
		Capacity: d.capacity, Available: d.available, InFlight: d.inflight, Completed: d.completed,
		Paused: len(d.pending) > 0, PendingAcks: sortedKeys(d.pending),
		ProtocolFailed: d.failed, FailReasons: slices.Clone(d.reasons),
		PoolBreaches: map[string]int{}, Acks: slices.Clone(d.acks), Alerts: slices.Clone(d.alerts),
		Starts: map[string]StartRecord{},
	}
	for _, id := range sortedKeys(d.confirmationTimeouts) {
		s.ProtocolFailed = true
		s.FailReasons = append(s.FailReasons, d.confirmationTimeouts[id])
	}
	for pool, n := range d.breaches {
		s.PoolBreaches[pool] = n
	}
	for id, st := range d.states {
		if len(st.starts) == 0 {
			continue
		}
		rec := StartRecord{
			BlockID: id, Pool: st.block.Pool, PlannedOrder: slices.Clone(st.block.OrderedArms),
			ActualOrder: slices.Clone(st.order), StartedAt: map[string]time.Time{},
			AllStarted: len(st.starts) == len(st.block.OrderedArms),
			Reversed:   st.order[0] != st.block.OrderedArms[0],
		}
		for arm, t := range st.starts {
			rec.StartedAt[arm] = t
		}
		if rec.AllStarted {
			rec.SkewMS = spread(st.starts).Milliseconds()
		}
		s.Starts[id] = rec
	}
	return s
}

// RunStatus projects the dispatcher outcome for SummarizeRun.
func (s DispatchStatus) RunStatus() RunStatus {
	return RunStatus{ProtocolFailed: s.ProtocolFailed, Reasons: slices.Clone(s.FailReasons)}
}
