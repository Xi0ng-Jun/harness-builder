package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
)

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
