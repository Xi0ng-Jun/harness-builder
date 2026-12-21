package taskbank

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
)

// Expansion is a [tasks] table with a named task set replaced by its lists.
type Expansion struct {
	Name, Reference, Digest, Status string
	// Tasks holds the set's options, the caller's other keys, the selected
	// practice and exam ids, and their groups. It never contains taskset.
	Tasks    map[string]any
	Practice []string
	Exam     []string
	Groups   map[string]string
}

// Expand mirrors task_catalog.expand: "practice"/"exam" select the whole side;
// an explicit list must be a nonempty subset of that side.
func Expand(catalog fs.FS, tasks map[string]any) (*Expansion, error) {
	name, ok := tasks["taskset"].(string)
	if !ok {
		return nil, errors.New("tasks.taskset: expected a packaged task set name")
	}
	m, err := Load(catalog, name)
	if err != nil {
		return nil, err
	}
	if _, ok := tasks["groups"]; ok {
		return nil, errors.New("tasks.groups: cannot override named task set groups")
	}
	expanded := maps.Clone(m.Options)
	if expanded == nil {
		expanded = map[string]any{}
	}
	maps.Copy(expanded, tasks)
	delete(expanded, "taskset")
	e := &Expansion{Name: name, Reference: m.Reference, Digest: m.Digest, Status: m.Status, Tasks: expanded, Groups: map[string]string{}}
	for _, side := range []string{"practice", "exam"} {
		selected, err := selectSide(side, tasks[side], m.Sets[side])
		if err != nil {
			return nil, err
		}
		for _, id := range selected {
			e.Groups[id] = m.Groups[id]
		}
		expanded[side] = selected
		if side == "practice" {
			e.Practice = selected
		} else {
			e.Exam = selected
		}
	}
	expanded["groups"] = e.Groups
	return e, nil
}

func selectSide(side string, selector any, members []string) ([]string, error) {
	if selector == side {
		return slices.Clone(members), nil
	}
	bad := fmt.Errorf(`tasks.%s: use "%s" or an explicit subset of that split`, side, side)
	items, ok := selector.([]any)
	if !ok {
		if list, isList := selector.([]string); isList {
			items = make([]any, len(list))
			for i, s := range list {
				items[i] = s
			}
		} else {
			return nil, bad
		}
	}
	if len(items) == 0 {
		return nil, bad
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		id, ok := item.(string)
		if !ok || !slices.Contains(members, id) {
			return nil, bad
		}
		out = append(out, id)
	}
	return out, nil
}
