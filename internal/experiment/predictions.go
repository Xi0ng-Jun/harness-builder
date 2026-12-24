package experiment

import (
	"cmp"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"harness-builder/internal/identity"
)

// Only the fixed scorer's public JSON can supply a measurement. In particular
// the failure penalty used in aggregate comparisons is not an observation.
func observePrediction(path string, record, expect Object) Object {
	_, run := record["run"]
	if run {
		invalid, _ := record["invalid"].(Object)
		if invalid["verdict"] != "valid" && invalid["verdict"] != "no_condition" {
			return unknownPrediction(expect, "invalid_run")
		}
	}
	result, _ := record["score_result"].(Object)
	if !succeeded(result) {
		return unknownPrediction(expect, "scoring_failed")
	}
	metric, custom := expect["metric"].(string)
	if !custom && run {
		return measuredPrediction(expect, record["score"])
	}
	if !custom {
		return measuredPrediction(expect, record["score_value"])
	}
	if !regularScoreFile(path) {
		return unknownPrediction(expect, "no_measurement")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return unknownPrediction(expect, "no_measurement")
	}
	value, err := identity.Decode(raw)
	if err != nil {
		return unknownPrediction(expect, "no_measurement")
	}
	for _, part := range strings.Split(metric, ".") {
		obj, _ := value.(Object)
		value = obj[part]
	}
	return measuredPrediction(expect, value)
}

func regularScoreFile(path string) bool {
	if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
		return false
	}
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular()
}

type predictionEntry struct {
	row     Object
	seq     int
	records []any
}

type predictionLog struct {
	entries    map[string]predictionEntry
	starts     map[string]int
	retested   map[[2]string]int
	hashes     map[string]string
	nomination Object
}

// Track the start, not just the end, of a qualifying rerun. A run already
// underway at the time of a miss cannot be a response to it.
func (p *predictionLog) observe(event string, seq int, data Object, sides map[string]string) {
	if p.entries == nil {
		p.entries = map[string]predictionEntry{}
		p.starts = map[string]int{}
		p.retested = map[[2]string]int{}
		p.hashes = map[string]string{}
	}
	version := practiceText(data, "version")
	switch event {
	case "harness_saved":
		p.hashes[version] = practiceText(data, "hash")
		return
	case "delivery_designated":
		p.nomination = Object{"version": version, "record": seq, "misses_without_rerun": p.misses(version)}
		return
	}
	kind, status, _ := strings.Cut(event, "_")
	task := practiceText(data, "task")
	if (kind != "run" && kind != "score") || (status != "started" && status != "finished" && status != "aborted") || data["area"] != "dev" || sides[task] != "practice" || kind == "run" && data["pool"] != "dev" {
		return
	}
	id := practiceText(data, kind)
	if id == "" {
		return
	}
	if kind == "run" {
		if status == "started" {
			p.starts[id] = seq
		} else {
			start, ok := p.starts[id]
			delete(p.starts, id)
			if ok && status == "finished" && data["score"] != nil && data["harness_hash"] == p.hashes[version] && practiceExclusion(practiceObservation(data), status) == "" {
				key := [2]string{task, version}
				p.retested[key] = max(p.retested[key], start)
			}
		}
	}
	prediction, _ := data["prediction"].(Object)
	expect, _ := prediction["expect"].(Object)
	if expect == nil {
		return
	}
	previous, known := p.entries[id]
	if status != "started" {
		if !known || previous.row["status"] != "started" || previous.row["task"] != task || previous.row["kind"] != kind {
			return
		}
		// The pre-run entry owns the prediction, never the completion.
		expect = previous.row["prediction"].(Object)["expect"].(Object)
		prediction = maps.Clone(prediction)
		prediction["expect"] = expect
	}
	switch status {
	case "started":
		prediction = unknownPrediction(expect, "no_result_yet")
	case "aborted":
		prediction = unknownPrediction(expect, "aborted")
	}
	row := Object{"id": id, "kind": kind, "task": task, "status": status, "prediction": prediction}
	keys := []string{"version", "harness_hash", "condition_id", "shortened"}
	if kind == "score" {
		keys = []string{"product_hash"}
	}
	for _, key := range keys {
		if v, ok := data[key]; ok {
			row[key] = v
		}
	}
	p.entries[id] = predictionEntry{row, seq, append(previous.records, seq)}
}

func (p *predictionLog) ordered() []predictionEntry {
	rows := slices.Collect(maps.Values(p.entries))
	slices.SortFunc(rows, func(a, b predictionEntry) int { return cmp.Compare(b.seq, a.seq) })
	return rows
}

func (p *predictionLog) misses(version string) []any {
	seen := map[string]bool{}
	misses := []any{}
	for _, entry := range p.ordered() {
		row := entry.row
		task := row["task"].(string)
		if seen[task] || row["prediction"].(Object)["outcome"] != "missed" {
			continue
		}
		seen[task] = true
		if p.retested[[2]string{task, version}] > entry.seq {
			continue
		}
		item := Object{"id": row["id"], "task": task}
		if v, ok := row["version"]; ok {
			item["version"] = v
		}
		misses = append(misses, item)
	}
	return misses
}

func (p *predictionLog) recent() []any {
	recent := []any{}
	for _, entry := range p.ordered() {
		row := entry.row
		recent = append(recent, Object{"id": row["id"], "task": row["task"], "outcome": row["prediction"].(Object)["outcome"]})
		if len(recent) == 5 {
			break
		}
	}
	return recent
}

func (p *predictionLog) report(dev Object) {
	if len(p.entries) == 0 {
		return
	}
	rows := []any{}
	for _, entry := range p.ordered() {
		row := maps.Clone(entry.row)
		prediction := row["prediction"].(Object)
		delete(row, "prediction")
		expect := prediction["expect"].(Object)
		for _, key := range []string{"min", "max", "metric", "revises"} {
			if v, ok := expect[key]; ok {
				row[key] = v
			}
		}
		if choices, ok := expect["alternatives"].([]any); ok {
			bounds := []any{}
			for _, choice := range choices {
				obj, _ := choice.(Object)
				item := Object{}
				for _, key := range []string{"min", "max"} {
					if v, ok := obj[key]; ok {
						item[key] = v
					}
				}
				bounds = append(bounds, item)
			}
			row["alternatives"], row["matches"] = bounds, prediction["matches"]
		}
		row["outcome"], row["actual"], row["reason"], row["records"] = prediction["outcome"], prediction["actual"], prediction["reason"], entry.records
		rows = append(rows, row)
	}
	dev["predictions"] = rows
	if p.nomination != nil {
		dev["last_nomination"] = p.nomination
	}
}

func (d *developer) expectation(args Object) (Object, error) {
	value, provided := args["expect"]
	if !provided {
		return nil, nil
	}
	expect, ok := value.(Object)
	if !ok || d.Plan.Method["name"] != "research-v2" {
		return nil, errors.New("expected a research-v2 prediction")
	}
	completed := map[string]bool{}
	if _, revises := expect["revises"]; revises {
		var p predictionLog
		err := d.history(func(kind string, seq int, data Object) error {
			p.observe(kind, seq, data, d.Plan.Session.Sides)
			return nil
		})
		if err != nil {
			return nil, err
		}
		for id, e := range p.entries {
			completed[id] = e.row["status"] == "finished"
		}
	}
	return expect, validateExpectation(expect, completed)
}
