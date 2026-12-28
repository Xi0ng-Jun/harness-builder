package examserver

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/exam"
	"harness-builder/internal/examproto"
	"harness-builder/internal/experiment"
)

// Purposes a start request may declare. A regular exam examines one
// delivered version against the initial version (and, when the frozen
// settings ask for it, the delivered version without model access). A study
// exam is the sealed common exam of a paired study: the initial version and
// every round's passed delivery, never a no-model control.
const (
	PurposeExam      = "exam"
	PurposeStudyExam = "study_exam"
	withoutModelName = "delivered-without-model"
)

var (
	sittingIDPattern = regexp.MustCompile(`^x[0-9]{4}$`)
	versionPattern   = regexp.MustCompile(`^v[0-9]+$`)
	hexHashPattern   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	objectNamePat    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	startKeys        = []string{"exam", "limits", "objects", "scenario_hash", "settings", "solver_model", "solver_settings", "tasks"}
)

func changedf(format string, args ...any) error {
	return examproto.Errorf(examproto.CodeExamChanged, format, args...)
}

// validateStart checks a start request against the complete approved frozen
// pack: scope (every and only the frozen holdout aliases), grading settings
// (repeats, uses, aggregate, failure score, invalid reruns, no-model
// control), per-run limits, solver model and settings, the initial version,
// the compared objects and the binding of the development plan. Checking
// aliases one by one is not enough: a request could drop tasks, repeat them,
// change repeats or add objects and still name only known aliases.
func validateStart(meta PackMeta, req examproto.StartRequest) (string, error) {
	purpose, _ := req.Plan["purpose"].(string)
	if purpose != PurposeExam && purpose != PurposeStudyExam {
		return "", changedf("start request must declare purpose %q or %q", PurposeExam, PurposeStudyExam)
	}
	if b, _ := req.Plan["binding"].(string); b == "" || b != meta.Binding {
		return "", changedf("development plan binding differs from the frozen pack")
	}
	if p, _ := req.Plan["pack"].(string); p != meta.ID {
		return "", changedf("start request names a different pack")
	}
	start := req.Start
	keys := make([]string, 0, len(start))
	for k := range start {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, startKeys) {
		return "", changedf("start fields differ from the approved exam shape")
	}
	if id, _ := start["exam"].(string); !sittingIDPattern.MatchString(id) {
		return "", changedf("invalid exam sitting id")
	}
	if start["scenario_hash"] != meta.ScenarioHash {
		return "", changedf("scenario hash mismatch")
	}
	if err := sameTaskSet(meta.Aliases, start["tasks"]); err != nil {
		return "", err
	}
	if !sameCanon(start["settings"], meta.Settings) {
		return "", changedf("exam settings (repeats, uses, aggregate, failure score, reruns or no-model control) differ from the frozen pack")
	}
	limits, _ := start["limits"].(map[string]any)
	if limits == nil {
		return "", changedf("missing exam limits")
	}
	for k, want := range meta.Limits {
		if !sameCanon(limits[k], want) {
			return "", changedf("exam limit %s differs from the frozen pack", k)
		}
	}
	if m, _ := start["solver_model"].(string); m != meta.SolverModel {
		return "", changedf("solver model differs from the frozen pack")
	}
	if !sameCanon(start["solver_settings"], meta.SolverSetting) {
		return "", changedf("solver settings differ from the frozen pack")
	}
	withoutModel, _ := meta.Settings["without_model"].(bool)
	if err := checkObjects(meta, purpose, withoutModel, start["objects"]); err != nil {
		return "", err
	}
	return purpose, nil
}

func sameTaskSet(frozen []string, raw any) error {
	list, _ := raw.([]any)
	got := make([]string, 0, len(list))
	for _, item := range list {
		alias, ok := item.(string)
		if !ok {
			return changedf("invalid exam task alias")
		}
		got = append(got, alias)
	}
	if len(got) == 0 {
		return changedf("missing exam tasks")
	}
	sorted := slices.Clone(got)
	slices.Sort(sorted)
	if len(slices.Compact(slices.Clone(sorted))) != len(sorted) {
		return changedf("duplicate exam task alias")
	}
	want := slices.Clone(frozen)
	slices.Sort(want)
	if !slices.Equal(sorted, want) {
		return changedf("exam tasks must be exactly the %d frozen holdout tasks", len(want))
	}
	return nil
}

type startObject struct {
	name, version, hash string
	noModel             bool
}

func checkObjects(meta PackMeta, purpose string, withoutModel bool, raw any) error {
	list, _ := raw.([]any)
	if len(list) == 0 {
		return changedf("missing exam objects")
	}
	objs := map[string]startObject{}
	var order []string
	for _, item := range list {
		obj, _ := item.(map[string]any)
		name, _ := obj["name"].(string)
		version, _ := obj["version"].(string)
		hash, _ := obj["hash"].(string)
		model, hasModel := obj["model"]
		allowed := 3
		if hasModel {
			allowed = 4
		}
		if len(obj) != allowed || !objectNamePat.MatchString(name) || !versionPattern.MatchString(version) || !hexHashPattern.MatchString(hash) {
			return examproto.Errorf(examproto.CodeObjectMismatch, "invalid exam object %q", name)
		}
		if hasModel && model != false {
			return changedf("object %s: model may only be false", name)
		}
		if _, dup := objs[name]; dup {
			return changedf("duplicate exam object %s", name)
		}
		objs[name] = startObject{name: name, version: version, hash: hash, noModel: hasModel}
		order = append(order, name)
	}
	base, ok := objs["baseline"]
	if !ok || base.version != "v0" || base.hash != meta.InitialHash || base.noModel {
		return changedf("the baseline object must be the frozen initial version")
	}
	switch purpose {
	case PurposeExam:
		want := []string{"baseline", "delivered"}
		if withoutModel {
			want = append(want, withoutModelName)
		}
		got := slices.Clone(order)
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			return changedf("a regular exam compares exactly %v; got %v", want, order)
		}
		d := objs["delivered"]
		if d.noModel || d.version == "v0" {
			return changedf("the delivered object must be a delivered version with model access")
		}
		if withoutModel {
			w := objs[withoutModelName]
			if !w.noModel || w.version != d.version || w.hash != d.hash {
				return changedf("the no-model control must be the delivered version without model access")
			}
		}
	case PurposeStudyExam:
		if len(objs) < 2 {
			return changedf("a study exam needs at least one delivered round")
		}
		for _, o := range objs {
			if o.noModel || o.name == withoutModelName || o.name == "delivered" {
				return changedf("a study exam compares the baseline and round deliveries only (%s)", o.name)
			}
		}
	default:
		return changedf("unknown purpose %s", purpose)
	}
	return nil
}

// deliveredHash returns the delivered object's hash of a regular exam start.
func deliveredHash(start map[string]any) string {
	list, _ := start["objects"].([]any)
	for _, item := range list {
		obj, _ := item.(map[string]any)
		if obj["name"] == "delivered" {
			h, _ := obj["hash"].(string)
			return h
		}
	}
	return ""
}

// allowedUses is the smaller of the grant's uses and the frozen exam uses.
func allowedUses(g Grant, meta PackMeta) int {
	n := g.Uses
	if v, ok := meta.Settings["uses"]; ok {
		var u int
		if _, err := fmt.Sscan(fmt.Sprint(v), &u); err == nil && u > 0 && u < n {
			n = u
		}
	}
	return n
}

var (
	benchmarkRoundNamePat = regexp.MustCompile(`^r[0-9]{3}$`)
	benchmarkStartKeys    = []string{
		"comparisons", "evaluation_id", "exam", "exam_protocol", "include_baseline",
		"limits", "mode", "objects", "protocol", "scenario_hash", "schedule",
		"schedule_digest", "score_direction", "settings", "solver_model",
		"solver_settings", "tasks",
	}
)

func validateStartForPack(meta PackMeta, negotiatedProto string, req examproto.StartRequest) (string, error) {
	if meta.Mode == "" {
		if negotiatedProto != "" || req.Plan["exam_protocol"] != nil {
			return "", examproto.Errorf(examproto.CodeProtocol, "pack does not support benchmark exam_protocol")
		}
		return validateStart(meta, req)
	}
	if meta.Mode != benchmark.ProjectMode {
		return "", examproto.Errorf(examproto.CodeProtocol, "unsupported pack mode %q", meta.Mode)
	}
	if negotiatedProto != examproto.ExamProtocolBenchmarkV1 || req.Plan["exam_protocol"] != examproto.ExamProtocolBenchmarkV1 {
		return "", examproto.Errorf(examproto.CodeProtocol, "benchmark pack requires exam_protocol %q", examproto.ExamProtocolBenchmarkV1)
	}
	return validateBenchmarkStart(meta, req)
}

func validateBenchmarkStart(meta PackMeta, req examproto.StartRequest) (string, error) {
	purpose, _ := req.Plan["purpose"].(string)
	if purpose != PurposeExam && purpose != PurposeStudyExam {
		return "", changedf("start request must declare purpose %q or %q", PurposeExam, PurposeStudyExam)
	}
	if b, _ := req.Plan["binding"].(string); b == "" || b != meta.Binding {
		return "", changedf("development plan binding differs from the frozen pack")
	}
	if p, _ := req.Plan["pack"].(string); p != meta.ID {
		return "", changedf("start request names a different pack")
	}
	start := req.Start
	keys := make([]string, 0, len(start))
	for k := range start {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if !slices.Equal(keys, benchmarkStartKeys) {
		return "", changedf("benchmark start fields differ from the approved exam shape")
	}
	if start["mode"] != benchmark.ProjectMode || start["exam_protocol"] != examproto.ExamProtocolBenchmarkV1 {
		return "", examproto.Errorf(examproto.CodeProtocol, "invalid benchmark mode or exam_protocol in start")
	}
	if id, _ := start["exam"].(string); !sittingIDPattern.MatchString(id) {
		return "", changedf("invalid exam sitting id")
	}
	if start["scenario_hash"] != meta.ScenarioHash {
		return "", changedf("scenario hash mismatch")
	}
	if err := sameTaskSet(meta.Aliases, start["tasks"]); err != nil {
		return "", err
	}
	if !sameCanon(start["protocol"], meta.Protocol) {
		return "", changedf("benchmark comparison protocol differs from the frozen pack")
	}
	if !sameCanon(start["settings"], meta.Settings) {
		return "", changedf("exam settings differ from the frozen pack")
	}
	if meta.ScoreSpec != nil && start["score_direction"] != meta.ScoreSpec["direction"] {
		return "", changedf("score direction differs from the frozen pack")
	}
	limits, _ := start["limits"].(map[string]any)
	if limits == nil {
		return "", changedf("missing exam limits")
	}
	for k, want := range meta.Limits {
		if !sameCanon(limits[k], want) {
			return "", changedf("exam limit %s differs from the frozen pack", k)
		}
	}
	if m, _ := start["solver_model"].(string); m != meta.SolverModel {
		return "", changedf("solver model differs from the frozen pack")
	}
	if !sameCanon(start["solver_settings"], meta.SolverSetting) {
		return "", changedf("solver settings differ from the frozen pack")
	}
	withoutModel, _ := meta.Settings["without_model"].(bool)
	if err := checkObjects(meta, purpose, withoutModel, start["objects"]); err != nil {
		return "", err
	}
	incBase, okInc := start["include_baseline"].(bool)
	if !okInc || (purpose == PurposeExam && !incBase) {
		return "", changedf("invalid include_baseline setting for %s", purpose)
	}
	examComps, err := checkBenchmarkComparisons(purpose, withoutModel, incBase, start["objects"], start["comparisons"])
	if err != nil {
		return "", err
	}
	wantEvalID, err := experiment.ComputeBenchmarkExamEvalID(
		purpose, meta.Aliases, start["objects"].([]any), start["comparisons"].([]any),
		meta.Protocol, incBase, meta.Binding,
	)
	if err != nil || start["evaluation_id"] != wantEvalID {
		return "", changedf("evaluation_id differs from server-reconstructed identity")
	}
	spec, err := buildServerBenchmarkExamSpec(meta, wantEvalID, examComps)
	if err != nil {
		return "", changedf("invalid benchmark protocol: %v", err)
	}
	schedRaw, err := json.Marshal(start["schedule"])
	if err != nil {
		return "", changedf("malformed benchmark schedule")
	}
	gotBlocks, err := exam.ImportSchedule(spec, schedRaw, "json")
	if err != nil {
		return "", changedf("invalid benchmark schedule: %v", err)
	}
	wantBlocks, err := exam.BuildSchedule(spec)
	if err != nil {
		return "", changedf("cannot build expected benchmark schedule: %v", err)
	}
	gotDigest, err1 := exam.ScheduleDigest(gotBlocks)
	wantDigest, err2 := exam.ScheduleDigest(wantBlocks)
	if err1 != nil || err2 != nil || gotDigest != wantDigest || start["schedule_digest"] != wantDigest {
		return "", changedf("benchmark schedule differs from approved deterministic seed and protocol")
	}
	return purpose, nil
}

func checkBenchmarkComparisons(purpose string, withoutModel, includeBaseline bool, rawObjects, rawComps any) ([]exam.ComparisonSpec, error) {
	objList, _ := rawObjects.([]any)
	declared := map[string]bool{}
	for _, item := range objList {
		obj, _ := item.(map[string]any)
		name, _ := obj["name"].(string)
		declared[name] = true
	}
	compList, _ := rawComps.([]any)
	if len(compList) == 0 {
		return nil, changedf("missing benchmark comparisons")
	}

	var out []exam.ComparisonSpec
	seenIDs := map[string]bool{}
	seenRounds := map[string]bool{}
	for _, item := range compList {
		co, _ := item.(map[string]any)
		if len(co) != 3 {
			return nil, changedf("invalid benchmark comparison shape")
		}
		cid, _ := co["id"].(string)
		cpool, _ := co["pool"].(string)
		if !objectNamePat.MatchString(cid) || !objectNamePat.MatchString(cpool) || seenIDs[cid] {
			return nil, changedf("invalid or duplicate benchmark comparison id %q", cid)
		}
		seenIDs[cid] = true
		rawArms, _ := co["arms"].([]any)
		arms := make([]string, len(rawArms))
		for i, ra := range rawArms {
			armName, ok := ra.(string)
			if !ok || !declared[armName] {
				return nil, changedf("comparison %s references undeclared arm %q", cid, armName)
			}
			arms[i] = armName
		}
		out = append(out, exam.ComparisonSpec{ID: cid, Pool: cpool, Arms: arms})

		if purpose == PurposeStudyExam {
			wantWidth := 2
			startIdx := 0
			if includeBaseline {
				wantWidth = 3
				startIdx = 1
			}
			if len(arms) != wantWidth {
				return nil, changedf("study comparison %s must have %d arms, got %d", cid, wantWidth, len(arms))
			}
			if includeBaseline && arms[0] != "baseline" {
				return nil, changedf("study comparison %s with include_baseline must start with baseline", cid)
			}
			if arms[startIdx] == arms[startIdx+1] {
				return nil, changedf("study comparison %s repeats arm %s", cid, arms[startIdx])
			}
			for _, ra := range arms[startIdx:] {
				if !benchmarkRoundNamePat.MatchString(ra) || seenRounds[ra] {
					return nil, changedf("study comparison %s has invalid or cross-paired round arm %q", cid, ra)
				}
				seenRounds[ra] = true
			}
		}
	}

	if purpose == PurposeExam {
		wantArms := []string{"baseline", "delivered"}
		if withoutModel {
			wantArms = append(wantArms, withoutModelName)
		}
		if len(out) != 1 || out[0].ID != "exam" || out[0].Pool != "exam" || !slices.Equal(out[0].Arms, wantArms) {
			return nil, changedf("regular benchmark exam must have single comparison exam=%v", wantArms)
		}
	} else {
		for name := range declared {
			if name != "baseline" && !seenRounds[name] {
				return nil, changedf("unscheduled extra round object %q in study exam", name)
			}
		}
	}
	return out, nil
}

func serverInt64(v any) (int64, bool) {
	switch n := normalizeJSONNumbers(v).(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

func serverFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	}
	return 0, false
}

func buildServerBenchmarkExamSpec(meta PackMeta, evalID string, comps []exam.ComparisonSpec) (exam.Spec, error) {
	pm := meta.Protocol
	if pm == nil {
		return exam.Spec{}, fmt.Errorf("missing frozen pack protocol")
	}
	sched, _ := pm["schedule"].(string)
	metric, _ := pm["metric"].(string)
	seed, _ := serverInt64(pm["seed"])
	repeats, _ := serverInt64(pm["repeats"])
	par, _ := serverInt64(pm["parallel_runs"])
	maxSkew, _ := serverInt64(pm["max_start_skew_ms"])
	stopSkew, _ := serverInt64(pm["stop_skew_ms"])
	maxBreach, _ := serverInt64(pm["max_skew_breaches_per_pool"])
	reruns, _ := serverInt64(pm["invalid_reruns"])
	rb, _ := pm["round_barrier"].(bool)

	dir := "higher"
	var failScore float64
	var passAtPtr *float64
	if meta.ScoreSpec != nil {
		if d, ok := meta.ScoreSpec["direction"].(string); ok && d != "" {
			dir = d
		}
		failScore, _ = serverFloat64(meta.ScoreSpec["failure"])
		if meta.ScoreSpec["pass_at"] != nil {
			if pv, ok := serverFloat64(meta.ScoreSpec["pass_at"]); ok {
				passAtPtr = &pv
			}
		}
	}
	aliases := slices.Clone(meta.Aliases)
	slices.Sort(aliases)
	return exam.Spec{
		EvaluationID: evalID,
		Protocol: exam.Protocol{
			Schedule:               sched,
			Seed:                   seed,
			Repeats:                int(repeats),
			ParallelRuns:           int(par),
			MaxStartSkewMS:         maxSkew,
			StopSkewMS:             stopSkew,
			MaxSkewBreachesPerPool: int(maxBreach),
			RoundBarrier:           rb,
			InvalidReruns:          int(reruns),
			Metric:                 metric,
			Direction:              dir,
			PassAt:                 passAtPtr,
			Failure:                failScore,
		},
		Comparisons: comps,
		Tasks:       aliases,
	}, nil
}
