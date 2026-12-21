package taskbank

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var taskIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

const defaultsFile = "defaults.toml"

// CheckRow is the read-only validation result for one task ID.
type CheckRow struct {
	ID       string   `json:"id"`
	Side     string   `json:"side"`
	Problems []string `json:"problems"`
	OK       bool     `json:"ok"`
}

// CheckReport summarizes read-only validation across a project's task split.
type CheckReport struct {
	Project  string     `json:"project"`
	Mode     string     `json:"mode"`
	Proposed string     `json:"proposed,omitempty"`
	Tasks    []CheckRow `json:"tasks"`
	Total    int        `json:"total"`
	Bad      int        `json:"bad"`
}

type taskEntry struct {
	id, side, source, digest, group string
}

type checkSpec struct {
	root        string
	path        string
	mode        string // "paired", "table", or "file"
	tasksPath   string
	labelsPath  string
	practiceDir string
	examDir     string
	practice    []string
	exam        []string
	groups      map[string]string
	artifact    string
	wrong       string
	checks      map[string]any
	tableFile   string
}

// CheckProject validates a project's task directories, split membership,
// required files, duplicate/invalid IDs, and exposure log without executing
// any code or writing any files.
func CheckProject(root string, names []string) (*CheckReport, error) {
	spec, err := loadCheckSpec(root)
	if err != nil {
		return nil, err
	}
	sides := map[string]string{}
	order := []string{}
	dupIDs := map[string][]string{}
	for _, s := range []struct {
		side string
		ids  []string
	}{{"practice", spec.practice}, {"exam", spec.exam}} {
		for _, id := range s.ids {
			if prev, exists := sides[id]; exists {
				dupIDs[id] = append(dupIDs[id], prev, s.side)
				continue
			}
			sides[id] = s.side
			order = append(order, id)
		}
	}
	var unknown []string
	for _, name := range names {
		if _, ok := sides[name]; !ok {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("%s: not a task of this project; its tasks are listed in %s [tasks]", strings.Join(unknown, ", "), spec.path)
	}
	selected := order
	if len(names) > 0 {
		seen := map[string]bool{}
		selected = nil
		for _, name := range names {
			if !seen[name] {
				seen[name] = true
				selected = append(selected, name)
			}
		}
	}
	byID := map[string][]string{}
	groupSide := map[string]string{}
	groupProblems := map[string][]string{}
	for id, g := range spec.groups {
		if _, ok := sides[id]; !ok {
			continue
		}
		if strings.TrimSpace(g) == "" {
			groupProblems[id] = append(groupProblems[id], fmt.Sprintf("tasks.groups.%s: expected a non-empty group name", id))
			continue
		}
		side := sides[id]
		if other, used := groupSide[g]; used && other != side {
			groupProblems[id] = append(groupProblems[id], fmt.Sprintf("group %q spans practice and exam; related tasks must be on one side", g))
		}
		groupSide[g] = side
	}
	for id, ds := range dupIDs {
		byID[id] = append(byID[id], fmt.Sprintf("duplicate task ID %q across %s", id, strings.Join(ds, ", ")))
	}
	entries := make([]taskEntry, 0, len(order))
	var globalProblems []string
	switch spec.mode {
	case "file":
		entries = checkFileCases(spec, order, sides, byID)
	case "paired":
		entries = checkPairedCases(spec, order, sides, byID)
	case "table":
		entries, globalProblems = checkTableCases(spec, order, sides, byID)
	}
	expProblems := checkExposureLog(spec, entries)
	for _, p := range globalProblems {
		expProblems[""] = append(expProblems[""], p)
	}
	report := &CheckReport{
		Project: spec.path,
		Mode:    spec.mode,
		Tasks:   make([]CheckRow, 0, len(selected)),
		Total:   len(selected),
	}
	for _, id := range selected {
		probs := slices.Concat(byID[id], groupProblems[id], expProblems[id], expProblems[""])
		if !validTaskID(id) {
			probs = append([]string{fmt.Sprintf("invalid task id %q: use letters, digits, ., _, -", id)}, probs...)
		} else if id == defaultsFile {
			probs = append([]string{fmt.Sprintf("task id %q is reserved for shared task defaults", id)}, probs...)
		}
		ok := len(probs) == 0
		if !ok {
			report.Bad++
		}
		report.Tasks = append(report.Tasks, CheckRow{
			ID:       id,
			Side:     sides[id],
			Problems: probs,
			OK:       ok,
		})
	}
	return report, nil
}

// CheckLines formats a CheckReport using the same human-readable layout as tasks check.
func CheckLines(report *CheckReport) []string {
	lines := []string{}
	if report.Proposed != "" {
		lines = append(lines, Proposal(report.Proposed))
	}
	width := 0
	for _, row := range report.Tasks {
		if len(row.ID) > width {
			width = len(row.ID)
		}
	}
	for _, row := range report.Tasks {
		status := "ok"
		if !row.OK {
			status = "PROBLEM"
		}
		line := fmt.Sprintf("%-9s%-10s%-*s", status, row.Side, width+2, row.ID)
		if !row.OK {
			line += strings.Join(row.Problems, "; ")
		}
		lines = append(lines, strings.TrimRight(line, " "))
	}
	lines = append(lines, fmt.Sprintf("%d tasks, %d with problems", report.Total, report.Bad))
	return lines
}

func validTaskID(id string) bool {
	return taskIDPattern.MatchString(id)
}
