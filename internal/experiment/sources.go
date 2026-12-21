package experiment

import "errors"

type sourceEvent struct {
	kind string
	seq  int
	data Object
}

func sourceError(message string) error {
	return errors.New(message)
}

// experienceSources resolves cited practice IDs against the verified history.
// It mirrors experience._sources, failing closed on malformed records.
func (s *Session) experienceSources(ids any) ([]any, error) {
	list, ok := ids.([]any)
	if !ok || len(list) < 1 || len(list) > 16 {
		return nil, sourceError("Use --from with 1..16 distinct practice IDs")
	}
	wanted := make(map[string]bool, len(list))
	order := make([]string, 0, len(list))
	for _, raw := range list {
		ident, ok := raw.(string)
		if !ok || ident == "" || wanted[ident] {
			return nil, sourceError("Use --from with 1..16 distinct practice IDs")
		}
		wanted[ident] = true
		order = append(order, ident)
	}

	events := []sourceEvent{}
	if err := s.history(func(kind string, seq int, data Object) error {
		if kind != "split_locked" {
			var field string
			switch kind {
			case "run_finished":
				field = "run"
			case "score_finished":
				field = "score"
			case "enter_finished":
				field = "enter"
			default:
				return nil
			}
			id, _ := data[field].(string)
			if !wanted[id] {
				return nil
			}
		}
		events = append(events, sourceEvent{kind: kind, seq: seq, data: data})
		return nil
	}); err != nil {
		return nil, err
	}

	practice := map[string]bool{}
	splitFound := false
	for _, event := range events {
		if event.kind != "split_locked" {
			continue
		}
		split, ok := event.data["split"].(Object)
		if !ok {
			return nil, sourceError("invalid locked split record")
		}
		tasks, ok := split["practice"].([]any)
		if !ok {
			return nil, sourceError("invalid locked split record")
		}
		for _, raw := range tasks {
			task, ok := raw.(string)
			if !ok {
				return nil, sourceError("invalid locked split record")
			}
			practice[task] = true
		}
		splitFound = true
		break
	}
	if !splitFound {
		return nil, sourceError("missing locked split record")
	}

	found := map[string]Object{}
	for _, event := range events {
		var kind string
		switch event.kind {
		case "run_finished":
			kind = "run"
		case "score_finished":
			kind = "score"
		case "enter_finished":
			kind = "enter"
		default:
			continue
		}
		data := event.data
		area, _ := data["area"].(string)
		task, _ := data["task"].(string)
		if area != "dev" || !practice[task] {
			continue
		}
		if kind == "run" {
			pool, _ := data["pool"].(string)
			if pool != "dev" && pool != "baseline" {
				continue
			}
		}
		rawIdent, exists := data[kind]
		if !exists {
			return nil, sourceError("invalid practice source record")
		}
		ident, ok := rawIdent.(string)
		if !ok {
			return nil, sourceError("invalid practice source record")
		}
		if !wanted[ident] {
			continue
		}
		ref := Object{"id": ident, "record": event.seq, "task": task, "kind": kind}
		if kind == "run" {
			version, ok := data["version"].(string)
			if !ok {
				return nil, sourceError("invalid practice run record")
			}
			invalid, ok := data["invalid"].(Object)
			if !ok {
				return nil, sourceError("invalid practice run record")
			}
			verdict, ok := invalid["verdict"].(string)
			if !ok {
				return nil, sourceError("invalid practice run record")
			}
			ref["version"], ref["verdict"] = version, verdict
			ref["shortened"], ref["score"] = data["shortened"], data["score"]
		}
		resultKey := "score_result"
		if kind == "enter" {
			resultKey = "enter_result"
		}
		if rawResult, exists := data[resultKey]; exists && rawResult != nil {
			result, ok := rawResult.(Object)
			if !ok {
				return nil, sourceError("invalid practice result record")
			}
			if len(result) > 0 {
				exitCode, hasExit := result["exit_code"]
				timedOut, hasTimeout := result["timed_out"]
				if !hasExit || !hasTimeout {
					return nil, sourceError("invalid practice result record")
				}
				ref["exit_code"], ref["timed_out"] = exitCode, timedOut
			}
		}
		if rawPrediction, exists := data["prediction"]; exists {
			prediction, ok := rawPrediction.(Object)
			if !ok {
				return nil, sourceError("invalid practice prediction record")
			}
			outcome, ok := prediction["outcome"]
			if !ok {
				return nil, sourceError("invalid practice prediction record")
			}
			ref["outcome"] = outcome
		}
		found[ident] = ref
	}
	if len(found) != len(wanted) {
		return nil, sourceError("Cite completed practice runs, scores or environment commands only")
	}
	result := make([]any, 0, len(order))
	for _, ident := range order {
		result = append(result, found[ident])
	}
	return result, nil
}
