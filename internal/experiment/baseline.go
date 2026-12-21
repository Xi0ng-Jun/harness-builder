package experiment

import (
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"

	"harness-builder/internal/ledger"
)

type slot struct {
	attempts int
	last     string
}

func (r *Runtime) baselineHistory() (map[string]slot, error) {
	done := map[string]slot{}
	_, err := ledger.Read(r.Log, func(e ledger.Record) error {
		switch e.Kind {
		case "dev_session_started":
			return errors.New("development started; cannot add baseline runs")
		case "baseline_run":
			var row struct {
				Task, Area, Version, Invalid string
				Attempt, Repeat              int
			}
			if err := json.Unmarshal(e.Data, &row); err != nil {
				return err
			}
			prev := done[row.Task]
			if r.Plan.Session.Sides[row.Task] != "practice" || row.Area != "dev" || row.Version != "v0" || row.Repeat != 1 || row.Attempt != prev.attempts+1 || prev.attempts > 0 && prev.last != "invalid" {
				return errors.New("invalid baseline history")
			}
			done[row.Task] = slot{row.Attempt, row.Invalid}
		}
		return nil
	})
	return done, err
}

// Baseline slots are independent. Stop assigning new slots on failure but let
// other in-flight receipts settle and commit before returning to the caller.
func (r *Runtime) Baseline() error {
	if err := r.recheck(); err != nil {
		return err
	}
	done, err := r.baselineHistory()
	if err != nil {
		return err
	}
	tasks := r.Plan.Project.Tasks.Practice
	retries := r.Plan.Inputs["exam"].(Object)["invalid_reruns"].(int)
	var stopped atomic.Bool
	var cursor atomic.Int64
	var wg sync.WaitGroup
	var failure error
	for range min(len(tasks), int(r.Plan.Project.Limits.Parallel)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopped.Load() {
				i := int(cursor.Add(1)) - 1
				if i >= len(tasks) {
					return
				}
				task := tasks[i]
				s := done[task]
				a := r.initial("dev", "baseline", task)
				a.completion = func(record Object) event {
					s.attempts++
					s.last = record["invalid"].(Object)["verdict"].(string)
					return event{"baseline_run", Object{"task": task, "repeat": 1, "attempt": s.attempts, "area": "dev", "run": record["run"], "version": "v0", "invalid": s.last}}
				}
				for !stopped.Load() && (s.attempts == 0 || s.last == "invalid" && s.attempts <= retries) {
					if _, err := r.run(r.ctx, a); err != nil {
						if stopped.CompareAndSwap(false, true) {
							failure = err
						}
						return
					}
				}
			}
		}()
	}
	wg.Wait()
	return failure
}
