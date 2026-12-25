package experiment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"sync"
	"sync/atomic"
)

type canceledRequestError struct{}

func (canceledRequestError) Error() string { return "request canceled" }
func (canceledRequestError) Unwrap() error { return context.Canceled }

var errRequestCanceled error = canceledRequestError{}

type practiceBatch struct {
	done   chan struct{}
	result Object
	err    error
}

func (d *developer) takeSlot(ctx context.Context, slots chan struct{}) error {
	if d.stopping.Err() != nil {
		return ErrStopped
	}
	if err := d.ctx.Err(); err != nil {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return errRequestCanceled
	}
	var reqDone <-chan struct{}
	if ctx != nil {
		reqDone = ctx.Done()
	}
	select {
	case slots <- struct{}{}:
		if d.stopping.Err() != nil {
			<-slots
			return ErrStopped
		}
		if err := d.ctx.Err(); err != nil {
			<-slots
			return err
		}
		if ctx != nil && ctx.Err() != nil {
			<-slots
			return errRequestCanceled
		}
		return nil
	case <-d.ctx.Done():
		return d.ctx.Err()
	case <-d.stopping.Done():
		return ErrStopped
	case <-reqDone:
		return errRequestCanceled
	}
}

func (d *developer) waitBatch(ctx context.Context, args Object) (Object, error) {
	id := practiceText(args, "id")
	if id == "" || len(args) != 1 {
		return nil, errors.New("expected a batch id")
	}
	d.batchesMu.Lock()
	b := d.batches[id]
	d.batchesMu.Unlock()
	if b != nil {
		var reqDone <-chan struct{}
		if ctx != nil {
			reqDone = ctx.Done()
		}
		select {
		case <-b.done:
			return b.result, b.err
		case <-reqDone:
			return nil, errRequestCanceled
		case <-d.ctx.Done():
			return nil, d.ctx.Err()
		case <-d.stopping.Done():
			return nil, ErrStopped
		}
	}
	var result Object
	err := d.history(func(kind string, _ int, row Object) error {
		if kind == "batch_done" && row["id"] == id {
			result = row
		}
		return nil
	})
	if err == nil && result == nil {
		err = errors.New("unknown batch id")
	}
	return result, err
}

func (d *developer) queueBatch(ctx context.Context, id string, args Object) (Object, error) {
	version := practiceText(args, "version")
	tasks, _ := args["tasks"].([]any)
	async, valid := args["no_wait"].(bool)
	d.batchesMu.Lock()
	exists := d.batches != nil && d.batches[id] != nil
	initialized := d.batches != nil
	d.batchesMu.Unlock()
	if id == "" || !initialized || exists || len(tasks) == 0 || !versionName.MatchString(version) || !(len(args) == 2 || len(args) == 3 && valid) {
		return nil, errors.New("expected a saved version and distinct practice tasks")
	}
	seen := map[string]bool{}
	children := make([]any, len(tasks))
	taskNames := make([]string, len(tasks))
	for i, value := range tasks {
		task, _ := value.(string)
		if seen[task] || d.Plan.Session.Sides[task] != "practice" {
			return nil, errors.New("expected distinct practice tasks")
		}
		seen[task] = true
		taskNames[i] = task
		children[i] = Object{"task": task, "id": fmt.Sprintf("child-%s-%04d", id, i+1)}
	}
	meta, err := d.savedMeta(version)
	if err != nil {
		return nil, err
	}
	batch := Object{"id": id, "version": version, "hash": meta["hash"], "children": children}
	if err = d.begin(event{"batch_queued", batch}); err != nil {
		return nil, err
	}
	b := &practiceBatch{done: make(chan struct{})}
	d.batchesMu.Lock()
	if d.batches[id] != nil {
		d.batchesMu.Unlock()
		return nil, errors.New("duplicate batch id")
	}
	d.batches[id] = b
	d.batchesMu.Unlock()
	slotCtx := ctx
	if async {
		slotCtx = d.ctx
	}
	d.trackOp(&trackedOp{id: id, op: "run-many", status: "queued", tasks: taskNames, version: version})
	go func() {
		defer close(b.done)
		defer d.untrackOp(id)
		b.result, b.err = d.runBatchWithCtx(slotCtx, id, batch)
	}()
	if async {
		return Object{"id": id, "version": version, "status": "queued"}, nil
	}
	<-b.done
	if b.err != nil {
		return nil, b.err
	}
	if ctx != nil && ctx.Err() != nil && d.ctx.Err() == nil && d.stopping.Err() == nil {
		return nil, errRequestCanceled
	}
	return b.result, b.err
}

func (d *developer) runBatch(batch Object) (Object, error) {
	return d.runBatchWithCtx(d.ctx, practiceText(batch, "id"), batch)
}

func (d *developer) runBatchWithCtx(slotCtx context.Context, opID string, batch Object) (Object, error) {
	children := batch["children"].([]any)
	rows := make([]any, len(children))
	failures := make([]error, len(children))
	var cursor atomic.Int64
	var wg sync.WaitGroup
	for range min(len(children), cap(d.slots)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(cursor.Add(1)) - 1
				if i >= len(children) {
					return
				}
				rows[i], failures[i] = d.runChild(slotCtx, opID, batch, children[i].(Object))
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(failures...); err != nil {
		return nil, err
	}
	result := maps.Clone(batch)
	result["children"] = rows
	result, err := d.feedback(result, practiceText(batch, "version"))
	if err != nil {
		return nil, err
	}
	return result, d.append(event{"batch_done", result})
}

func (d *developer) runChild(slotCtx context.Context, opID string, batch, child Object) (Object, error) {
	row := maps.Clone(child)
	row["batch"] = batch["id"]
	finish := func(status, reason string) (Object, error) {
		row["status"], row["reason"] = status, reason
		return row, d.append(event{"batch_child", row})
	}
	if err := d.takeSlot(slotCtx, d.slots); err != nil {
		if errors.Is(err, errRequestCanceled) && d.ctx.Err() == nil && d.stopping.Err() == nil {
			return finish("not_started", "request canceled")
		}
		return finish("not_started", "session stopped")
	}
	d.incOpRunning(opID)
	defer func() {
		d.decOpRunning(opID)
		<-d.slots
	}()
	row["status"] = "started"
	if d.ctx.Err() != nil {
		return finish("not_started", "session stopped")
	}
	if err := d.begin(event{"batch_child", row}); err != nil {
		if errors.Is(err, ErrStopped) {
			return finish("not_started", "session stopped")
		}
		return nil, err
	}
	version := practiceText(batch, "version")
	a := attempt{area: "dev", pool: "dev", task: practiceText(child, "task"), version: version, harness: d.versionPath(version), hash: practiceText(batch, "hash")}
	// Commit the child receipt with run_finished, leaving no replay gap.
	a.completion = func(record Object) event {
		row["status"], row["run"], row["verdict"] = "finished", record["run"], record["invalid"].(Object)["verdict"]
		row["path"] = filepath.Join(d.State, "dev/runs", practiceText(record, "run"))
		if practiceExclusion(practiceObservation(record), "finished") == "" {
			row["score"] = record["score"]
		}
		return event{"batch_child", row}
	}
	_, err := d.run(d.ctx, a)
	if errors.Is(err, errRunBudget) {
		return finish("refused", "run unavailable or development budget reached")
	}
	if err != nil {
		if d.ctx.Err() != nil || errors.Is(err, ErrStopped) {
			return finish("needs_review", "run interrupted")
		}
		return nil, err
	}
	return row, nil
}
