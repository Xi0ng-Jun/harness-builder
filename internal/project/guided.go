package project

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"harness-builder/internal/identity"
)

func printable(s string) bool {
	return strings.IndexFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

func IntakeContext(root, brief string) (Object, error) {
	var description string
	if brief != "" {
		if filepath.Base(brief) != brief || strings.HasPrefix(brief, ".") || !printable(brief) || !slices.Contains([]string{".md", ".txt"}, strings.ToLower(filepath.Ext(brief))) {
			return nil, errors.New("Choose a top-level .md or .txt business description.")
		}
		path, err := safePath(root, brief, false, true)
		if err != nil {
			return nil, err
		}
		st, err := os.Stat(path)
		if err != nil || st.Size() > 32768 {
			return nil, errors.New("Choose a description up to 32 KiB.")
		}
		data, err := os.ReadFile(path)
		if err != nil || !utf8.Valid(data) || len(data) > 32768 {
			return nil, errors.New("Use a UTF-8 description up to 32 KiB.")
		}
		description = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(data))
	}
	entries, err := visible(root)
	if err != nil {
		return nil, err
	}
	names := []string{}
	for _, entry := range entries {
		name := entry.Name()
		if printable(name) && !slices.Contains([]string{"site.toml", "state", "output", "task-check", "scenario", "private", "__pycache__"}, name) {
			names = append(names, name)
		}
	}
	return Object{"description": description, "names": names}, nil
}

func printableMapping(x any) bool {
	switch value := x.(type) {
	case string:
		return printable(value)
	case []any:
		for _, v := range value {
			if !printableMapping(v) {
				return false
			}
		}
	case Object:
		for k, v := range value {
			if !printable(k) || !printableMapping(v) {
				return false
			}
		}
	}
	return true
}

type Mapping struct {
	Program, Scorer, Wrong, Field    string
	Args, Editable, Files, Materials []string
	GradeArgs                        []string `json:"grade_args"`
	PerCase                          bool     `json:"per_case"`
	Scores                           []json.Number
	Table                            *struct{ Path, Input, Label, ID, Split, Practice, Exam, Reserved string }
}

func parseMapping(root string, choice Object) (Mapping, error) {
	var m Mapping
	if !printableMapping(choice) {
		return m, errors.New("Only printable text is allowed in a mapping.")
	}
	if err := fields(choice, "", "program editable args scorer grade_args field scores wrong per_case", "table materials files"); err != nil {
		return m, err
	}
	if _, ok := choice["table"]; ok {
		t, _ := choice["table"].(Object)
		required := "path id input label "
		if _, ok := t["reserved"]; ok {
			required += "reserved"
		} else {
			required += "split practice exam"
		}
		if err := fields(choice, "table", required, ""); err != nil {
			return m, err
		}
		for _, v := range t {
			if s, ok := v.(string); !ok || strings.TrimSpace(s) == "" {
				return m, errors.New("expected table mapping strings")
			}
		}
	}
	for _, key := range []string{"args", "grade_args", "editable", "materials", "files", "scores"} {
		v, exists := choice[key]
		if !exists {
			continue
		}
		items, ok := v.([]any)
		if !ok {
			return m, errors.New("expected a mapping list")
		}
		for _, item := range items {
			if key == "scores" {
				if _, ok := item.(json.Number); !ok {
					return m, errors.New("expected numeric sample scores")
				}
			} else if text, ok := item.(string); !ok || strings.TrimSpace(text) == "" {
				return m, errors.New("expected nonempty mapping strings")
			}
		}
	}
	raw, err := identity.Canonical(choice)
	if err != nil || json.Unmarshal(raw, &m) != nil || !m.PerCase || len(m.Scores) != 3 || strings.TrimSpace(m.Field) == "" {
		return m, errors.New("Expected independent per-case scores and a fixed scoring field.")
	}
	if filepath.Ext(m.Program) != ".py" || filepath.Ext(m.Scorer) != ".py" {
		return m, errors.New("Specify the existing Python program and scorer.")
	}
	paths := slices.Concat([]string{m.Program, m.Scorer, m.Wrong}, m.Editable, m.Files, m.Materials)
	if m.Table != nil {
		paths = append(paths, m.Table.Path)
		if m.Table.Reserved != "" {
			paths = append(paths, m.Table.Reserved)
		}
	}
	for _, path := range paths {
		name := strings.TrimSuffix(path, "/")
		if name == "" || strings.HasPrefix(name, ".") || strings.ContainsAny(name, "/\\") || slices.Contains([]string{"state", "output", "scenario", "task-check", "private", "site.toml", "project.toml"}, name) {
			return m, errors.New("Use visible project files only; complex layouts require manual review.")
		}
		st, err := os.Lstat(filepath.Join(root, name))
		if err != nil || !(st.IsDir() || st.Mode().IsRegular()) {
			return m, errors.New("A proposed file is missing or linked.")
		}
	}
	return m, nil
}

// Only a checked format-2 draft can leave intake. Never pass model output to
// a shell, accept a command field or infer a score from local grader output.
func GuidedDraft(root, given, solver, developer string, seconds int, choice Object) (*Project, []byte, error) {
	m, err := parseMapping(root, choice)
	if err != nil {
		return nil, nil, err
	}
	var options Discovery
	if t := m.Table; t != nil {
		if t.Reserved != "" {
			t.Split, t.Practice, t.Exam = "split", "dev", "test"
		}
		options.TablePath = t.Path
		options.Table = &Table{ID: t.ID, Input: t.Input, Label: t.Label, Split: t.Split, Practice: t.Practice, Exam: t.Exam, Reserved: t.Reserved, PerCase: true}
	}
	row, err := Discover(root, given, options)
	if err != nil {
		return nil, nil, err
	}
	draft, ok := row["draft"].(Object)
	if !ok || len(row["unselected"].([]string)) != 0 {
		return nil, nil, errors.New("Confirm the input and label sets with hb-host connect.")
	}
	info, _, err := inspectProgram(root, m.Program)
	if err != nil {
		return nil, nil, err
	}
	draft["agent"] = Object{"runtime": m.Program, "editable": m.Editable, "args": m.Args, "files": append([]string{}, m.Files...), "model": solver, "env": info.aliases()}
	for _, path := range m.Materials {
		if !filepath.IsLocal(path) || strings.Split(filepath.Clean(path), "/")[0] == ".hb" {
			return nil, nil, errors.New("Only the operator may select prior experiments.")
		}
	}
	draft["materials"] = Object{"paths": append([]string{}, m.Materials...)}
	grade := draft["evaluation"].(Object)
	grade["rule"], grade["args"], grade["field"], grade["scores"], grade["wrong"] = m.Scorer, m.GradeArgs, m.Field, m.Scores, m.Wrong
	dev := draft["developer"].(Object)
	dev["model"], dev["hours"] = developer, float64(seconds)/3600
	data, err := json.Marshal(draft)
	if err != nil {
		return nil, nil, err
	}
	p, text, err := parseProject(root, given, data, 0, true)
	if err == nil && (p == nil || len(bytes.TrimSpace(text)) == 0) {
		err = errors.New("Unsupported mapping configuration; check project.toml fields against hb-host guide.")
	}
	return p, text, err
}
