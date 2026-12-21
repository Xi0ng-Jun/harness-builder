package experiment

type researcherStart struct {
	seq        int
	session    string
	researcher any
}

type researcherFinish struct {
	seq        int
	rolledBack any
	seconds    any
	exitCode   any
	requests   any
}

// researcherLog records only the public facts reported for development.researcher.
type researcherLog struct {
	saved           []Object
	savedRecords    []any
	selectionSeqs   []any
	selectedVersion any
	fallbackVersion any
	starts          []researcherStart
	finishes        map[string]researcherFinish
}

func (r *researcherLog) observe(kind string, seq int, data Object) {
	switch kind {
	case "researcher_saved":
		r.saved = append(r.saved, data)
		r.savedRecords = append(r.savedRecords, seq)
	case "researcher_selected":
		r.selectionSeqs = append(r.selectionSeqs, seq)
		r.selectedVersion = data["version"]
	case "delivery_fallback":
		r.fallbackVersion = data["version"]
	case "dev_session_started":
		if _, ok := data["researcher"]; !ok {
			return
		}
		r.starts = append(r.starts, researcherStart{
			seq:        seq,
			session:    practiceText(data, "session"),
			researcher: data["researcher"],
		})
	case "dev_session_finished":
		if r.finishes == nil {
			r.finishes = map[string]researcherFinish{}
		}
		rolledBack := any(false)
		if value, ok := data["rolled_back"]; ok {
			rolledBack = value
		}
		var exitCode any
		if result, ok := data["agent_result"].(Object); ok {
			exitCode = result["exit_code"]
		}
		var requests any
		if usage, ok := data["usage"].(Object); ok {
			requests = usage["requests"]
		}
		r.finishes[practiceText(data, "session")] = researcherFinish{
			seq:        seq,
			rolledBack: rolledBack,
			seconds:    data["seconds"],
			exitCode:   exitCode,
			requests:   requests,
		}
	}
}

func (r *researcherLog) report(dev Object) {
	if len(r.saved) == 0 {
		return
	}
	sessions := []any{}
	for _, start := range r.starts {
		row := Object{
			"session":    start.session,
			"researcher": start.researcher,
			"records":    []any{start.seq},
		}
		if end, ok := r.finishes[start.session]; ok {
			row["records"] = append(row["records"].([]any), end.seq)
			row["rolled_back"] = end.rolledBack
			row["seconds"] = end.seconds
			row["exit_code"] = end.exitCode
			row["requests"] = end.requests
		}
		sessions = append(sessions, row)
	}
	selected := any("r0")
	if len(r.selectionSeqs) > 0 {
		selected = r.selectedVersion
	}
	dev["researcher"] = Object{
		"sessions":   sessions,
		"selected":   selected,
		"versions":   Object{"count": len(r.saved), "records": recordsCopy(r.savedRecords)},
		"selections": Object{"count": len(r.selectionSeqs), "records": recordsCopy(r.selectionSeqs)},
		"fallback":   r.fallbackVersion,
	}
}

func recordsCopy(seqs []any) []any {
	out := make([]any, len(seqs))
	copy(out, seqs)
	return out
}
