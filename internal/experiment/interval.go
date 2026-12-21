package experiment

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"regexp"
	"strings"
	"unicode/utf8"
)

var (
	intervalMetricPattern = regexp.MustCompile(`^[\p{L}\p{N}_-]+(?:\.[\p{L}\p{N}_-]+)*$`)
	intervalPriorPattern  = regexp.MustCompile(`^[rs][0-9]+$`)
)

// intervalRat converts JSON numbers the way Python json does: integer literals
// keep arbitrary precision, while decimal and exponent forms become float64.
func intervalRat(value any) (*big.Rat, bool) {
	switch v := value.(type) {
	case json.Number:
		s := string(v)
		// Python math.isfinite rejects integers that overflow a double, but
		// comparisons between accepted integers must retain their exact bits.
		f, err := v.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, false
		}
		if !strings.ContainsAny(s, ".eE") {
			n, ok := new(big.Int).SetString(s, 10)
			if !ok {
				return nil, false
			}
			return new(big.Rat).SetInt(n), true
		}
		r := new(big.Rat).SetFloat64(f)
		return r, r != nil
	case int:
		return new(big.Rat).SetInt(big.NewInt(int64(v))), true
	case int64:
		return new(big.Rat).SetInt(big.NewInt(v)), true
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, false
		}
		r := new(big.Rat).SetFloat64(v)
		return r, r != nil
	}
	return nil, false
}

func intervalError(expect Object, primary bool) error {
	if expect == nil {
		return errors.New("Use why (1..500 characters), min and/or max; metric, revises and alternatives only at top level")
	}
	for key := range expect {
		switch key {
		case "why", "min", "max":
		case "metric", "revises", "alternatives":
			if !primary {
				return errors.New("Use why (1..500 characters), min and/or max; metric, revises and alternatives only at top level")
			}
		default:
			return errors.New("Use why (1..500 characters), min and/or max; metric, revises and alternatives only at top level")
		}
	}
	why, ok := expect["why"].(string)
	if !ok || strings.TrimSpace(why) == "" || utf8.RuneCountInString(why) > 500 {
		return errors.New("Use why (1..500 characters), min and/or max; metric, revises and alternatives only at top level")
	}
	minValue, hasMin := expect["min"]
	maxValue, hasMax := expect["max"]
	if !hasMin && !hasMax {
		return errors.New("Provide finite numeric min and/or max, with min <= max")
	}
	var min, max *big.Rat
	if hasMin {
		min, ok = intervalRat(minValue)
		if !ok {
			return errors.New("Provide finite numeric min and/or max, with min <= max")
		}
	}
	if hasMax {
		max, ok = intervalRat(maxValue)
		if !ok {
			return errors.New("Provide finite numeric min and/or max, with min <= max")
		}
	}
	if hasMin && hasMax && min.Cmp(max) > 0 {
		return errors.New("Provide finite numeric min and/or max, with min <= max")
	}
	return nil
}

func intervalChoices(value any) ([]any, bool) {
	switch v := value.(type) {
	case []any:
		return v, true
	case []Object:
		choices := make([]any, len(v))
		for i, choice := range v {
			choices[i] = choice
		}
		return choices, true
	}
	return nil, false
}

func validateExpectation(expect Object, completed map[string]bool) error {
	if err := intervalError(expect, true); err != nil {
		return err
	}
	if raw, ok := expect["alternatives"]; ok {
		choices, ok := intervalChoices(raw)
		if !ok || len(choices) < 1 || len(choices) > 4 {
			return errors.New("Provide 1 to 4 alternative intervals on the same metric")
		}
		for _, rawChoice := range choices {
			choice, ok := rawChoice.(Object)
			if !ok || choice == nil {
				return errors.New("Use why (1..500 characters), min and/or max; metric, revises and alternatives only at top level")
			}
			if err := intervalError(choice, false); err != nil {
				return err
			}
		}
	}
	if raw, ok := expect["metric"]; ok {
		name, ok := raw.(string)
		if !ok || utf8.RuneCountInString(name) > 128 || !intervalMetricPattern.MatchString(name) {
			return errors.New("metric must be a dotted key in the public scoring JSON")
		}
	}
	if raw, ok := expect["revises"]; ok {
		prior, ok := raw.(string)
		if !ok || !intervalPriorPattern.MatchString(prior) || !completed[prior] {
			return errors.New("revises must name a completed practice prediction from hb predictions")
		}
	}
	return nil
}

func unknownPrediction(expect Object, reason string) Object {
	result := Object{"expect": expect, "actual": nil, "outcome": "unknown", "reason": reason}
	if _, ok := expect["alternatives"]; ok {
		result["matches"] = nil
	}
	return result
}

func measuredPrediction(expect Object, actual any) Object {
	value, ok := intervalRat(actual)
	if !ok {
		return unknownPrediction(expect, "no_measurement")
	}
	choices := []Object{expect}
	if raw, exists := expect["alternatives"]; exists {
		if alternatives, ok := intervalChoices(raw); ok {
			for _, rawChoice := range alternatives {
				if choice, ok := rawChoice.(Object); ok && choice != nil {
					choices = append(choices, choice)
				}
			}
		}
	}
	matches := []any{}
	for i, choice := range choices {
		low, high := true, true
		if raw, exists := choice["min"]; exists {
			bound, ok := intervalRat(raw)
			low = ok && bound.Cmp(value) <= 0
		}
		if raw, exists := choice["max"]; exists {
			bound, ok := intervalRat(raw)
			high = ok && value.Cmp(bound) <= 0
		}
		if low && high {
			matches = append(matches, i)
		}
	}
	outcome := "missed"
	if len(matches) > 0 && matches[0] == 0 {
		outcome = "met"
	}
	result := Object{"expect": expect, "actual": actual, "outcome": outcome}
	if len(choices) > 1 {
		result["matches"] = matches
	}
	return result
}
