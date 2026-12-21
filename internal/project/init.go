package project

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
	"harness-builder/internal/configfile"
	"harness-builder/internal/site"
	"harness-builder/internal/window"
)

func emptyDraft(root, tasks string, program bool) Object {
	name := filepath.Base(root)
	if !identifier.MatchString(name) {
		name = "experiment"
	}
	agent := Object{}
	if program {
		agent = Object{"runtime": "runtime", "command": []string{}, "editable": []string{}}
	}
	return Object{"format": int64(2), "name": name, "agent": agent,
		"tasks": Object{"path": tasks, "practice": []string{}, "exam": []string{}}, "evaluation": Object{},
		"developer": Object{"method": "default", "hours": 0.75, "requests": int64(200)}}
}

func inspectDraft(root string) (Object, bool, error) {
	path := filepath.Join(root, "project.toml")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		folder := func(name string) bool {
			st, err := os.Lstat(filepath.Join(root, name))
			return err == nil && st.IsDir()
		}
		tasks := "tasks"
		if folder("cases") {
			tasks = "cases"
		}
		return emptyDraft(root, tasks, folder("runtime")), false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, errors.New("expected a regular, unlinked project.toml")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, false, err
	}
	var data Object
	if toml.Unmarshal(raw, &data) != nil {
		return nil, false, errors.New("project.toml: TOML syntax error")
	}
	for _, section := range []string{"agent", "solver", "developer", "tasks", "evaluation"} {
		if value, ok := data[section]; ok {
			if _, ok := value.(Object); !ok {
				return nil, false, fmt.Errorf("[%s] must be a table", section)
			}
		}
	}
	if _, ok := data["format"]; !ok {
		data["format"] = int64(1)
	}
	return data, true, nil
}

// DraftIssues is used only when strict plan resolution fails. Never turn a
// draft (even a complete one) into execution approval.
func DraftIssues(root, given string) (Object, error) {
	data, exists, err := inspectDraft(root)
	if err != nil || data["format"] != int64(2) || data["mode"] != nil {
		return nil, err
	}
	row, err := Assess(root, given, data)
	if err != nil {
		return nil, err
	}
	if !exists {
		return row, nil
	}
	if len(row["issues"].([]Object)) == 0 {
		return nil, nil
	}
	path, found, err := site.Find(root, given, false)
	if err != nil {
		return nil, err
	}
	row["site"] = nil
	if found {
		row["site"] = path
	}
	for _, issue := range row["issues"].([]Object) {
		if issue["code"] == "SITE_REQUIRED" {
			row["next_command"] = []string{"hb-host", "prepare"}
		}
	}
	return row, nil
}

var tasksetName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

func expandInitSet(catalog fs.FS, root string, fields Object, existing bool) error {
	name, _ := fields["tasks.taskset"].(string)
	if name == "" {
		return nil
	}
	dir, _ := fields["tasks.path"].(string)
	if dir == "" || fields["agent.product"] == nil || fields["evaluation.rule"] != nil || fields["tasks.practice"] != nil || fields["tasks.exam"] != nil {
		return errors.New("Supply --tasks DIR and --agent PRODUCT with --taskset; keep its original rule and split.")
	}
	if !tasksetName.MatchString(name) {
		return errors.New("tasks.taskset: expected a packaged task set name")
	}
	raw, err := fs.ReadFile(catalog, name+".toml")
	if err != nil {
		return errors.New("tasks.taskset: unknown packaged task set")
	}
	var manifest struct {
		Status string
		Sets   struct{ Practice, Exam []string }
	}
	if err = toml.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	if manifest.Status != "established" {
		return errors.New("SPLIT_PROPOSED: confirm the proposed split before onboarding.")
	}
	fields["tasks.practice"], fields["tasks.exam"] = manifest.Sets.Practice, manifest.Sets.Exam
	if existing {
		return nil
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(root, dir)
	}
	var missing []string
	for _, id := range slices.Concat(manifest.Sets.Practice, manifest.Sets.Exam) {
		path := filepath.Join(dir, id, "task.toml")
		if st, err := os.Lstat(path); err != nil || !st.Mode().IsRegular() {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("TASKS_REQUIRED: %d selected tasks missing under %s; first: %s", len(missing), dir, missing[0])
	}
	return nil
}

// Initialize publishes a new draft exclusively. An existing v1 or v2 project
// is inspected in place and never rewritten, including when options differ.
func Initialize(root, given string, fields Object, catalog fs.FS) (Object, error) {
	data, exists, err := inspectDraft(root)
	if err != nil {
		return nil, err
	}
	if err = expandInitSet(catalog, root, fields, exists); err != nil {
		return nil, err
	}
	if !exists {
		if hours, ok := fields["developer.hours"].(float64); ok && (hours <= 0 || math.IsNaN(hours) || math.IsInf(hours, 0)) {
			return nil, errors.New("Use positive finite --hours.")
		}
		if n, ok := fields["developer.requests"].(int64); ok && n <= 0 {
			return nil, errors.New("Use a positive --requests limit.")
		}
		if fields["agent.product"] != nil {
			data["agent"] = Object{}
		}
		if fields["agent.model"] != nil {
			data["developer"].(Object)["product"] = "portable"
		}
	}
	diff := []string{}
	for _, name := range strings.Fields("agent.product tasks.path evaluation.rule agent.model developer.model developer.product developer.method developer.hours developer.requests tasks.practice tasks.exam tasks.taskset") {
		value, ok := fields[name]
		if !ok {
			continue
		}
		section, key, _ := strings.Cut(name, ".")
		if section == "agent" && data["format"] == int64(1) {
			section = "solver"
		}
		part, _ := data[section].(Object)
		if exists {
			// TOML arrays decode to []any; compare their wire values.
			a, e1 := json.Marshal(part[key])
			b, e2 := json.Marshal(value)
			if e1 != nil || e2 != nil || !bytes.Equal(a, b) {
				diff = append(diff, name)
			}
		} else {
			part[key] = value
		}
	}
	row := Object{"schema_version": 1, "stage": "intake", "ready": false, "plan_id": nil, "evaluation_id": nil, "issues": []Object{}, "next_action": "plan"}
	if !exists {
		tasks := data["tasks"].(Object)
		practice, exam := tasks["practice"].([]string), tasks["exam"].([]string)
		seen := map[string]bool{}
		for _, id := range slices.Concat(practice, exam) {
			if !identifier.MatchString(id) || seen[id] {
				return nil, errors.New("[tasks]: use distinct, valid practice and exam task ids")
			}
			seen[id] = true
		}
		row, err = Assess(root, given, data)
		if err != nil {
			return nil, err
		}
		if fields["tasks.taskset"] != nil {
			row["taskset"], row["split"] = fields["tasks.taskset"], Object{"practice": practice, "exam": exam}
		}
	}
	row["created"], row["format"], row["differences"], row["project"] = false, data["format"], diff, root
	if row["next_action"] == "request_scoring_rule" {
		return row, nil
	}
	path, found, err := site.Find(root, given, false)
	if err != nil {
		return nil, err
	}
	row["site"], row["next_command"] = nil, []string{"hb-host", "prepare"}
	if found {
		args := []string{"hb-host"}
		if given != "" {
			args = append(args, "--site", given)
		}
		args = append(args, "plan")
		if !exists && len(row["issues"].([]Object)) == 0 && fields["tasks.taskset"] == nil {
			args = append(args, "--test")
		}
		row["site"], row["next_command"] = path, args
	}
	if !exists {
		raw, err := toml.Marshal(data)
		if err != nil {
			return nil, err
		}
		end, err := window.Intake()
		if err != nil {
			return nil, err
		}
		if window.Expired(end) {
			return nil, context.DeadlineExceeded
		}
		if err = configfile.Create(filepath.Join(root, "project.toml"), raw); err != nil {
			return nil, err
		}
		row["created"] = true
	}
	return row, nil
}
