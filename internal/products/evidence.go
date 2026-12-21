package products

import (
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"slices"
	"strings"
)

// Issue classifies a completed solver attempt from its run metadata, the
// gateway's usage receipt and the product's settings rules, like
// harbor/files/invalid.py issue(): "" means valid, otherwise the reason the
// attempt is invalid. An error means the evidence cannot be judged.
//
// meta and usage are decoded JSON objects; decode them with
// json.Decoder.UseNumber so that integers and floats stay distinct as in
// Python. share is gateway_wait_share_max (nil when not configured).
// Configured request paths are checked with "model" first, then in sorted
// order, so the reported path is deterministic.
func Issue(meta, usage map[string]any, rules map[string]Setting, share any, noModel bool) (string, error) {
	if meta["isolation_passed"] != true {
		return "task environment did not pass isolation checks", nil
	}
	if meta["agent_started"] != true {
		return "solver did not start", nil
	}
	if noModel {
		return "", nil
	}
	requests, ok := pyInt(usage["requests"])
	if !ok || requests.Sign() <= 0 {
		return "no model requests recorded", nil
	}
	if value := usage["successful_responses"]; value != nil {
		n, ok := pyInt(value)
		if !ok || n.Sign() < 0 {
			return "incomplete request accounting", nil
		}
		if n.Sign() == 0 && truthy(usage["upstream_errors"]) {
			return "upstream errors and no successful model response", nil
		}
	}
	if share != nil {
		limit, ok := pyNumber(share)
		if !ok || limit > 1 {
			return "", errors.New("invalid gateway_wait_share_max")
		}
		if meta["timed_out"] == true {
			elapsed, okElapsed := pyNumber(meta["elapsed_seconds"])
			wait, okWait := pyNumber(usage["wait_seconds"])
			if !okElapsed || !okWait {
				return "missing or malformed gateway timing evidence", nil
			}
			if wait > elapsed*limit {
				return "model wait exceeded configured share of solver time", nil
			}
		}
	}
	paths, expected, err := expectedParams(meta, rules)
	if err != nil {
		return "", err
	}
	count := new(big.Int)
	groups := []any{}
	if raw, present := usage["request_params"]; present {
		if groups, ok = raw.([]any); !ok {
			return "", errors.New("malformed request_params")
		}
	}
	for _, item := range groups {
		group, ok := item.(map[string]any)
		if !ok {
			return "", errors.New("malformed request_params")
		}
		n, ok := pyInt(group["requests"])
		if !ok || n.Sign() <= 0 {
			return "incomplete request accounting", nil
		}
		count.Add(count, n)
		for _, path := range paths {
			value := group["params"]
			for _, key := range strings.Split(path, ".") {
				obj, _ := value.(map[string]any)
				value = obj[key]
			}
			if !pyEqual(value, expected[path], true) {
				return "gateway did not observe the configured " + path, nil
			}
		}
	}
	if count.Cmp(requests) != 0 {
		return "incomplete request accounting", nil
	}
	return "", nil
}

func expectedParams(meta map[string]any, rules map[string]Setting) ([]string, map[string]any, error) {
	model, ok := meta["model"]
	if !ok {
		return nil, nil, errors.New("run metadata has no model")
	}
	settings, ok := meta["settings"].(map[string]any)
	if !ok {
		return nil, nil, errors.New("run metadata has no settings object")
	}
	expected := map[string]any{"model": model}
	paths := []string{}
	for key, value := range settings {
		rule, ok := rules[key]
		if !ok {
			return nil, nil, errors.New("run metadata names a setting the product does not have")
		}
		if rule.Type == "positive_integer" {
			n, ok := pyIntConvert(value)
			if !ok {
				return nil, nil, errors.New("run metadata has a malformed integer setting")
			}
			value = n
		}
		if _, seen := expected[rule.RequestPath]; !seen {
			paths = append(paths, rule.RequestPath)
		}
		expected[rule.RequestPath] = value
	}
	slices.Sort(paths)
	if !slices.Contains(paths, "model") {
		paths = append([]string{"model"}, paths...)
	}
	return paths, expected, nil
}

// pyKind is the Python type of a decoded JSON value.
func pyKind(v any) string {
	switch x := v.(type) {
	case nil:
		return "none"
	case bool:
		return "bool"
	case string:
		return "str"
	case []any:
		return "list"
	case map[string]any:
		return "dict"
	case *big.Int, int, int64:
		return "int"
	case float64:
		return "float"
	case json.Number:
		if strings.ContainsAny(string(x), ".eE") {
			return "float"
		}
		return "int"
	}
	return "other"
}

// pyInt is a Python int (not bool, not float).
func pyInt(v any) (*big.Int, bool) {
	if pyKind(v) != "int" {
		return nil, false
	}
	switch x := v.(type) {
	case *big.Int:
		return x, true
	case int:
		return big.NewInt(int64(x)), true
	case int64:
		return big.NewInt(x), true
	case json.Number:
		return new(big.Int).SetString(string(x), 10)
	}
	return nil, false
}

// pyNumber is invalid.py number(): a finite, non-negative int or float.
func pyNumber(v any) (float64, bool) {
	var f float64
	switch pyKind(v) {
	case "int":
		n, ok := pyInt(v)
		if !ok {
			return 0, false
		}
		f, _ = new(big.Float).SetInt(n).Float64()
	case "float":
		switch x := v.(type) {
		case float64:
			f = x
		case json.Number:
			parsed, err := x.Float64()
			if err != nil {
				return 0, false
			}
			f = parsed
		}
	default:
		return 0, false
	}
	return f, !math.IsInf(f, 0) && !math.IsNaN(f) && f >= 0
}

// pyIntConvert is Python int(value) for JSON values.
func pyIntConvert(v any) (*big.Int, bool) {
	switch x := v.(type) {
	case bool:
		if x {
			return big.NewInt(1), true
		}
		return big.NewInt(0), true
	case string:
		s := strings.TrimSpace(x)
		if s == "" || strings.HasPrefix(s, "_") || strings.HasSuffix(s, "_") || strings.Contains(s, "__") {
			return nil, false
		}
		digits := strings.TrimLeft(s, "+-")
		if len(s)-len(digits) > 1 || digits == "" || digits[0] == '_' {
			return nil, false
		}
		return new(big.Int).SetString(strings.ReplaceAll(s, "_", ""), 10)
	}
	switch pyKind(v) {
	case "int":
		return pyInt(v)
	case "float":
		f, ok := pyFloat(v)
		if !ok || math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, false
		}
		n, _ := big.NewFloat(f).Int(nil)
		return n, true
	}
	return nil, false
}

func pyFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	n, ok := pyInt(v)
	if !ok {
		return 0, false
	}
	f, _ := new(big.Float).SetInt(n).Float64()
	return f, true
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	f, ok := pyFloat(v)
	return !ok || f != 0
}

// pyEqual is Python `type(a) is type(b) and a == b` when strict, and plain
// == (where True == 1 == 1.0) inside containers.
func pyEqual(a, b any, strict bool) bool {
	ka, kb := pyKind(a), pyKind(b)
	numeric := func(k string) bool { return k == "bool" || k == "int" || k == "float" }
	if strict && ka != kb {
		return false
	}
	if numeric(ka) && numeric(kb) {
		return numericEqual(a, b)
	}
	if ka != kb {
		return false
	}
	switch x := a.(type) {
	case nil:
		return true
	case string:
		return x == b.(string)
	case []any:
		y := b.([]any)
		if len(x) != len(y) {
			return false
		}
		for i := range x {
			if !pyEqual(x[i], y[i], false) {
				return false
			}
		}
		return true
	case map[string]any:
		y := b.(map[string]any)
		if len(x) != len(y) {
			return false
		}
		for k, v := range x {
			w, ok := y[k]
			if !ok || !pyEqual(v, w, false) {
				return false
			}
		}
		return true
	}
	return false
}

func numericEqual(a, b any) bool {
	toRat := func(v any) (*big.Rat, bool) {
		if x, ok := v.(bool); ok {
			if x {
				return big.NewRat(1, 1), true
			}
			return new(big.Rat), true
		}
		if n, ok := pyInt(v); ok {
			return new(big.Rat).SetInt(n), true
		}
		f, ok := pyFloat(v)
		if !ok || math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, false
		}
		return new(big.Rat).SetFloat64(f), true
	}
	x, okA := toRat(a)
	y, okB := toRat(b)
	return okA && okB && x.Cmp(y) == 0
}
