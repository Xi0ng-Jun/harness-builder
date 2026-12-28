package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"syscall"

	"harness-builder/internal/exam"
	"harness-builder/internal/gateway"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

// Pack is the exam domain's frozen copy of a complete project, holdout tasks
// and private grading data included. Only the exam server constructs packs;
// development sessions never hold one and their runtimes refuse holdout tasks.
type Pack struct {
	Dir      string
	Plan     *plan.Plan
	Binding  Object
	snapshot string
}

var sittingName = regexp.MustCompile(`^s[0-9]{6}$`)

func writable(root string) {
	filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if err == nil && e.IsDir() {
			return os.Chmod(path, 0700)
		}
		return err
	})
}

// CreatePack freezes p into dir, which must not exist yet. The pack is
// published atomically so a failed import never leaves a partial pack.
func CreatePack(ctx context.Context, p *plan.Plan, dir, version string) (*Pack, error) {
	if !filepath.IsAbs(dir) {
		return nil, errors.New("pack directory must be absolute")
	}
	if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("pack already exists")
	}
	binding, err := p.ExamBinding()
	if err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(dir), ".pack-")
	if err != nil {
		return nil, err
	}
	defer func() {
		writable(tmp)
		os.RemoveAll(tmp)
	}()
	s := &Session{Plan: p, State: tmp, Log: filepath.Join(tmp, "ledger")}
	if err = os.Mkdir(s.Log, 0700); err != nil {
		return nil, err
	}
	reg := Object{"plan_id": p.ID, "inputs": p.Inputs, "binding": binding["digest"], "tasks": p.Project.Tasks.Exam, "practice": p.Project.Tasks.Practice, "project": p.Project.Root}
	if err = s.append(event{"pack_registered", reg}); err != nil {
		return nil, err
	}
	if s.snapshot, err = p.FreezePack(ctx, tmp); err != nil {
		return nil, err
	}
	if err = s.initializeAt(version, dir); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	if err = os.Rename(tmp, dir); err != nil {
		return nil, err
	}
	return OpenPack(p, dir)
}

// OpenPack binds a re-resolved owner plan to an existing pack. Any change to
// the project after packing changes the plan ID and is refused.
func OpenPack(p *plan.Plan, dir string) (*Pack, error) {
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
		return nil, errors.New("pack unavailable or linked")
	}
	var reg struct {
		PlanID  string `json:"plan_id"`
		Binding string
	}
	snapshot, first := "", true
	_, err := ledger.Read(filepath.Join(dir, "ledger"), func(r ledger.Record) error {
		switch {
		case first:
			first = false
			if r.Kind != "pack_registered" || json.Unmarshal(r.Data, &reg) != nil {
				return errors.New("not an exam pack")
			}
		case r.Kind == "evaluation_frozen":
			var v struct {
				Hash string `json:"snapshot_hash"`
			}
			if snapshot != "" || json.Unmarshal(r.Data, &v) != nil || len(v.Hash) != 64 {
				return errors.New("invalid pack snapshot record")
			}
			snapshot = v.Hash
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	binding, err := p.ExamBinding()
	if err != nil {
		return nil, err
	}
	if reg.PlanID != p.ID || reg.Binding != binding["digest"] || snapshot == "" {
		return nil, errors.New("PACK_CHANGED: the owner project no longer matches this pack")
	}
	s := &Session{Plan: p, State: dir, Log: filepath.Join(dir, "ledger"), snapshot: snapshot}
	if err = s.verifySnapshot(); err != nil {
		return nil, fmt.Errorf("pack snapshot: %w", err)
	}
	return &Pack{Dir: dir, Plan: p, Binding: binding, snapshot: snapshot}, nil
}

// ScenarioHash identifies the frozen grading scenario used for every sitting.
func (pk *Pack) ScenarioHash() (string, error) {
	return identity.Tree(filepath.Join(pk.Dir, "frozen/scenario"))
}

// Sitting is one exam over the pack, with its own ledger, gateway log and runs.
type Sitting struct {
	*Runtime
	Name string
}

// OpenSitting takes the sitting's exclusive locks and starts a private
// gateway whose exam pool cannot be refreshed by restarting the server.
func (pk *Pack) OpenSitting(ctx context.Context, name string) (*Sitting, error) {
	if !sittingName.MatchString(name) {
		return nil, errors.New("invalid sitting name")
	}
	root := filepath.Join(pk.Dir, "sittings")
	if err := os.Mkdir(root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	state := filepath.Join(root, name)
	if err := os.Mkdir(state, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if real, err := filepath.EvalSymlinks(state); err != nil || real != state {
		return nil, errors.New("invalid sitting directory")
	}
	s := &Session{Plan: pk.Plan, State: state, Log: filepath.Join(state, "ledger"), snapshot: pk.snapshot}
	if err := os.Mkdir(s.Log, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := s.lock(true); err != nil {
		return nil, err
	}
	r, err := s.startExamGateway(ctx, filepath.Join(pk.Dir, "frozen/scenario"))
	if err != nil {
		s.Close()
		return nil, err
	}
	r.examDomain = true
	return &Sitting{Runtime: r, Name: name}, nil
}

func (st *Sitting) Close() {
	st.Runtime.Stop()
	st.Session.Close()
}

func (s *Session) startExamGateway(ctx context.Context, scene string) (*Runtime, error) {
	cfg, err := endpoints(s.Plan.Project.Station.Models)
	if err != nil {
		return nil, err
	}
	cfg.Log = filepath.Join(s.State, "model-requests.jsonl")
	if info, err := os.Lstat(cfg.Log); err == nil {
		if !info.Mode().IsRegular() || info.Sys().(*syscall.Stat_t).Nlink != 1 {
			return nil, errors.New("invalid usage log")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	cfg.Lifetime = ctx
	g, err := gateway.New(cfg)
	if err != nil {
		cancel()
		return nil, err
	}
	var settled, settledIn, settledOut int64
	if _, err = ledger.Read(s.Log, func(r ledger.Record) error {
		if r.Kind != "run_finished" && r.Kind != "run_aborted" {
			return nil
		}
		var v struct {
			Pool  string
			Usage struct {
				Requests     int64 `json:"requests"`
				InputTokens  int64 `json:"input_tokens"`
				OutputTokens int64 `json:"output_tokens"`
			}
		}
		if err := json.Unmarshal(r.Data, &v); err != nil {
			return err
		}
		if v.Pool == "exam" {
			settled += v.Usage.Requests
			settledIn += v.Usage.InputTokens
			settledOut += v.Usage.OutputTokens
		}
		return nil
	}); err != nil && !errors.Is(err, ledger.ErrMissing) {
		cancel()
		return nil, err
	}
	// A restarted server must not forget settled exam usage.
	pu := g.PoolUsage("exam")
	if pu["requests"].(int64) < settled || pu["input_tokens"].(int64) < settledIn || pu["output_tokens"].(int64) < settledOut {
		cancel()
		return nil, errors.New("model request log is missing settled exam usage")
	}
	url, err := g.Start()
	if err != nil {
		cancel()
		return nil, err
	}
	stopping, stopWork := context.WithCancel(context.Background())
	return &Runtime{Session: s, ctx: ctx, cancel: cancel, proxy: g, url: url, scene: scene, stopping: stopping, stopWork: stopWork}, nil
}

func benchmarkBlockIDForTask(comp string, repeat int, task, arm string, paired bool) string {
	id := fmt.Sprintf("%s/r%d/%s", comp, repeat, task)
	if !paired && arm != "" {
		id += "/" + arm
	}
	return id
}

// DisclosedBenchmarkSlot strips all free-text error/stderr/reason fields and
// private group names, and translates real reserved task IDs and block IDs back
// to opaque aliases before a slot result leaves the exam domain.
func DisclosedBenchmarkSlot(run, examRow Object, realToAlias map[string]string, paired bool) (Object, Object) {
	runClean := Disclosed(run)
	for _, subKey := range []string{"run_result", "score_result"} {
		if sub, ok := runClean[subKey].(Object); ok {
			cp := maps.Clone(sub)
			if cp["error"] != nil {
				cp["error"] = "redacted"
			}
			runClean[subKey] = cp
		}
	}
	realTask, _ := runClean["task"].(string)
	if realTask == "" {
		realTask, _ = examRow["task"].(string)
	}
	alias := realToAlias[realTask]
	if alias == "" {
		alias = realTask
	}
	comp := practiceText(examRow, "comparison")
	if comp == "" {
		comp = practiceText(runClean, "comparison")
	}
	rep := intOf(examRow["repeat"])
	if rep < 1 {
		rep = intOf(runClean["repeat"])
	}
	arm := practiceText(examRow, "arm")
	if arm == "" {
		arm = practiceText(runClean, "arm")
	}
	aliasBlockID := benchmarkBlockIDForTask(comp, rep, alias, arm, paired)

	runClean["task"] = alias
	if runClean["block_id"] != nil {
		runClean["block_id"] = aliasBlockID
	}

	examClean := maps.Clone(examRow)
	examClean["task"] = alias
	examClean["block_id"] = aliasBlockID
	examClean["task_group"] = ""
	examClean["group"] = ""
	examClean["reason"] = nil
	return runClean, examClean
}

func (st *Sitting) buildBenchmarkRealSchedule(aliasStart Object, aliasToReal map[string]string, objects map[string]string) (exam.Spec, []exam.Block, map[string]PairedArmSpec, bool, error) {
	aliasSpec, aliasBlocks, err := ReconstructBenchmarkExamSpec(aliasStart)
	if err != nil {
		return exam.Spec{}, nil, nil, false, err
	}
	paired := aliasSpec.Protocol.Schedule == "paired"
	realTasks := make([]string, len(aliasSpec.Tasks))
	for i, al := range aliasSpec.Tasks {
		realID := aliasToReal[al]
		if realID == "" {
			return exam.Spec{}, nil, nil, false, fmt.Errorf("unknown task alias %q", al)
		}
		realTasks[i] = realID
	}
	realSpec := aliasSpec
	realSpec.Tasks = realTasks
	realSpec.TaskGroups = nil

	realBlocks := make([]exam.Block, len(aliasBlocks))
	for i, b := range aliasBlocks {
		realID := aliasToReal[b.Task]
		rb := b
		rb.Task = realID
		arm := ""
		if len(b.OrderedArms) == 1 {
			arm = b.OrderedArms[0]
		}
		rb.ID = benchmarkBlockIDForTask(b.Comparison, b.Repeat, realID, arm, paired)
		realBlocks[i] = rb
	}

	scheduledArms, _ := benchmarkScheduledArmFilter(aliasStart)
	prodID := benchmarkDefaultSolverProductID(st.Plan)
	armsMap := map[string]PairedArmSpec{}
	rawObjs, _ := aliasStart["objects"].([]any)
	for _, item := range rawObjs {
		obj, _ := item.(Object)
		name := practiceText(obj, "name")
		if scheduledArms[name] == 0 {
			continue
		}
		armsMap[name] = PairedArmSpec{
			ID:          name,
			Product:     prodID,
			Version:     practiceText(obj, "version"),
			HarnessDir:  objects[name],
			HarnessHash: practiceText(obj, "hash"),
			NoModel:     obj["model"] == false,
		}
	}
	return realSpec, realBlocks, armsMap, paired, nil
}

// SitBenchmark runs or resumes a benchmark paired sitting inside the exam
// domain using G6's PairedSitting scheduler and C1 crash recovery.
func (st *Sitting) SitBenchmark(
	ctx context.Context, realStart, aliasStart Object,
	aliasToReal, realToAlias map[string]string,
	objects map[string]string, since int, emit func(SlotResult) error,
) (Object, error) {
	area, err := sittingAreaFor(realStart)
	if err != nil {
		return nil, err
	}
	state, err := st.read()
	if err != nil {
		return nil, err
	}
	if state.Start == nil {
		if err = st.append(event{"exam_started", realStart}); err != nil {
			return nil, err
		}
	} else if !sameStudy(state.Start, realStart) {
		return nil, errors.New("EXAM_CHANGED: cannot change a sitting in progress")
	} else if state.Final == nil {
		if err = st.append(event{"exam_continued", Object{"exam": realStart["exam"]}}); err != nil {
			return nil, err
		}
	}
	if state.Final != nil {
		for _, r := range state.Results[min(since, len(state.Results)):] {
			if err = emit(r); err != nil {
				return nil, err
			}
		}
		return state.Final, nil
	}

	versions, err := st.objectVersions(realStart, objects)
	if err != nil {
		return nil, err
	}
	if ch := st.changed(versions); len(ch) > 0 {
		reason := fmt.Sprintf("harness folders changed since exam %v began: %v", realStart["exam"], ch[0])
		return nil, errors.Join(errors.New("EXAM_CHANGED: "+reason), st.append(event{"exam_refused", Object{"reason": reason}}))
	}

	realSpec, realBlocks, armsMap, paired, err := st.buildBenchmarkRealSchedule(aliasStart, aliasToReal, objects)
	if err != nil {
		return nil, err
	}
	outcome, err := st.SitPaired(ctx, PairedSittingConfig{
		Runtime: st.Runtime,
		Area:    area,
		Pool:    "exam",
		RowKind: "exam_run",
		ExamID:  practiceText(realStart, "exam"),
		Spec:    realSpec,
		Blocks:  realBlocks,
		Arms:    armsMap,
		Since:   since,
		Emit:    emit,
	})
	if err != nil {
		return nil, err
	}
	return st.finishBenchmarkSitting("exam_finished", aliasStart, versions, outcome.Results, realToAlias, paired, outcome.Dispatch.ProtocolFailed)
}

// CloseBenchmarkExam closes an interrupted benchmark sitting over its recorded slots.
func (st *Sitting) CloseBenchmarkExam(
	ctx context.Context, aliasStart Object,
	aliasToReal, realToAlias map[string]string, objects map[string]string,
) (Object, []SlotResult, error) {
	state, err := st.read()
	if err != nil {
		return nil, nil, err
	}
	if state.Start == nil {
		return nil, nil, errors.New("NOT_FOUND: no sitting to close")
	}
	if state.Final != nil {
		return state.Final, state.Results, nil
	}
	versions, err := st.objectVersions(state.Start, objects)
	if err != nil {
		return nil, nil, err
	}
	area, err := sittingAreaFor(state.Start)
	if err != nil {
		return nil, nil, err
	}
	realSpec, realBlocks, armsMap, paired, err := st.buildBenchmarkRealSchedule(aliasStart, aliasToReal, objects)
	if err != nil {
		return nil, nil, err
	}
	ps, err := NewPairedSitting(PairedSittingConfig{
		Runtime: st.Runtime, Area: area, Pool: "exam", RowKind: "exam_run",
		ExamID: practiceText(state.Start, "exam"), Spec: realSpec, Blocks: realBlocks, Arms: armsMap,
	})
	if err != nil {
		return nil, nil, err
	}
	if _, err := ps.Recover(ctx); err != nil {
		return nil, nil, err
	}
	_, disp, _ := ps.Observations()
	refreshed, err := st.read()
	if err != nil {
		return nil, nil, err
	}
	final, err := st.finishBenchmarkSitting("exam_closed", aliasStart, versions, refreshed.Results, realToAlias, paired, disp.ProtocolFailed)
	return final, refreshed.Results, err
}

func (st *Sitting) finishBenchmarkSitting(
	kind string, aliasStart Object, versions map[string]objectVersion,
	results []SlotResult, realToAlias map[string]string, paired, protoFailed bool,
) (Object, error) {
	aliasRows := make([]Object, len(results))
	for i, sr := range results {
		_, examClean := DisclosedBenchmarkSlot(sr.Run, sr.Exam, realToAlias, paired)
		aliasRows[i] = examClean
	}
	reasonsAny := []any{}
	if protoFailed {
		reasonsAny = []any{"protocol_skew_threshold_exceeded"}
	}
	var reasons []string
	if protoFailed {
		reasons = []string{"protocol_skew_threshold_exceeded"}
	}
	legacyRes, pairedRep, _, _, err := VerifyAndSummarizeBenchmarkExam(aliasStart, aliasRows, protoFailed, reasons)
	if err != nil {
		return nil, err
	}
	final := Object{
		"exam":                aliasStart["exam"],
		"results":             legacyRes,
		"paired_report":       pairedRep,
		"protocol_failed":     protoFailed,
		"protocol_reasons":    reasonsAny,
		"changed_since_start": st.changed(versions),
	}
	return final, st.append(event{kind, final})
}
