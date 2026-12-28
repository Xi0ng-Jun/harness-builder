package experiment

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"

	"harness-builder/internal/benchmark"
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

type c1AckTrace struct {
	seq      int
	blockID  string
	operator string
	at       time.Time
}

// Recover inspects the single-writer ledger and run directories and executes
// the exact Section C1 crash-recovery action for every block.
func (ps *PairedSitting) Recover(ctx context.Context) (*PairedRecoveryReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	rt := ps.cfg.Runtime
	pack, err := rt.benchmarkPack()
	if err != nil {
		return nil, err
	}

	traces := map[string]*c1BlockTrace{}
	byRunUID := map[string]*c1ArmTrace{}
	var acks []c1AckTrace
	var committed []SlotResult
	var pendingRun Object

	_, err = ledger.Read(rt.Log, func(rec ledger.Record) error {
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
				at.startOrder = intOf(data["start_order"])
			}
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
		return nil, err
	}

	ps.ledgerMu.Lock()
	ps.results = committed
	ps.ledgerMu.Unlock()

	return ps.applyC1RecoveryTable(ctx, pack, traces, acks)
}

func (ps *PairedSitting) applyC1RecoveryTable(ctx context.Context, pack *benchmark.Pack, traces map[string]*c1BlockTrace, acks []c1AckTrace) (*PairedRecoveryReport, error) {
	defer ps.clock.ClearOverride()

	rep := &PairedRecoveryReport{
		BlockActions:     map[string]string{},
		IncompleteBlocks: map[string]string{},
	}

	ackIdx := 0
	replayAcksBefore := func(maxSeq int) {
		for ackIdx < len(acks) && (maxSeq < 0 || acks[ackIdx].seq < maxSeq) {
			a := acks[ackIdx]
			ackIdx++
			if !a.at.IsZero() {
				ps.clock.SetOverride(a.at)
			}
			_ = ps.dispatcher.AckSkew(a.blockID, a.operator)
		}
	}

	for _, b := range ps.cfg.Blocks {
		bt := traces[b.ID]
		if bt == nil {
			continue
		}
		replayAcksBefore(bt.reserveSeq)

		// Row 5: Already settled -> read-only replay.
		if bt.settled {
			if err := ps.replayBlockStarts(b, bt); err != nil {
				return nil, err
			}
			rep.BlockActions[b.ID] = "settled"
			rep.SettledBlocks = append(rep.SettledBlocks, b.ID)
			continue
		}

		// Inspect arm states for Rows 1-4.
		anyIntent := false
		anyStarted := false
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

		// Row 1: No launch_intent, or all arms proven ErrNotStarted -> requeue in original slot & budget.
		if !anyIntent || (!anyStarted && allProvenNotStarted) {
			reason := "no_launch_intent"
			if anyIntent {
				reason = "proven_not_started"
			}
			if err := ps.appendEvents(event{"block_requeued", Object{
				"evaluation_id": ps.cfg.Spec.EvaluationID,
				"block_id":      b.ID,
				"reason":        reason,
			}}); err != nil {
				return nil, err
			}
			rep.BlockActions[b.ID] = "requeued"
			rep.RequeuedBlocks = append(rep.RequeuedBlocks, b.ID)
			continue
		}

		// Rows 3 & 4: All arms have intact saved submission/receipt (or score/record on disk).
		if allHaveSubmission {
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
			continue
		}

		// Row 2: launch_intent with unconfirmed start, or single side started / interrupted mid-run.
		// First settle any sibling arm whose submission WAS already saved (without launching models!),
		// then mark the block incomplete & paused (NEVER auto-rerun or replace!).
		for _, armID := range b.OrderedArms {
			at := bt.arms[armID]
			if at != nil && !at.batchCommitted && (at.subSaved || at.scoreSaved || hasSavedRecordOrSubmission(at.runDir)) {
				_, _ = ps.recoverSingleArm(ctx, pack, b, at, 0)
			}
		}
		reason := bt.incompleteReason
		if reason == "" {
			if anyStarted {
				reason = "interrupted_after_agent_started"
			} else {
				reason = "start_unconfirmed"
			}
		}
		if !bt.markedIncomplete {
			if err := ps.appendEvents(event{"block_incomplete", Object{
				"evaluation_id": ps.cfg.Spec.EvaluationID,
				"block_id":      b.ID,
				"reason":        reason,
			}}); err != nil {
				return nil, err
			}
		}
		ps.markBlockIncomplete(b.ID, reason)
		rep.BlockActions[b.ID] = "incomplete"
		rep.IncompleteBlocks[b.ID] = reason
	}

	replayAcksBefore(-1)
	ps.ledgerMu.Lock()
	ps.emittedAlerts = len(ps.dispatcher.Status().Alerts)
	ps.recovered = true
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
	return false
}

func (ps *PairedSitting) replayBlockStarts(b exam.Block, bt *c1BlockTrace) error {
	if !bt.acquiredAt.IsZero() {
		ps.clock.SetOverride(bt.acquiredAt)
	}
	if _, err := ps.dispatcher.TryAcquire(b.ID); err != nil {
		return wrapScheduleError(err)
	}
	var startedArms []*c1ArmTrace
	for _, armID := range b.OrderedArms {
		if at := bt.arms[armID]; at != nil && at.agentStarted {
			startedArms = append(startedArms, at)
		}
	}
	slices.SortFunc(startedArms, func(x, y *c1ArmTrace) int {
		return cmp.Or(cmp.Compare(x.startOrder, y.startOrder), x.startedAt.Compare(y.startedAt))
	})
	for _, at := range startedArms {
		if !at.startedAt.IsZero() {
			ps.clock.SetOverride(at.startedAt)
		}
		if err := ps.dispatcher.MarkStarted(b.ID, at.arm); err != nil {
			return err
		}
	}
	return ps.dispatcher.CompleteBlock(b.ID)
}

func (ps *PairedSitting) recoverCompletedSubmissionsBlock(ctx context.Context, pack *benchmark.Pack, b exam.Block, bt *c1BlockTrace) (string, error) {
	if err := ps.replayBlockStarts(b, bt); err != nil {
		return "", err
	}
	st := ps.dispatcher.Status()
	sr := st.Starts[b.ID]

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
	recPath := filepath.Join(at.runDir, "record.json")
	if raw, err := os.ReadFile(recPath); err == nil {
		val, dErr := identity.Decode(raw)
		rec, ok := val.(Object)
		if dErr != nil || !ok {
			return nil, errors.New("corrupt record.json during recovery")
		}
		if rec["run"] != at.runID || (at.runUID != "" && rec["run_uid"] != at.runUID) || rec["harness_hash"] != armSpec.HarnessHash {
			return nil, errors.New("record.json identity mismatch during recovery")
		}
		_ = seal(at.runDir)
		return rec, nil
	}

	makeWritableTreeLocal(at.runDir)
	usageRaw, err := os.ReadFile(filepath.Join(at.runDir, "usage.json"))
	if err != nil {
		return nil, err
	}
	usageVal, err := identity.Decode(usageRaw)
	if err != nil {
		return nil, err
	}
	runRes := Object{"timed_out": false, "exit_code": 0, "seconds": 0.0}
	if rrRaw, rErr := os.ReadFile(filepath.Join(at.runDir, "run_result.json")); rErr == nil {
		if rrVal, dErr := identity.Decode(rrRaw); dErr == nil {
			rrObj, _ := rrVal.(Object)
			runRes = Object{
				"started": rrObj["started"], "timed_out": rrObj["timed_out"],
				"exit_code": rrObj["exit_code"], "seconds": rrObj["elapsed_seconds"], "error": rrObj["error"],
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
