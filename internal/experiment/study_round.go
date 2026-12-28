package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/exam"
	"harness-builder/internal/examproto"
	"harness-builder/internal/identity"
	"harness-builder/internal/plan"
)

const initialGuide = "study initial researcher"

func (s *Session) seedResearcher(source string) error {
	dir, err := os.MkdirTemp(s.State, ".seed-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	d := developer{Runtime: &Runtime{Session: s}, dir: dir, workspace: dir}
	if err = d.prepareResearcher(); err != nil {
		return err
	}
	r, err := d.researchers()
	if err != nil {
		return err
	}
	meta, err := d.saveResearcher(r, source, initialGuide)
	if err != nil {
		return err
	}
	if meta["version"] != "r1" {
		return changed
	}
	r.versions["r1"] = meta
	row, err := d.selection(r, "r1", initialGuide)
	if err != nil {
		return err
	}
	return s.append(event{"researcher_selected", row})
}

func verifyToolCondition(h *studyStatusLog, marker Object) error {
	tool, ok := marker["tool"].(string)
	if !ok || tool == "" {
		return nil
	}
	for _, e := range h.records {
		if e.kind != "dev_session_started" {
			continue
		}
		val, present := e.data["disabled_tool"]
		if !present {
			return errors.New("Developer tool condition changed")
		}
		if marker["arm"] == "without" {
			if val != tool {
				return errors.New("Developer tool condition changed")
			}
		} else if val != nil && val != "" {
			return errors.New("Developer tool condition changed")
		}
	}
	return nil
}

func (s *Session) checkRound(h *studyStatusLog, marker, reg Object) error {
	start := h.records[0]
	accepted := h.last["plan_accepted"]
	if start.kind != "experiment_started" || start.data["plan_id"] != s.Plan.ID || !sameStudy(start.data["experiment"], s.Plan.Experiment) || !sameStudy(h.last["study_round"], marker) || accepted["plan_id"] != s.Plan.ID || !sameStudy(accepted["inputs"], s.Plan.Inputs) || len(s.snapshot) != 64 || h.last["exam_started"] != nil {
		return changed
	}
	deadline, err := studyStatusInt(start.data["deadline"])
	if err != nil || deadline <= 0 || deadline >= 253402300799 || s.Plan.Project.Deadline != 0 && int64(deadline) > s.Plan.Project.Deadline {
		return changed
	}
	s.Deadline = time.Unix(int64(deadline), 0)
	if err = s.verifySnapshot(); err != nil {
		return err
	}
	if err = verifyToolCondition(h, marker); err != nil {
		return err
	}
	if info, ok := reg["researcher"].(Object); ok && marker["arm"] == "inherited" {
		var saved, first Object
		for _, e := range h.records {
			if e.kind == "researcher_saved" && e.data["version"] == "r1" {
				saved = e.data
			}
			if e.kind == "researcher_selected" && first == nil {
				first = e.data
			}
		}
		if saved["hash"] != info["hash"] || !sameStudy(first, Object{"version": "r1", "previous": "r0", "hash": info["hash"], "reason": initialGuide}) {
			return changed
		}
		if _, err = verifyResearcher(s.State, saved); err != nil {
			return err
		}
	}
	return nil
}

// Crash recovery can find a passed delivery before workflow_finished, or a
// settled outcome before its parent receipt. Neither warrants another run.
func (s *Session) finishRound(ctx context.Context, h *studyStatusLog) error {
	if h.last["round_outcome"] != nil {
		return nil
	}
	reason := h.last["workflow_finished"]["reason"]
	if h.last["workflow_finished"] == nil && h.last["delivery_checked"]["outcome"] != "passed" {
		if !time.Now().Before(s.Deadline) {
			reason = expired.Error()
		} else {
			r, err := s.Start(ctx)
			if err != nil {
				return err
			}
			result, err := r.Optimize()
			r.Stop()
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) && !time.Now().Before(s.Deadline) {
				reason = expired.Error()
			} else if err != nil {
				return err
			} else {
				reason = result["reason"]
			}
			h, err = s.studyLog()
			if err != nil {
				return err
			}
		}
	}
	var delivery any
	if check := h.last["delivery_checked"]; check["outcome"] == "passed" {
		for i := len(h.records) - 1; i >= 0; i-- {
			if h.records[i].kind == "delivery_checked" {
				receipt := maps.Clone(check)
				receipt["seq"] = i
				delivery = receipt
				reason = nil
				break
			}
		}
	} else if why, ok := reason.(string); !ok || why == "" {
		return errors.New("unfinished study round")
	}
	return s.append(event{"round_outcome", Object{"delivery": delivery, "reason": reason}})
}

func (o StudyOptions) round(ctx context.Context, parent *Session, reg, spec Object, head string) (Object, error) {
	name := practiceText(spec, "name")
	marker := maps.Clone(spec)
	marker["registration"] = reg["plan_id"]
	method, err := o.Method(practiceText(spec, "method"))
	if err != nil {
		return nil, err
	}
	path, hash := "", ""
	if info, ok := reg["experience"].(Object); ok && spec["arm"] == "inherited" {
		path, hash = filepath.Join(o.Root, "experience"), practiceText(info, "hash")
	}
	q, err := parent.Plan.StudyRound(method, marker, path, hash)
	if err != nil {
		return nil, err
	}
	s := studySession(q, filepath.Join(o.Root, "rounds", name))
	defer s.Close()
	if _, err = os.Lstat(s.State); errors.Is(err, os.ErrNotExist) && head == "" && o.Action == "run" {
		if err = o.stage(ctx, s, reg, marker); err != nil {
			return nil, err
		}
	}
	if real, err := filepath.EvalSymlinks(s.State); err != nil || real != s.State {
		return nil, errors.New("missing or linked study round")
	}
	if err = s.lock(head == ""); err != nil {
		return nil, err
	}
	h, err := s.studyLog()
	if err != nil {
		return nil, err
	}
	if err = s.checkRound(h, marker, reg); err != nil {
		return nil, err
	}
	if head == "" {
		if err = s.settleStudy(); err != nil {
			return nil, err
		}
		if err = s.finishRound(ctx, h); err != nil {
			return nil, err
		}
		h, err = s.studyLog()
		if err != nil {
			return nil, err
		}
		if err = s.checkRound(h, marker, reg); err != nil {
			return nil, err
		}
	} else if s.head != head {
		return nil, errors.New("finished round has changed")
	}
	if h.records[len(h.records)-1].kind != "round_outcome" {
		return nil, errors.New("missing final round outcome")
	}
	if o.Action == "run" {
		if head == "" {
			err = parent.append(event{"round_finished", Object{"name": name, "head": s.head}})
		}
		return nil, err
	}
	return s.roundSource(spec, h, reg["researcher"] != nil)
}

func (s *Session) roundSource(spec Object, h *studyStatusLog, researcher bool) (Object, error) {
	if err := s.importBaseline(s.Plan.Inputs, s.Plan.Project.Tasks.Practice, false); err != nil {
		return nil, err
	}
	var f reportFacts
	result, err := readResults(s.State, false, &f)
	if err != nil {
		return nil, err
	}
	if result["ledger"].(Object)["last_hash"] != s.head || len(f.materials(s.State)) != 0 {
		return nil, changed
	}
	outcome := h.last["round_outcome"]
	done, _ := result["delivery"].(Object)["delivered"].(Object)
	if done != nil {
		receipt := maps.Clone(h.last["delivery_checked"])
		receipt["seq"] = done["record"]
		if !sameStudy(receipt, outcome["delivery"]) || outcome["reason"] != nil || done["folder_matches_hash"] != true || done["manifest_matches_hash"] != true || !validMeta(s.versionPath(practiceText(done, "version")), practiceText(done, "version"), practiceText(done, "hash")) {
			return nil, errors.New("changed delivery")
		}
	} else if outcome["delivery"] != nil || practiceText(outcome, "reason") == "" {
		return nil, errors.New("missing delivery or reason")
	}
	source := maps.Clone(spec)
	maps.Copy(source, outcome)
	source["costs"], source["seconds"], source["head"] = result["costs"], f.seconds, s.head
	if s.Plan != nil && s.Plan.IsBenchmark() {
		source["dev_window"] = buildRoundDevWindow(h)
	}
	if researcher {
		dev := Object{}
		f.researchers.report(dev)
		source["researcher_sessions"] = []any{}
		if details, ok := dev["researcher"].(Object); ok {
			source["researcher_sessions"] = details["sessions"]
		}
	}
	if spec["arm"] != nil {
		if len(f.reviews) > 0 {
			source["experience_reviews"] = f.reviews
		}
		valid := map[string]bool{}
		for _, e := range h.records {
			if e.kind == "baseline_run" && fmt.Sprint(e.data["repeat"]) == "1" {
				valid[practiceText(e.data, "task")] = e.data["invalid"] != "invalid"
			}
		}
		gaps := []string{}
		for _, task := range s.Plan.Project.Tasks.Practice {
			if !valid[task] {
				gaps = append(gaps, task)
			}
		}
		if len(gaps) > 0 {
			source["practice_baseline_gaps"] = gaps
		}
	}
	return source, nil
}

func buildRoundDevWindow(h *studyStatusLog) Object {
	var roundStart, roundEnd string
	if len(h.records) > 0 {
		roundStart = h.records[0].time
		roundEnd = h.records[len(h.records)-1].time
	}
	var firstDevStart, lastDevEnd any
	sessions := []any{}
	for _, rec := range h.records {
		if rec.kind != "dev_session_finished" {
			continue
		}
		var started any
		if ar, ok := rec.data["agent_result"].(Object); ok {
			started = ar["started"]
		}
		if firstDevStart == nil && started != nil {
			firstDevStart = started
		}
		lastDevEnd = rec.time
		sessions = append(sessions, Object{
			"session":    rec.data["session"],
			"started_at": started,
			"ended_at":   rec.time,
			"seconds":    rec.data["seconds"],
		})
	}
	return Object{
		"round_started_at":     roundStart,
		"round_ended_at":       roundEnd,
		"first_dev_started_at": firstDevStart,
		"last_dev_ended_at":    lastDevEnd,
		"sessions":             sessions,
	}
}

func (o StudyOptions) rounds(ctx context.Context, parent *Session, reg Object, h *studyStatusLog) (Object, error) {
	specs, _ := reg["rounds"].([]any)
	if len(specs) == 0 || len(specs)%2 != 0 {
		return nil, changed
	}
	heads := map[string]string{}
	for _, e := range h.records {
		if e.kind == "round_finished" {
			name := practiceText(e.data, "name")
			head := practiceText(e.data, "head")
			if heads[name] != "" || len(head) != 64 {
				return nil, changed
			}
			heads[name] = head
		}
	}
	if o.Action == "seal" && len(heads) != len(specs) {
		return nil, errors.New("unfinished study rounds")
	}
	sources := []any{}
	for i, raw := range specs {
		spec, _ := raw.(Object)
		name := fmt.Sprintf("r%03d", i+1)
		if spec["name"] != name || o.Action == "seal" && heads[name] == "" {
			return nil, changed
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		source, err := o.round(ctx, parent, reg, spec, heads[name])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if source != nil {
			sources = append(sources, source)
		}
	}
	if o.Action == "run" {
		return Object{"rounds": specs, "next_action": "seal"}, nil
	}
	return parent.sealStudy(reg, sources, h)
}

func (s *Session) sealStudy(reg Object, sources []any, h *studyStatusLog) (Object, error) {
	if s.Plan != nil && s.Plan.IsBenchmark() {
		return s.sealBenchmarkStudy(reg, sources, h)
	}
	p := s.Plan
	objects := []any{Object{"name": "baseline", "version": "v0", "hash": p.Inputs["harness"]}}
	old := h.last["study_sealed"]
	for _, raw := range sources {
		source := raw.(Object)
		passed, _ := source["delivery"].(Object)
		if passed == nil {
			continue
		}
		name := practiceText(source, "name")
		path := filepath.Join(s.State, "rounds", name, "harness/versions", practiceText(passed, "version"))
		var v, hash string
		if old != nil {
			for _, record := range h.records {
				if record.kind == "harness_saved" && record.data["hash"] == passed["hash"] {
					v, hash = practiceText(record.data, "version"), practiceText(record.data, "hash")
				}
			}
			if !versionName.MatchString(v) {
				return nil, changed
			}
			if got, err := s.candidate(s.versionPath(v)); err != nil || got != hash {
				return nil, changed
			}
		} else {
			var err error
			v, hash, err = s.saveTree(path, name)
			if err != nil {
				return nil, err
			}
		}
		if hash != passed["hash"] || !validMeta(s.versionPath(v), v, hash) {
			return nil, changed
		}
		objects = append(objects, Object{"name": name, "version": v, "hash": hash})
	}
	examTasks := p.Project.ExamTasks()
	sceneHash := h.last["scenario"]["hash"]
	if eb, ok := p.Inputs["exam_backend"].(Object); ok && eb["scenario_hash"] != nil {
		sceneHash = eb["scenario_hash"]
	}
	settings := p.Inputs["exam"].(Object)
	start := Object{"exam": "x0001", "objects": objects, "tasks": examTasks, "settings": settings, "limits": p.Inputs["limits"], "solver_model": p.Project.Agent.Model, "solver_settings": p.Inputs["settings"], "scenario_hash": sceneHash}
	runs := 0
	if len(objects) > 1 {
		runs = len(objects) * len(examTasks) * settings["repeats"].(int)
	}
	data := Object{"registration": reg["plan_id"], "start": start, "rounds": sources, "runs": runs, "max_runs": runs * (1 + settings["invalid_reruns"].(int))}
	if runs > 0 {
		id, err := identity.Digest(data)
		if err != nil {
			return nil, err
		}
		data["plan_id"], data["next_action"] = id, "confirm_common_exam"
	} else {
		data["plan_id"], data["next_action"] = nil, "results"
	}
	if old != nil {
		if !sameStudy(old, data) {
			return nil, errors.New("sealed objects changed")
		}
		return old, nil
	}
	return data, s.append(event{"study_sealed", data})
}

// ComputeBenchmarkExamEvalID computes the deterministic evaluation_id shared by
// client-side benchmark exam / study exam previews and independent exam-server
// reconstruction.
func ComputeBenchmarkExamEvalID(purpose string, tasks []string, objects, comparisons []any, protocol any, includeBaseline bool, bindingDigest string) (string, error) {
	sortedTasks := slices.Clone(tasks)
	slices.Sort(sortedTasks)
	doc := Object{
		"schema":           1,
		"kind":             "benchmark_" + purpose,
		"binding":          bindingDigest,
		"tasks":            sortedTasks,
		"objects":          objects,
		"comparisons":      comparisons,
		"protocol":         protocol,
		"include_baseline": includeBaseline,
	}
	val, err := wire(doc)
	if err != nil {
		return "", err
	}
	return identity.Digest(val)
}

func (s *Session) sealBenchmarkStudy(reg Object, sources []any, h *studyStatusLog) (Object, error) {
	p := s.Plan
	if p.Project.Protocol == nil {
		return nil, errors.New("PROTOCOL_INVALID: configure [benchmark] protocol in project.toml before sealing a benchmark study")
	}
	v0Hash := practiceText(p.Inputs, "harness")
	if gotV0, err := s.candidate(s.versionPath("v0")); err != nil || gotV0 != v0Hash || !validMeta(s.versionPath("v0"), "v0", v0Hash) {
		return nil, changed
	}

	old := h.last["study_sealed"]
	includeBaseline := reg["include_baseline"] == true
	roundObjs := map[string]Object{}
	for _, raw := range sources {
		source := raw.(Object)
		passed, _ := source["delivery"].(Object)
		if passed == nil {
			continue
		}
		name := practiceText(source, "name")
		roundVerPath := filepath.Join(s.State, "rounds", name, "harness/versions", practiceText(passed, "version"))
		var v, hash string
		if old != nil {
			for _, record := range h.records {
				if record.kind == "harness_saved" && record.data["hash"] == passed["hash"] {
					v, hash = practiceText(record.data, "version"), practiceText(record.data, "hash")
				}
			}
			if !versionName.MatchString(v) {
				return nil, changed
			}
			if got, err := s.candidate(s.versionPath(v)); err != nil || got != hash {
				return nil, changed
			}
		} else {
			var err error
			v, hash, err = s.saveTree(roundVerPath, name)
			if err != nil {
				return nil, err
			}
		}
		if hash != passed["hash"] || !validMeta(s.versionPath(v), v, hash) {
			return nil, changed
		}
		roundObjs[name] = Object{"name": name, "version": v, "hash": hash}
	}

	var examComps []exam.ComparisonSpec
	compsCanon := []any{}
	scheduled := map[string]bool{}
	for idx := 0; idx+1 < len(sources); idx += 2 {
		a, b := sources[idx].(Object), sources[idx+1].(Object)
		pairNum := (idx / 2) + 1
		if pv, err := studyStatusInt(a["pair"]); err == nil && pv > 0 {
			pairNum = pv
		}
		ctrl, treat := orderBenchmarkStudyPair(a, b)
		if ctrl == nil || treat == nil {
			return nil, errors.New("invalid study pair arm specification")
		}
		ctrlName, treatName := practiceText(ctrl, "name"), practiceText(treat, "name")
		if roundObjs[ctrlName] == nil || roundObjs[treatName] == nil {
			// Incomplete pair: retain in total table & delivery rate denominator,
			// never substitute v0 or re-pair across development pairs.
			continue
		}
		compID := fmt.Sprintf("pair-%d", pairNum)
		arms := []string{ctrlName, treatName}
		if includeBaseline {
			arms = []string{"baseline", ctrlName, treatName}
		}
		armsAny := make([]any, len(arms))
		for i, a := range arms {
			armsAny[i] = a
		}
		examComps = append(examComps, exam.ComparisonSpec{ID: compID, Pool: compID, Arms: arms})
		compsCanon = append(compsCanon, Object{"id": compID, "pool": compID, "arms": armsAny})
		scheduled[ctrlName] = true
		scheduled[treatName] = true
	}

	objects := []any{Object{"name": "baseline", "version": "v0", "hash": v0Hash}}
	for _, raw := range sources {
		name := practiceText(raw.(Object), "name")
		if scheduled[name] {
			objects = append(objects, roundObjs[name])
		}
	}

	deliveries := []any{
		Object{
			"id": "baseline", "kind": "baseline", "version": "v0", "hash": v0Hash,
			"harness_dir": "harness/versions/v0", "delivered": true,
			"scheduled": includeBaseline && len(examComps) > 0,
		},
	}
	for _, raw := range sources {
		src := raw.(Object)
		name := practiceText(src, "name")
		if obj := roundObjs[name]; obj != nil {
			ver := practiceText(obj, "version")
			deliveries = append(deliveries, Object{
				"id": name, "kind": "round", "pair": src["pair"], "arm": src["arm"], "method": src["method"],
				"version": ver, "hash": obj["hash"], "harness_dir": filepath.ToSlash(filepath.Join("harness/versions", ver)),
				"delivered": true, "scheduled": scheduled[name],
			})
		} else {
			deliveries = append(deliveries, Object{
				"id": name, "kind": "round", "pair": src["pair"], "arm": src["arm"], "method": src["method"],
				"version": nil, "hash": nil, "harness_dir": nil, "delivered": false, "scheduled": false,
			})
		}
	}
	return s.finalizeBenchmarkStudySeal(reg, sources, h, old, includeBaseline, objects, examComps, compsCanon, deliveries)
}

func orderBenchmarkStudyPair(a, b Object) (ctrl, treat Object) {
	if a["tool"] != nil || b["tool"] != nil {
		if a["arm"] == "without" && b["arm"] == "with" {
			return a, b
		}
		if b["arm"] == "without" && a["arm"] == "with" {
			return b, a
		}
		return nil, nil
	}
	if a["arm"] != nil || b["arm"] != nil {
		if a["arm"] == "fresh" && b["arm"] == "inherited" {
			return a, b
		}
		if b["arm"] == "fresh" && a["arm"] == "inherited" {
			return b, a
		}
		return nil, nil
	}
	if a["method"] == "default" && b["method"] == "research-v1" {
		return a, b
	}
	if b["method"] == "default" && a["method"] == "research-v1" {
		return b, a
	}
	return a, b
}

func benchmarkExamProtocolFromPlan(p *plan.Plan) exam.Protocol {
	proto := p.Project.Protocol
	pack := p.Project.Pack
	return exam.Protocol{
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
}

func benchmarkDefaultSolverProductID(p *plan.Plan) string {
	if p.Project.Agent.Product != "" {
		return p.Project.Agent.Product
	}
	if p.Project.FileProgram() {
		return "hb-file-program"
	}
	if base := p.Project.BenchmarkSolverBaseProduct(); base != "" {
		return base
	}
	return "hb-file-program"
}

func (s *Session) finalizeBenchmarkStudySeal(
	reg Object, sources []any, h *studyStatusLog, old Object, includeBaseline bool,
	objects []any, examComps []exam.ComparisonSpec, compsCanon, deliveries []any,
) (Object, error) {
	p := s.Plan
	examTasks := slices.Clone(p.Project.ExamTasks())
	sceneHash := h.last["scenario"]["hash"]
	if eb, ok := p.Inputs["exam_backend"].(Object); ok && eb["scenario_hash"] != nil {
		sceneHash = eb["scenario_hash"]
	}
	bindingObj, err := p.ExamBinding()
	if err != nil {
		return nil, err
	}
	bindingDigest := practiceText(bindingObj, "digest")

	examProto := benchmarkExamProtocolFromPlan(p)
	evalID := ""
	schedDigest := ""
	var schedVal any = []any{}
	runs, maxRuns := 0, 0
	if len(examComps) > 0 && len(examTasks) > 0 {
		evalID, err = ComputeBenchmarkExamEvalID("study_exam", examTasks, objects, compsCanon, p.Inputs["protocol"], includeBaseline, bindingDigest)
		if err != nil {
			return nil, err
		}
		spec := exam.Spec{
			EvaluationID: evalID,
			Protocol:     examProto,
			Comparisons:  examComps,
			Tasks:        examTasks,
		}
		blocks, bErr := exam.BuildSchedule(spec)
		if bErr != nil {
			return nil, wrapScheduleError(bErr)
		}
		schedDigest, err = exam.ScheduleDigest(blocks)
		if err != nil {
			return nil, err
		}
		schedBytes, cErr := exam.CanonicalSchedule(blocks)
		if cErr != nil {
			return nil, cErr
		}
		schedVal, err = identity.Decode(schedBytes)
		if err != nil {
			return nil, err
		}
		runs = exam.PlannedSlots(spec)
		maxRuns = runs * (1 + examProto.InvalidReruns)
	}

	examTasksAny := make([]any, len(examTasks))
	for i, t := range examTasks {
		examTasksAny[i] = t
	}
	settings := p.Inputs["exam"].(Object)
	start := Object{
		"mode":             benchmark.ProjectMode,
		"exam_protocol":    examproto.ExamProtocolBenchmarkV1,
		"exam":             "x0001",
		"evaluation_id":    evalID,
		"include_baseline": includeBaseline,
		"score_direction":  p.Project.Pack.Manifest.Score.Direction,
		"objects":          objects,
		"comparisons":      compsCanon,
		"protocol":         p.Inputs["protocol"],
		"schedule":         schedVal,
		"schedule_digest":  schedDigest,
		"tasks":            examTasksAny,
		"settings":         settings,
		"limits":           p.Inputs["limits"],
		"solver_model":     p.Project.Agent.Model,
		"solver_settings":  p.Inputs["settings"],
		"scenario_hash":    sceneHash,
	}
	data := Object{
		"mode":             benchmark.ProjectMode,
		"registration":     reg["plan_id"],
		"include_baseline": includeBaseline,
		"start":            start,
		"rounds":           sources,
		"deliveries":       deliveries,
		"runs":             runs,
		"max_runs":         maxRuns,
	}
	if runs > 0 {
		id, dErr := identity.Digest(data)
		if dErr != nil {
			return nil, dErr
		}
		data["plan_id"], data["next_action"] = id, "confirm_common_exam"
	} else {
		data["plan_id"], data["next_action"] = nil, "results"
	}

	manifestObj, err := wire(Object{
		"schema":           1,
		"kind":             "study_delivery_manifest",
		"registration":     reg["plan_id"],
		"seal_plan_id":     data["plan_id"],
		"product":          benchmarkDefaultSolverProductID(p),
		"include_baseline": includeBaseline,
		"deliveries":       deliveries,
		"comparisons":      compsCanon,
	})
	if err != nil {
		return nil, err
	}
	manifestRaw, err := json.MarshalIndent(manifestObj, "", "  ")
	if err != nil {
		return nil, err
	}
	manifestPath := filepath.Join(s.State, "deliveries", "manifest.json")
	if old != nil {
		if !sameStudy(old, data) {
			return nil, errors.New("PLAN_CHANGED: sealed objects changed")
		}
		existingRaw, rErr := os.ReadFile(manifestPath)
		if rErr != nil {
			return nil, errors.New("PLAN_CHANGED: sealed delivery manifest missing")
		}
		existingVal, dErr := identity.Decode(existingRaw)
		if dErr != nil || !sameStudy(existingVal, manifestObj) {
			return nil, errors.New("PLAN_CHANGED: sealed delivery manifest tampered")
		}
		return old, nil
	}
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0o700); err != nil {
		return nil, err
	}
	if err := os.WriteFile(manifestPath, append(manifestRaw, '\n'), 0o400); err != nil {
		return nil, err
	}
	return data, s.append(event{"study_sealed", data})
}
