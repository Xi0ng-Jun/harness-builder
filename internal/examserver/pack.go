package examserver

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/examproto"
	"harness-builder/internal/experiment"
	"harness-builder/internal/identity"
	"harness-builder/internal/plan"
)

// PackMeta stores the owner-side metadata for a registered exam pack.
type PackMeta struct {
	ID            string                 `json:"id"`
	Mode          string                 `json:"mode,omitempty"`
	ExamProtocol  string                 `json:"exam_protocol,omitempty"`
	PublicPackID  string                 `json:"public_pack_id,omitempty"`
	Protocol      map[string]any         `json:"protocol,omitempty"`
	ScoreSpec     map[string]any         `json:"score_spec,omitempty"`
	ProjectRoot   string                 `json:"project_root"`
	PlanID        string                 `json:"plan_id"`
	Binding       string                 `json:"binding"`
	ScenarioHash  string                 `json:"scenario_hash"`
	Aliases       []string               `json:"aliases"`
	AliasToReal   map[string]string      `json:"alias_to_real"`
	RealToAlias   map[string]string      `json:"real_to_alias"`
	Descriptor    examproto.SignedRecord `json:"descriptor"`
	Settings      map[string]any         `json:"settings"`
	Limits        map[string]any         `json:"limits"`
	SolverModel   string                 `json:"solver_model"`
	SolverSetting map[string]any         `json:"solver_settings"`
	InitialHash   string                 `json:"initial_hash"`
}

// AddPack validates a complete owner project (must have local reserved tasks
// and a clean qualification report), freezes it into the store, assigns
// opaque aliases (E01, E02, ...), and signs the public exam descriptor.
func (s *Store) AddPack(ctx context.Context, p *plan.Plan, version string) (PackMeta, error) {
	if p == nil || p.Project == nil {
		return PackMeta{}, errors.New("missing owner project plan")
	}
	if p.Project.RemoteExam() {
		return PackMeta{}, errors.New("cannot pack a development project that already points to a remote exam")
	}
	if len(p.Project.Tasks.Exam) == 0 {
		return PackMeta{}, errors.New("owner project has no reserved exam tasks")
	}
	if r := p.Session.Read(); r.Reason != "" {
		return PackMeta{}, fmt.Errorf("owner project must pass full qualification before packing: %s", r.Reason)
	}
	if p.IsBenchmark() {
		if p.Project.Protocol == nil || p.Project.Pack == nil {
			return PackMeta{}, errors.New("PROTOCOL_INVALID: configure [benchmark] protocol and pack in project.toml before packing")
		}
		if err := ValidateBenchmarkOwnerPlan(p); err != nil {
			return PackMeta{}, err
		}
	}
	binding, err := p.ExamBinding()
	if err != nil {
		return PackMeta{}, err
	}
	realTasks := slices.Clone(p.Project.Tasks.Exam)
	slices.Sort(realTasks)
	aliases := make([]string, len(realTasks))
	a2r := make(map[string]string, len(realTasks))
	r2a := make(map[string]string, len(realTasks))
	for i, tid := range realTasks {
		alias := fmt.Sprintf("E%02d", i+1)
		aliases[i] = alias
		a2r[alias] = tid
		r2a[tid] = alias
	}
	packID, err := identity.Digest(map[string]any{
		"plan_id": p.ID,
		"binding": binding["digest"],
		"tasks":   realTasks,
	})
	if err != nil {
		return PackMeta{}, err
	}
	dest := s.packDir(packID)
	dataDir := filepath.Join(dest, "data")
	if _, err := os.Lstat(dest); err == nil {
		return s.LoadPack(packID)
	}
	if err := os.Mkdir(dest, 0o700); err != nil {
		return PackMeta{}, err
	}
	ok := false
	defer func() {
		if !ok {
			makeWritable(dest)
			os.RemoveAll(dest)
		}
	}()
	pk, err := experiment.CreatePack(ctx, p, dataDir, version)
	if err != nil {
		return PackMeta{}, err
	}
	sceneHash, err := pk.ScenarioHash()
	if err != nil {
		return PackMeta{}, err
	}
	examSettings := maps.Clone(p.Inputs["exam"].(map[string]any))
	rawLimits := p.Inputs["limits"].(map[string]any)
	limits := map[string]any{
		"run_seconds":   rawLimits["run_seconds"],
		"run_budget":    rawLimits["run_budget"],
		"score_seconds": rawLimits["score_seconds"],
		"parallel_runs": rawLimits["parallel_runs"],
	}
	descRec := map[string]any{
		"kind":          "exam_descriptor",
		"protocol":      examproto.Protocol,
		"server_key":    examproto.EncodePublicKey(s.Pub),
		"fingerprint":   s.Fingerprint,
		"pack":          packID,
		"scenario_hash": sceneHash,
		"tasks":         aliases,
		"binding":       binding["digest"],
		"settings":      examSettings,
		"limits":        limits,
	}
	var modeStr, examProtoStr, pubPackID string
	var benchProto, scoreSpec map[string]any
	if p.IsBenchmark() {
		modeStr = benchmark.ProjectMode
		examProtoStr = examproto.ExamProtocolBenchmarkV1
		pubPackID = p.Project.Pack.Lock.PublicPackID
		if pm, ok := p.Inputs["protocol"].(map[string]any); ok {
			benchProto = maps.Clone(pm)
		}
		sc := p.Project.Pack.Manifest.Score
		scoreSpec = map[string]any{
			"direction": sc.Direction,
			"failure":   sc.Failure,
			"min":       sc.Min,
			"max":       sc.Max,
		}
		if sc.PassAt != nil {
			scoreSpec["pass_at"] = *sc.PassAt
		}
		descRec["mode"] = modeStr
		descRec["exam_protocol"] = examProtoStr
		descRec["public_pack_id"] = pubPackID
		descRec["reserved_commitment"] = map[string]any{
			"count":      p.Project.Pack.Lock.Reserved.Count,
			"commitment": p.Project.Pack.Lock.Reserved.Commitment,
		}
		descRec["comparison_protocol"] = benchProto
	}
	desc, err := examproto.Sign(s.Key, descRec)
	if err != nil {
		return PackMeta{}, err
	}
	meta := PackMeta{
		ID:            packID,
		Mode:          modeStr,
		ExamProtocol:  examProtoStr,
		PublicPackID:  pubPackID,
		Protocol:      benchProto,
		ScoreSpec:     scoreSpec,
		ProjectRoot:   p.Project.Root,
		PlanID:        p.ID,
		Binding:       binding["digest"].(string),
		ScenarioHash:  sceneHash,
		Aliases:       aliases,
		AliasToReal:   a2r,
		RealToAlias:   r2a,
		Descriptor:    desc,
		Settings:      examSettings,
		Limits:        limits,
		SolverModel:   p.Project.Agent.Model,
		SolverSetting: maps.Clone(p.Inputs["settings"].(map[string]any)),
		InitialHash:   p.Inputs["harness"].(string),
	}
	if err := writeJSONAtomic(filepath.Join(dest, "meta.json"), meta); err != nil {
		return PackMeta{}, err
	}
	if err := writeJSONAtomic(filepath.Join(dest, "alias-map.json"), a2r); err != nil {
		return PackMeta{}, err
	}
	if err := writeJSONAtomic(filepath.Join(dest, "exam-descriptor.json"), desc); err != nil {
		return PackMeta{}, err
	}
	if _, err := s.SignRecord("pack_added", map[string]any{
		"pack":          packID,
		"binding":       binding["digest"],
		"scenario_hash": sceneHash,
		"tasks":         aliases,
	}); err != nil {
		return PackMeta{}, err
	}
	ok = true
	return meta, nil
}

// LoadPack reads a pack's metadata.
func (s *Store) LoadPack(packID string) (PackMeta, error) {
	if len(packID) != 64 {
		return PackMeta{}, errors.New("invalid pack id")
	}
	var meta PackMeta
	if err := readJSONFile(filepath.Join(s.packDir(packID), "meta.json"), &meta); err != nil {
		return PackMeta{}, fmt.Errorf("pack %s: %w", packID, err)
	}
	return meta, nil
}

// OpenOwnerPlan resolves the stored pack against its original owner project
// descriptor; the pack's frozen scenario directory itself provides everything
// needed for execution once opened.
func (s *Store) openPackHandle(meta PackMeta, ownerPlan *plan.Plan) (*experiment.Pack, error) {
	if meta.Mode == benchmark.ProjectMode {
		if err := ValidateBenchmarkOwnerPlan(ownerPlan); err != nil {
			return nil, err
		}
	}
	return experiment.OpenPack(ownerPlan, filepath.Join(s.packDir(meta.ID), "data"))
}

// ValidateBenchmarkOwnerPlan verifies that a benchmark owner plan passes
// conformance gating and resolves locked, non-root execution profiles
// (sha256:<64 hex> image_id, platform, workdir, user) across every practice and
// reserved task before packing or running an exam sitting.
func ValidateBenchmarkOwnerPlan(p *plan.Plan) error {
	if p == nil || !p.IsBenchmark() {
		return nil
	}
	if err := p.CheckBenchmarkConformance(); err != nil {
		return err
	}
	if p.Project == nil || p.Project.Pack == nil {
		return errors.New("PACK_INVALID: benchmark pack not loaded")
	}
	checkDockerProfile := func(ep benchmark.ExecutionProfile, label string) error {
		if ep.Backend != benchmark.BackendDocker {
			return nil
		}
		if err := benchmark.ValidateLockedImageID(ep.ImageID, ep.ImageRef, label); err != nil {
			return err
		}
		if err := benchmark.ValidatePlatform(ep.Platform); err != nil {
			return err
		}
		if err := benchmark.ValidateContainerWorkDir(ep.WorkDir); err != nil {
			return err
		}
		return benchmark.ValidateContainerUser(ep.User)
	}
	prods := []string{""}
	if p.Project.Benchmark != nil {
		for _, id := range slices.Sorted(maps.Keys(p.Project.Benchmark.Products)) {
			prods = append(prods, id)
		}
	}
	for _, t := range p.Project.Pack.Tasks() {
		for _, prodID := range prods {
			ep, err := p.ResolveTaskExecution(t.ID, prodID, "solver")
			if err != nil {
				return err
			}
			if err := checkDockerProfile(ep, "solver "+t.ID); err != nil {
				return err
			}
		}
		vp, err := p.ResolveTaskExecution(t.ID, "verifier", "verifier")
		if err != nil {
			return err
		}
		if err := checkDockerProfile(vp, "verifier "+t.ID); err != nil {
			return err
		}
	}
	return nil
}
