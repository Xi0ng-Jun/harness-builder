package legacy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"harness-builder/internal/legacystate"
	"harness-builder/internal/scenario"
)

// Limits displays scenario limits or applies KEY=JSON updates to scenario.json
// and records limits_changed in the ledger.
func Limits(s *legacystate.State, changes []string) (Object, error) {
	sc := s.Scenario
	if sc == nil {
		return nil, errors.New("scenario is required")
	}
	if len(changes) == 0 {
		return Object{"limits": sc.Limits}, nil
	}
	if _, err := os.Lstat(filepath.Join(s.Root, "frozen")); err == nil {
		return nil, errors.New("Plan frozen; edit the source development limits and approve a new plan")
	}
	if prev, err := s.Last("exam_started"); err != nil {
		return nil, err
	} else if prev != nil {
		return nil, errors.New("an exam has been started in this state directory")
	}
	cfgPath := filepath.Join(sc.Root, scenario.ConfigName)
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, err
	}
	var cfg map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&cfg); err != nil {
		return nil, err
	}
	updated, ok := cfg["limits"].(map[string]any)
	if !ok {
		return nil, errors.New("scenario.json missing limits object")
	}
	patch := Object{}
	for _, item := range changes {
		key, valStr, found := strings.Cut(item, "=")
		if !found || key == "" {
			return nil, fmt.Errorf("expected KEY=JSON, got %q", item)
		}
		var val any
		vd := json.NewDecoder(strings.NewReader(valStr))
		vd.UseNumber()
		if err := vd.Decode(&val); err != nil {
			return nil, fmt.Errorf("invalid JSON value for %s: %w", key, err)
		}
		updated[key] = val
		patch[key] = val
	}
	norm, err := scenario.CheckLimits(updated)
	if err != nil {
		return nil, err
	}
	cfg["limits"] = norm
	encoded, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(sc.Root, ".scenario-*.json")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(append(encoded, '\n')); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return nil, err
	}
	if err := os.Rename(tmpName, cfgPath); err != nil {
		os.Remove(tmpName)
		return nil, err
	}
	newSC, err := scenario.Load(sc.Root)
	if err != nil {
		return nil, err
	}
	newHash, err := newSC.Hash()
	if err != nil {
		return nil, err
	}
	s.Scenario = newSC
	rec := Object{"changes": patch, "limits": norm, "scenario_hash": newHash}
	if err := s.Append("limits_changed", rec); err != nil {
		return nil, err
	}
	return rec, nil
}
