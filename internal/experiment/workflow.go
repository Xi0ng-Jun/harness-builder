package experiment

import (
	"errors"
	"maps"

	"harness-builder/internal/ledger"
	"harness-builder/internal/workflow"
)

// A resumed workflow reports only sessions and checks from this invocation.
// The baseline, however, includes completed slots from earlier invocations.
func (r *Runtime) steps(first int, actions map[string]bool) ([]any, error) {
	var check, named, delivery, examEnd any
	var task any
	checks, sessions := []any{}, []any{}
	baseline := map[string][]Object{}
	err := r.history(func(kind string, seq int, d Object) error {
		switch kind {
		case "check_started":
			task = d["task"]
		case "check_step":
			if seq >= first {
				step := Object{"step": d["step"], "ok": d["ok"]}
				facts, _ := d["facts"].(Object)
				maps.Copy(step, facts)
				checks = append(checks, step)
			}
		case "check_finished":
			if seq >= first {
				d["task"], d["steps"] = task, checks
			}
			check = d
		case "baseline_run":
			id, _ := d["task"].(string)
			baseline[id] = append(baseline[id], d)
		case "dev_session_finished":
			if seq >= first {
				sessions = append(sessions, d)
			}
		case "delivery_designated":
			named = d
		case "delivery_checked":
			if seq >= first {
				delivery = d
			}
		case "exam_finished", "exam_closed":
			examEnd = d
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	steps := []any{Object{"step": "check", "skipped": actions["skip_check"], "result": check}}
	if actions["skip_baseline"] || actions["baseline"] || actions["reuse"] {
		var result any
		if actions["reuse"] {
			result = Object{"reused": len(r.Plan.Project.Tasks.Practice)}
		}
		if actions["baseline"] {
			runs, missing := []any{}, []any{}
			for _, id := range r.Plan.Project.Tasks.Practice {
				rows := baseline[id]
				for _, row := range rows {
					runs = append(runs, row)
				}
				if len(rows) > 0 && rows[len(rows)-1]["invalid"] == "invalid" {
					missing = append(missing, Object{"task": id, "repeat": 1})
				}
			}
			result = Object{"runs": runs, "without_valid_run": missing}
		}
		steps = append(steps, Object{"step": "baseline", "skipped": actions["skip_baseline"] || actions["reuse"], "result": result})
	}
	if actions["summarize"] || actions["skip_development"] {
		var dev any
		if actions["summarize"] {
			dev = Object{"sessions": sessions, "designated": named}
		}
		steps = append(steps, Object{"step": "develop", "skipped": len(sessions) == 0, "result": dev})
		if r.target != "develop" {
			steps = append(steps, Object{"step": "deliver", "skipped": delivery == nil, "result": delivery})
		}
	}
	if actions["exam"] || actions["skip_exam"] {
		steps = append(steps, Object{"step": "exam", "skipped": actions["skip_exam"], "result": examEnd})
	}
	return steps, nil
}

// Optimize delegates stage order, retries and stopping rules to the same
// controller used by the compatibility engine. No exam is authorized here.
func (r *Runtime) Optimize() (Object, error) {
	var result Object
	head, err := ledger.Read(r.Log, nil)
	if err != nil {
		return nil, err
	}
	actions := map[string]bool{}
	accepted := false
	target := r.target
	if target == "" {
		target = "deliver"
	}
	cfg := workflow.Config{Ledger: r.Log, Target: target, Bounded: true, Reruns: r.Plan.Inputs["exam"].(Object)["invalid_reruns"].(int)}
	cfg.Research = r.Plan.Method["name"] == "research-v2"
	err = workflow.Run(cfg, func(action workflow.Action) (workflow.Response, error) {
		actions[action.Op] = true
		var reply workflow.Response
		if err := r.ctx.Err(); err != nil {
			return reply, err
		}
		if action.Op == "finish" {
			r.admit.Lock()
			r.finished = true
			r.admit.Unlock()
		}
		// A passed in-flight delivery is already final and cannot be resumed.
		// Finish its report and export without starting any new work.
		if r.stopping.Err() != nil && !(accepted && (action.Op == "summarize" || action.Op == "finish")) {
			return reply, ErrStopped
		}
		switch action.Op {
		case "check", "baseline", "develop", "delivery":
			label := action.Op
			if label == "develop" {
				label = "development session"
			}
			if err := r.activity(label); err != nil {
				return reply, err
			}
		}
		switch action.Op {
		case "check":
			id, ok, err := r.Check()
			return workflow.Response{Check: id, OK: ok}, err
		case "baseline":
			return reply, r.Baseline()
		case "materials":
			return reply, r.recheck()
		case "develop":
			return r.develop()
		case "fallback":
			ok, err := r.useFallback()
			return workflow.Response{OK: ok}, err
		case "delivery":
			outcome, err := r.delivery(action.Version)
			accepted = err == nil && outcome == "passed"
			return workflow.Response{Outcome: outcome}, err
		case "publish":
			_, err := r.Publish()
			return reply, err
		case "exam":
			_, err := r.RunExam(r.ctx, nil, false)
			return reply, err
		case "skip_exam":
			return reply, nil
		case "reuse", "skip_check", "skip_baseline", "skip_development", "summarize", "rollback":
			return reply, nil
		case "finish":
			result = Object{"target": target, "reached": action.Stopped == "", "stopped_at": nil, "reason": nil}
			if action.Stopped != "" {
				result["stopped_at"], result["reason"] = action.Stopped, action.Reason
			}
			return reply, r.append(event{"workflow_finished", result})
		default:
			return reply, errors.New("unexpected standalone workflow stage")
		}
	})
	if err == nil {
		result["steps"], err = r.steps(head.Count, actions)
	}
	return result, err
}
