package experiment

import (
	"encoding/json"
	"maps"
	"slices"
)

func practiceText(row Object, key string) string {
	value, _ := row[key].(string)
	return value
}

func practiceTruthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case json.Number:
		f, err := v.Float64()
		return err != nil || f != 0
	case float64:
		return v != 0
	case int:
		return v != 0
	case int64:
		return v != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	default:
		return true
	}
}

func practiceNumber(value any) (float64, bool) {
	switch v := value.(type) {
	case json.Number:
		f, err := v.Float64()
		return f, err == nil
	case float64:
		return v, true
	case float32:
		return float64(v), true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	}
	return 0, false
}

func practiceObservation(row Object) observation {
	obs := observation{
		Area:      practiceText(row, "area"),
		Pool:      practiceText(row, "pool"),
		Version:   practiceText(row, "version"),
		Task:      practiceText(row, "task"),
		Run:       practiceText(row, "run"),
		Condition: practiceText(row, "condition_id"),
		Hash:      practiceText(row, "harness_hash"),
		Allowed:   true,
	}
	if value, ok := row["model_allowed"]; ok {
		obs.Allowed = practiceTruthy(value)
	}
	obs.Shortened = practiceTruthy(row["shortened"])
	if invalid, ok := row["invalid"].(map[string]any); ok {
		obs.Invalid.Verdict, _ = invalid["verdict"].(string)
	}
	if score, ok := row["score"]; ok && score != nil {
		if value, ok := practiceNumber(score); ok {
			obs.Score = &value
		}
	}
	obs.Failure, _ = practiceNumber(row["failure_score"])
	return obs
}

func practiceExclusion(obs observation, status string) string {
	if obs.Area != "dev" || (obs.Pool != "dev" && obs.Pool != "baseline") {
		return "outside_practice"
	}
	if status != "finished" {
		if status == "started" || status == "aborted" {
			return status
		}
		return "unfinished"
	}
	if obs.Shortened {
		return "shortened"
	}
	if !obs.Allowed {
		return "different_settings"
	}
	if obs.Invalid.Verdict != "valid" && obs.Invalid.Verdict != "no_condition" {
		return "invalid"
	}
	if obs.Condition == "" || obs.Hash == "" {
		return "unverified_identity"
	}
	return ""
}

func practiceIntersects(left, right map[string]bool) bool {
	for value := range left {
		if right[value] {
			return true
		}
	}
	return false
}

func practiceCounts(counts map[string]int) Object {
	result := Object{}
	for key, count := range counts {
		result[key] = count
	}
	return result
}

// practiceReview summarizes practice coverage and paired comparisons for v0
// against candidate, matching evidence.summary(evidence.review(...)). Rows are
// already deduplicated evidence.history rows; predictions are not included.
func practiceReview(tasks []string, rows []Object, hashes map[string]string, candidate string) Object {
	return reviewVersions(tasks, rows, hashes, "v0", candidate, false)
}

func (p *practiceLog) compare(tasks []string, left, right string, researchV2 bool) Object {
	if researchV2 {
		result := reviewVersions(tasks, p.rows, p.hashes, left, right, true)
		result["misses_without_rerun"] = p.predictions.misses(right)
		return result
	}
	// v1 reports only tasks actually attempted on either side, even if excluded.
	seen := map[string]bool{}
	var comparable []observation
	for _, row := range p.rows {
		o := practiceObservation(row)
		if o.Version == left || o.Version == right {
			seen[o.Task] = true
			if practiceExclusion(o, practiceText(row, "status")) == "" {
				comparable = append(comparable, o)
			}
		}
	}
	_, pair := compareVersions(slices.Collect(maps.Keys(seen)), comparable, left, right)
	delete(pair, "total")
	return pair
}

func addRunID(parent Object, key, run string) {
	ids, _ := parent[key].([]string)
	parent[key] = append(ids, run)
}

func reviewVersions(tasks []string, rows []Object, hashes map[string]string, left, candidate string, detail bool) Object {
	practice := map[string]bool{}
	for _, task := range tasks {
		practice[task] = true
	}
	conditions := map[string]map[string]map[string]bool{}
	others := map[string]Object{}
	excluded := map[string]map[string]Object{}
	excludedRuns := map[string]int{}
	comparable := []observation{}
	for _, row := range rows {
		task := practiceText(row, "task")
		if !practice[task] {
			continue
		}
		obs := practiceObservation(row)
		version := obs.Version
		reason := practiceExclusion(obs, practiceText(row, "status"))
		if reason == "" && hashes[version] != obs.Hash {
			reason = "version_mismatch"
		}
		if version != left && version != candidate {
			if reason == "" {
				if others[task] == nil {
					others[task] = Object{}
				}
				addRunID(others[task], version, obs.Run)
			}
		} else if reason != "" {
			excludedRuns[reason]++
			if detail {
				if excluded[task] == nil {
					excluded[task] = map[string]Object{}
				}
				if excluded[task][version] == nil {
					excluded[task][version] = Object{}
				}
				addRunID(excluded[task][version], reason, obs.Run)
			}
		} else {
			if conditions[version] == nil {
				conditions[version] = map[string]map[string]bool{}
			}
			if conditions[version][task] == nil {
				conditions[version][task] = map[string]bool{}
			}
			conditions[version][task][obs.Condition] = true
			comparable = append(comparable, obs)
		}
	}

	practiceIDs := slices.Sorted(maps.Keys(practice))
	_, comparison := compareVersions(practiceIDs, comparable, left, candidate)
	paired := comparison["tasks"].(Object)
	regressions, crossing := comparison["regressions"].([]string), []string{}
	singleEach, missingScores := 0, 0
	for _, task := range slices.Sorted(maps.Keys(paired)) {
		pair := paired[task].(Object)
		a, b := pair["left"].(Object), pair["right"].(Object)
		if a["count"].(int) == 1 && b["count"].(int) == 1 {
			singleEach++
		}
		missingScores += a["missing"].(int) + b["missing"].(int)
		if a["min"].(float64) < b["max"].(float64) && b["min"].(float64) < a["max"].(float64) {
			crossing = append(crossing, task)
		}
	}

	gapCounts := map[string]int{}
	gaps, othersOnly := Object{}, Object{}
	for _, task := range practiceIDs {
		if paired[task] != nil {
			continue
		}
		leftConditions, rightConditions := conditions[left][task], conditions[candidate][task]
		var reason string
		switch {
		case len(leftConditions) == 0 || len(rightConditions) == 0:
			if len(leftConditions) == 0 && len(rightConditions) == 0 {
				reason = "missing_both"
			} else if len(leftConditions) == 0 {
				reason = "missing_left"
			} else {
				reason = "missing_right"
			}
		case !practiceIntersects(leftConditions, rightConditions):
			reason = "condition_mismatch"
		case hashes[left] == hashes[candidate]:
			reason = "same_snapshot"
		default:
			reason = "ambiguous"
		}
		gapCounts[reason]++
		gaps[task] = reason
		if len(rightConditions) == 0 && len(others[task]) > 0 {
			othersOnly[task] = others[task]
		}
	}
	if detail {
		delete(comparison, "total")
		comparison["practice_total"] = len(practice)
		comparison["right_tested"] = append([]string{}, slices.Sorted(maps.Keys(conditions[candidate]))...)
		comparison["gaps"], comparison["excluded"] = gaps, excluded
		comparison["ranges_cross"], comparison["other_version_runs"] = crossing, othersOnly
		return comparison
	}

	shownRegressions := regressions
	if len(shownRegressions) > 5 {
		shownRegressions = shownRegressions[:5]
	}
	shownCrossing := crossing
	if len(shownCrossing) > 5 {
		shownCrossing = shownCrossing[:5]
	}
	result := Object{
		"left":                left,
		"right":               candidate,
		"practice_total":      len(practice),
		"common":              len(paired),
		"delta":               comparison["delta"],
		"right_tested":        len(conditions[candidate]),
		"other_versions_only": len(othersOnly),
		"gaps":                practiceCounts(gapCounts),
		"excluded_runs":       practiceCounts(excludedRuns),
		"single_each":         singleEach,
		"missing_scores":      missingScores,
		"regressions":         shownRegressions,
		"ranges_cross":        shownCrossing,
	}
	if len(regressions) > 5 {
		result["regressions_total"] = len(regressions)
	}
	if len(crossing) > 5 {
		result["ranges_cross_total"] = len(crossing)
	}
	return result
}
