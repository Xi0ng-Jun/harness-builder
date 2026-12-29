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
	Spec       string // comparisons.toml path or sealed study root / deliveries/manifest.json
	Split      string // optional split override ("practice" | "replay") when reading a sealed study manifest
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
	SpecFileDigest string
	Split          string
	Spec           exam.Spec
	Blocks         []exam.Block
	Arms           map[string]PairedArmSpec
	ArmOrder       []string
	SolverSpecs    map[string]*benchmarkSolverSpec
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
	if err := verifyIfInsideStudyVersions(real); err != nil {
		return "", err
	}
	return real, nil
}

func verifyConformanceProofDirs(pack *benchmark.Pack, confOpts benchmark.ConformanceOptions, requireConformance bool, packDisplay string, candidateDirs ...string) error {
	if pack == nil {
		return errors.New("PACK_INVALID: benchmark pack is not loaded")
	}
	seen := map[string]bool{}
	for _, dir := range candidateDirs {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		clean := filepath.Clean(dir)
		if seen[clean] {
			continue
		}
		seen[clean] = true
		rep, err := benchmark.VerifyProof(clean, pack, confOpts)
		if err != nil && errors.Is(err, os.ErrNotExist) {
			continue
		}
		if rep == nil && err != nil {
			return err
		}
		if rep != nil {
			if !rep.InfraOK {
				return errors.New("CONFORMANCE_INFRA_ERROR: stored conformance proof recorded an adapter or oracle infrastructure failure; fix the adapter and re-run hb-host bench check --conformance all.")
			}
			if rep.Status == benchmark.ConformanceMismatch {
				return errors.New("CONFORMANCE_MISMATCH: stored conformance proof shows scorer and independent oracle diverged; resolve the mismatch and re-run hb-host bench check --conformance all.")
			}
			if rep.Status == benchmark.ConformanceVerified && err == nil {
				return nil
			}
		}
	}
	if requireConformance {
		if packDisplay == "" {
			packDisplay = pack.Root
		}
		return fmt.Errorf("CONFORMANCE_REQUIRED: verified conformance proof matching current verifier environment is required; run hb-host bench check --pack %s --conformance all.", packDisplay)
	}
	return nil
}

func verifyLiveBenchmarkConformance(p *plan.Plan) error {
	if p == nil || !p.IsBenchmark() {
		return nil
	}
	if err := p.CheckBenchmarkConformance(); err != nil {
		return err
	}
	pack := p.Project.Pack
	if pack == nil {
		return errors.New("PACK_INVALID: benchmark pack is not loaded")
	}
	confOpts, err := p.VerifierConformanceOptions()
	if err != nil {
		return err
	}
	req, _ := p.Inputs["require_conformance"].(bool)
	if !req && p.Project.Benchmark != nil && pack.Manifest != nil {
		req = p.Project.Benchmark.RequireConformance || pack.Manifest.Source == "adapted"
	}
	packRel := ""
	if p.Project.Benchmark != nil {
		packRel = filepath.Clean(p.Project.Benchmark.Pack)
		if filepath.Base(packRel) == benchmark.LockFile {
			packRel = filepath.Dir(packRel)
		}
	}
	return verifyConformanceProofDirs(pack, confOpts, req, packRel,
		filepath.Join(p.Project.Root, "proofs"),
		filepath.Join(p.Project.Root, ".hb", "proofs"),
		filepath.Join(filepath.Dir(pack.Root), "proofs"),
		confOpts.ProofDir,
	)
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
	if err := verifyLiveBenchmarkConformance(p); err != nil {
		return nil, err
	}
	pack := p.Project.Pack
	cmpSpec, specReal, err := loadCompareSpecOrSealedStudy(p, opts)
	if err != nil {
		return nil, err
	}
	specFileDigest, err := identity.File(specReal)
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
		if !allowDerivedReplayPack(pack, "compare") {
			return nil, errors.New("REPLAY_UNAUTHORIZED: split = \"replay\" requires an unblinded derived replay pack (scope = \"replay\", previously_used = true, blind = false)")
		}
		for _, t := range pack.Lock.Tasks {
			tasks = append(tasks, t.ID)
		}
	default:
		return nil, fmt.Errorf("COMPARISON_INVALID: unsupported split %q; compare only permits non-blind practice or replay (never reserved)", cmpSpec.Split)
	}
	if len(tasks) == 0 {
		return nil, fmt.Errorf("COMPARISON_INVALID: no tasks available in split %q", cmpSpec.Split)
	}

	probeRt := &Runtime{Session: &Session{Plan: p}}
	arms := make(map[string]PairedArmSpec, len(cmpSpec.Arms))
	solverSpecs := make(map[string]*benchmarkSolverSpec, len(cmpSpec.Arms))
	armOrder := make([]string, 0, len(cmpSpec.Arms))
	armsCanon := make([]any, 0, len(cmpSpec.Arms))
	for _, a := range cmpSpec.Arms {
		sSpec, err := probeRt.resolveBenchmarkSolverSpec(a.Product, "")
		if err != nil {
			return nil, err
		}
		solverSpecs[a.ID] = sSpec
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
	return finalizeComparePreview(p, opts, cmpSpec.Split, evalID, schedDigest, specFileDigest, examSpec, blocks, arms, solverSpecs, armOrder, armsCanon, compsCanon)
}

func finalizeComparePreview(
	p *plan.Plan, opts CompareOptions, split, evalID, schedDigest, specFileDigest string,
	examSpec exam.Spec, blocks []exam.Block, arms map[string]PairedArmSpec, solverSpecs map[string]*benchmarkSolverSpec, armOrder []string,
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
	nextCmd := []string{"hb-host", "--state", opts.State, "compare", "run", "--spec", opts.Spec}
	if splitFlag := strings.TrimSpace(opts.Split); splitFlag != "" {
		nextCmd = append(nextCmd, "--split", splitFlag)
	}
	nextCmd = append(nextCmd, "--accept-plan", planID)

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
	if split == benchmark.SplitReplay {
		preview["blind"] = false
		preview["previously_used"] = true
	}
	wPreview, err := wire(preview)
	if err != nil {
		return nil, err
	}
	return &resolvedComparePlan{
		PlanID:         planID,
		EvaluationID:   evalID,
		ScheduleDigest: schedDigest,
		SpecFileDigest: specFileDigest,
		Split:          split,
		Spec:           examSpec,
		Blocks:         blocks,
		Arms:           arms,
		ArmOrder:       armOrder,
		SolverSpecs:    solverSpecs,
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
	Schema         int                             `json:"schema"`
	PlanID         string                          `json:"plan_id"`
	ConditionID    string                          `json:"condition_id,omitempty"`
	SpecFileDigest string                          `json:"spec_file_digest,omitempty"`
	EvaluationID   string                          `json:"evaluation_id"`
	ScheduleDigest string                          `json:"schedule_digest"`
	PackID         string                          `json:"pack_id"`
	Split          string                          `json:"split"`
	Spec           exam.Spec                       `json:"spec"`
	Arms           []PairedArmSpec                 `json:"arms"`
	Budget         map[string]any                  `json:"budget"`
	RunSeconds     float64                         `json:"run_seconds,omitempty"`
	ScoreSeconds   float64                         `json:"score_seconds,omitempty"`
	RunBudget      map[string]int64                `json:"run_budget,omitempty"`
	Roles          map[string]any                  `json:"roles,omitempty"`
	SolverSpecs    map[string]*benchmarkSolverSpec `json:"solver_specs,omitempty"`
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
			if sSpec.BaseProduct == "hb-file-program" || sSpec.BaseProduct == "" {
				// Stage ONLY declared Agent.Runtime + Agent.Files (never copy project root or packs!).
				if _, stErr := p.StageAgentRuntime(filepath.Join(stage, "products", arm.Product, "runtime")); stErr != nil {
					return stErr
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
	if err := os.WriteFile(filepath.Join(stage, "schedule.json"), append(schedBytes, '\n'), 0o600); err != nil {
		return err
	}
	budgetMap, _ := rc.Preview["budget"].(Object)
	condID, _ := p.Inputs["condition_id"].(string)
	runSecs, _ := p.Inputs["limits"].(Object)["run_seconds"].(float64)
	rolesMap, _ := p.Inputs["runtime"].(Object)
	runBudgetCopy := map[string]int64{}
	for k, v := range p.Project.Limits.RunBudget {
		runBudgetCopy[k] = v
	}
	meta := frozenCompareMeta{
		Schema: 1, PlanID: rc.PlanID, ConditionID: condID, SpecFileDigest: rc.SpecFileDigest,
		EvaluationID: rc.EvaluationID, ScheduleDigest: rc.ScheduleDigest, PackID: verifiedPack.Lock.PackID,
		Split: rc.Split, Spec: rc.Spec, Arms: armList, Budget: budgetMap,
		RunSeconds: runSecs, ScoreSeconds: p.Project.Limits.ScoreSeconds,
		RunBudget: runBudgetCopy, Roles: rolesMap, SolverSpecs: rc.SolverSpecs,
	}
	metaRaw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stage, "spec.json"), append(metaRaw, '\n'), 0o600); err != nil {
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

func startCompareRuntime(ctx context.Context, p *plan.Plan, stateDir string, meta *frozenCompareMeta) (*Runtime, error) {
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
	if meta != nil {
		if maxTot, ok := meta.Budget["max_total"].(map[string]any); ok && len(maxTot) > 0 {
			caps := gateway.Caps{}
			for k, v := range maxTot {
				if capVal, okC := int64Of(v); okC && capVal > 0 {
					caps[k] = capVal
				}
			}
			if len(caps) > 0 {
				g.SetCaps("compare", caps)
			}
		}
	}
	var settledReqs, settledIn, settledOut int64
	ledgerDir := filepath.Join(stateDir, "ledger")
	_, err = ledger.Read(ledgerDir, func(rec ledger.Record) error {
		if rec.Kind != "run_finished" {
			return nil
		}
		var row struct {
			Pool  string
			Usage struct {
				Requests     int64 `json:"requests"`
				InputTokens  int64 `json:"input_tokens"`
				OutputTokens int64 `json:"output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(rec.Data, &row) == nil && row.Pool == "compare" {
			settledReqs += row.Usage.Requests
			settledIn += row.Usage.InputTokens
			settledOut += row.Usage.OutputTokens
		}
		return nil
	})
	if err != nil && !errors.Is(err, ledger.ErrMissing) {
		cancel()
		return nil, err
	}
	poolUsage := g.PoolUsage("compare")
	gotReqs, _ := poolUsage["requests"].(int64)
	gotIn, _ := poolUsage["input_tokens"].(int64)
	gotOut, _ := poolUsage["output_tokens"].(int64)
	if gotReqs < settledReqs || gotIn < settledIn || gotOut < settledOut {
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
	if err := verifyLiveBenchmarkConformance(p); err != nil {
		return nil, err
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
	if meta.ConditionID != "" && fmt.Sprint(p.Inputs["condition_id"]) != meta.ConditionID {
		return nil, fmt.Errorf("PLAN_CHANGED: project configuration changed since compare plan %s was frozen", meta.PlanID)
	}
	if strings.TrimSpace(opts.Spec) != "" {
		specReal, rErr := resolveCompareSpecFilePath(opts.Spec)
		if rErr != nil {
			return nil, fmt.Errorf("COMPARISON_INVALID: %w", rErr)
		}
		specDigest, fErr := identity.File(specReal)
		if fErr != nil {
			return nil, fmt.Errorf("PLAN_CHANGED: %s is unreadable or missing: %w", opts.Spec, fErr)
		}
		if meta.SpecFileDigest != "" && specDigest != meta.SpecFileDigest {
			return nil, fmt.Errorf("PLAN_CHANGED: %s changed since compare plan %s was frozen", opts.Spec, meta.PlanID)
		}
	}

	rt, err := startCompareRuntime(ctx, p, opts.State, meta)
	if err != nil {
		return nil, err
	}
	defer rt.Stop()

	ps, err := NewPairedSitting(PairedSittingConfig{
		Runtime:            rt,
		Area:               "compare",
		Pool:               "compare",
		RowKind:            "compare_run",
		Spec:               meta.Spec,
		Blocks:             blocks,
		Arms:               arms,
		PinnedRunSeconds:   meta.RunSeconds,
		PinnedScoreSeconds: meta.ScoreSeconds,
		PinnedRunBudget:    meta.RunBudget,
		PinnedSolverSpecs:  meta.SolverSpecs,
		Clock:              opts.Clock,
		WatchdogInterval:   opts.WatchdogInterval,
		WatchdogTicks:      opts.WatchdogTicks,
		BoundaryHook:       opts.BoundaryHook,
		InjectStartError:   opts.InjectStartError,
		BeforeAgentStart:   opts.BeforeAgentStart,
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
		PinnedRunSeconds:   meta.RunSeconds,
		PinnedScoreSeconds: meta.ScoreSeconds,
		PinnedRunBudget:    meta.RunBudget,
		PinnedSolverSpecs:  meta.SolverSpecs,
	})
	if err != nil {
		return nil, nil, busyRun, nil, err
	}
	usageTotals, err := ps.ReplayReadOnly()
	if err != nil {
		return nil, nil, busyRun, nil, err
	}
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
		if o.Attempt == 1 && o.ExecutionStatus == "completed" {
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
	if meta.Split == benchmark.SplitReplay {
		res["blind"] = false
		res["previously_used"] = true
	}
	return wire(res)
}

func resolveCompareSpecFilePath(rawSpec string) (string, error) {
	real, err := resolveRealAllowMissing(rawSpec)
	if err != nil {
		return "", err
	}
	if info, sErr := os.Lstat(real); sErr == nil && info.IsDir() {
		cand := filepath.Join(real, "deliveries", "manifest.json")
		if mInfo, mErr := os.Lstat(cand); mErr == nil && mInfo.Mode().IsRegular() {
			return cand, nil
		}
		return "", fmt.Errorf("study directory %s is not sealed or has no deliveries/manifest.json", rawSpec)
	}
	return real, nil
}

func verifyIfInsideStudyVersions(realArmDir string) error {
	versionsDir := filepath.Dir(realArmDir)
	harnessDir := filepath.Dir(versionsDir)
	if filepath.Base(versionsDir) != "versions" || filepath.Base(harnessDir) != "harness" {
		return nil
	}
	studyRoot := filepath.Dir(harnessDir)
	if _, err := os.Lstat(filepath.Join(studyRoot, "deliveries", "manifest.json")); err != nil {
		return nil
	}
	_, err := verifySealedStudyDeliveries(studyRoot)
	return err
}

func verifySealedStudyDeliveries(studyRoot string) (Object, error) {
	h, err := studySession(nil, studyRoot).studyLog()
	if err != nil {
		return nil, fmt.Errorf("PLAN_CHANGED: unreadable sealed study ledger: %w", err)
	}
	reg, sealed := h.last["study_registered"], h.last["study_sealed"]
	if reg == nil || sealed == nil || sealed["registration"] != reg["plan_id"] {
		return nil, errors.New("COMPARISON_INVALID: study must be sealed before reading its delivery manifest")
	}
	manifestPath := filepath.Join(studyRoot, "deliveries", "manifest.json")
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("PLAN_CHANGED: missing sealed study delivery manifest: %w", err)
	}
	val, err := identity.Decode(raw)
	manifest, ok := val.(Object)
	if err != nil || !ok || manifest["kind"] != "study_delivery_manifest" {
		return nil, errors.New("PLAN_CHANGED: invalid sealed study delivery manifest")
	}
	start, _ := sealed["start"].(Object)
	if !sameStudy(manifest["deliveries"], sealed["deliveries"]) || (start != nil && !sameStudy(manifest["comparisons"], start["comparisons"])) {
		return nil, errors.New("PLAN_CHANGED: sealed study delivery manifest disagrees with study ledger")
	}
	delivList, _ := manifest["deliveries"].([]any)
	for _, item := range delivList {
		d, _ := item.(Object)
		if d["delivered"] != true {
			continue
		}
		ver, _ := d["version"].(string)
		wantHash, _ := d["hash"].(string)
		relDir, _ := d["harness_dir"].(string)
		absDir := filepath.Join(studyRoot, filepath.FromSlash(relDir))
		gotHash, tErr := identity.Tree(absDir)
		if tErr != nil || gotHash != wantHash || !validMeta(absDir, ver, wantHash) {
			return nil, fmt.Errorf("PLAN_CHANGED: sealed study version %s (%s) tampered after seal", ver, d["id"])
		}
	}
	return manifest, nil
}

func loadCompareSpecOrSealedStudy(p *plan.Plan, opts CompareOptions) (*benchmark.ComparisonSpec, string, error) {
	specReal, err := resolveCompareSpecFilePath(opts.Spec)
	if err != nil {
		return nil, "", fmt.Errorf("COMPARISON_INVALID: %w", err)
	}
	if strings.HasSuffix(strings.ToLower(specReal), ".json") {
		raw, rErr := os.ReadFile(specReal)
		if rErr != nil {
			return nil, "", fmt.Errorf("COMPARISON_INVALID: %w", rErr)
		}
		val, dErr := identity.Decode(raw)
		if obj, ok := val.(Object); dErr == nil && ok && obj["kind"] == "study_delivery_manifest" {
			studyRoot := filepath.Dir(filepath.Dir(specReal))
			manifest, vErr := verifySealedStudyDeliveries(studyRoot)
			if vErr != nil {
				return nil, "", vErr
			}
			split := strings.TrimSpace(opts.Split)
			if split == "" {
				if p != nil && p.Project != nil && allowDerivedReplayPack(p.Project.Pack, "compare") {
					split = benchmark.SplitReplay
				} else {
					split = benchmark.SplitPractice
				}
			}
			if split == benchmark.SplitReserved {
				return nil, "", errors.New("RESERVED_FORBIDDEN: compare cannot access reserved tasks from a sealed study; only practice or authorized replay packs are permitted")
			}
			if split != benchmark.SplitPractice && split != benchmark.SplitReplay {
				return nil, "", fmt.Errorf("COMPARISON_INVALID: unsupported split %q", split)
			}
			prod, _ := manifest["product"].(string)
			if prod == "" {
				prod = benchmarkDefaultSolverProductID(p)
			}
			byID := map[string]string{}
			for _, item := range manifest["deliveries"].([]any) {
				d := item.(Object)
				if d["delivered"] == true {
					id, _ := d["id"].(string)
					rel, _ := d["harness_dir"].(string)
					byID[id] = filepath.Join(studyRoot, filepath.FromSlash(rel))
				}
			}
			rawComps, _ := manifest["comparisons"].([]any)
			if len(rawComps) == 0 {
				return nil, "", errors.New("COMPARISON_INVALID: sealed study has no complete delivered pairs to compare")
			}
			var arms []benchmark.Arm
			seenArm := map[string]bool{}
			var comps []benchmark.Comparison
			for _, rc := range rawComps {
				co := rc.(Object)
				cid, _ := co["id"].(string)
				cpool, _ := co["pool"].(string)
				var cArms []string
				for _, ra := range co["arms"].([]any) {
					aid := fmt.Sprint(ra)
					cArms = append(cArms, aid)
					if !seenArm[aid] {
						hDir, ok := byID[aid]
						if !ok {
							return nil, "", fmt.Errorf("COMPARISON_INVALID: sealed study comparison %s references missing arm %s", cid, aid)
						}
						seenArm[aid] = true
						arms = append(arms, benchmark.Arm{ID: aid, Product: prod, Harness: hDir, HarnessPath: hDir})
					}
				}
				comps = append(comps, benchmark.Comparison{ID: cid, Pool: cpool, Arms: cArms})
			}
			return &benchmark.ComparisonSpec{Split: split, Arms: arms, Comparisons: comps}, specReal, nil
		}
	}
	cmpSpec, err := benchmark.LoadComparisonSpec(opts.Spec)
	if err != nil {
		return nil, "", err
	}
	if opts.Split != "" && opts.Split != cmpSpec.Split {
		return nil, "", fmt.Errorf("COMPARISON_INVALID: Split %q disagrees with spec split %q", opts.Split, cmpSpec.Split)
	}
	return cmpSpec, specReal, nil
}
