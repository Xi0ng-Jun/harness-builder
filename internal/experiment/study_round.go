package experiment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"time"

	"harness-builder/internal/identity"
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
