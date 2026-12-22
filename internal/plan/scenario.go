package plan

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"harness-builder/internal/identity"
	"harness-builder/internal/project"
	"harness-builder/internal/qualification"
	"harness-builder/internal/scenario"
	"harness-builder/internal/site"
)

// ScenarioScope is the execution scope bound into an explicit scenario
// approval. A narrower scope never authorizes a wider one.
type ScenarioScope struct {
	Target    string   // baseline, develop, deliver or exam
	Tasks     []string // baseline practice tasks (nil: all of them)
	Repeats   int      // baseline repeats per task (>= 1)
	Materials []string // extra material folders given on this command
}

// ScenarioExperimentID names the single experiment kept in an explicit
// --state directory. It never collides with numbered optimize experiments.
const ScenarioExperimentID = "scenario"

// An explicit scenario has no wall-clock window of its own (as in the original
// engine); development is bounded by dev_seconds and dev_budget instead.
const scenarioSeconds = 100 * 365 * 24 * 3600

// PendingMaterials holds add-material registrations made before approval.
const PendingMaterials = "pending-materials"

func jsonValue(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return identity.Decode(raw)
}

func pathHash(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return identity.Tree(path)
	}
	return identity.File(path)
}

func inside(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

func noLinks(root string) error {
	return filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.Type()&os.ModeSymlink != 0 {
			return errors.New("Native scenario snapshots require regular files and directories")
		}
		return nil
	})
}

func number(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case int64:
		return float64(x), true
	case float64:
		return x, true
	case int:
		return float64(x), true
	}
	return 0, false
}

// scenarioSamples validates evaluation.toml [checks] like native_plan._samples.
func scenarioSamples(sc *scenario.Scenario, raw Object) (Object, error) {
	for key := range raw {
		if !slices.Contains([]string{"rule", "checks", "baseline_sha256", "solver_product"}, key) {
			return nil, fmt.Errorf("evaluation.toml: unknown key %s", key)
		}
	}
	if _, ok := raw["rule"].(string); !ok {
		return nil, errors.New("evaluation.toml: missing rule")
	}
	if _, ok := raw["baseline_sha256"]; ok {
		return nil, errors.New("evaluation.toml: baseline_sha256 import is not supported for explicit scenarios in this build")
	}
	checks, ok := raw["checks"].(map[string]any)
	if !ok || len(checks) == 0 {
		return nil, errors.New("evaluation.toml: provide at least one known scored submission")
	}
	samples := Object{}
	for tid, value := range checks {
		row, ok := value.(map[string]any)
		if _, known := sc.Tasks[tid]; !known || !ok {
			return nil, fmt.Errorf("unknown qualification task %s", tid)
		}
		sample := Object{}
		for key, v := range row {
			switch key {
			case "reference", "wrong":
				name, ok := v.(string)
				if !ok {
					return nil, fmt.Errorf("checks.%s.%s must be a string", tid, key)
				}
				folder, err := filepath.Abs(filepath.Join(sc.Root, name))
				if err != nil {
					return nil, err
				}
				info, err := os.Stat(folder)
				if !inside(filepath.Join(sc.Root, "private"), folder) || err != nil || !info.IsDir() {
					return nil, fmt.Errorf("%s: place %s in a private/ subdirectory", tid, key)
				}
				if sample[key], err = identity.Tree(folder); err != nil {
					return nil, err
				}
			case "score", "empty_score", "wrong_score":
				n, ok := number(v)
				if !ok {
					return nil, fmt.Errorf("checks.%s.%s must be a number", tid, key)
				}
				sample[key] = n
			default:
				return nil, fmt.Errorf("checks.%s: unknown key %s", tid, key)
			}
		}
		if sample["reference"] == nil || sample["score"] == nil {
			return nil, fmt.Errorf("checks.%s: reference and score are required", tid)
		}
		if sample["wrong_score"] != nil && sample["wrong"] == nil {
			return nil, fmt.Errorf("%s: missing wrong sample", tid)
		}
		samples[tid] = sample
	}
	return samples, nil
}

// ScenarioQualification is the private validation folder next to a scenario.
func ScenarioQualification(root string) string {
	return filepath.Join(filepath.Dir(root), "."+filepath.Base(root)+"-qualification")
}

func scenarioMaterials(sc *scenario.Scenario, state string, extra []string) ([]any, []any, []string, error) {
	keep := []string{sc.Root, ScenarioQualification(sc.Root), state}
	var folders []string
	if len(extra) == 0 {
		if entries, err := filepath.Glob(filepath.Join(state, "frozen/materials/*/*")); err == nil && len(entries) > 0 {
			sort.Strings(entries)
			folders = entries
		}
	}
	if folders == nil {
		pending, _ := filepath.Glob(filepath.Join(state, PendingMaterials, "*/*"))
		sort.Strings(pending)
		folders = append(pending, extra...)
		for _, path := range extra {
			abs, err := filepath.Abs(path)
			if err != nil {
				return nil, nil, nil, err
			}
			for _, other := range keep {
				if inside(other, abs) || inside(abs, other) {
					return nil, nil, nil, fmt.Errorf("%s: materials must stay apart from the scenario, its validation and the state", path)
				}
			}
		}
	}
	hashes, files, resolved := []any{}, []any{}, []string{}
	for _, path := range folders {
		abs, err := filepath.Abs(path)
		if err != nil {
			return nil, nil, nil, err
		}
		info, err := os.Lstat(abs)
		if err != nil || !info.IsDir() {
			return nil, nil, nil, fmt.Errorf("%s: materials must be directories without symbolic links", path)
		}
		if err = noLinks(abs); err != nil {
			return nil, nil, nil, fmt.Errorf("%s: materials must be directories without symbolic links", path)
		}
		hash, err := identity.Tree(abs)
		if err != nil {
			return nil, nil, nil, err
		}
		hashes = append(hashes, hash)
		files = append(files, Object{"name": filepath.Base(abs), "hash": hash})
		resolved = append(resolved, abs)
	}
	return hashes, files, resolved, nil
}

func generatedScenario(root string) bool {
	raw, err := os.ReadFile(filepath.Join(root, "site.json"))
	return err == nil && strings.Contains(string(raw), "hb-host setup")
}

func readEvaluation(path string) (Object, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var data Object
	if err = toml.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("evaluation.toml: %w", err)
	}
	return data, nil
}

var _ = project.Object{}
var _ = qualification.Session{}
var _ = site.Site{}
