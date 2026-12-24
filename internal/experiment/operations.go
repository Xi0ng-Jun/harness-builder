package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type developer struct {
	*Runtime
	ctx                                  context.Context
	id, dir, workspace, materials, brief string
	researcher, guide, disabledTool      string
	workerKey                            string
	workerBaseEnv                        []string
	workerOps                            string
	start                                time.Time
	used, remaining                      float64
	slots                                chan struct{}
	batchesMu                            sync.Mutex
	batches                              map[string]*practiceBatch
	opSeq                                atomic.Int64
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
		"slots": Object{"total": p.Limits.Parallel, "free": int(p.Limits.Parallel) - len(d.slots)}, "solver_settings": d.Plan.Inputs["settings"], "run_seconds": limits["run_seconds"],
		"per_run": d.Plan.Summary["budget"].(Object)["per_run"], "budget": Object{"caps": limits["dev_budget"], "used": used, "in_flight": inflight, "remaining": remaining},
		"dev_time": Object{"limit_seconds": limits["dev_seconds"], "used_seconds": d.used + elapsed, "remaining_seconds": max(0, d.remaining-elapsed)}, "now": time.Now().UTC().Format(time.RFC3339)}
	if d.Plan.Method["name"] == "research-v2" || d.Plan.Method["name"] == "research-v1" {
		status["method"] = d.Plan.Method["name"]
	}
	if d.Plan.Method["name"] == "research-v2" {
		status["researcher"], status["fallback"] = d.researcher, fallback
	}
	return status, nil
}

func (d *developer) operate(op string, args Object) (Object, error) {
	return d.request("", op, args)
}

func (d *developer) Handle(ctx context.Context, op string, args map[string]any) (map[string]any, error) {
	_ = ctx
	id := fmt.Sprintf("%s-%04d", d.id, d.opSeq.Add(1))
	return d.request(id, op, args)
}

func (d *developer) waitBatches() error {
	d.batchesMu.Lock()
	pending := make([]*practiceBatch, 0, len(d.batches))
	for _, b := range d.batches {
		pending = append(pending, b)
	}
	d.batchesMu.Unlock()
	var failure error
	for _, b := range pending {
		<-b.done
		failure = errors.Join(failure, b.err)
	}
	return failure
}

func (d *developer) request(id, op string, args Object) (Object, error) {
	if d.stopping.Err() != nil {
		return nil, ErrStopped
	}
	if err := d.ctx.Err(); err != nil {
		return nil, err
	}
	if d.disabledTool != "" && op == d.disabledTool {
		return nil, fmt.Errorf("tool %q is disabled for this study arm", op)
	}
	if op == "status" && len(args) == 0 {
		return d.status()
	}
	if op == "history" || op == "predictions" {
		return d.historyPage(op, args)
	}
	if (op == "run" || op == "score") && d.slots != nil {
		if err := d.takeSlot(); err != nil {
			return nil, err
		}
		defer func() { <-d.slots }()
	}
	if op == "score" {
		return d.probe(args)
	}
	if op == "enter" {
		return d.enterOp(args)
	}
	if op == "researcher" && d.Plan.Method["name"] == "research-v2" {
		return d.researchAction(args)
	}
	if op == "worker" && d.Plan.Method["name"] == "research-v2" {
		return d.delegate(args)
	}
	v2 := d.Plan.Method["name"] == "research-v2"
	research := v2 || d.Plan.Method["name"] == "research-v1"
	if research && op == "run-many" {
		return d.queueBatch(id, args)
	}
	if research && op == "wait" {
		return d.waitBatch(args)
	}
	if research && (op == "compare" || op == "diff" || op == "restore") {
		return d.inspectVersions(op, args)
	}
	task, _ := args["task"].(string)
	var expect Object
	var seconds float64
	for key := range args {
		if key != "version" && key != "harness" && !(op == "run" && (key == "expect" || key == "task" || key == "seconds")) {
			return nil, errors.New("unexpected version option")
		}
	}
	switch op {
	case "run":
		var err error
		expect, err = d.expectation(args)
		if err != nil {
			return nil, err
		}
		if d.Plan.Session.Sides[task] != "practice" {
			return nil, errors.New("expected a practice task")
		}
		if args["seconds"] != nil {
			seconds, _ = practiceNumber(args["seconds"])
			if !(seconds > 0 && seconds <= d.Plan.Inputs["limits"].(Object)["run_seconds"].(float64)) {
				return nil, errors.New("invalid solver time limit")
			}
		}
	case "deliver":
	case "save", "fallback":
		if !v2 || op == "fallback" && args["version"] == nil {
			return nil, errors.New("expected a research-v2 operation on a saved version")
		}
	default:
		return nil, errors.New("unsupported portable operation")
	}
	version, hash, err := d.selectCandidate(args)
	if err != nil {
		return nil, err
	}
	if err = d.ctx.Err(); err != nil {
		return nil, err
	}
	if op == "save" {
		meta, err := d.savedMeta(version)
		if err != nil {
			return nil, err
		}
		return d.feedback(meta, version)
	}
	if op == "deliver" || op == "fallback" {
		if err := d.checkedChoice(version, hash); err != nil {
			return nil, err
		}
		kind := "delivery_designated"
		if op == "fallback" {
			kind = "delivery_fallback"
		}
		named := Object{"version": version, "hash": hash}
		if err = d.begin(event{kind, named}); err != nil {
			return nil, err
		}
		if research && op == "deliver" {
			p, err := d.practiceHistory()
			if err != nil {
				return nil, err
			}
			tasks := d.Plan.Project.Tasks.Practice
			pair := p.compare(tasks, "v0", version, v2 && version != "v0")
			unverified := []string{}
			for _, id := range tasks {
				if pair["tasks"].(Object)[id] == nil {
					unverified = append(unverified, id)
				}
			}
			slices.Sort(unverified)
			named["common"], named["regressions"], named["unverified"] = pair["common"], pair["regressions"], unverified
		}
		return d.feedback(named, version)
	}
	record, err := d.run(d.ctx, attempt{area: "dev", pool: "dev", task: task, version: version, harness: d.versionPath(version), hash: hash, expect: expect, seconds: seconds})
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(d.State, "dev/runs", record["run"].(string))
	row, err := d.practiceResponse(record, dir, "run_dir")
	if err != nil {
		return nil, err
	}
	return d.feedback(row, version)
}

// Only the stdio loop owns the batch map. Settle all work before closing the
// developer's gateway key, even on EOF, failed writes or a stopped agent.
func (d *developer) serve(in io.Reader, out io.Writer) (failure error) {
	d.slots = make(chan struct{}, d.Plan.Project.Limits.Parallel)
	d.batchesMu.Lock()
	d.batches = map[string]*practiceBatch{}
	d.batchesMu.Unlock()
	defer func() {
		failure = errors.Join(failure, d.waitBatches())
	}()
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
		result, err := d.request(id, req.Op, req.Args)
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
