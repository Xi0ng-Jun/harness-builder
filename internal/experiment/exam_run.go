package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/exam"
	"harness-builder/internal/examproto"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
	"harness-builder/internal/plan"
)

type localExamState struct {
	sittings     []*localSitting
	studyRound   bool
	studyApprove Object
	delivered    Object
	deliveredVer string
	deliveredHsh string
	headHash     string
	headCount    int
}

type localSitting struct {
	start       Object
	backend     Object
	examRef     string
	ended       bool
	endKind     string
	runs        []Object
	mirroredSeq int
	seenSeq     map[int]bool
}

func readLocalExamState(logDir string) (*localExamState, error) {
	st := &localExamState{}
	var cur *localSitting
	var lastNom Object
	head, err := ledger.Read(logDir, func(r ledger.Record) error {
		v, err := identity.Decode(r.Data)
		if err != nil {
			return err
		}
		d, _ := v.(Object)
		switch r.Kind {
		case "study_round":
			st.studyRound = true
		case "study_exam_approved":
			st.studyApprove = d
		case "delivery_designated":
			lastNom = d
		case "delivery_checked":
			if d["outcome"] == "passed" && lastNom != nil && d["version"] == lastNom["version"] && d["hash"] == lastNom["hash"] {
				st.delivered = d
				st.deliveredVer, _ = d["version"].(string)
				st.deliveredHsh, _ = d["hash"].(string)
			}
		case "exam_started":
			cur = &localSitting{start: d, seenSeq: map[int]bool{}}
			if be, ok := d["backend"].(Object); ok {
				cur.backend = be
				cur.examRef, _ = be["exam_ref"].(string)
			}
			st.sittings = append(st.sittings, cur)
		case "run_finished":
			if cur != nil && d["pool"] == "exam" {
				if rem, ok := d["remote"].(Object); ok {
					if idx := intOf(rem["slot_index"]); !cur.seenSeq[idx] {
						cur.seenSeq[idx] = true
						if idx+1 > cur.mirroredSeq {
							cur.mirroredSeq = idx + 1
						}
					}
				}
			}
		case "exam_run":
			if cur != nil {
				cur.runs = append(cur.runs, d)
			}
		case "exam_finished", "exam_closed":
			if cur != nil {
				cur.ended, cur.endKind = true, r.Kind
				cur = nil
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, ledger.ErrMissing) {
		return nil, err
	}
	st.headHash = head.Hash
	st.headCount = head.Count
	return st, nil
}

// RunExam runs or resumes a blind exam against the configured independent
// exam domain. When common is non-nil, it is a study common exam.
func (s *Session) RunExam(ctx context.Context, common Object, closeOnly bool) (Object, error) {
	if !s.Plan.Project.RemoteExam() {
		return nil, errors.New("Blind exams require an isolated backend; trusted-native cannot run exams.")
	}
	if len(s.locks) != 2 {
		return nil, errors.New("experiment lock not held")
	}
	st, err := readLocalExamState(s.Log)
	if err != nil {
		return nil, err
	}
	if st.studyRound {
		return nil, errors.New("cannot run an exam inside a study round; run study exam on the parent study")
	}
	if common != nil && (st.studyApprove == nil || !sameStudy(st.studyApprove["start"], common)) {
		return nil, errors.New("study common exam requires prior study_exam_approved matching sealed start")
	}
	eb, ok := s.Plan.Inputs["exam_backend"].(Object)
	if !ok {
		return nil, errors.New("PLAN_CHANGED: missing exam_backend in approved plan")
	}
	sceneHash, _ := eb["scenario_hash"].(string)

	var openSit *localSitting
	if len(st.sittings) > 0 && !st.sittings[len(st.sittings)-1].ended {
		openSit = st.sittings[len(st.sittings)-1]
	}

	var start Object
	var resuming bool
	if openSit != nil {
		resuming = true
		start = stripBackend(openSit.start)
		if start["scenario_hash"] != sceneHash {
			return nil, errors.New("EXAM_CHANGED: scenario hash changed since exam began")
		}
	} else {
		if closeOnly {
			return nil, errors.New("NOT_FOUND: no unfinished exam to close")
		}
		uses := s.Plan.Project.Exam.Uses
		if len(st.sittings) >= uses {
			return nil, errors.New("USES_EXHAUSTED: exam uses limit reached")
		}
		if common != nil {
			start = common
		} else {
			if st.delivered == nil {
				return nil, errors.New("DELIVERY_REQUIRED: experiment has not passed a delivery check")
			}
			examID := fmt.Sprintf("x%04d", len(st.sittings)+1)
			if s.Plan.IsBenchmark() {
				var bErr error
				start, bErr = BuildBenchmarkExamStart(s.Plan, examID, st.deliveredVer, st.deliveredHsh)
				if bErr != nil {
					return nil, bErr
				}
			} else {
				v0Hash, _ := s.Plan.Inputs["harness"].(string)
				objects := []any{
					Object{"name": "delivered", "version": st.deliveredVer, "hash": st.deliveredHsh},
					Object{"name": "baseline", "version": "v0", "hash": v0Hash},
				}
				if s.Plan.Project.Exam.WithoutModel {
					objects = append(objects, Object{"name": "delivered-without-model", "version": st.deliveredVer, "hash": st.deliveredHsh, "model": false})
				}
				start = Object{
					"exam":            examID,
					"objects":         objects,
					"tasks":           s.Plan.Project.ExamTasks(),
					"settings":        s.Plan.Inputs["exam"],
					"limits":          s.Plan.Inputs["limits"],
					"solver_model":    s.Plan.Project.Agent.Model,
					"solver_settings": s.Plan.Inputs["settings"],
					"scenario_hash":   sceneHash,
				}
			}
		}
	}

	// Verify local copies of every exam object before talking to the server.
	objDirs, changed := s.checkLocalObjects(start)
	if len(changed) > 0 && !closeOnly {
		reason := fmt.Sprintf("harness folders changed since exam %v began: %s", start["exam"], changed[0])
		if resuming {
			_ = s.append(event{"exam_refused", Object{"reason": reason}})
		}
		return nil, errors.New("EXAM_CHANGED: " + reason)
	}

	cli, err := dialExamClient(ctx, s.Plan.Project)
	if err != nil {
		return nil, err
	}
	defer cli.close()

	examRef := ""
	if openSit != nil {
		examRef = openSit.examRef
	}
	if !closeOnly && examRef == "" {
		// Upload all distinct objects (content-addressed and idempotent).
		uploaded := map[string]bool{}
		for _, item := range start["objects"].([]any) {
			o := item.(Object)
			name := o["name"].(string)
			hash := o["hash"].(string)
			if uploaded[hash] {
				continue
			}
			if err := cli.uploadObject(ctx, hash, objDirs[name]); err != nil {
				return nil, err
			}
			uploaded[hash] = true
		}
		reqDigest, err := identity.Digest(Object{"start": start, "plan_id": s.Plan.ID, "exam": start["exam"]})
		if err != nil {
			return nil, err
		}
		var started examproto.StartOK
		purpose := "exam"
		if common != nil {
			purpose = "study_exam"
		}
		binding, err := s.Plan.ExamBinding()
		if err != nil {
			return nil, err
		}
		planPayload := Object{"plan_id": s.Plan.ID, "purpose": purpose, "binding": binding["digest"], "pack": eb["pack"]}
		if s.Plan.IsBenchmark() {
			planPayload["exam_protocol"] = examproto.ExamProtocolBenchmarkV1
		}
		if err := cli.conn.Call(ctx, examproto.TypeStart, examproto.StartRequest{
			Request: "req-" + reqDigest[:24],
			Plan:    planPayload,
			Start:   start,
		}, &started); err != nil {
			return nil, err
		}
		if err := examproto.VerifyRecord(cli.pub, started.SignedRecord); err != nil {
			return nil, err
		}
		examRef = started.ExamRef
		recorded := Object{}
		for k, v := range start {
			recorded[k] = v
		}
		beObj := Object{
			"fingerprint": cli.fp,
			"exam_ref":    examRef,
			"isolation":   cli.domain,
			"server_seq":  started.Record["server_seq"],
			"sig":         started.Sig,
		}
		if cli.sharedDocker {
			beObj["shared_docker"] = true
		}
		recorded["backend"] = beObj
		if err := s.append(event{"exam_started", recorded}); err != nil {
			return nil, err
		}
		openSit = &localSitting{start: recorded, backend: recorded["backend"].(Object), examRef: examRef, seenSeq: map[int]bool{}}
	}

	// Mirror one signed slot_result: run receipt and exam_run row are written
	// together, keyed by the server's slot index, so a replay never charges
	// or counts a slot twice.
	mirrored := slices.Clone(openSit.runs)
	mirror := func(sr examproto.SignedRecord) error {
		if err := examproto.VerifyRecord(cli.pub, sr); err != nil {
			return err
		}
		if sr.Record["kind"] != "slot_result" || sr.Record["exam_ref"] != examRef {
			return errors.New("unexpected event from exam server")
		}
		idx := intOf(sr.Record["slot_index"])
		if idx < 0 {
			return errors.New("malformed slot_result from exam server")
		}
		if openSit.seenSeq[idx] {
			return nil
		}
		runRec, ok1 := sr.Record["run"].(Object)
		examRec, ok2 := sr.Record["exam_run"].(Object)
		if !ok1 || !ok2 {
			return errors.New("malformed slot_result from exam server")
		}
		runRec["remote"] = Object{
			"slot_index": json.Number(fmt.Sprintf("%d", idx)),
			"server_seq": sr.Record["server_seq"],
			"sig":        sr.Sig,
		}
		if err := s.append(event{"run_finished", runRec}, event{"exam_run", examRec}); err != nil {
			return err
		}
		openSit.seenSeq[idx] = true
		mirrored = append(mirrored, examRec)
		return nil
	}
	// Resume from the first slot index not yet mirrored. Indices already held
	// are skipped when replayed, so a gap (never expected, since the server
	// streams in ledger order) is refilled instead of silently skipped.
	since := int64(firstMissingSlot(openSit.seenSeq))
	// settle verifies the signed closing record and that the results the
	// server signed are exactly those recomputed from the mirrored rows.
	settle := func(resp examproto.Response, kind string) (Object, error) {
		var finSR examproto.SignedRecord
		if err := resp.Decode(&finSR); err != nil {
			return nil, err
		}
		if err := examproto.VerifyRecord(cli.pub, finSR); err != nil {
			return nil, err
		}
		final, _ := finSR.Record["final"].(Object)
		if finSR.Record["kind"] != kind || final == nil {
			return nil, fmt.Errorf("exam server returned malformed %s", kind)
		}
		if isBenchmarkExamStart(start) {
			protoFailed, _ := final["protocol_failed"].(bool)
			var protoReasons []string
			if rawReasons, ok := final["protocol_reasons"].([]any); ok {
				for _, item := range rawReasons {
					if str, ok := item.(string); ok {
						protoReasons = append(protoReasons, str)
					}
				}
			}
			legacyRes, pairedRep, settled, planned, vErr := VerifyAndSummarizeBenchmarkExam(start, mirrored, protoFailed, protoReasons)
			if vErr != nil {
				return nil, fmt.Errorf("benchmark exam verification failed: %w", vErr)
			}
			if kind == "exam_finished" && settled != planned {
				return nil, errors.New("exam server finished with unsettled benchmark slots")
			}
			if !sameStudy(legacyRes, final["results"]) || !sameStudy(pairedRep, final["paired_report"]) {
				return nil, errors.New("exam results mismatch server signed benchmark summary")
			}
			return final, nil
		}
		recomputed, err := exam.Results(start, mirrored)
		if err != nil || !sameStudy(recomputed, final["results"]) {
			return nil, errors.New("exam results mismatch server signed summary")
		}
		return final, nil
	}

	if closeOnly {
		resp, err := cli.conn.Stream(ctx, examproto.TypeClose, examproto.CloseRequest{ExamRef: examRef, Since: since}, mirror)
		if err != nil {
			return nil, err
		}
		final, err := settle(resp, "exam_closed")
		if err != nil {
			return nil, err
		}
		if len(changed) > 0 {
			final["changed_since_start"] = changed
		}
		return final, s.append(event{"exam_closed", final})
	}

	if resuming {
		if err := s.append(event{"exam_continued", Object{"exam": start["exam"]}}); err != nil {
			return nil, err
		}
	}

	resp, err := cli.conn.Stream(ctx, examproto.TypeSit, examproto.SitRequest{ExamRef: examRef, Since: since}, mirror)
	if err != nil {
		return nil, err
	}
	final, err := settle(resp, "exam_finished")
	if err != nil {
		return nil, err
	}
	if err := s.append(event{"exam_finished", final}); err != nil {
		return nil, err
	}
	return final, nil
}

// ExamIsolation reports the isolation of the latest exam sitting recorded in
// this session ("separate-uid", "remote" or "same-user-test"), or "".
func (s *Session) ExamIsolation() string {
	st, err := readLocalExamState(s.Log)
	if err != nil || len(st.sittings) == 0 {
		return ""
	}
	kind, _ := st.sittings[len(st.sittings)-1].backend["isolation"].(string)
	return kind
}

// firstMissingSlot is the length of the contiguous prefix 0..n-1 of mirrored
// slot indices.
func firstMissingSlot(seen map[int]bool) int {
	n := 0
	for seen[n] {
		n++
	}
	return n
}

func (s *Session) checkLocalObjects(start Object) (map[string]string, []any) {
	dirs := map[string]string{}
	var changed []any
	list, _ := start["objects"].([]any)
	for _, item := range list {
		o, _ := item.(Object)
		name, _ := o["name"].(string)
		ver, _ := o["version"].(string)
		hash, _ := o["hash"].(string)
		dir := filepath.Join(s.State, "harness/versions", ver)
		dirs[name] = dir
		if got, err := identity.Tree(dir); err != nil || got != hash {
			changed = append(changed, name)
		}
	}
	return dirs, changed
}

func stripBackend(start Object) Object {
	out := Object{}
	for k, v := range start {
		if k != "backend" {
			out[k] = v
		}
	}
	return out
}

// CloseExam wraps RunExam in close-only mode.
func (s *Session) CloseExam(ctx context.Context) (Object, error) {
	return s.RunExam(ctx, nil, true)
}

// Ensure no HB_EXAM_* variable ever leaks into child processes.
func stripExamEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, e := range env {
		if strings.HasPrefix(e, "HB_EXAM_") {
			continue
		}
		out = append(out, e)
	}
	return out
}

// BuildBenchmarkExamStart constructs the deterministic paired exam start
// payload for a delivered single benchmark experiment.
func BuildBenchmarkExamStart(p *plan.Plan, examID, deliveredVer, deliveredHash string) (Object, error) {
	if p == nil || !p.IsBenchmark() {
		return nil, errors.New("BENCHMARK_CONFIG: BuildBenchmarkExamStart requires a benchmark plan")
	}
	if p.Project.Protocol == nil {
		return nil, errors.New("PROTOCOL_INVALID: configure [benchmark] protocol in project.toml before running a benchmark exam")
	}
	eb, ok := p.Inputs["exam_backend"].(Object)
	if !ok {
		return nil, errors.New("PLAN_CHANGED: missing exam_backend in approved benchmark plan")
	}
	sceneHash, _ := eb["scenario_hash"].(string)
	v0Hash, _ := p.Inputs["harness"].(string)

	objects := []any{
		Object{"name": "delivered", "version": deliveredVer, "hash": deliveredHash},
		Object{"name": "baseline", "version": "v0", "hash": v0Hash},
	}
	arms := []string{"baseline", "delivered"}
	armsAny := []any{"baseline", "delivered"}
	if p.Project.Exam.WithoutModel {
		objects = append(objects, Object{"name": "delivered-without-model", "version": deliveredVer, "hash": deliveredHash, "model": false})
		arms = append(arms, "delivered-without-model")
		armsAny = append(armsAny, "delivered-without-model")
	}
	examComps := []exam.ComparisonSpec{{ID: "exam", Pool: "exam", Arms: arms}}
	compsCanon := []any{Object{"id": "exam", "pool": "exam", "arms": armsAny}}

	examTasks := p.Project.ExamTasks()
	examTasksAny := make([]any, len(examTasks))
	for i, t := range examTasks {
		examTasksAny[i] = t
	}
	bindingObj, err := p.ExamBinding()
	if err != nil {
		return nil, err
	}
	evalID, err := ComputeBenchmarkExamEvalID("exam", examTasks, objects, compsCanon, p.Inputs["protocol"], true, practiceText(bindingObj, "digest"))
	if err != nil {
		return nil, err
	}
	examProto := benchmarkExamProtocolFromPlan(p)
	spec := exam.Spec{
		EvaluationID: evalID,
		Protocol:     examProto,
		Comparisons:  examComps,
		Tasks:        examTasks,
	}
	blocks, err := exam.BuildSchedule(spec)
	if err != nil {
		return nil, wrapScheduleError(err)
	}
	schedDigest, err := exam.ScheduleDigest(blocks)
	if err != nil {
		return nil, err
	}
	schedRaw, err := exam.CanonicalSchedule(blocks)
	if err != nil {
		return nil, err
	}
	schedVal, err := identity.Decode(schedRaw)
	if err != nil {
		return nil, err
	}
	start := Object{
		"mode":             benchmark.ProjectMode,
		"exam_protocol":    examproto.ExamProtocolBenchmarkV1,
		"exam":             examID,
		"evaluation_id":    evalID,
		"include_baseline": true,
		"score_direction":  p.Project.Pack.Manifest.Score.Direction,
		"objects":          objects,
		"comparisons":      compsCanon,
		"protocol":         p.Inputs["protocol"],
		"schedule":         schedVal,
		"schedule_digest":  schedDigest,
		"tasks":            examTasksAny,
		"settings":         p.Inputs["exam"],
		"limits":           p.Inputs["limits"],
		"solver_model":     p.Project.Agent.Model,
		"solver_settings":  p.Inputs["settings"],
		"scenario_hash":    sceneHash,
	}
	return wire(start)
}

// ExamBlind reports whether the latest exam sitting ran in a verified isolated
// blind domain (separate-uid without shared rootful Docker, or remote host).
func (s *Session) ExamBlind() bool {
	st, err := readLocalExamState(s.Log)
	if err != nil || len(st.sittings) == 0 {
		return false
	}
	be := st.sittings[len(st.sittings)-1].backend
	iso, _ := be["isolation"].(string)
	return isVerifiedBlindIsolation(iso) && be["shared_docker"] != true
}

// ExamNonBlindNotice returns the accurate non-blind warning string for the latest sitting.
func (s *Session) ExamNonBlindNotice() string {
	st, err := readLocalExamState(s.Log)
	if err == nil && len(st.sittings) > 0 && st.sittings[len(st.sittings)-1].backend["shared_docker"] == true {
		return "未隔离（共享高权限 Docker daemon，非盲考） / Not isolated (shared privileged Docker daemon, not a blind exam)"
	}
	return "未隔离（同用户测试，非盲考） / Not isolated (same-user test, not a blind exam)"
}
