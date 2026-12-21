package worker

import (
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"

	"harness-builder/internal/identity"
)

// Weighted string matching is an explicit, versioned rule. Never infer a
// metric from label contents, scorer filenames, or observed validation scores.
type Weights map[string]int64

func ParseWeights(raw []byte) (Weights, error) {
	invalid := errors.New("expected weighted-strings-v1 and positive integer weights totaling at most 1000000000")
	value, err := identity.Decode(raw)
	if err != nil {
		return nil, invalid
	}
	rule, _ := value.(map[string]any)
	fields, _ := rule["weights"].(map[string]any)
	if len(rule) != 2 || rule["type"] != "weighted-strings-v1" || len(fields) == 0 {
		return nil, invalid
	}
	weights := Weights{}
	var sum int64
	for key, v := range fields {
		n, ok := v.(json.Number)
		if !ok || strings.TrimSpace(key) == "" {
			return nil, invalid
		}
		weight, err := n.Int64()
		if err != nil || weight <= 0 || weight > 1000000000-sum {
			return nil, invalid
		}
		weights[key] = weight
		sum += weight
	}
	return weights, nil
}

func (weights Weights) Score(label, submission []byte) (json.Number, error) {
	value, err := identity.Decode(label)
	truth, _ := value.(map[string]any)
	invalid := errors.New("label must contain exactly the declared string fields")
	if err != nil || len(truth) != len(weights) || len(weights) == 0 {
		return "", invalid
	}
	for key := range weights {
		if _, ok := truth[key].(string); !ok {
			return "", invalid
		}
	}
	value, err = identity.Decode(submission)
	answer, _ := value.(map[string]any)
	if err != nil || len(answer) != len(weights) {
		return "0", nil
	}
	var total, matched int64
	for key, weight := range weights {
		got, exists := answer[key]
		if !exists {
			return "0", nil
		}
		if got == truth[key] {
			matched += weight
		}
		total += weight
	}
	return json.Number(strconv.FormatFloat(float64(matched)/float64(total), 'g', -1, 64)), nil
}

func weightedScore(rulePath, labelPath, output string) (json.Number, error) {
	raw, err := os.ReadFile(rulePath)
	if err != nil {
		return "", err
	}
	weights, err := ParseWeights(raw)
	if err != nil {
		return "", err
	}
	label, err := os.ReadFile(labelPath)
	if err != nil {
		return "", err
	}
	submission, err := os.ReadFile(output)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	return weights.Score(label, submission)
}
