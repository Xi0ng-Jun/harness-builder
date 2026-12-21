// Package taskbank expands packaged task-set split metadata and records which
// projects used a shared exam group. It never reads benchmark contents or
// executes task hooks.
package taskbank

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"

	"github.com/pelletier/go-toml/v2"
)

// Only explicitly released exam groups are available in the bank. In
// particular, the proposed ADB split is not released by installing metadata.
var BankGroups = map[string][2]string{"alw/reserve": {"alw", "reserve"}}

// bankOrder keeps the listing order of the reference implementation.
var bankOrder = []string{"alw/reserve"}

var setName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// Manifest is one packaged task set: split lists, task families and options.
type Manifest struct {
	Name, Digest, Reference, Status string
	Options                         map[string]any
	Sets                            map[string][]string
	Groups                          map[string]string
}

// Proposal is the line printed for a task set whose split is only proposed.
func Proposal(name string) string {
	return fmt.Sprintf("note: the split of task set %s is a proposal that has not been confirmed (status = \"proposed\" in tasksets/%s.toml)", name, name)
}

// Load reads NAME.toml from catalog and checks its structure strictly.
func Load(catalog fs.FS, name string) (*Manifest, error) {
	if !setName.MatchString(name) {
		return nil, errors.New("tasks.taskset: expected a packaged task set name")
	}
	raw, err := fs.ReadFile(catalog, name+".toml")
	if err != nil {
		return nil, errors.New("tasks.taskset: unknown packaged task set")
	}
	var data map[string]any
	if err = toml.Unmarshal(raw, &data); err != nil {
		return nil, fmt.Errorf("tasksets/%s.toml: TOML syntax error: %v", name, err)
	}
	m := &Manifest{Name: name, Digest: fmt.Sprintf("%x", sha256.Sum256(raw)), Sets: map[string][]string{}, Groups: map[string]string{}}
	if err = m.parse(data); err != nil {
		return nil, fmt.Errorf("tasksets/%s.toml: %w", name, err)
	}
	return m, nil
}

func (m *Manifest) parse(data map[string]any) error {
	for key := range data {
		if !slices.Contains([]string{"reference", "status", "options", "sets", "groups"}, key) {
			return fmt.Errorf("unknown key %s", key)
		}
	}
	m.Reference, _ = data["reference"].(string)
	if m.Reference != "oracle" && m.Reference != "saved_artifact" {
		return errors.New(`reference: expected "oracle" or "saved_artifact"`)
	}
	m.Status, _ = data["status"].(string)
	if m.Status != "established" && m.Status != "proposed" {
		return errors.New(`status: expected "established" or "proposed"`)
	}
	if v, ok := data["options"]; ok {
		if m.Options, ok = v.(map[string]any); !ok {
			return errors.New("options: expected a table")
		}
	}
	sets, ok := data["sets"].(map[string]any)
	if !ok {
		return errors.New("sets: expected a table")
	}
	for key, v := range sets {
		members, err := stringList(v)
		if err != nil || len(members) == 0 {
			return fmt.Errorf("sets.%s: expected a nonempty list of task ids", key)
		}
		m.Sets[key] = members
	}
	for _, key := range []string{"practice", "exam"} {
		if m.Sets[key] == nil {
			return fmt.Errorf("sets.%s: missing", key)
		}
	}
	groups, ok := data["groups"].(map[string]any)
	if !ok {
		return errors.New("groups: expected a table")
	}
	for id, v := range groups {
		family, ok := v.(string)
		if !ok || family == "" {
			return fmt.Errorf("groups.%s: expected a group name", id)
		}
		m.Groups[id] = family
	}
	return m.closed()
}

// closed requires disjoint sets, one family per side and a group per task.
func (m *Manifest) closed() error {
	seen, families := map[string]string{}, map[string]string{}
	keys := make([]string, 0, len(m.Sets))
	for key := range m.Sets {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		for _, id := range m.Sets[key] {
			if other, dup := seen[id]; dup {
				return fmt.Errorf("task %s is in sets %s and %s", id, other, key)
			}
			seen[id] = key
			family, ok := m.Groups[id]
			if !ok {
				return fmt.Errorf("task %s has no group", id)
			}
			if other, used := families[family]; used && other != key {
				return fmt.Errorf("group %s spans sets %s and %s", family, other, key)
			}
			families[family] = key
		}
	}
	for id := range m.Groups {
		if _, ok := seen[id]; !ok {
			return fmt.Errorf("groups.%s: not a task of any set", id)
		}
	}
	return nil
}

func stringList(v any) ([]string, error) {
	items, ok := v.([]any)
	if !ok {
		return nil, errors.New("expected a list")
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok || s == "" {
			return nil, errors.New("expected text")
		}
		out = append(out, s)
	}
	return out, nil
}

// BankGroup resolves a released exam group to its task set and members.
func BankGroup(catalog fs.FS, selection any) (string, []string, *Manifest, error) {
	id, _ := selection.(string)
	pair, ok := BankGroups[id]
	if !ok {
		return "", nil, nil, errors.New("tasks.exam_group: unknown built-in exam group; see hb-host tasks list")
	}
	m, err := Load(catalog, pair[0])
	if err != nil {
		return "", nil, nil, err
	}
	members, ok := m.Sets[pair[1]]
	if !ok {
		return "", nil, nil, fmt.Errorf("tasksets/%s.toml: sets.%s: missing", pair[0], pair[1])
	}
	return pair[0], members, m, nil
}
