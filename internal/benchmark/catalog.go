package benchmark

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"harness-builder/internal/identity"
)

// CatalogFile is the task index at the root of a pack's data directory.
const CatalogFile = "catalog.json"

// Split values. Splits are fixed by the catalog and never re-drawn.
const (
	SplitPractice = "practice"
	SplitReserved = "reserved"
)

// Catalog is a validated catalog.json.
type Catalog struct {
	Schema                int                        `json:"schema"`
	DatasetID             string                     `json:"dataset_id"`
	Revision              string                     `json:"revision"`
	RequireDisjointGroups bool                       `json:"require_disjoint_groups,omitempty"`
	Environments          map[string]json.RawMessage `json:"environments"`
	Tasks                 []Task                     `json:"tasks"`
	// GroupOverlap lists groups present in both splits (reported, not fatal
	// unless disjoint groups are required).
	GroupOverlap []string `json:"-"`
}

// Task is one catalog entry. Paths are relative to the data directory.
type Task struct {
	ID          string      `json:"id"`
	Split       string      `json:"split"`
	Group       string      `json:"group"`
	SourceID    string      `json:"source_id,omitempty"`
	Public      TaskPublic  `json:"public"`
	Private     string      `json:"private"`
	Environment string      `json:"environment"`
	Checks      *TaskChecks `json:"checks,omitempty"`
}

// TaskPublic is the solver-visible projection of a task.
type TaskPublic struct {
	Instruction string `json:"instruction"`
	Workspace   string `json:"workspace"`
}

// TaskChecks names final-workspace samples used by conformance. Expected
// maps a sample kind (reference, wrong, nop) to its pre-registered score.
type TaskChecks struct {
	Reference string             `json:"reference,omitempty"`
	Wrong     string             `json:"wrong,omitempty"`
	Expected  map[string]float64 `json:"expected,omitempty"`
}

// CatalogOptions tightens catalog validation.
type CatalogOptions struct {
	RequireDisjointGroups bool
}

// ParseCatalog validates catalog structure without touching task files.
func ParseCatalog(raw []byte) (*Catalog, error) {
	bad := func(format string, a ...any) (*Catalog, error) {
		return nil, fmt.Errorf("CATALOG_INVALID: "+format, a...)
	}
	if _, err := identity.Decode(raw); err != nil {
		return bad("%v", err)
	}
	var c Catalog
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return bad("%v", err)
	}
	if c.Schema != 1 || !identPattern.MatchString(c.DatasetID) || !identPattern.MatchString(c.Revision) {
		return bad("schema must be 1 with identifier dataset_id and revision")
	}
	for id, decl := range c.Environments {
		v, err := identity.Decode(decl)
		if _, isObj := v.(map[string]any); err != nil || !isObj || !identPattern.MatchString(id) {
			return bad("environment %q must be an object with an identifier name", id)
		}
	}
	if len(c.Tasks) == 0 {
		return bad("no tasks")
	}
	ids, sources := map[string]bool{}, map[string]string{}
	for _, t := range c.Tasks {
		if !identPattern.MatchString(t.ID) || ids[t.ID] {
			return bad("invalid or duplicate task id %q", t.ID)
		}
		ids[t.ID] = true
		if t.Split != SplitPractice && t.Split != SplitReserved {
			return bad("task %s: split must be practice or reserved", t.ID)
		}
		if !identPattern.MatchString(t.Group) {
			return bad("task %s: invalid group", t.ID)
		}
		if _, ok := c.Environments[t.Environment]; !ok {
			return bad("task %s: undeclared environment %q", t.ID, t.Environment)
		}
		if t.SourceID != "" {
			if split, seen := sources[t.SourceID]; seen && split != t.Split {
				return bad("source %q reused across splits", t.SourceID)
			}
			sources[t.SourceID] = t.Split
		}
		for _, p := range t.paths() {
			if !localPath(p) {
				return bad("task %s: path %q must be local", t.ID, p)
			}
		}
		if t.Checks != nil {
			for kind := range t.Checks.Expected {
				if kind != "reference" && kind != "wrong" && kind != "nop" {
					return bad("task %s: unknown expected sample %q", t.ID, kind)
				}
			}
		}
	}
	c.GroupOverlap = groupOverlap(c.Tasks)
	used := map[string]bool{}
	for _, t := range c.Tasks {
		used[t.Environment] = true
	}
	for id := range c.Environments {
		if !used[id] {
			return bad("environment %q is declared but no task uses it", id)
		}
	}
	// Private material (tests, references, wrong samples) must never sit
	// inside, or contain, any task's solver-visible files.
	for _, t := range c.Tasks {
		for _, priv := range t.privatePaths() {
			for _, o := range c.Tasks {
				for _, pub := range []string{o.Public.Instruction, o.Public.Workspace} {
					if within(pub, priv) || within(priv, pub) {
						return bad("task %s: private path %q overlaps public path %q of task %s", t.ID, priv, pub, o.ID)
					}
				}
			}
		}
	}
	return &c, nil
}

func (t *Task) privatePaths() []string {
	out := []string{t.Private}
	if t.Checks != nil {
		for _, p := range []string{t.Checks.Reference, t.Checks.Wrong} {
			if p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func (t *Task) paths() []string {
	out := []string{t.Public.Instruction, t.Public.Workspace, t.Private}
	if t.Checks != nil {
		for _, p := range []string{t.Checks.Reference, t.Checks.Wrong} {
			if p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func groupOverlap(tasks []Task) []string {
	bySplit := map[string]map[string]bool{SplitPractice: {}, SplitReserved: {}}
	for _, t := range tasks {
		bySplit[t.Split][t.Group] = true
	}
	var out []string
	for g := range bySplit[SplitPractice] {
		if bySplit[SplitReserved][g] {
			out = append(out, g)
		}
	}
	slices.Sort(out)
	return out
}

// LoadCatalog parses <dataRoot>/catalog.json and checks every referenced
// file exists inside dataRoot with the expected type.
func LoadCatalog(dataRoot string, opts CatalogOptions) (*Catalog, error) {
	raw, err := os.ReadFile(filepath.Join(dataRoot, CatalogFile))
	if err != nil {
		return nil, fmt.Errorf("CATALOG_INVALID: %w", err)
	}
	c, err := ParseCatalog(raw)
	if err != nil {
		return nil, err
	}
	if (opts.RequireDisjointGroups || c.RequireDisjointGroups) && len(c.GroupOverlap) > 0 {
		return nil, fmt.Errorf("CATALOG_GROUP_OVERLAP: groups %v appear in both splits", c.GroupOverlap)
	}
	for _, t := range c.Tasks {
		checks := map[string]bool{t.Public.Instruction: false, t.Public.Workspace: true}
		if t.Checks != nil {
			for _, p := range []string{t.Checks.Reference, t.Checks.Wrong} {
				if p != "" {
					checks[p] = true
				}
			}
		}
		for rel, wantDir := range checks {
			if err := entryInside(dataRoot, rel, &wantDir); err != nil {
				return nil, fmt.Errorf("CATALOG_INVALID: task %s: %w", t.ID, err)
			}
		}
		if err := entryInside(dataRoot, t.Private, nil); err != nil {
			return nil, fmt.Errorf("CATALOG_INVALID: task %s: %w", t.ID, err)
		}
	}
	return c, nil
}

// entryInside requires rel to exist under root without any symlink on the
// way; wantDir selects directory (true), regular file (false) or either.
func entryInside(root, rel string, wantDir *bool) error {
	path := root
	for _, part := range splitPath(rel) {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("missing %s", rel)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s crosses a symlink", rel)
		}
	}
	info, _ := os.Lstat(path)
	switch {
	case wantDir != nil && *wantDir && !info.IsDir():
		return fmt.Errorf("%s must be a directory", rel)
	case wantDir != nil && !*wantDir && !info.Mode().IsRegular():
		return fmt.Errorf("%s must be a regular file", rel)
	case !info.IsDir() && !info.Mode().IsRegular():
		return errors.New(rel + " is not a regular file or directory")
	}
	return nil
}

func splitPath(rel string) []string {
	var parts []string
	for rel != "." && rel != "" {
		parts = append([]string{filepath.Base(rel)}, parts...)
		rel = filepath.Dir(rel)
	}
	return parts
}
