package examserver

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"harness-builder/internal/benchmark"
	"harness-builder/internal/examproto"
	"harness-builder/internal/experiment"
	"harness-builder/internal/identity"
)

func (h *session) translateStartToReal(startAlias map[string]any) (map[string]any, error) {
	rawTasks, _ := startAlias["tasks"].([]any)
	realTasks := make([]any, len(rawTasks))
	for i, item := range rawTasks {
		alias, _ := item.(string)
		realID := h.meta.AliasToReal[alias]
		if realID == "" {
			return nil, errors.New("unknown task alias in start")
		}
		realTasks[i] = realID
	}
	out := maps.Clone(startAlias)
	out["tasks"] = realTasks
	return out, nil
}

func (h *session) translateSlotToAlias(r experiment.SlotResult) (map[string]any, map[string]any) {
	run := experiment.Disclosed(r.Run)
	examRow := maps.Clone(r.Exam)
	if realID, ok := run["task"].(string); ok {
		if alias := h.meta.RealToAlias[realID]; alias != "" {
			run["task"] = alias
		}
	}
	if realID, ok := examRow["task"].(string); ok {
		if alias := h.meta.RealToAlias[realID]; alias != "" {
			examRow["task"] = alias
		}
	}
	return run, examRow
}

func (h *session) translateFinalToAlias(final map[string]any) map[string]any {
	out := maps.Clone(final)
	rawResults, ok := final["results"].(map[string]any)
	if !ok {
		return out
	}
	cleanResults := make(map[string]any, len(rawResults))
	for name, item := range rawResults {
		obj, ok := item.(map[string]any)
		if !ok {
			cleanResults[name] = item
			continue
		}
		copyObj := maps.Clone(obj)
		if miss, ok := obj["without_valid_run"].([]any); ok {
			cleanMiss := make([]any, len(miss))
			for i, m := range miss {
				mo, ok := m.(map[string]any)
				if !ok {
					cleanMiss[i] = m
					continue
				}
				mc := maps.Clone(mo)
				if realID, ok := mc["task"].(string); ok {
					if alias := h.meta.RealToAlias[realID]; alias != "" {
						mc["task"] = alias
					}
				}
				cleanMiss[i] = mc
			}
			copyObj["without_valid_run"] = cleanMiss
		}
		cleanResults[name] = copyObj
	}
	out["results"] = cleanResults
	return out
}

func (h *session) sitExam(ctx context.Context, r examproto.SitRequest, emit func(examproto.SignedRecord) error) (any, error) {
	rec, err := h.loadExam(r.ExamRef)
	if err != nil {
		return nil, err
	}
	if h.srv.Resolve == nil {
		return nil, examproto.Errorf(examproto.CodeInternal, "owner plan resolver not configured")
	}
	ownerPlan, err := h.srv.Resolve(h.meta.ProjectRoot)
	if err != nil {
		if benchmark.IsEnvironmentError(err, benchmark.ErrCodeImageUnlocked) ||
			benchmark.IsEnvironmentError(err, benchmark.ErrCodeEnvironmentIncompatible) ||
			benchmark.IsEnvironmentError(err, benchmark.ErrCodeEnvironmentInvalid) {
			return nil, examproto.Errorf(examproto.CodeExamChanged, "owner execution environment invalid")
		}
		return nil, examproto.Errorf(examproto.CodeInternal, "cannot resolve owner pack plan")
	}
	pk, err := h.srv.Store.openPackHandle(h.meta, ownerPlan)
	if err != nil {
		return nil, examproto.Errorf(examproto.CodeExamChanged, "pack snapshot invalid")
	}
	realStart, err := h.translateStartToReal(rec.StartAlias)
	if err != nil {
		return nil, examproto.Errorf(examproto.CodeExamChanged, "%s", err.Error())
	}
	st, err := pk.OpenSitting(ctx, rec.SittingName)
	if err != nil {
		if strings.Contains(err.Error(), "ALREADY_RUNNING") {
			return nil, examproto.Errorf(examproto.CodeExamOpen, "sitting already running")
		}
		return nil, examproto.Errorf(examproto.CodeInternal, "cannot open sitting")
	}
	defer st.Close()
	// Verify stored objects still exist before running.
	for name, dir := range rec.ObjectDirs {
		if _, err := os.Lstat(dir); err != nil {
			return nil, examproto.Errorf(examproto.CodeObjectMismatch, "stored object %s missing", name)
		}
	}
	var cleanFinal map[string]any
	if h.meta.Mode == benchmark.ProjectMode {
		paired := isBenchmarkPairedRec(rec)
		final, sErr := st.SitBenchmark(ctx, realStart, rec.StartAlias, h.meta.AliasToReal, h.meta.RealToAlias, rec.ObjectDirs, int(r.Since), func(res experiment.SlotResult) error {
			return h.emitBenchmarkSlot(rec.ExamRef, res, paired, emit)
		})
		if sErr != nil {
			if strings.Contains(sErr.Error(), "EXAM_CHANGED") {
				return nil, examproto.Errorf(examproto.CodeExamChanged, "%s", sErr.Error())
			}
			return nil, examproto.Errorf(examproto.CodeInternal, "benchmark exam sitting failed")
		}
		cleanFinal = final
	} else {
		final, sErr := st.Sit(realStart, rec.ObjectDirs, int(r.Since), func(res experiment.SlotResult) error {
			return h.emitSlot(rec.ExamRef, res, emit)
		})
		if sErr != nil {
			if strings.Contains(sErr.Error(), "EXAM_CHANGED") {
				return nil, examproto.Errorf(examproto.CodeExamChanged, "%s", sErr.Error())
			}
			return nil, examproto.Errorf(examproto.CodeInternal, "exam sitting failed")
		}
		cleanFinal = h.translateFinalToAlias(final)
	}
	_ = h.srv.Store.withLock("state", func() error {
		cur, lerr := h.loadExam(rec.ExamRef)
		if lerr != nil {
			return lerr
		}
		cur.Finished = true
		return writeJSONAtomic(h.srv.Store.examPath(rec.ExamRef), cur)
	})
	return h.srv.Store.SignRecord("exam_finished", map[string]any{
		"exam_ref": rec.ExamRef,
		"final":    cleanFinal,
	})
}

func (h *session) emitSlot(ref string, res experiment.SlotResult, emit func(examproto.SignedRecord) error) error {
	runClean, examClean := h.translateSlotToAlias(res)
	sr, err := h.srv.Store.SignRecord("slot_result", map[string]any{
		"exam_ref":   ref,
		"slot_index": json.Number(strconv.Itoa(res.Index)),
		"run":        runClean,
		"exam_run":   examClean,
	})
	if err != nil {
		return err
	}
	return emit(sr)
}

func (h *session) closeExam(ctx context.Context, r examproto.CloseRequest, emit func(examproto.SignedRecord) error) (any, error) {
	rec, err := h.loadExam(r.ExamRef)
	if err != nil {
		return nil, err
	}
	ownerPlan, err := h.srv.Resolve(h.meta.ProjectRoot)
	if err != nil {
		if benchmark.IsEnvironmentError(err, benchmark.ErrCodeImageUnlocked) ||
			benchmark.IsEnvironmentError(err, benchmark.ErrCodeEnvironmentIncompatible) ||
			benchmark.IsEnvironmentError(err, benchmark.ErrCodeEnvironmentInvalid) {
			return nil, examproto.Errorf(examproto.CodeExamChanged, "owner execution environment invalid")
		}
		return nil, examproto.Errorf(examproto.CodeInternal, "cannot resolve owner pack plan")
	}
	pk, err := h.srv.Store.openPackHandle(h.meta, ownerPlan)
	if err != nil {
		return nil, examproto.Errorf(examproto.CodeExamChanged, "pack snapshot invalid")
	}
	st, err := pk.OpenSitting(ctx, rec.SittingName)
	if err != nil {
		return nil, examproto.Errorf(examproto.CodeInternal, "cannot open sitting")
	}
	defer st.Close()
	var cleanFinal map[string]any
	if h.meta.Mode == benchmark.ProjectMode {
		paired := isBenchmarkPairedRec(rec)
		final, recordedResults, cErr := st.CloseBenchmarkExam(ctx, rec.StartAlias, h.meta.AliasToReal, h.meta.RealToAlias, rec.ObjectDirs)
		if cErr != nil {
			return nil, examproto.Errorf(examproto.CodeNotFound, "no sitting to close")
		}
		for _, res := range recordedResults[min(int(r.Since), len(recordedResults)):] {
			if err := h.emitBenchmarkSlot(rec.ExamRef, res, paired, emit); err != nil {
				return nil, err
			}
		}
		cleanFinal = final
	} else {
		final, cErr := st.CloseExam(rec.ObjectDirs)
		if cErr != nil {
			return nil, examproto.Errorf(examproto.CodeNotFound, "no sitting to close")
		}
		// Replay every recorded slot the client has not mirrored, so the client
		// closes over exactly the rows the server's results were computed from.
		recorded, rErr := st.Recorded()
		if rErr != nil {
			return nil, examproto.Errorf(examproto.CodeInternal, "cannot read sitting")
		}
		for _, res := range recorded.Results[min(int(r.Since), len(recorded.Results)):] {
			if err := h.emitSlot(rec.ExamRef, res, emit); err != nil {
				return nil, err
			}
		}
		cleanFinal = h.translateFinalToAlias(final)
	}
	_ = h.srv.Store.withLock("state", func() error {
		cur, lerr := h.loadExam(rec.ExamRef)
		if lerr != nil {
			return lerr
		}
		cur.Closed = true
		return writeJSONAtomic(h.srv.Store.examPath(rec.ExamRef), cur)
	})
	return h.srv.Store.SignRecord("exam_closed", map[string]any{
		"exam_ref": rec.ExamRef,
		"final":    cleanFinal,
	})
}

func (h *session) statusExam(r examproto.StatusRequest) (any, error) {
	rec, err := h.loadExam(r.ExamRef)
	if err != nil {
		return nil, err
	}
	progress := map[string]any{
		"exam_ref": rec.ExamRef,
		"started":  rec.Started,
		"finished": rec.Finished,
		"closed":   rec.Closed,
	}
	// Report count of mirrored records from the sitting ledger if present.
	logDir := filepath.Join(h.srv.Store.packDir(rec.PackID), "data", "sittings", rec.SittingName, "ledger")
	if _, err := os.Lstat(logDir); err == nil {
		if raw, rerr := os.ReadFile(filepath.Join(logDir, "head.json")); rerr == nil {
			if decoded, derr := identity.Decode(raw); derr == nil {
				progress["ledger"] = decoded
			}
		}
	}
	return examproto.StatusOK{Progress: progress}, nil
}

func isBenchmarkPairedRec(rec ExamRecord) bool {
	if pm, ok := rec.StartAlias["protocol"].(map[string]any); ok {
		if s, ok := pm["schedule"].(string); ok {
			return s == "paired"
		}
	}
	return true
}

func (h *session) emitBenchmarkSlot(ref string, res experiment.SlotResult, paired bool, emit func(examproto.SignedRecord) error) error {
	runClean, examClean := experiment.DisclosedBenchmarkSlot(res.Run, res.Exam, h.meta.RealToAlias, paired)
	sr, err := h.srv.Store.SignRecord("slot_result", map[string]any{
		"exam_ref":   ref,
		"slot_index": json.Number(strconv.Itoa(res.Index)),
		"run":        runClean,
		"exam_run":   examClean,
	})
	if err != nil {
		return err
	}
	return emit(sr)
}
