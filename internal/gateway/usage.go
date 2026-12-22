package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"slices"
	"sort"
	"strings"
)

// Rule binds one fixed request parameter path and expected JSON value to a credential.
type Rule struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	Value any    `json:"value"`
}

type ruleState struct {
	Rule
	Missing    int64
	Mismatched int64
}

func normalizeRuleValue(v any) any {
	switch x := v.(type) {
	case int:
		return json.Number(fmt.Sprintf("%d", x))
	case int64:
		return json.Number(fmt.Sprintf("%d", x))
	case *big.Int:
		if x != nil {
			return json.Number(x.String())
		}
		return nil
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = normalizeRuleValue(item)
		}
		return out
	case object:
		out := make(object, len(x))
		for k, item := range x {
			out[k] = normalizeRuleValue(item)
		}
		return out
	default:
		return v
	}
}

func normalizeRules(model string, given []Rule) []ruleState {
	out := make([]ruleState, 0, len(given)+1)
	hasModel := false
	for _, r := range given {
		if r.Path == "" {
			continue
		}
		if r.Path == "model" {
			hasModel = true
		}
		name := r.Name
		if name == "" {
			name = r.Path
		}
		out = append(out, ruleState{
			Rule: Rule{Name: name, Path: r.Path, Value: normalizeRuleValue(r.Value)},
		})
	}
	if !hasModel && model != "" {
		out = append(out, ruleState{
			Rule: Rule{Name: "model", Path: "model", Value: model},
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path == "model" && out[j].Path != "model" {
			return true
		}
		if out[j].Path == "model" && out[i].Path != "model" {
			return false
		}
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func lookupDotted(req object, dotted string) (any, bool) {
	if req == nil || dotted == "" {
		return nil, false
	}
	parts := strings.Split(dotted, ".")
	var cur any = req
	for _, key := range parts {
		obj, ok := cur.(object)
		if !ok {
			return nil, false
		}
		val, exists := obj[key]
		if !exists {
			return nil, false
		}
		cur = val
	}
	return cur, true
}

func jsonKind(v any) string {
	switch x := v.(type) {
	case nil:
		return "none"
	case bool:
		return "bool"
	case string:
		return "str"
	case []any:
		return "list"
	case object:
		return "dict"
	case int, int64, *big.Int:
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

func jsonInt(v any) (*big.Int, bool) {
	switch x := v.(type) {
	case *big.Int:
		if x == nil {
			return nil, false
		}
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

func jsonFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsInf(x, 0) && !math.IsNaN(x)
	case json.Number:
		f, err := x.Float64()
		return f, err == nil && !math.IsInf(f, 0) && !math.IsNaN(f)
	}
	return 0, false
}

// strictJSONEqual compares decoded JSON values while keeping int, float, bool,
// string, and null strictly distinct at every level.
func strictJSONEqual(a, b any) bool {
	ka, kb := jsonKind(a), jsonKind(b)
	if ka != kb {
		return false
	}
	switch ka {
	case "none":
		return true
	case "bool":
		return a.(bool) == b.(bool)
	case "str":
		return a.(string) == b.(string)
	case "int":
		ia, okA := jsonInt(a)
		ib, okB := jsonInt(b)
		return okA && okB && ia.Cmp(ib) == 0
	case "float":
		fa, okA := jsonFloat(a)
		fb, okB := jsonFloat(b)
		return okA && okB && fa == fb
	case "list":
		la, lb := a.([]any), b.([]any)
		if len(la) != len(lb) {
			return false
		}
		for i := range la {
			if !strictJSONEqual(la[i], lb[i]) {
				return false
			}
		}
		return true
	case "dict":
		da, db := a.(object), b.(object)
		if len(da) != len(db) {
			return false
		}
		for k, va := range da {
			vb, ok := db[k]
			if !ok || !strictJSONEqual(va, vb) {
				return false
			}
		}
		return true
	}
	return false
}

func splitPathSegments(p string) []string {
	return strings.FieldsFunc(p, func(r rune) bool { return r == '/' })
}

// isAuxiliary identifies known non-generation endpoints by exact HTTP method
// and canonical path relative to the configured upstream URL prefix.
func isAuxiliary(up Endpoint, method, rawURI string) bool {
	rawPath, _, _ := strings.Cut(rawURI, "?")
	if !strings.HasPrefix(rawPath, "/") || strings.HasSuffix(rawPath, "/") || strings.Contains(rawPath, "//") {
		return false
	}
	lower := strings.ToLower(rawPath)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%00") || strings.ContainsRune(rawPath, '\\') {
		return false
	}
	for _, seg := range strings.Split(rawPath[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	u, err := url.Parse(up.URL)
	if err != nil {
		return false
	}
	baseSegs := splitPathSegments(strings.TrimRight(u.EscapedPath(), "/"))
	reqSegs := splitPathSegments(rawPath)
	joined := append(slices.Clone(baseSegs), reqSegs...)
	for i := min(len(baseSegs), len(reqSegs)); i > 0; i-- {
		if slices.Equal(baseSegs[len(baseSegs)-i:], reqSegs[:i]) {
			joined = append(slices.Clone(baseSegs), reqSegs[i:]...)
			break
		}
	}
	prefixSegs := baseSegs
	if len(prefixSegs) > 0 && prefixSegs[len(prefixSegs)-1] == "v1" {
		prefixSegs = prefixSegs[:len(prefixSegs)-1]
	}
	if len(joined) < len(prefixSegs) || !slices.Equal(joined[:len(prefixSegs)], prefixSegs) {
		return false
	}
	rel := joined[len(prefixSegs):]
	if len(rel) > 0 && rel[0] == "v1" {
		rel = rel[1:]
	}
	switch method {
	case "GET":
		return slices.Equal(rel, []string{"models"}) || (len(rel) == 2 && rel[0] == "models" && rel[1] != "")
	case "POST":
		return slices.Equal(rel, []string{"messages", "count_tokens"}) || slices.Equal(rel, []string{"responses", "input_tokens"})
	}
	return false
}

type object = map[string]any
type Caps map[string]int64

var tokenFields = []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens"}
var counters = append([]string{"requests", "successful_responses", "upstream_errors"}, tokenFields...)

func parse(data []byte) object {
	var obj object
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if d.Decode(&obj) != nil || len(bytes.TrimSpace(data[d.InputOffset():])) != 0 {
		return nil
	}
	return obj
}

func number(value any) int64 {
	n, ok := value.(json.Number)
	if !ok {
		return 0
	}
	v, err := n.Int64()
	if err != nil || v < 0 {
		return 0
	}
	return v
}

type meter struct {
	partial []byte
	counts  Caps
	model   string
}

func (m *meter) feed(p []byte) {
	for len(p) > 0 {
		line, rest, done := bytes.Cut(p, []byte{'\n'})
		m.partial = append(m.partial, line...)
		if !done {
			return
		}
		if data, ok := bytes.CutPrefix(bytes.TrimSpace(m.partial), []byte("data:")); ok {
			m.read(data)
		}
		m.partial = m.partial[:0]
		p = rest
	}
}

func (m *meter) read(data []byte) {
	v := parse(data)
	kind, _ := v["type"].(string)
	responses := v["object"] == "response"
	if msg, ok := v["message"].(object); ok && kind == "message_start" {
		v = msg
	} else if response, ok := v["response"].(object); ok && strings.HasPrefix(kind, "response.") {
		v = response
		responses = true
	}
	if model, ok := v["model"].(string); ok {
		m.model = model
	}
	u, ok := v["usage"].(object)
	if !ok {
		return
	}
	if m.counts == nil {
		m.counts = Caps{}
	}
	_, prompt := u["prompt_tokens"]
	_, completion := u["completion_tokens"]
	_, input := u["input_tokens_details"]
	_, output := u["output_tokens_details"]
	in, out, read, write := number(u["input_tokens"]), number(u["output_tokens"]), number(u["cache_read_input_tokens"]), number(u["cache_creation_input_tokens"])
	if prompt || completion || responses || input || output {
		field := "input_tokens_details"
		if prompt || completion {
			field = "prompt_tokens_details"
			in = number(u["prompt_tokens"])
			out = number(u["completion_tokens"])
		}
		details, _ := u[field].(object)
		read, write = number(details["cached_tokens"]), 0
		in = max(0, in-read)
	}
	// Providers report cumulative usage, often across several SSE messages.
	for i, n := range []int64{in, out, read, write} {
		k := tokenFields[i]
		m.counts[k] = max(m.counts[k], n)
	}
}

// Match the historical json.dumps length (ASCII escapes and separator spaces).
func paramLength(v any) int {
	switch x := v.(type) {
	case string:
		size := 2
		for _, r := range x {
			switch {
			case strings.ContainsRune("\"\\\b\f\n\r\t", r):
				size += 2
			case r > 0xffff:
				size += 12
			case r < 32 || r > 126:
				size += 6
			default:
				size++
			}
		}
		return size
	case []any:
		size := 2 + 2*max(len(x)-1, 0)
		for _, element := range x {
			size += paramLength(element)
		}
		return size
	case object:
		size := 2 + 2*max(len(x)-1, 0)
		for k, element := range x {
			size += paramLength(k) + 2 + paramLength(element)
		}
		return size
	default:
		raw, _ := json.Marshal(v)
		return len(raw)
	}
}

func parameters(req object, beta string) object {
	if req == nil {
		return nil
	}
	out := object{}
	for k, v := range req {
		switch k {
		case "messages", "system", "tools", "input", "instructions", "previous_response_id", "conversation", "prompt_cache_key", "client_metadata":
			continue
		}
		if n := paramLength(v); n > 400 {
			v = object{"omitted_chars": n}
		}
		out[k] = v
	}
	if beta != "" {
		r := []rune(beta)
		out["anthropic-beta (header)"] = string(r[:min(len(r), 400)])
	}
	return out
}

type usage struct {
	counts, refused, groups Caps
	models                  []string
	wait, seconds           float64
}

func newUsage() usage {
	return usage{counts: Caps{}, refused: Caps{}, groups: Caps{}, models: []string{}}
}

func (u *usage) group(params object, n int64) {
	if params == nil || n == 0 {
		return
	}
	raw, _ := json.Marshal(params)
	key := string(raw)
	if _, ok := u.groups[key]; !ok && len(u.groups) >= 32 {
		key = "other"
	}
	u.groups[key] += n
}

func (u *usage) add(other *usage, params object) {
	for k, n := range other.counts {
		u.counts[k] += n
	}
	for k, n := range other.refused {
		u.refused[k] += n
	}
	for _, name := range other.models {
		if !slices.Contains(u.models, name) {
			u.models = append(u.models, name)
		}
	}
	u.seconds += other.seconds
	u.wait += other.wait
	u.group(params, other.counts["requests"])
}

func (u *usage) value(k string) int64 {
	if k != "total_tokens" {
		return u.counts[k]
	}
	var n int64
	for _, field := range tokenFields {
		n += u.counts[field]
	}
	return n
}

func (u *usage) exceeded(caps Caps) []string {
	over := []string{}
	for k, cap := range caps {
		if n := u.value(k); n >= cap {
			over = append(over, fmt.Sprintf("%s %d >= %d", k, n, cap))
		}
	}
	sort.Strings(over)
	return over
}

func (u *usage) report(full bool) object {
	names := slices.Clone(u.models)
	sort.Strings(names)
	out := object{"total_tokens": u.value("total_tokens"), "response_models": names, "wait_seconds": math.RoundToEven(u.wait*1000) / 1000, "seconds": math.RoundToEven(u.seconds*1000) / 1000}
	for _, k := range counters {
		out[k] = u.counts[k]
	}
	if full {
		refused := Caps{}
		for k, n := range u.refused {
			refused[k] = n
		}
		out["refused"] = refused
		keys := []string{}
		for k := range u.groups {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			a, b := keys[i], keys[j]
			if u.groups[a] != u.groups[b] {
				return u.groups[a] > u.groups[b]
			}
			return a < b
		})
		groups := []object{}
		for _, k := range keys {
			var params any
			if k != "other" {
				params = json.RawMessage(k)
			}
			groups = append(groups, object{"params": params, "requests": u.groups[k]})
		}
		out["request_params"] = groups
	}
	return out
}
