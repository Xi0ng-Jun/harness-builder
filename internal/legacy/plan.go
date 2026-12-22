package legacy

import (
	"encoding/json"
	"errors"
	"fmt"

	"harness-builder/internal/identity"
	"harness-builder/internal/legacystate"
)

// Plan computes a deterministic preview and plan_id for a legacy scenario.
func Plan(s *legacystate.State) (Object, error) {
	if s.Scenario == nil {
		return nil, errors.New("scenario is required")
	}
	hash, err := s.Scenario.Hash()
	if err != nil {
		return nil, err
	}
	binding := Object{
		"scenario_hash": hash,
		"practice":      s.Scenario.Practice,
		"limits":        s.Scenario.Limits,
	}
	raw, err := json.Marshal(binding)
	if err != nil {
		return nil, err
	}
	decoded, err := identity.Decode(raw)
	if err != nil {
		return nil, err
	}
	id, err := identity.Digest(decoded)
	if err != nil {
		return nil, err
	}
	return Object{
		"scenario": s.Scenario.Root,
		"hash":     hash,
		"practice": s.Scenario.Practice,
		"limits":   s.Scenario.Limits,
		"plan_id":  id,
		"ready":    true,
	}, nil
}

// RequirePlan verifies an optional --accept-plan ID matches the current scenario plan.
func RequirePlan(s *legacystate.State, accepted string) error {
	if accepted == "" {
		return nil
	}
	p, err := Plan(s)
	if err != nil {
		return err
	}
	want, _ := p["plan_id"].(string)
	if accepted != want {
		return fmt.Errorf("PLAN_CHANGED: expected current plan_id %s", want)
	}
	return nil
}
