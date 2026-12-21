package project

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/big"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	"harness-builder/internal/identity"
)

func (p *Project) pythonScorer() bool { return filepath.Ext(p.Evaluation.Rule) == ".py" }

func (p *Project) scorerOptions() error {
	g := &p.Evaluation
	if !p.pythonScorer() {
		if len(g.Args) != 0 || g.Field != "" {
			return errors.New("Weighted rules accept no scorer arguments or field override.")
		}
		return nil
	}
	if g.Args == nil {
		g.Args = []string{"{label}", "{submission}"}
	}
	invalid := errors.New("ARGUMENTS_REQUIRED: include these placeholder arguments: {label}, {submission}")
	if !slices.Contains(g.Args, "{label}") || !slices.Contains(g.Args, "{submission}") {
		return invalid
	}
	for _, arg := range g.Args {
		if strings.TrimSpace(arg) == "" || strings.Contains(arg, "{") && arg != "{label}" && arg != "{submission}" {
			return invalid
		}
	}
	return nil
}

// Compare JSON object shapes recursively. Arrays are a single shape, and
// equivalent numeric spellings must not count as a different wrong answer.
func sampleShape(value any) any {
	if obj, ok := value.(Object); ok {
		shape := Object{}
		for k, x := range obj {
			shape[k] = sampleShape(x)
		}
		return shape
	}
	return reflect.TypeOf(value)
}

func sampleValue(value any) any {
	switch v := value.(type) {
	case json.Number:
		if !strings.ContainsAny(string(v), ".eE") {
			n, _ := new(big.Rat).SetString(string(v))
			return n
		}
		if f, err := v.Float64(); err == nil {
			return new(big.Rat).SetFloat64(f)
		}
	case Object:
		for key, x := range v {
			v[key] = sampleValue(x)
		}
	case []any:
		for i, x := range v {
			v[i] = sampleValue(x)
		}
	}
	return value
}

func checkWrong(reference, wrong []byte) error {
	invalid := errors.New("WRONG_SAMPLE_REQUIRED: provide a different, valid-format wrong submission for this scorer.")
	reference, wrong = bytes.TrimSpace(reference), bytes.TrimSpace(wrong)
	if len(wrong) == 0 || bytes.Equal(reference, wrong) {
		return invalid
	}
	if !json.Valid(reference) {
		switch string(wrong) {
		case "{}", "[]", "null":
			return invalid
		}
		return nil
	}
	expected, e := identity.Decode(reference)
	actual, err := identity.Decode(wrong)
	if e != nil || err != nil || !reflect.DeepEqual(sampleShape(expected), sampleShape(actual)) || reflect.DeepEqual(sampleValue(expected), sampleValue(actual)) {
		return invalid
	}
	return nil
}
