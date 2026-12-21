package experiment

import (
	"errors"
	"fmt"
	"maps"
)

// recoverBatches closes run-many batches interrupted before their final ledger
// records. Native stdio has no response files, and recovery never reruns tasks:
// children that had not started are marked not_started, while children that
// were started are marked needs_review so their uncertain runs are inspected.
func (d *developer) recoverBatches() error {
	queued := map[string]Object{}
	done := map[string]Object{}
	progress := map[string]Object{}
	openRequests := map[string]string{}
	var order []string
	err := d.history(func(kind string, _ int, data Object) error {
		switch kind {
		case "batch_queued":
			id, _ := data["id"].(string)
			if id == "" {
				return errors.New("batch_queued record is missing an id")
			}
			if _, seen := queued[id]; !seen {
				order = append(order, id)
			}
			queued[id] = data
		case "batch_done":
			if id, _ := data["id"].(string); id != "" {
				done[id] = data
			}
		case "batch_child":
			if id, _ := data["id"].(string); id != "" {
				progress[id] = data
			}
		case "op_request":
			if id, _ := data["id"].(string); id != "" {
				op, _ := data["op"].(string)
				if op == "" {
					op = "run-many"
				}
				openRequests[id] = op
			}
		case "op_done":
			if id, _ := data["id"].(string); id != "" {
				delete(openRequests, id)
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, id := range order {
		batch := queued[id]
		if _, finished := done[id]; !finished {
			children, err := recoverBatchChildren(id, batch, progress)
			if err != nil {
				return err
			}
			summary := maps.Clone(batch)
			summary["children"] = children
			summary, err = d.feedback(summary, practiceText(batch, "version"))
			if err != nil {
				return err
			}
			if summary == nil {
				return errors.New("missing batch summary")
			}
			if err = d.append(event{"batch_done", summary}); err != nil {
				return err
			}
		}
		if op, open := openRequests[id]; open {
			if err = d.append(event{"op_done", Object{"id": id, "op": op, "ok": true, "error": nil}}); err != nil {
				return err
			}
		}
	}
	return nil
}

func recoverBatchChildren(batchID string, batch Object, progress map[string]Object) ([]any, error) {
	var queued []any
	switch value := batch["children"].(type) {
	case nil:
	case []any:
		queued = value
	default:
		return nil, fmt.Errorf("batch %q children must be a list", batchID)
	}
	children := make([]any, 0, len(queued))
	for _, value := range queued {
		item, ok := value.(Object)
		if !ok {
			return nil, fmt.Errorf("batch %q child must be an object", batchID)
		}
		child := maps.Clone(item)
		if child == nil {
			child = Object{}
		}
		id, _ := item["id"].(string)
		if id != "" {
			if row, ok := progress[id]; ok {
				maps.Copy(child, row)
			}
			child["id"] = id
		}
		if task, ok := item["task"]; ok {
			child["task"] = task
		}
		child["batch"] = batchID
		status, hasStatus := child["status"]
		if !hasStatus {
			child["status"], child["reason"] = "not_started", "session interrupted before start"
		} else if status == "started" {
			child["status"], child["reason"] = "needs_review", "session interrupted during run"
		}
		children = append(children, child)
	}
	return children, nil
}
