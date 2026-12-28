package experiment

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"

	"harness-builder/internal/exam"
	"harness-builder/internal/identity"
	"harness-builder/internal/ledger"
)

var examAreaID = regexp.MustCompile(`^x[0-9]{4}$`)

func sittingAreaFor(start Object) (string, error) {
	id, _ := start["exam"].(string)
	if !examAreaID.MatchString(id) {
		return "", errors.New("invalid exam sitting id")
	}
	return "exam/" + id, nil
}

// SlotResult is one settled attempt: the run receipt and its exam_run row,
// committed together. Index orders results for idempotent mirroring.
type SlotResult struct {
	Index int
	Run   Object
	Exam  Object
}

// SittingState is the sitting's own ledger view.
type SittingState struct {
	Start   Object
	Results []SlotResult
	Final   Object
	Kind    string
}

func (st *Sitting) read() (SittingState, error) {
	var out SittingState
	var pending Object
	_, err := ledger.Read(st.Log, func(r ledger.Record) error {
		v, err := identity.Decode(r.Data)
		if err != nil {
			return err
		}
		data, _ := v.(Object)
		switch r.Kind {
		case "exam_started":
			if out.Start != nil {
				return errors.New("duplicate sitting start")
			}
			out.Start = data
		case "run_finished":
			if data["pool"] == "exam" {
				pending = data
			}
		case "exam_run":
			if pending == nil || pending["run"] != data["run"] {
				return errors.New("exam run without its receipt")
			}
			out.Results = append(out.Results, SlotResult{Index: len(out.Results), Run: pending, Exam: data})
			pending = nil
		case "exam_finished", "exam_closed":
			out.Final, out.Kind = data, r.Kind
		}
		return nil
	})
	if errors.Is(err, ledger.ErrMissing) {
		err = nil
	}
	return out, err
}

// Recorded returns the recorded start, results and final record, if any.
func (st *Sitting) Recorded() (SittingState, error) { return st.read() }

func rows(results []SlotResult) []Object {
	out := make([]Object, len(results))
	for i, r := range results {
		out[i] = r.Exam
	}
	return out
}

// Disclosed strips free text that can quote holdout content. Only the
// verdict and a digest of the reason leave the exam domain.
func Disclosed(run Object) Object {
	out := Object{}
	for k, v := range run {
		out[k] = v
	}
	if inv, ok := run["invalid"].(Object); ok {
		clean := Object{"verdict": inv["verdict"]}
		if reason, ok := inv["reason"].(string); ok {
			sum := sha256.Sum256([]byte(reason))
			clean["reason_sha256"] = hex.EncodeToString(sum[:])
		}
		if check, ok := inv["check_result"].(Object); ok {
			clean["check_result"] = Object{"exit_code": check["exit_code"], "timed_out": check["timed_out"], "seconds": check["seconds"]}
		}
		out["invalid"] = clean
	}
	delete(out, "error")
	return out
}

// Sit starts or continues the sitting for start over the given object
// directories. emit receives every settled slot in order, including results
// recorded by earlier invocations from index since on. A changed start or a
// changed object is refused and recorded, as in the original exam.
func (st *Sitting) Sit(start Object, objects map[string]string, since int, emit func(SlotResult) error) (Object, error) {
	area, err := sittingAreaFor(start)
	if err != nil {
		return nil, err
	}
	state, err := st.read()
	if err != nil {
		return nil, err
	}
	if state.Start == nil {
		if err = st.append(event{"exam_started", start}); err != nil {
			return nil, err
		}
		state.Start = start
	} else if !sameStudy(state.Start, start) {
		return nil, errors.New("EXAM_CHANGED: cannot change a sitting in progress")
	} else if state.Final == nil {
		if err = st.append(event{"exam_continued", Object{"exam": start["exam"]}}); err != nil {
			return nil, err
		}
	}
	for _, r := range state.Results[min(since, len(state.Results)):] {
		if err = emit(r); err != nil {
			return nil, err
		}
	}
	if state.Final != nil {
		return state.Final, nil
	}
	versions, err := st.objectVersions(start, objects)
	if err != nil {
		return nil, err
	}
	if changed := st.changed(versions); len(changed) > 0 {
		reason := fmt.Sprintf("harness folders changed since exam %v began: %v", start["exam"], changed[0])
		return nil, errors.Join(errors.New("EXAM_CHANGED: "+reason), st.append(event{"exam_refused", Object{"reason": reason}}))
	}
	pending, err := exam.Pending(start, rows(state.Results))
	if err != nil {
		return nil, err
	}
	reruns := st.Plan.Inputs["exam"].(Object)["invalid_reruns"].(int)
	var mu sync.Mutex
	results := state.Results
	attempts := map[exam.Slot]int{}
	last := map[exam.Slot]string{}
	for _, r := range results {
		slot := exam.Slot{Repeat: intOf(r.Exam["repeat"]), Task: r.Exam["task"].(string), Object: r.Exam["object"].(string)}
		attempts[slot]++
		last[slot] = r.Exam["outcome"].(string)
	}
	var stopped atomic.Bool
	var cursor atomic.Int64
	var wg sync.WaitGroup
	var failure error
	fail := func(err error) {
		if stopped.CompareAndSwap(false, true) {
			failure = err
		}
	}
	for range min(len(pending), max(1, int(st.Plan.Project.Limits.Parallel))) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopped.Load() {
				i := int(cursor.Add(1)) - 1
				if i >= len(pending) {
					return
				}
				slot := pending[i]
				v := versions[slot.Object]
				for !stopped.Load() {
					mu.Lock()
					n, previous := attempts[slot], last[slot]
					mu.Unlock()
					if n > 0 && !(previous == "invalid" && n <= reruns) {
						break
					}
					var row Object
					// The slot index is the position of this exam_run in the
					// sitting ledger, which is exactly how read() numbers results
					// after a restart. The ordering lock is taken in the completion
					// callback, immediately before run() appends the
					// run_finished/exam_run batch, and is held until the result is
					// numbered and emitted. Concurrent runs therefore commit, number
					// and stream in one order, and live numbering equals recovered
					// numbering.
					committing := false
					a := attempt{area: area, pool: "exam", task: slot.Task, version: v.version, harness: v.dir, hash: v.hash, noModel: v.noModel}
					a.completion = func(record Object) event {
						mu.Lock()
						committing = true
						row = examRow(st.State, area, start, slot, n+1, record)
						return event{"exam_run", row}
					}
					record, err := st.run(st.ctx, a)
					if err != nil {
						if committing {
							mu.Unlock()
						}
						fail(err)
						return
					}
					if !committing {
						fail(errors.New("exam run settled without its exam_run record"))
						return
					}
					attempts[slot], last[slot] = n+1, row["outcome"].(string)
					result := SlotResult{Index: len(results), Run: record, Exam: row}
					results = append(results, result)
					err = emit(result)
					mu.Unlock()
					if err != nil {
						fail(err)
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	if failure != nil {
		return nil, failure
	}
	return st.finish("exam_finished", start, versions, results)
}

// Close ends an interrupted sitting with the results it has.
func (st *Sitting) CloseExam(objects map[string]string) (Object, error) {
	state, err := st.read()
	if err != nil {
		return nil, err
	}
	if state.Start == nil {
		return nil, errors.New("NOT_FOUND: no sitting to close")
	}
	if state.Final != nil {
		return state.Final, nil
	}
	versions, err := st.objectVersions(state.Start, objects)
	if err != nil {
		return nil, err
	}
	return st.finish("exam_closed", state.Start, versions, state.Results)
}

func (st *Sitting) finish(kind string, start Object, versions map[string]objectVersion, results []SlotResult) (Object, error) {
	scores, err := exam.Results(start, rows(results))
	if err != nil {
		return nil, err
	}
	final := Object{"exam": start["exam"], "results": scores, "changed_since_start": st.changed(versions)}
	return final, st.append(event{kind, final})
}

type objectVersion struct {
	version, dir, hash string
	noModel            bool
}

func (st *Sitting) objectVersions(start Object, dirs map[string]string) (map[string]objectVersion, error) {
	list, _ := start["objects"].([]any)
	out := map[string]objectVersion{}
	for _, item := range list {
		obj, _ := item.(Object)
		name, _ := obj["name"].(string)
		version, _ := obj["version"].(string)
		hash, _ := obj["hash"].(string)
		dir := dirs[name]
		if name == "" || version == "" || len(hash) != 64 || !filepath.IsAbs(dir) {
			return nil, errors.New("invalid exam object")
		}
		out[name] = objectVersion{version: version, dir: dir, hash: hash, noModel: obj["model"] == false}
	}
	return out, nil
}

func (st *Sitting) changed(versions map[string]objectVersion) []any {
	out := []any{}
	for name, v := range versions {
		if digest, err := identity.Tree(v.dir); err != nil || digest != v.hash {
			out = append(out, name)
		}
	}
	return out
}

// The exam outcome follows the original rule: an invalid verdict, a valid
// score, or no score (counted as the failure score).
func examRow(state, area string, start Object, slot exam.Slot, n int, record Object) Object {
	outcome, score := "no_score", any(nil)
	inv, _ := record["invalid"].(Object)
	scoring, _ := record["score_result"].(Object)
	switch {
	case inv["verdict"] == "invalid":
		outcome = "invalid"
	case (inv["verdict"] == "valid" || inv["verdict"] == "no_condition") && succeeded(scoring):
		if value := scoreValue(filepath.Join(state, area, "runs", record["run"].(string))); value != nil {
			outcome, score = "scored", value
		}
	}
	return Object{"exam": start["exam"], "object": slot.Object, "version": record["version"], "task": slot.Task, "repeat": slot.Repeat,
		"attempt": n, "area": area, "run": record["run"], "outcome": outcome, "score": score}
}

func intOf(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	case float64:
		return int(n)
	}
	return 0
}

// SitPaired executes or resumes a benchmark paired sitting on st's Runtime,
// providing Wave 3's study exam and exam-server with a direct PairedSitting
// entry point while keeping legacy Sit unchanged.
func (st *Sitting) SitPaired(ctx context.Context, cfg PairedSittingConfig) (*PairedRunOutcome, error) {
	cfg.Runtime = st.Runtime
	if cfg.Pool == "" {
		cfg.Pool = "exam"
	}
	if cfg.RowKind == "" {
		cfg.RowKind = "exam_run"
	}
	ps, err := NewPairedSitting(cfg)
	if err != nil {
		return nil, err
	}
	if _, err := ps.Recover(ctx); err != nil {
		return nil, err
	}
	return ps.Run(ctx)
}
