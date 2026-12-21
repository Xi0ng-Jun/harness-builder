package experiment

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
)

type studyResultArm struct {
	arm  string
	name string
	row  Object
}

type studyResultPair struct {
	value any
	arms  []*studyResultArm
}

func studyResultObject(value any, what string) (Object, error) {
	if obj, ok := value.(map[string]any); ok {
		return obj, nil
	}
	rv := reflect.ValueOf(value)
	if rv.IsValid() && rv.Kind() == reflect.Map && rv.Type().Key().Kind() == reflect.String {
		obj := make(Object, rv.Len())
		iter := rv.MapRange()
		for iter.Next() {
			obj[iter.Key().String()] = iter.Value().Interface()
		}
		return obj, nil
	}
	return nil, fmt.Errorf("invalid %s", what)
}

func studyResultGet(obj Object, key, what string) (any, error) {
	value, ok := obj[key]
	if !ok {
		return nil, fmt.Errorf("missing %s %q", what, key)
	}
	return value, nil
}

func studyResultStringField(obj Object, key, what string) (string, error) {
	value, err := studyResultGet(obj, key, what)
	if err != nil {
		return "", err
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("invalid %s %q", what, key)
	}
	return text, nil
}

func studyResultStringFieldOptional(obj Object, key string) (string, error) {
	if obj == nil {
		return "", nil
	}
	value, ok := obj[key]
	if !ok {
		return "", nil
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("invalid %s %q", "sitting", key)
	}
	return text, nil
}

func studyResultNumber(value any) (float64, error) {
	var number float64
	switch v := value.(type) {
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0, errors.New("invalid number")
		}
		number = f
	case float64:
		number = v
	case float32:
		number = float64(v)
	case int:
		number = float64(v)
	case int8:
		number = float64(v)
	case int16:
		number = float64(v)
	case int32:
		number = float64(v)
	case int64:
		number = float64(v)
	case uint:
		number = float64(v)
	case uint8:
		number = float64(v)
	case uint16:
		number = float64(v)
	case uint32:
		number = float64(v)
	case uint64:
		number = float64(v)
	default:
		return 0, errors.New("expected a number")
	}
	if math.IsNaN(number) || math.IsInf(number, 0) {
		return 0, errors.New("non-finite number")
	}
	return number, nil
}

func studyResultTruthy(value any) bool {
	switch v := value.(type) {
	case nil:
		return false
	case bool:
		return v
	case string:
		return v != ""
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return true
		}
		return f != 0
	case float64:
		return v != 0
	case float32:
		return v != 0
	case int:
		return v != 0
	case int8:
		return v != 0
	case int16:
		return v != 0
	case int32:
		return v != 0
	case int64:
		return v != 0
	case uint:
		return v != 0
	case uint8:
		return v != 0
	case uint16:
		return v != 0
	case uint32:
		return v != 0
	case uint64:
		return v != 0
	case []any:
		return len(v) != 0
	case map[string]any:
		return len(v) != 0
	}
	rv := reflect.ValueOf(value)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array, reflect.Map:
		return rv.Len() != 0
	}
	return true
}

func studyResultList(value any) ([]any, bool) {
	if value == nil {
		return nil, false
	}
	if list, ok := value.([]any); ok {
		return list, true
	}
	rv := reflect.ValueOf(value)
	if (rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array) || rv.Type().Elem().Kind() == reflect.Uint8 {
		return nil, false
	}
	list := make([]any, rv.Len())
	for i := range list {
		list[i] = rv.Index(i).Interface()
	}
	return list, true
}

func studyResultMissing(value any, what string) (bool, error) {
	if value == nil {
		return false, nil
	}
	list, ok := studyResultList(value)
	if !ok {
		return false, fmt.Errorf("invalid %s", what)
	}
	return len(list) != 0, nil
}

func studyResultChanged(value any) (bool, error) {
	if value == nil {
		return false, nil
	}
	if changed, ok := value.(bool); ok {
		return changed, nil
	}
	return studyResultMissing(value, "changed_since_start")
}

func studyResultPairKey(value any) (string, error) {
	switch v := value.(type) {
	case string:
		return "s:" + v, nil
	case bool:
		if v {
			return "b:1", nil
		}
		return "b:0", nil
	case json.Number, float64, float32, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		f, err := studyResultNumber(value)
		if err != nil {
			return "", err
		}
		if f == 0 {
			return "n:0", nil
		}
		return "n:" + strconv.FormatFloat(f, 'g', -1, 64), nil
	}
	return "", errors.New("invalid pair identifier")
}

func studyResultFsum(values []float64) float64 {
	partials := make([]float64, 0, len(values))
	for _, x := range values {
		i := 0
		for j := 0; j < len(partials); j++ {
			y := partials[j]
			if math.Abs(x) < math.Abs(y) {
				x, y = y, x
			}
			hi := x + y
			lo := y - (hi - x)
			if lo != 0 {
				partials[i] = lo
				i++
			}
			x = hi
		}
		partials = append(partials[:i], x)
	}
	total := 0.0
	for _, part := range partials {
		total += part
	}
	return total
}

func studyPaired(rows []any, sitting Object) (Object, error) {
	if len(rows) == 0 {
		return nil, errors.New("study pairs require rows")
	}
	sittingStatus, err := studyResultStringFieldOptional(sitting, "status")
	if err != nil {
		return nil, err
	}
	first, err := studyResultObject(rows[0], "study round")
	if err != nil {
		return nil, fmt.Errorf("round 1: %w", err)
	}
	toolValue, toolMode := first["tool"]
	if toolMode {
		if _, ok := toolValue.(string); !ok {
			return nil, errors.New("invalid study tool")
		}
	}
	control, treatment := "fresh", "inherited"
	if toolMode {
		control, treatment = "without", "with"
	}
	var pairs []*studyResultPair
	index := map[string]int{}
	for i, raw := range rows {
		row, err := studyResultObject(raw, "study round")
		if err != nil {
			return nil, fmt.Errorf("round %d: %w", i+1, err)
		}
		pairValue, err := studyResultGet(row, "pair", "round")
		if err != nil {
			return nil, fmt.Errorf("round %d: %w", i+1, err)
		}
		pairKey, err := studyResultPairKey(pairValue)
		if err != nil {
			return nil, fmt.Errorf("round %d: %w", i+1, err)
		}
		arm, err := studyResultStringField(row, "arm", "round")
		if err != nil {
			return nil, fmt.Errorf("round %d: %w", i+1, err)
		}
		name, err := studyResultStringField(row, "name", "round")
		if err != nil {
			return nil, fmt.Errorf("round %d: %w", i+1, err)
		}
		if _, err := studyResultGet(row, "delivery", "round"); err != nil {
			return nil, fmt.Errorf("round %d: %w", i+1, err)
		}
		pos, ok := index[pairKey]
		if !ok {
			pos = len(pairs)
			index[pairKey] = pos
			pairs = append(pairs, &studyResultPair{value: pairValue})
		}
		pair := pairs[pos]
		var found *studyResultArm
		for _, candidate := range pair.arms {
			if candidate.arm == arm {
				found = candidate
				break
			}
		}
		if found == nil {
			pair.arms = append(pair.arms, &studyResultArm{arm: arm, name: name, row: row})
		} else {
			found.name, found.row = name, row
		}
	}
	comparisons := make([]any, 0, len(pairs))
	deltas := make([]float64, 0, len(pairs))
	for _, pair := range pairs {
		var left, right *studyResultArm
		for _, arm := range pair.arms {
			switch arm.arm {
			case control:
				left = arm
			case treatment:
				right = arm
			}
		}
		if left == nil || right == nil {
			return nil, errors.New("pair is missing a control or treatment arm")
		}
		var reason any
		var delta any
		if !studyResultTruthy(left.row["delivery"]) || !studyResultTruthy(right.row["delivery"]) {
			reason = "undelivered"
		} else if sittingStatus != "finished" {
			reason = "exam_incomplete"
		} else {
			changedValue, ok := sitting["changed_since_start"]
			if !ok {
				return nil, errors.New("missing sitting \"changed_since_start\"")
			}
			changed, err := studyResultChanged(changedValue)
			if err != nil {
				return nil, err
			}
			if changed {
				reason = "changed_exam_objects"
			} else {
				incomplete := false
				aggregates := make(map[*studyResultArm]float64, len(pair.arms))
				for _, arm := range pair.arms {
					rawScore, err := studyResultGet(arm.row, "score", "round")
					if err != nil {
						return nil, err
					}
					if !studyResultTruthy(rawScore) {
						incomplete = true
						continue
					}
					score, err := studyResultObject(rawScore, "round score")
					if err != nil {
						return nil, err
					}
					missingRaw, err := studyResultGet(score, "without_valid_run", "score")
					if err != nil {
						return nil, err
					}
					missing, err := studyResultMissing(missingRaw, "score without_valid_run")
					if err != nil {
						return nil, err
					}
					if missing {
						incomplete = true
						continue
					}
					aggregateRaw, err := studyResultGet(score, "aggregate", "score")
					if err != nil {
						return nil, err
					}
					if aggregateRaw == nil {
						incomplete = true
						continue
					}
					aggregate, err := studyResultNumber(aggregateRaw)
					if err != nil {
						return nil, fmt.Errorf("invalid score aggregate: %w", err)
					}
					aggregates[arm] = aggregate
				}
				if incomplete {
					reason = "incomplete_scores"
				} else {
					value := aggregates[right] - aggregates[left]
					if math.IsNaN(value) || math.IsInf(value, 0) {
						return nil, errors.New("invalid pair delta")
					}
					delta = value
					deltas = append(deltas, value)
				}
			}
		}
		comparison := Object{
			"pair":    pair.value,
			control:   left.name,
			treatment: right.name,
			"delta":   delta,
			"reason":  reason,
		}
		gaps := Object{}
		hasGaps := false
		for _, arm := range pair.arms {
			raw, ok := arm.row["practice_baseline_gaps"]
			if !ok {
				raw = []any{}
			} else if _, err := studyResultMissing(raw, "practice_baseline_gaps"); err != nil {
				return nil, err
			}
			gaps[arm.arm] = raw
			if studyResultTruthy(raw) {
				hasGaps = true
			}
		}
		if hasGaps {
			comparison["practice_baseline_gaps"] = gaps
		}
		comparisons = append(comparisons, comparison)
	}
	summary := Object{
		"total_pairs":    len(pairs),
		"complete_pairs": len(deltas),
		"pairs":          comparisons,
		"mean_delta":     nil,
		"contrast":       treatment + " - " + control,
	}
	if len(deltas) != 0 {
		mean := studyResultFsum(deltas) / float64(len(deltas))
		if math.IsNaN(mean) || math.IsInf(mean, 0) {
			return nil, errors.New("invalid mean delta")
		}
		summary["mean_delta"] = mean
	}
	if toolMode {
		effect := Object{}
		for key, value := range summary {
			effect[key] = value
		}
		effect["tool"] = toolValue
		return Object{"tool_effect": effect}, nil
	}
	return Object{"transfer": summary}, nil
}

func studyResults(registration, sealed, sitting Object) (Object, error) {
	if sealed == nil {
		return nil, errors.New("missing sealed study")
	}
	rawRounds, err := studyResultGet(sealed, "rounds", "sealed study")
	if err != nil {
		return nil, err
	}
	roundList, ok := studyResultList(rawRounds)
	if !ok || len(roundList) == 0 {
		return nil, errors.New("invalid sealed study rounds")
	}
	first, err := studyResultObject(roundList[0], "sealed round")
	if err != nil {
		return nil, fmt.Errorf("round 1: %w", err)
	}
	_, transfer := first["arm"]
	var examValue any
	var status string
	var changed bool
	scores := Object{}
	if len(sitting) != 0 {
		examValue = sitting
		rawStatus, ok := sitting["status"]
		if !ok {
			return nil, errors.New("missing sitting \"status\"")
		}
		status, ok = rawStatus.(string)
		if !ok {
			return nil, errors.New("invalid sitting \"status\"")
		}
		rawChanged, ok := sitting["changed_since_start"]
		if !ok {
			return nil, errors.New("missing sitting \"changed_since_start\"")
		}
		changed, err = studyResultChanged(rawChanged)
		if err != nil {
			return nil, err
		}
		rawResults, ok := sitting["results"]
		if ok && studyResultTruthy(rawResults) {
			scores, err = studyResultObject(rawResults, "exam results")
			if err != nil {
				return nil, err
			}
		}
	}
	var baseline Object
	if rawBaseline, ok := scores["baseline"]; ok && studyResultTruthy(rawBaseline) {
		baseline, err = studyResultObject(rawBaseline, "baseline score")
		if err != nil {
			return nil, err
		}
	}
	rows := make([]any, 0, len(roundList))
	methods := Object{}
	for i, raw := range roundList {
		row, err := studyResultObject(raw, "sealed round")
		if err != nil {
			return nil, fmt.Errorf("round %d: %w", i+1, err)
		}
		name, err := studyResultStringField(row, "name", "sealed round")
		if err != nil {
			return nil, fmt.Errorf("round %d: %w", i+1, err)
		}
		method, err := studyResultStringField(row, "method", "sealed round")
		if err != nil {
			return nil, fmt.Errorf("round %d: %w", i+1, err)
		}
		delivery, err := studyResultGet(row, "delivery", "sealed round")
		if err != nil {
			return nil, fmt.Errorf("round %d: %w", i+1, err)
		}
		var score any
		if rawScore, ok := scores[name]; ok && studyResultTruthy(rawScore) {
			score, err = studyResultObject(rawScore, "round score")
			if err != nil {
				return nil, fmt.Errorf("round %d: %w", i+1, err)
			}
		}
		var delta any
		if score != nil && baseline != nil {
			scoreObject := score.(Object)
			aggregateRaw, err := studyResultGet(scoreObject, "aggregate", "score")
			if err != nil {
				return nil, fmt.Errorf("round %d: %w", i+1, err)
			}
			if aggregateRaw != nil {
				scoreAggregate, err := studyResultNumber(aggregateRaw)
				if err != nil {
					return nil, fmt.Errorf("round %d invalid score aggregate: %w", i+1, err)
				}
				baseAggregateRaw, err := studyResultGet(baseline, "aggregate", "baseline")
				if err != nil {
					return nil, fmt.Errorf("round %d: %w", i+1, err)
				}
				if baseAggregateRaw != nil {
					baseAggregate, err := studyResultNumber(baseAggregateRaw)
					if err != nil {
						return nil, fmt.Errorf("round %d invalid baseline aggregate: %w", i+1, err)
					}
					missingRaw, err := studyResultGet(scoreObject, "without_valid_run", "score")
					if err != nil {
						return nil, fmt.Errorf("round %d: %w", i+1, err)
					}
					missing, err := studyResultMissing(missingRaw, "score without_valid_run")
					if err != nil {
						return nil, fmt.Errorf("round %d: %w", i+1, err)
					}
					if !missing {
						baseMissingRaw, err := studyResultGet(baseline, "without_valid_run", "baseline")
						if err != nil {
							return nil, fmt.Errorf("round %d: %w", i+1, err)
						}
						baseMissing, err := studyResultMissing(baseMissingRaw, "baseline without_valid_run")
						if err != nil {
							return nil, fmt.Errorf("round %d: %w", i+1, err)
						}
						if !baseMissing && !changed && status == "finished" {
							value := scoreAggregate - baseAggregate
							if math.IsNaN(value) || math.IsInf(value, 0) {
								return nil, errors.New("invalid score delta")
							}
							delta = value
						}
					}
				}
			}
		}
		out := Object{}
		for key, value := range row {
			out[key] = value
		}
		out["score"] = score
		out["delta"] = delta
		rows = append(rows, out)
		key := method
		if rawArm, ok := row["arm"]; ok {
			arm, ok := rawArm.(string)
			if !ok {
				return nil, fmt.Errorf("round %d invalid arm", i+1)
			}
			key = arm
		}
		entryValue, ok := methods[key]
		var entry Object
		if !ok {
			entry = Object{"started": 0, "delivered": 0}
			methods[key] = entry
		} else {
			entry = entryValue.(Object)
		}
		started := entry["started"].(int) + 1
		delivered := entry["delivered"].(int)
		if studyResultTruthy(delivery) {
			delivered++
		}
		entry["started"] = started
		entry["delivered"] = delivered
		entry["delivery_rate"] = float64(delivered) / float64(started)
	}
	totalDelivered := 0
	for _, raw := range methods {
		totalDelivered += raw.(Object)["delivered"].(int)
	}
	result := Object{
		"started":     len(rows),
		"delivered":   totalDelivered,
		"rounds":      rows,
		"exam":        examValue,
		"next_action": "review_results",
	}
	if transfer {
		result["arms"] = methods
		paired, err := studyPaired(rows, sitting)
		if err != nil {
			return nil, err
		}
		for key, value := range paired {
			result[key] = value
		}
		for _, key := range []string{"experience", "researcher"} {
			if value, ok := registration[key]; ok {
				result[key] = value
			}
		}
	} else {
		result["methods"] = methods
		result["default_method"] = "default"
	}
	return result, nil
}
