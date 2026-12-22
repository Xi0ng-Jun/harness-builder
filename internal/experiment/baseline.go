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

type slotKey struct {
	task   string
	repeat int
}

// baselineHistory groups baseline attempts by (task, repeat), as the
// original attempts_by_slot. Every attempt must follow an invalid one.
func (r *Runtime) baselineHistory() (map[slotKey]slot, error) {
	done := map[slotKey]slot{}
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
			key := slotKey{row.Task, row.Repeat}
			prev := done[key]
			if r.Plan.Session.Sides[row.Task] != "practice" || row.Area != "dev" || row.Version != "v0" || row.Repeat < 1 || row.Attempt != prev.attempts+1 || prev.attempts > 0 && prev.last != "invalid" {
				return errors.New("invalid baseline history")
			}
			done[key] = slot{row.Attempt, row.Invalid}
		}
		return nil
	})
	return done, err
}

// Baseline makes or continues the approved baseline selection. A slot with a
// valid (or retry-exhausted) attempt is never run again, so repeating the
// same command adds no runs and widening the repeats only fills the gap.
// Slots are independent: stop assigning new ones on failure but let other
// in-flight receipts settle and commit before returning to the caller.
func (r *Runtime) Baseline() error {
	if err := r.recheck(); err != nil {
		return err
	}
	done, err := r.baselineHistory()
	if err != nil {
		return err
	}
	tasks, repeats := r.Plan.BaselineSlots()
	retries := r.Plan.Inputs["exam"].(Object)["invalid_reruns"].(int)
	var todo []slotKey
	for rep := 1; rep <= repeats; rep++ {
		for _, task := range tasks {
			if s := done[slotKey{task, rep}]; s.attempts == 0 || s.last == "invalid" && s.attempts <= retries {
				todo = append(todo, slotKey{task, rep})
			}
		}
	}
	var stopped atomic.Bool
	var cursor atomic.Int64
	var wg sync.WaitGroup
	var failure error
	for range min(len(todo), int(r.Plan.Project.Limits.Parallel)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stopped.Load() {
				i := int(cursor.Add(1)) - 1
				if i >= len(todo) {
					return
				}
				key := todo[i]
				s := done[key]
				a := r.initial("dev", "baseline", key.task)
				a.completion = func(record Object) event {
					s.attempts++
					s.last = record["invalid"].(Object)["verdict"].(string)
					return event{"baseline_run", Object{"task": key.task, "repeat": key.repeat, "attempt": s.attempts, "area": "dev", "run": record["run"], "version": "v0", "invalid": s.last}}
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

// BaselineSummary lists every recorded attempt of the approved selection and
// the slots left without a valid run, like the original baseline result.
func (r *Runtime) BaselineSummary() (Object, error) {
	tasks, repeats := r.Plan.BaselineSlots()
	rows := map[slotKey][]Object{}
	err := r.history(func(kind string, _ int, d Object) error {
		if kind == "baseline_run" {
			task, _ := d["task"].(string)
			rep := 0
			switch n := d["repeat"].(type) {
			case json.Number:
				v, _ := n.Int64()
				rep = int(v)
			case int:
				rep = n
			case int64:
				rep = int(n)
			}
			rows[slotKey{task, rep}] = append(rows[slotKey{task, rep}], d)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	runs, missing := []any{}, []any{}
	for rep := 1; rep <= repeats; rep++ {
		for _, task := range tasks {
			list := rows[slotKey{task, rep}]
			for _, row := range list {
				runs = append(runs, row)
			}
			if len(list) > 0 && list[len(list)-1]["invalid"] == "invalid" {
				missing = append(missing, Object{"task": task, "repeat": rep})
			}
		}
	}
	return Object{"runs": runs, "without_valid_run": missing}, nil
}
