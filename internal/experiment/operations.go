package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"time"
)

type developer struct {
	*Runtime
	ctx                                  context.Context
	id, dir, workspace, materials, brief string
	start                                time.Time
	used, remaining                      float64
}

func (d *developer) status() (Object, error) {
	tasks := slices.Clone(d.Plan.Project.Tasks.Practice)
	slices.Sort(tasks)
	versions, baseline, checks, materials := []any{}, []any{}, []any{}, []any{}
	var named, fallback any
	err := d.history(func(kind string, _ int, data Object) error {
		switch kind {
		case "harness_saved":
			versions = append(versions, data)
		case "delivery_designated":
			named = data
		case "delivery_fallback":
			fallback = data
		case "delivery_checked":
			checks = append(checks, data)
		case "baseline_run":
			baseline = append(baseline, Object{"task": data["task"], "invalid": data["invalid"], "run_dir": filepath.Join(d.State, "dev/runs", data["run"].(string))})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range d.Plan.Inputs["materials"].([]any) {
		materials = append(materials, filepath.Join(d.materials, fmt.Sprintf("%06d", i)))
	}
	p := d.Plan.Project
	limits := d.Plan.Inputs["limits"].(Object)
	used := d.proxy.PoolUsage("dev")
	inflight := d.proxy.Inflight("dev")
	remaining := Object{}
	if n := p.Developer.Requests; n > 0 {
		remaining["requests"] = max(0, n-used["requests"].(int64)-int64(inflight))
	}
	elapsed := time.Since(d.start).Seconds()
	status := Object{"practice_tasks": tasks, "versions": versions, "baseline_runs": baseline, "delivered": named, "delivery_checks": checks, "materials": materials,
		"slots": Object{"total": p.Limits.Parallel, "free": p.Limits.Parallel}, "solver_settings": d.Plan.Inputs["settings"], "run_seconds": limits["run_seconds"],
		"per_run": d.Plan.Summary["budget"].(Object)["per_run"], "budget": Object{"caps": limits["dev_budget"], "used": used, "in_flight": inflight, "remaining": remaining},
		"dev_time": Object{"limit_seconds": limits["dev_seconds"], "used_seconds": d.used + elapsed, "remaining_seconds": max(0, d.remaining-elapsed)}, "now": time.Now().UTC().Format(time.RFC3339)}
	if d.Plan.Method["name"] == "research-v2" || d.Plan.Method["name"] == "research-v1" {
		status["method"] = d.Plan.Method["name"]
	}
	if d.Plan.Method["name"] == "research-v2" {
		status["researcher"], status["fallback"] = "r0", fallback
	}
	return status, nil
}

func (d *developer) operate(op string, args Object) (Object, error) {
	if d.stopping.Err() != nil {
		return nil, ErrStopped
	}
	if err := d.ctx.Err(); err != nil {
		return nil, err
	}
	if op == "status" && len(args) == 0 {
		return d.status()
	}
	if op == "history" || op == "predictions" {
		return d.historyPage(op, args)
	}
	if op == "score" {
		return d.probe(args)
	}
	if op == "researcher" && d.Plan.Method["name"] == "research-v2" {
		return d.researchAction(args)
	}
	if op == "fallback" && d.Plan.Method["name"] == "research-v2" && len(args) == 1 {
		version, _ := args["version"].(string)
		var hash string
		err := d.history(func(kind string, _ int, data Object) error {
			if kind == "harness_saved" && data["version"] == version {
				hash, _ = data["hash"].(string)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if err := d.checkedChoice(version, hash); err != nil {
			return nil, err
		}
		choice := Object{"version": version, "hash": hash}
		if err = d.begin(event{"delivery_fallback", choice}); err != nil {
			return nil, err
		}
		return d.feedback(choice, version)
	}
	if args["harness"] != "harness" {
		return nil, errors.New("unexpected workspace path")
	}
	task, _ := args["task"].(string)
	var expect Object
	switch op {
	case "run":
		var err error
		expect, err = d.expectation(args)
		if err != nil {
			return nil, err
		}
		n := 2
		if expect != nil {
			n++
		}
		if len(args) != n || d.Plan.Session.Sides[task] != "practice" {
			return nil, errors.New("expected a practice task")
		}
	case "deliver":
		if len(args) != 1 {
			return nil, errors.New("unexpected nomination options")
		}
	default:
		return nil, errors.New("unsupported portable operation")
	}
	version, hash, err := d.saveCandidate("from workspace harness")
	if err != nil {
		return nil, err
	}
	if err = d.ctx.Err(); err != nil {
		return nil, err
	}
	if op == "deliver" {
		if d.Plan.Method["name"] == "research-v2" {
			if err := d.checkedChoice(version, hash); err != nil {
				return nil, err
			}
		}
		named := Object{"version": version, "hash": hash}
		if err = d.begin(event{"delivery_designated", named}); err != nil {
			return nil, err
		}
		return d.feedback(named, version)
	}
	record, err := d.run(d.ctx, attempt{area: "dev", pool: "dev", task: task, version: version, harness: d.versionPath(version), hash: hash, expect: expect})
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(d.State, "dev/runs", record["run"].(string))
	row, err := practiceResponse(record, dir, "run_dir")
	if err != nil {
		return nil, err
	}
	return d.feedback(row, version)
}

// The portable agent sends one synchronous request at a time. Its editable
// workspace never controls the path or identity of the tools being executed.
func (d *developer) serve(in io.Reader, out io.Writer) error {
	dec, enc := json.NewDecoder(in), json.NewEncoder(out)
	dec.UseNumber()
	dec.DisallowUnknownFields()
	for n := 1; ; n++ {
		var req struct {
			Op   string
			Args Object
		}
		if err := dec.Decode(&req); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		id := fmt.Sprintf("%s-%04d", d.id, n)
		if err := d.append(event{"op_request", Object{"id": id, "op": req.Op, "args": req.Args}}); err != nil {
			return err
		}
		result, err := d.operate(req.Op, req.Args)
		var problem any
		if err != nil {
			problem = err.Error()
		}
		if writeErr := d.append(event{"op_done", Object{"id": id, "op": req.Op, "ok": err == nil, "error": problem}}); writeErr != nil {
			return writeErr
		}
		if err != nil {
			return err
		}
		if err = enc.Encode(Object{"id": id, "op": req.Op, "ok": true, "result": result}); err != nil {
			return err
		}
	}
}
