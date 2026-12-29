package experiment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"time"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/clockmono"
	"harness-builder/internal/exam"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

// PairedRecoveryReport summarizes the C1 recovery decision taken for every
// previously touched block in the evaluation ledger.
type PairedRecoveryReport struct {
	BlockActions     map[string]string `json:"block_actions"`
	SettledBlocks    []string          `json:"settled_blocks"`
	RequeuedBlocks   []string          `json:"requeued_blocks"`
	RescoredBlocks   []string          `json:"rescored_blocks"`
	BackfilledBlocks []string          `json:"backfilled_blocks"`
	IncompleteBlocks map[string]string `json:"incomplete_blocks"`
}

type c1ArmTrace struct {
	arm            string
	runID          string
	runUID         string
	runDir         string
	baseRecord     Object
	hasIntent      bool
	abortedState   string
	agentStarted   bool
	startedAt      time.Time
	pid            int
	startRecovered bool
	monoOffsetNS   int64
	hasMonoOffset  bool
	startOrder     int
	subSaved       bool
	subHash        string
	endedAt        time.Time
	scoreSaved     bool
	judgeHash      string
	gradeDigest    string
	batchCommitted bool
	slotResult     SlotResult
}

type c1BlockTrace struct {
	blockID          string
	reserveSeq       int
	settledSeq       int
	acquiredAt       time.Time
	arms             map[string]*c1ArmTrace
	settled          bool
	markedIncomplete bool
	incompleteReason string
}

type c1TimelineEvent struct {
	seq           int
	reserveSeq    int
	kind          string
	blockID       string
	arm           string
	operator      string
	at            time.Time
	monoOffsetNS  int64
	hasMonoOffset bool
}

// ReplayReadOnly reconstructs observations, incomplete arm states, and
// dispatcher status chronologically from the ledger without mutating disk or
// appending recovery records (used by `compare status` and `compare results`).
func (ps *PairedSitting) ReplayReadOnly() (Object, error) {
	_, usageTotals, err := ps.parseAndApplyC1Ledger(context.Background(), nil, false)
	return usageTotals, err
}

// Recover inspects the single-writer ledger and run directories and executes
// the exact Section C1 crash-recovery action for every block.
func (ps *PairedSitting) Recover(ctx context.Context) (*PairedRecoveryReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	pack, err := ps.cfg.Runtime.benchmarkPack()
	if err != nil {
		return nil, err
	}
	rep, _, err := ps.parseAndApplyC1Ledger(ctx, pack, true)
	return rep, err
}

func (ps *PairedSitting) parseAndApplyC1Ledger(ctx context.Context, pack *benchmark.Pack, writeRecovery bool) (*PairedRecoveryReport, Object, error) {
	rt := ps.cfg.Runtime
	traces := map[string]*c1BlockTrace{}
	byRunUID := map[string]*c1ArmTrace{}
	var timeline []c1TimelineEvent
	var committed []SlotResult
	var pendingRun Object
	usageTotals := Object{"requests": int64(0), "input_tokens": int64(0), "output_tokens": int64(0), "seconds": 0.0}

	_, err := ledger.Read(rt.Log, func(rec ledger.Record) error {
		val, dErr := identity.Decode(rec.Data)
		if dErr != nil {
			return dErr
		}
		data, ok := val.(Object)
		if !ok {
			return nil
		}
		if evID, hasEv := data["evaluation_id"].(string); hasEv && evID != "" && evID != ps.cfg.Spec.EvaluationID {
			return nil
		}
		bid, _ := data["block_id"].(string)
		armID, _ := data["arm"].(string)
		uid, _ := data["run_uid"].(string)

		switch rec.Kind {
		case "block_reserved":
			if _, known := ps.blocksByID[bid]; !known {
				return nil
			}
			var acq time.Time
			if s, ok := data["acquired_at"].(string); ok {
				acq, _ = time.Parse(time.RFC3339Nano, s)
			}
			traces[bid] = &c1BlockTrace{blockID: bid, reserveSeq: rec.Seq, acquiredAt: acq, arms: map[string]*c1ArmTrace{}}
			timeline = append(timeline, c1TimelineEvent{seq: rec.Seq, reserveSeq: rec.Seq, kind: "block_reserved", blockID: bid, at: acq})
		case "block_requeued":
			delete(traces, bid)
		case "block_incomplete":
			if bt := traces[bid]; bt != nil {
				bt.markedIncomplete = true
				bt.incompleteReason, _ = data["reason"].(string)
			}
		case "run_started":
			bt := traces[bid]
			if bt == nil {
				return nil
			}
			runID, _ := data["run"].(string)
			area, _ := data["area"].(string)
			if area == "" {
				area = ps.cfg.Area
			}
			at := &c1ArmTrace{
				arm: armID, runID: runID, runUID: uid,
				runDir: filepath.Join(rt.State, area, "runs", runID), baseRecord: data,
			}
			bt.arms[armID] = at
			if uid != "" {
				byRunUID[uid] = at
			}
		case "launch_intent":
			if bt := traces[bid]; bt != nil && bt.arms[armID] != nil {
				bt.arms[armID].hasIntent = true
			}
		case "launch_aborted":
			if bt := traces[bid]; bt != nil && bt.arms[armID] != nil {
				bt.arms[armID].abortedState, _ = data["start_state"].(string)
			}
		case "agent_started":
			if bt := traces[bid]; bt != nil && bt.arms[armID] != nil {
				at := bt.arms[armID]
				at.agentStarted = true
				if s, ok := data["started_at"].(string); ok {
					at.startedAt, _ = time.Parse(time.RFC3339Nano, s)
				}
				if off, hasOff := int64Of(data["mono_offset_ns"]); hasOff {
					at.monoOffsetNS = off
					at.hasMonoOffset = true
				}
				at.startOrder = intOf(data["start_order"])
				if pid, ok := int64Of(data["pid"]); ok {
					at.pid = int(pid)
				}
				timeline = append(timeline, c1TimelineEvent{
					seq: rec.Seq, reserveSeq: bt.reserveSeq, kind: "agent_started",
					blockID: bid, arm: armID, at: at.startedAt,
					monoOffsetNS: at.monoOffsetNS, hasMonoOffset: at.hasMonoOffset,
				})
			}
		case "skew_breach":
			var breachAt time.Time
			if s, ok := data["at"].(string); ok {
				breachAt, _ = time.Parse(time.RFC3339Nano, s)
			}
			rSeq := 0
			if bt := traces[bid]; bt != nil {
				rSeq = bt.reserveSeq
			}
			timeline = append(timeline, c1TimelineEvent{
				seq: rec.Seq, reserveSeq: rSeq, kind: "skew_breach", blockID: bid, at: breachAt,
			})
		case "submission_saved":
			if bt := traces[bid]; bt != nil && bt.arms[armID] != nil {
				at := bt.arms[armID]
				at.subSaved = true
				at.subHash, _ = data["submission_hash"].(string)
				if s, ok := data["ended_at"].(string); ok {
					at.endedAt, _ = time.Parse(time.RFC3339Nano, s)
				}
			}
		case "score_saved":
			if bt := traces[bid]; bt != nil && bt.arms[armID] != nil {
				at := bt.arms[armID]
				at.scoreSaved = true
				at.judgeHash, _ = data["judge_hash"].(string)
				at.gradeDigest, _ = data["grade_digest"].(string)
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
		case ps.cfg.RowKind:
			if pendingRun != nil && pendingRun["run"] == data["run"] {
				sr := SlotResult{Index: len(committed), Run: pendingRun, Exam: data}
				committed = append(committed, sr)
				if at := byRunUID[uid]; at != nil {
					at.batchCommitted = true
					at.slotResult = sr
				} else if bt := traces[bid]; bt != nil && bt.arms[armID] != nil {
					bt.arms[armID].batchCommitted = true
					bt.arms[armID].slotResult = sr
				}
				pendingRun = nil
			}
		case "block_settled":
			if bt := traces[bid]; bt != nil {
				bt.settled = true
				bt.settledSeq = rec.Seq
				timeline = append(timeline, c1TimelineEvent{
					seq: rec.Seq, reserveSeq: bt.reserveSeq, kind: "block_settled", blockID: bid,
				})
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
			timeline = append(timeline, c1TimelineEvent{
				seq: rec.Seq, kind: "skew_acknowledged", blockID: bid, operator: op, at: ackAt,
			})
		}
		return nil
	})
	if err != nil && !errors.Is(err, ledger.ErrMissing) {
		return nil, nil, err
	}
	if timeline, err = ps.recoverStartsFromMarkers(traces, timeline, writeRecovery); err != nil {
		return nil, nil, err
	}

	ps.ledgerMu.Lock()
	ps.results = committed
	ps.ledgerMu.Unlock()

	rep, err := ps.applyC1ChronologicalRecovery(ctx, pack, traces, timeline, writeRecovery)
	return rep, usageTotals, err
}

func classifyC1Block(b exam.Block, bt *c1BlockTrace) (rowKind string, anyIntent, anyStarted bool) {
	if bt.settled {
		return "settled", true, true
	}
	allProvenNotStarted := true
	allHaveSubmission := true
	for _, armID := range b.OrderedArms {
		at := bt.arms[armID]
		if at == nil {
			allHaveSubmission = false
			continue
		}
		if at.hasIntent {
			anyIntent = true
			if at.agentStarted || at.abortedState != "not_started" {
				allProvenNotStarted = false
			}
		}
		if at.agentStarted {
			anyStarted = true
			allProvenNotStarted = false
		}
		if !at.subSaved && !at.scoreSaved && !at.batchCommitted && !hasSavedRecordOrSubmission(at.runDir) {
			allHaveSubmission = false
		}
	}
	if !anyIntent || (!anyStarted && allProvenNotStarted) {
		return "requeue", anyIntent, anyStarted
	}
	if allHaveSubmission {
		return "recover_submissions", anyIntent, anyStarted
	}
	return "incomplete", anyIntent, anyStarted
}

func (ps *PairedSitting) applyC1ChronologicalRecovery(
	ctx context.Context, pack *benchmark.Pack, traces map[string]*c1BlockTrace, timeline []c1TimelineEvent, writeRecovery bool,
) (*PairedRecoveryReport, error) {
	defer ps.clock.ClearOverride()

	rep := &PairedRecoveryReport{
		BlockActions:     map[string]string{},
		IncompleteBlocks: map[string]string{},
	}

	blockClass := map[string]string{}
	blockIntent := map[string]bool{}
	blockStarted := map[string]bool{}
	for bid, bt := range traces {
		b, ok := ps.blocksByID[bid]
		if !ok {
			continue
		}
		cls, anyIntent, anyStarted := classifyC1Block(b, bt)
		blockClass[bid] = cls
		blockIntent[bid] = anyIntent
		blockStarted[bid] = anyStarted
	}

	// 1. Chronological replay of active (non-requeued) blocks, starts, watchdog breaches,
	// settlements, and skew acknowledgments in exact ledger sequence order.
	for _, ev := range timeline {
		if ev.kind == "skew_acknowledged" {
			if !ev.at.IsZero() {
				ps.clock.SetOverride(ev.at)
			}
			_ = ps.dispatcher.AckSkew(ev.blockID, ev.operator)
			continue
		}
		bt := traces[ev.blockID]
		if bt == nil || (ev.reserveSeq != 0 && bt.reserveSeq != ev.reserveSeq) {
			continue
		}
		if blockClass[ev.blockID] == "requeue" {
			continue
		}
		switch ev.kind {
		case "block_reserved":
			if !ev.at.IsZero() {
				ps.clock.SetOverride(ev.at)
			}
			if _, err := ps.dispatcher.TryAcquire(ev.blockID); err != nil {
				return nil, wrapScheduleError(err)
			}
		case "agent_started":
			startAt := ev.at
			if ev.hasMonoOffset && !bt.acquiredAt.IsZero() {
				startAt = bt.acquiredAt.Add(time.Duration(ev.monoOffsetNS))
			}
			// Replay the recorded start instant itself; the dispatcher orders
			// arms by it, independent of ledger arrival order.
			var err error
			if startAt.IsZero() {
				err = ps.dispatcher.MarkStarted(ev.blockID, ev.arm)
			} else {
				ps.clock.SetOverride(startAt)
				err = ps.dispatcher.MarkStartedAt(ev.blockID, ev.arm, startAt)
			}
			if err != nil {
				return nil, err
			}
		case "skew_breach":
			if !ev.at.IsZero() {
				ps.clock.SetOverride(ev.at)
			}
			ps.dispatcher.CheckWatchdog()
		case "block_settled":
			if err := ps.dispatcher.CompleteBlock(ev.blockID); err != nil {
				return nil, err
			}
		}
	}

	// 2. Apply C1 recovery actions for every touched block.
	for _, b := range ps.cfg.Blocks {
		bt := traces[b.ID]
		if bt == nil {
			continue
		}
		switch blockClass[b.ID] {
		case "settled":
			rep.BlockActions[b.ID] = "settled"
			rep.SettledBlocks = append(rep.SettledBlocks, b.ID)

		case "requeue":
			if writeRecovery {
				reason := "no_launch_intent"
				if blockIntent[b.ID] {
					reason = "proven_not_started"
				}
				if err := ps.appendEvents(event{"block_requeued", Object{
					"evaluation_id": ps.cfg.Spec.EvaluationID,
					"block_id":      b.ID,
					"reason":        reason,
				}}); err != nil {
					return nil, err
				}
			}
			rep.BlockActions[b.ID] = "requeued"
			rep.RequeuedBlocks = append(rep.RequeuedBlocks, b.ID)

		case "recover_submissions":
			if !writeRecovery {
				continue
			}
			action, err := ps.recoverCompletedSubmissionsBlock(ctx, pack, b, bt)
			if err != nil {
				return nil, err
			}
			rep.BlockActions[b.ID] = action
			if action == "rescored" {
				rep.RescoredBlocks = append(rep.RescoredBlocks, b.ID)
			} else {
				rep.BackfilledBlocks = append(rep.BackfilledBlocks, b.ID)
			}

		case "incomplete":
			reason := bt.incompleteReason
			if reason == "" {
				if blockStarted[b.ID] {
					reason = "interrupted_after_agent_started"
				} else {
					reason = "start_unconfirmed"
				}
			}
			for _, armID := range b.OrderedArms {
				at := bt.arms[armID]
				if at == nil {
					continue
				}
				hasSub := at.subSaved || at.scoreSaved || hasSavedRecordOrSubmission(at.runDir)
				if writeRecovery && !at.batchCommitted && hasSub {
					if _, err := ps.recoverSingleArm(ctx, pack, b, at, 0); err != nil {
						return nil, err
					}
					at.batchCommitted = true
				}
				if !at.batchCommitted && !hasSub && (at.hasIntent || at.agentStarted) {
					execStatus := "start_unconfirmed"
					switch {
					case at.agentStarted:
						execStatus = "crashed"
					case at.abortedState == string(StartNotStarted):
						execStatus = string(StartNotStarted)
					}
					startOrder := at.startOrder
					if startOrder == 0 && at.agentStarted {
						startOrder = ps.startOrderOf(b.ID, armID)
					}
					ps.recordIncompleteArm(b.ID, armID, incompleteArmInfo{
						execStatus: execStatus,
						reason:     reason,
						runUID:     at.runUID,
						startedAt:  at.startedAt,
						startOrder: startOrder,
					})
				}
			}
			if writeRecovery && !bt.markedIncomplete {
				if err := ps.appendEvents(event{"block_incomplete", Object{
					"evaluation_id": ps.cfg.Spec.EvaluationID,
					"block_id":      b.ID,
					"reason":        reason,
				}}); err != nil {
					return nil, err
				}
			}
			// Do NOT CompleteBlock on an incomplete block: hold RoundBarrier & pause globally.
			ps.markBlockIncomplete(b.ID, reason)
			rep.BlockActions[b.ID] = "incomplete"
			rep.IncompleteBlocks[b.ID] = reason
		}
	}

	ps.ledgerMu.Lock()
	ps.emittedAlerts = len(ps.dispatcher.Status().Alerts)
	if writeRecovery {
		ps.recovered = true
	}
	ps.ledgerMu.Unlock()
	return rep, nil
}

func hasSavedRecordOrSubmission(runDir string) bool {
	if runDir == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(runDir, "record.json")); err == nil {
		return true
	}
	if _, err := os.Stat(filepath.Join(runDir, "submission", benchmark.SubmissionManifestFile)); err == nil {
		if _, uErr := os.Stat(filepath.Join(runDir, "usage.json")); uErr == nil {
			return true
		}
	}
	if _, err := os.Stat(filepath.Join(runDir, "submission_error.json")); err == nil {
		if _, uErr := os.Stat(filepath.Join(runDir, "usage.json")); uErr == nil {
			return true
		}
	}
	return false
}

func (ps *PairedSitting) recoverCompletedSubmissionsBlock(ctx context.Context, pack *benchmark.Pack, b exam.Block, bt *c1BlockTrace) (string, error) {
	stBefore := ps.dispatcher.Status()
	sr := stBefore.Starts[b.ID]

	action := "backfilled"
	for _, armID := range b.OrderedArms {
		at := bt.arms[armID]
		if at.batchCommitted {
			continue
		}
		armAction, err := ps.recoverSingleArm(ctx, pack, b, at, sr.SkewMS)
		if err != nil {
			return "", err
		}
		if armAction == "rescored" {
			action = "rescored"
		}
	}
	if err := ps.dispatcher.CompleteBlock(b.ID); err != nil {
		return "", err
	}
	st := ps.dispatcher.Status()
	sr = st.Starts[b.ID]
	if err := ps.appendEvents(event{"block_settled", Object{
		"evaluation_id": ps.cfg.Spec.EvaluationID,
		"block_id":      b.ID,
		"pool":          b.Pool,
		"actual_order":  sr.ActualOrder,
		"skew_ms":       sr.SkewMS,
		"reversed":      sr.Reversed,
	}}); err != nil {
		return "", err
	}
	return action, nil
}

func (ps *PairedSitting) recoverSingleArm(ctx context.Context, pack *benchmark.Pack, b exam.Block, at *c1ArmTrace, skewMS int64) (string, error) {
	armSpec := ps.cfg.Arms[at.arm]
	wantJH, err := benchmark.JudgeHash(pack, b.Task, "score")
	if err != nil {
		return "", err
	}

	// Check if score/evidence.json is already intact on disk (Row 4: backfill without re-scoring!).
	gradePath := filepath.Join(at.runDir, benchmark.GradeFile)
	haveValidScore := false
	var diskGrade *benchmark.Grade
	var diskGradeDigest string
	if g, gErr := benchmark.ReadGrade(gradePath); gErr == nil && g.JudgeHash == wantJH {
		d, fErr := identity.File(gradePath)
		if fErr == nil && (at.gradeDigest == "" || at.gradeDigest == d) {
			if at.subHash == "" || g.SubmissionHash == at.subHash {
				haveValidScore = true
				diskGrade = g
				diskGradeDigest = d
			}
		}
	}

	action := "backfilled"
	if !haveValidScore {
		// Row 3: Intact submission & receipt, score missing -> rescore original submission only, ZERO model permission!
		action = "rescored"
		if _, uErr := os.Stat(filepath.Join(at.runDir, "usage.json")); uErr != nil {
			return "", fmt.Errorf("INCOMPLETE: missing settled gateway receipt for %s", at.runUID)
		}
		if _, err := os.Stat(filepath.Join(at.runDir, "submission", benchmark.SubmissionManifestFile)); err == nil {
			sub, rErr := benchmark.ReadSubmission(filepath.Join(at.runDir, "submission"))
			if rErr != nil {
				return "", rErr
			}
			if at.subHash != "" && sub.Digest != at.subHash {
				return "", errors.New("SUBMISSION_INVALID: submission digest mismatch during recovery")
			}
		} else if _, err := os.Stat(filepath.Join(at.runDir, "submission_error.json")); err != nil {
			return "", fmt.Errorf("INCOMPLETE: missing submission for %s", at.runUID)
		}

		scoreRes, invalidRes, g, gDigest, sErr := ps.scoreSavedSubmissionOnly(ctx, pack, at.runDir, b.Task, armSpec.NoModel)
		if sErr != nil {
			return "", sErr
		}
		diskGrade = g
		diskGradeDigest = gDigest
		if err := ps.appendEvents(event{"score_saved", Object{
			"evaluation_id":   ps.cfg.Spec.EvaluationID,
			"block_id":        b.ID,
			"arm":             at.arm,
			"run":             at.runID,
			"run_uid":         at.runUID,
			"submission_hash": emptyToNil(g.SubmissionHash),
			"judge_hash":      g.JudgeHash,
			"grade_digest":    gDigest,
			"grade_status":    g.GradeStatus,
			"validity":        g.Validity,
			"raw_score":       derefFloatOrNil(g.RawScore),
			"infra_ok":        g.InfraOK,
		}}); err != nil {
			return "", err
		}
		rec, bErr := ps.buildOrVerifyDiskRecord(at, armSpec, b, diskGrade, diskGradeDigest, scoreRes, invalidRes)
		if bErr != nil {
			return "", bErr
		}
		return action, ps.commitArmBatch(b, armSpec, at.runDir, rec, skewMS)
	}

	// Row 4: Score (and possibly record.json) already on disk -> verify links & hash, idempotently backfill!
	if !at.scoreSaved {
		if err := ps.appendEvents(event{"score_saved", Object{
			"evaluation_id":   ps.cfg.Spec.EvaluationID,
			"block_id":        b.ID,
			"arm":             at.arm,
			"run":             at.runID,
			"run_uid":         at.runUID,
			"submission_hash": emptyToNil(diskGrade.SubmissionHash),
			"judge_hash":      diskGrade.JudgeHash,
			"grade_digest":    diskGradeDigest,
			"grade_status":    diskGrade.GradeStatus,
			"validity":        diskGrade.Validity,
			"raw_score":       derefFloatOrNil(diskGrade.RawScore),
			"infra_ok":        diskGrade.InfraOK,
		}}); err != nil {
			return "", err
		}
	}
	rec, err := ps.buildOrVerifyDiskRecord(at, armSpec, b, diskGrade, diskGradeDigest, nil, nil)
	if err != nil {
		return "", err
	}
	return action, ps.commitArmBatch(b, armSpec, at.runDir, rec, skewMS)
}

func (ps *PairedSitting) buildOrVerifyDiskRecord(at *c1ArmTrace, armSpec PairedArmSpec, b exam.Block, g *benchmark.Grade, gradeDigest string, scoreRes, invalidRes Object) (Object, error) {
	usageRaw, err := os.ReadFile(filepath.Join(at.runDir, "usage.json"))
	if err != nil {
		return nil, fmt.Errorf("INCOMPLETE: missing settled gateway receipt usage.json for %s: %w", at.runUID, err)
	}
	usageVal, err := identity.Decode(usageRaw)
	usageObj, okUsage := usageVal.(Object)
	if err != nil || !okUsage {
		return nil, errors.New("HISTORY_INVALID: corrupt usage.json during recovery")
	}

	// Verify on-disk submission snapshot integrity and digest link before trusting Row 4 backfill.
	if _, err := os.Stat(filepath.Join(at.runDir, "submission", benchmark.SubmissionManifestFile)); err == nil {
		sub, rErr := benchmark.ReadSubmission(filepath.Join(at.runDir, "submission"))
		if rErr != nil {
			return nil, rErr
		}
		if (at.subHash != "" && sub.Digest != at.subHash) || (g.SubmissionHash != "" && sub.Digest != g.SubmissionHash) {
			return nil, errors.New("SUBMISSION_INVALID: on-disk submission digest disagrees with grade or ledger during recovery")
		}
	} else if _, err := os.Stat(filepath.Join(at.runDir, "submission_error.json")); err != nil {
		return nil, fmt.Errorf("INCOMPLETE: missing submission snapshot for %s during recovery", at.runUID)
	}

	recPath := filepath.Join(at.runDir, "record.json")
	if raw, err := os.ReadFile(recPath); err == nil {
		val, dErr := identity.Decode(raw)
		rec, ok := val.(Object)
		if dErr != nil || !ok {
			return nil, errors.New("HISTORY_INVALID: corrupt record.json during recovery")
		}
		if rec["run"] != at.runID ||
			(at.runUID != "" && rec["run_uid"] != at.runUID) ||
			rec["task"] != b.Task ||
			rec["block_id"] != b.ID ||
			rec["arm"] != armSpec.ID ||
			rec["harness_hash"] != armSpec.HarnessHash ||
			rec["judge_hash"] != g.JudgeHash ||
			rec["grade_digest"] != gradeDigest ||
			rec["submission_hash"] != emptyToNil(g.SubmissionHash) {
			return nil, errors.New("HISTORY_INVALID: record.json link or hash mismatch during Row 4 recovery")
		}
		recUsage, _ := rec["usage"].(Object)
		r1, ok1 := int64Of(recUsage["requests"])
		r2, ok2 := int64Of(usageObj["requests"])
		in1, _ := int64Of(recUsage["input_tokens"])
		in2, _ := int64Of(usageObj["input_tokens"])
		out1, _ := int64Of(recUsage["output_tokens"])
		out2, _ := int64Of(usageObj["output_tokens"])
		if !ok1 || !ok2 || r1 != r2 || in1 != in2 || out1 != out2 {
			return nil, errors.New("HISTORY_INVALID: record.json usage disagrees with settled usage.json receipt")
		}
		_ = seal(at.runDir)
		return rec, nil
	}

	makeWritableTreeLocal(at.runDir)
	// The recorded arm start is the ledger StartFact; the run result only
	// supplies elapsed/exit fields, with the StartFact start as its fallback.
	runRes := Object{"started": formatTimeOrNil(at.startedAt), "timed_out": false, "exit_code": 0, "seconds": 0.0}
	if rrRaw, rErr := os.ReadFile(filepath.Join(at.runDir, "run_result.json")); rErr == nil {
		if rrVal, dErr := identity.Decode(rrRaw); dErr == nil {
			rrObj, _ := rrVal.(Object)
			runRes = Object{
				"started": formatTimeOrNil(at.startedAt), "timed_out": rrObj["timed_out"],
				"exit_code": rrObj["exit_code"], "seconds": rrObj["elapsed_seconds"], "error": rrObj["error"],
				"container_start_overhead_seconds": rrObj["container_start_overhead_seconds"],
			}
			if runRes["started"] == nil {
				runRes["started"] = rrObj["started"]
			}
		}
	}
	if scoreRes == nil {
		exitCode := 0
		if !g.InfraOK {
			exitCode = 1
		}
		scoreRes = Object{"started": g.Started.UTC().Format(stamp), "timed_out": false, "error": nil, "exit_code": exitCode, "seconds": 0.0}
	}
	if invalidRes == nil {
		verdict := "valid"
		var reason any
		if g.Validity == benchmark.ValidityInvalid || g.Validity == benchmark.ValidityViolation {
			verdict, reason = "invalid", g.Reason
		} else if rawMsg, mErr := os.ReadFile(filepath.Join(at.runDir, "invalid.stdout")); mErr == nil && len(rawMsg) > 0 {
			verdict, reason = "invalid", string(rawMsg)
		}
		invalidRes = Object{"verdict": verdict}
		if reason != nil {
			invalidRes["reason"] = reason
		}
	}

	rec := maps.Clone(at.baseRecord)
	rec["started_at"] = formatTimeOrNil(at.startedAt)
	rec["ended_at"] = formatTimeOrNil(at.endedAt)
	rec["start_order"] = at.startOrder
	rec["submission_hash"] = emptyToNil(g.SubmissionHash)
	rec["judge_hash"] = g.JudgeHash
	rec["grade_digest"] = gradeDigest
	rec["run_result"], rec["score_result"], rec["invalid"], rec["usage"] = runRes, scoreRes, invalidRes, usageVal.(Object)
	rec["score"] = gradeScoreValue(at.runDir)
	if err := storeReplace(recPath, rec); err != nil {
		return nil, err
	}
	_ = storeReplace(filepath.Join(at.runDir, "status.json"), Object{
		"run": at.runID, "run_uid": at.runUID, "task": b.Task, "version": armSpec.Version, "arm": armSpec.ID, "status": "finished", "record_ready": true,
	})
	if err := seal(at.runDir); err != nil {
		return nil, err
	}
	return rec, nil
}

// recoverStartsFromMarkers classifies arms whose ledger stops at
// launch_intent: a host crash between the bridge's cmd.Start and the ledger
// flush leaves the outcome only in the bridge's on-disk marker. A proven
// agent_started (real child pid) is replayed with its preserved pid and
// start instant; agent_start_failed proves not_started; anything else stays
// start_unconfirmed and is re-inspected on the next recovery. With
// writeRecovery the proven outcomes are appended to the ledger so later
// replays see the same fact.
func (ps *PairedSitting) recoverStartsFromMarkers(traces map[string]*c1BlockTrace, timeline []c1TimelineEvent, writeRecovery bool) ([]c1TimelineEvent, error) {
	var recovered []event
	for _, b := range ps.cfg.Blocks {
		bt := traces[b.ID]
		if bt == nil || bt.settled {
			continue
		}
		for _, armID := range b.OrderedArms {
			at := bt.arms[armID]
			if at == nil || !at.hasIntent || at.agentStarted || at.abortedState != "" || at.runDir == "" {
				continue
			}
			m, st := ClassifyStartMarkerFile(filepath.Join(at.runDir, "out", "logs", "agent_started.json"))
			switch st {
			case StartAgentStarted:
				fact := ResolveStartFact(m, st, clockmono.Anchor{})
				at.agentStarted, at.startRecovered = true, true
				at.startedAt, at.pid = fact.StartedAt, fact.PID
				timeline = append(timeline, c1TimelineEvent{
					seq: math.MaxInt, reserveSeq: bt.reserveSeq, kind: "agent_started",
					blockID: b.ID, arm: armID, at: fact.StartedAt,
				})
				ev := startFactEvent(ps.cfg.Spec.EvaluationID, b.ID, armID, at.runID, at.runUID, bt.acquiredAt, fact, 0)
				ev["recovered_from"] = "bridge_marker"
				recovered = append(recovered, event{"agent_started", ev})
			case StartNotStarted:
				at.abortedState = string(StartNotStarted)
				recovered = append(recovered, event{"launch_aborted", Object{
					"evaluation_id":  ps.cfg.Spec.EvaluationID,
					"block_id":       b.ID,
					"arm":            armID,
					"run":            at.runID,
					"run_uid":        at.runUID,
					"start_state":    string(StartNotStarted),
					"bridge_pid":     m.BridgePID,
					"error":          m.Error,
					"recovered_from": "bridge_marker",
				}})
			}
		}
	}
	if writeRecovery && len(recovered) > 0 {
		if err := ps.appendEvents(recovered...); err != nil {
			return nil, err
		}
	}
	return timeline, nil
}
