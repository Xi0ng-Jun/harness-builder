package experiment

import (
	"encoding/json"
	"math"
	"slices"
)

type observation struct {
	Area, Pool, Version, Task, Run string
	Condition                      string `json:"condition_id"`
	Hash                           string `json:"harness_hash"`
	Allowed                        bool   `json:"model_allowed"`
	Shortened                      bool
	Invalid                        struct{ Verdict, Reason string }
	Score                          *float64
	Failure                        float64 `json:"failure_score"`
	Usage                          map[string]json.RawMessage
}

type key struct{ condition, version, hash string }
type cell []observation

func (c cell) summary() Object {
	lo, hi := math.Inf(1), math.Inf(-1)
	total := 0.
	missing := 0
	sources := []any{}
	for _, o := range c {
		value := o.Failure
		if o.Score != nil {
			value = *o.Score
		} else {
			missing++
		}
		total += value
		lo = min(lo, value)
		hi = max(hi, value)
		sources = append(sources, Object{"area": o.Area, "run": o.Run})
	}
	return Object{"count": len(c), "mean": total / float64(len(c)), "min": lo, "max": hi, "missing": missing, "sources": sources}
}

func comparisons(tasks []string, rows []observation, candidate string) (Object, Object) {
	return compareVersions(tasks, rows, "v0", candidate)
}

func compareVersions(tasks []string, rows []observation, reference, candidate string) (Object, Object) {
	byTask := map[string]map[key]cell{}
	baseline := map[string]map[key]cell{}
	for _, o := range rows {
		if o.Area != "dev" || (o.Pool != "dev" && o.Pool != "baseline") || !o.Allowed || o.Shortened || o.Hash == "" || o.Condition == "" || o.Invalid.Verdict != "valid" && o.Invalid.Verdict != "no_condition" {
			continue
		}
		k := key{o.Condition, o.Version, o.Hash}
		if byTask[o.Task] == nil {
			byTask[o.Task] = map[key]cell{}
			baseline[o.Task] = map[key]cell{}
		}
		byTask[o.Task][k] = append(byTask[o.Task][k], o)
		if o.Pool == "baseline" && o.Version == "v0" {
			baseline[o.Task][k] = append(baseline[o.Task][k], o)
		}
	}
	ids := slices.Clone(tasks)
	slices.Sort(ids)
	cells, pairs := Object{}, Object{}
	missing, unknown, regressions := []string{}, []string{}, []string{}
	base, left, right := 0., 0., 0.
	missingScores := 0
	for _, id := range ids {
		if len(baseline[id]) == 1 {
			for _, group := range baseline[id] {
				c := group.summary()
				cells[id] = c
				base += c["mean"].(float64)
				missingScores += c["missing"].(int)
			}
		} else {
			missing = append(missing, id)
		}
		// Compare only an unambiguous pair under exactly the same conditions.
		var x, y key
		matches := 0
		for a := range byTask[id] {
			if a.version != reference {
				continue
			}
			for b := range byTask[id] {
				if b.version == candidate && a.condition == b.condition && a.hash != b.hash {
					matches++
					x, y = a, b
				}
			}
		}
		if matches != 1 {
			unknown = append(unknown, id)
			continue
		}
		a, b := byTask[id][x].summary(), byTask[id][y].summary()
		av, bv := a["mean"].(float64), b["mean"].(float64)
		left += av
		right += bv
		if bv < av {
			regressions = append(regressions, id)
		}
		pairs[id] = Object{"left": a, "right": b, "delta": bv - av, "condition_id": x.condition}
	}
	summary := Object{"total": len(ids), "covered": len(cells), "tasks": cells, "mean": nil, "missing_scores": missingScores, "unverified": missing}
	if len(cells) > 0 {
		summary["mean"] = base / float64(len(cells))
	}
	if candidate == "" {
		return summary, nil
	}
	pair := Object{"left": reference, "right": candidate, "tasks": pairs, "common": len(pairs), "total": len(ids), "unverified": unknown, "regressions": regressions, "left_mean": nil, "right_mean": nil, "delta": nil}
	if n := float64(len(pairs)); n > 0 {
		pair["left_mean"], pair["right_mean"], pair["delta"] = left/n, right/n, right/n-left/n
	}
	return summary, pair
}
