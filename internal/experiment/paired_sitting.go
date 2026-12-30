package experiment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/exam"
	"harness-builder/internal/executor"
	"harness-builder/internal/gateway"
	"harness-builder/internal/identity"
)

// PairedArmSpec describes one frozen arm in a paired or independent benchmark
// evaluation. Each arm carries its own product and harness snapshot so
// concurrent arms never mutate Plan.Project.Agent.
type PairedArmSpec struct {
	ID          string `json:"id"`
	Product     string `json:"product"`
	Version     string `json:"version"`
	HarnessDir  string `json:"-"`
	HarnessHash string `json:"harness_hash"`
	PairID      string `json:"pair_id,omitempty"`
	NoModel     bool   `json:"no_model,omitempty"`
	FrozenRoot  string `json:"-"`
}

// PairedSittingConfig configures PairedSitting for both `hb-host compare` and
// Wave 3's `study exam` / `exam-server` paired sittings.
type PairedSittingConfig struct {
	Runtime          *Runtime
	Area             string
	Pool             string
	RowKind          string // "compare_run" (default) or "exam_run"
	ExamID           string // populated when RowKind == "exam_run"
	Spec             exam.Spec
	Blocks           []exam.Block
	Arms             map[string]PairedArmSpec
	Clock            func() time.Time
	WatchdogInterval time.Duration
	WatchdogTicks    <-chan time.Time
	Emit             func(SlotResult) error
	Since            int
	VerifierRunner   benchmark.Runner

	// Pinned execution parameters for hermetic frozen compare resumes.
	PinnedRunSeconds   float64
	PinnedScoreSeconds float64
	PinnedRunBudget    map[string]int64
	PinnedSolverSpecs  map[string]*benchmarkSolverSpec

	// Deterministic test hooks for C1 fault injection and skew simulation.
	BoundaryHook     func(boundary, blockID, arm string) error
	InjectStartError func(blockID, arm string) error
	BeforeAgentStart func(blockID, arm string)
}

// PairedRunOutcome is the verified summary of a completed PairedSitting run.
type PairedRunOutcome struct {
	Report   exam.Report         `json:"report"`
	Dispatch exam.DispatchStatus `json:"dispatch"`
	Results  []SlotResult        `json:"-"`
}

type switchableClock struct {
	mu       sync.Mutex
	override *time.Time
	live     func() time.Time
}

func (c *switchableClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.override != nil {
		return *c.override
	}
	return c.live()
}

func (c *switchableClock) SetOverride(t time.Time) {
	c.mu.Lock()
	cp := t
	c.override = &cp
	c.mu.Unlock()
}

func (c *switchableClock) ClearOverride() {
	c.mu.Lock()
	c.override = nil
	c.mu.Unlock()
}

type incompleteArmInfo struct {
	execStatus string
	reason     string
	runUID     string
	startedAt  time.Time
	startOrder int
}

// PairedSitting executes and recovers a deterministic block schedule under the
// C1 persistence contract using a single-writer ledger and exam.Dispatcher.
type PairedSitting struct {
	cfg        PairedSittingConfig
	clock      *switchableClock
	dispatcher *exam.Dispatcher
	blocksByID map[string]exam.Block
	solverMap  map[string]*benchmarkSolverSpec

	ledgerMu         sync.Mutex
	results          []SlotResult
	recovered        bool
	incompleteBlocks map[string]string
	incompleteArms   map[string]incompleteArmInfo
	emittedAlerts    int

	waitMu       sync.Mutex
	waitCh       chan struct{}
	activePools  int
	waitingPools int
	poolAborted  bool
}

// NewPairedSitting validates the schedule and arm specifications and builds a
// PairedSitting ready for Recover and Run.
func NewPairedSitting(cfg PairedSittingConfig) (*PairedSitting, error) {
	if cfg.Runtime == nil || cfg.Runtime.Plan == nil || !cfg.Runtime.Plan.IsBenchmark() {
		return nil, errors.New("PairedSitting requires an active benchmark Runtime")
	}
	if cfg.Area == "" {
		cfg.Area = "compare"
	}
	if cfg.Pool == "" {
		cfg.Pool = "compare"
	}
	if cfg.RowKind == "" {
		cfg.RowKind = "compare_run"
	}
	if cfg.RowKind != "compare_run" && cfg.RowKind != "exam_run" {
		return nil, fmt.Errorf("unsupported paired row kind %q", cfg.RowKind)
	}
	liveClock := cfg.Clock
	if liveClock == nil {
		liveClock = time.Now
	}
	swClock := &switchableClock{live: liveClock}
	disp, err := exam.NewDispatcher(cfg.Spec, cfg.Blocks, swClock.Now)
	if err != nil {
		return nil, wrapScheduleError(err)
	}
	blocksByID := make(map[string]exam.Block, len(cfg.Blocks))
	for _, b := range cfg.Blocks {
		blocksByID[b.ID] = b
	}
	solverMap := make(map[string]*benchmarkSolverSpec, len(cfg.Arms))
	for id, arm := range cfg.Arms {
		if arm.ID == "" {
			arm.ID = id
		}
		if arm.HarnessDir == "" || len(arm.HarnessHash) != 64 {
			return nil, fmt.Errorf("COMPARISON_INVALID: arm %q requires a verified harness directory and hash", id)
		}
		var spec *benchmarkSolverSpec
		if pinned := cfg.PinnedSolverSpecs[id]; pinned != nil {
			cp := *pinned
			cp.Settings = maps.Clone(pinned.Settings)
			cp.Entrypoint = slices.Clone(pinned.Entrypoint)
			cp.FileCommand = slices.Clone(pinned.FileCommand)
			cp.ProgramArgs = slices.Clone(pinned.ProgramArgs)
			cp.ProgramEnv = maps.Clone(pinned.ProgramEnv)
			var pErr error
			spec, pErr = cfg.Runtime.populateSolverRuntime(&cp, arm.FrozenRoot)
			if pErr != nil {
				return nil, pErr
			}
		} else {
			var rErr error
			spec, rErr = cfg.Runtime.resolveBenchmarkSolverSpec(arm.Product, arm.FrozenRoot)
			if rErr != nil {
				return nil, rErr
			}
		}
		solverMap[id] = spec
	}
	for _, b := range cfg.Blocks {
		for _, armID := range b.OrderedArms {
			if _, ok := cfg.Arms[armID]; !ok {
				return nil, fmt.Errorf("COMPARISON_INVALID: block %q references undeclared arm %q", b.ID, armID)
			}
		}
	}
	return &PairedSitting{
		cfg:              cfg,
		clock:            swClock,
		dispatcher:       disp,
		blocksByID:       blocksByID,
		solverMap:        solverMap,
		incompleteBlocks: map[string]string{},
		incompleteArms:   map[string]incompleteArmInfo{},
		waitCh:           make(chan struct{}),
	}, nil
}

func wrapScheduleError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, exam.ErrInsufficientCapacity):
		return fmt.Errorf("INSUFFICIENT_CAPACITY: %w", err)
	case errors.Is(err, exam.ErrInfraPaused):
		return fmt.Errorf("INFRA_PAUSED: %w", err)
	case errors.Is(err, exam.ErrProtocolFailed):
		return fmt.Errorf("PROTOCOL_FAILED: %w", err)
	default:
		return err
	}
}

func (ps *PairedSitting) notifyChanged() {
	ps.waitMu.Lock()
	close(ps.waitCh)
	ps.waitCh = make(chan struct{})
	ps.waitMu.Unlock()
}

func (ps *PairedSitting) changedChan() <-chan struct{} {
	ps.waitMu.Lock()
	ch := ps.waitCh
	ps.waitMu.Unlock()
	return ch
}

func (ps *PairedSitting) appendEvents(batch ...event) error {
	ps.ledgerMu.Lock()
	defer ps.ledgerMu.Unlock()
	return ps.cfg.Runtime.append(batch...)
}

func (ps *PairedSitting) fireBoundary(boundary, blockID, arm string) error {
	if ps.cfg.BoundaryHook != nil {
		return ps.cfg.BoundaryHook(boundary, blockID, arm)
	}
	return nil
}

// CheckWatchdog triggers an immediate start-skew watchdog check across in-flight
// blocks whose first arm started while a sibling has not yet started.
func (ps *PairedSitting) CheckWatchdog() {
	ps.ledgerMu.Lock()
	ps.dispatcher.CheckWatchdog()
	ps.persistNewAlertsLocked()
	ps.ledgerMu.Unlock()
	ps.notifyChanged()
}

func (ps *PairedSitting) persistNewAlerts() {
	ps.ledgerMu.Lock()
	ps.persistNewAlertsLocked()
	ps.ledgerMu.Unlock()
}

func (ps *PairedSitting) persistNewAlertsLocked() {
	st := ps.dispatcher.Status()
	for ps.emittedAlerts < len(st.Alerts) {
		al := st.Alerts[ps.emittedAlerts]
		ps.emittedAlerts++
		ledgerKind := "skew_breach"
		if al.Kind == "skew_retracted" {
			ledgerKind = "skew_retracted"
		}
		_ = ps.cfg.Runtime.append(event{ledgerKind, Object{
			"evaluation_id": ps.cfg.Spec.EvaluationID,
			"kind":          al.Kind,
			"block_id":      al.BlockID,
			"pool":          al.Pool,
			"skew_ms":       al.SkewMS,
			"at":            al.At.UTC().Format(time.RFC3339Nano),
			"detail":        al.Detail,
		}})
	}
}

// AckSkew records an operator acknowledgment of a soft start-skew breach,
// retaining the original breach record and clearing only soft pause state.
// Hard protocol failures can never be acknowledged.
func (ps *PairedSitting) AckSkew(blockID, operator string) error {
	if operator == "" {
		operator = "operator"
	}
	ps.ledgerMu.Lock()
	now := ps.clock.Now()
	if err := ps.dispatcher.AckSkew(blockID, operator); err != nil {
		ps.ledgerMu.Unlock()
		return wrapScheduleError(err)
	}
	err := ps.cfg.Runtime.append(event{"skew_acknowledged", Object{
		"evaluation_id": ps.cfg.Spec.EvaluationID,
		"block_id":      blockID,
		"operator":      operator,
		"at":            now.UTC().Format(time.RFC3339Nano),
	}})
	ps.ledgerMu.Unlock()
	ps.notifyChanged()
	return err
}

// Run executes all remaining eligible blocks in planned pool order after
// ensuring C1 crash recovery has completed.
func (ps *PairedSitting) Run(ctx context.Context) (*PairedRunOutcome, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !ps.recovered {
		if _, err := ps.Recover(ctx); err != nil {
			return nil, err
		}
	}
	if ps.cfg.Emit != nil {
		ps.ledgerMu.Lock()
		replay := slices.Clone(ps.results[min(ps.cfg.Since, len(ps.results)):])
		ps.ledgerMu.Unlock()
		for _, sr := range replay {
			if err := ps.cfg.Emit(sr); err != nil {
				return nil, err
			}
		}
	}

	st := ps.dispatcher.Status()
	if st.ProtocolFailed {
		return nil, fmt.Errorf("PROTOCOL_FAILED: evaluation protocol failed: %s", strings.Join(st.FailReasons, "; "))
	}
	if st.Paused {
		return nil, fmt.Errorf("INFRA_PAUSED: dispatch paused awaiting --ack-skew for %s", strings.Join(st.PendingAcks, ", "))
	}

	poolsMap := map[string]bool{}
	for _, b := range ps.cfg.Blocks {
		poolsMap[b.Pool] = true
	}
	pools := make([]string, 0, len(poolsMap))
	for p := range poolsMap {
		pools = append(pools, p)
	}
	slices.Sort(pools)

	wdCtx, wdCancel := context.WithCancel(ctx)
	var wdWG sync.WaitGroup
	ticks := ps.cfg.WatchdogTicks
	var ticker *time.Ticker
	if ticks == nil {
		iv := ps.cfg.WatchdogInterval
		if iv <= 0 {
			iv = 50 * time.Millisecond
		}
		ticker = time.NewTicker(iv)
		ticks = ticker.C
	}
	wdWG.Add(1)
	go func() {
		defer wdWG.Done()
		for {
			select {
			case <-wdCtx.Done():
				return
			case _, ok := <-ticks:
				if !ok {
					return
				}
				ps.CheckWatchdog()
			}
		}
	}()

	ps.waitMu.Lock()
	ps.activePools = len(pools)
	ps.waitingPools = 0
	ps.poolAborted = false
	ps.waitMu.Unlock()

	var poolWG sync.WaitGroup
	var errMu sync.Mutex
	var firstErr error
	recordErr := func(err error) {
		if err == nil {
			return
		}
		errMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		errMu.Unlock()
		ps.waitMu.Lock()
		ps.poolAborted = true
		ps.waitMu.Unlock()
		ps.notifyChanged()
	}

	for _, pool := range pools {
		poolWG.Add(1)
		go func(poolName string) {
			defer func() {
				ps.waitMu.Lock()
				ps.activePools--
				close(ps.waitCh)
				ps.waitCh = make(chan struct{})
				ps.waitMu.Unlock()
				poolWG.Done()
			}()
			if err := ps.runPool(ctx, poolName); err != nil {
				recordErr(err)
			}
		}(pool)
	}
	poolWG.Wait()
	wdCancel()
	if ticker != nil {
		ticker.Stop()
	}
	wdWG.Wait()

	return ps.finalizeOutcome(firstErr)
}

func (ps *PairedSitting) hasIncompleteBlocks() bool {
	ps.ledgerMu.Lock()
	n := len(ps.incompleteBlocks)
	ps.ledgerMu.Unlock()
	return n > 0
}

func (ps *PairedSitting) isBlockIncomplete(blockID string) bool {
	ps.ledgerMu.Lock()
	_, ok := ps.incompleteBlocks[blockID]
	ps.ledgerMu.Unlock()
	return ok
}

func (ps *PairedSitting) markBlockIncomplete(blockID, reason string) {
	ps.ledgerMu.Lock()
	if ps.incompleteBlocks[blockID] == "" {
		ps.dispatcher.CloseStarts(blockID)
		ps.incompleteBlocks[blockID] = reason
	}
	ps.ledgerMu.Unlock()
	ps.notifyChanged()
}

func (ps *PairedSitting) recordIncompleteArm(blockID, armID string, info incompleteArmInfo) {
	ps.ledgerMu.Lock()
	ps.incompleteArms[blockID+"\x00"+armID] = info
	ps.ledgerMu.Unlock()
}

func (ps *PairedSitting) isPoolAborted() bool {
	ps.waitMu.Lock()
	aborted := ps.poolAborted
	ps.waitMu.Unlock()
	return aborted
}

func (ps *PairedSitting) endBusyWait() {
	ps.waitMu.Lock()
	ps.waitingPools--
	ps.waitMu.Unlock()
}

func (ps *PairedSitting) tryAcquireAndReserve(blockID string) (exam.Lease, error, error) {
	ps.ledgerMu.Lock()
	lease, acqErr := ps.dispatcher.TryAcquire(blockID)
	var reserveErr error
	if acqErr == nil {
		b := lease.Block
		reserveErr = ps.cfg.Runtime.append(event{"block_reserved", Object{
			"evaluation_id": ps.cfg.Spec.EvaluationID,
			"block_id":      b.ID,
			"pool":          b.Pool,
			"comparison":    b.Comparison,
			"task":          b.Task,
			"repeat":        b.Repeat,
			"position":      b.Position,
			"ordered_arms":  b.OrderedArms,
			"acquired_at":   lease.AcquiredAt.UTC().Format(time.RFC3339Nano),
		}})
		if reserveErr != nil {
			_ = ps.dispatcher.CompleteBlock(b.ID)
		}
	}
	ps.ledgerMu.Unlock()
	if reserveErr != nil {
		ps.notifyChanged()
	}
	return lease, acqErr, reserveErr
}

func (ps *PairedSitting) runPool(ctx context.Context, poolName string) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if ps.isPoolAborted() || ps.hasIncompleteBlocks() {
			return nil
		}
		next, ok := ps.dispatcher.NextBlock(poolName)
		if !ok || ps.isBlockIncomplete(next.ID) {
			return nil
		}
		if over := ps.cfg.Runtime.proxy.Exceeded(ps.cfg.Pool); len(over) > 0 {
			return fmt.Errorf("BUDGET_EXHAUSTED: budget of pool %q reached: %s", ps.cfg.Pool, strings.Join(over, "; "))
		}
		lease, err, reserveErr := ps.tryAcquireAndReserve(next.ID)
		if reserveErr != nil {
			return reserveErr
		}
		if err == nil {
			if bErr := ps.executeBlock(ctx, lease); bErr != nil {
				return bErr
			}
			continue
		}
		if errors.Is(err, exam.ErrInfraPaused) || errors.Is(err, exam.ErrProtocolFailed) {
			return nil
		}
		if errors.Is(err, exam.ErrDispatchBusy) {
			ps.waitMu.Lock()
			aborted := ps.poolAborted
			ps.waitingPools++
			allWaiting := ps.waitingPools >= ps.activePools
			waitCh := ps.waitCh
			ps.waitMu.Unlock()

			if aborted || ps.hasIncompleteBlocks() {
				ps.endBusyWait()
				return nil
			}
			if allWaiting && ps.dispatcher.Status().InFlight == 0 {
				ps.endBusyWait()
				retryLease, retryErr, retryResErr := ps.tryAcquireAndReserve(next.ID)
				if retryResErr != nil {
					return retryResErr
				}
				if retryErr == nil {
					if bErr := ps.executeBlock(ctx, retryLease); bErr != nil {
						return bErr
					}
					continue
				}
				return nil
			}
			select {
			case <-ctx.Done():
				ps.endBusyWait()
				return ctx.Err()
			case <-waitCh:
			case <-time.After(15 * time.Millisecond):
			}
			ps.endBusyWait()
			continue
		}
		return wrapScheduleError(err)
	}
}

type preparedPairedArm struct {
	arm         PairedArmSpec
	solver      *benchmarkSolverSpec
	runDir      string
	runID       string
	runUID      string
	runSeconds  float64
	baseRecord  Object
	key         string
	lease       *gateway.Lease
	closeLease  func()
	instrFile   *os.File
	outFile     *os.File
	errFile     *os.File
	scratchDir  string
	workDir     string
	binDir      string
	markerHost  string
	backendName string
	isDocker    bool
	spec        executor.Spec
	prep        executor.Prepared

	cleaned     sync.Once
	started     bool
	startState  StartState
	startFact   StartFact
	startedAt   time.Time
	endedAt     time.Time
	startOrder  int
	record      Object
	armErr      error
	settledSlot bool
}

func (pa *preparedPairedArm) closeResources(ctx context.Context, rt *Runtime) {
	pa.cleaned.Do(func() {
		if pa.prep != nil {
			_ = pa.prep.Close(ctx)
		}
		if pa.closeLease != nil {
			pa.closeLease()
		}
		if pa.instrFile != nil {
			_ = pa.instrFile.Close()
		}
		if pa.outFile != nil {
			_ = pa.outFile.Close()
		}
		if pa.errFile != nil {
			_ = pa.errFile.Close()
		}
		for _, p := range []string{pa.scratchDir, pa.workDir, pa.binDir} {
			if p != "" {
				makeWritableTreeLocal(p)
				_ = os.RemoveAll(p)
			}
		}
	})
}

func (ps *PairedSitting) prepareOneArm(ctx context.Context, pack *benchmark.Pack, b exam.Block, arm PairedArmSpec) (*preparedPairedArm, error) {
	rt := ps.cfg.Runtime
	if got, err := identity.Tree(arm.HarnessDir); err != nil || got != arm.HarnessHash {
		return nil, fmt.Errorf("PLAN_CHANGED: harness snapshot for arm %q changed", arm.ID)
	}
	solver := ps.solverMap[arm.ID]
	profile, err := rt.Plan.ResolveTaskExecution(b.Task, solver.ProductID, "solver")
	if err != nil {
		return nil, err
	}
	backendName := profile.Backend
	if backendName != benchmark.BackendDocker && os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return nil, errors.New("TRUSTED_NATIVE_REQUIRED: Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.")
	}
	tp, err := pack.TaskPaths(b.Task)
	if err != nil {
		return nil, err
	}
	runSeconds := ps.cfg.PinnedRunSeconds
	if runSeconds <= 0 {
		runSeconds = rt.Plan.Inputs["limits"].(Object)["run_seconds"].(float64)
	}
	runDir, err := allocate(rt.State, filepath.Join(ps.cfg.Area, "runs"), "r")
	if err != nil {
		return nil, err
	}
	runID := filepath.Base(runDir)
	cleanArea := strings.NewReplacer("/", "-", "_", "-").Replace(ps.cfg.Area)
	runUID := cleanArea + "-" + runID

	base := Object{
		"evaluation_id":   ps.cfg.Spec.EvaluationID,
		"block_id":        b.ID,
		"comparison":      b.Comparison,
		"pool":            ps.cfg.Pool,
		"dispatch_pool":   b.Pool,
		"area":            ps.cfg.Area,
		"run":             runID,
		"run_uid":         runUID,
		"task":            b.Task,
		"repeat":          b.Repeat,
		"arm":             arm.ID,
		"pair_id":         arm.PairID,
		"attempt":         1,
		"version":         arm.Version,
		"product":         arm.Product,
		"harness_hash":    arm.HarnessHash,
		"run_seconds":     runSeconds,
		"solver_settings": solver.Settings,
		"model_allowed":   !arm.NoModel,
	}
	if err := ps.appendEvents(event{"run_started", base}); err != nil {
		return nil, err
	}
	_ = storeReplace(filepath.Join(runDir, "status.json"), Object{
		"run": runID, "run_uid": runUID, "task": b.Task, "version": arm.Version, "arm": arm.ID, "status": "running", "record_ready": false,
	})
	if err := os.MkdirAll(filepath.Join(runDir, "out"), 0o700); err != nil {
		return nil, err
	}

	budgetSrc := rt.Plan.Project.Limits.RunBudget
	if ps.cfg.PinnedRunBudget != nil {
		budgetSrc = ps.cfg.PinnedRunBudget
	}
	caps := gateway.Caps(budgetSrc)
	if arm.NoModel {
		caps = gateway.Caps{"requests": 0}
	}
	rules, err := rt.solverRulesForSpec(solver)
	if err != nil {
		return nil, err
	}
	key, err := rt.proxy.IssueWithRules(filepath.Join(ps.cfg.Area, "runs", runID), ps.cfg.Pool, solver.Model, caps, "solver", rules)
	if err != nil {
		return nil, err
	}

	pa := &preparedPairedArm{
		arm: arm, solver: solver, runDir: runDir, runID: runID, runUID: runUID,
		runSeconds: runSeconds, baseRecord: base, key: key, backendName: backendName,
		isDocker: backendName == benchmark.BackendDocker,
	}
	ok := false
	defer func() {
		if !ok {
			pa.closeResources(ctx, rt)
			_, _ = rt.proxy.CloseKey(key, 0)
		}
	}()

	pa.outFile, err = os.OpenFile(filepath.Join(runDir, "run.stdout"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	pa.errFile, err = os.OpenFile(filepath.Join(runDir, "run.stderr"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	logsDir := filepath.Join(runDir, "out", "logs")
	publicDir := filepath.Join(runDir, "public")
	pa.scratchDir = filepath.Join(runDir, "scratch")
	pa.workDir = filepath.Join(runDir, ".workdir")
	pa.binDir = filepath.Join(runDir, ".bin-ro")
	for _, d := range []string{logsDir, publicDir, filepath.Join(pa.scratchDir, "home"), filepath.Join(pa.scratchDir, "tmp")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	if err := replicateWritableTree(tp.Workspace, pa.workDir); err != nil {
		return nil, err
	}
	instrHost := filepath.Join(publicDir, "instruction.md")
	if err := copyRegularWritable(tp.Instruction, instrHost); err != nil {
		return nil, err
	}
	pa.instrFile, err = os.Open(instrHost)
	if err != nil {
		return nil, err
	}
	var leaseDir string
	pa.lease, leaseDir, pa.closeLease, err = createShortLease(ctx, rt.proxy, key)
	if err != nil {
		return nil, err
	}
	if _, err := stageHostBin(rt.Plan.Executable, pa.binDir, pa.isDocker, false); err != nil {
		return nil, err
	}
	vars := map[string]string{"HB_HARNESS": arm.HarnessDir, "HB_MODEL_KEY": key}
	if arm.NoModel {
		vars["HB_NO_MODEL"] = "1"
	}
	timeout := time.Duration(runSeconds * float64(time.Second))
	pa.spec, pa.markerHost, err = rt.buildSolverExecSpec(ctx, pack, profile, solver, runDir, runUID, vars, pa.lease.Path(), leaseDir, pa.workDir, logsDir, publicDir, pa.scratchDir, pa.binDir, pa.instrFile, pa.outFile, pa.errFile, timeout)
	if err != nil {
		return nil, err
	}
	execBackend, err := executor.ForBackend(backendName)
	if err != nil {
		return nil, err
	}
	pa.prep, err = execBackend.Prepare(ctx, pa.spec)
	if err != nil {
		return nil, err
	}
	ok = true
	return pa, nil
}

func (ps *PairedSitting) executeBlock(ctx context.Context, lease exam.Lease) error {
	rt := ps.cfg.Runtime
	b := lease.Block
	pack, err := rt.benchmarkPack()
	if err != nil {
		ps.ledgerMu.Lock()
		_ = ps.dispatcher.CompleteBlock(b.ID)
		_ = rt.append(event{"block_requeued", Object{
			"evaluation_id": ps.cfg.Spec.EvaluationID,
			"block_id":      b.ID,
			"reason":        "pack_load_failed",
		}})
		ps.ledgerMu.Unlock()
		ps.notifyChanged()
		return err
	}

	prepared := make([]*preparedPairedArm, 0, len(b.OrderedArms))
	closeAllUnsettled := func() {
		for _, pa := range prepared {
			if !pa.settledSlot {
				pa.closeResources(ctx, rt)
				_, _ = rt.proxy.CloseKey(pa.key, 0)
			}
		}
	}
	for _, armID := range b.OrderedArms {
		pa, pErr := ps.prepareOneArm(ctx, pack, b, ps.cfg.Arms[armID])
		if pErr != nil {
			closeAllUnsettled()
			_ = ps.dispatcher.CompleteBlock(b.ID)
			ps.notifyChanged()
			return pErr
		}
		prepared = append(prepared, pa)
	}

	if bErr := ps.fireBoundary("before_launch_intent", b.ID, b.OrderedArms[0]); bErr != nil {
		closeAllUnsettled()
		_ = ps.dispatcher.CompleteBlock(b.ID)
		ps.notifyChanged()
		return bErr
	}

	var wg sync.WaitGroup
	var launchAbortErr error
	for i, pa := range prepared {
		if err := ps.appendEvents(event{"launch_intent", Object{
			"evaluation_id": ps.cfg.Spec.EvaluationID,
			"block_id":      b.ID,
			"arm":           pa.arm.ID,
			"run":           pa.runID,
			"run_uid":       pa.runUID,
			"launch_index":  i,
		}}); err != nil {
			launchAbortErr = err
			break
		}
		if ps.cfg.InjectStartError != nil {
			if injErr := ps.cfg.InjectStartError(b.ID, pa.arm.ID); injErr != nil {
				stateStr := "start_unconfirmed"
				if errors.Is(injErr, executor.ErrNotStarted) {
					stateStr = "not_started"
				}
				_ = ps.appendEvents(event{"launch_aborted", Object{
					"evaluation_id": ps.cfg.Spec.EvaluationID,
					"block_id":      b.ID,
					"arm":           pa.arm.ID,
					"run":           pa.runID,
					"run_uid":       pa.runUID,
					"start_state":   stateStr,
					"error":         injErr.Error(),
				}})
				launchAbortErr = injErr
				break
			}
		}
		if bErr := ps.fireBoundary("after_launch_intent", b.ID, pa.arm.ID); bErr != nil {
			launchAbortErr = bErr
			break
		}
		gate := make(chan struct{})
		wg.Add(1)
		go func(armPrep *preparedPairedArm) {
			defer wg.Done()
			close(gate)
			ps.runPreparedArm(ctx, pack, b, lease.AcquiredAt, armPrep)
		}(pa)
		<-gate
	}
	wg.Wait()
	closeAllUnsettled()

	if launchAbortErr != nil {
		// Only release block slot if no arm started and none has unconfirmed start;
		// otherwise hold global incomplete state so RoundBarrier cannot advance.
		anyStarted := false
		for _, pa := range prepared {
			if pa.started {
				anyStarted = true
			}
		}
		if !anyStarted && errors.Is(launchAbortErr, executor.ErrNotStarted) {
			_ = ps.dispatcher.CompleteBlock(b.ID)
		} else if anyStarted || errors.Is(launchAbortErr, executor.ErrStartUnconfirmed) {
			ps.markBlockIncomplete(b.ID, launchAbortErr.Error())
		} else {
			_ = ps.dispatcher.CompleteBlock(b.ID)
		}
		ps.persistNewAlerts()
		ps.notifyChanged()
		return launchAbortErr
	}

	return ps.settleExecutedBlock(b, prepared)
}

func (ps *PairedSitting) runPreparedArm(ctx context.Context, pack *benchmark.Pack, b exam.Block, blockAcquiredAt time.Time, pa *preparedPairedArm) {
	rt := ps.cfg.Runtime
	tp, err := pack.TaskPaths(b.Task)
	if err != nil {
		pa.armErr = err
		return
	}
	baseHash, err := pack.BaselineHash(b.Task)
	if err != nil {
		pa.armErr = err
		return
	}

	sealedKey := false
	sealOnce := func(s, e time.Time) {
		if !sealedKey {
			sealedKey = true
			rt.proxy.SealKey(pa.key, s, e)
		}
	}

	hooks := &runLifecycleHooks{
		onAgentStart: func(fact *StartFact) error {
			if ps.cfg.BeforeAgentStart != nil {
				ps.cfg.BeforeAgentStart(b.ID, pa.arm.ID)
			}
			if ps.cfg.Clock != nil {
				// An injected clock is the authoritative timeline in tests;
				// it is sampled exactly once, before the ledger lock.
				fact.StartedAt = ps.clock.Now()
				fact.ClockSource = "injected_clock+bridge_marker"
			}
			if err := ps.recordAgentStart(b, pa, blockAcquiredAt, *fact); err != nil {
				return err
			}
			return ps.fireBoundary("after_agent_started", b.ID, pa.arm.ID)
		},
	}

	actx := benchAttemptCtx{runUID: pa.runUID, solver: pa.solver, hooks: hooks}
	runObj, runErr := rt.executePreparedSolver(ctx, pack, tp.Workspace, baseHash, pa.workDir, pa.runDir, pa.markerHost, pa.solver, pa.backendName, pa.isDocker, pa.arm.NoModel, pa.spec, pa.prep, actx, pa.closeLease, sealOnce)
	pa.endedAt = ps.clock.Now()
	pa.closeResources(ctx, rt)

	if !pa.started && runErr != nil {
		stateStr := "start_unconfirmed"
		if errors.Is(runErr, executor.ErrNotStarted) {
			stateStr = "not_started"
		}
		pa.startState = StartState(stateStr)
		_ = ps.appendEvents(event{"launch_aborted", Object{
			"evaluation_id": ps.cfg.Spec.EvaluationID,
			"block_id":      b.ID,
			"arm":           pa.arm.ID,
			"run":           pa.runID,
			"run_uid":       pa.runUID,
			"start_state":   stateStr,
			"error":         runErr.Error(),
		}})
		_, _ = rt.proxy.CloseKey(pa.key, 0)
		pa.settledSlot = true
		pa.armErr = runErr
		return
	}

	wait := 5 * time.Second
	if !rt.Deadline.IsZero() {
		wait = min(wait, max(0, time.Until(rt.Deadline)))
	}
	receipt, cErr := rt.proxy.CloseKey(pa.key, wait)
	pa.settledSlot = true
	if cErr != nil {
		pa.armErr = errors.Join(runErr, cErr)
		return
	}
	usage, wErr := wire(receipt)
	if wErr != nil {
		pa.armErr = errors.Join(runErr, wErr)
		return
	}
	_ = storeReplace(filepath.Join(pa.runDir, "usage.json"), usage)
	_ = storeReplace(filepath.Join(pa.runDir, "run_result.json"), Object{
		"timed_out": runObj["timed_out"], "elapsed_seconds": runObj["seconds"],
		"exit_code": runObj["exit_code"], "started": runObj["started"], "error": runObj["error"],
		"container_start_overhead_seconds": runObj["container_start_overhead_seconds"],
	})
	if runErr != nil {
		pa.armErr = runErr
		return
	}
	pa.armErr = ps.persistSubmissionAndScore(ctx, pack, b, pa, runObj, usage)
}

// recordAgentStart threads one authoritative StartFact into the dispatcher
// and the ledger. Its StartedAt was fixed when the child started; waiting for
// ledgerMu here cannot move it, so a late confirmation can neither inflate
// skew nor invert the actual start order.
func (ps *PairedSitting) recordAgentStart(b exam.Block, pa *preparedPairedArm, blockAcquiredAt time.Time, fact StartFact) error {
	if fact.State != StartAgentStarted || fact.StartedAt.IsZero() {
		return fmt.Errorf("%w: arm %s has no confirmed start fact (%s)", executor.ErrStartUnconfirmed, pa.arm.ID, fact.State)
	}
	ps.ledgerMu.Lock()
	if mErr := ps.dispatcher.MarkStartedAt(b.ID, pa.arm.ID, fact.StartedAt); mErr != nil {
		ps.ledgerMu.Unlock()
		return mErr
	}
	order := ps.startOrderOf(b.ID, pa.arm.ID)
	pa.started = true
	pa.startState = StartAgentStarted
	pa.startFact = fact
	pa.startedAt = fact.StartedAt
	pa.startOrder = order
	wErr := ps.cfg.Runtime.append(event{"agent_started", startFactEvent(ps.cfg.Spec.EvaluationID, b.ID, pa.arm.ID, pa.runID, pa.runUID, blockAcquiredAt, fact, order)})
	ps.persistNewAlertsLocked()
	ps.ledgerMu.Unlock()
	ps.notifyChanged()
	return wErr
}

// startFactEvent is the ledger form of an agent_started fact.
func startFactEvent(evalID, blockID, arm, runID, runUID string, blockAcquiredAt time.Time, fact StartFact, order int) Object {
	ev := Object{
		"evaluation_id": evalID,
		"block_id":      blockID,
		"arm":           arm,
		"run":           runID,
		"run_uid":       runUID,
		"started_at":    fact.StartedAt.UTC().Format(time.RFC3339Nano),
		"start_state":   string(fact.State),
		"pid":           fact.PID,
		"bridge_pid":    fact.BridgePID,
		"mono_ns":       fact.MonoNS,
		"bridge_utc":    fact.BridgeUTC,
		"clock_source":  fact.ClockSource,
		"start_order":   order,
	}
	if !blockAcquiredAt.IsZero() {
		ev["mono_offset_ns"] = fact.StartedAt.Sub(blockAcquiredAt).Nanoseconds()
	}
	return ev
}

// startOrderOf is the arm's 1-based position in the dispatcher's actual
// (start-time sorted) order, or 0 when it has not started.
func (ps *PairedSitting) startOrderOf(blockID, arm string) int {
	return slices.Index(ps.dispatcher.Status().Starts[blockID].ActualOrder, arm) + 1
}

func (ps *PairedSitting) persistSubmissionAndScore(ctx context.Context, pack *benchmark.Pack, b exam.Block, pa *preparedPairedArm, runObj, usage Object) error {
	subHash := ""
	subEmpty := false
	violCode := ""
	if _, err := os.Stat(filepath.Join(pa.runDir, "submission", benchmark.SubmissionManifestFile)); err == nil {
		sub, rErr := benchmark.ReadSubmission(filepath.Join(pa.runDir, "submission"))
		if rErr != nil {
			return rErr
		}
		subHash = sub.Digest
		subEmpty = sub.Empty
		if sub.Violation != nil {
			violCode = sub.Violation.Code
		}
	} else if _, err := os.Stat(filepath.Join(pa.runDir, "submission_error.json")); err == nil {
		violCode = "SUBMISSION_ERROR"
	} else {
		return errors.New("missing captured submission")
	}

	if err := ps.appendEvents(event{"submission_saved", Object{
		"evaluation_id":   ps.cfg.Spec.EvaluationID,
		"block_id":        b.ID,
		"arm":             pa.arm.ID,
		"run":             pa.runID,
		"run_uid":         pa.runUID,
		"submission_hash": emptyToNil(subHash),
		"empty":           subEmpty,
		"violation":       emptyToNil(violCode),
		"ended_at":        pa.endedAt.UTC().Format(time.RFC3339Nano),
		"exit_code":       runObj["exit_code"],
		"timed_out":       runObj["timed_out"],
		"receipt_settled": true,
	}}); err != nil {
		return err
	}
	if bErr := ps.fireBoundary("after_submission_saved", b.ID, pa.arm.ID); bErr != nil {
		return bErr
	}

	scoreRes, invalidRes, g, gradeDigest, err := ps.scoreSavedSubmissionOnly(ctx, pack, pa.runDir, b.Task, pa.arm.NoModel)
	if err != nil {
		return err
	}
	if err := ps.appendEvents(event{"score_saved", Object{
		"evaluation_id":   ps.cfg.Spec.EvaluationID,
		"block_id":        b.ID,
		"arm":             pa.arm.ID,
		"run":             pa.runID,
		"run_uid":         pa.runUID,
		"submission_hash": emptyToNil(g.SubmissionHash),
		"judge_hash":      g.JudgeHash,
		"grade_digest":    gradeDigest,
		"grade_status":    g.GradeStatus,
		"validity":        g.Validity,
		"raw_score":       derefFloatOrNil(g.RawScore),
		"infra_ok":        g.InfraOK,
	}}); err != nil {
		return err
	}
	if bErr := ps.fireBoundary("after_score_saved", b.ID, pa.arm.ID); bErr != nil {
		return bErr
	}

	rec := maps.Clone(pa.baseRecord)
	rec["started_at"] = pa.startedAt.UTC().Format(time.RFC3339Nano)
	rec["ended_at"] = pa.endedAt.UTC().Format(time.RFC3339Nano)
	if order := ps.startOrderOf(b.ID, pa.arm.ID); order > 0 {
		pa.startOrder = order
	}
	rec["start_order"] = pa.startOrder
	rec["agent_pid"] = zeroToNil(pa.startFact.PID)
	rec["submission_hash"] = emptyToNil(g.SubmissionHash)
	rec["judge_hash"] = g.JudgeHash
	rec["grade_digest"] = gradeDigest
	rec["run_result"], rec["score_result"], rec["invalid"], rec["usage"] = runObj, scoreRes, invalidRes, usage
	rec["score"] = gradeScoreValue(pa.runDir)
	if err := storeReplace(filepath.Join(pa.runDir, "record.json"), rec); err != nil {
		return err
	}
	if err := storeReplace(filepath.Join(pa.runDir, "status.json"), Object{
		"run": pa.runID, "run_uid": pa.runUID, "task": b.Task, "version": pa.arm.Version, "arm": pa.arm.ID, "status": "finished", "record_ready": true,
	}); err != nil {
		return err
	}
	if err := seal(pa.runDir); err != nil {
		return err
	}
	pa.record = rec
	return ps.fireBoundary("after_record_json", b.ID, pa.arm.ID)
}

// scoreSavedSubmissionOnly runs the Verifier and invalid check on an already-
// saved submission with ZERO model keys or gateway permissions.
func (ps *PairedSitting) scoreSavedSubmissionOnly(ctx context.Context, pack *benchmark.Pack, runDir, task string, noModel bool) (Object, Object, *benchmark.Grade, string, error) {
	rt := ps.cfg.Runtime
	makeWritableTreeLocal(runDir)
	for _, fn := range []string{"score.stdout", "score.stderr", "invalid.stdout", "invalid.stderr"} {
		_ = os.Remove(filepath.Join(runDir, fn))
	}
	_ = os.RemoveAll(filepath.Join(runDir, "score"))

	runner := ps.cfg.VerifierRunner
	var cleanup func()
	var err error
	if runner == nil {
		runner, cleanup, err = rt.benchmarkVerifierRunner()
		if err != nil {
			return nil, nil, nil, "", err
		}
		defer cleanup()
	}
	scoreSecs := ps.cfg.PinnedScoreSeconds
	if scoreSecs <= 0 {
		scoreSecs = rt.Plan.Project.Limits.ScoreSeconds
	}
	timeout := time.Duration(scoreSecs * float64(time.Second))
	if timeout <= 0 {
		timeout = benchmark.DefaultCallTimeout
	}

	outFile, err := os.OpenFile(filepath.Join(runDir, "score.stdout"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, nil, "", err
	}
	defer outFile.Close()
	errFile, err := os.OpenFile(filepath.Join(runDir, "score.stderr"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, nil, nil, "", err
	}
	defer errFile.Close()

	started := time.Now()
	scoreDir := filepath.Join(runDir, "score")
	if err := os.MkdirAll(scoreDir, 0o700); err != nil {
		return nil, nil, nil, "", err
	}

	var g *benchmark.Grade
	if subErrBytes, rErr := os.ReadFile(filepath.Join(runDir, "submission_error.json")); rErr == nil {
		var se struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(subErrBytes, &se)
		jh, jErr := benchmark.JudgeHash(pack, task, "score")
		if jErr != nil {
			return nil, nil, nil, "", jErr
		}
		g = &benchmark.Grade{
			Schema: 1, TaskID: task, PackID: pack.Lock.PackID, ExecutionStatus: benchmark.ExecutionCompleted,
			Validity: benchmark.ValidityViolation, GradeStatus: benchmark.GradeNotGraded, InfraOK: true,
			Reason: se.Error, Metrics: map[string]any{}, Evidence: []string{}, JudgeHash: jh, Started: started, Ended: time.Now(),
		}
		raw, _ := json.MarshalIndent(g, "", "  ")
		if err := os.WriteFile(filepath.Join(runDir, benchmark.GradeFile), append(raw, '\n'), 0o600); err != nil {
			return nil, nil, nil, "", err
		}
	} else {
		stageDir := filepath.Join(runDir, ".grade-stage")
		_ = os.RemoveAll(stageDir)
		defer func() {
			makeWritableTreeLocal(stageDir)
			_ = os.RemoveAll(stageDir)
		}()
		g, err = benchmark.ScoreSubmission(ctx, pack, task, filepath.Join(runDir, "submission"), stageDir, benchmark.GradeOptions{
			Runner:  runner,
			Timeout: timeout,
		})
		if err != nil {
			return nil, nil, nil, "", err
		}
		if err := replicateWritableTree(filepath.Join(stageDir, "score"), scoreDir); err != nil {
			return nil, nil, nil, "", err
		}
	}
	if g.Infra != nil && g.Infra.Stderr != "" {
		_, _ = io.WriteString(errFile, g.Infra.Stderr+"\n")
	}

	exitCode := 0
	timedOut := false
	var errVal any
	if !g.InfraOK {
		exitCode = 1
		if g.Infra != nil {
			if g.Infra.ExitCode != 0 {
				exitCode = g.Infra.ExitCode
			}
			timedOut = g.Infra.TimedOut
		}
		errVal = g.Reason
	}
	elapsed := math.RoundToEven(time.Since(started).Seconds()*1000) / 1000
	scoreRes := Object{"started": started.UTC().Format(stamp), "timed_out": timedOut, "error": errVal, "exit_code": exitCode, "seconds": elapsed}

	invVars := map[string]string{"HB_RUN": runDir}
	if noModel {
		invVars["HB_NO_MODEL"] = "1"
	}
	invCheck, err := rt.benchmarkInvalid(pack, runDir, task, invVars)
	if err != nil {
		return nil, nil, nil, "", err
	}
	invalidRes := Object{"check_result": invCheck, "verdict": "check_error"}
	if succeeded(invCheck) {
		invalidRes["verdict"] = "valid"
	} else if invCheck["exit_code"] == 10 && invCheck["timed_out"] == false {
		msg, _ := os.ReadFile(filepath.Join(runDir, "invalid.stdout"))
		invalidRes["verdict"], invalidRes["reason"] = "invalid", strings.TrimSpace(string(msg))
	}

	gradeDigest, err := identity.File(filepath.Join(runDir, benchmark.GradeFile))
	if err != nil {
		return nil, nil, nil, "", err
	}
	return scoreRes, invalidRes, g, gradeDigest, nil
}

func (ps *PairedSitting) settleExecutedBlock(b exam.Block, prepared []*preparedPairedArm) error {
	var firstArmErr error
	stBefore := ps.dispatcher.Status()
	startRec := stBefore.Starts[b.ID]

	for _, pa := range prepared {
		if pa.armErr != nil || pa.record == nil {
			if firstArmErr == nil {
				firstArmErr = pa.armErr
			}
			execStatus := "crashed"
			if !pa.started {
				execStatus = "start_unconfirmed"
				if pa.startState == StartNotStarted {
					execStatus = string(StartNotStarted)
				}
			}
			reason := "arm_execution_failed"
			if pa.armErr != nil {
				reason = pa.armErr.Error()
			}
			ps.recordIncompleteArm(b.ID, pa.arm.ID, incompleteArmInfo{
				execStatus: execStatus,
				reason:     reason,
				runUID:     pa.runUID,
				startedAt:  pa.startedAt,
				startOrder: pa.startOrder,
			})
			continue
		}
		if err := ps.commitArmBatch(b, pa.arm, pa.runDir, pa.record, startRec.SkewMS); err != nil {
			if firstArmErr == nil {
				firstArmErr = err
			}
		}
	}

	if firstArmErr != nil {
		// C1 Row 2: Do NOT CompleteBlock on an incomplete/failed block so
		// RoundBarrier is never falsely released to downstream rounds/pools.
		ps.markBlockIncomplete(b.ID, firstArmErr.Error())
		ps.persistNewAlerts()
		ps.notifyChanged()
		return firstArmErr
	}

	ps.ledgerMu.Lock()
	_ = ps.dispatcher.CompleteBlock(b.ID)
	ps.persistNewAlertsLocked()
	stAfter := ps.dispatcher.Status()
	sr := stAfter.Starts[b.ID]
	settleErr := ps.cfg.Runtime.append(event{"block_settled", Object{
		"evaluation_id": ps.cfg.Spec.EvaluationID,
		"block_id":      b.ID,
		"pool":          b.Pool,
		"actual_order":  sr.ActualOrder,
		"skew_ms":       sr.SkewMS,
		"reversed":      sr.Reversed,
	}})
	ps.ledgerMu.Unlock()
	ps.notifyChanged()
	if settleErr != nil {
		return settleErr
	}
	return ps.fireBoundary("after_block_settled", b.ID, "")
}

func (ps *PairedSitting) commitArmBatch(b exam.Block, arm PairedArmSpec, runDir string, record Object, skewMS int64) error {
	row, err := ps.buildPairedCompletionRow(b, arm, runDir, record, skewMS)
	if err != nil {
		return err
	}
	ps.ledgerMu.Lock()
	if err := ps.cfg.Runtime.append(event{"run_finished", record}, event{ps.cfg.RowKind, row}); err != nil {
		ps.ledgerMu.Unlock()
		return err
	}
	sr := SlotResult{Index: len(ps.results), Run: record, Exam: row}
	ps.results = append(ps.results, sr)
	ps.ledgerMu.Unlock()

	if ps.cfg.Emit != nil {
		return ps.cfg.Emit(sr)
	}
	return nil
}

func (ps *PairedSitting) buildPairedCompletionRow(b exam.Block, arm PairedArmSpec, runDir string, record Object, skewMS int64) (Object, error) {
	g, gErr := benchmark.ReadGrade(filepath.Join(runDir, benchmark.GradeFile))
	inv, _ := record["invalid"].(Object)
	invVerdict, _ := inv["verdict"].(string)
	invReason, _ := inv["reason"].(string)

	infraOK := true
	validity := "valid"
	gradeStatus := "no_score"
	outcome := "no_score"
	var rawScore any
	var reason string

	switch {
	case gErr != nil || !g.InfraOK || g.GradeStatus == benchmark.GradeInfraError:
		infraOK = false
		validity = ""
		gradeStatus = "unavailable"
		outcome = "no_score"
		if g != nil && g.Reason != "" {
			reason = g.Reason
		} else if gErr != nil {
			reason = gErr.Error()
		}
	case invVerdict == "invalid" || g.Validity == benchmark.ValidityInvalid || g.Validity == benchmark.ValidityViolation:
		infraOK = true
		validity = "invalid"
		gradeStatus = "no_score"
		outcome = "invalid"
		reason = invReason
		if reason == "" && g.Reason != "" {
			reason = g.Reason
		}
	case g.GradeStatus == benchmark.GradeGraded && g.Validity == benchmark.ValidityValid && g.RawScore != nil:
		infraOK = true
		validity = "valid"
		gradeStatus = "scored"
		outcome = "scored"
		rawScore = *g.RawScore
	default:
		infraOK = true
		validity = "valid"
		gradeStatus = "no_score"
		outcome = "no_score"
		reason = g.Reason
	}

	usage, _ := record["usage"].(Object)
	runRes, _ := record["run_result"].(Object)
	reqs, _ := int64Of(usage["requests"])
	tokIn, _ := int64Of(usage["input_tokens"])
	tokOut, _ := int64Of(usage["output_tokens"])
	secs, _ := practiceNumber(runRes["seconds"])
	attemptNum := intOf(record["attempt"])
	if attemptNum < 1 {
		attemptNum = 1
	}
	group := ps.cfg.Spec.TaskGroups[b.Task]
	row := Object{
		"evaluation_id":    ps.cfg.Spec.EvaluationID,
		"block_id":         b.ID,
		"comparison":       b.Comparison,
		"pool":             b.Pool,
		"task":             b.Task,
		"task_group":       group,
		"group":            group,
		"repeat":           b.Repeat,
		"arm":              arm.ID,
		"pair_id":          arm.PairID,
		"product":          arm.Product,
		"version":          arm.Version,
		"harness_hash":     arm.HarnessHash,
		"area":             ps.cfg.Area,
		"run":              record["run"],
		"run_uid":          record["run_uid"],
		"attempt":          attemptNum,
		"started_at":       record["started_at"],
		"ended_at":         record["ended_at"],
		"start_order":      intOf(record["start_order"]),
		"start_skew_ms":    skewMS,
		"execution_status": "completed",
		"validity":         validity,
		"grade_status":     gradeStatus,
		"outcome":          outcome,
		"raw_score":        rawScore,
		"score":            rawScore,
		"infra_ok":         infraOK,
		"reason":           emptyToNil(reason),
		"requests":         reqs,
		"tokens_in":        tokIn,
		"tokens_out":       tokOut,
		"seconds":          secs,
	}
	if ps.cfg.RowKind == "exam_run" {
		row["exam"] = ps.cfg.ExamID
		row["object"] = arm.ID
	}
	return wire(row)
}

func derefFloatOrNil(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func int64Of(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	case json.Number:
		val, err := n.Int64()
		return val, err == nil
	case float64:
		return int64(n), true
	}
	return 0, false
}

func rowToObservation(row Object, defaultSkew int64) exam.Observation {
	var startedAt, endedAt time.Time
	if s, ok := row["started_at"].(string); ok && s != "" {
		startedAt, _ = time.Parse(time.RFC3339Nano, s)
	}
	if s, ok := row["ended_at"].(string); ok && s != "" {
		endedAt, _ = time.Parse(time.RFC3339Nano, s)
	}
	var rawPtr *float64
	if sc, ok := practiceNumber(row["raw_score"]); ok {
		rawPtr = &sc
	} else if sc, ok := practiceNumber(row["score"]); ok {
		rawPtr = &sc
	}
	reqs, _ := int64Of(row["requests"])
	tokIn, _ := int64Of(row["tokens_in"])
	tokOut, _ := int64Of(row["tokens_out"])
	secs, _ := practiceNumber(row["seconds"])
	skew, hasSkew := int64Of(row["start_skew_ms"])
	if !hasSkew {
		skew = defaultSkew
	}
	execStatus, _ := row["execution_status"].(string)
	if execStatus == "" {
		execStatus = "completed"
	}
	validity, _ := row["validity"].(string)
	gradeStatus, _ := row["grade_status"].(string)
	infraOK, okInfra := row["infra_ok"].(bool)
	if !okInfra {
		infraOK = true
	}
	reason, _ := row["reason"].(string)
	attemptNum := intOf(row["attempt"])
	if attemptNum < 1 {
		attemptNum = 1
	}
	return exam.Observation{
		BlockID:         practiceText(row, "block_id"),
		Comparison:      practiceText(row, "comparison"),
		Task:            practiceText(row, "task"),
		Repeat:          intOf(row["repeat"]),
		Arm:             practiceText(row, "arm"),
		TaskGroup:       practiceText(row, "task_group"),
		PairID:          practiceText(row, "pair_id"),
		RunUID:          practiceText(row, "run_uid"),
		Attempt:         attemptNum,
		StartedAt:       startedAt,
		EndedAt:         endedAt,
		StartOrder:      intOf(row["start_order"]),
		ExecutionStatus: execStatus,
		Validity:        validity,
		GradeStatus:     gradeStatus,
		RawScore:        rawPtr,
		InfraOK:         infraOK,
		Reason:          reason,
		Requests:        reqs,
		TokensIn:        tokIn,
		TokensOut:       tokOut,
		Seconds:         secs,
		StartSkewMS:     skew,
	}
}

// Observations returns verified slot observations and dispatcher status.
func (ps *PairedSitting) Observations() ([]exam.Observation, exam.DispatchStatus, error) {
	st := ps.dispatcher.Status()
	ps.ledgerMu.Lock()
	results := slices.Clone(ps.results)
	incArms := maps.Clone(ps.incompleteArms)
	ps.ledgerMu.Unlock()

	seen := map[string]bool{}
	obs := make([]exam.Observation, 0, len(results)+len(incArms))
	for _, sr := range results {
		bid := practiceText(sr.Exam, "block_id")
		skew := st.Starts[bid].SkewMS
		o := rowToObservation(sr.Exam, skew)
		if o.Attempt == 1 {
			seen[o.BlockID+"\x00"+o.Arm] = true
		}
		obs = append(obs, o)
	}
	for _, b := range ps.cfg.Blocks {
		for _, armID := range b.OrderedArms {
			key := b.ID + "\x00" + armID
			if seen[key] {
				continue
			}
			info, ok := incArms[key]
			if !ok {
				continue
			}
			arm := ps.cfg.Arms[armID]
			obs = append(obs, exam.Observation{
				BlockID:         b.ID,
				Comparison:      b.Comparison,
				Task:            b.Task,
				Repeat:          b.Repeat,
				Arm:             armID,
				TaskGroup:       ps.cfg.Spec.TaskGroups[b.Task],
				PairID:          arm.PairID,
				RunUID:          info.runUID,
				Attempt:         1,
				StartedAt:       info.startedAt,
				StartOrder:      info.startOrder,
				ExecutionStatus: info.execStatus,
				GradeStatus:     "unavailable",
				InfraOK:         false,
				Reason:          info.reason,
				StartSkewMS:     st.Starts[b.ID].SkewMS,
			})
		}
	}
	return obs, st, nil
}

// Summarize computes the Section E3 paired report from verified observations.
func (ps *PairedSitting) Summarize() (exam.Report, error) {
	obs, st, err := ps.Observations()
	if err != nil {
		return exam.Report{}, err
	}
	return exam.SummarizeRun(ps.cfg.Spec, ps.cfg.Blocks, obs, st.RunStatus())
}

// FormatJSONL exports per-slot Section E3 JSONL rows enriched with harness_hash,
// group, pair_id, and product, including explicit not_started rows for any
// unlaunched planned slots.
func (ps *PairedSitting) FormatJSONL() ([]byte, error) {
	obs, _, err := ps.Observations()
	if err != nil {
		return nil, err
	}
	seenSlot := map[string]bool{}
	for _, o := range obs {
		if o.Attempt == 1 {
			seenSlot[o.BlockID+"\x00"+o.Arm] = true
		}
	}
	for _, b := range ps.cfg.Blocks {
		for _, armID := range b.OrderedArms {
			if seenSlot[b.ID+"\x00"+armID] {
				continue
			}
			arm := ps.cfg.Arms[armID]
			obs = append(obs, exam.Observation{
				BlockID:         b.ID,
				Comparison:      b.Comparison,
				Task:            b.Task,
				Repeat:          b.Repeat,
				Arm:             armID,
				TaskGroup:       ps.cfg.Spec.TaskGroups[b.Task],
				PairID:          arm.PairID,
				Attempt:         1,
				ExecutionStatus: "not_started",
				InfraOK:         true,
			})
		}
	}
	baseJSONL, err := exam.ScoredObservationsJSONL(ps.cfg.Spec, ps.cfg.Blocks, obs)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	for _, line := range strings.Split(strings.TrimSpace(string(baseJSONL)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		val, dErr := identity.Decode([]byte(line))
		if dErr != nil {
			return nil, dErr
		}
		obj := val.(Object)
		armID, _ := obj["arm"].(string)
		arm := ps.cfg.Arms[armID]
		obj["harness_hash"] = arm.HarnessHash
		obj["product"] = arm.Product
		obj["pair_id"] = arm.PairID
		if tg, ok := obj["task_group"]; ok {
			obj["group"] = tg
		} else {
			obj["group"] = ps.cfg.Spec.TaskGroups[practiceText(obj, "task")]
		}
		if _, hasRaw := obj["raw_score"]; !hasRaw {
			obj["raw_score"] = nil
		}
		if _, hasPrimary := obj["primary"]; !hasPrimary {
			obj["primary"] = nil
		}
		encoded, cErr := identity.Canonical(obj)
		if cErr != nil {
			return nil, cErr
		}
		out.Write(encoded)
		out.WriteByte('\n')
	}
	return out.Bytes(), nil
}

func (ps *PairedSitting) finalizeOutcome(execErr error) (*PairedRunOutcome, error) {
	if execErr != nil {
		return nil, execErr
	}
	obs, st, err := ps.Observations()
	if err != nil {
		return nil, err
	}
	rep, err := exam.SummarizeRun(ps.cfg.Spec, ps.cfg.Blocks, obs, st.RunStatus())
	if err != nil {
		return nil, err
	}
	ps.ledgerMu.Lock()
	results := slices.Clone(ps.results)
	incCount := len(ps.incompleteBlocks)
	ps.ledgerMu.Unlock()

	outcome := &PairedRunOutcome{Report: rep, Dispatch: st, Results: results}
	if st.ProtocolFailed {
		return outcome, fmt.Errorf("PROTOCOL_FAILED: evaluation protocol failed: %s", strings.Join(st.FailReasons, "; "))
	}
	if st.Paused {
		return outcome, fmt.Errorf("INFRA_PAUSED: dispatch paused awaiting --ack-skew for %s", strings.Join(st.PendingAcks, ", "))
	}
	settledSlots := 0
	for _, o := range obs {
		if o.Attempt == 1 && o.ExecutionStatus == "completed" {
			settledSlots++
		}
	}
	if incCount > 0 || settledSlots < exam.PlannedSlots(ps.cfg.Spec) {
		return outcome, fmt.Errorf("INCOMPLETE: %d of %d planned first-attempt slots settled (%d incomplete block(s))",
			settledSlots, exam.PlannedSlots(ps.cfg.Spec), incCount)
	}
	return outcome, nil
}
