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
// CheckWaitShare validates gateway_wait_share_max against the credential's
// wall-clock wait union (wait_wall_seconds). It never falls back to the
// cumulative wait_seconds field on receipts without union evidence.
func CheckWaitShare(meta, usage map[string]any, share any) (string, error) {
	if share == nil {
		return "", nil
	}
	limit, ok := pyNumber(share)
	if !ok || limit > 1 {
		return "", errors.New("invalid gateway_wait_share_max")
	}
	// New native records carry collection_status. Their timed_out evidence must
	// be present and boolean; legacy records without that marker keep the old
	// rule that a missing timed_out is not a timeout.
	if _, newRecord := meta["collection_status"]; newRecord {
		timedOut, ok := meta["timed_out"].(bool)
		if !ok {
			return "missing or malformed gateway timing evidence", nil
		}
		if !timedOut {
			return "", nil
		}
	} else if meta["timed_out"] != true {
		return "", nil
	}
	elapsed, okElapsed := pyNumber(meta["elapsed_seconds"])
	wait, okWait := pyNumber(usage["wait_wall_seconds"])
	if !okElapsed || elapsed <= 0 || !okWait {
		return "missing or malformed gateway timing evidence", nil
	}
	if wait > elapsed*limit {
		return "model wait exceeded configured share of solver time", nil
	}
	return "", nil
}

func validateShare(share any) error {
	if share == nil {
		return nil
	}
	limit, ok := pyNumber(share)
	if !ok || limit > 1 {
		return errors.New("invalid gateway_wait_share_max")
	}
	return nil
}

func isOmittedChars(v any) bool {
	obj, ok := v.(map[string]any)
	if !ok || len(obj) != 1 {
		return false
	}
	n, ok := pyInt(obj["omitted_chars"])
	return ok && n.Sign() >= 0
}

func checkLegacyPath(usage map[string]any, expectedTotal *big.Int, path string, target any) (string, error) {
	raw, present := usage["request_params"]
	if !present {
		return "insufficient parameter evidence for " + path, nil
	}
	groups, ok := raw.([]any)
	if !ok {
		return "", errors.New("malformed request_params")
	}
	count := new(big.Int)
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
		if group["params"] == nil {
			return "insufficient parameter evidence: request_params summarized", nil
		}
		value := group["params"]
		for _, key := range strings.Split(path, ".") {
			if isOmittedChars(value) {
				return "insufficient parameter evidence: request_params truncated", nil
			}
			obj, _ := value.(map[string]any)
			value = obj[key]
		}
		if isOmittedChars(value) {
			return "insufficient parameter evidence: request_params truncated", nil
		}
		if !pyEqual(value, target, true) {
			return "gateway did not observe the configured " + path, nil
		}
	}
	if count.Cmp(expectedTotal) != 0 {
		return "incomplete request accounting", nil
	}
	return "", nil
}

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
	if err := validateShare(share); err != nil {
		return "", err
	}
	_, hasInf := usage["inference"]
	_, hasPC := usage["param_checks"]
	if hasInf || hasPC {
		return issueWithAdmissionEvidence(meta, usage, rules, share)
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
	if reason, err := CheckWaitShare(meta, usage, share); err != nil || reason != "" {
		return reason, err
	}
	if rawInFlight, present := usage["in_flight_at_close"]; present && rawInFlight != nil {
		inFlight, ok := pyInt(rawInFlight)
		if !ok || inFlight.Sign() < 0 || inFlight.Sign() > 0 {
			return "incomplete request accounting", nil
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
		if group["params"] == nil {
			return "insufficient parameter evidence: request_params summarized", nil
		}
		for _, path := range paths {
			value := group["params"]
			for _, key := range strings.Split(path, ".") {
				if isOmittedChars(value) {
					return "insufficient parameter evidence: request_params truncated", nil
				}
				obj, _ := value.(map[string]any)
				value = obj[key]
			}
			if isOmittedChars(value) {
				return "insufficient parameter evidence: request_params truncated", nil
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

type admissionEvidence struct {
	admitted, settled, inFlight, succ, upErr, aux, checked *big.Int
	topRequests, topInFlight, topSucc, topUpErr            *big.Int
	ruleMap                                                map[string]map[string]any
}

// parseAdmissionEvidence validates the complete new receipt format. Any
// missing or contradictory counter rejects the whole receipt; only callers
// that saw neither inference nor param_checks may use the legacy branch.
func parseAdmissionEvidence(usage map[string]any) (*admissionEvidence, bool) {
	infObj, ok1 := usage["inference"].(map[string]any)
	pcObj, ok2 := usage["param_checks"].(map[string]any)
	if !ok1 || !ok2 {
		return nil, false
	}
	nonNeg := func(obj map[string]any, key string) (*big.Int, bool) {
		n, valid := pyInt(obj[key])
		return n, valid && n.Sign() >= 0
	}
	ev := &admissionEvidence{}
	var ok bool
	if ev.topRequests, ok = nonNeg(usage, "requests"); !ok {
		return nil, false
	}
	if ev.topInFlight, ok = nonNeg(usage, "in_flight_at_close"); !ok {
		return nil, false
	}
	if ev.topSucc, ok = nonNeg(usage, "successful_responses"); !ok {
		return nil, false
	}
	if ev.topUpErr, ok = nonNeg(usage, "upstream_errors"); !ok {
		return nil, false
	}
	if ev.admitted, ok = nonNeg(infObj, "admitted"); !ok {
		return nil, false
	}
	if ev.settled, ok = nonNeg(infObj, "settled"); !ok {
		return nil, false
	}
	if ev.inFlight, ok = nonNeg(infObj, "in_flight_at_close"); !ok {
		return nil, false
	}
	if ev.succ, ok = nonNeg(infObj, "successful_responses"); !ok {
		return nil, false
	}
	if ev.upErr, ok = nonNeg(infObj, "upstream_errors"); !ok {
		return nil, false
	}
	if ev.aux, ok = nonNeg(infObj, "auxiliary_requests"); !ok {
		return nil, false
	}
	if ev.checked, ok = nonNeg(pcObj, "checked"); !ok {
		return nil, false
	}
	// inference.admitted = settled + in-flight = param_checks.checked.
	sum := new(big.Int).Add(ev.settled, ev.inFlight)
	if ev.admitted.Cmp(sum) != 0 || ev.checked.Cmp(ev.admitted) != 0 {
		return nil, false
	}
	// top requests + top in-flight = inference admitted + auxiliary admitted.
	total := new(big.Int).Add(ev.topRequests, ev.topInFlight)
	parts := new(big.Int).Add(ev.admitted, ev.aux)
	if total.Cmp(parts) != 0 {
		return nil, false
	}
	// Inference components cannot exceed their top-level totals.
	if ev.settled.Cmp(ev.topRequests) > 0 || ev.inFlight.Cmp(ev.topInFlight) > 0 {
		return nil, false
	}
	if ev.succ.Cmp(ev.topSucc) > 0 || ev.upErr.Cmp(ev.topUpErr) > 0 {
		return nil, false
	}
	// Successes and upstream errors are subsets of settled requests for both
	// inference and auxiliary traffic.
	if new(big.Int).Add(ev.succ, ev.upErr).Cmp(ev.settled) > 0 {
		return nil, false
	}
	if new(big.Int).Add(ev.topSucc, ev.topUpErr).Cmp(ev.topRequests) > 0 {
		return nil, false
	}
	auxSettled := new(big.Int).Sub(ev.topRequests, ev.settled)
	auxOutcomes := new(big.Int).Add(new(big.Int).Sub(ev.topSucc, ev.succ), new(big.Int).Sub(ev.topUpErr, ev.upErr))
	if auxOutcomes.Cmp(auxSettled) > 0 {
		return nil, false
	}
	rawRules, isList := pcObj["rules"].([]any)
	if !isList {
		return nil, false
	}
	ev.ruleMap = make(map[string]map[string]any, len(rawRules))
	for _, item := range rawRules {
		row, isObj := item.(map[string]any)
		if !isObj {
			return nil, false
		}
		path, isStr := row["path"].(string)
		if !isStr || path == "" {
			return nil, false
		}
		if _, dup := ev.ruleMap[path]; dup {
			return nil, false
		}
		if _, hasExpected := row["expected"]; !hasExpected {
			return nil, false
		}
		missing, okM := pyInt(row["missing"])
		mismatched, okX := pyInt(row["mismatched"])
		if !okM || missing.Sign() < 0 || !okX || mismatched.Sign() < 0 {
			return nil, false
		}
		if new(big.Int).Add(missing, mismatched).Cmp(ev.checked) > 0 {
			return nil, false
		}
		ev.ruleMap[path] = row
	}
	return ev, true
}

func issueWithAdmissionEvidence(meta, usage map[string]any, rules map[string]Setting, share any) (string, error) {
	ev, ok := parseAdmissionEvidence(usage)
	if !ok {
		return "incomplete request accounting", nil
	}
	if ev.admitted.Sign() == 0 {
		return "no model requests recorded", nil
	}
	paths, expected, err := expectedParams(meta, rules)
	if err != nil {
		return "", err
	}
	for _, path := range paths {
		row, exists := ev.ruleMap[path]
		if !exists {
			return "insufficient parameter evidence for " + path, nil
		}
		if !pyEqual(row["expected"], expected[path], true) {
			return "insufficient parameter evidence for " + path, nil
		}
		missing, _ := pyInt(row["missing"])
		mismatched, _ := pyInt(row["mismatched"])
		if missing.Sign() > 0 || mismatched.Sign() > 0 {
			return "gateway did not observe the configured " + path, nil
		}
	}
	if ev.succ.Sign() == 0 && ev.upErr.Sign() > 0 {
		return "upstream errors and no successful model response", nil
	}
	if ev.settled.Sign() == 0 {
		return "incomplete request accounting: no settled model response", nil
	}
	return CheckWaitShare(meta, usage, share)
}

// OrdinaryIssue judges non-product native solver runs that check only the
// configured model (plus wait-share when timed out and configured).
func OrdinaryIssue(meta, usage map[string]any, share any) (string, error) {
	if err := validateShare(share); err != nil {
		return "", err
	}
	model, _ := meta["model"].(string)
	if model == "" {
		return "No successful response or inconsistent model accounting", nil
	}
	_, hasInf := usage["inference"]
	_, hasPC := usage["param_checks"]
	if hasInf || hasPC {
		ev, ok := parseAdmissionEvidence(usage)
		if !ok || ev.admitted.Sign() <= 0 {
			return "No successful response or inconsistent model accounting", nil
		}
		row, exists := ev.ruleMap["model"]
		if !exists {
			return "Insufficient request parameter evidence", nil
		}
		if !pyEqual(row["expected"], model, true) {
			return "No successful response or inconsistent model accounting", nil
		}
		missing, _ := pyInt(row["missing"])
		mismatched, _ := pyInt(row["mismatched"])
		if missing.Sign() > 0 || mismatched.Sign() > 0 {
			return "No successful response or inconsistent model accounting", nil
		}
		if ev.succ.Sign() <= 0 {
			return "No successful response or inconsistent model accounting", nil
		}
		return CheckWaitShare(meta, usage, share)
	}
	requests, okR := pyInt(usage["requests"])
	succ, okS := pyInt(usage["successful_responses"])
	if !okR || requests.Sign() <= 0 || !okS || succ.Sign() <= 0 {
		return "No successful response or inconsistent model accounting", nil
	}
	if rawInFlight, present := usage["in_flight_at_close"]; present && rawInFlight != nil {
		inFlight, ok := pyInt(rawInFlight)
		if !ok || inFlight.Sign() != 0 {
			return "No successful response or inconsistent model accounting", nil
		}
	}
	reason, err := checkLegacyPath(usage, requests, "model", model)
	if err != nil {
		return "", err
	}
	if reason != "" {
		if strings.HasPrefix(reason, "insufficient parameter evidence") {
			return "Insufficient request parameter evidence", nil
		}
		return "No successful response or inconsistent model accounting", nil
	}
	return CheckWaitShare(meta, usage, share)
}

// ExpectedRules returns the deterministic request paths ("model" first, then
// sorted), expected JSON values, and rule names for a solver credential.
func ExpectedRules(model string, settings map[string]any, rules map[string]Setting) ([]string, map[string]any, map[string]string, error) {
	if settings == nil {
		settings = map[string]any{}
	}
	paths, expected, err := expectedParams(map[string]any{"model": model, "settings": settings}, rules)
	if err != nil {
		return nil, nil, nil, err
	}
	names := map[string]string{"model": "model"}
	for key := range settings {
		rule := rules[key]
		names[rule.RequestPath] = key
	}
	return paths, expected, names, nil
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
