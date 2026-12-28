package experiment

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/exam"
	"harness-builder/internal/gateway"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

// CompareOptions configures `hb-host [--state DIR] compare plan|run|status|results`.
type CompareOptions struct {
	State      string
	Action     string // plan | run | status | results
	Spec       string // comparisons.toml path
	AcceptPlan string
	AckSkew    string // BLOCK_ID
	Operator   string
	Format     string // "" | "json" | "jsonl"

	// Test hooks for deterministic skew and fault injection.
	Clock            func() time.Time
	WatchdogInterval time.Duration
	WatchdogTicks    <-chan time.Time
	BoundaryHook     func(boundary, blockID, arm string) error
	InjectStartError func(blockID, arm string) error
	BeforeAgentStart func(blockID, arm string)
}

type resolvedComparePlan struct {
	PlanID         string
	EvaluationID   string
	ScheduleDigest string
	Split          string
	Spec           exam.Spec
	Blocks         []exam.Block
	Arms           map[string]PairedArmSpec
	ArmOrder       []string
	Preview        Object
}

// Compare dispatches `compare plan`, `compare run`, `compare status`, and
// `compare results` over frozen benchmark snapshots without ever launching a
// Developer session.
func Compare(ctx context.Context, p *plan.Plan, opts CompareOptions) (Object, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(opts.State) == "" {
		return nil, errors.New("USAGE_ERROR: --state DIR is required")
	}
	stateReal, err := resolveRealAllowMissing(opts.State)
	if err != nil {
		return nil, fmt.Errorf("CONFIG_INVALID: %w", err)
	}
	opts.State = stateReal

	switch opts.Action {
	case "plan":
		rc, err := resolveComparePreview(p, opts)
		if err != nil {
			return nil, err
		}
		return rc.Preview, nil
	case "run":
		return runCompare(ctx, p, opts)
	case "status":
		return statusCompare(p, opts)
	case "results":
		return resultsCompare(p, opts)
	default:
		return nil, fmt.Errorf("USAGE_ERROR: unknown compare action %q; use plan, run, status, or results", opts.Action)
	}
}

func resolveArmSourceDir(rawPath string) (string, error) {
	real, err := resolveRealAllowMissing(rawPath)
	if err != nil {
		return "", fmt.Errorf("COMPARISON_INVALID: %w", err)
	}
	info, err := os.Lstat(real)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("COMPARISON_INVALID: arm harness %q is not a directory", rawPath)
	}
	// Support both direct harness trees and exported HB delivery folders (delivery.json + harness/).
	delivJSON := filepath.Join(real, "delivery.json")
	subHarness := filepath.Join(real, "harness")
	if dInfo, dErr := os.Lstat(delivJSON); dErr == nil && dInfo.Mode().IsRegular() {
		if hInfo, hErr := os.Lstat(subHarness); hErr == nil && hInfo.IsDir() {
			raw, rErr := os.ReadFile(delivJSON)
			if rErr != nil {
				return "", fmt.Errorf("COMPARISON_INVALID: %w", rErr)
			}
			val, decErr := identity.Decode(raw)
			obj, _ := val.(Object)
			if decErr != nil || obj == nil {
				return "", errors.New("COMPARISON_INVALID: invalid delivery.json in arm package")
			}
			if wantHash, ok := obj["hash"].(string); ok && wantHash != "" {
				gotHash, tErr := identity.Tree(subHarness)
				if tErr != nil || gotHash != wantHash {
					return "", errors.New("COMPARISON_INVALID: exported delivery harness hash mismatch")
				}
			}
			return subHarness, nil
		}
	}
	return real, nil
}

func resolveComparePreview(p *plan.Plan, opts CompareOptions) (*resolvedComparePlan, error) {
	if p == nil || !p.IsBenchmark() {
		return nil, errors.New("BENCHMARK_CONFIG: compare requires a mode = \"benchmark\" project")
	}
	if strings.TrimSpace(opts.Spec) == "" {
		return nil, errors.New("USAGE_ERROR: Use compare plan --spec comparisons.toml")
	}
	if p.Project.Protocol == nil {
		return nil, errors.New("PROTOCOL_INVALID: configure [benchmark] protocol in project.toml before running compare")
	}
	if code, msg, _, _, blocked := p.Summary["conformance"], "", "", []string(nil), false; code != nil {
		_ = msg
		_ = blocked
	}
	pack := p.Project.Pack
	cmpSpec, err := benchmark.LoadComparisonSpec(opts.Spec)
	if err != nil {
		return nil, err
	}
	specReal, err := resolveRealAllowMissing(opts.Spec)
	if err != nil {
		return nil, err
	}
	if opts.State == p.Project.Root || pathsOverlap(opts.State, pack.Root) || pathsOverlap(opts.State, specReal) {
		return nil, errors.New("CONFIG_INVALID: --state must not overlap project root, pack, or spec file")
	}

	var tasks []string
	switch cmpSpec.Split {
	case benchmark.SplitPractice:
		tasks = slices.Clone(pack.Lock.Split[benchmark.SplitPractice])
	case benchmark.SplitReplay:
		if pack.Lock.Scope != benchmark.ScopeReplay {
			return nil, errors.New("REPLAY_UNAUTHORIZED: split = \"replay\" requires a derived replay pack (scope = \"replay\")")
		}
		for _, t := range pack.Lock.Tasks {
			tasks = append(tasks, t.ID)
		}
	default:
		return nil, fmt.Errorf("COMPARISON_INVALID: unsupported split %q", cmpSpec.Split)
	}
	if len(tasks) == 0 {
		return nil, fmt.Errorf("COMPARISON_INVALID: no tasks available in split %q", cmpSpec.Split)
	}

	probeRt := &Runtime{Session: &Session{Plan: p}}
	arms := make(map[string]PairedArmSpec, len(cmpSpec.Arms))
	armOrder := make([]string, 0, len(cmpSpec.Arms))
	armsCanon := make([]any, 0, len(cmpSpec.Arms))
	for _, a := range cmpSpec.Arms {
		if _, err := probeRt.resolveBenchmarkSolverSpec(a.Product, ""); err != nil {
			return nil, err
		}
		srcDir, err := resolveArmSourceDir(a.HarnessPath)
		if err != nil {
			return nil, err
		}
		if pathsOverlap(opts.State, srcDir) {
			return nil, fmt.Errorf("CONFIG_INVALID: --state overlaps arm %q harness directory", a.ID)
		}
		if err := validateCandidateFiles(os.DirFS(srcDir)); err != nil {
			return nil, fmt.Errorf("COMPARISON_INVALID: arm %s: %w", a.ID, err)
		}
		hHash, err := identity.Tree(srcDir)
		if err != nil {
			return nil, err
		}
		arms[a.ID] = PairedArmSpec{
			ID:          a.ID,
			Product:     a.Product,
			Version:     a.ID,
			HarnessDir:  srcDir,
			HarnessHash: hHash,
			NoModel:     p.Project.Exam.WithoutModel,
		}
		armOrder = append(armOrder, a.ID)
		armsCanon = append(armsCanon, Object{"id": a.ID, "product": a.Product, "harness_hash": hHash})
	}

	examComps := make([]exam.ComparisonSpec, 0, len(cmpSpec.Comparisons))
	compsCanon := make([]any, 0, len(cmpSpec.Comparisons))
	for _, c := range cmpSpec.Comparisons {
		firstProd := arms[c.Arms[0]].Product
		for _, aid := range c.Arms[1:] {
			if arms[aid].Product != firstProd {
				return nil, fmt.Errorf("COMPARISON_INVALID: comparison %q mixes products (%q vs %q); group different products in separate [[comparisons]] entries",
					c.ID, firstProd, arms[aid].Product)
			}
		}
		examComps = append(examComps, exam.ComparisonSpec{ID: c.ID, Pool: c.Pool, Arms: slices.Clone(c.Arms)})
		compsCanon = append(compsCanon, Object{"id": c.ID, "pool": c.Pool, "arms": slices.Clone(c.Arms)})
	}

	proto := p.Project.Protocol
	examProto := exam.Protocol{
		Schedule:               proto.Schedule,
		Seed:                   proto.Seed,
		Repeats:                proto.Repeats,
		ParallelRuns:           proto.ParallelRuns,
		MaxStartSkewMS:         proto.MaxStartSkewMS,
		StopSkewMS:             proto.StopSkewMS,
		MaxSkewBreachesPerPool: proto.MaxSkewBreachesPerPool,
		RoundBarrier:           proto.RoundBarrier,
		InvalidReruns:          proto.InvalidReruns,
		Metric:                 proto.Metric,
		Direction:              pack.Manifest.Score.Direction,
		PassAt:                 pack.Manifest.Score.PassAt,
		Failure:                pack.Manifest.Score.Failure,
	}
	taskGroups := make(map[string]string, len(tasks))
	for _, tid := range tasks {
		taskGroups[tid] = p.Project.Tasks.Groups[tid]
	}

	evalDoc := Object{
		"schema":       1,
		"kind":         "benchmark_compare",
		"condition_id": p.Inputs["condition_id"],
		"pack_id":      pack.Lock.PackID,
		"split":        cmpSpec.Split,
		"tasks":        tasks,
		"arms":         armsCanon,
		"comparisons":  compsCanon,
		"protocol":     p.Inputs["protocol"],
	}
	evalVal, err := wire(evalDoc)
	if err != nil {
		return nil, err
	}
	evalID, err := identity.Digest(evalVal)
	if err != nil {
		return nil, err
	}

	examSpec := exam.Spec{
		EvaluationID: evalID,
		Protocol:     examProto,
		Comparisons:  examComps,
		Tasks:        tasks,
		TaskGroups:   taskGroups,
	}
	var blocks []exam.Block
	if cmpSpec.SchedulePath != "" {
		rawSched, rErr := os.ReadFile(cmpSpec.SchedulePath)
		if rErr != nil {
			return nil, fmt.Errorf("COMPARISON_INVALID: %w", rErr)
		}
		fmtKind := "json"
		if strings.HasSuffix(strings.ToLower(cmpSpec.SchedulePath), ".csv") {
			fmtKind = "csv"
		}
		blocks, err = exam.ImportSchedule(examSpec, rawSched, fmtKind)
	} else {
		blocks, err = exam.BuildSchedule(examSpec)
	}
	if err != nil {
		return nil, wrapScheduleError(err)
	}
	schedDigest, err := exam.ScheduleDigest(blocks)
	if err != nil {
		return nil, err
	}
	return finalizeComparePreview(p, opts, cmpSpec.Split, evalID, schedDigest, examSpec, blocks, arms, armOrder, armsCanon, compsCanon)
}

func finalizeComparePreview(
	p *plan.Plan, opts CompareOptions, split, evalID, schedDigest string,
	examSpec exam.Spec, blocks []exam.Block, arms map[string]PairedArmSpec, armOrder []string,
	armsCanon, compsCanon []any,
) (*resolvedComparePlan, error) {
	planInput := Object{
		"schema":          1,
		"state":           opts.State,
		"evaluation_id":   evalID,
		"condition_id":    p.Inputs["condition_id"],
		"schedule_digest": schedDigest,
		"model_service":   p.Inputs["model_service"],
	}
	planVal, err := wire(planInput)
	if err != nil {
		return nil, err
	}
	planID, err := identity.Digest(planVal)
	if err != nil {
		return nil, err
	}

	plannedSlots := exam.PlannedSlots(examSpec)
	reqCap := exam.RequiredCapacity(examSpec)
	perRunSeconds := p.Project.Agent.HoursPerTask * 3600
	perRunBudget := Object{}
	maxTotalBudget := Object{}
	for k, v := range p.Project.Limits.RunBudget {
		perRunBudget[k] = v
		maxTotalBudget[k] = v * int64(plannedSlots)
	}
	nextCmd := []string{"hb-host", "--state", opts.State, "compare", "run", "--spec", opts.Spec, "--accept-plan", planID}

	schedRaw, err := exam.CanonicalSchedule(blocks)
	if err != nil {
		return nil, err
	}
	schedVal, err := identity.Decode(schedRaw)
	if err != nil {
		return nil, err
	}
	preview := Object{
		"schema_version":    1,
		"stage":             "compare_plan",
		"ready":             true,
		"issues":            []Object{},
		"plan_id":           planID,
		"evaluation_id":     evalID,
		"condition_id":      p.Inputs["condition_id"],
		"pack_id":           p.Project.Pack.Lock.PackID,
		"public_pack_id":    p.Project.Pack.Lock.PublicPackID,
		"split":             split,
		"schedule_digest":   schedDigest,
		"planned_slots":     plannedSlots,
		"planned_blocks":    len(blocks),
		"required_capacity": reqCap,
		"parallel_runs":     examSpec.Protocol.ParallelRuns,
		"arms":              armsCanon,
		"comparisons":       compsCanon,
		"budget": Object{
			"planned_slots":       plannedSlots,
			"per_run_seconds":     perRunSeconds,
			"per_run":             perRunBudget,
			"max_total":           maxTotalBudget,
			"max_run_seconds_sum": perRunSeconds * float64(plannedSlots),
		},
		"schedule":     schedVal,
		"next_action":  "confirm_compare",
		"next_command": nextCmd,
	}
	wPreview, err := wire(preview)
	if err != nil {
		return nil, err
	}
	return &resolvedComparePlan{
		PlanID:         planID,
		EvaluationID:   evalID,
		ScheduleDigest: schedDigest,
		Split:          split,
		Spec:           examSpec,
		Blocks:         blocks,
		Arms:           arms,
		ArmOrder:       armOrder,
		Preview:        wPreview,
	}, nil
}

func lockCompareState(stateDir string, exclusive bool) (*os.File, error) {
	if exclusive {
		if err := os.MkdirAll(stateDir, 0o700); err != nil {
			return nil, err
		}
	}
	flags := os.O_RDONLY
	flockMode := syscall.LOCK_SH
	if exclusive {
		flags = os.O_CREATE | os.O_RDWR
		flockMode = syscall.LOCK_EX
	}
	f, err := os.OpenFile(filepath.Join(stateDir, "compare.lock"), flags|syscall.O_NOFOLLOW, 0o600)
	if !exclusive && errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), flockMode|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("ALREADY_RUNNING: comparison state is locked by another process")
		}
		return nil, err
	}
	if exclusive {
		_ = f.Truncate(0)
		_ = json.NewEncoder(f).Encode(Object{"pid": os.Getpid(), "what": "compare"})
	}
	return f, nil
}

func sealReadOnlyTree(root string) error {
	return filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := e.Info()
		if err != nil {
			return err
		}
		return os.Chmod(path, info.Mode().Perm()&^0o222)
	})
}

type frozenCompareMeta struct {
	Schema         int                `json:"schema"`
	PlanID         string             `json:"plan_id"`
	EvaluationID   string             `json:"evaluation_id"`
	ScheduleDigest string             `json:"schedule_digest"`
	PackID         string             `json:"pack_id"`
	Split          string             `json:"split"`
	Spec           exam.Spec          `json:"spec"`
	Arms           []PairedArmSpec    `json:"arms"`
	Budget         map[string]any     `json:"budget"`
}

func freezeCompareState(ctx context.Context, p *plan.Plan, stateDir string, rc *resolvedComparePlan) error {
	stage, err := os.MkdirTemp(stateDir, ".freezing-compare-")
	if err != nil {
		return err
	}
	defer func() {
		makeWritableTreeLocal(stage)
		_ = os.RemoveAll(stage)
	}()

	packDst := filepath.Join(stage, "pack")
	if err := replicateWritableTree(p.Project.Pack.Root, packDst); err != nil {
		return err
	}
	if err := sealReadOnlyTree(packDst); err != nil {
		return err
	}
	verifiedPack, err := benchmark.LoadPack(packDst)
	if err != nil || verifiedPack.Lock.PackID != p.Project.Pack.Lock.PackID {
		return errors.New("PLAN_CHANGED: benchmark pack changed while freezing compare state")
	}

	var armList []PairedArmSpec
	stageRt := &Runtime{Session: &Session{Plan: p}}
	copiedProducts := map[string]bool{}
	for _, id := range rc.ArmOrder {
		if err := ctx.Err(); err != nil {
			return err
		}
		arm := rc.Arms[id]
		armDst := filepath.Join(stage, "arms", id, "harness")
		if err := replicateWritableTree(arm.HarnessDir, armDst); err != nil {
			return err
		}
		gotHash, err := identity.Tree(armDst)
		if err != nil || gotHash != arm.HarnessHash {
			return fmt.Errorf("PLAN_CHANGED: arm %q harness changed while freezing", id)
		}
		armList = append(armList, arm)

		if !copiedProducts[arm.Product] {
			copiedProducts[arm.Product] = true
			sSpec, sErr := stageRt.resolveBenchmarkSolverSpec(arm.Product, "")
			if sErr != nil {
				return sErr
			}
			if (sSpec.BaseProduct == "hb-file-program" || sSpec.BaseProduct == "") && sSpec.RuntimeDir != "" {
				if err := replicateWritableTree(sSpec.RuntimeDir, filepath.Join(stage, "products", arm.Product, "runtime")); err != nil {
					return err
				}
			}
			if sSpec.ConfigPath != "" {
				cInfo, cErr := os.Stat(sSpec.ConfigPath)
				if cErr != nil {
					return cErr
				}
				cfgDst := filepath.Join(stage, "products", arm.Product, "config")
				if cInfo.IsDir() {
					err = replicateWritableTree(sSpec.ConfigPath, cfgDst)
				} else {
					err = copyRegularWritable(sSpec.ConfigPath, cfgDst)
				}
				if err != nil {
					return err
				}
			}
		}
	}

	schedBytes, err := exam.CanonicalSchedule(rc.Blocks)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stage, "schedule.json"), append(schedBytes, '\n'), 0o644); err != nil {
		return err
	}
	budgetMap, _ := rc.Preview["budget"].(Object)
	meta := frozenCompareMeta{
		Schema: 1, PlanID: rc.PlanID, EvaluationID: rc.EvaluationID,
		ScheduleDigest: rc.ScheduleDigest, PackID: verifiedPack.Lock.PackID,
		Split: rc.Split, Spec: rc.Spec, Arms: armList, Budget: budgetMap,
	}
	metaRaw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stage, "spec.json"), append(metaRaw, '\n'), 0o644); err != nil {
		return err
	}
	if err := sealReadOnlyTree(stage); err != nil {
		return err
	}
	frozenDest := filepath.Join(stateDir, "frozen")
	if err := os.Rename(stage, frozenDest); err != nil {
		return err
	}
	ledgerDir := filepath.Join(stateDir, "ledger")
	if err := os.MkdirAll(ledgerDir, 0o700); err != nil {
		return err
	}
	regVal, _ := wire(Object{
		"plan_id": rc.PlanID, "evaluation_id": rc.EvaluationID,
		"schedule_digest": rc.ScheduleDigest, "pack_id": verifiedPack.Lock.PackID, "split": rc.Split,
	})
	regCanon, _ := identity.Canonical(regVal)
	_, err = ledger.Append(ledgerDir, []ledger.Entry{{Kind: "compare_registered", Data: regCanon}})
	return err
}

func loadFrozenCompareState(stateDir string) (*frozenCompareMeta, []exam.Block, map[string]PairedArmSpec, error) {
	frozenRoot := filepath.Join(stateDir, "frozen")
	rawMeta, err := os.ReadFile(filepath.Join(frozenRoot, "spec.json"))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("NOT_INITIALIZED: compare state %s has no frozen plan; run compare plan first", stateDir)
	}
	var meta frozenCompareMeta
	if err := json.Unmarshal(rawMeta, &meta); err != nil {
		return nil, nil, nil, fmt.Errorf("HISTORY_INVALID: %w", err)
	}
	pk, err := benchmark.LoadPack(filepath.Join(frozenRoot, "pack"))
	if err != nil {
		return nil, nil, nil, err
	}
	if pk.Lock.PackID != meta.PackID {
		return nil, nil, nil, errors.New("PACK_TAMPERED: frozen pack does not match registered compare spec")
	}
	rawSched, err := os.ReadFile(filepath.Join(frozenRoot, "schedule.json"))
	if err != nil {
		return nil, nil, nil, err
	}
	blocks, err := exam.ImportSchedule(meta.Spec, bytes.TrimSpace(rawSched), "json")
	if err != nil {
		return nil, nil, nil, wrapScheduleError(err)
	}
	gotDigest, err := exam.ScheduleDigest(blocks)
	if err != nil || gotDigest != meta.ScheduleDigest {
		return nil, nil, nil, errors.New("HISTORY_INVALID: frozen schedule digest mismatch")
	}
	arms := make(map[string]PairedArmSpec, len(meta.Arms))
	for _, a := range meta.Arms {
		hDir := filepath.Join(frozenRoot, "arms", a.ID, "harness")
		gotHash, hErr := identity.Tree(hDir)
		if hErr != nil || gotHash != a.HarnessHash {
			return nil, nil, nil, fmt.Errorf("PLAN_CHANGED: frozen arm %q snapshot tampered", a.ID)
		}
		a.HarnessDir = hDir
		a.FrozenRoot = frozenRoot
		arms[a.ID] = a
	}
	return &meta, blocks, arms, nil
}

func startCompareRuntime(ctx context.Context, p *plan.Plan, stateDir string) (*Runtime, error) {
	if p == nil || !p.IsBenchmark() {
		return nil, errors.New("BENCHMARK_CONFIG: compare requires a mode = \"benchmark\" project")
	}
	if len(p.Project.Station.LaunchIssues()) != 0 {
		return nil, errors.New("MODEL_ENV_REQUIRED: configure model access before running compare")
	}
	cfg, err := endpoints(p.Project.Station.Models)
	if err != nil {
		return nil, err
	}
	cfg.Log = filepath.Join(stateDir, "model-requests.jsonl")
	if info, lErr := os.Lstat(cfg.Log); lErr == nil {
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return nil, errors.New("invalid model usage log")
		}
	} else if !errors.Is(lErr, os.ErrNotExist) {
		return nil, lErr
	}
	rctx, cancel := context.WithCancel(ctx)
	cfg.Lifetime = rctx
	g, err := gateway.New(cfg)
	if err != nil {
		cancel()
		return nil, err
	}
	var settledReqs int64
	ledgerDir := filepath.Join(stateDir, "ledger")
	_, err = ledger.Read(ledgerDir, func(rec ledger.Record) error {
		if rec.Kind != "run_finished" {
			return nil
		}
		var row struct {
			Pool  string
			Usage struct{ Requests int64 }
		}
		if json.Unmarshal(rec.Data, &row) == nil && row.Pool == "compare" {
			settledReqs += row.Usage.Requests
		}
		return nil
	})
	if err != nil && !errors.Is(err, ledger.ErrMissing) {
		cancel()
		return nil, err
	}
	if got, _ := g.PoolUsage("compare")["requests"].(int64); got < settledReqs {
		cancel()
		return nil, errors.New("HISTORY_INVALID: model request log is missing settled compare usage")
	}
	url, err := g.Start()
	if err != nil {
		cancel()
		return nil, err
	}
	stopping, stopWork := context.WithCancel(context.Background())
	sess := &Session{Plan: p, State: stateDir, Log: ledgerDir}
	return &Runtime{
		Session: sess, ctx: rctx, cancel: cancel, proxy: g, url: url,
		scene: filepath.Join(stateDir, "frozen", "scenario"), stopping: stopping, stopWork: stopWork,
	}, nil
}

func runCompare(ctx context.Context, p *plan.Plan, opts CompareOptions) (Object, error) {
	if p == nil || !p.IsBenchmark() {
		return nil, errors.New("BENCHMARK_CONFIG: compare requires a mode = \"benchmark\" project")
	}
	if p.Project.RequiresTrustedNative("solver", "verifier") && os.Getenv("HB_TRUSTED_NATIVE") != "1" {
		return nil, errors.New("TRUSTED_NATIVE_REQUIRED: Set HB_TRUSTED_NATIVE=1 explicitly to allow host execution.")
	}

	lockFile, err := lockCompareState(opts.State, true)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = lockFile.Truncate(0)
		_ = lockFile.Close()
	}()

	frozenDir := filepath.Join(opts.State, "frozen")
	if _, err := os.Lstat(frozenDir); errors.Is(err, os.ErrNotExist) {
		if strings.TrimSpace(opts.AcceptPlan) == "" {
			return nil, errors.New("USAGE_ERROR: pass --accept-plan ID from compare plan")
		}
		rc, pErr := resolveComparePreview(p, opts)
		if pErr != nil {
			return nil, pErr
		}
		if opts.AcceptPlan != rc.PlanID {
			return nil, fmt.Errorf("PLAN_CHANGED: --accept-plan %q does not match current compare plan %s; re-run compare plan", opts.AcceptPlan, rc.PlanID)
		}
		if err := freezeCompareState(ctx, p, opts.State, rc); err != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}

	meta, blocks, arms, err := loadFrozenCompareState(opts.State)
	if err != nil {
		return nil, err
	}
	if opts.AcceptPlan != "" && opts.AcceptPlan != meta.PlanID {
		return nil, fmt.Errorf("PLAN_CHANGED: --accept-plan %q differs from frozen compare plan %s", opts.AcceptPlan, meta.PlanID)
	}
	if opts.Spec != "" {
		if _, sErr := os.Stat(opts.Spec); sErr == nil {
			if rc, pErr := resolveComparePreview(p, opts); pErr == nil && rc.PlanID != meta.PlanID {
				return nil, fmt.Errorf("PLAN_CHANGED: %s changed since compare plan %s was frozen", opts.Spec, meta.PlanID)
			}
		}
	}

	rt, err := startCompareRuntime(ctx, p, opts.State)
	if err != nil {
		return nil, err
	}
	defer rt.Stop()

	ps, err := NewPairedSitting(PairedSittingConfig{
		Runtime:          rt,
		Area:             "compare",
		Pool:             "compare",
		RowKind:          "compare_run",
		Spec:             meta.Spec,
		Blocks:           blocks,
		Arms:             arms,
		Clock:            opts.Clock,
		WatchdogInterval: opts.WatchdogInterval,
		WatchdogTicks:    opts.WatchdogTicks,
		BoundaryHook:     opts.BoundaryHook,
		InjectStartError: opts.InjectStartError,
		BeforeAgentStart: opts.BeforeAgentStart,
	})
	if err != nil {
		return nil, err
	}
	if _, err := ps.Recover(ctx); err != nil {
		return nil, err
	}
	if strings.TrimSpace(opts.AckSkew) != "" {
		op := opts.Operator
		if op == "" {
			op = os.Getenv("USER")
			if op == "" {
				op = "operator"
			}
		}
		if err := ps.AckSkew(strings.TrimSpace(opts.AckSkew), op); err != nil {
			return nil, err
		}
	}
	outcome, runErr := ps.Run(ctx)
	if runErr != nil {
		return nil, runErr
	}
	return finalizeCompareFinished(opts.State, rt.Log, meta, outcome)
}

func finalizeCompareFinished(stateDir, ledgerDir string, meta *frozenCompareMeta, outcome *PairedRunOutcome) (Object, error) {
	alreadyFinished := false
	_, _ = ledger.Read(ledgerDir, func(rec ledger.Record) error {
		if rec.Kind == "compare_finished" {
			alreadyFinished = true
		}
		return nil
	})
	repVal, err := wire(Object{"report": outcome.Report, "dispatch": outcome.Dispatch})
	if err != nil {
		return nil, err
	}
	if !alreadyFinished {
		finRaw, _ := identity.Canonical(Object{
			"plan_id":       meta.PlanID,
			"evaluation_id": meta.EvaluationID,
			"report":        repVal["report"],
		})
		if _, err := ledger.Append(ledgerDir, []ledger.Entry{{Kind: "compare_finished", Data: finRaw}}); err != nil {
			return nil, err
		}
	}
	res := Object{
		"schema_version": 1,
		"stage":          "compare_run",
		"ready":          true,
		"issues":         []Object{},
		"state":          stateDir,
		"plan_id":        meta.PlanID,
		"evaluation_id":  meta.EvaluationID,
		"report":         repVal["report"],
		"dispatch":       repVal["dispatch"],
		"next_action":    "compare_results",
		"next_command":   []string{"hb-host", "--state", stateDir, "compare", "results"},
	}
	return wire(res)
}

// inspectReadOnlyCompare reconstructs observations and dispatcher status from
// frozen compare state and ledger without acquiring write locks or writing.
func inspectReadOnlyCompare(p *plan.Plan, stateDir string) (*frozenCompareMeta, *PairedSitting, bool, Object, error) {
	busyRun := false
	if lf, err := lockCompareState(stateDir, false); err != nil {
		if strings.HasPrefix(err.Error(), "ALREADY_RUNNING:") {
			busyRun = true
		} else {
			return nil, nil, false, nil, err
		}
	} else if lf != nil {
		_ = lf.Close()
	}

	meta, blocks, arms, err := loadFrozenCompareState(stateDir)
	if err != nil {
		return nil, nil, busyRun, nil, err
	}
	ledgerDir := filepath.Join(stateDir, "ledger")
	rt := &Runtime{
		Session: &Session{Plan: p, State: stateDir, Log: ledgerDir},
		scene:   filepath.Join(stateDir, "frozen", "scenario"),
	}
	ps, err := NewPairedSitting(PairedSittingConfig{
		Runtime: rt, Area: "compare", Pool: "compare", RowKind: "compare_run",
		Spec: meta.Spec, Blocks: blocks, Arms: arms,
	})
	if err != nil {
		return nil, nil, busyRun, nil, err
	}

	// Read-only replay of ledger events into ps without writing recovery records.
	traces := map[string]*c1BlockTrace{}
	var acks []c1AckTrace
	var committed []SlotResult
	var pendingRun Object
	usageTotals := Object{"requests": int64(0), "input_tokens": int64(0), "output_tokens": int64(0), "seconds": 0.0}

	_, err = ledger.Read(ledgerDir, func(rec ledger.Record) error {
		val, dErr := identity.Decode(rec.Data)
		if dErr != nil {
			return dErr
		}
		data, ok := val.(Object)
		if !ok {
			return nil
		}
		bid, _ := data["block_id"].(string)
		armID, _ := data["arm"].(string)
		switch rec.Kind {
		case "block_reserved":
			var acq time.Time
			if s, ok := data["acquired_at"].(string); ok {
				acq, _ = time.Parse(time.RFC3339Nano, s)
			}
			traces[bid] = &c1BlockTrace{blockID: bid, reserveSeq: rec.Seq, acquiredAt: acq, arms: map[string]*c1ArmTrace{}}
		case "block_requeued":
			delete(traces, bid)
		case "block_incomplete":
			reason, _ := data["reason"].(string)
			ps.markBlockIncomplete(bid, reason)
		case "run_started":
			if bt := traces[bid]; bt != nil {
				bt.arms[armID] = &c1ArmTrace{arm: armID}
			}
		case "agent_started":
			if bt := traces[bid]; bt != nil && bt.arms[armID] != nil {
				at := bt.arms[armID]
				at.agentStarted = true
				if s, ok := data["started_at"].(string); ok {
					at.startedAt, _ = time.Parse(time.RFC3339Nano, s)
				}
				at.startOrder = intOf(data["start_order"])
			}
		case "run_finished":
			pendingRun = data
			if u, ok := data["usage"].(Object); ok {
				r, _ := int64Of(u["requests"])
				in, _ := int64Of(u["input_tokens"])
				out, _ := int64Of(u["output_tokens"])
				usageTotals["requests"] = usageTotals["requests"].(int64) + r
				usageTotals["input_tokens"] = usageTotals["input_tokens"].(int64) + in
				usageTotals["output_tokens"] = usageTotals["output_tokens"].(int64) + out
			}
			if rr, ok := data["run_result"].(Object); ok {
				if sec, ok := practiceNumber(rr["seconds"]); ok {
					usageTotals["seconds"] = usageTotals["seconds"].(float64) + sec
				}
			}
		case "compare_run":
			if pendingRun != nil && pendingRun["run"] == data["run"] {
				committed = append(committed, SlotResult{Index: len(committed), Run: pendingRun, Exam: data})
				pendingRun = nil
			}
		case "block_settled":
			if bt := traces[bid]; bt != nil {
				bt.settled = true
			}
		case "skew_acknowledged":
			var ackAt time.Time
			if s, ok := data["at"].(string); ok {
				ackAt, _ = time.Parse(time.RFC3339Nano, s)
			}
			op, _ := data["operator"].(string)
			if op == "" {
				op = "operator"
			}
			acks = append(acks, c1AckTrace{seq: rec.Seq, blockID: bid, operator: op, at: ackAt})
		}
		return nil
	})
	if err != nil && !errors.Is(err, ledger.ErrMissing) {
		return nil, nil, busyRun, nil, err
	}

	ps.results = committed
	ackIdx := 0
	for _, b := range blocks {
		bt := traces[b.ID]
		if bt == nil {
			continue
		}
		for ackIdx < len(acks) && acks[ackIdx].seq < bt.reserveSeq {
			a := acks[ackIdx]
			ackIdx++
			if !a.at.IsZero() {
				ps.clock.SetOverride(a.at)
			}
			_ = ps.dispatcher.AckSkew(a.blockID, a.operator)
		}
		if bt.settled {
			_ = ps.replayBlockStarts(b, bt)
		}
	}
	for ackIdx < len(acks) {
		a := acks[ackIdx]
		ackIdx++
		if !a.at.IsZero() {
			ps.clock.SetOverride(a.at)
		}
		_ = ps.dispatcher.AckSkew(a.blockID, a.operator)
	}
	ps.clock.ClearOverride()
	return meta, ps, busyRun, usageTotals, nil
}

func statusCompare(p *plan.Plan, opts CompareOptions) (Object, error) {
	meta, ps, busyRun, usageTotals, err := inspectReadOnlyCompare(p, opts.State)
	if err != nil {
		return nil, err
	}
	obs, disp, err := ps.Observations()
	if err != nil {
		return nil, err
	}
	plannedSlots := exam.PlannedSlots(meta.Spec)
	settledSlots := 0
	for _, o := range obs {
		if o.Attempt == 1 && o.ExecutionStatus != "not_started" {
			settledSlots++
		}
	}
	stage := "running"
	nextAction := "compare_run"
	nextCmd := []string{"hb-host", "--state", opts.State, "compare", "run", "--accept-plan", meta.PlanID}
	switch {
	case disp.ProtocolFailed:
		stage = "protocol_failed"
		nextAction = "compare_results"
		nextCmd = []string{"hb-host", "--state", opts.State, "compare", "results"}
	case disp.Paused:
		stage = "paused"
		nextAction = "ack_skew"
		ackBlock := ""
		if len(disp.PendingAcks) > 0 {
			ackBlock = disp.PendingAcks[0]
		}
		nextCmd = []string{"hb-host", "--state", opts.State, "compare", "run", "--accept-plan", meta.PlanID, "--ack-skew", ackBlock}
	case len(ps.incompleteBlocks) > 0:
		stage = "incomplete"
		nextAction = "compare_results"
		nextCmd = []string{"hb-host", "--state", opts.State, "compare", "results"}
	case settledSlots == plannedSlots:
		stage = "finished"
		nextAction = "compare_results"
		nextCmd = []string{"hb-host", "--state", opts.State, "compare", "results"}
	case !busyRun:
		stage = "interrupted"
	}

	remainingBudget := Object{}
	if maxTot, ok := meta.Budget["max_total"].(map[string]any); ok {
		for k, v := range maxTot {
			if capVal, okC := int64Of(v); okC {
				usedVal, _ := int64Of(usageTotals[k])
				remainingBudget[k] = max(int64(0), capVal-usedVal)
			}
		}
	}
	res := Object{
		"schema_version":    1,
		"stage":             stage,
		"ready":             true,
		"busy":              busyRun,
		"issues":            []Object{},
		"state":             opts.State,
		"plan_id":           meta.PlanID,
		"evaluation_id":     meta.EvaluationID,
		"planned_slots":     plannedSlots,
		"settled_slots":     settledSlots,
		"remaining_slots":   max(0, plannedSlots-settledSlots),
		"incomplete_blocks": ps.incompleteBlocks,
		"usage":             usageTotals,
		"remaining_budget":  remainingBudget,
		"dispatch":          disp,
		"next_action":       nextAction,
		"next_command":      nextCmd,
	}
	return wire(res)
}

func resultsCompare(p *plan.Plan, opts CompareOptions) (Object, error) {
	if opts.Format != "" && opts.Format != "json" && opts.Format != "jsonl" {
		return nil, fmt.Errorf("USAGE_ERROR: unsupported --format %q; use json or jsonl", opts.Format)
	}
	meta, ps, _, usageTotals, err := inspectReadOnlyCompare(p, opts.State)
	if err != nil {
		return nil, err
	}
	if opts.Format == "jsonl" {
		raw, err := ps.FormatJSONL()
		if err != nil {
			return nil, err
		}
		return Object{
			"schema_version": 1,
			"stage":          "compare_results",
			"ready":          true,
			"format":         "jsonl",
			"jsonl":          string(raw),
		}, nil
	}
	rep, err := ps.Summarize()
	if err != nil {
		return nil, err
	}
	_, disp, _ := ps.Observations()
	res := Object{
		"schema_version":    1,
		"stage":             "compare_results",
		"ready":             true,
		"issues":            []Object{},
		"state":             opts.State,
		"plan_id":           meta.PlanID,
		"evaluation_id":     meta.EvaluationID,
		"incomplete_blocks": ps.incompleteBlocks,
		"usage":             usageTotals,
		"report":            rep,
		"dispatch":          disp,
		"next_action":       "done",
	}
	return wire(res)
}
