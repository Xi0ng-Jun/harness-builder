package products

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Fixed is the researcher's fixed solver configuration (fixed.json): the one
// model the run may use and the product settings. Other keys are ignored.
type Fixed struct {
	Model    string
	Settings map[string]json.RawMessage
}

// ParseFixed decodes a fixed settings document.
func ParseFixed(raw []byte) (Fixed, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return Fixed{}, errors.New("fixed settings: expected a JSON object")
	}
	var f Fixed
	if err := json.Unmarshal(doc["model"], &f.Model); err != nil || f.Model == "" {
		return Fixed{}, errors.New("fixed settings: expected a model name")
	}
	rawSettings, ok := doc["settings"]
	if !ok || json.Unmarshal(rawSettings, &f.Settings) != nil || f.Settings == nil {
		return Fixed{}, errors.New("fixed settings: expected a settings object")
	}
	return f, nil
}

// checkKeys rejects settings the product does not accept (Python: settings.keys() - {...}).
func (f Fixed) checkKeys(product string, allowed ...string) error {
	for key := range f.Settings {
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("unsupported %s solver setting", product)
		}
	}
	return nil
}

func isNull(raw json.RawMessage) bool {
	return len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null"
}

// effort is the reasoning_effort setting, "" when absent or null.
func (f Fixed) effort(product string, allowed ...string) (string, error) {
	raw, ok := f.Settings["reasoning_effort"]
	if !ok || isNull(raw) {
		return "", nil
	}
	var value string
	if json.Unmarshal(raw, &value) != nil || !slices.Contains(allowed, value) {
		return "", fmt.Errorf("unsupported %s reasoning effort", product)
	}
	return value, nil
}

// maxOutputTokens is max_output_tokens as Python str(cap) would render it,
// accepted only when that text is ASCII decimal digits with a positive value.
func (f Fixed) maxOutputTokens() (string, error) {
	raw, ok := f.Settings["max_output_tokens"]
	if !ok || isNull(raw) {
		return "", nil
	}
	text := string(bytes.TrimSpace(raw))
	if strings.HasPrefix(text, `"`) {
		if json.Unmarshal(raw, &text) != nil {
			text = ""
		}
	}
	if !positiveDecimal(text) {
		return "", errors.New("expected a positive max_output_tokens")
	}
	return text, nil
}

func positiveDecimal(s string) bool {
	if s == "" {
		return false
	}
	nonzero := false
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
		nonzero = nonzero || c != '0'
	}
	return nonzero
}
